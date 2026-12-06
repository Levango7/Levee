package grpc

// AI 提案治理快照的接线测试。
//
// internal/state 的存储层(PR #498)只提供"能存"；本测试固定何时存、存什么、
// 以及缺料时怎么办。三条契约：
//
//   1. 一个 revision 被接受后，manifest 必须落库(不是可选)，且携带治理快照
//      的全部输入(plan/targets/evidence 的 digest、确定性算出的审批等级与
//      审批人、目标集合、过期时刻)。
//   2. manifest 只能在 change_id 与 plan_hash 都已落库之后写入 —— 契约层
//      ValidateProposalAcceptance 已要求 manifest_digest 必须伴随
//      change_id + plan_hash，提前写入等于伪造治理快照。
//   3. 缺料时 fail-closed：没有 plan 就让提案停在 needs_repair，不写
//      manifest、不伪造 manifest_digest。
//
// 审批等级/审批人/目标全部来自确定性系统(dsl 编译 + PlanChange +
// proposalApprovalFloorIssue)，这正是 ADR-009 2.3(3)"AI 不得决定审批等级、
// 审批人、目标范围"在存储层的落点：fixture 里的 approvers [alice, bob] 与
// level high 会被逐项写进 manifest，而模型无法在 proposal 里改它们 ——
// 改了会被 proposalApprovalFloorIssue 拒绝。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/state"
)

// manifestStore 把 intake fixture 的 store 断言成支持治理快照的具体类型。
// newTestStore 给的是 state.Store 接口, 而 manifest 查询只在有该能力的实现上。
func manifestStore(t *testing.T, store state.Store) *state.SQLiteStore {
	t.Helper()
	concrete, ok := store.(*state.SQLiteStore)
	require.True(t, ok, "测试 store 必须是 SQLiteStore 才能查询 manifest")
	return concrete
}

// acceptanceManifest 读回同一租户下某个 revision 的治理快照。
func acceptanceManifest(t *testing.T, store *state.SQLiteStore, proposalID string, revision int) *state.AIProposalManifest {
	t.Helper()
	m, err := store.GetAIProposalManifest(context.Background(), "default", proposalID, revision)
	require.NoError(t, err)
	return m
}

// proposalsInChange 列出该 change 下的全部 manifest(用于"只有一个"断言)。
func manifestsForChange(t *testing.T, store *state.SQLiteStore, changeID string) []*state.AIProposalManifest {
	t.Helper()
	list, err := store.ListAIProposalManifestsForChange(context.Background(), "default", changeID)
	require.NoError(t, err)
	return list
}

// TestAcceptAIProposal_PersistsGovernanceManifest: intake 成功后 manifest
// 必须落库, 且携带治理快照的全部输入。
func TestAcceptAIProposal_PersistsGovernanceManifest(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	ms := manifestStore(t, store)
	raw := proposalForTest(t, "proposal-manifest-1", "proposal-manifest-1-v1", "default")

	acc, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(acc))
	require.NotEmpty(t, acc.PlanHash, "前提: 计划已落库")
	require.NotEmpty(t, acc.ChangeID, "前提: draft Change 已创建")

	m := acceptanceManifest(t, ms, acc.ProposalID, acc.Revision)
	require.NotNil(t, m, "intake 成功后 manifest 必须落库, 不是可选")

	assert.Equal(t, acc.ChangeID, m.ChangeID, "manifest 绑定的必须是本次保留的 Change")
	// run.PlanHash 是确定性计划哈希(\"v2:...\" 前缀), 而 acceptance.PlanHash
	// 是计划工件的内容 digest —— 两者是不同东西, 契约 §6.2 要求 manifest 绑定
	// 的是计划哈希本身。这里分别断言, 不把一个当成另一个。
	assert.NotEmpty(t, acc.PlanHash, "前提: acceptance 记录了计划工件 digest")
	assert.True(t, strings.HasPrefix(m.PlanHash, "v2:"), "manifest 绑定的必须是计划哈希, 不是工件 digest")
	assert.NotEmpty(t, m.WorkflowDigest, "workflow digest 必须覆盖编译后的工作流")
	assert.NotEmpty(t, m.ManifestDigest, "治理快照必须带 digest")
	assert.Equal(t, "high", m.PolicyRiskLevel, "风险等级来自确定性策略, 不由模型决定")
	assert.Equal(t, "high", m.ApprovalTier, "审批等级来自确定性策略, 不由模型决定")
	assert.Equal(t, []string{"alice", "bob"}, m.Approvers, "审批人必须是确定性算出的那两位")
	assert.NotEmpty(t, m.TargetHosts, "目标机必须已解析")
	assert.True(t, m.ManifestExpiresAt.After(time.Now().UTC().Add(-time.Minute)), "过期时刻必须有效")
	// 提案里没有凭据字段(凭据在 LEVEE 的 credential store), 因此快照不绑定
	// 任何凭据引用; 契约 §6.2 只允许不透明引用, 而这里如实记 \"无\"。
	assert.Empty(t, m.CredentialRefs, "本切片提案不含凭据, 快照不应编造引用")

	for _, approver := range m.Approvers {
		assert.False(t, strings.HasPrefix(approver, "service:"), "AI 提案的审批人必须是人")
	}
}

// TestAcceptAIProposal_ManifestIsIdempotent: 同一 payload 重放不得产生
// 第二个 manifest, 也不得报"内容冲突"。
func TestAcceptAIProposal_ManifestIsIdempotent(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	ms := manifestStore(t, store)
	raw := proposalForTest(t, "proposal-manifest-2", "proposal-manifest-2-v1", "default")

	first, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	second, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)

	assert.Equal(t, first.ChangeID, second.ChangeID, "重放返回同一个 Change")

	m1 := acceptanceManifest(t, ms, first.ProposalID, first.Revision)
	m2 := acceptanceManifest(t, ms, second.ProposalID, second.Revision)
	require.NotNil(t, m1)
	require.NotNil(t, m2)
	assert.Equal(t, m1.ManifestDigest, m2.ManifestDigest, "同一 payload 的快照 digest 必须相同")
	assert.Len(t, manifestsForChange(t, ms, first.ChangeID), 1, "只能有一个 manifest")
}

// TestAcceptAIProposal_NoPlanMeansNoManifest: 计划缺失时提案停在
// needs_repair 且不写 manifest —— 早于 plan 写入等于伪造治理快照。
func TestAcceptAIProposal_NoPlanMeansNoManifest(t *testing.T) {
	store := newTestStore(t)
	// nil engine: PlanChange 无从产生计划, 这是"缺料"路径。
	svc := NewChangeService(store, nil, nil, nil)
	ms := manifestStore(t, store)
	raw := proposalForTest(t, "proposal-manifest-3", "proposal-manifest-3-v1", "default")

	acc, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err, "缺料不是错误, 是诚实状态")
	require.NotNil(t, acc)
	assert.NotEqual(t, aichange.AcceptanceDraftCreated, acc.State, "没有计划不得宣称已建成 draft")

	m := acceptanceManifest(t, ms, acc.ProposalID, acc.Revision)
	assert.Nil(t, m, "计划缺失时不得写 manifest")
}

// TestAcceptAIProposal_ManifestBindsResolvedTargets: 目标必须是已解析目标,
// 与 PlanChange 使用的一致, 不是模型自由文本。
func TestAcceptAIProposal_ManifestBindsResolvedTargets(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	ms := manifestStore(t, store)
	raw := proposalForTest(t, "proposal-manifest-4", "proposal-manifest-4-v1", "default")

	acc, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)

	m := acceptanceManifest(t, ms, acc.ProposalID, acc.Revision)
	require.NotNil(t, m)
	// 目标以 host:port 形式解析(fixture 的 Target.address), 这与 PlanChange
	// 使用的是同一份已解析目标, 而不是 proposal 里的自由文本数组。
	assert.Equal(t, []string{"db03.prod.internal:3306"}, m.TargetHosts,
		"manifest 目标必须与 intake 解析出的已解析目标一致(fixture 的 target_scope)")
}
