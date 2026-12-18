package state

// preinventory_pg_migration_test.go covers the PostgreSQL upgrade path of a
// database that predates the inventory tables.
//
// The defect it pins: inventory_groups and targets entered pgschema.sql on
// 2026-08-25 (d2aa3c5) and run_assignment on 2026-09-10 (e18dc0d), but no
// forward migration step ever CREATEs them — they only exist in a database
// built from pgschema.sql. The v5 step then ALTERs all three unconditionally,
// so a database created before those commits could not be upgraded at all:
//
//	apply migration v5 ("ALTER TABLE inventory_groups ADD COLUMN tenant_id
//	TEXT NOT NULL DEFAULT ''"): ERROR: relation "inventory_groups" does
//	not exist
//
// The v5 step now CREATEs them first; this test is what keeps that true.
//
// Why an isolated schema: the fixture has to DROP the three tables to
// simulate a pre-inventory database, and dropping shared tables would break
// every other test running against the same database — including the cluster
// package's membership tests, which run concurrently against it.
//
// Why a dedicated *sql.DB: search_path is a per-connection setting, and
// pgMigrate takes its own connection from the pool. Pinning search_path on
// one borrowed connection would not carry over to the connection the
// migration actually runs on, so the migration would create the tables in
// public and the assertions would look at an empty schema. The DSN carries
// search_path instead, so every connection the pool hands out — including
// the migration's — resolves to the fixture schema.

import (
	"context"
	"database/sql"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// newPGSchemaStore opens a dedicated PostgreSQL handle whose every
// connection resolves to the given schema. It does NOT run the migration:
// the caller needs to control when that happens.
func newPGSchemaStore(t *testing.T, schema string) *sql.DB {
	t.Helper()
	dsn := pgTestDSN()
	if dsn == "" {
		t.Skip("LEVEE_PG_TEST_DSN not set; skipping PostgreSQL store test")
	}

	// Carry the schema into the DSN so it applies to every connection the
	// pool opens, not just to the one we happen to pin.
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	cfg, err := pgx.ParseConfig(u.String())
	require.NoError(t, err)
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// pgPreInventoryColumns are the columns that later migration steps add, and
// which a genuine v1 database therefore does not have. The fixture is built
// from the CURRENT pgschema.sql and then stripped back by dropping them,
// which is the PostgreSQL counterpart of building the SQLite fixture from
// the v1 DDL directly.
//
// credentials.tags is v2; runs.plan_json is v3; approvals.plan_hash and
// approvals.revision are v4; the tenant_id columns are v5; audit.prev_hash
// and audit.curr_hash are v6; runs.label, runs.team and runs.priority are
// v11 and v9; steps.not_executed is v15.
var pgPreInventoryColumns = []struct{ table, column string }{
	{"credentials", "tags"},
	{"steps", "not_executed"},
	{"runs", "plan_json"},
	{"runs", "label"},
	{"runs", "team"},
	{"runs", "priority"},
	{"approvals", "plan_hash"},
	{"approvals", "revision"},
	{"audit", "prev_hash"},
	{"audit", "curr_hash"},
}

// buildPGPreInventoryFixture creates the fixture schema, builds a database
// in the CURRENT shape inside it, and strips it back to what a
// pre-inventory deployment looked like: the three inventory tables gone,
// the columns later steps add gone, and the version ledger pinned at 1.
func buildPGPreInventoryFixture(t *testing.T, db *sql.DB, schema string) {
	t.Helper()
	ctx := context.Background()

	_, err := db.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.NoError(t, pgExecMultiStatement(ctx, conn, pgSchemaFull))

	// The three tables that arrived after v1.
	execIn(t, conn, `DROP TABLE IF EXISTS inventory_groups CASCADE`)
	execIn(t, conn, `DROP TABLE IF EXISTS targets CASCADE`)
	execIn(t, conn, `DROP TABLE IF EXISTS run_assignment CASCADE`)

	// The columns later steps add, so the ledger at 1 is truthful.
	for _, c := range pgPreInventoryColumns {
		execIn(t, conn, `ALTER TABLE `+c.table+` DROP COLUMN IF EXISTS `+c.column)
	}
	// The tenant columns go with them.
	for _, table := range []string{
		"runs", "batches", "steps", "trace", "approvals",
		"audit", "credentials",
	} {
		execIn(t, conn, `ALTER TABLE `+table+` DROP COLUMN IF EXISTS tenant_id`)
	}

	execIn(t, conn, `DELETE FROM schema_version`)
	execIn(t, conn, `INSERT INTO schema_version (version) VALUES (1)`)
}

// TestPGMigrate_PreInventoryLegacyDatabase_UpgradesCleanly is the
// regression test for the defect: a PostgreSQL database without the
// inventory tables must upgrade to the current version instead of failing
// at v5.
func TestPGMigrate_PreInventoryLegacyDatabase_UpgradesCleanly(t *testing.T) {
	ctx := context.Background()
	const schema = "levee_preinventory"
	db := newPGSchemaStore(t, schema)

	buildPGPreInventoryFixture(t, db, schema)

	// Precondition: the fixture really lacks the three tables.
	for _, table := range []string{"inventory_groups", "targets", "run_assignment"} {
		assert.False(t, pgTableExists(t, db, schema, table),
			"the fixture must NOT contain %s, or it is not a pre-inventory database", table)
	}

	// The upgrade itself.
	require.NoError(t, pgMigrate(ctx, db),
		"a pre-inventory PostgreSQL database must upgrade without error")

	v, err := pgAppliedSchemaVersion(ctx, db)
	require.NoError(t, err)
	assert.Equal(t, pgCurrentSchemaVersion, v,
		"the upgrade must land on the current schema version")

	// The three tables the v5 step ALTERs must now exist, each with the
	// tenant_id column that step adds.
	for _, table := range []string{"inventory_groups", "targets", "run_assignment"} {
		assert.True(t, pgTableExists(t, db, schema, table),
			"v5 must have created %s", table)
		assert.True(t, pgColumnExists(t, db, schema, table, "tenant_id"),
			"v5 must add tenant_id to %s", table)
	}
}

// TestPGMigrate_PreInventoryLegacyDatabase_KeepsExistingRows pins that the
// upgrade is an upgrade and not a rebuild: existing rows must survive.
func TestPGMigrate_PreInventoryLegacyDatabase_KeepsExistingRows(t *testing.T) {
	ctx := context.Background()
	const schema = "levee_preinventory_rows"
	db := newPGSchemaStore(t, schema)

	buildPGPreInventoryFixture(t, db, schema)

	_, err := db.ExecContext(ctx, `INSERT INTO credentials
		(id, name, type, encrypted_data, created_at)
		VALUES ('old-1', 'prod-ssh', 'ssh_key', '\x00'::bytea, NOW())`)
	require.NoError(t, err)

	require.NoError(t, pgMigrate(ctx, db))

	var name string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT name FROM credentials WHERE id = 'old-1'`).Scan(&name))
	assert.Equal(t, "prod-ssh", name, "the upgrade must not drop existing rows")
}

// pgTableExists reports whether a table exists in the named schema.
func pgTableExists(t *testing.T, db *sql.DB, schema, table string) bool {
	t.Helper()
	var n int
	err := db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = $1 AND table_name = $2`,
		schema, table).Scan(&n)
	require.NoError(t, err)
	return n > 0
}

// pgColumnExists reports whether a column exists on a table in the named
// schema.
func pgColumnExists(t *testing.T, db *sql.DB, schema, table, column string) bool {
	t.Helper()
	var n int
	err := db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = $2 AND column_name = $3`,
		schema, table, column).Scan(&n)
	require.NoError(t, err)
	return n > 0
}
