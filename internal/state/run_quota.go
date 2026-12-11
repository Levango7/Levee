package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/nexus/levee/internal/runstatus"
)

var ErrConcurrentChangeQuota = errors.New("state: concurrent change quota exceeded")

var errChangeClaimStatusLost = errors.New("state: change execution status CAS lost")

type RunQuotaStore interface {
	UpdateRunIfQuota(ctx context.Context, run *Run, fromStatus, tenantID string, limit int) error
	UpdateRunStatusIfQuota(ctx context.Context, id, from, to string, updatedAt time.Time, tenantID string, limit int) (bool, error)
	UpdateRunStatusIfPlanHashQuota(ctx context.Context, id, from, to, expectedPlanHash string, updatedAt time.Time, tenantID string, limit int) (bool, error)
	UpdateRunApprovalStatusIfQuota(ctx context.Context, id, from, to, approvalStatus string, updatedAt time.Time, tenantID string, limit int) (bool, error)
	ClaimChangeExecutionQuota(ctx context.Context, record *ChangeIdempotency, fromStatus, toStatus string, updatedAt time.Time, tenantID string, limit int) (already, transitioned bool, err error)
}

func needsRunQuota(from, to string, limit int) bool {
	return limit > 0 && from != runstatus.StatusRunning && to == runstatus.StatusRunning
}

func checkRunningQuota(ctx context.Context, tx *sql.Tx, tenantID string, limit int) error {
	var running int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id=$1 AND status=$2`, tenantID, runstatus.StatusRunning).Scan(&running); err != nil {
		return err
	}
	if running >= limit {
		return fmt.Errorf("%w: tenant=%s running=%d limit=%d", ErrConcurrentChangeQuota, tenantID, running, limit)
	}
	return nil
}

func (s *SQLiteStore) UpdateRunIfQuota(ctx context.Context, run *Run, fromStatus, tenantID string, limit int) error {
	if run == nil {
		return fmt.Errorf("state: update run: nil run")
	}
	if !needsRunQuota(fromStatus, run.Status, limit) {
		return s.UpdateRun(ctx, run)
	}
	return s.writeTx(ctx, func(conn *sql.Conn) error {
		var running int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id=? AND status=?`, tenantID, runstatus.StatusRunning).Scan(&running); err != nil {
			return err
		}
		if running >= limit {
			return fmt.Errorf("%w: tenant=%s running=%d limit=%d", ErrConcurrentChangeQuota, tenantID, running, limit)
		}
		result, err := conn.ExecContext(ctx, `UPDATE runs SET
			workflow_name=?, template_name=?, label=?, team=?, params=?, plan_hash=?, plan_json=?, status=?,
			approval_status=?, approval_level=?, updated_at=?, creator=?, incident_id=?, tenant_id=?,
			priority=?
			WHERE id=? AND status=? AND tenant_id=?`,
			run.WorkflowName, run.TemplateName, run.Label, run.Team, run.Params, run.PlanHash,
			run.PlanJSON, run.Status,
			run.ApprovalStatus, run.ApprovalLevel, run.UpdatedAt, run.Creator, run.IncidentID,
			tenantID,
			run.Priority,
			run.ID, fromStatus, tenantID,
		)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("state: update run %q: not found or status changed", run.ID)
		}
		return nil
	})
}

func (s *SQLiteStore) UpdateRunStatusIfQuota(ctx context.Context, id, from, to string, updatedAt time.Time, tenantID string, limit int) (bool, error) {
	if !needsRunQuota(from, to, limit) {
		return s.UpdateRunStatusIf(ctx, id, from, to, updatedAt)
	}
	var changed bool
	err := s.writeTx(ctx, func(conn *sql.Conn) error {
		var running int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id=? AND status=?`, tenantID, runstatus.StatusRunning).Scan(&running); err != nil {
			return err
		}
		if running >= limit {
			return fmt.Errorf("%w: tenant=%s running=%d limit=%d", ErrConcurrentChangeQuota, tenantID, running, limit)
		}
		result, err := conn.ExecContext(ctx, `UPDATE runs SET status=?, updated_at=? WHERE id=? AND status=? AND tenant_id=?`, to, updatedAt, id, from, tenantID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		changed = n > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("state: update run status %q %s->%s: %w", id, from, to, err)
	}
	return changed, nil
}

func (s *SQLiteStore) UpdateRunStatusIfPlanHashQuota(ctx context.Context, id, from, to, expectedPlanHash string, updatedAt time.Time, tenantID string, limit int) (bool, error) {
	if !needsRunQuota(from, to, limit) {
		return s.UpdateRunStatusIfPlanHash(ctx, id, from, to, expectedPlanHash, updatedAt)
	}
	var changed bool
	err := s.writeTx(ctx, func(conn *sql.Conn) error {
		var running int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id=? AND status=?`, tenantID, runstatus.StatusRunning).Scan(&running); err != nil {
			return err
		}
		if running >= limit {
			return fmt.Errorf("%w: tenant=%s running=%d limit=%d", ErrConcurrentChangeQuota, tenantID, running, limit)
		}
		result, err := conn.ExecContext(ctx,
			`UPDATE runs SET status=?, updated_at=? WHERE id=? AND status=? AND plan_hash=? AND tenant_id=?`,
			to, updatedAt, id, from, expectedPlanHash, tenantID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		changed = n > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("state: update run status %q %s->%s for plan: %w", id, from, to, err)
	}
	return changed, nil
}

func (s *SQLiteStore) UpdateRunApprovalStatusIfQuota(ctx context.Context, id, from, to, approvalStatus string, updatedAt time.Time, tenantID string, limit int) (bool, error) {
	if !needsRunQuota(from, to, limit) {
		return s.UpdateRunApprovalStatusIf(ctx, id, from, to, approvalStatus, updatedAt)
	}
	var changed bool
	err := s.writeTx(ctx, func(conn *sql.Conn) error {
		var running int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id=? AND status=?`, tenantID, runstatus.StatusRunning).Scan(&running); err != nil {
			return err
		}
		if running >= limit {
			return fmt.Errorf("%w: tenant=%s running=%d limit=%d", ErrConcurrentChangeQuota, tenantID, running, limit)
		}
		result, err := conn.ExecContext(ctx, `UPDATE runs SET status=?, approval_status=?, updated_at=? WHERE id=? AND status=? AND tenant_id=?`, to, approvalStatus, updatedAt, id, from, tenantID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		changed = n > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("state: update run approval status %q %s->%s: %w", id, from, to, err)
	}
	return changed, nil
}

func (s *SQLiteStore) ClaimChangeExecutionQuota(ctx context.Context, record *ChangeIdempotency, fromStatus, toStatus string, updatedAt time.Time, tenantID string, limit int) (bool, bool, error) {
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	var already, transitioned bool
	err := s.writeTx(ctx, func(conn *sql.Conn) error {
		result, err := conn.ExecContext(ctx,
			`INSERT OR IGNORE INTO change_idempotency (change_id, idempotency_key, request_fingerprint, created_at) VALUES (?, ?, ?, ?)`,
			record.ChangeID, record.IdempotencyKey, record.RequestFingerprint, createdAt)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			already = true
			return nil
		}
		if needsRunQuota(fromStatus, toStatus, limit) {
			var running int
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id=? AND status=?`, tenantID, runstatus.StatusRunning).Scan(&running); err != nil {
				return err
			}
			if running >= limit {
				return fmt.Errorf("%w: tenant=%s running=%d limit=%d", ErrConcurrentChangeQuota, tenantID, running, limit)
			}
		}
		result, err = conn.ExecContext(ctx, `UPDATE runs SET status=?, updated_at=? WHERE id=? AND status=? AND tenant_id=?`, toStatus, updatedAt, record.ChangeID, fromStatus, tenantID)
		if err != nil {
			return err
		}
		n, err = result.RowsAffected()
		if n == 0 {
			return errChangeClaimStatusLost
		}
		transitioned = true
		return err
	})
	if errors.Is(err, errChangeClaimStatusLost) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return already, transitioned, nil
}

func (s *SQLiteStore) writeTx(ctx context.Context, fn func(*sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`, nil); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), `ROLLBACK`, nil) }()
	if err := fn(conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `COMMIT`, nil)
	return err
}

func (s *PGStore) UpdateRunIfQuota(ctx context.Context, run *Run, fromStatus, tenantID string, limit int) error {
	if run == nil {
		return fmt.Errorf("state: update run: nil run")
	}
	if !needsRunQuota(fromStatus, run.Status, limit) {
		return s.UpdateRun(ctx, run)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantID); err != nil {
		return err
	}
	if err := checkRunningQuota(ctx, tx, tenantID, limit); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE runs SET
		workflow_name=$1, template_name=$2, label=$3, team=$4, params=$5, plan_hash=$6, plan_json=$7, status=$8,
		approval_status=$9, approval_level=$10, updated_at=$11, creator=$12, incident_id=$13, tenant_id=$14,
		priority=$15
		WHERE id=$16 AND status=$17 AND tenant_id=$18`,
		run.WorkflowName, run.TemplateName, run.Label, run.Team, run.Params, run.PlanHash,
		run.PlanJSON, run.Status,
		run.ApprovalStatus, run.ApprovalLevel, run.UpdatedAt, run.Creator, run.IncidentID,
		tenantID,
		run.Priority,
		run.ID, fromStatus, tenantID,
	)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("state: update run %q: not found or status changed", run.ID)
	}
	return tx.Commit()
}

func (s *PGStore) UpdateRunStatusIfQuota(ctx context.Context, id, from, to string, updatedAt time.Time, tenantID string, limit int) (bool, error) {
	if !needsRunQuota(from, to, limit) {
		return s.UpdateRunStatusIf(ctx, id, from, to, updatedAt)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantID); err != nil {
		return false, err
	}
	if err := checkRunningQuota(ctx, tx, tenantID, limit); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE runs SET status=$1, updated_at=$2 WHERE id=$3 AND status=$4 AND tenant_id=$5`, to, updatedAt, id, from, tenantID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *PGStore) UpdateRunStatusIfPlanHashQuota(ctx context.Context, id, from, to, expectedPlanHash string, updatedAt time.Time, tenantID string, limit int) (bool, error) {
	if !needsRunQuota(from, to, limit) {
		return s.UpdateRunStatusIfPlanHash(ctx, id, from, to, expectedPlanHash, updatedAt)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantID); err != nil {
		return false, err
	}
	if err := checkRunningQuota(ctx, tx, tenantID, limit); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE runs SET status=$1, updated_at=$2 WHERE id=$3 AND status=$4 AND plan_hash=$5 AND tenant_id=$6`,
		to, updatedAt, id, from, expectedPlanHash, tenantID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *PGStore) UpdateRunApprovalStatusIfQuota(ctx context.Context, id, from, to, approvalStatus string, updatedAt time.Time, tenantID string, limit int) (bool, error) {
	if !needsRunQuota(from, to, limit) {
		return s.UpdateRunApprovalStatusIf(ctx, id, from, to, approvalStatus, updatedAt)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantID); err != nil {
		return false, err
	}
	if err := checkRunningQuota(ctx, tx, tenantID, limit); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE runs SET status=$1, approval_status=$2, updated_at=$3 WHERE id=$4 AND status=$5 AND tenant_id=$6`, to, approvalStatus, updatedAt, id, from, tenantID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *PGStore) ClaimChangeExecutionQuota(ctx context.Context, record *ChangeIdempotency, fromStatus, toStatus string, updatedAt time.Time, tenantID string, limit int) (bool, bool, error) {
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`INSERT INTO change_idempotency (change_id, idempotency_key, request_fingerprint, created_at) VALUES ($1, $2, $3, $4) ON CONFLICT (change_id, idempotency_key) DO NOTHING`,
		record.ChangeID, record.IdempotencyKey, record.RequestFingerprint, createdAt)
	if err != nil {
		return false, false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, false, err
	}
	if n == 0 {
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return true, false, nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantID); err != nil {
		return false, false, err
	}
	if needsRunQuota(fromStatus, toStatus, limit) {
		if err := checkRunningQuota(ctx, tx, tenantID, limit); err != nil {
			return false, false, err
		}
	}
	result, err = tx.ExecContext(ctx, `UPDATE runs SET status=$1, updated_at=$2 WHERE id=$3 AND status=$4 AND tenant_id=$5`, toStatus, updatedAt, record.ChangeID, fromStatus, tenantID)
	if err != nil {
		return false, false, err
	}
	n, err = result.RowsAffected()
	if err != nil {
		return false, false, err
	}
	if n == 0 {
		return false, false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return false, true, nil
}
