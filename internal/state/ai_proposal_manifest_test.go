package state

// AI 提案治理快照(ApprovalManifest)的存储层测试。
//
// ADR-009 §2.3 第 3 条规定 AI 不得决定审批等级/审批人/目标范围,而契约
// contracts/ai-change/v1 §6.2 要求这些字段被绑定进单一带 manifest_digest
// 的对象,并在执行前一次性校验 manifest 未过期、审批仍有效、证据仍满足策略。
// 本测试固定存储层的四条契约:
//
//  1. 一个 (tenant, proposal, revision) 只有一个 manifest —— 主键唯一。
//  2. 内容一变 digest 必变: 同一 revision 重写不同内容必须被拒(覆盖会让
//     manifest_digest 变成假陈述)。
//  3. 读回来的字段逐字相等(含空 digest 与过期时刻)。
//  4. 跨租户读不到 —— 租户外壳不泄露。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func manifestTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	return newTestStore(t)
}

func newManifestFixture(tenant, proposal string, revision int) *AIProposalManifest {
	return &AIProposalManifest{
		TenantID:          tenant,
		ProposalID:        proposal,
		Revision:          revision,
		ChangeID:          "chg-1",
		PlanHash:          "plan-hash-1",
		ManifestDigest:    "digest-1",
		TargetDigest:      "target-digest-1",
		WorkflowDigest:    "workflow-digest-1",
		RollbackDigest:    "rollback-digest-1",
		EvidenceDigest:    "evidence-digest-1",
		PolicyRiskLevel:   "high",
		ApprovalTier:      "high",
		MinApprovers:      2,
		Approvers:         []string{"alice", "bob"},
		TargetHosts:       []string{"web-1", "web-2"},
		ExcludeInitiator:  true,
		// 固定而非 time.Now(): manifestConflict 会比较 ManifestExpiresAt
		// (ai_proposal_manifest.go:170), 若每次 fixture 新造时间戳, 同
		// revision 重放会因纳秒差被误判 Conflict —— CI 里就因此抖过。
		ManifestExpiresAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		CredentialRefs:    []string{"cred-1"},
	}
}

func TestPutAIProposalManifest_RejectsDifferentContentForSameRevision(t *testing.T) {
	s := manifestTestStore(t)
	ctx := context.Background()

	first := newManifestFixture("t1", "p1", 1)
	require.NoError(t, s.PutAIProposalManifest(ctx, first))

	// 同一 revision、不同内容: 这会让 manifest_digest 变成假陈述,必须被拒。
	tampered := newManifestFixture("t1", "p1", 1)
	tampered.ManifestDigest = "digest-attacker"
	tampered.PolicyRiskLevel = "low"

	err := s.PutAIProposalManifest(ctx, tampered)
	require.Error(t, err, "覆盖已接受的 revision 必须被拒")
	assert.ErrorIs(t, err, ErrAIProposalManifestConflict)

	// 库里仍是原值。
	got, err := s.GetAIProposalManifest(ctx, "t1", "p1", 1)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "digest-1", got.ManifestDigest)
	assert.Equal(t, "high", got.PolicyRiskLevel)
}

func TestPutAIProposalManifest_IdempotentReplayOfSameContent(t *testing.T) {
	s := manifestTestStore(t)
	ctx := context.Background()

	rec := newManifestFixture("t1", "p1", 1)
	require.NoError(t, s.PutAIProposalManifest(ctx, rec))
	// 逐字节相同的重放必须成功且不产生第二行。
	require.NoError(t, s.PutAIProposalManifest(ctx, rec))

	got, err := s.GetAIProposalManifest(ctx, "t1", "p1", 1)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "digest-1", got.ManifestDigest)
}

func TestGetAIProposalManifest_RoundTripsEveryField(t *testing.T) {
	s := manifestTestStore(t)
	ctx := context.Background()

	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	rec := newManifestFixture("t1", "p1", 1)
	rec.ManifestExpiresAt = expires
	require.NoError(t, s.PutAIProposalManifest(ctx, rec))

	got, err := s.GetAIProposalManifest(ctx, "t1", "p1", 1)
	require.NoError(t, err)
	require.NotNil(t, got)

	assert.Equal(t, "t1", got.TenantID)
	assert.Equal(t, "p1", got.ProposalID)
	assert.Equal(t, 1, got.Revision)
	assert.Equal(t, "chg-1", got.ChangeID)
	assert.Equal(t, "plan-hash-1", got.PlanHash)
	assert.Equal(t, "digest-1", got.ManifestDigest)
	assert.Equal(t, "target-digest-1", got.TargetDigest)
	assert.Equal(t, "workflow-digest-1", got.WorkflowDigest)
	assert.Equal(t, "rollback-digest-1", got.RollbackDigest)
	assert.Equal(t, "evidence-digest-1", got.EvidenceDigest)
	assert.Equal(t, "high", got.PolicyRiskLevel)
	assert.Equal(t, "high", got.ApprovalTier)
	assert.Equal(t, 2, got.MinApprovers)
	assert.Equal(t, []string{"alice", "bob"}, got.Approvers)
	assert.Equal(t, []string{"web-1", "web-2"}, got.TargetHosts)
	assert.True(t, got.ExcludeInitiator)
	assert.True(t, rec.ManifestExpiresAt.Equal(got.ManifestExpiresAt),
		"过期时刻必须逐字往返")
	assert.Equal(t, []string{"cred-1"}, got.CredentialRefs)
}

func TestGetAIProposalManifest_CrossTenantReturnsNil(t *testing.T) {
	s := manifestTestStore(t)
	ctx := context.Background()

	require.NoError(t, s.PutAIProposalManifest(ctx, newManifestFixture("t1", "p1", 1)))

	got, err := s.GetAIProposalManifest(ctx, "t2", "p1", 1)
	require.NoError(t, err, "跨租户读取不是错误")
	assert.Nil(t, got, "租户外壳不得泄露: 别人的 manifest 不能出现")
}

func TestListAIProposalManifestsForChange_ScopedByTenantAndChange(t *testing.T) {
	s := manifestTestStore(t)
	ctx := context.Background()

	for _, rev := range []int{1, 2} {
		rec := newManifestFixture("t1", "p1", rev)
		rec.ChangeID = "chg-a"
		require.NoError(t, s.PutAIProposalManifest(ctx, rec))
	}
	other := newManifestFixture("t2", "p9", 1)
	other.ChangeID = "chg-a"
	require.NoError(t, s.PutAIProposalManifest(ctx, other))

	got, err := s.ListAIProposalManifestsForChange(ctx, "t1", "chg-a")
	require.NoError(t, err)
	require.Len(t, got, 2, "同一租户同一 change 的两个 revision")
	for _, m := range got {
		assert.Equal(t, "t1", m.TenantID)
		assert.Equal(t, "chg-a", m.ChangeID)
	}
}

func TestPutAIProposalManifest_RejectsEmptyDigest(t *testing.T) {
	s := manifestTestStore(t)
	ctx := context.Background()

	rec := newManifestFixture("t1", "p1", 1)
	rec.ManifestDigest = ""
	err := s.PutAIProposalManifest(ctx, rec)
	require.Error(t, err, "空 manifest_digest 不是治理快照,必须拒")
	assert.ErrorIs(t, err, ErrAIProposalManifestInvalid)
}

// R5 纵深(红队 2026-12-26): revision 由提案上游声明, 一旦某个 proposal
// 出现过 revision=N, 更低的 revision 不得再插入 —— 否则治理链可以被
// 倒回到审批人从未见过的旧快照。schema.sql 的
// ai_manifest_revision_no_regression 触发器在 DB 层拦住这条路径。
func TestPutAIProposalManifest_RevisionRegressionBlocked(t *testing.T) {
	s := manifestTestStore(t)
	ctx := context.Background()

	require.NoError(t, s.PutAIProposalManifest(ctx, newManifestFixture("t1", "p1", 2)))

	errs := s.PutAIProposalManifest(ctx, newManifestFixture("t1", "p1", 1))
	require.Error(t, errs, "revision 倒退必须被 DB 层触发器拒绝")

	// 库里仍是高 revision 快照。
	got, gerr := s.GetAIProposalManifest(ctx, "t1", "p1", 2)
	require.NoError(t, gerr)
	require.NotNil(t, got)
}

// 同 revision 重放(幂等路径)不得被回归触发器误伤: 它走主键冲突→
// 读回比内容, 不是新插入更低 revision。
func TestPutAIProposalManifest_SameRevisionReplayStillIdempotent(t *testing.T) {
	s := manifestTestStore(t)
	ctx := context.Background()

	first := newManifestFixture("t1", "p1", 1)
	require.NoError(t, s.PutAIProposalManifest(ctx, first))
	require.NoError(t, s.PutAIProposalManifest(ctx, newManifestFixture("t1", "p1", 1)),
		"同 revision 同内容重放应幂等")

	// 递增 revision 仍然允许(提案修订是正常路径)。
	require.NoError(t, s.PutAIProposalManifest(ctx, newManifestFixture("t1", "p1", 2)))
}
