package grpc

// ChangeResolution 投递接线（LEV-RES-P0-01 / JOINT-RES-P0-01 的 LEVEE 半边）。
//
// 计划文档 §8.3 固定的 outbox 三条默认语义：
//  1. 先入队后投递：终态转换处 build 出的 resolution 先落 pending 行，任何
//     投递尝试都发生在持久化之后 —— 崩溃最多重投，不会丢。
//  2. 投递失败不改本地结论：run 的终态在入队前已定，outbox 只记录投递结果
//     （delivered / unsupported / failed+退避），失败永不回写 run。
//  3. 未投递的行永不删除：重启后 sweep 继续补投；幂等键（resolution_id）
//     让平台侧重投无害。
//
// 存量库（schema < v15）没有 outbox 能力：enqueueAndDeliverResolution 退回
// 内联直投旧行为，宁可少一层持久化保障，也不改变老库的运行语义。
import (
	"context"
	"errors"
	"time"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/state"
)

// resolutionOutboxBackoff 是投递失败后的重试间隔：30s 起步按已尝试次数翻倍，
// 封顶 10 分钟。失败模式基本只有"平台不可达"一种，退避只为别打死它 ——
// 刻意不做抖动/多级策略，保持公式可读可测。
func resolutionOutboxBackoff(attempts int) time.Duration {
	d := 30 * time.Second
	for i := 0; i < attempts && d < 10*time.Minute; i++ {
		d *= 2
	}
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	return d
}

// enqueueAndDeliverResolution 先持久化后投递。所有降级路径都保留旧的
// 内联直投行为：入队失败不能损失内联路径本来就能完成的那一次投递。
func (s *ChangeService) enqueueAndDeliverResolution(ctx context.Context, run *state.Run, alertID string, resolution *aichange.ChangeResolution) {
	outbox, ok := s.store.(state.ChangeResolutionOutboxStore)
	if !ok {
		// schema < v15 的存量库：退回内联直投旧行为。
		if rerr := s.opsMesh.ReportResolution(ctx, alertID, resolution); rerr != nil {
			s.warnResolutionDelivery(run, alertID, resolution, rerr)
		}
		return
	}
	payload, err := resolution.CanonicalJSON()
	if err != nil {
		// canonical 化失败属于契约层 bug：落不了 outbox 就退回内联投递并告警。
		log.Warn("opsmesh: canonical json failed; delivering inline without outbox",
			"run_id", run.ID, "alert_id", alertID, "resolution_id", resolution.ResolutionID, "error", err)
		if rerr := s.opsMesh.ReportResolution(ctx, alertID, resolution); rerr != nil {
			s.warnResolutionDelivery(run, alertID, resolution, rerr)
		}
		return
	}
	rec := &state.ChangeResolutionOutboxRecord{
		TenantID:       resolution.TenantID,
		IdempotencyKey: resolution.IdempotencyKey,
		RunID:          run.ID,
		AlertID:        alertID,
		ResolutionID:   resolution.ResolutionID,
		PayloadJSON:    string(payload),
		ContentDigest:  resolution.ContentDigest.Value,
		NextAttemptAt:  time.Now().UTC(),
	}
	if err := outbox.EnqueueChangeResolution(ctx, rec); err != nil {
		log.Warn("opsmesh: enqueue resolution failed; delivering inline without outbox",
			"run_id", run.ID, "alert_id", alertID, "resolution_id", resolution.ResolutionID, "error", err)
		if rerr := s.opsMesh.ReportResolution(ctx, alertID, resolution); rerr != nil {
			s.warnResolutionDelivery(run, alertID, resolution, rerr)
		}
		return
	}
	s.deliverOutboxRecord(ctx, outbox, rec)
}

// deliverOutboxRecord 对一行 pending 记录尝试一次投递，并按结果推进状态。
// 返回该行是否离开 pending 状态（delivered / unsupported 记 true）。
// 404（平台无 /resolution 端点，或告警已不存在）→ unsupported 终态：重试
// 没有意义，见 ReportResolutionRaw 的分类说明；其余错误 → failed + 退避。
func (s *ChangeService) deliverOutboxRecord(ctx context.Context, outbox state.ChangeResolutionOutboxStore, rec *state.ChangeResolutionOutboxRecord) bool {
	if s.opsMesh == nil || rec == nil {
		return false
	}
	derr := s.opsMesh.ReportResolutionRaw(ctx, rec.AlertID, []byte(rec.PayloadJSON), rec.TenantID)
	switch {
	case derr == nil:
		if _, err := outbox.MarkChangeResolutionDelivered(ctx, rec.TenantID, rec.IdempotencyKey, time.Now().UTC()); err != nil {
			log.Warn("opsmesh: mark resolution delivered failed",
				"resolution_id", rec.ResolutionID, "error", err)
			return false
		}
		return true
	case errors.Is(derr, opsmesh.ErrResolutionUnsupported):
		s.opsMeshResolutionOnce.Do(func() {
			log.Info("opsmesh: resolution delivery rejected permanently (404); "+
				"rows terminalize as unsupported (reported once per process)",
				"alert_id", rec.AlertID)
		})
		if _, err := outbox.MarkChangeResolutionUnsupported(ctx, rec.TenantID, rec.IdempotencyKey, time.Now().UTC()); err != nil {
			log.Warn("opsmesh: mark resolution unsupported failed",
				"resolution_id", rec.ResolutionID, "error", err)
		}
		return true
	default:
		next := time.Now().UTC().Add(resolutionOutboxBackoff(rec.Attempts))
		if _, err := outbox.MarkChangeResolutionFailed(ctx, rec.TenantID, rec.IdempotencyKey, derr.Error(), next); err != nil {
			log.Warn("opsmesh: mark resolution delivery failed",
				"resolution_id", rec.ResolutionID, "error", err)
		}
		return false
	}
}

// warnResolutionDelivery 是 resolution 投递失败的统一告警出口：文案与旧
// 内联路径保持一致，避免运维侧出现两套日志口径。
func (s *ChangeService) warnResolutionDelivery(run *state.Run, alertID string, resolution *aichange.ChangeResolution, err error) {
	log.Warn("opsmesh: report v1 resolution failed",
		"run_id", run.ID, "alert_id", alertID, "resolution_id", resolution.ResolutionID, "error", err)
}

// SweepResolutionOutbox 做一次补投扫描：取到期 pending 行逐条投递，返回
// 离开 pending 状态的行数。这是崩溃恢复路径 —— 前一个进程入队但没投出去
// 的行（从未尝试或退避到期）由这里补投。供 serve 的后台循环与测试直接调用。
//
// 多租户：sweep 是后台循环（无请求租户），而 PendingChangeResolutions 按契约
// 跨租户返回全部待投行、Mark* 按 (tenant_id, idempotency_key) 命中；serving
// store 在 tenant.enabled 下是租户外壳（无租户 fail-closed）。所以与其它后台
// 循环同规则——走 state.Underlying 取底层 store，请求路径（入队）仍经
// s.store 的租户判定。
func (s *ChangeService) SweepResolutionOutbox(ctx context.Context) int {
	outbox, ok := state.Underlying(s.store).(state.ChangeResolutionOutboxStore)
	if !ok || s.opsMesh == nil {
		return 0
	}
	pending, err := outbox.PendingChangeResolutions(ctx, 50)
	if err != nil {
		log.Warn("opsmesh: sweep pending resolutions failed", "error", err)
		return 0
	}
	delivered := 0
	for _, rec := range pending {
		if s.deliverOutboxRecord(ctx, outbox, rec) {
			delivered++
		}
	}
	return delivered
}

// RunResolutionOutboxLoop 周期性补投直到 ctx 取消；interval <= 0 完全禁用
// （运维关闭开关）。仿 dispatch/takeover loop 的形态：ctx 即生命周期。
func (s *ChangeService) RunResolutionOutboxLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.SweepResolutionOutbox(ctx)
		}
	}
}
