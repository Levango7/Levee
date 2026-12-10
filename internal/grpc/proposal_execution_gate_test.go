package grpc

// AI 提案执行前治理门禁的测试。
//
// 契约 contracts/ai-change/v1 §6.2 末条要求: 执行前必须同时校验 manifest
// 未过期、审批仍有效、证据仍满足策略。ADR-009 §2.3(4) 规定 AI 不得跳过
// plan/approval/apply 任一阶段, §3 表把 L2 列为当前最高自动化等级 —— 本
// 门禁属于 L2 既有链路。
//
// 范围(已与产品确认): 只对走 AI intake 的 Change 生效, 判定方式是该
// change_id 在 ai_proposal_manifests 里有对应行; 没有行的 Change 一律放行,
// 存量部署与手工 Change 不受影响。
//
// 关于 AutoApprove: 本例 fixture 是 route=levee(高风险), 而 spec 门禁强制
// 高风险变更 auto_approve=false, 因此不能用 AutoApprove 绕过状态守卫 ——
// 测试必须建真实审批链, 让门禁成为唯一的拒绝点。

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
)

// gateEngine 同时提供 Plan 与 Run: intake 需要 Plan 编译草稿, apply 需要
// Run 执行。只给 Plan 的适配器会让 apply 在 engine 检查处失败, 掩盖门禁
// 自身的判断。
type gateEngine struct {
	planCalls int
	runCalls  int
}

func (e *gateEngine) adapter() *EngineAdapter {
	return &EngineAdapter{
		Plan: func(_ context.Context, changeID string, _ []string) (*pb.Plan, *StoredPlan, error) {
			e.planCalls++
			p := testPlan()
			raw, err := json.Marshal(p)
			if err != nil {
				return nil, nil, err
			}
			return &pb.Plan{ChangeId: changeID}, &StoredPlan{JSON: string(raw), Hash: plan.ComputeHash(p)}, nil
		},
		Run: func(_ context.Context, changeID string, _ bool, _ int32) (string, bool, string, error) {
			e.runCalls++
			return "gate-run-1", true, "completed", nil
		},
	}
}

// gateChangeService 造一个走完整 intake 的 service + store, 返回 change_id。
func gateChangeService(t *testing.T) (*ChangeService, *state.SQLiteStore, string) {
	t.Helper()
	rawStore := newTestStore(t)
	store, ok := rawStore.(*state.SQLiteStore)
	require.True(t, ok, "测试 store 必须是 SQLiteStore")
	engine := &gateEngine{}
	svc := NewChangeService(store, engine.adapter(), nil, nil)
	raw := proposalForTest(t, "gate-proposal-1", "gate-proposal-1-v1", "default")
	acc, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NotEmpty(t, acc.ChangeID, "intake 必须创建 Change")
	return svc, store, acc.ChangeID
}

// gateApplyReq 是执行请求; 不带 AutoApprove(高风险变更 spec 禁止)。
func gateApplyReq(changeID string) *pb.ApplyChangeRequest {
	return &pb.ApplyChangeRequest{ChangeId: changeID}
}

// approveRunForGate 建一条已批准的审批链并让 run 达到 approved 状态，使门禁
// 成为唯一的拒绝点。链必须绑定当前 manifest_digest + plan_hash，且链内
// 有两个不同 approver 的 approve 决策——门禁按去重决策数计数，不是按行数。
func approveRunForGate(t *testing.T, svc *ChangeService, store *state.SQLiteStore, changeID string) {
	t.Helper()
	m := manifestForChange(t, store, changeID)
	require.NotNil(t, m, "前提: 快照已落库, 审批才能绑定 digest")
	now := time.Now().UTC()
	chain := &approval.Approval{
		ID:             "gate-approval-1",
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
	sa, err := approval.StateApproval(chain)
	require.NoError(t, err)
	require.NoError(t, store.CreateApproval(context.Background(), sa))
	setRunStatus(t, store, changeID, runstatus.StatusApproved)
}

// dropManifests 删掉全部 manifest, 模拟"非 AI intake"或存量 Change。
func dropManifests(t *testing.T, store *state.SQLiteStore) {
	t.Helper()
	_, err := store.DB().ExecContext(context.Background(), "DELETE FROM ai_proposal_manifests")
	require.NoError(t, err)
}

// manifestForChange 读回该 change 的治理快照。
func manifestForChange(t *testing.T, store *state.SQLiteStore, changeID string) *state.AIProposalManifest {
	t.Helper()
	list, err := store.ListAIProposalManifestsForChange(context.Background(), "default", changeID)
	require.NoError(t, err)
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

// TestGateIntakePersistsManifestForChange 建立前提: intake 成功后 manifest
// 确实落库。没有这条, 后面的门禁测试分不清"门禁放行了"和"根本没有
// manifest 可校验"。
func TestGateIntakePersistsManifestForChange(t *testing.T) {
	_, store, changeID := gateChangeService(t)

	m := manifestForChange(t, store, changeID)
	require.NotNil(t, m, "intake 必须落库治理快照")
	assert.NotEmpty(t, m.ManifestDigest, "快照必须带 digest")
	assert.Equal(t, changeID, m.ChangeID, "快照绑定的必须是本次保留的 Change")
}

// TestApplyGate_NoManifestPassesThrough: 没有 manifest 的 Change 必须放行。
// 这是范围决策的落点 —— 门禁只对 AI intake 生效。
func TestApplyGate_NoManifestPassesThrough(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	dropManifests(t, store)
	// A manual/pre-upgrade Change has neither a manifest nor the AI risk-floor
	// marker. Clearing the marker keeps this test about the manual path; the
	// AI-origin-without-manifest case has its own refusal test.
	run, err := store.GetRun(context.Background(), changeID)
	require.NoError(t, err)
	run.Params = ""
	require.NoError(t, store.UpdateRun(context.Background(), run))
	setRunStatus(t, store, changeID, runstatus.StatusApproved)

	resp, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	assert.NoError(t, err, "没有 manifest 的 Change 不受门禁影响")
	assert.NotNil(t, resp)
}

// TestApplyGate_ExpiredManifestRefuses: manifest 过期不得执行, 且拒绝信息
// 必须让运维知道该重新审批。
func TestApplyGate_ExpiredManifestRefuses(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	approveRunForGate(t, svc, store, changeID)

	require.NotNil(t, manifestForChange(t, store, changeID), "前提: 快照已落库")
	_, err := store.DB().ExecContext(
		context.Background(),
		"UPDATE ai_proposal_manifests SET manifest_expires_at = ? WHERE change_id = ?",
		time.Now().UTC().Add(-time.Hour), changeID)
	require.NoError(t, err)

	_, err = svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "manifest 已过期不得执行")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "governance snapshot",
		"拒绝信息必须点名治理快照, 让运维知道该重新审批")
}

// TestApplyGate_ManifestStillValidPasses: 未过期、审批链满足最小审批数时放行。
func TestApplyGate_ManifestStillValidPasses(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	approveRunForGate(t, svc, store, changeID)

	require.NotNil(t, manifestForChange(t, store, changeID), "前提: 快照已落库")

	resp, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	assert.NoError(t, err, "治理链路完整的 AI 提案应放行")
	assert.NotNil(t, resp)
}
