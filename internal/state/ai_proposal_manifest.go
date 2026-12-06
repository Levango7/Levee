package state

// AI 提案治理快照(ApprovalManifest)的存储层。
//
// ADR-009 §2.3 第 3 条规定 AI 不得决定审批等级、审批人、目标范围、权限、
// 批次或预算；契约 contracts/ai-change/v1 §6.2 要求这些由确定性系统算出的
// 字段被绑定进单一带 manifest_digest 的对象，并让执行前能一次性校验
// "manifest 未过期 + 审批仍有效 + 证据仍满足策略"。
//
// 这个表不是第二个审批状态机：审批仍由 runs/approvals 承载，manifest 只回答
// "这个提案进入执行时，治理链的确定性快照是什么"。digest 的四个分量
// (target/workflow/rollback/evidence) 任一变化都会使 manifest_digest 变化，
// 因此"改目标/命令/回滚/关键证据后旧审批失效"由 plan_hash + 本快照共同保证。
//
// 覆盖语义：同一 (tenant, proposal_id, revision) 只接受一次 manifest。
// 逐字节相同的重放成功(幂等)；任何内容差异都返回 ErrAIProposalManifestConflict
// —— 覆盖会让 manifest_digest 变成假陈述，而假陈述比失败更糟。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ErrAIProposalManifestConflict 表示同一 revision 已被不同内容接受。
var ErrAIProposalManifestConflict = errors.New("ai proposal manifest conflicts with an accepted revision")

// ErrAIProposalManifestInvalid 表示 manifest 缺少治理快照的必要字段。
var ErrAIProposalManifestInvalid = errors.New("ai proposal manifest is invalid")

// AIProposalManifest 是一条 AI 提案 revision 的治理快照。
//
// Approvers / TargetHosts 以 []string 暴露，JSON 序列化是存储层细节：调用方
// 逐项校验（例如拒绝 `service:` 前缀审批人），不该跟转义打交道。
type AIProposalManifest struct {
	TenantID          string
	ProposalID        string
	Revision          int
	ChangeID          string
	PlanHash          string
	ManifestDigest    string
	TargetDigest      string
	WorkflowDigest    string
	RollbackDigest    string
	EvidenceDigest    string
	PolicyRiskLevel   string
	ApprovalTier      string
	MinApprovers      int
	Approvers         []string
	TargetHosts       []string
	ExcludeInitiator  bool
	ManifestExpiresAt time.Time
	CredentialRefs    []string
}

// AIProposalManifestStore 是可选的耐久 AI 提案治理快照能力。
type AIProposalManifestStore interface {
	// GetAIProposalManifest 读取一条。跨租户返回 (nil, nil)：租户外壳
	// 不得被一次查询泄露。
	GetAIProposalManifest(ctx context.Context, tenantID, proposalID string, revision int) (*AIProposalManifest, error)
	// PutAIProposalManifest 只在内容一致时幂等重放；内容冲突返回
	// ErrAIProposalManifestConflict；缺 digest 返回
	// ErrAIProposalManifestInvalid。
	PutAIProposalManifest(ctx context.Context, manifest *AIProposalManifest) error
	// ListAIProposalManifestsForChange 列出同一 change 的全部 revision
	// 快照，按 revision 升序。
	ListAIProposalManifestsForChange(ctx context.Context, tenantID, changeID string) ([]*AIProposalManifest, error)
}

const aiProposalManifestColumns = `tenant_id, proposal_id, revision, change_id, plan_hash,
	manifest_digest, target_digest, workflow_digest, rollback_digest, evidence_digest,
	policy_risk_level, approval_tier, min_approvers, approvers_json, target_hosts_json,
	exclude_initiator, manifest_expires_at, credential_refs_json`

func scanAIProposalManifest(scanner interface{ Scan(...interface{}) error }) (*AIProposalManifest, error) {
	var m AIProposalManifest
	var excludeInt int
	var approversJSON, targetHostsJSON, credentialRefsJSON string
	err := scanner.Scan(
		&m.TenantID, &m.ProposalID, &m.Revision, &m.ChangeID, &m.PlanHash,
		&m.ManifestDigest, &m.TargetDigest, &m.WorkflowDigest, &m.RollbackDigest, &m.EvidenceDigest,
		&m.PolicyRiskLevel, &m.ApprovalTier, &m.MinApprovers, &approversJSON, &targetHostsJSON,
		&excludeInt, &m.ManifestExpiresAt, &credentialRefsJSON,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.ExcludeInitiator = excludeInt != 0
	m.Approvers = decodeStringArray(approversJSON)
	m.TargetHosts = decodeStringArray(targetHostsJSON)
	m.CredentialRefs = decodeStringArray(credentialRefsJSON)
	return &m, nil
}

// decodeStringArray 把存储层的 JSON 数组文本还原为切片。空串或非法 JSON
// 返回空切片而非错误：一个空列表和一个坏列表在治理语义上同样表示"没有"，
// 而坏 JSON 是写入侧的缺陷，不该让读取侧连带失败。
func decodeStringArray(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return nil
	}
	return out
}

// encodeStringArray 把切片编码为 JSON 数组文本。nil 与空切片都编码为
// "[]"，让 "没有审批人" 和 "审批人列表为空" 在存储层不可区分——它们
// 都该被上层拒绝。
func encodeStringArray(in []string) string {
	out := in
	if out == nil {
		out = []string{}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func validateAIProposalManifest(m *AIProposalManifest) error {
	if m == nil || m.TenantID == "" || m.ProposalID == "" {
		return ErrAIProposalManifestInvalid
	}
	if m.Revision < 1 {
		return ErrAIProposalManifestInvalid
	}
	if m.ManifestDigest == "" || m.PlanHash == "" || m.ChangeID == "" {
		return ErrAIProposalManifestInvalid
	}
	return nil
}

func excludeInitFlag(b bool) int {
	if b {
		return 1
	}
	return 0
}

// manifestConflict 判断两条记录是否内容一致（digest 字段逐项比对）。
// 切片逐项比，不用序列化后字符串比：["a","b"] 与 ["b","a"] 在治理语义
// 下是不同的审批人顺序，必须视为冲突。
func manifestConflict(existing, incoming *AIProposalManifest) bool {
	if existing == nil || incoming == nil {
		return false
	}
	return existing.ManifestDigest != incoming.ManifestDigest ||
		existing.PlanHash != incoming.PlanHash ||
		existing.TargetDigest != incoming.TargetDigest ||
		existing.WorkflowDigest != incoming.WorkflowDigest ||
		existing.RollbackDigest != incoming.RollbackDigest ||
		existing.EvidenceDigest != incoming.EvidenceDigest ||
		existing.PolicyRiskLevel != incoming.PolicyRiskLevel ||
		existing.ApprovalTier != incoming.ApprovalTier ||
		existing.MinApprovers != incoming.MinApprovers ||
		!stringSlicesEqual(existing.Approvers, incoming.Approvers) ||
		!stringSlicesEqual(existing.TargetHosts, incoming.TargetHosts) ||
		!stringSlicesEqual(existing.CredentialRefs, incoming.CredentialRefs) ||
		existing.ExcludeInitiator != incoming.ExcludeInitiator ||
		!existing.ManifestExpiresAt.Equal(incoming.ManifestExpiresAt)
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *SQLiteStore) GetAIProposalManifest(ctx context.Context, tenantID, proposalID string, revision int) (*AIProposalManifest, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+aiProposalManifestColumns+` FROM ai_proposal_manifests
		 WHERE tenant_id = ? AND proposal_id = ? AND revision = ?`,
		tenantID, proposalID, revision)
	return scanAIProposalManifest(row)
}

func (s *SQLiteStore) PutAIProposalManifest(ctx context.Context, m *AIProposalManifest) error {
	if err := validateAIProposalManifest(m); err != nil {
		return err
	}
	// 先读后写，用 RowsAffected 判并行竞争，与仓内 ai_proposal_acceptances 同一模式。
	existing, err := scanAIProposalManifest(s.db.QueryRowContext(ctx,
		`SELECT `+aiProposalManifestColumns+` FROM ai_proposal_manifests
		 WHERE tenant_id = ? AND proposal_id = ? AND revision = ?`,
		m.TenantID, m.ProposalID, m.Revision))
	if err != nil {
		return err
	}
	if existing != nil {
		if manifestConflict(existing, m) {
			return ErrAIProposalManifestConflict
		}
		return nil
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO ai_proposal_manifests
		 (tenant_id, proposal_id, revision, change_id, plan_hash, manifest_digest,
		  target_digest, workflow_digest, rollback_digest, evidence_digest,
		  policy_risk_level, approval_tier, min_approvers, approvers_json, target_hosts_json,
		  exclude_initiator, manifest_expires_at, credential_refs_json, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)`,
		m.TenantID, m.ProposalID, m.Revision, m.ChangeID, m.PlanHash, m.ManifestDigest,
		m.TargetDigest, m.WorkflowDigest, m.RollbackDigest, m.EvidenceDigest,
		m.PolicyRiskLevel, m.ApprovalTier, m.MinApprovers,
		encodeStringArray(m.Approvers), encodeStringArray(m.TargetHosts),
		excludeInitFlag(m.ExcludeInitiator), m.ManifestExpiresAt.UTC(),
		encodeStringArray(m.CredentialRefs))
	if err != nil {
		return err
	}
	if n, rerr := result.RowsAffected(); rerr == nil && n == 0 {
		// 并行写入已抢先:读回来判断内容是否一致。
		if existing, gerr := scanAIProposalManifest(s.db.QueryRowContext(ctx,
			`SELECT `+aiProposalManifestColumns+` FROM ai_proposal_manifests
			 WHERE tenant_id = ? AND proposal_id = ? AND revision = ?`,
			m.TenantID, m.ProposalID, m.Revision)); gerr == nil && existing != nil {
			if manifestConflict(existing, m) {
				return ErrAIProposalManifestConflict
			}
			return nil
		}
	}
	return nil
}

func (s *SQLiteStore) ListAIProposalManifestsForChange(ctx context.Context, tenantID, changeID string) ([]*AIProposalManifest, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+aiProposalManifestColumns+` FROM ai_proposal_manifests
		 WHERE tenant_id = ? AND change_id = ? ORDER BY revision ASC`,
		tenantID, changeID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*AIProposalManifest
	for rows.Next() {
		m, err := scanAIProposalManifest(rows)
		if err != nil {
			return nil, err
		}
		if m != nil {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

func (s *PGStore) GetAIProposalManifest(ctx context.Context, tenantID, proposalID string, revision int) (*AIProposalManifest, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+aiProposalManifestColumns+` FROM ai_proposal_manifests
		 WHERE tenant_id = $1 AND proposal_id = $2 AND revision = $3`,
		tenantID, proposalID, revision)
	return scanAIProposalManifest(row)
}

func (s *PGStore) PutAIProposalManifest(ctx context.Context, m *AIProposalManifest) error {
	if err := validateAIProposalManifest(m); err != nil {
		return err
	}
	// 与 SQLiteStore 同一模式：先读后写，RowsAffected==0 说明并行竞争。
	existing, err := scanAIProposalManifest(s.db.QueryRowContext(ctx,
		`SELECT `+aiProposalManifestColumns+` FROM ai_proposal_manifests
		 WHERE tenant_id = $1 AND proposal_id = $2 AND revision = $3`,
		m.TenantID, m.ProposalID, m.Revision))
	if err != nil {
		return err
	}
	if existing != nil {
		if manifestConflict(existing, m) {
			return ErrAIProposalManifestConflict
		}
		return nil
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO ai_proposal_manifests
		 (tenant_id, proposal_id, revision, change_id, plan_hash, manifest_digest,
		  target_digest, workflow_digest, rollback_digest, evidence_digest,
		  policy_risk_level, approval_tier, min_approvers, approvers_json, target_hosts_json,
		  exclude_initiator, manifest_expires_at, credential_refs_json, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, CURRENT_TIMESTAMP)`,
		m.TenantID, m.ProposalID, m.Revision, m.ChangeID, m.PlanHash, m.ManifestDigest,
		m.TargetDigest, m.WorkflowDigest, m.RollbackDigest, m.EvidenceDigest,
		m.PolicyRiskLevel, m.ApprovalTier, m.MinApprovers,
		encodeStringArray(m.Approvers), encodeStringArray(m.TargetHosts),
		excludeInitFlag(m.ExcludeInitiator), m.ManifestExpiresAt.UTC(),
		encodeStringArray(m.CredentialRefs))
	if err != nil {
		return err
	}
	if n, rerr := result.RowsAffected(); rerr == nil && n == 0 {
		if existing, gerr := scanAIProposalManifest(s.db.QueryRowContext(ctx,
			`SELECT `+aiProposalManifestColumns+` FROM ai_proposal_manifests
			 WHERE tenant_id = $1 AND proposal_id = $2 AND revision = $3`,
			m.TenantID, m.ProposalID, m.Revision)); gerr == nil && existing != nil {
			if manifestConflict(existing, m) {
				return ErrAIProposalManifestConflict
			}
			return nil
		}
	}
	return nil
}

func (s *PGStore) ListAIProposalManifestsForChange(ctx context.Context, tenantID, changeID string) ([]*AIProposalManifest, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+aiProposalManifestColumns+` FROM ai_proposal_manifests
		 WHERE tenant_id = $1 AND change_id = $2 ORDER BY revision ASC`,
		tenantID, changeID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*AIProposalManifest
	for rows.Next() {
		m, err := scanAIProposalManifest(rows)
		if err != nil {
			return nil, err
		}
		if m != nil {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}
