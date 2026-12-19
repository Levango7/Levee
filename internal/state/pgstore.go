// pgstore.go implements the PostgreSQL-backed Store for LEVEE cluster mode.
// It mirrors SQLiteStore (sqlite.go) but talks to PostgreSQL via the pgx
// driver (github.com/jackc/pgx/v5/stdlib) and uses PostgreSQL-native DDL
// (pgschema.sql). All public behaviour matches the SQLite implementation so
// callers can swap stores without code changes; only the persistence backend
// differs.
//
// Design notes:
//   - IDs are TEXT (hex strings) — same as SQLite.
//   - Timestamps are TIMESTAMPTZ; pgx scans them into time.Time transparently.
//   - BYTEA is used for credentials.encrypted_data (vs BLOB in SQLite).
//   - WORM protection on the trace table is enforced by PostgreSQL triggers
//     (see pgschema.sql). UpdateTrace therefore only changes prev_hash/curr_hash
//     and relies on the trigger to reject tampering of immutable columns.
//   - The connection pool is configured via PoolConfig (max/min conns, idle
//     timeout, max lifetime) and exposed through *sql.DB so the same
//     database/sql surface is used across both stores.

package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "embed" // required for go:embed

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/nexus/levee/internal/dbschema"
	"github.com/nexus/levee/internal/log"
)

// pgSchemaSQL holds the embedded pgschema.sql content.
//
//go:embed pgschema.sql
var pgSchemaSQL string

// pgSchemaFull is what a PostgreSQL store actually applies: the embedded file
// plus the shared cluster-membership DDL. cluster_nodes lives in
// internal/dbschema rather than in this file because internal/cluster creates
// it too, and two IF-NOT-EXISTS copies had already drifted apart — whichever
// package initialised a database first decided its shape.
var pgSchemaFull = pgSchemaSQL + "\n" + dbschema.ClusterNodesDDL

// pgBaseSchemaVersion is the version that pgschema.sql alone describes,
// mirroring baseSchemaVersion for the PostgreSQL migration path.
const pgBaseSchemaVersion = 1

// pgCurrentSchemaVersion mirrors currentSchemaVersion for the PostgreSQL
// migration path. Bump whenever a forward PostgreSQL migration step is added
// to pgMigrations; pgschema.sql must gain the same change.
//
// It is intentionally NOT equal to currentSchemaVersion: the two ladders
// version independently (8 / 8 today, coincidentally) because a step can be
// dialect-specific. What must hold is that each ladder is internally gapless
// and ends at its own current value — both are asserted by
// TestMigrationsTable_Shape.
const pgCurrentSchemaVersion = 16

// PGPoolConfig tunes the PostgreSQL connection pool. Zero values fall back to
// sensible defaults derived from database/sql.
type PGPoolConfig struct {
	MaxOpenConns    int           // SetMaxOpenConns; <=0 means unlimited.
	MaxIdleConns    int           // SetMaxIdleConns; <=0 means 2.
	ConnMaxLifetime time.Duration // SetConnMaxLifetime; <=0 means unlimited.
	ConnMaxIdleTime time.Duration // SetConnMaxIdleTime; <=0 means unlimited.
}

// PGStore is the PostgreSQL-backed implementation of Store. It opens a
// connection pool backed by pgx and applies the embedded pgschema.sql. The
// underlying *sql.DB is safe for concurrent use.
type PGStore struct {
	db *sql.DB
}

// NewPGStore opens a PostgreSQL connection pool at dsn, applies migrations and
// configures pool sizing. The dsn must be a PostgreSQL connection string
// accepted by pgx (e.g. "postgres://user:pass@host:5432/dbname?sslmode=disable").
func NewPGStore(ctx context.Context, dsn string, cfg PGPoolConfig) (*PGStore, error) {
	if dsn == "" {
		return nil, fmt.Errorf("state: empty postgres dsn")
	}

	// Parse the DSN via pgx and register it as a database/sql driver. Using
	// stdlib.OpenDB avoids the global pgx driver name so multiple stores with
	// different DSNs can coexist in the same process (important for tests).
	pgxCfg, err := pgxParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("state: parse postgres dsn: %w", err)
	}
	db := stdlib.OpenDB(*pgxCfg)

	// Apply pool configuration.
	applyPGPoolConfig(db, cfg)

	// Verify connectivity so callers get an early error on bad DSN.
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("state: ping postgres: %w", err)
	}

	if err := pgMigrate(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}

	log.Info("postgres store opened")
	return &PGStore{db: db}, nil
}

// DB exposes the underlying *sql.DB for advanced use cases (e.g. advisory
// locks in internal/cluster). Callers must not close it; use Close instead.
func (s *PGStore) DB() *sql.DB { return s.db }

// Ping answers a liveness probe for the partition policy (internal/partition).
// It is the one store operation whose failure means "this node cannot prove
// execution authority", which is what the disconnect policy refuses new work
// on; every other read can still be answered from a replica or a cache, so
// they are not liveness. The pool's own connection acquisition is part of the
// probe: a pool that cannot hand out a connection is exactly the condition
// the policy is about, and PingContext reports it rather than masking it.
func (s *PGStore) Ping(ctx context.Context) error {
	if s.db == nil {
		return errors.New("state: postgres store has no database handle")
	}
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("state: ping postgres: %w", err)
	}
	return nil
}

// Close releases the underlying database connection pool.
func (s *PGStore) Close() error {
	if s.db == nil {
		return nil
	}
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("state: close postgres: %w", err)
	}
	return nil
}

// =========================================================================
// Run CRUD
// =========================================================================

// CreateRun inserts a new run row.
func (s *PGStore) CreateRun(ctx context.Context, run *Run) error {
	if run == nil {
		return fmt.Errorf("state: create run: nil run")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO runs
		(id, workflow_name, template_name, params, plan_hash, plan_json, status,
		 approval_status, approval_level, created_at, updated_at, creator, incident_id, tenant_id,
		 priority)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		run.ID, run.WorkflowName, run.TemplateName, run.Params, run.PlanHash, run.PlanJSON, run.Status,
		run.ApprovalStatus, run.ApprovalLevel, run.CreatedAt, run.UpdatedAt, run.Creator, run.IncidentID,
		run.TenantID,
		run.Priority,
	)
	if err != nil {
		return fmt.Errorf("state: create run: %w", err)
	}
	return nil
}

// GetRun returns the run with the given id, or (nil, nil) if not found.
func (s *PGStore) GetRun(ctx context.Context, id string) (*Run, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, workflow_name, template_name, params, plan_hash, plan_json, status,
		approval_status, approval_level, created_at, updated_at, creator, incident_id, tenant_id,
		priority
		FROM runs WHERE id = $1`, id)
	r := &Run{}
	err := row.Scan(
		&r.ID, &r.WorkflowName, &r.TemplateName, &r.Params, &r.PlanHash, &r.PlanJSON, &r.Status,
		&r.ApprovalStatus, &r.ApprovalLevel, &r.CreatedAt, &r.UpdatedAt, &r.Creator, &r.IncidentID,
		&r.TenantID,
		&r.Priority,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get run %q: %w", id, err)
	}
	return r, nil
}

// StoreNow implements state.ClockReader: the PostgreSQL server's clock, which
// is what stamps run_assignment.updated_at (NOW()). The dispatcher must compare
// against this, not the application host's clock, or a skewed database host
// shifts every staleness verdict.
func (s *PGStore) StoreNow(ctx context.Context) (time.Time, error) {
	var now time.Time
	if err := s.db.QueryRowContext(ctx, `SELECT NOW()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("state: read store clock: %w", err)
	}
	return now.UTC(), nil
}

// UpdateRun overwrites all mutable columns of an existing run.
func (s *PGStore) UpdateRun(ctx context.Context, run *Run) error {
	if run == nil {
		return fmt.Errorf("state: update run: nil run")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET
		workflow_name=$1, template_name=$2, params=$3, plan_hash=$4, plan_json=$5, status=$6,
		approval_status=$7, approval_level=$8, updated_at=$9, creator=$10, incident_id=$11, tenant_id=$12,
		priority=$13
		WHERE id=$14`,
		run.WorkflowName, run.TemplateName, run.Params, run.PlanHash, run.PlanJSON, run.Status,
		run.ApprovalStatus, run.ApprovalLevel, run.UpdatedAt, run.Creator, run.IncidentID,
		run.TenantID,
		run.Priority,
		run.ID,
	)
	if err != nil {
		return fmt.Errorf("state: update run %q: %w", run.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("state: update run %q: not found", run.ID)
	}
	return nil
}

// UpdateRunReturningPrevStatus is UpdateRun plus the row's pre-write status,
// read and updated in one transaction under SELECT ... FOR UPDATE. The row
// lock serialises concurrent full-row writers (on this node or another cluster
// member), so the returned status is the one this write actually superseded.
// See state.RunStatusPrevReader for why the run-event funnel needs it.
func (s *PGStore) UpdateRunReturningPrevStatus(ctx context.Context, run *Run) (string, error) {
	if run == nil {
		return "", fmt.Errorf("state: update run: nil run")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("state: update run %q: begin: %w", run.ID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var prev string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM runs WHERE id=$1 FOR UPDATE`, run.ID).Scan(&prev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("state: update run %q: not found", run.ID)
		}
		return "", fmt.Errorf("state: update run %q: read status: %w", run.ID, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET
		workflow_name=$1, template_name=$2, params=$3, plan_hash=$4, plan_json=$5, status=$6,
		approval_status=$7, approval_level=$8, updated_at=$9, creator=$10, incident_id=$11, tenant_id=$12,
		priority=$13
		WHERE id=$14`,
		run.WorkflowName, run.TemplateName, run.Params, run.PlanHash, run.PlanJSON, run.Status,
		run.ApprovalStatus, run.ApprovalLevel, run.UpdatedAt, run.Creator, run.IncidentID,
		run.TenantID,
		run.Priority,
		run.ID,
	); err != nil {
		return "", fmt.Errorf("state: update run %q: %w", run.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("state: update run %q: commit: %w", run.ID, err)
	}
	return prev, nil
}

// UpdateRunStatusIf atomically transitions a run's status from `from` to
// `to`, stamping updated_at. It returns (false, nil) when the run does not
// exist or its current status is not `from`, leaving the row untouched.
func (s *PGStore) UpdateRunStatusIf(ctx context.Context, id string, from string, to string, updatedAt time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET status=$1, updated_at=$2 WHERE id=$3 AND status=$4`,
		to, updatedAt, id, from,
	)
	if err != nil {
		return false, fmt.Errorf("state: update run status %q %s->%s: %w", id, from, to, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("state: update run status %q: rows affected: %w", id, err)
	}
	return n > 0, nil
}

// UpdateRunStatusIfPlanHash is UpdateRunStatusIf bound to the artifact the
// caller loaded. See the Store interface for why retry/apply must not
// transition a run whose plan changed in flight.
func (s *PGStore) UpdateRunStatusIfPlanHash(ctx context.Context, id, from, to, expectedPlanHash string, updatedAt time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET status=$1, updated_at=$2 WHERE id=$3 AND status=$4 AND plan_hash=$5`,
		to, updatedAt, id, from, expectedPlanHash,
	)
	if err != nil {
		return false, fmt.Errorf("state: update run status %q %s->%s for plan %s: %w", id, from, to, expectedPlanHash, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("state: update run status %q for plan: rows affected: %w", id, err)
	}
	return n > 0, nil
}

// UpdateRunApprovalStatusIf atomically transitions a run's status and
// approval_status in one compare-and-set (WHERE status = from). See the Store
// interface for the rationale: approval settlement writes both columns as one
// CAS so a settled outcome cannot clobber a concurrent state transition.
func (s *PGStore) UpdateRunApprovalStatusIf(ctx context.Context, id string, from string, to string, approvalStatus string, updatedAt time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET status=$1, approval_status=$2, updated_at=$3 WHERE id=$4 AND status=$5`,
		to, approvalStatus, updatedAt, id, from,
	)
	if err != nil {
		return false, fmt.Errorf("state: update run approval status %q %s->%s: %w", id, from, to, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("state: update run approval status %q: rows affected: %w", id, err)
	}
	return n > 0, nil
}

// UpdateRunPlan overwrites only the plan artifact and updated_at. See the
// Store interface for why it avoids touching status/approval_status.
func (s *PGStore) UpdateRunPlan(ctx context.Context, id string, planJSON string, planHash string, updatedAt time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET plan_json=$1, plan_hash=$2, updated_at=$3 WHERE id=$4`,
		planJSON, planHash, updatedAt, id,
	)
	if err != nil {
		return fmt.Errorf("state: update run plan %q: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("state: update run plan %q: rows affected: %w", id, err)
	} else if n == 0 {
		return fmt.Errorf("state: update run plan %q: not found", id)
	}
	return nil
}

// UpdateRunPlanIfStatus is the status-CAS variant of UpdateRunPlan. See the
// Store interface for why PlanChange must not write a plan after the run has
// left the status the precheck observed.
func (s *PGStore) UpdateRunPlanIfStatus(ctx context.Context, id, expectedStatus, planJSON, planHash string, updatedAt time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET plan_json=$1, plan_hash=$2, updated_at=$3 WHERE id=$4 AND status=$5`,
		planJSON, planHash, updatedAt, id, expectedStatus,
	)
	if err != nil {
		return false, fmt.Errorf("state: update run plan %q if status %q: %w", id, expectedStatus, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("state: update run plan %q if status: rows affected: %w", id, err)
	}
	return n > 0, nil
}

// UpdateRunApprovalLevelIfPlanHash sets only approval_level and updated_at.
// It is conditional on the plan hash so a kickoff for a superseded artifact
// cannot rewrite the tier of the artifact that replaced it.
func (s *PGStore) UpdateRunApprovalLevelIfPlanHash(ctx context.Context, id, expectedPlanHash, level string, updatedAt time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET approval_level=$1, updated_at=$2 WHERE id=$3 AND plan_hash=$4`,
		level, updatedAt, id, expectedPlanHash,
	)
	if err != nil {
		return false, fmt.Errorf("state: update run approval level %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("state: update run approval level %q: rows affected: %w", id, err)
	}
	return n > 0, nil
}

// MarkNonTerminalSteps flips the run's non-terminal step rows
// (status IN running/pending) to marker; see the Store interface for the
// takeover rationale.
func (s *PGStore) MarkNonTerminalSteps(ctx context.Context, runID string, marker string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE steps SET status=$1 WHERE run_id=$2 AND status IN ('running','pending')`,
		marker, runID,
	)
	if err != nil {
		return 0, fmt.Errorf("state: mark non-terminal steps for %q: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("state: mark non-terminal steps for %q: rows: %w", runID, err)
	}
	return n, nil
}

// ListRuns returns runs matching the filter, ordered by created_at descending.
func (s *PGStore) ListRuns(ctx context.Context, filter RunFilter) ([]*Run, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.Status != "" {
		clauses = append(clauses, "status = $%d")
		args = append(args, filter.Status)
	}
	if filter.WorkflowName != "" {
		clauses = append(clauses, "workflow_name = $%d")
		args = append(args, filter.WorkflowName)
	}
	if filter.TemplateName != "" {
		clauses = append(clauses, "template_name = $%d")
		args = append(args, filter.TemplateName)
	}
	if filter.Creator != "" {
		clauses = append(clauses, "creator = $%d")
		args = append(args, filter.Creator)
	}
	if filter.IncidentID != "" {
		clauses = append(clauses, "incident_id = $%d")
		args = append(args, filter.IncidentID)
	}
	// Tenant predicate. Appended LAST so the placeholder index matches the arg
	// append order regardless of which optional filters were set.
	if filter.TenantID != "" {
		clauses = append(clauses, "tenant_id = $%d")
		args = append(args, filter.TenantID)
	}

	q := `SELECT id, workflow_name, template_name, params, plan_hash, plan_json, status,
		approval_status, approval_level, created_at, updated_at, creator, incident_id, tenant_id,
		priority
		FROM runs`
	if len(clauses) > 0 {
		q += " WHERE " + pgJoinPlaceholders(clauses)
	}
	q += " ORDER BY created_at DESC"
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	if filter.Offset > 0 {
		args = append(args, filter.Offset)
		q += fmt.Sprintf(" OFFSET $%d", len(args)) // #nosec G202 -- placeholder index computed from bound args; no value inlined
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Run
	for rows.Next() {
		r := &Run{}
		if err := rows.Scan(
			&r.ID, &r.WorkflowName, &r.TemplateName, &r.Params, &r.PlanHash, &r.PlanJSON, &r.Status,
			&r.ApprovalStatus, &r.ApprovalLevel, &r.CreatedAt, &r.UpdatedAt, &r.Creator, &r.IncidentID,
			&r.TenantID,
			&r.Priority,
		); err != nil {
			return nil, fmt.Errorf("state: list runs scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list runs rows: %w", err)
	}
	return out, nil
}

// DeleteRun removes a run and all dependent rows (cascading via FK). WORM
// protection is preserved: the PostgreSQL FK cascade fires the
// worm_prevent_trace_delete trigger on the trace table, so deleting a run
// that still has trace records fails with the WORM error instead of silently
// removing audit history. Runs without traces delete normally.
func (s *PGStore) DeleteRun(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM runs WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("state: delete run %q: %w", id, err)
	}
	return nil
}

// =========================================================================
// Batch CRUD
// =========================================================================

// CreateBatch inserts a new batch row.
func (s *PGStore) CreateBatch(ctx context.Context, batch *Batch) error {
	if batch == nil {
		return fmt.Errorf("state: create batch: nil batch")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO batches
		(id, run_id, batch_no, status, total_hosts, succeeded, failed, started_at, completed_at, tenant_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		batch.ID, batch.RunID, batch.BatchNo, batch.Status, batch.TotalHosts, batch.Succeeded, batch.Failed,
		batch.StartedAt, batch.CompletedAt,
		batch.TenantID,
	)
	if err != nil {
		return fmt.Errorf("state: create batch: %w", err)
	}
	return nil
}

// GetBatch returns the batch with the given id, or (nil, nil) if not found.
func (s *PGStore) GetBatch(ctx context.Context, id string) (*Batch, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, run_id, batch_no, status, total_hosts, succeeded, failed, started_at, completed_at, tenant_id
		FROM batches WHERE id = $1`, id)
	b := &Batch{}
	err := row.Scan(
		&b.ID, &b.RunID, &b.BatchNo, &b.Status, &b.TotalHosts, &b.Succeeded, &b.Failed,
		&b.StartedAt, &b.CompletedAt, &b.TenantID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get batch %q: %w", id, err)
	}
	return b, nil
}

// UpdateBatch overwrites all mutable columns of an existing batch.
func (s *PGStore) UpdateBatch(ctx context.Context, batch *Batch) error {
	if batch == nil {
		return fmt.Errorf("state: update batch: nil batch")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE batches SET
		run_id=$1, batch_no=$2, status=$3, total_hosts=$4, succeeded=$5, failed=$6,
		started_at=$7, completed_at=$8, tenant_id=$9
		WHERE id=$10`,
		batch.RunID, batch.BatchNo, batch.Status, batch.TotalHosts, batch.Succeeded, batch.Failed,
		batch.StartedAt, batch.CompletedAt, batch.TenantID, batch.ID,
	)
	if err != nil {
		return fmt.Errorf("state: update batch %q: %w", batch.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("state: update batch %q: not found", batch.ID)
	}
	return nil
}

// ListBatches returns batches matching the filter, ordered by batch_no ascending.
func (s *PGStore) ListBatches(ctx context.Context, filter BatchFilter) ([]*Batch, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.RunID != "" {
		clauses = append(clauses, "run_id = $%d")
		args = append(args, filter.RunID)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = $%d")
		args = append(args, filter.Status)
	}
	// Tenant predicate. Appended LAST so the placeholder numbering matches the
	// append order regardless of which optional filters were set.
	if filter.TenantID != "" {
		clauses = append(clauses, "tenant_id = $%d")
		args = append(args, filter.TenantID)
	}

	q := `SELECT id, run_id, batch_no, status, total_hosts, succeeded, failed, started_at, completed_at, tenant_id
		FROM batches`
	if len(clauses) > 0 {
		q += " WHERE " + pgJoinPlaceholders(clauses)
	}
	q += " ORDER BY batch_no ASC"
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args)) // #nosec G202 -- placeholder index computed from bound args; no value inlined
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list batches: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Batch
	for rows.Next() {
		b := &Batch{}
		if err := rows.Scan(
			&b.ID, &b.RunID, &b.BatchNo, &b.Status, &b.TotalHosts, &b.Succeeded, &b.Failed,
			&b.StartedAt, &b.CompletedAt, &b.TenantID,
		); err != nil {
			return nil, fmt.Errorf("state: list batches scan: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list batches rows: %w", err)
	}
	return out, nil
}

// DeleteBatch removes a batch by id.
func (s *PGStore) DeleteBatch(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM batches WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("state: delete batch %q: %w", id, err)
	}
	return nil
}

// =========================================================================
// Step CRUD
// =========================================================================

// CreateStep inserts a new step row.
func (s *PGStore) CreateStep(ctx context.Context, step *Step) error {
	if step == nil {
		return fmt.Errorf("state: create step: nil step")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO steps
		(id, run_id, batch_id, host, step_name, action, status, exit_code, not_executed,
		 stdout, stderr, duration_ms, started_at, completed_at, tenant_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		step.ID, step.RunID, step.BatchID, step.Host, step.StepName, step.Action, step.Status, step.ExitCode, step.NotExecuted,
		step.Stdout, step.Stderr, step.DurationMs, step.StartedAt, step.CompletedAt,
		step.TenantID,
	)
	if err != nil {
		return fmt.Errorf("state: create step: %w", err)
	}
	return nil
}

// GetStep returns the step with the given id, or (nil, nil) if not found.
func (s *PGStore) GetStep(ctx context.Context, id string) (*Step, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, run_id, batch_id, host, step_name, action, status, exit_code, not_executed,
		stdout, stderr, duration_ms, started_at, completed_at, tenant_id
		FROM steps WHERE id = $1`, id)
	st := &Step{}
	err := row.Scan(
		&st.ID, &st.RunID, &st.BatchID, &st.Host, &st.StepName, &st.Action, &st.Status, &st.ExitCode, &st.NotExecuted,
		&st.Stdout, &st.Stderr, &st.DurationMs, &st.StartedAt, &st.CompletedAt, &st.TenantID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get step %q: %w", id, err)
	}
	return st, nil
}

// UpdateStep overwrites all mutable columns of an existing step.
func (s *PGStore) UpdateStep(ctx context.Context, step *Step) error {
	if step == nil {
		return fmt.Errorf("state: update step: nil step")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE steps SET
		run_id=$1, batch_id=$2, host=$3, step_name=$4, action=$5, status=$6, exit_code=$7, not_executed=$8,
		stdout=$9, stderr=$10, duration_ms=$11, started_at=$12, completed_at=$13, tenant_id=$14
		WHERE id=$15`,
		step.RunID, step.BatchID, step.Host, step.StepName, step.Action, step.Status, step.ExitCode, step.NotExecuted,
		step.Stdout, step.Stderr, step.DurationMs, step.StartedAt, step.CompletedAt, step.TenantID, step.ID,
	)
	if err != nil {
		return fmt.Errorf("state: update step %q: %w", step.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("state: update step %q: not found", step.ID)
	}
	return nil
}

// ListSteps returns steps matching the filter, ordered by started_at ascending.
func (s *PGStore) ListSteps(ctx context.Context, filter StepFilter) ([]*Step, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.RunID != "" {
		clauses = append(clauses, "run_id = $%d")
		args = append(args, filter.RunID)
	}
	if filter.BatchID != "" {
		clauses = append(clauses, "batch_id = $%d")
		args = append(args, filter.BatchID)
	}
	if filter.Host != "" {
		clauses = append(clauses, "host = $%d")
		args = append(args, filter.Host)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = $%d")
		args = append(args, filter.Status)
	}
	// Tenant predicate. Appended LAST so the placeholder numbering matches the
	// append order regardless of which optional filters were set.
	if filter.TenantID != "" {
		clauses = append(clauses, "tenant_id = $%d")
		args = append(args, filter.TenantID)
	}

	q := `SELECT id, run_id, batch_id, host, step_name, action, status, exit_code, not_executed,
		stdout, stderr, duration_ms, started_at, completed_at, tenant_id
		FROM steps`
	if len(clauses) > 0 {
		q += " WHERE " + pgJoinPlaceholders(clauses)
	}
	q += " ORDER BY started_at ASC"
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args)) // #nosec G202 -- placeholder index computed from bound args; no value inlined
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list steps: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Step
	for rows.Next() {
		st := &Step{}
		if err := rows.Scan(
			&st.ID, &st.RunID, &st.BatchID, &st.Host, &st.StepName, &st.Action, &st.Status, &st.ExitCode, &st.NotExecuted,
			&st.Stdout, &st.Stderr, &st.DurationMs, &st.StartedAt, &st.CompletedAt, &st.TenantID,
		); err != nil {
			return nil, fmt.Errorf("state: list steps scan: %w", err)
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list steps rows: %w", err)
	}
	return out, nil
}

// DeleteStep removes a step by id.
func (s *PGStore) DeleteStep(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM steps WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("state: delete step %q: %w", id, err)
	}
	return nil
}

// =========================================================================
// Trace CRUD
// =========================================================================

// CreateTrace inserts a new trace record.
func (s *PGStore) CreateTrace(ctx context.Context, trace *Trace) error {
	if trace == nil {
		return fmt.Errorf("state: create trace: nil trace")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO trace
		(id, run_id, event, actor, detail, prev_hash, curr_hash, timestamp, tenant_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		trace.ID, trace.RunID, trace.Event, trace.Actor, trace.Detail, trace.PrevHash, trace.CurrHash, trace.Timestamp,
		trace.TenantID,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return fmt.Errorf("state: create trace %q: %w", trace.ID, ErrTraceExists)
		}
		return fmt.Errorf("state: create trace: %w", err)
	}
	return nil
}

// GetTrace returns the trace with the given id, or (nil, nil) if not found.
func (s *PGStore) GetTrace(ctx context.Context, id string) (*Trace, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, run_id, event, actor, detail, prev_hash, curr_hash, timestamp, tenant_id
		FROM trace WHERE id = $1`, id)
	t := &Trace{}
	err := row.Scan(&t.ID, &t.RunID, &t.Event, &t.Actor, &t.Detail, &t.PrevHash, &t.CurrHash, &t.Timestamp, &t.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get trace %q: %w", id, err)
	}
	return t, nil
}

// UpdateTrace overwrites all mutable columns of an existing trace record. It is
// used by the audit hash-chain builder (T044) to fill in prev_hash/curr_hash
// after the record has been inserted. The PostgreSQL WORM trigger
// (worm_prevent_trace_update) will reject changes to immutable content columns
// (id, run_id, event, actor, detail, timestamp).
func (s *PGStore) UpdateTrace(ctx context.Context, trace *Trace) error {
	if trace == nil {
		return fmt.Errorf("state: update trace: nil trace")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE trace SET
		run_id=$1, event=$2, actor=$3, detail=$4, prev_hash=$5, curr_hash=$6, timestamp=$7, tenant_id=$8
		WHERE id=$9`,
		trace.RunID, trace.Event, trace.Actor, trace.Detail, trace.PrevHash, trace.CurrHash, trace.Timestamp,
		trace.TenantID, trace.ID,
	)
	if err != nil {
		return fmt.Errorf("state: update trace %q: %w", trace.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("state: update trace %q: not found", trace.ID)
	}
	return nil
}

// UpdateTraceChecksum stamps the WORM content checksum into curr_hash, but
// only when curr_hash is still empty. The conditional WHERE clause guarantees
// an already-computed hash (content checksum or hash-chain link) is never
// overwritten, complementing the worm_prevent_trace_update trigger which
// permits curr_hash writes. An empty checksum or unknown trace id yields an
// error.
func (s *PGStore) UpdateTraceChecksum(ctx context.Context, id string, checksum string) error {
	if id == "" {
		return fmt.Errorf("state: update trace checksum: empty id")
	}
	if checksum == "" {
		return fmt.Errorf("state: update trace checksum %q: empty checksum", id)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE trace SET curr_hash=$1 WHERE id=$2 AND curr_hash=''`,
		checksum, id)
	if err != nil {
		return fmt.Errorf("state: update trace checksum %q: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("state: update trace checksum %q: not found or checksum already present", id)
	}
	return nil
}

// ListTraces returns trace records matching the filter, ordered by timestamp
// ascending with id as a deterministic tie-breaker. See SQLiteStore.ListTraces
// for the rationale.
func (s *PGStore) ListTraces(ctx context.Context, filter TraceFilter) ([]*Trace, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.RunID != "" {
		clauses = append(clauses, "run_id = $%d")
		args = append(args, filter.RunID)
	}
	if filter.Event != "" {
		clauses = append(clauses, "event = $%d")
		args = append(args, filter.Event)
	}
	// Tenant predicate. Appended LAST so the placeholder numbering matches the
	// append order regardless of which optional filters were set.
	if filter.TenantID != "" {
		clauses = append(clauses, "tenant_id = $%d")
		args = append(args, filter.TenantID)
	}

	q := `SELECT id, run_id, event, actor, detail, prev_hash, curr_hash, timestamp, tenant_id FROM trace`
	if len(clauses) > 0 {
		q += " WHERE " + pgJoinPlaceholders(clauses)
	}
	q += " ORDER BY timestamp ASC, id ASC"
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args)) // #nosec G202 -- placeholder index computed from bound args; no value inlined
	}
	if filter.Offset > 0 {
		args = append(args, filter.Offset)
		q += fmt.Sprintf(" OFFSET $%d", len(args)) // #nosec G202 -- placeholder index computed from bound args; no value inlined
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list traces: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Trace
	for rows.Next() {
		t := &Trace{}
		if err := rows.Scan(&t.ID, &t.RunID, &t.Event, &t.Actor, &t.Detail, &t.PrevHash, &t.CurrHash, &t.Timestamp, &t.TenantID); err != nil {
			return nil, fmt.Errorf("state: list traces scan: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list traces rows: %w", err)
	}
	return out, nil
}

// DeleteTrace removes a trace record by id. The PostgreSQL WORM trigger
// (worm_prevent_trace_delete) will reject this operation; the error is wrapped
// and returned to the caller.
func (s *PGStore) DeleteTrace(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM trace WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("state: delete trace %q: %w", id, err)
	}
	return nil
}

// =========================================================================
// Approval CRUD
// =========================================================================

// CreateApproval inserts a new approval record.
func (s *PGStore) CreateApproval(ctx context.Context, approval *Approval) error {
	if approval == nil {
		return fmt.Errorf("state: create approval: nil approval")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO approvals
		(id, run_id, level, approver, status, comment, timeout_at, acted_at, plan_hash, revision, tenant_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		approval.ID, approval.RunID, approval.Level, approval.Approver, approval.Status,
		approval.Comment, approval.TimeoutAt, approval.ActedAt, approval.PlanHash, approval.Revision,
		approval.TenantID,
	)
	if err != nil {
		return fmt.Errorf("state: create approval: %w", err)
	}
	return nil
}

// GetApproval returns the approval with the given id, or (nil, nil) if not found.
func (s *PGStore) GetApproval(ctx context.Context, id string) (*Approval, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, run_id, level, approver, status, comment, timeout_at, acted_at, plan_hash, revision, tenant_id
		FROM approvals WHERE id = $1`, id)
	a := &Approval{}
	err := row.Scan(&a.ID, &a.RunID, &a.Level, &a.Approver, &a.Status, &a.Comment, &a.TimeoutAt, &a.ActedAt, &a.PlanHash, &a.Revision, &a.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get approval %q: %w", id, err)
	}
	return a, nil
}

// UpdateApproval overwrites all mutable columns of an existing approval and
// bumps its revision so any in-flight decision CAS (UpdateApprovalIfPending)
// that read the old revision loses and must re-read.
func (s *PGStore) UpdateApproval(ctx context.Context, approval *Approval) error {
	if approval == nil {
		return fmt.Errorf("state: update approval: nil approval")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE approvals SET
		run_id=$1, level=$2, approver=$3, status=$4, comment=$5, timeout_at=$6, acted_at=$7, plan_hash=$8, revision=revision+1, tenant_id=$9
		WHERE id=$10`,
		approval.RunID, approval.Level, approval.Approver, approval.Status, approval.Comment,
		approval.TimeoutAt, approval.ActedAt, approval.PlanHash, approval.TenantID, approval.ID,
	)
	if err != nil {
		return fmt.Errorf("state: update approval %q: %w", approval.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("state: update approval %q: not found", approval.ID)
	}
	return nil
}

// UpdateApprovalIfPending is the compare-and-set variant of UpdateApproval:
// it applies the update only when the stored row is still in status
// "pending" AND its revision is the one the caller read. The revision check
// is what prevents two concurrent partial votes (both leaving the row
// pending) from silently overwriting each other: the second writer carries
// a stale revision, so it loses the CAS and the caller re-reads and retries.
// It returns true when the update was applied and false otherwise.
func (s *PGStore) UpdateApprovalIfPending(ctx context.Context, approval *Approval) (bool, error) {
	if approval == nil {
		return false, fmt.Errorf("state: update approval if pending: nil approval")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE approvals SET
		run_id=$1, level=$2, approver=$3, status=$4, comment=$5, timeout_at=$6, acted_at=$7, plan_hash=$8, revision=revision+1, tenant_id=$9
		WHERE id=$10 AND status='pending' AND revision=$11`,
		approval.RunID, approval.Level, approval.Approver, approval.Status, approval.Comment,
		approval.TimeoutAt, approval.ActedAt, approval.PlanHash, approval.TenantID, approval.ID, approval.Revision,
	)
	if err != nil {
		return false, fmt.Errorf("state: update approval %q if pending: %w", approval.ID, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListApprovals returns approvals matching the filter, ordered by timeout_at ascending.
func (s *PGStore) ListApprovals(ctx context.Context, filter ApprovalFilter) ([]*Approval, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.RunID != "" {
		clauses = append(clauses, "run_id = $%d")
		args = append(args, filter.RunID)
	}
	if filter.Level != "" {
		clauses = append(clauses, "level = $%d")
		args = append(args, filter.Level)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = $%d")
		args = append(args, filter.Status)
	}
	// Tenant predicate. Appended LAST so the placeholder numbering matches the
	// append order regardless of which optional filters were set.
	if filter.TenantID != "" {
		clauses = append(clauses, "tenant_id = $%d")
		args = append(args, filter.TenantID)
	}

	q := `SELECT id, run_id, level, approver, status, comment, timeout_at, acted_at, plan_hash, revision, tenant_id FROM approvals`
	if len(clauses) > 0 {
		q += " WHERE " + pgJoinPlaceholders(clauses)
	}
	q += " ORDER BY timeout_at ASC"
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args)) // #nosec G202 -- placeholder index computed from bound args; no value inlined
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list approvals: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Approval
	for rows.Next() {
		a := &Approval{}
		if err := rows.Scan(&a.ID, &a.RunID, &a.Level, &a.Approver, &a.Status, &a.Comment, &a.TimeoutAt, &a.ActedAt, &a.PlanHash, &a.Revision, &a.TenantID); err != nil {
			return nil, fmt.Errorf("state: list approvals scan: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list approvals rows: %w", err)
	}
	return out, nil
}

// DeleteApproval removes an approval by id.
func (s *PGStore) DeleteApproval(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM approvals WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("state: delete approval %q: %w", id, err)
	}
	return nil
}

// =========================================================================
// Lock CRUD
// =========================================================================

// CreateLock inserts a new lock record. The scope has a UNIQUE constraint,
// so attempting to create a second lock on the same scope will fail with a
// constraint violation.
func (s *PGStore) CreateLock(ctx context.Context, lock *Lock) error {
	if lock == nil {
		return fmt.Errorf("state: create lock: nil lock")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO locks
		(id, scope, owner, ttl_seconds, acquired_at, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6)`,
		lock.ID, lock.Scope, lock.Owner, lock.TTLSeconds, lock.AcquiredAt, lock.ExpiresAt,
	)
	if err != nil {
		return fmt.Errorf("state: create lock: %w", err)
	}
	return nil
}

// GetLock returns the lock with the given id, or (nil, nil) if not found.
func (s *PGStore) GetLock(ctx context.Context, id string) (*Lock, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, scope, owner, ttl_seconds, acquired_at, expires_at
		FROM locks WHERE id = $1`, id)
	l := &Lock{}
	err := row.Scan(&l.ID, &l.Scope, &l.Owner, &l.TTLSeconds, &l.AcquiredAt, &l.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get lock %q: %w", id, err)
	}
	return l, nil
}

// GetLockByScope returns the lock for the given scope, or (nil, nil) if none.
func (s *PGStore) GetLockByScope(ctx context.Context, scope string) (*Lock, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, scope, owner, ttl_seconds, acquired_at, expires_at
		FROM locks WHERE scope = $1`, scope)
	l := &Lock{}
	err := row.Scan(&l.ID, &l.Scope, &l.Owner, &l.TTLSeconds, &l.AcquiredAt, &l.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get lock by scope %q: %w", scope, err)
	}
	return l, nil
}

// UpdateLock overwrites all mutable columns of an existing lock.
func (s *PGStore) UpdateLock(ctx context.Context, lock *Lock) error {
	if lock == nil {
		return fmt.Errorf("state: update lock: nil lock")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE locks SET
		scope=$1, owner=$2, ttl_seconds=$3, acquired_at=$4, expires_at=$5
		WHERE id=$6`,
		lock.Scope, lock.Owner, lock.TTLSeconds, lock.AcquiredAt, lock.ExpiresAt, lock.ID,
	)
	if err != nil {
		return fmt.Errorf("state: update lock %q: %w", lock.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("state: update lock %q: not found", lock.ID)
	}
	return nil
}

// UpdateLockOwnedBy atomically updates the owner (and ttl/acquired/expires)
// of the lock with the given id, but only when the lock has expired
// (expires_at <= now). It returns the number of rows affected so callers
// can detect concurrent races: 0 means another actor already performed the
// update and the caller should retry.
func (s *PGStore) UpdateLockOwnedBy(ctx context.Context, id string, owner string, ttlSeconds int, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE locks SET
		owner=$1, ttl_seconds=$2, acquired_at=$3, expires_at=$4
		WHERE id=$5 AND expires_at <= $6`,
		owner, ttlSeconds, now, now.Add(time.Duration(ttlSeconds)*time.Second), id, now,
	)
	if err != nil {
		return 0, fmt.Errorf("state: update lock owned by %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ListLocks returns all locks, ordered by expires_at ascending.
func (s *PGStore) ListLocks(ctx context.Context) ([]*Lock, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, scope, owner, ttl_seconds, acquired_at, expires_at
		FROM locks ORDER BY expires_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("state: list locks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Lock
	for rows.Next() {
		l := &Lock{}
		if err := rows.Scan(&l.ID, &l.Scope, &l.Owner, &l.TTLSeconds, &l.AcquiredAt, &l.ExpiresAt); err != nil {
			return nil, fmt.Errorf("state: list locks scan: %w", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list locks rows: %w", err)
	}
	return out, nil
}

// DeleteLock removes a lock by id.
func (s *PGStore) DeleteLock(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM locks WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("state: delete lock %q: %w", id, err)
	}
	return nil
}

// DeleteLockByIDAndOwner deletes the lock identified by id but only when it
// is still owned by owner. Ownership check and delete happen inside a single
// statement so a concurrent ForceAcquire takeover (which reuses the same row
// id with a new owner) can never be deleted by the stale owner. It returns
// false when no row matched (lock taken over by another owner or already
// gone).
func (s *PGStore) DeleteLockByIDAndOwner(ctx context.Context, id string, owner string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM locks WHERE id = $1 AND owner = $2`, id, owner)
	if err != nil {
		return false, fmt.Errorf("state: delete lock %q owned by %q: %w", id, owner, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteExpiredLocks removes all locks whose expires_at is before the given
// timestamp and returns the number of rows removed.
func (s *PGStore) DeleteExpiredLocks(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM locks WHERE expires_at < $1`, now)
	if err != nil {
		return 0, fmt.Errorf("state: delete expired locks: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// =========================================================================
// Credential CRUD
// =========================================================================

// CreateCredential inserts a new credential record.
func (s *PGStore) CreateCredential(ctx context.Context, cred *Credential) error {
	if cred == nil {
		return fmt.Errorf("state: create credential: nil credential")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO credentials
		(id, name, type, encrypted_data, created_at, rotated_at, tags, tenant_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		cred.ID, cred.Name, cred.Type, cred.EncryptedData, cred.CreatedAt, cred.RotatedAt, cred.Tags,
		cred.TenantID,
	)
	if err != nil {
		return fmt.Errorf("state: create credential: %w", err)
	}
	return nil
}

// GetCredential returns the credential with the given id, or (nil, nil) if not found.
func (s *PGStore) GetCredential(ctx context.Context, id string) (*Credential, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, name, type, encrypted_data, created_at, rotated_at, tags, tenant_id
		FROM credentials WHERE id = $1`, id)
	c := &Credential{}
	err := row.Scan(&c.ID, &c.Name, &c.Type, &c.EncryptedData, &c.CreatedAt, &c.RotatedAt, &c.Tags, &c.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get credential %q: %w", id, err)
	}
	return c, nil
}

// GetCredentialByName returns the credential with the given unique name, or (nil, nil).
func (s *PGStore) GetCredentialByName(ctx context.Context, name string) (*Credential, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, name, type, encrypted_data, created_at, rotated_at, tags, tenant_id
		FROM credentials WHERE name = $1`, name)
	c := &Credential{}
	err := row.Scan(&c.ID, &c.Name, &c.Type, &c.EncryptedData, &c.CreatedAt, &c.RotatedAt, &c.Tags, &c.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get credential by name %q: %w", name, err)
	}
	return c, nil
}

// UpdateCredential overwrites all mutable columns of an existing credential.
func (s *PGStore) UpdateCredential(ctx context.Context, cred *Credential) error {
	if cred == nil {
		return fmt.Errorf("state: update credential: nil credential")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE credentials SET
		name=$1, type=$2, encrypted_data=$3, created_at=$4, rotated_at=$5, tags=$6, tenant_id=$7
		WHERE id=$8`,
		cred.Name, cred.Type, cred.EncryptedData, cred.CreatedAt, cred.RotatedAt, cred.Tags, cred.TenantID, cred.ID,
	)
	if err != nil {
		return fmt.Errorf("state: update credential %q: %w", cred.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("state: update credential %q: not found", cred.ID)
	}
	return nil
}

// ListCredentials returns all credentials, ordered by name ascending.
func (s *PGStore) ListCredentials(ctx context.Context) ([]*Credential, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, name, type, encrypted_data, created_at, rotated_at, tags, tenant_id
		FROM credentials ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("state: list credentials: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Credential
	for rows.Next() {
		c := &Credential{}
		if err := rows.Scan(&c.ID, &c.Name, &c.Type, &c.EncryptedData, &c.CreatedAt, &c.RotatedAt, &c.Tags, &c.TenantID); err != nil {
			return nil, fmt.Errorf("state: list credentials scan: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list credentials rows: %w", err)
	}
	return out, nil
}

// ListCredentialsForTenant is the TenantScopedListStore capability:
// the tenant-scoped counterpart of ListCredentials with the predicate
// pushed into SQL, so another tenant's rows are never read off disk.
func (s *PGStore) ListCredentialsForTenant(ctx context.Context, tenantID string) ([]*Credential, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, name, type, encrypted_data, created_at, rotated_at, tags, tenant_id
		FROM credentials WHERE tenant_id = $1 ORDER BY name ASC`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("state: list credentials for tenant: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Credential
	for rows.Next() {
		c := &Credential{}
		if err := rows.Scan(&c.ID, &c.Name, &c.Type, &c.EncryptedData, &c.CreatedAt, &c.RotatedAt, &c.Tags, &c.TenantID); err != nil {
			return nil, fmt.Errorf("state: list credentials for tenant scan: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list credentials for tenant rows: %w", err)
	}
	return out, nil
}

// DeleteCredential removes a credential by id.
func (s *PGStore) DeleteCredential(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM credentials WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("state: delete credential %q: %w", id, err)
	}
	return nil
}

// =========================================================================
// Dispatch assignment CRUD
// =========================================================================

// CreateAssignment inserts a new run_assignment row.
func (s *PGStore) CreateAssignment(ctx context.Context, a *Assignment) error {
	if a == nil {
		return fmt.Errorf("state: create assignment: nil assignment")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO run_assignment
		(run_id, owner_node, epoch, state, result, assigned_at, updated_at, tenant_id)
		VALUES ($1,$2,$3,$4,$5,NOW(),NOW(),$6)`,
		a.RunID, a.OwnerNode, a.Epoch, a.State, a.Result,
		a.TenantID,
	)
	if err != nil {
		return fmt.Errorf("state: create assignment for %q: %w", a.RunID, err)
	}
	return nil
}

// GetAssignment returns the assignment for runID, or (nil, nil) if none.
func (s *PGStore) GetAssignment(ctx context.Context, runID string) (*Assignment, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		run_id, owner_node, epoch, state, result, assigned_at, updated_at, tenant_id
		FROM run_assignment WHERE run_id = $1`, runID)
	a := &Assignment{}
	if err := row.Scan(&a.RunID, &a.OwnerNode, &a.Epoch, &a.State, &a.Result, &a.AssignedAt, &a.UpdatedAt, &a.TenantID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("state: get assignment %q: %w", runID, err)
	}
	return a, nil
}

// UpdateAssignmentStateIf is a compare-and-set on (run_id, epoch, state).
// Like the SQLite path it leaves result untouched (see the SQLite method for
// why the old "done" placeholder had to go).
func (s *PGStore) UpdateAssignmentStateIf(ctx context.Context, runID string, epoch int64, expected, next string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE run_assignment
		SET state=$1, updated_at=NOW()
		WHERE run_id=$2 AND epoch=$3 AND state=$4`,
		next, runID, epoch, expected,
	)
	if err != nil {
		return false, fmt.Errorf("state: update assignment %q: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("state: update assignment %q rows: %w", runID, err)
	}
	return n > 0, nil
}

// UpdateAssignmentState transitions an assignment to next if its current
// state is pending or executing. It is the takeover loop's tool for
// reflecting an interrupted run onto its dispatch assignment row: dispatch
// may later reclaim that row (Reassign), so a fixed expected-state CAS
// would race — instead we only touch active rows and stand down when the
// row is already terminal (done/interrupted).
func (s *PGStore) UpdateAssignmentState(ctx context.Context, runID, next string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE run_assignment
		SET state=$1, updated_at=NOW()
		WHERE run_id=$2 AND state IN ($3, $4)`,
		next, runID, AssignStatePending, AssignmentStateExecuting)
	if err != nil {
		return false, fmt.Errorf("state: update assignment %q: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("state: update assignment %q rows: %w", runID, err)
	}
	return n > 0, nil
}

// Reassign bumps the epoch and resets state to pending for a run.
func (s *PGStore) Reassign(ctx context.Context, runID string, prevEpoch int64, newNode string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE run_assignment
		SET owner_node=$1, epoch=epoch+1, state=$2, result='', updated_at=NOW()
		WHERE run_id=$3 AND epoch=$4`,
		newNode, AssignStatePending, runID, prevEpoch,
	)
	if err != nil {
		return false, fmt.Errorf("state: reassign %q: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("state: reassign %q rows: %w", runID, err)
	}
	return n > 0, nil
}

// ReclaimAssignment bumps the epoch and re-points a stale pending assignment
// at newNode. Unlike Reassign it also CASes on state=pending, so a worker that
// claimed the row in the meantime (pending→executing, same epoch) beats the
// reclaim instead of being overwritten.
func (s *PGStore) ReclaimAssignment(ctx context.Context, runID string, epoch int64, newNode string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE run_assignment
		SET owner_node=$1, epoch=epoch+1, state=$2, result='', updated_at=NOW()
		WHERE run_id=$3 AND epoch=$4 AND state=$2`,
		newNode, AssignStatePending, runID, epoch,
	)
	if err != nil {
		return false, fmt.Errorf("state: reclaim assignment %q: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("state: reclaim assignment %q rows: %w", runID, err)
	}
	return n > 0, nil
}

// ListAssignments returns assignments matching the filter, ordered by
// assigned_at ascending.
func (s *PGStore) ListAssignments(ctx context.Context, filter AssignmentFilter) ([]*Assignment, error) {
	var (
		clauses []string
		args    []any
		idx     int
	)
	next := func() int {
		idx++
		return idx
	}
	if filter.RunID != "" {
		clauses = append(clauses, fmt.Sprintf("run_id = $%d", next()))
		args = append(args, filter.RunID)
	}
	if filter.OwnerNode != "" {
		clauses = append(clauses, fmt.Sprintf("owner_node = $%d", next()))
		args = append(args, filter.OwnerNode)
	}
	if filter.State != "" {
		clauses = append(clauses, fmt.Sprintf("state = $%d", next()))
		args = append(args, filter.State)
	}
	if len(filter.ExcludeStates) > 0 {
		placeholders := make([]string, len(filter.ExcludeStates))
		for i := range filter.ExcludeStates {
			placeholders[i] = fmt.Sprintf("$%d", next())
			args = append(args, filter.ExcludeStates[i])
		}
		clauses = append(clauses, "state NOT IN ("+strings.Join(placeholders, ",")+")") // #nosec G202 -- fragments static, values bound
	}
	// Tenant predicate. Appended LAST so the placeholder numbering matches the
	// append order regardless of which optional filters were set.
	if filter.TenantID != "" {
		clauses = append(clauses, fmt.Sprintf("tenant_id = $%d", next()))
		args = append(args, filter.TenantID)
	}

	q := `SELECT run_id, owner_node, epoch, state, result, assigned_at, updated_at, tenant_id
		FROM run_assignment`
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ") // #nosec G202 -- clause fragments are static; all values bind via placeholders
	}
	q += " ORDER BY assigned_at ASC"
	if filter.Limit > 0 {
		q += " LIMIT $" + strconv.Itoa(next()) // #nosec G202 -- static fragment; value bound via placeholder
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list assignments: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Assignment
	for rows.Next() {
		a := &Assignment{}
		if err := rows.Scan(&a.RunID, &a.OwnerNode, &a.Epoch, &a.State, &a.Result, &a.AssignedAt, &a.UpdatedAt, &a.TenantID); err != nil {
			return nil, fmt.Errorf("state: list assignments scan: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list assignments rows: %w", err)
	}
	return out, nil
}

// DeleteAssignment removes the assignment for a run. Idempotent.
func (s *PGStore) DeleteAssignment(ctx context.Context, runID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM run_assignment WHERE run_id = $1`, runID); err != nil {
		return fmt.Errorf("state: delete assignment %q: %w", runID, err)
	}
	return nil
}

// SetAssignmentResult writes the terminal result onto an assignment row.
//
// The result must be one of the frozen assignment-result verdicts
// (completed | failed | rolled_back); see the SQLite implementation for why.
func (s *PGStore) SetAssignmentResult(ctx context.Context, runID string, epoch int64, result string) error {
	if !isAssignResult(result) {
		return fmt.Errorf("state: set result for %q: %q is not an assignment result (%v)", runID, result, assignResultOrder)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE run_assignment SET result=$1, updated_at=NOW() WHERE run_id=$2 AND epoch=$3`,
		result, runID, epoch)
	if err != nil {
		return fmt.Errorf("state: set result for %q: %w", runID, err)
	}
	return nil
}

// ListClusterNodes returns every registered cluster node, ordered by id.
func (s *PGStore) ListClusterNodes(ctx context.Context) ([]ClusterNode, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, address, role, status, last_heartbeat, joined_at, capabilities FROM cluster_nodes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("state: list cluster nodes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var nodes []ClusterNode
	for rows.Next() {
		var n ClusterNode
		if err := rows.Scan(&n.ID, &n.Address, &n.Role, &n.Status, &n.LastHeartbeat, &n.JoinedAt, &n.Capabilities); err != nil {
			return nil, fmt.Errorf("state: list cluster nodes scan: %w", err)
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list cluster nodes rows: %w", err)
	}
	return nodes, nil
}

// AssignmentSummary aggregates run_assignment rows for the cluster status view.
func (s *PGStore) AssignmentSummary(ctx context.Context) (*AssignmentSummary, error) {
	summary := &AssignmentSummary{Counts: map[string]int{}, NodeLoad: map[string]int{}}

	rows, err := s.db.QueryContext(ctx,
		`SELECT state, owner_node, COUNT(*) FROM run_assignment GROUP BY state, owner_node`)
	if err != nil {
		return nil, fmt.Errorf("state: assignment summary: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var state, node string
		var count int
		if err := rows.Scan(&state, &node, &count); err != nil {
			return nil, fmt.Errorf("state: assignment summary scan: %w", err)
		}
		summary.Counts[state] += count
		if state == AssignStatePending || state == AssignmentStateExecuting {
			summary.NodeLoad[node] += count
			summary.TotalActive += count
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: assignment summary rows: %w", err)
	}
	return summary, nil
}

// BatchSummary returns the per-batch progress of a run. The current batch is
// the first non-terminal one (the executor resumes there); 0 means all done.
func (s *PGStore) BatchSummary(ctx context.Context, runID string) (*BatchSummary, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT batch_no, status, total_hosts, succeeded, failed
		 FROM batches WHERE run_id = $1 ORDER BY batch_no`, runID)
	if err != nil {
		return nil, fmt.Errorf("state: batch summary %q: %w", runID, err)
	}
	defer func() { _ = rows.Close() }()

	summary := &BatchSummary{Batches: []BatchProgress{}}
	for rows.Next() {
		var bp BatchProgress
		if err := rows.Scan(&bp.BatchNo, &bp.Status, &bp.TotalHosts, &bp.Succeeded, &bp.Failed); err != nil {
			return nil, fmt.Errorf("state: batch summary scan: %w", err)
		}
		if summary.CurrentBatchNo == 0 && !batchDoneStates[bp.Status] {
			summary.CurrentBatchNo = bp.BatchNo
		}
		if batchDoneStates[bp.Status] {
			summary.DoneBatches++
		}
		summary.Batches = append(summary.Batches, bp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: batch summary rows: %w", err)
	}
	summary.TotalBatches = len(summary.Batches)
	return summary, nil
}

// =========================================================================
// Audit CRUD
// =========================================================================

// CreateAudit inserts a new audit log entry.
func (s *PGStore) CreateAudit(ctx context.Context, audit *Audit) error {
	if audit == nil {
		return fmt.Errorf("state: create audit: nil audit")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO audit
		(id, run_id, action, actor, target, result, timestamp, tenant_id, prev_hash, curr_hash)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		audit.ID, audit.RunID, audit.Action, audit.Actor, audit.Target, audit.Result, audit.Timestamp,
		audit.TenantID, audit.PrevHash, audit.CurrHash,
	)
	if err != nil {
		return fmt.Errorf("state: create audit: %w", err)
	}
	return nil
}

// UpdateAuditChain stamps the chain hashes onto an audit row. The audit WORM
// triggers compare every content column and deliberately ignore prev_hash and
// curr_hash, so this is the one update they permit — the chain builder has to
// write the hashes after insert, because a row's position in the chain is not
// known until the row before it exists.
func (s *PGStore) UpdateAuditChain(ctx context.Context, id string, prevHash string, currHash string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE audit SET prev_hash=$1, curr_hash=$2 WHERE id=$3`,
		prevHash, currHash, id,
	)
	if err != nil {
		return fmt.Errorf("state: update audit chain %q: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("state: update audit chain %q: rows affected: %w", id, err)
	} else if n == 0 {
		// Silently succeeding here would leave a gap in the chain that only
		// surfaces much later, at verification time.
		return fmt.Errorf("state: update audit chain %q: not found", id)
	}
	return nil
}

// UpdateTraceChain stamps only the chain columns onto a trace row, leaving
// every content column untouched. Twin of UpdateAuditChain; see Store for why
// the write surface is this narrow.
func (s *PGStore) UpdateTraceChain(ctx context.Context, id string, prevHash string, currHash string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE trace SET prev_hash=$1, curr_hash=$2 WHERE id=$3`,
		prevHash, currHash, id,
	)
	if err != nil {
		return fmt.Errorf("state: update trace chain %q: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("state: update trace chain %q: rows affected: %w", id, err)
	} else if n == 0 {
		// Silently succeeding here would leave a gap in the chain that only
		// surfaces much later, at verification time.
		return fmt.Errorf("state: update trace chain %q: not found", id)
	}
	return nil
}

// GetAudit returns the audit entry with the given id, or (nil, nil) if not found.
func (s *PGStore) GetAudit(ctx context.Context, id string) (*Audit, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, run_id, action, actor, target, result, timestamp, tenant_id, prev_hash, curr_hash
		FROM audit WHERE id = $1`, id)
	a := &Audit{}
	err := row.Scan(&a.ID, &a.RunID, &a.Action, &a.Actor, &a.Target, &a.Result, &a.Timestamp, &a.TenantID, &a.PrevHash, &a.CurrHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: get audit %q: %w", id, err)
	}
	return a, nil
}

// ListAudits returns audit entries matching the filter, ordered by timestamp descending.
func (s *PGStore) ListAudits(ctx context.Context, filter AuditFilter) ([]*Audit, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.RunID != "" {
		clauses = append(clauses, "run_id = $%d")
		args = append(args, filter.RunID)
	}
	if filter.Action != "" {
		clauses = append(clauses, "action = $%d")
		args = append(args, filter.Action)
	}
	if filter.Actor != "" {
		clauses = append(clauses, "actor = $%d")
		args = append(args, filter.Actor)
	}
	if filter.Target != "" {
		clauses = append(clauses, "target = $%d")
		args = append(args, filter.Target)
	}
	if !filter.Before.IsZero() {
		clauses = append(clauses, "timestamp < $%d")
		args = append(args, filter.Before)
	}
	// Tenant predicate. Appended LAST so the placeholder numbering matches the
	// append order regardless of which optional filters were set.
	if filter.TenantID != "" {
		clauses = append(clauses, "tenant_id = $%d")
		args = append(args, filter.TenantID)
	}

	q := `SELECT id, run_id, action, actor, target, result, timestamp, tenant_id, prev_hash, curr_hash FROM audit`
	if len(clauses) > 0 {
		q += " WHERE " + pgJoinPlaceholders(clauses)
	}
	q += " ORDER BY timestamp DESC"
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	if filter.Offset > 0 {
		args = append(args, filter.Offset)
		q += fmt.Sprintf(" OFFSET $%d", len(args)) // #nosec G202 -- placeholder index computed from bound args; no value inlined
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list audits: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Audit
	for rows.Next() {
		a := &Audit{}
		if err := rows.Scan(&a.ID, &a.RunID, &a.Action, &a.Actor, &a.Target, &a.Result, &a.Timestamp, &a.TenantID, &a.PrevHash, &a.CurrHash); err != nil {
			return nil, fmt.Errorf("state: list audits scan: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list audits rows: %w", err)
	}
	return out, nil
}

// ListAuditChainPage returns one page of audit rows in ascending chain order
// (timestamp, id), starting strictly after the cursor. See Store for why the
// chain gets its own read instead of a ListAudits filter.
func (s *PGStore) ListAuditChainPage(ctx context.Context, after *AuditCursor, limit int, tenantID string) ([]*Audit, error) {
	q, args := pgAuditChainPageSQL(after, limit, tenantID)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list audit chain page: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*Audit
	for rows.Next() {
		a := &Audit{}
		if err := rows.Scan(&a.ID, &a.RunID, &a.Action, &a.Actor, &a.Target, &a.Result, &a.Timestamp, &a.TenantID, &a.PrevHash, &a.CurrHash); err != nil {
			return nil, fmt.Errorf("state: list audit chain page scan: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list audit chain page rows: %w", err)
	}
	return out, nil
}

// FirstUnsealedAudit returns the earliest row (in chain order) whose curr_hash
// is still empty. The partial index idx_audit_unsealed makes this a single
// index probe when nothing is pending, which is the steady state.
func (s *PGStore) FirstUnsealedAudit(ctx context.Context, tenantID string) (*Audit, error) {
	q := `SELECT id, run_id, action, actor, target, result, timestamp, tenant_id, prev_hash, curr_hash
		FROM audit WHERE curr_hash = ''`
	var args []any
	if tenantID != "" {
		args = append(args, tenantID)
		q += fmt.Sprintf(" AND tenant_id = $%d", len(args))
	}
	q += " ORDER BY timestamp ASC, id ASC LIMIT 1"

	a := &Audit{}
	err := s.db.QueryRowContext(ctx, q, args...).Scan(
		&a.ID, &a.RunID, &a.Action, &a.Actor, &a.Target, &a.Result, &a.Timestamp, &a.TenantID, &a.PrevHash, &a.CurrHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: first unsealed audit: %w", err)
	}
	return a, nil
}

// AuditChainPredecessor returns the row immediately before the cursor in chain
// order, or (nil, nil) when the cursor is the first visible row. Row-value
// comparison keeps this an index range on idx_audit_chain, the same shape
// pgAuditChainPageSQL uses.
func (s *PGStore) AuditChainPredecessor(ctx context.Context, before AuditCursor, tenantID string) (*Audit, error) {
	q := `SELECT id, run_id, action, actor, target, result, timestamp, tenant_id, prev_hash, curr_hash
		FROM audit WHERE (timestamp, id) < ($1, $2)`
	args := []any{before.Timestamp, before.ID}
	if tenantID != "" {
		args = append(args, tenantID)
		q += fmt.Sprintf(" AND tenant_id = $%d", len(args))
	}
	q += " ORDER BY timestamp DESC, id DESC LIMIT 1"

	a := &Audit{}
	err := s.db.QueryRowContext(ctx, q, args...).Scan(
		&a.ID, &a.RunID, &a.Action, &a.Actor, &a.Target, &a.Result, &a.Timestamp, &a.TenantID, &a.PrevHash, &a.CurrHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: audit chain predecessor: %w", err)
	}
	return a, nil
}

// pgAuditChainPageSQL builds the paged chain read for PostgreSQL.
//
// The keyset predicate is a ROW-VALUE comparison — (timestamp, id) > ($1, $2) —
// which is the same shape the SQLite side uses, so both backends read the
// chain the same way.
//
// PostgreSQL compares row values lexicographically, column by column, exactly
// like the expanded OR form (timestamp > $1 OR (timestamp = $1 AND id > $2)),
// so the two spellings answer the same question; the row-value form is the
// one a planner can use as a single index range on idx_audit_chain.
//
// On SQLite this spelling was not a preference but a fix: the OR form could
// not be used as a range seek, so every page re-scanned the index from the
// leftmost and the chain walk was quadratic (measured 2026-11-17 on a 100k-row
// chain: 1.94 s -> 235 ms, 19.4 us/row -> 2.35 us/row). PostgreSQL's planner
// can already use the index for each arm of the OR, so it was not quadratic —
// but the two backends reading the chain differently is exactly the kind of
// drift this project's own tests exist to catch, and the plan shape is now
// asserted on both sides.
func pgAuditChainPageSQL(after *AuditCursor, limit int, tenantID string) (string, []any) {
	var (
		clauses []string
		args    []any
	)
	// Keyset predicate. PostgreSQL compares TIMESTAMPTZ values, so unlike
	// SQLite this keeps sub-second precision and does not round.
	if after != nil {
		args = append(args, after.Timestamp)
		ts := len(args)
		args = append(args, after.ID)
		clauses = append(clauses, fmt.Sprintf("(timestamp, id) > ($%d, $%d)", ts, len(args)))
	}
	// Tenant predicate appended last, matching the arg/clause order convention
	// the other list queries use.
	if tenantID != "" {
		args = append(args, tenantID)
		clauses = append(clauses, fmt.Sprintf("tenant_id = $%d", len(args)))
	}
	if limit <= 0 {
		limit = DefaultAuditChainPageSize
	}
	args = append(args, limit)

	q := `SELECT id, run_id, action, actor, target, result, timestamp, tenant_id, prev_hash, curr_hash FROM audit`
	if len(clauses) > 0 {
		// Joined, not run through pgJoinPlaceholders: that helper renumbers one
		// placeholder per clause, and the keyset predicate binds two.
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += fmt.Sprintf(" ORDER BY timestamp ASC, id ASC LIMIT $%d", len(args)) // #nosec G202 -- placeholder index computed from bound args; no value inlined
	return q, args
}
