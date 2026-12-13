package grpc

// LEV-P1-01: MySQL 复制延迟提案模板与编译路径。
//
// 计划文档 §4 要求 replica_switch 类提案在编译期满足两条 LEVEE 侧静态门槛
// （GTID 覆盖 / 目标只读 / relay 排空属于运行时前置, 已由
// internal/executor/modules/mysql 的 replicaSwitch 自身拒绝, 这里不重复）：
//
//  1. 无证据不编译 —— 引用 mysql.replica_switch 的提案必须携带至少一条
//     证据引用; "AI 说主库延迟了" 不是机器事实, 没有证据引用的切换提案
//     不得进入审批链（needs_repair, code=evidence_required）。
//  2. 候选/确认不满足拒绝 —— replica_switch 步骤必须声明非空 new_primary
//     与 confirm; 空候选或未确认的切换在编译期就是 needs_repair
//     （code=replica_template_incomplete）, 不该等到执行时才炸。
//
// 门槛只对使用 mysql.replica_switch 的工作流生效 —— 其他动作的提案不受
// 证据强制（那是 OPS-P1-01 证据包与 AI 侧的职责边界）。

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/dsl"
)

// replicaProposalForTest 基于仓里 fixture 造 replica_switch 提案。fixture
// 的 workflow_draft 本身就是 recover-orders-replica-lag 模板, 时间整形与
// proposalWithCredentialRefs 保持同一套, 避免两份时间逻辑漂移。
func replicaProposalForTest(t *testing.T, patch func(p *aichange.ChangeProposal)) []byte {
	t.Helper()
	p := loadProposalFixture(t)
	now := time.Now().UTC()
	p.ProposalID = "proposal-replica-1"
	p.Revision = 1
	p.PreviousProposalID = ""
	p.TenantID = "default"
	p.IdempotencyKey = "proposal-replica-1-v1"
	p.Source.CreatedAt = now.Add(-time.Hour)
	p.ExpiresAt = now.Add(time.Hour)
	p.Inference.GeneratedAt = now.Add(-10 * time.Minute)
	p.Inference.Model.GeneratedAt = now.Add(-10 * time.Minute)
	for i := range p.Evidence {
		p.Evidence[i].ObservedAt = now.Add(-5 * time.Minute)
		p.Evidence[i].ExpiresAt = now.Add(30 * time.Minute)
	}
	if patch != nil {
		patch(p)
	}
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	return raw
}

// acceptanceErrorCodes 收集 acc.Errors 的错误码, 供按 code 断言失败原因。
func acceptanceErrorCodes(acc *aichange.ProposalAcceptance) []string {
	codes := make([]string, 0, len(acc.Errors))
	for _, item := range acc.Errors {
		codes = append(codes, item.Code)
	}
	return codes
}

// TestAIProposalReplicaTemplate_NoEvidenceNotCompiled: replica_switch 提案
// 不带证据必须停在 needs_repair。契约 schema 已把 evidence 设为 required +
// minItems 1（change-proposal.schema.json）, 所以 parse 就是第一道防线;
// LEVEE 侧门槛（proposalReplicaTemplateIssue）是纵深防御, 保护绕过 parse
// 的直接调用方, 其 evidence_required 分支由下方纯函数单测覆盖。
func TestAIProposalReplicaTemplate_NoEvidenceNotCompiled(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)

	acc, err := svc.AcceptAIProposal(proposalContext(),
		replicaProposalForTest(t, func(p *aichange.ChangeProposal) { p.Evidence = nil }), "default")
	require.Error(t, err, "无证据提案在 schema 层就被拒绝, 不产生接受体")
	assert.Nil(t, acc)
}

// TestAIProposalReplicaTemplate_EmptyCandidateRefused: new_primary 为空
// 意味着没有候选新主 —— 编译期即 needs_repair, 不留给运行时。
func TestAIProposalReplicaTemplate_EmptyCandidateRefused(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)

	acc, err := svc.AcceptAIProposal(proposalContext(),
		replicaProposalForTest(t, func(p *aichange.ChangeProposal) {
			p.ProposedChange.WorkflowDraft = strings.Replace(
				p.ProposedChange.WorkflowDraft,
				`new_primary: "{{input.new_primary}}"`, `new_primary: ""`, 1)
		}), "default")
	require.NoError(t, err)
	require.NotNil(t, acc)
	require.Equal(t, aichange.AcceptanceNeedsRepair, acc.State,
		"空候选的 replica_switch 必须拒绝")
	assert.Contains(t, acceptanceErrorCodes(acc), "replica_template_incomplete",
		"错误码必须点名模板不完整")
	assert.Nil(t, loadManifestForCredentialTest(t, store, acc.ChangeID),
		"被拒的提案不得留下治理 manifest")
}

// TestAIProposalReplicaTemplate_CompleteTemplateCompiles: 证据齐、候选与
// confirm 声明完整的模板提案照常编译 —— 门槛不拦合法提案。
func TestAIProposalReplicaTemplate_CompleteTemplateCompiles(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)

	acc, err := svc.AcceptAIProposal(proposalContext(),
		replicaProposalForTest(t, nil), "default")
	require.NoError(t, err)
	require.NotNil(t, acc)
	require.NotEqual(t, aichange.AcceptanceNeedsRepair, acc.State,
		"完整的 replica 模板提案必须通过编译: %v", acceptanceErrorCodes(acc))
	assert.NotNil(t, loadManifestForCredentialTest(t, store, acc.ChangeID),
		"通过编译的提案必须留下治理 manifest")
}

// replicaGateWorkflow 构造最小 replica_switch 工作流 AST, 供纯函数单测。
func replicaGateWorkflow(args map[string]any) *dsl.Workflow {
	return &dsl.Workflow{Steps: []dsl.Step{
		{Name: "switch-primary", Module: "mysql", Action: "replica_switch", Args: args},
	}}
}

// TestAIProposalReplicaTemplateGate_ScopedToReplicaSwitch: 门槛纯函数只对
// 使用 mysql.replica_switch 的工作流生效 —— 其他动作即使无证据也不归它管
// （那是证据包/AI 侧职责, 不是 LEVEE 编译期的普遍证据强制）。
func TestAIProposalReplicaTemplateGate_ScopedToReplicaSwitch(t *testing.T) {
	nonReplica := &dsl.Workflow{Steps: []dsl.Step{
		{Name: "restart", Module: "pkg", Action: "restart"},
	}}
	assert.Nil(t, proposalReplicaTemplateIssue(nonReplica, &aichange.ChangeProposal{}),
		"非 replica_switch 工作流不触发模板门槛")

	assert.Nil(t, proposalReplicaTemplateIssue(nil, nil), "空输入必须安全返回")
}

// TestAIProposalReplicaTemplateGate_EvidenceRequired: 门槛自身的无证据拒绝
// （纵深防御分支, e2e 由 schema minItems 兜底）。
func TestAIProposalReplicaTemplateGate_EvidenceRequired(t *testing.T) {
	issue := proposalReplicaTemplateIssue(
		replicaGateWorkflow(map[string]any{"new_primary": "mysql-b", "confirm": "yes"}),
		&aichange.ChangeProposal{})
	require.NotNil(t, issue, "replica_switch 无证据必须被门槛拒绝")
	assert.Equal(t, "evidence_required", issue.Code)
}

// TestAIProposalReplicaTemplateGate_CompletePasses: 证据与候选/确认齐全时
// 纯函数放行。
func TestAIProposalReplicaTemplateGate_CompletePasses(t *testing.T) {
	issue := proposalReplicaTemplateIssue(
		replicaGateWorkflow(map[string]any{"new_primary": "mysql-b", "confirm": "yes"}),
		&aichange.ChangeProposal{Evidence: []aichange.EvidenceRef{{EvidenceID: "ev-1"}}})
	assert.Nil(t, issue, "完整的 replica 模板必须放行")
}
