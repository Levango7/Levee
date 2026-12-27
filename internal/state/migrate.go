// Package state provides the SQLite-backed persistence layer for LEVEE.
// It stores runs, batches, steps, audit trace, approvals, locks, credentials
// and audit log entries. The schema is embedded at build time and applied
// automatically when a store is opened.
package state

import (
	"context"
	"database/sql"
	_ "embed" // required for go:embed
	"errors"
	"fmt"
	"strings"
	"time"
)

// schemaSQL holds the embedded schema.sql content.
//
//go:embed schema.sql
var schemaSQL string

// baseSchemaVersion is the version that schema.sql alone describes: the
// full schema as of the initial release, with no forward steps applied.
const baseSchemaVersion = 1

// currentSchemaVersion is bumped whenever a forward migration step is added
// to migrations. It must always equal the version of the highest step (or
// baseSchemaVersion when the list is empty), and schema.sql must be kept in
// sync so that a fresh database built from it lands on this version.
const currentSchemaVersion = 18

// ErrSchemaTooNew is returned when the database was migrated by a newer
// binary. Opening it read-write would let this binary write through a schema
// it does not understand, so every caller (CLI, serve, backup restore target)
// fails closed instead. The only supported recoveries are upgrading this
// binary or restoring a backup taken at a version this binary knows.
var ErrSchemaTooNew = errors.New("state: database schema is newer than this binary supports")

// SupportedSQLiteSchemaVersion returns the schema version this binary writes
// when it migrates a SQLite database. Callers that inspect a file without
// opening a Store (the restore preflight) use this to reject a backup written
// by a newer binary before replacing a live database.
func SupportedSQLiteSchemaVersion() int { return currentSchemaVersion }

// maxSupportedSchemaVersion returns the highest schema version this binary
// can open. At runtime that is currentSchemaVersion; tests temporarily inject
// steps above it to exercise the migration mechanism, and those tests must
// still be able to reopen the database they just advanced. The production
// invariant — the top step equals `current` — is pinned by
// TestMigrationsTable_Shape, so a drifting step table cannot silently widen
// what the guard accepts.
func maxSupportedSchemaVersion(steps []migrationStep, current int) int {
	maxVersion := current
	for _, step := range steps {
		if step.version > maxVersion {
			maxVersion = step.version
		}
	}
	return maxVersion
}

// migrationStep is one forward schema upgrade, identified by the version it
// brings the database TO. stmts are plain single DDL/DML statements executed
// in order inside a single transaction that also records the version row,
// so a step either applies fully or not at all.
type migrationStep struct {
	version int
	stmts   []string
}

// migrations lists the forward steps that take a database from a previously
// applied version up to currentSchemaVersion. It must stay sorted ascending,
// start at baseSchemaVersion+1, have no gaps, and end at currentSchemaVersion.
//
// CONVENTION (guarded by TestMigrationsTable_Shape): whenever a step is
// added here, schema.sql gains the same change so fresh databases are built
// directly at currentSchemaVersion and never replay upgrade steps. That is
// why SQLite-only-idiomatic statements (ALTER TABLE ... ADD COLUMN, which
// lacks an IF NOT EXISTS form) are safe: steps only run on databases that
// predate them.
var migrations = []migrationStep{
	{
		// SA-018: credentials.tags persists the operator metadata map as
		// JSON text ('' when absent). Only runs on databases built before
		// schema.sql gained the column; fresh databases get it from
		// schema.sql directly.
		version: 2,
		stmts: []string{
			`ALTER TABLE credentials ADD COLUMN tags TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// A1 (engine wiring): runs.plan_json persists the canonical plan
		// produced by PlanChange so apply can re-verify plan_hash and
		// execute the exact approved plan. '' means "never planned".
		version: 3,
		stmts: []string{
			`ALTER TABLE runs ADD COLUMN plan_json TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// Cross-node dispatch: new table run_assignment records which worker
		// node an approved run was dispatched to (design-cluster-dispatch.md).
		// Fresh databases get the table from schema.sql directly; this step
		// only runs on databases built before schema.sql gained it.
		version: 4,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS run_assignment (` +
				`run_id TEXT PRIMARY KEY, owner_node TEXT NOT NULL, ` +
				`epoch BIGINT NOT NULL, state TEXT NOT NULL, ` +
				`result TEXT NOT NULL DEFAULT '', ` +
				`assigned_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, ` +
				`updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, ` +
				`UNIQUE (run_id, epoch))`,
			`CREATE INDEX IF NOT EXISTS idx_assignment_owner_state ON run_assignment (owner_node, state)`,
			`CREATE INDEX IF NOT EXISTS idx_assignment_state ON run_assignment (state)`,
		},
	},
	{
		// D-1 v2 (approval/plan binding + concurrent-vote CAS): approvals
		// gains plan_hash (the plan the approval attests to; '' = legacy,
		// still settles) and revision (optimistic-lock version so two
		// concurrent partial votes cannot overwrite each other). Steps only
		// run on databases built before schema.sql gained the columns; fresh
		// databases get them from schema.sql directly.
		version: 5,
		stmts: []string{
			`ALTER TABLE approvals ADD COLUMN plan_hash TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE approvals ADD COLUMN revision INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		// Multi-tenancy: a first-class tenant_id column on every tenant-owned
		// table, so a read is a plain indexed predicate instead of a join or
		// an in-memory filter over an unfiltered result set.
		//
		// locks is deliberately absent — see the note in schema.sql. Host
		// exclusion must stay global or two tenants could hold the same host.
		//
		// Backfill (three rules, applied in order):
		//   1. runs: a pre-existing "tenant:<id>|..." IncidentID tag already
		//      encodes real ownership, so preserve it rather than dumping
		//      those rows into default.
		//   2. every run-scoped child row copies its parent run's tenant.
		//   3. everything with no run parent (credentials, targets, groups,
		//      run-less audit rows) lands in DefaultTenantID.
		//
		// The trace WORM trigger is dropped and recreated so tenant_id joins
		// the immutable column set: without that, an UPDATE could move a
		// trace row into another tenant's scope. Dropping first is required
		// because SQLite has no CREATE OR REPLACE TRIGGER.
		//
		// The two inventory tables are CREATED here, before the ALTERs below
		// touch them. They arrived in schema.sql on 2026-08-25 (d2aa3c5), but
		// no forward step ever created them — they only exist in a database
		// built from schema.sql. A database created before that commit and
		// upgraded forward therefore reaches this step WITHOUT them, and the
		// ALTERs below would fail with "no such table: inventory_groups",
		// which is a hard startup failure. Creating them here turns that
		// into the same shape a fresh database has.
		//
		// The column set is d2aa3c5's, WITHOUT tenant_id: this step's own
		// ALTER adds that column, so copying schema.sql's current shape
		// (which already carries tenant_id) would make the ALTER fail with
		// "duplicate column name". The result is identical to schema.sql's
		// shape, which TestMigrate_FreshAndUpgraded_SchemaShapesMatch
		// asserts column by column.
		//
		// Why editing a RELEASED step is safe here: a database can only have
		// recorded version >= 6 if it got past this step, and getting past
		// it required these two tables to exist (the ALTERs below are what
		// touch them). So every already-migrated database has them, and
		// CREATE TABLE IF NOT EXISTS is a no-op for those. The only
		// databases this statement affects are the ones that could not
		// otherwise upgrade at all.
		//
		// The table-level constraints are part of the contract, not decoration:
		// the UNIQUE (hostname, port) is what makes the duplicate-target
		// detection in inventory_sqlite.go fire, and the FOREIGN KEY is what
		// makes group deletion set targets.group_id to NULL.
		version: 6,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS inventory_groups (` +
				`id TEXT PRIMARY KEY, ` +
				`name TEXT NOT NULL UNIQUE, ` +
				`parent_id TEXT, ` +
				`created_at TIMESTAMP NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS targets (` +
				`id TEXT PRIMARY KEY, ` +
				`hostname TEXT NOT NULL, ` +
				`port INTEGER NOT NULL DEFAULT 22, ` +
				`channel_type TEXT NOT NULL DEFAULT 'ssh', ` +
				`credential_ref TEXT NOT NULL DEFAULT '', ` +
				`labels TEXT NOT NULL DEFAULT '{}', ` +
				`group_id TEXT, ` +
				`status TEXT NOT NULL DEFAULT 'active', ` +
				`reachable INTEGER NOT NULL DEFAULT 0, ` +
				`last_checked_at TIMESTAMP, ` +
				`created_at TIMESTAMP NOT NULL, ` +
				`UNIQUE (hostname, port), ` +
				`FOREIGN KEY (group_id) REFERENCES inventory_groups (id) ON DELETE SET NULL)`,
			// The two business indexes on targets exist in schema.sql but
			// were never created by a step, so an upgraded database would
			// otherwise filter targets by group or status with a full scan.
			`CREATE INDEX IF NOT EXISTS idx_targets_group ON targets (group_id)`,
			`CREATE INDEX IF NOT EXISTS idx_targets_status ON targets (status)`,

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

			// Rule 1: runs whose IncidentID carries a legacy tenant tag.
			`UPDATE runs SET tenant_id = substr(incident_id, 8, instr(substr(incident_id, 8), '|') - 1)` +
				` WHERE incident_id LIKE 'tenant:%'` +
				` AND instr(substr(incident_id, 8), '|') > 0`,
			// ...and the same tag with no incident part after the separator.
			`UPDATE runs SET tenant_id = substr(incident_id, 8)` +
				` WHERE incident_id LIKE 'tenant:%'` +
				` AND instr(substr(incident_id, 8), '|') = 0`,
			// Rule 1 remainder: everything else on runs.
			`UPDATE runs SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,

			// Rule 2: run-scoped children inherit the parent run's tenant.
			`UPDATE batches SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = batches.run_id) WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE steps   SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = steps.run_id)   WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE trace   SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = trace.run_id)   WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE approvals SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = approvals.run_id) WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE audit   SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = audit.run_id)   WHERE run_id IN (SELECT id FROM runs)`,
			`UPDATE run_assignment SET tenant_id = (SELECT r.tenant_id FROM runs r WHERE r.id = run_assignment.run_id) WHERE run_id IN (SELECT id FROM runs)`,

			// Rule 3: no run parent to inherit from.
			`UPDATE credentials     SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,
			`UPDATE inventory_groups SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,
			`UPDATE targets          SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,
			`UPDATE audit            SET tenant_id = '` + DefaultTenantID + `' WHERE tenant_id = ''`,

			// Recreate the WORM trigger with tenant_id in the immutable set.
			`DROP TRIGGER IF EXISTS worm_prevent_trace_update`,
			`CREATE TRIGGER worm_prevent_trace_update
BEFORE UPDATE ON trace
WHEN NEW.id != OLD.id
  OR NEW.run_id != OLD.run_id
  OR NEW.event != OLD.event
  OR NEW.actor != OLD.actor
  OR NEW.detail != OLD.detail
  OR NEW.tenant_id != OLD.tenant_id
  OR NEW.timestamp != OLD.timestamp
BEGIN
    SELECT RAISE(ABORT, 'WORM violation: trace content fields cannot be updated');
END`,
		},
	},
	{
		// v7: the audit action log joins the tamper-evident set.
		//
		// Until now only `trace` was chained. `audit` — the high-level "who did
		// what to which target" log that GET /audit/log actually serves — had
		// neither a chain nor a WORM guard; it was append-only only by the
		// absence of an update method on the Store interface, which a DBA is
		// not obliged to respect.
		//
		// The chain is GLOBAL rather than per-run: audit rows with an empty
		// run_id are the login / config / credential actions, and a per-run
		// chain structurally cannot cover them.
		version: 7,
		stmts: []string{
			`ALTER TABLE audit ADD COLUMN prev_hash TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE audit ADD COLUMN curr_hash TEXT NOT NULL DEFAULT ''`,
			// The chain is walked in (timestamp, id) order; this makes that
			// walk an index scan rather than a sort.
			`CREATE INDEX IF NOT EXISTS idx_audit_chain ON audit (timestamp, id)`,
			// The chain detects edits; the trigger prevents edits AND deletes.
			// Both are needed — without the trigger a tampered row could simply
			// be deleted and the chain would verify on the shortened sequence.
			`CREATE TRIGGER worm_prevent_audit_update
BEFORE UPDATE ON audit
WHEN NEW.id != OLD.id
  OR NEW.run_id != OLD.run_id
  OR NEW.action != OLD.action
  OR NEW.actor != OLD.actor
  OR NEW.target != OLD.target
  OR NEW.result != OLD.result
  OR NEW.tenant_id != OLD.tenant_id
  OR NEW.timestamp != OLD.timestamp
BEGIN
    SELECT RAISE(ABORT, 'WORM violation: audit content fields cannot be updated');
END`,
			`CREATE TRIGGER worm_prevent_audit_delete
BEFORE DELETE ON audit
BEGIN
    SELECT RAISE(ABORT, 'WORM violation: audit records cannot be deleted');
END`,
		},
	},
	{
		// v8: the agent registry becomes durable.
		//
		// Until now the registry was a map inside one process
		// (internal/agent/registry.go), so agents registered against the
		// daemon were invisible to every other process and `levee agent list`
		// was always empty cross-process.
		//
		// CREATE TABLE IF NOT EXISTS rather than an ALTER: this is the v4
		// run_assignment case. Fresh databases get the table from schema.sql
		// directly, so the step only ever runs on a database that predates it.
		// The column order below is exactly the order schema.sql declares,
		// which is what TestMigrate_FreshAndUpgraded_SchemaShapesMatch
		// compares — an appended column here and an inserted one there would
		// otherwise pass every functional test while handing upgraded and
		// fresh databases different shapes.
		//
		// Not tenant-scoped, like locks: an agent is one process serving the
		// whole deployment. Recorded in nonTenantOwnedTables.
		version: 8,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS agents (` +
				`id TEXT PRIMARY KEY, ` +
				`address TEXT NOT NULL, ` +
				`capabilities TEXT NOT NULL DEFAULT '[]', ` +
				`status TEXT NOT NULL DEFAULT 'idle', ` +
				`last_heartbeat DATETIME, ` +
				`registered_at DATETIME NOT NULL, ` +
				`active_tasks INTEGER NOT NULL DEFAULT 0, ` +
				`completed_tasks INTEGER NOT NULL DEFAULT 0, ` +
				`failed_tasks INTEGER NOT NULL DEFAULT 0, ` +
				`max_concurrent INTEGER NOT NULL DEFAULT 0)`,
			`CREATE INDEX IF NOT EXISTS idx_agents_status ON agents (status)`,
		},
	},
	{
		// P1 (priority/tier split): runs.priority holds the change's own urgency
		// claim, so runs.approval_level can go back to holding only a tier.
		//
		// The backfill moves a value over ONLY where its provenance is
		// unambiguous: low / normal / urgent are priorities and can never be a tier,
		// so a row carrying one got it from the create path. "high" is deliberately
		// left behind — it is the single spelling both vocabularies use, so a
		// pre-split row holding "high" cannot be attributed without guessing, and
		// guessing would invent a priority (or a tier) that was never recorded.
		// approval_level is NOT cleared for the moved rows either: the auto-approve
		// gate reads it, and leaving it as-is keeps today's behaviour for historical
		// rows byte-for-byte. internal/state/priority_migration_test.go derives that
		// moved set from the constants, so the literal list here cannot drift.
		version: 9,
		stmts: []string{
			`ALTER TABLE runs ADD COLUMN priority TEXT NOT NULL DEFAULT ''`,
			`UPDATE runs SET priority = approval_level WHERE approval_level IN ('low', 'normal', 'urgent')`,
		},
	},
	{
		// run_assignment.result domain (v10): the column holds the frozen
		// assignment result vocabulary (completed | failed | rolled_back) that
		// dispatch reads as a verdict, with '' meaning "no verdict recorded
		// yet". SetAssignmentResult has refused anything else since the write
		// surface was narrowed, but that guard only covers callers that go
		// through the store; the table itself still took any token from a
		// manual fix-up or a future direct writer.
		//
		// Two halves. Rows written before the guard existed carry one of two
		// kinds of junk, and they do not mean the same thing:
		//
		//   - "done" is not a verdict anyone recorded, it is the state name the
		//     old UpdateAssignmentStateIf seeded into an empty result while it
		//     moved an assignment to the done state. It says "finished, no
		//     verdict recorded", so it is folded to '' — the documented "not
		//     recorded yet" value — rather than to a verdict the run never got.
		//   - everything else (running / interrupted / paused / ...) is a run
		//     status that leaked through the old pass-through, i.e. "terminal
		//     but not a clean outcome". Those fold to 'failed', the same value
		//     the executor's default branch records.
		//
		// '' is left alone: it is not a fourth verdict. The triggers then hold
		// the domain for writers that never touch the store; they are the same
		// trigger statements as schema.sql. The seeding writer itself is fixed
		// in UpdateAssignmentStateIf, so nothing recreates the "done" rows.
		version: 10,
		stmts: []string{
			`UPDATE run_assignment SET result = CASE WHEN result = 'done' THEN '' ELSE 'failed' END WHERE result NOT IN ('', 'completed', 'failed', 'rolled_back')`,
			`CREATE TRIGGER IF NOT EXISTS run_assignment_result_domain_insert
BEFORE INSERT ON run_assignment
WHEN NEW.result NOT IN ('', 'completed', 'failed', 'rolled_back')
BEGIN
    SELECT RAISE(ABORT, 'run_assignment.result is not an assignment result');
END`,
			`CREATE TRIGGER IF NOT EXISTS run_assignment_result_domain_update
BEFORE UPDATE OF result ON run_assignment
WHEN NEW.result NOT IN ('', 'completed', 'failed', 'rolled_back')
BEGIN
    SELECT RAISE(ABORT, 'run_assignment.result is not an assignment result');
END`,
		},
	},
	{
		// runs.label / runs.team (v11): the change's display name and owning
		// team, both carried by the create request and printed by the board.
		//
		// Both were echoed in the create RESPONSE and stored nowhere, so the
		// first refresh turned the label back into a name derived from the
		// workflow and made the team vanish — a board that disagrees with itself
		// between the moment of creation and the moment you look at it again.
		// They are new columns rather than a repurposing because neither has a
		// historical value to migrate: nothing was ever written there, so ''
		// ("the author gave none") is the only truthful default, and the read
		// mapper derives a display name when it reads one.
		version: 11,
		stmts: []string{
			`ALTER TABLE runs ADD COLUMN label TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE runs ADD COLUMN team TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// StartChange: durable idempotency keys for asynchronous execution.
		// Keys survive process restarts and are unique per change, so replaying
		// the same request returns the current run instead of re-executing it.
		version: 12,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS change_idempotency (` +
				`change_id TEXT NOT NULL, ` +
				`idempotency_key TEXT NOT NULL, ` +
				`request_fingerprint TEXT NOT NULL, ` +
				`created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, ` +
				`PRIMARY KEY (change_id, idempotency_key), ` +
				`FOREIGN KEY (change_id) REFERENCES runs(id) ON DELETE CASCADE)`,
		},
	},
	{
		// AI proposal intake: one durable acceptance per proposal revision.
		// The reservation is inserted before its Change, so there is no FK to
		// runs; see schema.sql for the crash-recovery argument.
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
				`lease_until DATETIME, ` +
				`received_at DATETIME NOT NULL, ` +
				`updated_at DATETIME NOT NULL, ` +
				`PRIMARY KEY (tenant_id, proposal_id, revision), ` +
				`UNIQUE (tenant_id, idempotency_key))`,
		},
	},
	{
		// ADR-009 2.3(4) + contracts/ai-change/v1 section 6.2: the governance
		// snapshot one AI proposal revision entered execution with. A new table
		// rather than columns on ai_proposal_acceptances, because a manifest is
		// immutable once accepted and has its own digest-verification lifecycle;
		// folding it into the acceptance row would make "already accepted" and
		// "snapshot changed" indistinguishable. Fresh databases get the table from
		// schema.sql directly; this step only runs on databases built before
		// schema.sql gained it.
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
				`exclude_initiator INTEGER NOT NULL DEFAULT 0, ` +
				`manifest_expires_at DATETIME NOT NULL, ` +
				`credential_refs_json TEXT NOT NULL DEFAULT '[]', ` +
				`updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, ` +
				`PRIMARY KEY (tenant_id, proposal_id, revision))`,
			`CREATE INDEX IF NOT EXISTS idx_ai_manifests_change ON ai_proposal_manifests (tenant_id, change_id)`,
		},
	},
	{
		// LEV-RES-P0-01: ChangeResolution 投递 outbox。终态先把 resolution
		// 落一行 pending，再由投递者推进；在此之前 reportOpsMeshResult 在
		// 终态转换处直接 fire HTTP，build/投递失败只 warn 一条，进程一崩
		// 结果就丢（JOINT-RES-P0-01 的"停机后可补投"）。列序与 schema.sql
		// 一致（TestMigrate_FreshAndUpgraded_SchemaShapesMatch 守护）。
		version: 15,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS ai_change_outbox (` +
				`tenant_id TEXT NOT NULL, ` +
				`idempotency_key TEXT NOT NULL, ` +
				`run_id TEXT NOT NULL, ` +
				`alert_id TEXT NOT NULL DEFAULT '', ` +
				`resolution_id TEXT NOT NULL DEFAULT '', ` +
				`payload_json TEXT NOT NULL, ` +
				`content_digest TEXT NOT NULL, ` +
				`status TEXT NOT NULL DEFAULT 'pending', ` +
				`attempts INTEGER NOT NULL DEFAULT 0, ` +
				`next_attempt_at DATETIME NOT NULL, ` +
				`last_error TEXT NOT NULL DEFAULT '', ` +
				`created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, ` +
				`delivered_at DATETIME, ` +
				`PRIMARY KEY (tenant_id, idempotency_key))`,
			`CREATE INDEX IF NOT EXISTS idx_ai_outbox_due ON ai_change_outbox (status, next_attempt_at)`,
		},
	},
	{
		// Explicit pre-dispatch evidence. Before this column, a failed step
		// with a NULL exit_code was inferred to mean "never dispatched"; that
		// is unsafe for historical or externally written rows where NULL is
		// only a missing value. Dispatched failures keep not_executed=0 and
		// remain compensation candidates.
		version: 16,
		stmts: []string{
			`ALTER TABLE steps ADD COLUMN not_executed INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		// Incremental audit-chain sealing (audit.SealTail): the seal must find
		// the earliest unsealed row without walking the sealed prefix.
		// idx_audit_unsealed is a partial index over exactly the unsealed rows
		// (curr_hash = ''), so that lookup is one index probe in the steady
		// state instead of a full-chain read. See schema.sql for the twin
		// definition and docs/adr/ADR-012-incremental-audit-sealing.md.
		version: 17,
		stmts: []string{
			`CREATE INDEX IF NOT EXISTS idx_audit_unsealed ON audit (timestamp, id) WHERE curr_hash = ''`,
		},
	},
	{
		// DB-layer guard against proposal-revision regression (red team R5):
		// schema.sql carries this trigger for fresh databases, but WITHOUT this
		// forward step an upgraded v17 database (rc.5 and older) would never
		// get it — only new installs would be protected. Idempotent; fresh
		// databases land directly on v18 from schema.sql and skip this step.
		version: 18,
		stmts: []string{
			`CREATE TRIGGER IF NOT EXISTS ai_manifest_revision_no_regression
BEFORE INSERT ON ai_proposal_manifests
WHEN EXISTS (
    SELECT 1 FROM ai_proposal_manifests p
    WHERE p.tenant_id = NEW.tenant_id
      AND p.proposal_id = NEW.proposal_id
      AND p.revision > NEW.revision
)
BEGIN
    SELECT RAISE(ABORT, 'ai_proposal_manifests: revision regression blocked');
END`,
		},
	},
}

// Migrate applies the embedded schema and any pending forward migrations to
// the given database. It is idempotent: running it on an already-migrated
// database is a no-op.
//
// A fresh database (no schema_version rows) is built by replaying schema.sql
// in one transaction and lands directly on currentSchemaVersion. A database
// that already carries a recorded version only runs the migration steps with
// a higher version, each step committed atomically with its version row, so
// an interrupted upgrade resumes at the exact step boundary.
func Migrate(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("state: migrate: nil db handle")
	}

	// Ensure schema_version exists first so we can record progress even if
	// the very first run fails halfway through.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (
		version    INTEGER PRIMARY KEY,
		applied_at DATETIME NOT NULL DEFAULT (datetime('now'))
	)`); err != nil {
		return fmt.Errorf("state: create schema_version: %w", err)
	}

	applied, err := appliedSchemaVersion(ctx, db)
	if err != nil {
		return fmt.Errorf("state: read schema version: %w", err)
	}
	supported := maxSupportedSchemaVersion(migrations, currentSchemaVersion)
	if applied > supported {
		return fmt.Errorf("%w: sqlite v%d > supported v%d; upgrade LEVEE or restore a backup taken at v%d or older",
			ErrSchemaTooNew, applied, supported, supported)
	}
	// No separate "already current" fast path is needed: an up-to-date
	// database simply has no steps with a higher version, so the step loop
	// below is the no-op.

	if applied < baseSchemaVersion {
		// Fresh database: build the complete base schema from schema.sql.
		// Execute the embedded schema inside a single transaction so a failure
		// halfway through cannot leave a half-applied schema behind. SQLite's
		// modernc driver fully supports transactional DDL. IF NOT EXISTS keeps
		// the statements idempotent so re-running after a rolled-back attempt
		// (or on an already-migrated database) is safe.
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("state: begin schema transaction: %w", err)
		}
		if err := execMultiStatement(ctx, tx, schemaSQL); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("state: apply schema: %w", err)
		}
		// schema.sql is maintained at the current shape, so a fresh database
		// lands on currentSchemaVersion without replaying upgrade steps.
		if err := recordSchemaVersion(ctx, tx, currentSchemaVersion); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("state: commit schema transaction: %w", err)
		}
		return nil
	}

	// Upgrading database: run each pending step in ascending order, one
	// transaction per step, so a crash resumes at the step boundary rather
	// than redoing (or skipping) whole steps.
	for _, step := range migrations {
		if step.version <= applied {
			continue
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("state: begin migration v%d transaction: %w", step.version, err)
		}
		for _, stmt := range step.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("state: apply migration v%d (%q): %w",
					step.version, firstLine(stmt), err)
			}
		}
		if err := recordSchemaVersion(ctx, tx, step.version); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("state: commit migration v%d: %w", step.version, err)
		}
	}
	return nil
}

// recordSchemaVersion upserts the applied schema version inside the given
// transaction. UPSERT so re-applying the same version does not violate the
// primary key constraint.
func recordSchemaVersion(ctx context.Context, tx *sql.Tx, version int) error {
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO schema_version (version, applied_at) VALUES (?, ?)
		 ON CONFLICT(version) DO UPDATE SET applied_at = excluded.applied_at`,
		version, time.Now().UTC(),
	); err != nil {
		return fmt.Errorf("state: record schema version %d: %w", version, err)
	}
	return nil
}

// appliedSchemaVersion returns the highest version recorded in schema_version,
// or 0 if the table is empty.
func appliedSchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("query max version: %w", err)
	}
	return version, nil
}

// dbExecutor is satisfied by *sql.DB, *sql.Tx and *sql.Conn; it lets
// execMultiStatement run against a pooled handle, a reserved connection or
// a transaction.
type dbExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// execMultiStatement splits a script on semicolons and executes each non-empty
// statement individually against the given executor (a *sql.DB or an open
// *sql.Tx). Comments (lines starting with --) are stripped
// conservatively: a line that begins with -- after trimming whitespace is
// dropped entirely. This is sufficient for the bundled schema.sql which never
// embeds -- inside string literals.
//
// CREATE TRIGGER blocks (BEGIN...END) are kept as single statements because
// their bodies contain semicolons that must not be treated as statement
// separators.
func execMultiStatement(ctx context.Context, db dbExecutor, script string) error {
	// Strip line comments first.
	lines := strings.Split(script, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			lines[i] = ""
		}
	}
	cleaned := strings.Join(lines, "\n")

	statements := splitSQLStatements(cleaned)
	for _, stmt := range statements {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("exec statement %q: %w", firstLine(stmt), err)
		}
	}
	return nil
}

// splitSQLStatements splits a SQL script into individual statements, respecting
// BEGIN...END blocks used in CREATE TRIGGER definitions. A naive split on ";"
// would break trigger bodies that contain semicolons (e.g. SELECT RAISE(...));
// this function keeps such blocks intact.
func splitSQLStatements(script string) []string {
	var statements []string
	var current strings.Builder
	inTrigger := false

	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		upper := strings.ToUpper(trimmed)

		// Detect the start of a trigger body.
		if !inTrigger && strings.Contains(upper, "BEGIN") {
			// Check if this is a CREATE TRIGGER ... BEGIN block.
			// Look for "CREATE TRIGGER" in the accumulated current statement.
			if strings.Contains(strings.ToUpper(current.String()), "CREATE TRIGGER") {
				inTrigger = true
			}
		}

		current.WriteString(line)
		current.WriteString("\n")

		if inTrigger {
			// The trigger body ends with a line that is just "END" (possibly
			// followed by a semicolon).
			if upper == "END;" || upper == "END" {
				inTrigger = false
				statements = append(statements, current.String())
				current.Reset()
			}
		} else {
			// Outside a trigger, a trailing semicolon on this line ends the
			// statement.
			if strings.HasSuffix(trimmed, ";") {
				statements = append(statements, current.String())
				current.Reset()
			}
		}
	}

	// Handle any remaining text (unlikely in well-formed SQL).
	if remaining := strings.TrimSpace(current.String()); remaining != "" {
		statements = append(statements, remaining)
	}

	return statements
}

// firstLine returns the first non-empty line of a statement, used to make
// error messages readable without dumping the whole statement.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return s
}
