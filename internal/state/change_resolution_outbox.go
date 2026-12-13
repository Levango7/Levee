package state

// ChangeResolution 投递 outbox（LEV-RES-P0-01）的存储层。
//
// 计划文档 §3.3 要求终态生成 ChangeResolution 后"进入 outbox"，
// JOINT-RES-P0-01 要求"LEVEE 停机后恢复可补投；本地结论不被投递失败改写"。
// 在此之前 reportOpsMeshResult 在终态转换处直接 fire HTTP：build 失败或
// 投递失败只 warn 一条，进程一崩结果就丢。outbox 把"生成"与"投递"分离：
// 终态先落一行 pending，投递者（内联快速路径 + 退避 sweep）按记录推进
// 状态；未投递的行永不删除，重启后 sweep 继续补投。
//
// 状态机：pending → delivered（终态）
//                └→ unsupported（终态，平台无 /resolution 端点 404）
//                └→ pending（失败，attempts++，next_attempt_at 退避到期后再投）
// 所有 Mark* 都是 WHERE status='pending' 的条件更新（CAS）：返回 changed
// 让调用者知道这一票是否真的落在自己手上，终态不可被失败拉回 pending。
//
// 租户语义：pending 列表是进程内投递 sweep 的内部通道，跨租户返回全部
// 待投行（记录自带 TenantID 供投递路由）——这不是租户 API 读路径；
// 而 Get/Mark* 按 (tenant_id, idempotency_key) 作用域命中，租户外壳不串写，
// 与 ai_proposal_acceptances 的 (tenant_id, idempotency_key) 唯一键同构。

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Outbox 记录的三种状态。
const (
	OutboxStatusPending     = "pending"
	OutboxStatusDelivered   = "delivered"
	OutboxStatusUnsupported = "unsupported"
)

// ErrChangeResolutionConflict 表示同 (tenant, idempotency_key) 的重放携带了
// 不同 content_digest。覆盖已入队的 resolution 会让 digest 变成假陈述，
// 与 manifest 的 digest 纪律同理：内容一变就是另一条结果，必须换键。
var ErrChangeResolutionConflict = errors.New("change resolution outbox: idempotency key content conflict")

// ChangeResolutionOutboxRecord 是一行待投递（或已终态）的 ChangeResolution。
// PayloadJSON 是 resolution 的 canonical JSON，ContentDigest 与其一一对应；
// 投递者只搬运，不重新计算、不修改 payload。
type ChangeResolutionOutboxRecord struct {
	TenantID       string
	IdempotencyKey string
	RunID          string
	AlertID        string
	ResolutionID   string
	PayloadJSON    string
	ContentDigest  string
	Status         string
	Attempts       int
	NextAttemptAt  time.Time
	LastError      string
	CreatedAt      time.Time
	DeliveredAt    time.Time // 零值 = 未投递
}

// ChangeResolutionOutboxStore 是可选的耐久 ChangeResolution 投递能力。
// ChangeService 在终态转换处 enqueue，投递 sweep 循环消费；store 不具备该
// 能力时（老 schema）上层按无 outbox 降级回内联直投。
type ChangeResolutionOutboxStore interface {
	// EnqueueChangeResolution 幂等入队：同键同 digest 重放是 no-op；同键
	// 异 digest 返回 ErrChangeResolutionConflict。空 tenant/key/digest 拒收。
	EnqueueChangeResolution(ctx context.Context, rec *ChangeResolutionOutboxRecord) error
	// GetChangeResolution 按键读回单条；不存在返回 (nil, nil)。
	GetChangeResolution(ctx context.Context, tenantID, idempotencyKey string) (*ChangeResolutionOutboxRecord, error)
	// PendingChangeResolutions 返回已到期的待投行（status=pending 且
	// next_attempt_at<=now），按 next_attempt_at 升序，limit 截断。跨租户。
	PendingChangeResolutions(ctx context.Context, limit int) ([]*ChangeResolutionOutboxRecord, error)
	// MarkChangeResolutionDelivered 把 pending 行终态化为 delivered；
	// 返回是否真的发生了迁移（CAS：非 pending 或不存在都是 false）。
	MarkChangeResolutionDelivered(ctx context.Context, tenantID, idempotencyKey string, at time.Time) (bool, error)
	// MarkChangeResolutionFailed 记一次投递失败：attempts++、LastError 覆写、
	// next_attempt_at 推进到 next；行保持 pending（退避到期后重试）。
	MarkChangeResolutionFailed(ctx context.Context, tenantID, idempotencyKey, lastErr string, next time.Time) (bool, error)
	// MarkChangeResolutionUnsupported 把 pending 行终态化为 unsupported
	//（平台确认没有 /resolution 端点）：不再重试，但记录保留可对账。
	MarkChangeResolutionUnsupported(ctx context.Context, tenantID, idempotencyKey string, at time.Time) (bool, error)
}

const changeResolutionOutboxColumns = `tenant_id, idempotency_key, run_id, alert_id, resolution_id,
	payload_json, content_digest, status, attempts, next_attempt_at, last_error, created_at, delivered_at`

func scanChangeResolutionOutbox(scanner interface{ Scan(...interface{}) error }) (*ChangeResolutionOutboxRecord, error) {
	var r ChangeResolutionOutboxRecord
	var deliveredAt sql.NullTime
	err := scanner.Scan(
		&r.TenantID, &r.IdempotencyKey, &r.RunID, &r.AlertID, &r.ResolutionID,
		&r.PayloadJSON, &r.ContentDigest, &r.Status, &r.Attempts, &r.NextAttemptAt,
		&r.LastError, &r.CreatedAt, &deliveredAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if deliveredAt.Valid {
		r.DeliveredAt = deliveredAt.Time
	}
	return &r, nil
}

func validateChangeResolutionOutbox(r *ChangeResolutionOutboxRecord) error {
	if r == nil || r.TenantID == "" || r.IdempotencyKey == "" {
		return ErrChangeResolutionInvalid
	}
	if r.PayloadJSON == "" || r.ContentDigest == "" {
		return ErrChangeResolutionInvalid
	}
	if r.NextAttemptAt.IsZero() {
		return ErrChangeResolutionInvalid
	}
	return nil
}

// ErrChangeResolutionInvalid 表示入队记录缺关键字段（租户/幂等键/payload/digest）。
var ErrChangeResolutionInvalid = errors.New("change resolution outbox: invalid record")

// EnqueueChangeResolution 实现幂等入队：INSERT 命中主键冲突时读回现有行，
// digest 一致则视为重放成功，不一致才报冲突。
func (s *SQLiteStore) EnqueueChangeResolution(ctx context.Context, rec *ChangeResolutionOutboxRecord) error {
	if err := validateChangeResolutionOutbox(rec); err != nil {
		return err
	}
	if rec.Status == "" {
		rec.Status = OutboxStatusPending
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO ai_change_outbox (tenant_id, idempotency_key, run_id, alert_id, resolution_id,
			payload_json, content_digest, status, attempts, next_attempt_at, last_error, created_at, delivered_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, '', ?, NULL)`,
		rec.TenantID, rec.IdempotencyKey, rec.RunID, rec.AlertID, rec.ResolutionID,
		rec.PayloadJSON, rec.ContentDigest, rec.Status, rec.NextAttemptAt.UTC(), time.Now().UTC(),
	)
	if err == nil {
		return nil
	}
	// 唯一键冲突：区分幂等重放（同 digest）与内容冲突（异 digest）。
	existing, gerr := s.GetChangeResolution(ctx, rec.TenantID, rec.IdempotencyKey)
	if gerr != nil || existing == nil {
		return err // 读不回就按原始错误返回，不吞真错误
	}
	if existing.ContentDigest != rec.ContentDigest {
		return ErrChangeResolutionConflict
	}
	return nil // 同键同 digest：幂等重放
}

func (s *SQLiteStore) GetChangeResolution(ctx context.Context, tenantID, idempotencyKey string) (*ChangeResolutionOutboxRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+changeResolutionOutboxColumns+` FROM ai_change_outbox
		 WHERE tenant_id = ? AND idempotency_key = ?`, tenantID, idempotencyKey)
	return scanChangeResolutionOutbox(row)
}

func (s *SQLiteStore) PendingChangeResolutions(ctx context.Context, limit int) ([]*ChangeResolutionOutboxRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+changeResolutionOutboxColumns+` FROM ai_change_outbox
		 WHERE status = ? AND next_attempt_at <= ?
		 ORDER BY next_attempt_at ASC LIMIT ?`,
		OutboxStatusPending, time.Now().UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*ChangeResolutionOutboxRecord
	for rows.Next() {
		rec, err := scanChangeResolutionOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// markOutboxStatus 是三个 Mark* 共用的 CAS 核心：只有当前 pending 的行会被
// 推进，返回 changed 告知调用者这一票是否生效。
func (s *SQLiteStore) markOutboxStatus(ctx context.Context, tenantID, idempotencyKey, status string, args ...interface{}) (bool, error) {
	sets := `status = ?, delivered_at = ?, last_error = ''`
	if status == OutboxStatusFailedMark {
		// 失败：保持 pending，只推进退避与错误。
		sets = `status = ?, attempts = attempts + 1, next_attempt_at = ?, last_error = ?`
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE ai_change_outbox SET `+sets+`
		 WHERE tenant_id = ? AND idempotency_key = ? AND status = ?`,
		append(args, tenantID, idempotencyKey, OutboxStatusPending)...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// OutboxStatusFailedMark 不是存储状态：它只是 markOutboxStatus 内部用来区分
// "失败推进（保持 pending）"与"终态迁移"的哨兵，失败行的落库状态仍是
// OutboxStatusPending。
const OutboxStatusFailedMark = "__failed__"

func (s *SQLiteStore) MarkChangeResolutionDelivered(ctx context.Context, tenantID, idempotencyKey string, at time.Time) (bool, error) {
	return s.markOutboxStatus(ctx, tenantID, idempotencyKey, OutboxStatusDelivered, OutboxStatusDelivered, at.UTC())
}

func (s *SQLiteStore) MarkChangeResolutionFailed(ctx context.Context, tenantID, idempotencyKey, lastErr string, next time.Time) (bool, error) {
	return s.markOutboxStatus(ctx, tenantID, idempotencyKey, OutboxStatusFailedMark, OutboxStatusPending, next.UTC(), lastErr)
}

func (s *SQLiteStore) MarkChangeResolutionUnsupported(ctx context.Context, tenantID, idempotencyKey string, at time.Time) (bool, error) {
	return s.markOutboxStatus(ctx, tenantID, idempotencyKey, OutboxStatusUnsupported, OutboxStatusUnsupported, at.UTC())
}
