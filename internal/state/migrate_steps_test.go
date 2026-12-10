package state

// Migration step-table tests (C-8 prerequisite). The real tables are exercised
// for shape; the step *mechanism* is exercised by temporarily injecting fake
// steps into the package-level tables (restored via t.Cleanup).

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigratePostgresNilDB guards the exported restore-support entry point's
// nil check; the real migration path is exercised by the PG suites (and the
// backup restore drill) under LEVEE_PG_TEST_DSN.
func TestMigratePostgresNilDB(t *testing.T) {
	err := MigratePostgres(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nil db handle")
}

// TestMigrationsTable_Shape enforces the convention that both step tables are
// sorted ascending, start at base+1, are gapless, and top out at the current
// version constant. schema.sql/pgschema.sql parity is covered by the v1→v2
// upgrade tests once steps exist.
func TestMigrationsTable_Shape(t *testing.T) {
	check := func(name string, steps []migrationStep, base, current int) {
		t.Helper()
		for i, step := range steps {
			want := base + 1 + i
			assert.Equal(t, want, step.version,
				"%s: step %d must have version %d (sorted, gapless, starts at base+1)", name, i, want)
			assert.NotEmpty(t, step.stmts, "%s: step v%d has no statements", name, step.version)
		}
		if len(steps) > 0 {
			assert.Equal(t, current, steps[len(steps)-1].version,
				"%s: top step version must equal the current schema version", name)
		} else {
			assert.Equal(t, base, current,
				"%s: with no steps, current must equal base", name)
		}
	}
	check("migrations", migrations, baseSchemaVersion, currentSchemaVersion)
	check("pgMigrations", pgMigrations, pgBaseSchemaVersion, pgCurrentSchemaVersion)
}

// withFakeSteps temporarily replaces the SQLite step table.
func withFakeSteps(t *testing.T, steps ...migrationStep) {
	t.Helper()
	orig := migrations
	migrations = steps
	t.Cleanup(func() { migrations = orig })
}

func tableExists(t *testing.T, store *SQLiteStore, table string) bool {
	t.Helper()
	var n int
	err := store.DB().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
	require.NoError(t, err)
	return n > 0
}

func TestMigrate_FakeSteps_AppliedIncrementallyAndExactlyOnce(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// Fresh store lands on the current version (schema.sql alone).
	v, err := appliedSchemaVersion(ctx, store.DB())
	require.NoError(t, err)
	require.Equal(t, currentSchemaVersion, v)

	// Steps are numbered above the real table so they look pending against
	// a database that already carries currentSchemaVersion.
	next := currentSchemaVersion + 1

	// Step appears after the database was built: upgrading runs exactly
	// the pending steps.
	withFakeSteps(t,
		migrationStep{version: next, stmts: []string{`CREATE TABLE fake_step_a (x INTEGER)`}},
	)
	require.NoError(t, Migrate(ctx, store.DB()))
	assert.True(t, tableExists(t, store, "fake_step_a"), "pending step must be applied")
	v, err = appliedSchemaVersion(ctx, store.DB())
	require.NoError(t, err)
	assert.Equal(t, next, v, "version row must advance with the step")

	// Re-running with the same table is a no-op (the CREATE would fail if
	// the step re-ran).
	require.NoError(t, Migrate(ctx, store.DB()))

	// A later step skips everything at or below the applied version.
	withFakeSteps(t,
		migrationStep{version: next, stmts: []string{`CREATE TABLE fake_step_a (x INTEGER)`}},
		migrationStep{version: next + 1, stmts: []string{`CREATE TABLE fake_step_b (y INTEGER)`}},
	)
	require.NoError(t, Migrate(ctx, store.DB()))
	assert.True(t, tableExists(t, store, "fake_step_b"))
	v, err = appliedSchemaVersion(ctx, store.DB())
	require.NoError(t, err)
	assert.Equal(t, next+1, v)
}

// TestMigrate_RefusesSchemaNewerThanBinary pins the fail-closed guard. A
// v1.26.1 binary used to open a v13 database and report doctor healthy; that
// is exactly the downgrade shape this guard rejects. The row is above every
// step in the real table, so no migration can claim it.
func TestMigrate_RefusesSchemaNewerThanBinary(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	newer := currentSchemaVersion + 1
	_, err := store.DB().ExecContext(ctx,
		`INSERT INTO schema_version (version) VALUES (?)`, newer)
	require.NoError(t, err)

	err = Migrate(ctx, store.DB())
	require.ErrorIs(t, err, ErrSchemaTooNew)
	assert.Contains(t, err.Error(),
		fmt.Sprintf("sqlite v%d > supported v%d", newer, currentSchemaVersion))
	assert.Contains(t, err.Error(), "restore a backup taken at",
		"the error must tell the operator how to recover")
}

// TestNewSQLiteStore_RefusesSchemaNewerThanBinary is the store-entry-point
// half: callers do not invoke Migrate directly, so the guard must abort the
// open (and therefore `levee doctor`, `serve`, and every CLI command) rather
// than only the migration helper.
func TestNewSQLiteStore_RefusesSchemaNewerThanBinary(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "levee.db")

	store, err := NewSQLiteStore(ctx, dbPath)
	require.NoError(t, err)
	newer := currentSchemaVersion + 1
	_, err = store.DB().ExecContext(ctx,
		`INSERT INTO schema_version (version) VALUES (?)`, newer)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	_, err = NewSQLiteStore(ctx, dbPath)
	require.ErrorIs(t, err, ErrSchemaTooNew)
}

func TestMigrate_FailedStep_IsAtomicAndNotRecorded(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// The second statement fails; the first must be rolled back with it and
	// the version must not advance.
	withFakeSteps(t, migrationStep{version: currentSchemaVersion + 1, stmts: []string{
		`CREATE TABLE fake_rolled_back (x INTEGER)`,
		`INSERT INTO no_such_table VALUES (1)`,
	}})
	require.Error(t, Migrate(ctx, store.DB()))
	assert.False(t, tableExists(t, store, "fake_rolled_back"),
		"failed step must roll its whole transaction back")
	v, err := appliedSchemaVersion(ctx, store.DB())
	require.NoError(t, err)
	assert.Equal(t, currentSchemaVersion, v, "failed step must not record its version")

	// Retrying with the fault removed applies the step cleanly.
	withFakeSteps(t, migrationStep{version: currentSchemaVersion + 1, stmts: []string{
		`CREATE TABLE fake_rolled_back (x INTEGER)`,
	}})
	require.NoError(t, Migrate(ctx, store.DB()))
	assert.True(t, tableExists(t, store, "fake_rolled_back"))
}

func TestMigrate_StepsNotReplayedOnFreshDatabase(t *testing.T) {
	// A database built from scratch lands on currentSchemaVersion through
	// schema.sql alone and never replays upgrade steps (by convention
	// schema.sql mirrors them; a replayed ADD COLUMN-style step would fail).
	// An always-failing fake step proves the fresh path skips the table:
	// if it ran, newTestStore's Migrate would error out.
	withFakeSteps(t, migrationStep{version: currentSchemaVersion + 1, stmts: []string{
		`INSERT INTO definitely_missing_table VALUES (1)`,
	}})
	store := newTestStore(t) // Migrate runs at construction and must succeed
	v, err := appliedSchemaVersion(context.Background(), store.DB())
	require.NoError(t, err)
	assert.Equal(t, currentSchemaVersion, v,
		"fresh build must land on currentSchemaVersion via schema.sql alone")
}

func TestPGMigrate_FakeStep(t *testing.T) {
	store, cleanup := newPGTestStore(t)
	// Register the store close as the FIRST t.Cleanup so it runs LAST
	// (cleanups are LIFO); the deferred form would close the pool before
	// the database undo below, making those Execs silently no-op and
	// leaking fake_step_pg + the version row into the shared test DB.
	t.Cleanup(cleanup)
	ctx := context.Background()

	orig := pgMigrations
	pgMigrations = []migrationStep{
		{version: pgCurrentSchemaVersion + 1, stmts: []string{`CREATE TABLE fake_step_pg (x INTEGER)`}},
	}
	t.Cleanup(func() {
		pgMigrations = orig
		// Undo the shared-database side effects while the pool is still
		// open: recorded version rows above current would make later
		// NewPGStore calls skip real pending steps, and the fake table must
		// not linger for other tests. Errors are surfaced, not swallowed.
		_, err := store.DB().ExecContext(ctx,
			`DELETE FROM schema_version WHERE version > $1`, pgCurrentSchemaVersion)
		if err != nil {
			t.Errorf("cleanup schema_version: %v", err)
		}
		_, err = store.DB().ExecContext(ctx, `DROP TABLE IF EXISTS fake_step_pg`)
		if err != nil {
			t.Errorf("cleanup drop fake_step_pg: %v", err)
		}
	})

	v, err := pgAppliedSchemaVersion(ctx, store.DB())
	require.NoError(t, err)
	require.Equal(t, pgCurrentSchemaVersion, v)

	require.NoError(t, pgMigrate(ctx, store.DB()))
	var n int
	require.NoError(t, store.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pg_tables WHERE tablename = 'fake_step_pg'`).Scan(&n))
	assert.Equal(t, 1, n, "pending pg step must be applied")
	v, err = pgAppliedSchemaVersion(ctx, store.DB())
	require.NoError(t, err)
	assert.Equal(t, pgCurrentSchemaVersion+1, v)

	// Idempotent re-run.
	require.NoError(t, pgMigrate(ctx, store.DB()))
}

// TestPGMigrate_RefusesSchemaNewerThanBinary is the PostgreSQL half of
// TestMigrate_RefusesSchemaNewerThanBinary. Rows above the current version
// are removed in a cleanup registered after the store close so the delete
// runs first (cleanups are LIFO) and the shared test database is not left
// with a version that would make later NewPGStore calls skip real steps.
// This test and its NewPGStore sibling must never call t.Parallel: they
// temporarily raise MAX(version) in the package's shared database.
func TestPGMigrate_RefusesSchemaNewerThanBinary(t *testing.T) {
	store, cleanup := newPGTestStore(t)
	t.Cleanup(cleanup)
	ctx := context.Background()

	newer := pgCurrentSchemaVersion + 1
	_, err := store.DB().ExecContext(ctx,
		`INSERT INTO schema_version (version) VALUES ($1)`, newer)
	require.NoError(t, err)
	t.Cleanup(func() {
		if _, err := store.DB().ExecContext(ctx,
			`DELETE FROM schema_version WHERE version > $1`, pgCurrentSchemaVersion); err != nil {
			t.Errorf("cleanup schema_version: %v", err)
		}
	})

	err = pgMigrate(ctx, store.DB())
	require.ErrorIs(t, err, ErrSchemaTooNew)
	assert.Contains(t, err.Error(),
		fmt.Sprintf("postgres v%d > supported v%d", newer, pgCurrentSchemaVersion))
	assert.Contains(t, err.Error(), "fresh PostgreSQL database",
		"the PG recovery hint must not send the operator back to an in-place restore")
}

// TestNewPGStore_RefusesSchemaNewerThanBinary is the PG store-entry-point
// half, mirroring TestNewSQLiteStore_RefusesSchemaNewerThanBinary.
func TestNewPGStore_RefusesSchemaNewerThanBinary(t *testing.T) {
	store, cleanup := newPGTestStore(t)
	t.Cleanup(cleanup)
	ctx := context.Background()

	newer := pgCurrentSchemaVersion + 1
	_, err := store.DB().ExecContext(ctx,
		`INSERT INTO schema_version (version) VALUES ($1)`, newer)
	require.NoError(t, err)
	t.Cleanup(func() {
		if _, err := store.DB().ExecContext(ctx,
			`DELETE FROM schema_version WHERE version > $1`, pgCurrentSchemaVersion); err != nil {
			t.Errorf("cleanup schema_version: %v", err)
		}
	})

	_, err = NewPGStore(ctx, pgTestDSN(), PGPoolConfig{MaxOpenConns: 1})
	require.ErrorIs(t, err, ErrSchemaTooNew)
}
