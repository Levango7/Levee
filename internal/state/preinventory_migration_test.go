package state

// preinventory_migration_test.go covers the upgrade path of a database that
// predates the inventory tables.
//
// The defect it pins: inventory_groups and targets entered schema.sql on
// 2026-08-25 (d2aa3c5), but no forward migration step ever CREATEs them —
// they only exist in a database built from schema.sql. The v6 step then
// ALTERs both tables unconditionally, so a database created BEFORE that
// commit could not be upgraded at all:
//
//	apply migration v6 ("ALTER TABLE inventory_groups ADD COLUMN tenant_id
//	TEXT NOT NULL DEFAULT ''"): SQL logic error: no such table:
//	inventory_groups (1)
//
// That is a hard startup failure on the upgrade path the deployment manual
// promises (docs/deployment.md §11). The v6 step now CREATEs both tables
// first; these tests are what keeps that true.
//
// The fixture in legacy_v1_test.go is a real v1 database, so it does NOT
// contain the inventory tables — that is what makes it a faithful v1 and
// what makes it able to catch this class of defect.

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newPreInventoryV1DB builds a v1-era database that lacks the inventory
// tables, exactly as a deployment created before 2026-08-25 would be.
func newPreInventoryV1DB(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "preinventory.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	createLegacyV1DB(t, ctx, db)
	require.NoError(t, db.Close())
	return path
}

// sqliteTableExists reports whether a table is present in the SQLite
// database. Named distinctly from tableExists in migrate_steps_test.go,
// which takes a store rather than a handle.
func sqliteTableExists(t *testing.T, db *sql.DB, table string) bool {
	t.Helper()
	var n int
	err := db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&n)
	require.NoError(t, err)
	return n > 0
}

// TestMigrate_PreInventoryLegacyDatabase_UpgradesCleanly is the regression
// test for the defect itself: a database without the inventory tables must
// upgrade to the current version instead of failing at v6.
func TestMigrate_PreInventoryLegacyDatabase_UpgradesCleanly(t *testing.T) {
	ctx := context.Background()
	path := newPreInventoryV1DB(t)

	// Precondition: the fixture really is a pre-inventory database.
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	require.False(t, sqliteTableExists(t, db, "inventory_groups"),
		"the v1 fixture must NOT contain inventory_groups, or it is not a v1 database")
	require.False(t, sqliteTableExists(t, db, "targets"),
		"the v1 fixture must NOT contain targets, or it is not a v1 database")
	require.NoError(t, db.Close())

	// The upgrade itself.
	store, err := NewSQLiteStore(ctx, path)
	require.NoError(t, err, "a pre-inventory database must upgrade without error")
	defer func() { _ = store.Close() }()

	v, err := appliedSchemaVersion(ctx, store.DB())
	require.NoError(t, err)
	assert.Equal(t, currentSchemaVersion, v,
		"the upgrade must land on the current schema version")

	// The tables the v6 step ALTERs must now exist.
	assert.True(t, sqliteTableExists(t, store.DB(), "inventory_groups"),
		"v6 must have created inventory_groups")
	assert.True(t, sqliteTableExists(t, store.DB(), "targets"),
		"v6 must have created targets")

	// And they must carry the tenant column the v6 step adds, since these
	// tables are tenant-owned.
	for _, table := range []string{"inventory_groups", "targets"} {
		cols := sqliteColumnNames(t, store.DB(), table)
		assert.Contains(t, cols, "tenant_id",
			"v6 must add tenant_id to %s", table)
	}
}

// TestMigrate_PreInventoryLegacyDatabase_ShapeMatchesFresh pins the shape
// equivalence the whole scheme depends on: the tables v6 CREATEs must end up
// with exactly the columns schema.sql declares, so an upgraded database is
// indistinguishable from a fresh one.
//
// This is the column-level half; TestMigrate_FreshAndUpgraded_SchemaShapesMatch
// compares the same thing across the whole schema.
func TestMigrate_PreInventoryLegacyDatabase_ShapeMatchesFresh(t *testing.T) {
	ctx := context.Background()
	fresh := newTestStore(t)

	upgraded, err := NewSQLiteStore(ctx, newPreInventoryV1DB(t))
	require.NoError(t, err)
	defer func() { _ = upgraded.Close() }()

	for _, table := range []string{"inventory_groups", "targets"} {
		assert.Equal(t, sqliteColumnNames(t, fresh.DB(), table),
			sqliteColumnNames(t, upgraded.DB(), table),
			"upgraded %s must have the same columns as a fresh one", table)
	}
}

// TestMigrate_PreInventoryLegacyDatabase_KeepsExistingRows pins that the
// upgrade is an upgrade and not a rebuild: the data a v1 database holds must
// survive the replay of every forward step.
func TestMigrate_PreInventoryLegacyDatabase_KeepsExistingRows(t *testing.T) {
	ctx := context.Background()
	path := newPreInventoryV1DB(t)

	// Plant a row before the upgrade, the way a real deployment would have.
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO credentials
		(id, name, type, encrypted_data, created_at)
		VALUES ('old-1', 'prod-ssh', 'ssh_key', X'00', CURRENT_TIMESTAMP)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO runs
		(id, workflow_name, template_name, params, plan_hash, status,
		 approval_status, approval_level, created_at, updated_at, creator)
		VALUES ('run-old', 'wf', 'tpl', '{}', 'h', 'draft', 'pending', '',
		 CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'someone')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	store, err := NewSQLiteStore(ctx, path)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	var name string
	err = store.DB().QueryRowContext(ctx, `SELECT name FROM credentials WHERE id = 'old-1'`).Scan(&name)
	require.NoError(t, err, "the upgrade must not drop existing rows")
	assert.Equal(t, "prod-ssh", name)

	var workflow string
	err = store.DB().QueryRowContext(ctx, `SELECT workflow_name FROM runs WHERE id = 'run-old'`).Scan(&workflow)
	require.NoError(t, err, "the upgrade must not drop existing rows")
	assert.Equal(t, "wf", workflow)
}

// TestMigrate_PreInventoryLegacyDatabase_TargetsAreUsable goes one step
// further and exercises the table the upgrade creates through the store's
// own write path. A table that exists but whose constraints are missing
// would pass a shape check on columns alone and still be wrong: the
// UNIQUE (hostname, port) is what makes duplicate-target detection fire
// (see inventory_sqlite.go, which maps the UNIQUE violation to
// ErrDuplicateTarget).
func TestMigrate_PreInventoryLegacyDatabase_TargetsAreUsable(t *testing.T) {
	ctx := context.Background()
	store, err := NewSQLiteStore(ctx, newPreInventoryV1DB(t))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	require.NoError(t, store.UpsertTarget(ctx, &Target{
		ID: "t-1", Hostname: "10.0.0.1", Port: 22, ChannelType: "ssh",
	}))
	require.NoError(t, store.UpsertTarget(ctx, &Target{
		ID: "t-2", Hostname: "10.0.0.2", Port: 22, ChannelType: "ssh",
	}))

	// The duplicate-detection contract depends on the UNIQUE constraint
	// being present, so assert the observable behaviour rather than the DDL.
	err = store.UpsertTarget(ctx, &Target{
		ID: "t-3", Hostname: "10.0.0.1", Port: 22, ChannelType: "ssh",
	})
	require.Error(t, err, "a duplicate hostname must be rejected")
	assert.ErrorIs(t, err, ErrDuplicateTarget,
		"the duplicate must surface as ErrDuplicateTarget, which needs the UNIQUE constraint")
}

// TestMigrate_InventoryTablesIndexesExistAfterUpgrade pins that the upgraded
// database carries the same indexes as a fresh one. schema.sql declares
// idx_targets_group and idx_targets_status, but no migration step ever
// created them, so without this the upgraded database would filter targets
// by group or status with a full table scan — a silent performance
// regression that no column-shape check would catch.
func TestMigrate_InventoryTablesIndexesExistAfterUpgrade(t *testing.T) {
	ctx := context.Background()
	store, err := NewSQLiteStore(ctx, newPreInventoryV1DB(t))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	for _, index := range []string{"idx_targets_group", "idx_targets_status"} {
		var n int
		err := store.DB().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name = ?`,
			index).Scan(&n)
		require.NoError(t, err)
		assert.Equal(t, 1, n,
			"%s must exist after the upgrade", index)
	}
}

// TestMigrate_V6StepCreatesInventoryTables is the text-level guard: the
// v6 step must CREATE the two inventory tables, and it must do so with the
// pre-tenant_id shape (the step's own ALTER adds tenant_id afterwards, so
// copying schema.sql's current shape would fail with "duplicate column
// name").
//
// This mirrors TestAgentsMigrationStep_MatchesTheBaseSchema for the agents
// table, and it fails with a readable diff rather than only at runtime.
func TestMigrate_V6StepCreatesInventoryTables(t *testing.T) {
	stmts := v6Stmts(t, migrations)

	for _, table := range []string{"inventory_groups", "targets"} {
		create := findCreateTable(t, stmts, table)
		require.NotNil(t, create,
			"the v6 step must CREATE %s before ALTERing it", table)

		assert.Contains(t, *create, "CREATE TABLE IF NOT EXISTS "+table,
			"the v6 step must create %s idempotently", table)
		assert.NotContains(t, *create, "tenant_id",
			"the v6 step must create %s WITHOUT tenant_id: the step's own "+
				"ALTER adds that column, and a CREATE that already carried it "+
				"would fail with 'duplicate column name'", table)
	}

	// The table-level constraints are part of the contract, not decoration:
	// UNIQUE (hostname, port) is what makes duplicate-target detection
	// fire, and the FOREIGN KEY is what makes group deletion null the
	// references. A CREATE that omitted them would still pass every
	// column-shape check.
	targets := findCreateTable(t, stmts, "targets")
	require.NotNil(t, targets)
	assert.Contains(t, *targets, "UNIQUE (hostname, port)",
		"the v6 step must create targets with its UNIQUE constraint")
	assert.Contains(t, *targets,
		"FOREIGN KEY (group_id) REFERENCES inventory_groups (id) ON DELETE SET NULL",
		"the v6 step must create targets with its FOREIGN KEY")
}

// TestMigrate_V6StepCreatesInventoryGroupsBeforeTargets pins the creation
// order: targets references inventory_groups, so the parent table must exist
// first.
func TestMigrate_V6StepCreatesInventoryGroupsBeforeTargets(t *testing.T) {
	stmts := v6Stmts(t, migrations)

	groupsAt, targetsAt := -1, -1
	for i, stmt := range stmts {
		if groupsAt < 0 && strings.Contains(stmt, "CREATE TABLE IF NOT EXISTS inventory_groups") {
			groupsAt = i
		}
		if targetsAt < 0 && strings.Contains(stmt, "CREATE TABLE IF NOT EXISTS targets") {
			targetsAt = i
		}
	}
	require.NotEqual(t, -1, groupsAt, "the v6 step must create inventory_groups")
	require.NotEqual(t, -1, targetsAt, "the v6 step must create targets")
	assert.Less(t, groupsAt, targetsAt,
		"inventory_groups must be created before targets: targets references it")
}

// v6Stmts returns the version-6 step's statements from the real ladder,
// failing if the step is gone — so deleting it reddens these tests instead
// of quietly removing their coverage. Same device as v8Stmts in
// agents_schema_test.go.
func v6Stmts(t *testing.T, steps []migrationStep) []string {
	t.Helper()
	for _, step := range steps {
		if step.version == 6 {
			require.NotEmpty(t, step.stmts)
			return step.stmts
		}
	}
	t.Fatalf("no version-6 step in the ladder: the tenancy migration is gone")
	return nil
}

// sqliteColumnNames returns the column names of a table, in declaration
// order.
func sqliteColumnNames(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		require.NoError(t, rows.Scan(&n))
		out = append(out, n)
	}
	require.NoError(t, rows.Err())
	return out
}

// findCreateTable returns the first statement in the list that creates the
// named table, or nil.
func findCreateTable(t *testing.T, stmts []string, table string) *string {
	t.Helper()
	for _, stmt := range stmts {
		if strings.Contains(stmt, "CREATE TABLE IF NOT EXISTS "+table+" (") {
			s := stmt
			return &s
		}
	}
	return nil
}
