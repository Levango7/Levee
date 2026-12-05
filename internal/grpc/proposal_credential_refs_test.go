package grpc

// AI 提案凭据引用(credential_refs)的测试。
//
// 契约 contracts/ai-change/v1 §6.2 要求 ApprovalManifest.credential_refs 是
// 不透明引用而非凭据材料, 但此前提案侧没有任何字段声明依赖, 于是 manifest
// 该字段恒为空 —— 一个执行过的变更不记录它消耗过哪些凭据。这个文件把缺口
// 补上: ProposedChange.CredentialRefs 让 producer 声明依赖, intake 解析校验
// 后写入 manifest。
//
// 三条契约:
//   1. 提案声明的引用必须真实存在于租户可见的 credential store, 否则拒绝
//      —— 审批不应基于"这个变更需要凭据 X" 而 X 不存在;
//   2. 引用只允许不透明 ID; 凭据材料永远不进 manifest(契约 ErrProposalSecret
//      已在 parse 前拦住, 这里固定 manifest 侧不会反向泄密);
//   3. 未声明引用的提案仍然合法 —— 空是有意义的 "该变更不依赖凭据"。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/state"
)

// proposalWithCredentialRefs 基于仓里 fixture 造一个带凭据引用的提案。
// 复用 proposalForTest 的时间整形, 只追加 CredentialRefs —— 与 fixture 的
// 既有字段调整保持一致, 避免两套时间逻辑漂移。
func proposalWithCredentialRefs(t *testing.T, refs []string) []byte {
	t.Helper()
	p := loadProposalFixture(t)
	now := time.Now().UTC()
	p.ProposalID = "proposal-cred-1"
	p.Revision = 1
	p.PreviousProposalID = ""
	p.TenantID = "default"
	p.IdempotencyKey = "proposal-cred-1-v1"
	p.Source.CreatedAt = now.Add(-time.Hour)
	p.ExpiresAt = now.Add(time.Hour)
	p.Inference.GeneratedAt = now.Add(-10 * time.Minute)
	p.Inference.Model.GeneratedAt = now.Add(-10 * time.Minute)
	for i := range p.Evidence {
		p.Evidence[i].ObservedAt = now.Add(-5 * time.Minute)
		p.Evidence[i].ExpiresAt = now.Add(30 * time.Minute)
	}
	p.ProposedChange.CredentialRefs = refs
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	return raw
}

func newCredentialForTest(t *testing.T, store state.Store, id, tenantID string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.CreateCredential(ctx, &state.Credential{
		ID:            id,
		Name:          id,
		Type:          "password",
		EncryptedData: []byte("encrypted-placeholder"),
		TenantID:      tenantID,
	}))
}

// errorsMention 报告 acc.Errors 里是否有错误项提到 s。AcceptAIProposal 把
// 治理失败写进错误项而非返回 error, 所以断言失败原因要看这里。
func errorsMention(acc *aichange.ProposalAcceptance, s string) bool {
	for _, item := range acc.Errors {
		if strings.Contains(item.Message, s) {
			return true
		}
	}
	return false
}

func loadManifestForCredentialTest(t *testing.T, store state.Store, changeID string) *state.AIProposalManifest {
	t.Helper()
	manifestStore, ok := store.(state.AIProposalManifestStore)
	require.True(t, ok, "测试 store 必须支持治理快照")
	list, err := manifestStore.ListAIProposalManifestsForChange(context.Background(), "default", changeID)
	require.NoError(t, err)
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

// TestAIProposalCredentialRefs_PersistedOnManifest: 声明了真实存在的凭据,
// manifest 必须带上这些引用。
func TestAIProposalCredentialRefs_PersistedOnManifest(t *testing.T) {
	store := newTestStore(t)
	newCredentialForTest(t, store, "cred-db-1", "default")
	newCredentialForTest(t, store, "cred-db-2", "default")
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)

	acc, err := svc.AcceptAIProposal(proposalContext(),
		proposalWithCredentialRefs(t, []string{"cred-db-1", "cred-db-2"}), "default")
	require.NoError(t, err)
	require.NotEmpty(t, acc.ChangeID)

	m := loadManifestForCredentialTest(t, store, acc.ChangeID)
	require.NotNil(t, m, "manifest 必须落库")
	assert.Equal(t, []string{"cred-db-1", "cred-db-2"}, m.CredentialRefs,
		"manifest 必须带上提案声明且已解析的凭据引用")
}

// TestAIProposalCredentialRefs_MissingCredentialRefused: 引用不存在的凭据
// 必须被拒, 且不写 manifest —— 审批不该建立在缺失的依赖上。
//
// AcceptAIProposal 不把治理失败当 error 冒泡; 它把提案留在 NeedsRepair 并把
// 原因写进 acc.Errors(与 intake 里 approval_missing 等失败同一模式)。所以断言
// 落在状态和错误项上, 而不是返回的 error 上。
func TestAIProposalCredentialRefs_MissingCredentialRefused(t *testing.T) {
	store := newTestStore(t)
	newCredentialForTest(t, store, "cred-real", "default")
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)

	acc, err := svc.AcceptAIProposal(proposalContext(),
		proposalWithCredentialRefs(t, []string{"cred-real", "cred-ghost"}), "default")
	require.NoError(t, err)
	require.NotNil(t, acc)
	require.Equal(t, aichange.AcceptanceNeedsRepair, acc.State, "引用不存在的凭据必须拒绝")
	assert.True(t, errorsMention(acc, "cred-ghost"),
		"错误信息必须点名缺失的凭据")
	assert.Nil(t, loadManifestForCredentialTest(t, store, acc.ChangeID),
		"被拒的提案不得留下 manifest")
}

// TestAIProposalCredentialRefs_CrossTenantRefused: 引用别的租户的凭据必须
// 被拒 —— 否则一个租户的提案可以引用另一个租户的凭据。
func TestAIProposalCredentialRefs_CrossTenantRefused(t *testing.T) {
	store := newTestStore(t)
	newCredentialForTest(t, store, "cred-other-tenant", "tenant-b")
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)

	acc, err := svc.AcceptAIProposal(proposalContext(),
		proposalWithCredentialRefs(t, []string{"cred-other-tenant"}), "default")
	require.NoError(t, err)
	require.NotNil(t, acc)
	require.Equal(t, aichange.AcceptanceNeedsRepair, acc.State, "跨租户引用凭据必须拒绝")
	assert.True(t, errorsMention(acc, "tenant"),
		"错误信息必须说明是跨租户")
	assert.Nil(t, loadManifestForCredentialTest(t, store, acc.ChangeID),
		"被拒的提案不得留下 manifest")
}

// TestAIProposalCredentialRefs_EmptyIsValid: 未声明引用的提案仍然合法,
// manifest 的引用为空 —— 空是 "不依赖凭据" 的有意义状态。
func TestAIProposalCredentialRefs_EmptyIsValid(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)

	acc, err := svc.AcceptAIProposal(proposalContext(),
		proposalForTest(t, "proposal-nocred", "proposal-nocred-v1", "default"), "default")
	require.NoError(t, err, "未声明凭据引用的提案必须合法")

	m := loadManifestForCredentialTest(t, store, acc.ChangeID)
	require.NotNil(t, m)
	assert.Empty(t, m.CredentialRefs, "未声明时 manifest 引用为空")
}
