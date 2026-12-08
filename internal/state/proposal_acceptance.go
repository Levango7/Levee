package state

import (
	"context"
	"database/sql"
	"time"
)

// ProposalAcceptanceRecord is the durable intake snapshot for one AI proposal
// revision. It is not a second Change state machine: run lifecycle and
// approvals are always read from runs/approvals. This row answers only "was
// this exact revision received, which Change did LEVEE reserve, and what did
// compilation produce".
type ProposalAcceptanceRecord struct {
	TenantID       string
	ProposalID     string
	Revision       int
	IdempotencyKey string
	ProposalDigest string
	// ProposalPayload is the exact accepted JSON. It is immutable and exists so
	// the audit can reconstruct what evidence/model output was accepted, not
	// merely prove that some digest matched.
	ProposalPayload string
	ChangeID        string
	State           string
	ApprovalState   string
	PlanHash        string
	ErrorsJSON      string
	LeaseOwner      string
	LeaseUntil      *time.Time
	ReceivedAt      time.Time
	UpdatedAt       time.Time
}

// ProposalAcceptanceStore is the optional durable proposal-intake capability.
// The table is separate from change_idempotency because that table keys a
// StartChange attempt by an already-existing Change; a proposal has no Change
// until intake reserves one.
type ProposalAcceptanceStore interface {
	GetProposalAcceptance(ctx context.Context, tenantID, proposalID string, revision int) (*ProposalAcceptanceRecord, error)
	GetProposalAcceptanceByKey(ctx context.Context, tenantID, idempotencyKey string) (*ProposalAcceptanceRecord, error)
	// ReserveProposalAcceptance inserts the revision exactly once. When the
	// row already exists it returns that row with created=false, including
	// when the conflicting unique key was idempotency_key rather than the
	// proposal identity.
	ReserveProposalAcceptance(ctx context.Context, record *ProposalAcceptanceRecord) (existing *ProposalAcceptanceRecord, created bool, err error)
	// ClaimProposalCompilation takes the compile lease when no live owner
	// holds it. Only the winner may create/plan the reserved Change.
	ClaimProposalCompilation(ctx context.Context, tenantID, proposalID string, revision int, owner string, now, leaseUntil time.Time) (bool, error)
	// UpdateProposalAcceptance writes the compiler's observed outcome, but
	// only while owner still holds the lease. A false result means the lease
	// was lost and the caller must not present its result as authoritative.
	UpdateProposalAcceptance(ctx context.Context, record *ProposalAcceptanceRecord, owner string) (bool, error)
}

const proposalAcceptanceColumns = `tenant_id, proposal_id, revision, idempotency_key, proposal_digest,
	proposal_payload, change_id, state, approval_state, plan_hash, errors_json, lease_owner, lease_until, received_at, updated_at`

func scanProposalAcceptance(scanner interface{ Scan(...interface{}) error }) (*ProposalAcceptanceRecord, error) {
	var rec ProposalAcceptanceRecord
	var lease sql.NullTime
	err := scanner.Scan(
		&rec.TenantID, &rec.ProposalID, &rec.Revision, &rec.IdempotencyKey, &rec.ProposalDigest,
		&rec.ProposalPayload, &rec.ChangeID, &rec.State, &rec.ApprovalState, &rec.PlanHash, &rec.ErrorsJSON,
		&rec.LeaseOwner, &lease, &rec.ReceivedAt, &rec.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if lease.Valid {
		t := lease.Time
		rec.LeaseUntil = &t
	}
	return &rec, nil
}

func (s *SQLiteStore) GetProposalAcceptance(ctx context.Context, tenantID, proposalID string, revision int) (*ProposalAcceptanceRecord, error) {
	return scanProposalAcceptance(s.db.QueryRowContext(ctx,
		`SELECT `+proposalAcceptanceColumns+` FROM ai_proposal_acceptances
		 WHERE tenant_id = ? AND proposal_id = ? AND revision = ?`, tenantID, proposalID, revision))
}

func (s *SQLiteStore) GetProposalAcceptanceByKey(ctx context.Context, tenantID, idempotencyKey string) (*ProposalAcceptanceRecord, error) {
	return scanProposalAcceptance(s.db.QueryRowContext(ctx,
		`SELECT `+proposalAcceptanceColumns+` FROM ai_proposal_acceptances
		 WHERE tenant_id = ? AND idempotency_key = ?`, tenantID, idempotencyKey))
}

func (s *SQLiteStore) ReserveProposalAcceptance(ctx context.Context, record *ProposalAcceptanceRecord) (*ProposalAcceptanceRecord, bool, error) {
	if record == nil {
		return nil, false, sql.ErrNoRows
	}
	if record.ReceivedAt.IsZero() {
		record.ReceivedAt = time.Now().UTC()
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.ReceivedAt
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO ai_proposal_acceptances
		 (tenant_id, proposal_id, revision, idempotency_key, proposal_digest, proposal_payload, change_id,
		  state, approval_state, plan_hash, errors_json, lease_owner, lease_until, received_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, '', NULL, ?, ?)`,
		record.TenantID, record.ProposalID, record.Revision, record.IdempotencyKey, record.ProposalDigest,
		record.ProposalPayload, record.ChangeID, record.State, record.ApprovalState, record.ErrorsJSON,
		record.ReceivedAt, record.UpdatedAt)
	if err != nil {
		return nil, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if rows == 1 {
		return record, true, nil
	}
	existing, err := s.GetProposalAcceptance(ctx, record.TenantID, record.ProposalID, record.Revision)
	if err != nil || existing != nil {
		return existing, false, err
	}
	existing, err = s.GetProposalAcceptanceByKey(ctx, record.TenantID, record.IdempotencyKey)
	return existing, false, err
}

func (s *SQLiteStore) ClaimProposalCompilation(ctx context.Context, tenantID, proposalID string, revision int, owner string, now, leaseUntil time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE ai_proposal_acceptances
		 SET state = 'compiling', lease_owner = ?, lease_until = ?, updated_at = ?
		 WHERE tenant_id = ? AND proposal_id = ? AND revision = ?
		   AND (state IN ('received', 'needs_repair') OR lease_until IS NULL OR lease_until < ?)`,
		owner, leaseUntil, now, tenantID, proposalID, revision, now)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func (s *SQLiteStore) UpdateProposalAcceptance(ctx context.Context, record *ProposalAcceptanceRecord, owner string) (bool, error) {
	if record == nil {
		return false, sql.ErrNoRows
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE ai_proposal_acceptances
		 SET state = ?, approval_state = ?, plan_hash = ?, errors_json = ?,
		     updated_at = ?, lease_owner = '', lease_until = NULL
		 WHERE tenant_id = ? AND proposal_id = ? AND revision = ? AND lease_owner = ?`,
		record.State, record.ApprovalState, record.PlanHash, record.ErrorsJSON,
		record.UpdatedAt, record.TenantID, record.ProposalID, record.Revision, owner)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func (s *PGStore) GetProposalAcceptance(ctx context.Context, tenantID, proposalID string, revision int) (*ProposalAcceptanceRecord, error) {
	return scanProposalAcceptance(s.db.QueryRowContext(ctx,
		`SELECT `+proposalAcceptanceColumns+` FROM ai_proposal_acceptances
		 WHERE tenant_id = $1 AND proposal_id = $2 AND revision = $3`, tenantID, proposalID, revision))
}

func (s *PGStore) GetProposalAcceptanceByKey(ctx context.Context, tenantID, idempotencyKey string) (*ProposalAcceptanceRecord, error) {
	return scanProposalAcceptance(s.db.QueryRowContext(ctx,
		`SELECT `+proposalAcceptanceColumns+` FROM ai_proposal_acceptances
		 WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, idempotencyKey))
}

func (s *PGStore) ReserveProposalAcceptance(ctx context.Context, record *ProposalAcceptanceRecord) (*ProposalAcceptanceRecord, bool, error) {
	if record == nil {
		return nil, false, sql.ErrNoRows
	}
	if record.ReceivedAt.IsZero() {
		record.ReceivedAt = time.Now().UTC()
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.ReceivedAt
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO ai_proposal_acceptances
		 (tenant_id, proposal_id, revision, idempotency_key, proposal_digest, proposal_payload, change_id,
		  state, approval_state, plan_hash, errors_json, lease_owner, lease_until, received_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, '', $10, '', NULL, $11, $12)
		 ON CONFLICT DO NOTHING`,
		record.TenantID, record.ProposalID, record.Revision, record.IdempotencyKey, record.ProposalDigest,
		record.ProposalPayload, record.ChangeID, record.State, record.ApprovalState, record.ErrorsJSON,
		record.ReceivedAt, record.UpdatedAt)
	if err != nil {
		return nil, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if rows == 1 {
		return record, true, nil
	}
	existing, err := s.GetProposalAcceptance(ctx, record.TenantID, record.ProposalID, record.Revision)
	if err != nil || existing != nil {
		return existing, false, err
	}
	existing, err = s.GetProposalAcceptanceByKey(ctx, record.TenantID, record.IdempotencyKey)
	return existing, false, err
}

func (s *PGStore) ClaimProposalCompilation(ctx context.Context, tenantID, proposalID string, revision int, owner string, now, leaseUntil time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE ai_proposal_acceptances
		 SET state = 'compiling', lease_owner = $1, lease_until = $2, updated_at = $3
		 WHERE tenant_id = $4 AND proposal_id = $5 AND revision = $6
		   AND (state IN ('received', 'needs_repair') OR lease_until IS NULL OR lease_until < $3)`,
		owner, leaseUntil, now, tenantID, proposalID, revision)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func (s *PGStore) UpdateProposalAcceptance(ctx context.Context, record *ProposalAcceptanceRecord, owner string) (bool, error) {
	if record == nil {
		return false, sql.ErrNoRows
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE ai_proposal_acceptances
		 SET state = $1, approval_state = $2, plan_hash = $3, errors_json = $4,
		     updated_at = $5, lease_owner = '', lease_until = NULL
		 WHERE tenant_id = $6 AND proposal_id = $7 AND revision = $8 AND lease_owner = $9`,
		record.State, record.ApprovalState, record.PlanHash, record.ErrorsJSON,
		record.UpdatedAt, record.TenantID, record.ProposalID, record.Revision, owner)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

var (
	_ ProposalAcceptanceStore = (*SQLiteStore)(nil)
	_ ProposalAcceptanceStore = (*PGStore)(nil)
)
