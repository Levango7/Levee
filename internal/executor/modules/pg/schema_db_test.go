package pg

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
)

const restoreDbTestDDL = `SET statement_timeout = 0;
SELECT pg_catalog.set_config('search_path', '', false);
SET default_table_access_method = heap;
CREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;
CREATE TABLE public.users (id integer DEFAULT nextval('public.users_id_seq'::regclass) NOT NULL, email text NOT NULL);
ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;
ALTER TABLE ONLY public.users ALTER COLUMN id SET DEFAULT nextval('public.users_id_seq'::regclass);
ALTER TABLE ONLY public.users ADD CONSTRAINT users_pkey PRIMARY KEY (id);
CREATE INDEX users_email_idx ON public.users USING btree (email);
`

func dbManifestForTest(t *testing.T, database, ddl string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(ddl))
	data, err := json.Marshal(dbSnapshot{
		Format: dbSnapshotFormat, Database: database, DDL: ddl, SHA256: hex.EncodeToString(sum[:]),
	})
	require.NoError(t, err)
	return string(data)
}

func validDbManifestForTest(t *testing.T) string {
	t.Helper()
	manifest, err := encodeDbSnapshot("postgres", restoreDbTestDDL)
	require.NoError(t, err)
	return manifest
}

func TestSchemaSnapshotDBCapturesWholeDatabase(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "postgres\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(restoreDbTestDDL))},
	}}
	out, err := New().Execute(context.Background(), "schema_snapshot_db", pgInput(ch, map[string]any{}))
	require.NoError(t, err)
	assert.False(t, out.Changed, "capture is read-only")
	manifest, err := decodeDbSnapshot(out.Stdout, "postgres")
	require.NoError(t, err)
	assert.Equal(t, dbSnapshotFormat, manifest.Format)
	assert.Equal(t, restoreDbTestDDL, manifest.DDL)
	require.Len(t, ch.execs, 2)
	assert.Contains(t, decodedPayload(t, ch.execs[0]), "current_database()")
	assert.Contains(t, ch.execs[1], "set -o pipefail; pg_dump --schema-only")
	assert.Contains(t, ch.execs[1], "--restrict-key=leveepgschema1")
	assert.NotContains(t, ch.execs[1], "-t ", "the whole database is captured, not one table")
}

func TestSchemaSnapshotDBRefusesPasswordBeforeDialing(t *testing.T) {
	ch := &scriptedPGChannel{}
	_, err := New().Execute(context.Background(), "schema_snapshot_db", pgInput(ch, map[string]any{
		"password": "not-allowed",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "~/.pgpass")
	assert.Empty(t, ch.execs)
}

func TestSchemaSnapshotDBRejectsNonRestorableDump(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "postgres\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte("CREATE FUNCTION public.f() RETURNS void AS $$ BEGIN END $$ LANGUAGE plpgsql;\n"))},
	}}
	_, err := New().Execute(context.Background(), "schema_snapshot_db", pgInput(ch, map[string]any{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a supported restore script")
	assert.Contains(t, err.Error(), "unsupported statement type")
}

func TestSchemaRestoreDBRecreatesAndVerifies(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: ""},
		{ExitCode: 0},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(restoreDbTestDDL))},
	}}
	out, err := New().Execute(context.Background(), "schema_restore_db", pgInput(ch, map[string]any{
		"database": "postgres", "snapshot": validDbManifestForTest(t),
	}))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	assert.Equal(t, restoreDbTestDDL, out.Stdout)
	require.Len(t, ch.execs, 4)
	assert.Contains(t, decodedPayload(t, ch.execs[0]), "pg_database", "existence probe")
	assert.Contains(t, decodedPayload(t, ch.execs[1]), "CREATE DATABASE", "database creation is its own autocommit statement")
	assert.NotContains(t, decodedPayload(t, ch.execs[1]), "BEGIN;", "CREATE DATABASE cannot run inside a transaction")
	assert.True(t, strings.HasPrefix(decodedPayload(t, ch.execs[2]), "BEGIN;\n"), "apply is one transaction")
	assert.True(t, strings.HasSuffix(decodedPayload(t, ch.execs[2]), "COMMIT;\n"))
	assert.Contains(t, ch.execs[3], "pg_dump", "success requires a fresh definition readback")
}

func TestSchemaRestoreDBRefusesExistingDatabase(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{{ExitCode: 0, Stdout: "postgres\n"}}}
	_, err := New().Execute(context.Background(), "schema_restore_db", pgInput(ch, map[string]any{
		"database": "postgres", "snapshot": validDbManifestForTest(t),
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
	assert.Len(t, ch.execs, 1, "no CREATE may run when the database still exists")
}

func TestSchemaRestoreDBPropagatesApplyFailureWithoutVerification(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: ""},
		{ExitCode: 0},
		{ExitCode: 2, Stderr: "permission denied"},
	}}
	out, err := New().Execute(context.Background(), "schema_restore_db", pgInput(ch, map[string]any{
		"database": "postgres", "snapshot": validDbManifestForTest(t),
	}))
	require.Error(t, err)
	assert.Equal(t, 2, out.ExitCode)
	assert.False(t, out.Changed)
	assert.Len(t, ch.execs, 3)
}

func TestSchemaRestoreDBRejectsUnsafePayloadBeforeDialing(t *testing.T) {
	valid := validDbManifestForTest(t)
	var fields map[string]any
	require.NoError(t, json.Unmarshal([]byte(valid), &fields))
	fields["unexpected"] = true
	unknownField, err := json.Marshal(fields)
	require.NoError(t, err)

	cases := []struct {
		name     string
		snapshot string
		want     string
	}{
		{name: "checksum", snapshot: strings.Replace(valid, fields["sha256"].(string), strings.Repeat("0", 64), 1), want: "mismatch"},
		{name: "unknown field", snapshot: string(unknownField), want: "unknown field"},
		{name: "wrong database", snapshot: dbManifestForTest(t, "postgres", restoreDbTestDDL), want: "does not match requested database"},
		{name: "empty", snapshot: "", want: "non-empty"},
		{name: "oversize", snapshot: dbManifestForTest(t, "postgres", strings.Repeat("x", (16<<20)+1)), want: "no larger than"},
		{name: "drop smuggling", snapshot: dbManifestForTest(t, "postgres", restoreDbTestDDL+"DROP DATABASE postgres;\n"), want: "unsupported statement type"},
		{name: "dml smuggling", snapshot: dbManifestForTest(t, "postgres", restoreDbTestDDL+"INSERT INTO public.users VALUES (1, 'x');\n"), want: "unsupported statement type"},
		{name: "function smuggling", snapshot: dbManifestForTest(t, "postgres", restoreDbTestDDL+"CREATE FUNCTION public.f() RETURNS void AS $$ BEGIN END $$ LANGUAGE plpgsql;\n"), want: "unsupported statement type"},
		{name: "trigger smuggling", snapshot: dbManifestForTest(t, "postgres", restoreDbTestDDL+"CREATE TRIGGER trg BEFORE INSERT ON public.users EXECUTE FUNCTION public.f();\n"), want: "unsupported statement type"},
		{name: "extension smuggling", snapshot: dbManifestForTest(t, "postgres", restoreDbTestDDL+"CREATE EXTENSION pgcrypto;\n"), want: "unsupported statement type"},
		{name: "view smuggling", snapshot: dbManifestForTest(t, "postgres", restoreDbTestDDL+"CREATE VIEW public.v AS SELECT 1;\n"), want: "unsupported statement type"},
		{name: "role smuggling", snapshot: dbManifestForTest(t, "postgres", restoreDbTestDDL+"CREATE ROLE levee;\n"), want: "unsupported statement type"},
		{name: "database ddl smuggling", snapshot: dbManifestForTest(t, "postgres", restoreDbTestDDL+"ALTER DATABASE postgres SET statement_timeout = '5s';\n"), want: "unsupported statement type"},
		{name: "partitioned table", snapshot: dbManifestForTest(t, "postgres", "CREATE TABLE public.p (id integer) PARTITION BY RANGE (id);\n"), want: "outside this recovery format"},
		{name: "identity column", snapshot: dbManifestForTest(t, "postgres", "CREATE TABLE public.users (id integer GENERATED ALWAYS AS IDENTITY, email text);\n"), want: "IDENTITY columns are outside this recovery format"},
		{name: "unnamed column constraint", snapshot: dbManifestForTest(t, "postgres", "CREATE TABLE public.users (id integer PRIMARY KEY, email text NOT NULL);\n"), want: "unnamed constraint"},
		{name: "unnamed table constraint", snapshot: dbManifestForTest(t, "postgres", "CREATE TABLE public.users (id integer, email text, PRIMARY KEY (id));\n"), want: "unnamed constraint"},
		{name: "create table if not exists", snapshot: dbManifestForTest(t, "postgres", "CREATE TABLE IF NOT EXISTS public.users (id integer);\n"), want: "IF NOT EXISTS"},
		{name: "create sequence if not exists", snapshot: dbManifestForTest(t, "postgres", "CREATE SEQUENCE IF NOT EXISTS public.s;\n"), want: "IF NOT EXISTS"},
		{name: "create schema if not exists", snapshot: dbManifestForTest(t, "postgres", "CREATE SCHEMA IF NOT EXISTS app;\n"), want: "IF NOT EXISTS"},
		{name: "compound alter table", snapshot: dbManifestForTest(t, "postgres", "ALTER TABLE public.users ADD CONSTRAINT c1 PRIMARY KEY (id), ADD CONSTRAINT c2 UNIQUE (email);\n"), want: "compound ALTER TABLE"},
		{name: "alter table if exists", snapshot: dbManifestForTest(t, "postgres", "ALTER TABLE IF EXISTS public.users ADD CONSTRAINT c1 PRIMARY KEY (id);\n"), want: "IF EXISTS"},
		{name: "unsupported alter table", snapshot: dbManifestForTest(t, "postgres", "ALTER TABLE public.users DROP COLUMN email;\n"), want: "unsupported ALTER TABLE command"},
		{name: "concurrent index", snapshot: dbManifestForTest(t, "postgres", "CREATE INDEX CONCURRENTLY users_email_idx ON public.users USING btree (email);\n"), want: "non-plain index"},
		{name: "unnamed schema", snapshot: dbManifestForTest(t, "postgres", "CREATE SCHEMA AUTHORIZATION postgres;\n"), want: "unnamed schema"},
		{name: "trailing json", snapshot: valid + "{}", want: "second JSON value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requested := "postgres"
			if tc.name == "wrong database" {
				requested = "other"
			}
			ch := &scriptedPGChannel{}
			_, err := New().Execute(context.Background(), "schema_restore_db", pgInput(ch, map[string]any{
				"database": requested, "snapshot": tc.snapshot,
			}))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, ch.execs, "unsafe input must be rejected before any target command")
		})
	}
}

func TestSchemaRestoreDBRefusesPasswordBeforeDialing(t *testing.T) {
	ch := &scriptedPGChannel{}
	_, err := New().Execute(context.Background(), "schema_restore_db", pgInput(ch, map[string]any{
		"database": "postgres", "snapshot": validDbManifestForTest(t), "password": "not-allowed",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "~/.pgpass")
	assert.Empty(t, ch.execs)
}

func TestValidateDbRestoreScriptAcceptsPlainDumpShapes(t *testing.T) {
	for _, ddl := range []string{
		restoreDbTestDDL,
		"SET statement_timeout = 0;\nSELECT pg_catalog.set_config('search_path', '', false);\nCREATE SCHEMA app;\nCREATE TABLE app.t (id integer);\nCREATE SEQUENCE app.s START WITH 1;\nALTER SEQUENCE app.s OWNED BY app.t.id;\nCREATE INDEX t_id_idx ON app.t USING btree (id);\nALTER TABLE ONLY app.t ALTER COLUMN id SET DEFAULT nextval('app.s'::regclass);\nALTER TABLE ONLY app.t ADD CONSTRAINT t_pkey PRIMARY KEY (id);\n",
	} {
		require.NoError(t, validateDbRestoreScript(ddl), ddl)
	}
}

func TestValidateDbRestoreScriptRejectsUnsafeShapes(t *testing.T) {
	for _, ddl := range []string{
		"",
		"SET statement_timeout = 0;\nSELECT pg_catalog.set_config('search_path', '', false);\nSELECT 1;\n",
		"SET foo = 'bar';\nCREATE TABLE public.t (id integer);\n",
	} {
		require.Error(t, validateDbRestoreScript(ddl), ddl)
	}
}
