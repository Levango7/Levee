package grpc

// AI 治理门禁的红队(攻击性)测试。
//
// 计划文档 docs/plans/ai-change-p0-p1-2026-11.md 的 P0-0 退出条件要求
// "攻击性测试显示 AI 无法直接产生可领取任务"。本文件从攻击者视角固化
// 门禁的五个防御面, 每条测试对应一种已评估的攻击路径:
//
//	R1 计划漂移:  审批后重写计划, 旧快照不得授权新计划      (gate 3a)
//	R2 旧票复用:  绑定旧 manifest digest 的审批不算票       (gate 3c)
//	R3 僵尸票:    chain 自身过期但 sweeper 未跑, 不得算票   (gate 3c)
//	R4 半成品:    intake 中断后 run 带 AI marker 但无快照,
//	              必须拒而不是当作手工 Change 放行           (gate 2)
//	R6 跨租户:    攻击者以其他租户身份 apply 别人的 AI run,
//	              必须不可达或 fail-closed                  (gate 租户口径)
//
// 范围外(记录于 ADR-010 威胁模型讨论): 攻击者直接写 store(ai_proposal_manifests
// 表)可以伪造高 revision 低门槛快照 —— 那是"数据库被攻破"场景, 门禁的威胁
// 模型不含它; 建议后续给 revision 增加单调性/来源约束作为纵深。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"
)

// approveRunWithChain 是 approveRunForGate 的参数化变体: mutate 在链落库前
// 被调用, 用于构造"看起来批准了但治理绑定不对"的攻击链(旧 digest、过期
// chain 等)。其余前提与 approveRunForGate 相同: run 推到 approved, 让门禁
// 成为唯一拒绝点。
func approveRunWithChain(t *testing.T, store *state.SQLiteStore, changeID string, mutate func(*approval.Approval)) {
	t.Helper()
	m := manifestForChange(t, store, changeID)
	require.NotNil(t, m, "前提: 快照已落库, 审批才能绑定 digest")
	now := time.Now().UTC()
	chain := &approval.Approval{
		ID:             "redteam-approval-1",
		RunID:          changeID,
		Level:          "high",
		Status:         approval.StatusApproved,
		Approvers:      []string{"alice", "bob"},
		MinApprovers:   2,
		CreatedAt:      now,
		ExpiresAt:      now.Add(time.Hour),
		PlanHash:       m.PlanHash,
		ManifestDigest: m.ManifestDigest,
		Decisions: []approval.Decision{
			{Approver: "alice", Action: approval.ActionApprove, At: now},
			{Approver: "bob", Action: approval.ActionApprove, At: now},
		},
	}
	if mutate != nil {
		mutate(chain)
	}
	sa, err := approval.StateApproval(chain)
	require.NoError(t, err)
	require.NoError(t, store.CreateApproval(context.Background(), sa))
	setRunStatus(t, store, changeID, runstatus.StatusApproved)
}

// tamperManifest 对该 change 的最新快照执行一段 SQL, 模拟"计划漂移后旧快照
// 仍在库"或"快照字段被局部改写"的库存状态。
func tamperManifest(t *testing.T, store *state.SQLiteStore, changeID string, exec func(m *state.AIProposalManifest) error) {
	t.Helper()
	m := manifestForChange(t, store, changeID)
	require.NotNil(t, m)
	require.NoError(t, exec(m))
}

// R1: 审批通过后计划被重写(PlanHash 变化)。旧快照必须失效 —— 否则攻击者
// 只要在审批后换一份恶意计划, 就能带着旧审批执行任意变更。
func TestRedTeam_PlanDriftAfterApprovalRefuses(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	approveRunForGate(t, svc, store, changeID)

	// 模拟"审批后计划被重新生成": 直接改写快照绑定的 PlanHash, 让它与
	// run 当前计划失配 —— 与"重生成计划"在门禁眼中等价(两边不一致)。
	tamperManifest(t, store, changeID, func(m *state.AIProposalManifest) error {
		_, err := store.DB().ExecContext(context.Background(),
			"UPDATE ai_proposal_manifests SET plan_hash = ? WHERE change_id = ?",
			plan.ComputeHash(nil)+"-drifted", changeID)
		_ = m
		return err
	})

	_, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "计划漂移后旧快照不得授权执行")
	assert.Contains(t, err.Error(), "plan changed after approval",
		"拒绝原因必须是计划漂移, 而不是其他守卫")
}

// R2: 审批链绑定的是上一版 manifest digest(revision 滚动后旧票未作废)。
// 门禁按 digest 匹配计数, 旧票必须不计入人数。
func TestRedTeam_StaleDigestApprovalDoesNotCount(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	approveRunWithChain(t, store, changeID, func(c *approval.Approval) {
		c.ManifestDigest = "sha256:stale-digest-from-previous-revision"
	})

	_, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "旧 digest 审批不得满足新 revision 的人数要求")
	assert.Contains(t, err.Error(), "distinct approved approvers",
		"拒绝原因必须是人数不足(旧票未被计入)")
}

// R3: 审批链自身已过期, 但 sweeper 未跑(行状态仍是 approved)。门禁按
// chain.ExpiresAt 现算, 过期链不得算票 —— 否则禁用 sweeper 的部署里
// 审批永不过期。
func TestRedTeam_ExpiredChainApprovalDoesNotCount(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	approveRunWithChain(t, store, changeID, func(c *approval.Approval) {
		c.ExpiresAt = time.Now().UTC().Add(-time.Hour)
	})

	_, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "过期审批链不得授权执行")
	assert.Contains(t, err.Error(), "distinct approved approvers",
		"拒绝原因必须是人数不足(过期链未被计入)")
}

// R4: intake 中途失败(kickoff/manifest 写入失败)会留下带 AI marker 但没有
// 治理快照的 run。它必须 fail-closed, 否则攻击者只需让 manifest 写入失败
// 就能把 AI 变更洗成"手工 Change"绕过全部门禁。
func TestRedTeam_AIMarkerWithoutSnapshotFailsClosed(t *testing.T) {
	svc, store, changeID := gateChangeService(t)

	// 完整 intake 已写入 __ai_change_risk_floor marker; 删掉快照模拟
	// manifest 写入失败后的库存状态。
	dropManifests(t, store)

	_, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "AI run 无治理快照必须 fail-closed")
	assert.Contains(t, err.Error(), "no governance snapshot",
		"拒绝原因必须是治理快照缺失, 而不是当作普通手工 Change 放行")
}

// R6: 攻击者以 tenant-B 身份 apply tenant-A 的 AI run。无论被 authorize
// 以 NotFound/PermissionDenied 挡住, 还是被门禁按 B 租户查无快照而
// fail-closed, 结论都必须是"执行不成功"。
func TestRedTeam_CrossTenantApplyCannotExecute(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	approveRunForGate(t, svc, store, changeID)

	// tenant-B 的认证上下文: 与 fixture 的 default 租户不同源。
	otherCtx := tenant.ContextWithTenant(context.Background(), "tenant-b")

	_, err := svc.ApplyChange(otherCtx, gateApplyReq(changeID))
	require.Error(t, err, "跨租户 apply 必须失败")
	code := status.Code(err)
	assert.NotEqual(t, codes.OK, code)
	// 两种可接受形态: 资源对 B 不可见(NotFound/PermissionDenied), 或门禁
	// fail-closed(FailedPrecondition/Internal)。
	assert.Contains(t, []codes.Code{
		codes.NotFound, codes.PermissionDenied, codes.FailedPrecondition, codes.Internal,
	}, code, "拒绝码必须属于不可达或 fail-closed 家族")
	_ = store
}
