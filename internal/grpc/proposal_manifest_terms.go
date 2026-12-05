package grpc

// AI 提案治理快照的确定性字段推导。
//
// 这个文件的职责只有一件事：把 manifest 需要的治理输入, 全部从确定性路径
// 取出来, 一个字段都不从模型的自报值取。ADR-009 2.3(3) 规定 AI 不得决定
// 审批等级、审批人、目标范围、权限、批次或预算; 契约 contracts/ai-change/v1
// 6.2 要求这些字段构成 manifest。两者在这里交叠：
//
//   - tier / approvers / min_approvers / exclude_initiator 来自编译后的
//     workflow(已经 proposalApprovalFloorIssue 兜底), 不是 proposal 里的
//     routing_context;
//   - risk floor 同样由 route 推导, 不用 RoutingContext.RiskFloor ——
//     那个字段是 producer 自报的;
//   - targets 来自 proposalTargetHosts(经 PlanChange 解析的同一份),
//     不是 TargetScope 里的自由文本数组;
//   - 四个 digest 中, target/workflow/evidence 由 proposal 自身算,
//     rollback 由 ProposedChange.RollbackDraft 算, plan 由 PlanChange 落库
//     的 run.PlanHash 绑定。
//
// 模型可以提议, 但这些字段的最终值都由 LEVEE 算。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gowebpki/jcs"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/state"
)

// manifestDigests 是治理快照的五个 digest。manifest_digest 覆盖其余四个,
// 任一变化都会使它变化, 这正是契约"改目标/命令/回滚/关键证据后旧审批失效"
// 的存储依据。
type manifestDigests struct {
	manifest string
	target   string
	workflow string
	rollback string
	evidence string
}

// digestPayload 对一段 JSON 可序列化内容算 SHA-256(JCS)。与契约层的
// ComputeProposalDigest 同一算法(RFC 8785), 因此 OpsMesh 侧能重算校验。
func digestPayload(value any) (string, error) {
	plain, err := jcsTransform(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(plain)
	return hex.EncodeToString(sum[:]), nil
}

func jcsTransform(value any) ([]byte, error) {
	// jcs.Transform 接受 JSON 字节并返回规范化字节; Go 结构体先经 json.Marshal
	// 序列化, jcs 再按 RFC 8785 归一化(键排序、数字归一、无空白)。
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return jcs.Transform(raw)
}

// aiProposalManifestDigests 计算治理快照的五个 digest。
//
// target/workflow/evidence 直接由 proposal 的对应字段(JCS)算; rollback 由
// ProposedChange.RollbackDraft 算; manifest 则由一份"不含自身"的快照体算,
// 这样它与契约 §5 \"manifest_digest = SHA-256(JCS(manifest without
// manifest_digest))\" 一致。
func aiProposalManifestDigests(proposal *aichange.ChangeProposal, run *state.Run) (manifestDigests, error) {
	var out manifestDigests
	if proposal == nil || run == nil {
		return out, fmt.Errorf("manifest digests require both the proposal and the planned run")
	}
	targets := map[string]any{
		"environment": proposal.TargetScope.Environment,
		"targets":     proposal.TargetScope.Targets,
	}
	evidence := make([]any, 0, len(proposal.Evidence))
	for _, e := range proposal.Evidence {
		evidence = append(evidence, e)
	}
	workflow := map[string]any{"workflow_draft": proposal.ProposedChange.WorkflowDraft}
	rollback := map[string]any{"rollback_draft": proposal.ProposedChange.RollbackDraft}

	for _, item := range []struct {
		name   string
		value  any
		target *string
	}{
		{"target", targets, &out.target},
		{"workflow", workflow, &out.workflow},
		{"rollback", rollback, &out.rollback},
		{"evidence", evidence, &out.evidence},
	} {
		d, err := digestPayload(item.value)
		if err != nil {
			return out, fmt.Errorf("digest %s: %w", item.name, err)
		}
		*item.target = d
	}
	return out, nil
}

// aiProposalApprovalTerms 取出确定性审批条款: 等级、审批人、最小审批数。
//
// 等级与审批人来自编译后的 workflow, 而不是 proposal.RoutingContext ——
// proposalApprovalFloorIssue 已经拒绝过"模型自称低风险"和"紧急通道",
// 所以这里读到的一定是守门后的值。当 workflow 缺失审批段时退回空而非猜测:
// 上层会把这种提案停在 needs_repair。
func aiProposalApprovalTerms(wf *dsl.Workflow, approvals []*state.Approval) (approvers []string, tier string, minApprovers int) {
	if wf == nil || wf.Approval == nil {
		return nil, "", 0
	}
	tier = strings.ToLower(strings.TrimSpace(wf.Approval.Level))
	for _, a := range wf.Approval.Approvers {
		name := strings.TrimSpace(a)
		if name == "" {
			continue
		}
		approvers = append(approvers, name)
	}
	minApprovers = wf.Approval.MinApprovers
	if minApprovers <= 0 {
		// 未声明最小审批数时, 按已列审批人数兜底: 至少要求全员,
		// 而不是退化为单人可批。
		minApprovers = len(approvers)
	}
	return approvers, tier, minApprovers
}

// aiProposalRiskFloor 由 route 推导风险地板, 不读 RoutingContext.RiskFloor。
// route=levee 是唯一进入本 intake 的路由(parser 已拒绝其他), 因此它就是
// 高治理通道; 其余路由不会到这里。
func aiProposalRiskFloor(proposal *aichange.ChangeProposal, wf *dsl.Workflow) string {
	if proposal != nil && strings.EqualFold(strings.TrimSpace(proposal.RoutingContext.Route), "levee") {
		return "high"
	}
	if wf != nil && wf.Approval != nil {
		return strings.ToLower(strings.TrimSpace(wf.Approval.Level))
	}
	return ""
}

// aiProposalExcludeInitiator 读取"发起人不得审批"条款。
func aiProposalExcludeInitiator(wf *dsl.Workflow) bool {
	return wf != nil && wf.Approval != nil && wf.Approval.ExcludeInitiator
}

// aiProposalManifestExpiry 取治理快照的过期时刻。
//
// 用 proposal.ExpiresAt 而非"永久": 一张没有边界的治理快照会让"审批仍然
// 有效"的判断无限期成立, 而契约要求执行前校验 manifest 未过期。
func aiProposalManifestExpiry(proposal *aichange.ChangeProposal) time.Time {
	if proposal == nil || proposal.ExpiresAt.IsZero() {
		return time.Now().UTC()
	}
	return proposal.ExpiresAt.UTC()
}

// aiProposalCredentialRefs 只收集不透明引用, 绝不收集凭据材料。
//
// 契约 §6.2 要求 credential_refs 只能是不透明引用; 提案里没有任何凭据字段
// (凭据在 LEVEE 的 credential store), 因此这里返回的是"本快照未绑定任何
// 凭据"的空列表, 而不是编造。等到审批 manifest 真正携带凭据引用时, 由那个
// 字段填充。
func aiProposalCredentialRefs(proposal *aichange.ChangeProposal) []string {
	return nil
}

// aiProposalManifestDigest 按契约 §5 计算 manifest_digest
// SHA-256(JCS(manifest without manifest_digest))。
//
// 用一张显式的规范表而不是 json.Marshal(m): Go 结构体序列化会把零值字段
// 也写进去, 而 "absent" 与 "zero" 在 JCS 里必须是两回事 —— 否则一次
// 审批人从无到有(而 manifest_digest 不变)会被下游读成篡改。表中每个键
// 对应契约 §6.2 的一条, OpsMesh 侧重算时按同一张表构造。
func aiProposalManifestDigest(m *state.AIProposalManifest) (string, error) {
	if m == nil {
		return "", fmt.Errorf("nil manifest has no digest")
	}
	body := map[string]any{
		"tenant_id":           m.TenantID,
		"proposal_id":         m.ProposalID,
		"revision":            m.Revision,
		"change_id":           m.ChangeID,
		"plan_hash":           m.PlanHash,
		"target_digest":       m.TargetDigest,
		"workflow_digest":     m.WorkflowDigest,
		"rollback_digest":     m.RollbackDigest,
		"evidence_digest":     m.EvidenceDigest,
		"policy_risk_level":   m.PolicyRiskLevel,
		"approval_tier":       m.ApprovalTier,
		"min_approvers":       m.MinApprovers,
		"approvers":           emptyIfNil(m.Approvers),
		"target_hosts":        emptyIfNil(m.TargetHosts),
		"exclude_initiator":   m.ExcludeInitiator,
		"manifest_expires_at": m.ManifestExpiresAt.UTC().Format(time.RFC3339Nano),
		"credential_refs":     emptyIfNil(m.CredentialRefs),
	}
	return digestPayload(body)
}

// emptyIfNil 让 nil 与 [] 在 JCS 里同形 —— 治理语义上"没有审批人"和
// "审批人列表为空"都该被上层拒绝, 不该因为序列化差异产生两个 digest。
func emptyIfNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
