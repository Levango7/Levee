// pgstore_support.go contains private helpers used by pgstore.go. They are
// kept in a separate file so pgstore.go stays a 1:1 mirror of sqlite.go and
// reviewers can diff the two implementations column-by-column.
//
// All helpers are package-private; nothing here is part of the public Store
// surface.

package state

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// pgxParseConfig wraps pgx.ParseConfig so the import stays in this file only.
// It returns a *pgx.ConnConfig that stdlib.OpenDB can consume.
func pgxParseConfig(dsn string) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// applyPGPoolConfig maps PGPoolConfig onto *sql.DB setters. Zero values are
// ignored so the database/sql defaults apply.
func applyPGPoolConfig(db *sql.DB, cfg PGPoolConfig) {
	if cfg.MaxOpenConns > 0 {
		db.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		db.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	}
	if cfg.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	}
}

// pgJoinPlaceholders joins filter clauses (each containing a "$%d" template)
// into a single " AND "-separated string with sequential PostgreSQL
// placeholder numbers ($1, $2, ...). The clauses are processed in order and
// the placeholder index increments by 1 for each clause, matching the order
// in which the corresponding args were appended by the caller.
//
// Example:
//
//	clauses := []string{"status = $%d", "creator = $%d"}
//	pgJoinPlaceholders(clauses) // "status = $1 AND creator = $2"
func pgJoinPlaceholders(clauses []string) string {
	out := make([]string, len(clauses))
	for i, c := range clauses {
		out[i] = fmt.Sprintf(c, i+1)
	}
	return strings.Join(out, " AND ")
}

// pgMigrations lists the forward PostgreSQL upgrade steps, mirroring
// migrations on the SQLite side. Same shape rules apply: ascending, starting
// at pgBaseSchemaVersion+1, gapless, ending at pgCurrentSchemaVersion; and
// pgschema.sql gains the matching change so fresh databases land directly on
// pgCurrentSchemaVersion (see migrations for the full convention).
var pgMigrations = []migrationStep{
	{
		// SA-018: credentials.tags (see migrations on the SQLite side).
		// The statement is dialect-compatible; kept as its own table so a
		// future PG-only step (e.g. types, functions) can diverge freely.
		version: 2,
		stmts: []string{
			`ALTER TABLE credentials ADD COLUMN tags TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// A1 (engine wiring): runs.plan_json (see migrations on the
		// SQLite side). Statement is dialect-compatible.
		version: 3,
		stmts: []string{
			`ALTER TABLE runs ADD COLUMN plan_json TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// D-1 v2 (approval/plan binding + concurrent-vote CAS): approvals
		// gains plan_hash and revision (see migrations on the SQLite side).
		// Both statements are dialect-compatible; fresh databases get them
		// from pgschema.sql directly.
		version: 4,
		stmts: []string{
			`ALTER TABLE approvals ADD COLUMN plan_hash TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE approvals ADD COLUMN revision BIGINT NOT NULL DEFAULT 0`,
		},
	},
	{
		// Multi-tenancy: tenant_id on every tenant-owned table (see the v6
		// step in migrations for the full rationale and the three backfill
		// rules). locks is deliberately absent — host exclusion stays global.
		//
		// Only the parts that genuinely differ from SQLite live here: the
		// backfill uses PostgreSQL string functions (split_part instead of
		// instr/substr) and the WORM trigger is a plpgsql function that must
		// be replaced to pick up tenant_id.
		//
		// The three tables below are CREATED here, before the ALTERs touch
		// them. inventory_groups and targets arrived in pgschema.sql on
		// 2026-08-25 (d2aa3c5) and run_assignment on 2026-09-10 (e18dc0d),
		// but no forward step ever created them — they only exist in a
		// database built from pgschema.sql. A database created before those
		// commits and upgraded forward therefore reaches this step WITHOUT
		// them, and the ALTERs below would fail with "relation does not
		// exist", which is a hard startup failure. Creating them here turns
		// that into the same shape a fresh database has.
		//
		// The column sets are the ORIGINAL (pre-tenant_id) shapes, because
		// this step's own ALTERs add tenant_id afterwards; copying
		// pgschema.sql's current shape (which already carries tenant_id)
		// would make the ALTERs fail with "duplicate column". The result is
		// identical to pgschema.sql's shape.
		//
		// run_assignment is created WITHOUT the result-domain CHECK: that
		// constraint belongs to the v10 step, which backfills the values
		// first and then adds the constraint. Creating it here would make
		// v10's guard (which checks only the constraint name) skip adding it,
		// and the two shapes would diverge.
		//
		// Why editing a RELEASED step is safe here: a database can only
		// have recorded version >= 5 if it got past this step, and getting
		// past it required these three tables to exist. So every
		// already-migrated database has them, and CREATE TABLE IF NOT
		// EXISTS is a no-op for those.
		//
		// The DDL below is PostgreSQL-specific and must not be copied from
		// the SQLite step: labels is JSONB (inventory_pg.go casts to it),
		// reachable is BOOLEAN, and the timestamps are TIMESTAMPTZ with
		// DEFAULT NOW().
		version: 5,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS inventory_groups (
    id         TEXT        PRIMARY KEY,
    name       TEXT        NOT NULL UNIQUE,
    parent_id  TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
)`,
			`CREATE TABLE IF NOT EXISTS targets (
    id              TEXT        PRIMARY KEY,
    hostname        TEXT        NOT NULL,
    port            INTEGER     NOT NULL DEFAULT 22,
    channel_type    TEXT        NOT NULL DEFAULT 'ssh',
    credential_ref  TEXT        NOT NULL DEFAULT '',
    labels          JSONB       NOT NULL DEFAULT '{}',
    group_id        TEXT,
    status          TEXT        NOT NULL DEFAULT 'active',
    reachable       BOOLEAN     NOT NULL DEFAULT FALSE,
    last_checked_at TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (hostname, port),
    FOREIGN KEY (group_id) REFERENCES inventory_groups (id) ON DELETE SET NULL
)`,
			`CREATE TABLE IF NOT EXISTS run_assignment (
    run_id      TEXT PRIMARY KEY,
    owner_node  TEXT NOT NULL,
    epoch       BIGINT NOT NULL,
    state       TEXT NOT NULL,
    result      TEXT NOT NULL DEFAULT '',
    assigned_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (run_id, epoch)
)`,
			// The business indexes on targets, and the two on
			// run_assignment, exist in pgschema.sql but were never created
			// by a step, so an upgraded database would otherwise filter
			// targets by group or status — and list assignments by owner or
			// state — with a full scan.
			`CREATE INDEX IF NOT EXISTS idx_targets_group ON targets (group_id)`,
			`CREATE INDEX IF NOT EXISTS idx_targets_status ON targets (status)`,
			`CREATE INDEX IF NOT EXISTS idx_assignment_owner_state ON run_assignment (owner_node, state)`,
			`CREATE INDEX IF NOT EXISTS idx_assignment_state ON run_assignment (state)`,

			`ALTER TABLE runs ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE batches ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE steps ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE trace ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE approvals ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE audit ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE credentials ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE inventory_groups ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE targets ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE run_assignment ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`,

			`CREATE INDEX IF NOT EXISTS idx_runs_tenant     ON runs (tenant_id)`,
			`CREATE INDEX IF NOT EXISTS idx_batches_tenant ON batches (tenant_id)`,
			`CREATE INDEX IF NOT EXISTS idx_steps_tenant   ON steps (tenant_id)`,
			`CREATE INDEX IF NOT EXISTS idx_trace_tenant   ON trace (tenant_id)`,
			`CREATE INDEX IF NOT EXISTS idx_approvals_tenant ON approvals (tenant_id)`,
			`CREATE INDEX IF NOT EXISTS idx_audit_tenant   ON audit (tenant_id)`,
			`CREATE INDEX IF NOT EXISTS idx_credentials_tenant ON credentials (tenant_id)`,
			`CREATE INDEX IF NOT EXISTS idx_inventory_groups_tenant ON inventory_groups (tenant_id)`,
			`CREATE INDEX IF NOT EXISTS idx_targets_tenant ON targets (tenant_id)`,
			`CREATE INDEX IF NOT EXISTS idx_assignment_tenant ON run_assignment (tenant_id)`,

			// Rule 1: runs carrying a legacy "tenant:<id>|..." IncidentID tag.
			`UPDATE runs SET tenant_id = split_part(incident_id, '|', 1)` +
				` WHERE incident_id LIKE 'tenant:%' AND position('|' in incident_id) > 0`,
			`UPDATE runs SET tenant_id = substr(incident_id, 8)` +
				` WHERE incident_id LIKE 'tenant:%' AND position('|' in incident_id) = 0`,
			// Rule 1 remainder.
			`UPDATE runs SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,

			// Rule 2: run-scoped children inherit the parent run's tenant.
			`UPDATE batches SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = batches.run_id) WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE steps   SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = steps.run_id)   WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE trace   SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = trace.run_id)   WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE approvals SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = approvals.run_id) WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE audit   SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = audit.run_id)   WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE run_assignment SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = run_assignment.run_id) WHERE run_id IN (SELECT id FROM runs)`,

			// Rule 3: no run parent to inherit from.
			`UPDATE credentials      SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,
			`UPDATE inventory_groups SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,
			`UPDATE targets          SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,
			`UPDATE audit            SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,

			// Replace the WORM function so tenant_id joins the immutable set
			// (CREATE OR REPLACE FUNCTION is atomic in PostgreSQL).
			`CREATE OR REPLACE FUNCTION levee_worm_prevent_trace_update() RETURNS TRIGGER AS $fn$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
       OR NEW.run_id IS DISTINCT FROM OLD.run_id
       OR NEW.event IS DISTINCT FROM OLD.event
       OR NEW.actor IS DISTINCT FROM OLD.actor
       OR NEW.detail IS DISTINCT FROM OLD.detail
       OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.timestamp IS DISTINCT FROM OLD.timestamp THEN
        RAISE EXCEPTION 'WORM violation: trace content fields cannot be updated';
    END IF;
    RETURN NEW;
END;
$fn$ LANGUAGE plpgsql`,
		},
	},
	{
		// v6 (PostgreSQL): the audit action log joins the tamper-evident set.
		// See the SQLite v7 step in migrate.go for the full rationale; only
		// the trigger syntax differs here.
		//
		// The chain is GLOBAL rather than per-run: audit rows with an empty
		// run_id are the login / config / credential actions, and a per-run
		// chain structurally cannot cover them.
		version: 6,
		stmts: []string{
			`ALTER TABLE audit ADD COLUMN prev_hash TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE audit ADD COLUMN curr_hash TEXT NOT NULL DEFAULT ''`,
			`CREATE INDEX IF NOT EXISTS idx_audit_chain ON audit (timestamp, id)`,
			`CREATE OR REPLACE FUNCTION levee_worm_prevent_audit_update() RETURNS TRIGGER AS $fn$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
       OR NEW.run_id IS DISTINCT FROM OLD.run_id
       OR NEW.action IS DISTINCT FROM OLD.action
       OR NEW.actor IS DISTINCT FROM OLD.actor
       OR NEW.target IS DISTINCT FROM OLD.target
       OR NEW.result IS DISTINCT FROM OLD.result
       OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.timestamp IS DISTINCT FROM OLD.timestamp THEN
        RAISE EXCEPTION 'WORM violation: audit content fields cannot be updated';
    END IF;
    RETURN NEW;
END;
$fn$ LANGUAGE plpgsql`,
			`CREATE OR REPLACE FUNCTION levee_worm_prevent_audit_delete() RETURNS TRIGGER AS $fn$
BEGIN
    RAISE EXCEPTION 'WORM violation: audit records cannot be deleted';
END;
$fn$ LANGUAGE plpgsql`,
			`DROP TRIGGER IF EXISTS worm_prevent_audit_update ON audit`,
			`CREATE TRIGGER worm_prevent_audit_update
    BEFORE UPDATE ON audit
    FOR EACH ROW
    EXECUTE FUNCTION levee_worm_prevent_audit_update()`,
			`DROP TRIGGER IF EXISTS worm_prevent_audit_delete ON audit`,
			`CREATE TRIGGER worm_prevent_audit_delete
    BEFORE DELETE ON audit
    FOR EACH ROW
    EXECUTE FUNCTION levee_worm_prevent_audit_delete()`,
		},
	},
	{
		// v7 (PostgreSQL): reconcile cluster_nodes with dbschema.ClusterNodesDDL.
		//
		// The DDL is now a single definition (internal/dbschema), but
		// CREATE TABLE IF NOT EXISTS is a no-op on a table that already
		// exists, so databases created before the unification keep the shape
		// their package wrote first. Two historical shapes are live:
		//
		//   * state-first (pgschema.sql): carried `UNIQUE (address)`, which
		//     PostgreSQL backs with the constraint/index
		//     `cluster_nodes_address_key`. This one is a real failure, not
		//     cosmetic: node identity is `id`, and re-registering the same
		//     listener address under a new node id is what failover and
		//     takeover do. Measured on a live PostgreSQL, that unique key made
		//     ten internal/takeover cases fail with SQLSTATE 23505.
		//   * cluster-first (internal/cluster/pg_registry.go): never had the
		//     constraint and never had `capabilities`. The column add is shape
		//     convergence only — no production path reads or writes
		//     capabilities today, so a cluster-first database was not broken.
		//
		// Both statements are idempotent, so a database already at the unified
		// shape replays them as no-ops (which is the fresh-database path too).
		//
		// Residual limit: the drop names the constraint PostgreSQL derives from
		// the shipped DDL. A hand-created table with a differently named UNIQUE
		// on address is out of reach here; `levee doctor` reporting is the place
		// that would surface it, and no such shape is produced by any version
		// this project shipped.
		version: 7,
		stmts: []string{
			`ALTER TABLE cluster_nodes DROP CONSTRAINT IF EXISTS cluster_nodes_address_key`,
			// A unique index by that name is the other way the old shape could
			// have arrived; after the constraint drop this is a no-op, and
			// dropping a constraint-backed index directly would be refused.
			`DROP INDEX IF EXISTS cluster_nodes_address_key`,
			`ALTER TABLE cluster_nodes ADD COLUMN IF NOT EXISTS capabilities TEXT NOT NULL DEFAULT '{}'`,
		},
	},
	{
		// v8 (PostgreSQL): the agent registry becomes durable — see the
		// SQLite v8 step in migrate.go for the rationale and the shape
		// notes (capabilities as a JSON array in TEXT, exactly like
		// cluster_nodes.capabilities rather than targets' jsonb, because
		// nothing filters on the server side; last_heartbeat nullable so
		// "never heartbeated" stays distinguishable).
		//
		// CREATE TABLE IF NOT EXISTS means a fresh database that already
		// got the table from pgschema.sql replays this as a no-op, which
		// is the path TestPGMigrate_V1ToV2_CredentialsTags takes: it pins
		// the ledger at v1 and runs the whole ladder on one shared
		// database, so nothing here may be non-idempotent.
		version: 8,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS agents (` +
				`id TEXT PRIMARY KEY, ` +
				`address TEXT NOT NULL, ` +
				`capabilities TEXT NOT NULL DEFAULT '[]', ` +
				`status TEXT NOT NULL DEFAULT 'idle', ` +
				`last_heartbeat TIMESTAMPTZ, ` +
				`registered_at TIMESTAMPTZ NOT NULL, ` +
				`active_tasks INTEGER NOT NULL DEFAULT 0, ` +
				`completed_tasks BIGINT NOT NULL DEFAULT 0, ` +
				`failed_tasks BIGINT NOT NULL DEFAULT 0, ` +
				`max_concurrent INTEGER NOT NULL DEFAULT 0)`,
			`CREATE INDEX IF NOT EXISTS idx_agents_status ON agents (status)`,
		},
	},
	{
		// P1 (priority/tier split), PG twin of the v9 step in migrations.
		// Same rule: only the unambiguous priority spellings are moved, and
		// approval_level is left untouched so historical rows keep behaving
		// exactly as they do today. IF NOT EXISTS is required here (not just
		// polite): the replay test drives the whole ladder over a fixture that
		// may already carry the column.
		version: 9,
		stmts: []string{
			`ALTER TABLE runs ADD COLUMN IF NOT EXISTS priority TEXT NOT NULL DEFAULT ''`,
			`UPDATE runs SET priority = approval_level WHERE approval_level IN ('low', 'normal', 'urgent')`,
		},
	},
	{
		// run_assignment.result domain (v10), the PostgreSQL half of the SQLite
		// migration. The backfill mirrors migrate.go: the old "done" placeholder
		// (a state name seeded into an empty result) becomes '' — finished, no
		// verdict recorded — while leaked run statuses become 'failed'. '' stays
		// as is. The guard on the ADD CONSTRAINT is what makes the step
		// replay-safe: a fixture built from pgschema.sql already carries it.
		version: 10,
		stmts: []string{
			`UPDATE run_assignment SET result = CASE WHEN result = 'done' THEN '' ELSE 'failed' END WHERE result NOT IN ('', 'completed', 'failed', 'rolled_back')`,
			`DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'run_assignment_result_domain') THEN
        ALTER TABLE run_assignment ADD CONSTRAINT run_assignment_result_domain CHECK (result IN ('', 'completed', 'failed', 'rolled_back'));
    END IF;
END $$`,
		},
	},
	{
		// runs.label / runs.team (v11, mirroring the SQLite step). The create
		// request has carried both since the field was introduced; until now
		// they were echoed in the response and stored nowhere, so the first
		// refresh derived a name from the workflow and lost the team. No
		// backfill: nothing was ever written, and '' is the only truthful value.
		version: 11,
		stmts: []string{
			// IF NOT EXISTS for the same replay reason as v9 above: the replay
			// test drives the whole ladder over a pgschema.sql-built fixture,
			// which already carries the columns.
			`ALTER TABLE runs ADD COLUMN IF NOT EXISTS label TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE runs ADD COLUMN IF NOT EXISTS team TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// StartChange: the PostgreSQL twin of the durable idempotency table.
		version: 12,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS change_idempotency (` +
				`change_id TEXT NOT NULL, ` +
				`idempotency_key TEXT NOT NULL, ` +
				`request_fingerprint TEXT NOT NULL, ` +
				`created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP, ` +
				`PRIMARY KEY (change_id, idempotency_key), ` +
				`FOREIGN KEY (change_id) REFERENCES runs(id) ON DELETE CASCADE)`,
		},
	},
	{
		// AI proposal intake: the PostgreSQL twin of v13 in migrations.
		version: 13,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS ai_proposal_acceptances (` +
				`tenant_id TEXT NOT NULL, ` +
				`proposal_id TEXT NOT NULL, ` +
				`revision INTEGER NOT NULL, ` +
				`idempotency_key TEXT NOT NULL, ` +
				`proposal_digest TEXT NOT NULL, ` +
				`proposal_payload TEXT NOT NULL, ` +
				`change_id TEXT NOT NULL, ` +
				`state TEXT NOT NULL, ` +
				`approval_state TEXT NOT NULL, ` +
				`plan_hash TEXT NOT NULL DEFAULT '', ` +
				`errors_json TEXT NOT NULL DEFAULT '[]', ` +
				`lease_owner TEXT NOT NULL DEFAULT '', ` +
				`lease_until TIMESTAMPTZ, ` +
				`received_at TIMESTAMPTZ NOT NULL, ` +
				`updated_at TIMESTAMPTZ NOT NULL, ` +
				`PRIMARY KEY (tenant_id, proposal_id, revision), ` +
				`UNIQUE (tenant_id, idempotency_key))`,
		},
	},
	{
		// AI proposal governance snapshot: the PostgreSQL twin of v14 in
		// migrations. pgschema.sql gained this table when the manifest landed,
		// but no forward step created it, so databases upgraded from v13 (the
		// common production upgrade path) were left without it while
		// pgCurrentSchemaVersion claimed the schema was current. Fresh
		// databases get the table from pgschema.sql directly.
		version: 14,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS ai_proposal_manifests (` +
				`tenant_id TEXT NOT NULL, ` +
				`proposal_id TEXT NOT NULL, ` +
				`revision INTEGER NOT NULL, ` +
				`change_id TEXT NOT NULL, ` +
				`plan_hash TEXT NOT NULL, ` +
				`manifest_digest TEXT NOT NULL, ` +
				`target_digest TEXT NOT NULL DEFAULT '', ` +
				`workflow_digest TEXT NOT NULL DEFAULT '', ` +
				`rollback_digest TEXT NOT NULL DEFAULT '', ` +
				`evidence_digest TEXT NOT NULL DEFAULT '', ` +
				`policy_risk_level TEXT NOT NULL, ` +
				`approval_tier TEXT NOT NULL, ` +
				`min_approvers INTEGER NOT NULL, ` +
				`approvers_json TEXT NOT NULL DEFAULT '[]', ` +
				`target_hosts_json TEXT NOT NULL DEFAULT '[]', ` +
				`exclude_initiator SMALLINT NOT NULL DEFAULT 0, ` +
				`manifest_expires_at TIMESTAMPTZ NOT NULL, ` +
				`credential_refs_json TEXT NOT NULL DEFAULT '[]', ` +
				`updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), ` +
				`PRIMARY KEY (tenant_id, proposal_id, revision))`,
			`CREATE INDEX IF NOT EXISTS idx_ai_manifests_change ON ai_proposal_manifests (tenant_id, change_id)`,
		},
	},
	{
		// PostgreSQL twin of SQLite v16: explicit pre-dispatch evidence.
		version: 15,
		stmts: []string{
			`ALTER TABLE steps ADD COLUMN not_executed BOOLEAN NOT NULL DEFAULT FALSE`,
		},
	},
	{
		// PostgreSQL twin of SQLite v17: partial index for incremental
		// audit-chain sealing. See internal/state/migrate.go v17 and
		// docs/adr/ADR-012-incremental-audit-sealing.md.
		version: 16,
		stmts: []string{
			`CREATE INDEX IF NOT EXISTS idx_audit_unsealed ON audit (timestamp, id) WHERE curr_hash = ''`,
		},
	},
	{
		// PostgreSQL twin of SQLite v18: the manifest revision-regression
		// trigger. pgschema.sql has it for fresh databases; this step carries
		// it to an upgraded v16 database. OR REPLACE / DROP IF EXISTS /
		// CREATE TRIGGER keeps the step safe to replay.
		version: 17,
		stmts: []string{
			`CREATE OR REPLACE FUNCTION levee_ai_manifest_no_revision_regression() RETURNS TRIGGER AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM ai_proposal_manifests p
        WHERE p.tenant_id = NEW.tenant_id
          AND p.proposal_id = NEW.proposal_id
          AND p.revision > NEW.revision
    ) THEN
        RAISE EXCEPTION 'ai_proposal_manifests: revision regression blocked';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql`,
			`DROP TRIGGER IF EXISTS ai_manifest_revision_no_regression ON ai_proposal_manifests`,
			`CREATE TRIGGER ai_manifest_revision_no_regression
    BEFORE INSERT ON ai_proposal_manifests
    FOR EACH ROW
    EXECUTE FUNCTION levee_ai_manifest_no_revision_regression()`,
		},
	},
}

// MigratePostgres applies the embedded PostgreSQL schema (pgschema.sql) and
// any pending forward migrations to db. It is the exported entry point of
// pgMigrate for packages outside state that must guarantee the LEVEE schema
// before touching data — currently the backup package, whose restore path
// replays migrations onto the target database before inserting dumped rows.
// Idempotent; see pgMigrate for the full semantics.
func MigratePostgres(ctx context.Context, db *sql.DB) error {
	return pgMigrate(ctx, db)
}

// pgSchemaDDLAdvisoryLockKey is the key of the session-level advisory lock
// that serialises all LEVEE schema DDL against one PostgreSQL database.
// Keep in sync with clusterSchemaDDLAdvisoryLockKey in
// internal/cluster/pg_registry.go.
const pgSchemaDDLAdvisoryLockKey int64 = 770_001

// pgMigrate applies the embedded PostgreSQL schema and any pending forward
// migrations to the given database. Idempotent; semantics mirror Migrate:
// fresh databases are built from pgschema.sql in one transaction and land on
// pgCurrentSchemaVersion, versioned databases run only the pending steps,
// each committed atomically with its version row. PostgreSQL DDL is fully
// transactional (including CREATE TRIGGER and function bodies), so every
// step is atomic.
//
// All DDL runs behind a session-level advisory lock: "CREATE ... IF NOT
// EXISTS" is not concurrency-safe (the existence check and the catalog
// insert are not atomic, so two sessions creating the same object abort on
// a catalog unique index such as pg_type_typname_nsp_index), several LEVEE
// nodes may share one database and migrate it at startup, and the cluster
// package applies overlapping objects (cluster_nodes) from another binary.
func pgMigrate(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("state: pg migrate: nil db handle")
	}

	// Reserve one connection and hold the advisory lock on it for the whole
	// migration; every statement below runs on that same connection so a
	// MaxOpenConns=1 pool cannot starve itself while the lock is held.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("state: pg migrate conn: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, pgSchemaDDLAdvisoryLockKey); err != nil {
		return fmt.Errorf("state: pg migrate advisory lock: %w", err)
	}
	// Unlock on a cancellation-proof context; even if the unlock itself
	// cannot run, closing the connection below releases the session lock.
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx),
			`SELECT pg_advisory_unlock($1)`, pgSchemaDDLAdvisoryLockKey)
	}()

	// Ensure schema_version exists first so we can record progress even if
	// the very first run fails halfway through.
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (
		version    INTEGER PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		return fmt.Errorf("state: create pg schema_version: %w", err)
	}

	applied, err := pgAppliedSchemaVersion(ctx, conn)
	if err != nil {
		return fmt.Errorf("state: read pg schema version: %w", err)
	}
	supported := maxSupportedSchemaVersion(pgMigrations, pgCurrentSchemaVersion)
	if applied > supported {
		return fmt.Errorf("%w: postgres v%d > supported v%d; upgrade LEVEE or restore into a fresh PostgreSQL database from a backup taken at v%d or older",
			ErrSchemaTooNew, applied, supported, supported)
	}
	// Mirrors Migrate: no fast path needed, the step loop is the no-op when
	// no step has a version above `applied`.

	if applied < pgBaseSchemaVersion {
		// Fresh database: build the complete schema from pgschema.sql inside
		// a single transaction. IF NOT EXISTS keeps the statements idempotent
		// for re-runs after a rolled-back attempt.
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("state: begin pg schema transaction: %w", err)
		}
		if err := pgExecMultiStatement(ctx, tx, pgSchemaFull); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("state: apply pg schema: %w", err)
		}
		if err := pgRecordSchemaVersion(ctx, tx, pgCurrentSchemaVersion); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("state: commit pg schema transaction: %w", err)
		}
		return nil
	}

	// Upgrading database: one transaction per pending step.
	for _, step := range pgMigrations {
		if step.version <= applied {
			continue
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("state: begin pg migration v%d transaction: %w", step.version, err)
		}
		for _, stmt := range step.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("state: apply pg migration v%d (%q): %w",
					step.version, firstLine(stmt), err)
			}
		}
		if err := pgRecordSchemaVersion(ctx, tx, step.version); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("state: commit pg migration v%d: %w", step.version, err)
		}
	}
	return nil
}

// pgRecordSchemaVersion upserts the applied version inside the given
// transaction. UPSERT so re-applying the same version does not violate the
// primary key constraint.
func pgRecordSchemaVersion(ctx context.Context, tx *sql.Tx, version int) error {
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO schema_version (version, applied_at) VALUES ($1, $2)
		 ON CONFLICT(version) DO UPDATE SET applied_at = EXCLUDED.applied_at`,
		version, time.Now().UTC(),
	); err != nil {
		return fmt.Errorf("state: record pg schema version %d: %w", version, err)
	}
	return nil
}

// pgAppliedSchemaVersion returns the highest version recorded in
// schema_version, or 0 if the table is empty.
func pgAppliedSchemaVersion(ctx context.Context, db dbExecutor) (int, error) {
	var version int
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("query max pg version: %w", err)
	}
	return version, nil
}

// pgExecMultiStatement splits a script on semicolons and executes each
// non-empty statement individually against the given executor (a *sql.DB or
// an open *sql.Tx). It handles PostgreSQL dollar-quoted
// function bodies ($$ ... $$) and BEGIN...END trigger blocks, neither of
// which can be split on a bare semicolon.
func pgExecMultiStatement(ctx context.Context, db dbExecutor, script string) error {
	// Strip line comments first.
	lines := strings.Split(script, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			lines[i] = ""
		}
	}
	cleaned := strings.Join(lines, "\n")

	statements := pgSplitSQLStatements(cleaned)
	for _, stmt := range statements {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("exec pg statement %q: %w", firstLine(stmt), err)
		}
	}
	return nil
}

// pgSplitSQLStatements splits a PostgreSQL script into individual statements,
// respecting:
//  1. Dollar-quoted function bodies ($$ ... $$ or $tag$ ... $tag$).
//  2. BEGIN...END blocks inside CREATE FUNCTION / CREATE TRIGGER.
//  3. Single-quoted string literals (” is an escaped quote, per PG rules) —
//     ";" and "--" inside a literal are data, not structure.
//  4. Inline -- comments trailing code: their text may contain ";" (e.g. a
//     column-comment vocabulary list), which must not split the statement.
//     This class of breakage actually happened: a fresh-database runs-table
//     DDL was cut mid-comment by an inline "…; …" annotation.
//
// A naive split on ";" would break all of the above, so we walk the script
// character by character and only treat ";" as a separator when outside a
// dollar-quote, string literal, or BEGIN...END block.
func pgSplitSQLStatements(script string) []string {
	var statements []string
	var current strings.Builder

	inDollarQuote := false
	dollarTag := "" // empty means $$ ... $$
	inBeginEnd := 0 // nesting depth of BEGIN...END
	inString := false

	i := 0
	for i < len(script) {
		ch := script[i]

		// Detect start/end of dollar quote. A dollar quote is $tag$ ... $tag$
		// where tag is optional (e.g. $$). We scan forward to find the
		// matching closing tag. Guarded by inString: a dollar inside a
		// string literal is data.
		if ch == '$' && !inString {
			end := indexDollarQuoteEnd(script, i)
			if end > i {
				tag := script[i : end+1]
				if !inDollarQuote {
					inDollarQuote = true
					dollarTag = tag
					current.WriteString(tag)
					i = end + 1
					continue
				} else if tag == dollarTag {
					inDollarQuote = false
					dollarTag = ""
					current.WriteString(tag)
					i = end + 1
					continue
				}
			}
		}

		if inDollarQuote {
			current.WriteByte(ch)
			i++
			continue
		}

		// Single-quoted string literal: ";" and "--" inside it are data.
		// Two adjacent quotes inside a literal are PG's escaped quote.
		if ch == '\'' {
			if !inString {
				inString = true
			} else if i+1 < len(script) && script[i+1] == '\'' {
				current.WriteString("''")
				i += 2
				continue
			} else {
				inString = false
			}
			current.WriteByte(ch)
			i++
			continue
		}
		if inString {
			current.WriteByte(ch)
			i++
			continue
		}

		// Inline -- comment: skip to end of line (kept out of the statement;
		// its text may contain ";" without ending the statement).
		if ch == '-' && i+1 < len(script) && script[i+1] == '-' {
			for i < len(script) && script[i] != '\n' {
				i++
			}
			continue
		}

		// Track BEGIN...END nesting outside dollar quotes. We compare
		// case-insensitively on word boundaries.
		if ch == 'B' || ch == 'b' {
			if hasWordAt(script, i, "BEGIN") {
				inBeginEnd++
				current.WriteString(script[i : i+5])
				i += 5
				continue
			}
		}
		if ch == 'E' || ch == 'e' {
			if hasWordAt(script, i, "END") {
				if inBeginEnd > 0 {
					inBeginEnd--
				}
				current.WriteString(script[i : i+3])
				i += 3
				continue
			}
		}

		if ch == ';' && inBeginEnd == 0 {
			current.WriteByte(ch)
			statements = append(statements, current.String())
			current.Reset()
			i++
			continue
		}

		current.WriteByte(ch)
		i++
	}

	if remaining := strings.TrimSpace(current.String()); remaining != "" {
		statements = append(statements, remaining)
	}
	return statements
}

// indexDollarQuoteEnd returns the index of the last '$' of the opening dollar
// quote starting at start (e.g. for "$$" it returns start+1, for "$body$" it
// returns start+5). Returns -1 if no dollar quote starts here.
func indexDollarQuoteEnd(script string, start int) int {
	if start >= len(script) || script[start] != '$' {
		return -1
	}
	// Scan forward to the next '$'.
	for j := start + 1; j < len(script); j++ {
		if script[j] == '$' {
			return j
		}
		// Tag characters must be letters/digits/underscore.
		c := script[j]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			continue
		}
		return -1
	}
	return -1
}

// hasWordAt reports whether the case-insensitive word w starts at index i in
// script and is followed by a word boundary (non-letter/digit character or
// end of string).
func hasWordAt(script string, i int, w string) bool {
	if i+len(w) > len(script) {
		return false
	}
	for k := 0; k < len(w); k++ {
		sc := script[i+k]
		wc := w[k]
		if sc >= 'a' && sc <= 'z' {
			sc = sc - 32
		}
		if wc >= 'a' && wc <= 'z' {
			wc = wc - 32
		}
		if sc != wc {
			return false
		}
	}
	// Check word boundary.
	if i+len(w) < len(script) {
		next := script[i+len(w)]
		if (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || (next >= '0' && next <= '9') || next == '_' {
			return false
		}
	}
	return true
}
