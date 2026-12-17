package pg

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
)

const fullRowsDDL = `CREATE SEQUENCE public.rows_full_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;
CREATE TABLE public.rows_full (
    id serial PRIMARY KEY,
    name text NOT NULL,
    amount numeric,
    payload jsonb,
    raw bytea,
    tags text[]
);
ALTER SEQUENCE public.rows_full_id_seq OWNED BY public.rows_full.id;`

const fullRowsData = `INSERT INTO public.rows_full (id, name, amount, payload, raw, tags) VALUES (1, 'alice', -12.50, '{"k":1}', '\xdeadbeef', '{a,b}');
INSERT INTO public.rows_full (id, name, amount, payload, raw, tags) VALUES (2, 'quote''s', 0, NULL, NULL, NULL);
SELECT pg_catalog.setval('public.rows_full_id_seq', 2, true);
`

func fullManifestForTest(t *testing.T) string {
	t.Helper()
	manifest, err := encodeFullSnapshot("public.rows_full", fullRowsDDL, fullRowsData, nil, false)
	require.NoError(t, err)
	return manifest
}

func TestSchemaSnapshotFullAndRestoreRoundTrip(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.rows_full|r\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsDDL))},
		{ExitCode: 0},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsData))},
		{ExitCode: 0, Stdout: "\n"},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsData))},
	}}
	captured, err := New().Execute(context.Background(), "schema_snapshot_full", pgInput(ch, map[string]any{"tables": []any{"rows_full"}}))
	require.NoError(t, err)
	assert.False(t, captured.Changed)
	restored, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"table": "public.rows_full", "snapshot": captured.Stdout,
	}))
	require.NoError(t, err)
	assert.True(t, restored.Changed)
	script := decodedPayload(t, ch.execs[6])
	assert.Contains(t, script, "BEGIN;")
	assert.Less(t, strings.Index(script, "CREATE TABLE"), strings.Index(script, "INSERT INTO"))
	assert.Less(t, strings.Index(script, "INSERT INTO"), strings.Index(script, "setval"))
	assert.Contains(t, script, "COMMIT;")
}

func TestSchemaRestoreFullRejectsExpressionBeforeDialing(t *testing.T) {
	var fields map[string]any
	require.NoError(t, json.Unmarshal([]byte(fullManifestForTest(t)), &fields))
	fields["rows"] = fields["rows"].(string) + "\nSELECT pg_sleep(10);\n"
	sum := sha256.Sum256([]byte(fields["ddl"].(string) + "\n" + fields["rows"].(string)))
	fields["sha256"] = hex.EncodeToString(sum[:])
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	ch := &scriptedPGChannel{}
	_, err = New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"table": "public.rows_full", "snapshot": string(raw),
	}))
	require.ErrorContains(t, err, "non-setval SELECT")
	assert.Empty(t, ch.execs)
}

func TestSchemaRestoreFullExistingReplacesRowsAfterSchemaCheck(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.rows_full\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsDDL))},
		{ExitCode: 0},
		{ExitCode: 0},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsData))},
	}}
	out, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"table": "public.rows_full", "snapshot": fullManifestForTest(t), "allow_existing": true,
	}))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	script := decodedPayload(t, ch.execs[4])
	assert.Contains(t, script, "DELETE FROM \"public\".\"rows_full\"")
	assert.NotContains(t, script, "CREATE TABLE")
	assert.Less(t, strings.Index(script, "DELETE FROM"), strings.Index(script, "INSERT INTO"))
	assert.Less(t, strings.Index(script, "INSERT INTO"), strings.Index(script, "setval"))
}

func TestSchemaRestoreFullExistingRefusesSchemaMismatchBeforeDelete(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.rows_full\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte("CREATE TABLE public.other (id integer);"))},
	}}
	_, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"table": "public.rows_full", "snapshot": fullManifestForTest(t), "allow_existing": true,
	}))
	require.ErrorContains(t, err, "current schema check failed")
	assert.Len(t, ch.execs, 2, "schema mismatch must stop before any delete or create")
}

func TestSchemaSnapshotFullRecordsInboundCascadeClosure(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.rows_full|r\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsDDL))},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: "public.child|r|0\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsData))},
	}}
	captured, err := New().Execute(context.Background(), "schema_snapshot_full", pgInput(ch, map[string]any{"tables": []any{"rows_full"}}))
	require.NoError(t, err)
	assert.False(t, captured.Changed)
	var manifest fullSnapshot
	require.NoError(t, json.Unmarshal([]byte(captured.Stdout), &manifest))
	assert.Equal(t, []string{"public.child"}, manifest.CascadeChildren)
}

func TestSchemaSnapshotFullRefusesInboundCascadeChildWithTrigger(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.rows_full|r\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsDDL))},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: "public.child|r|2\n"},
	}}
	_, err := New().Execute(context.Background(), "schema_snapshot_full", pgInput(ch, map[string]any{"tables": []any{"rows_full"}}))
	require.ErrorContains(t, err, "user triggers")
	assert.Len(t, ch.execs, 4, "the data dump must remain untouched when a closure child is trigger-bearing")
}

func TestSchemaSnapshotFullRefusesOversizedClosure(t *testing.T) {
	var closureOut strings.Builder
	for i := 0; i < maxSchemaSnapshotSetSize; i++ {
		child := fmt.Sprintf("public.cascade_child_%d", i)
		closureOut.WriteString(child + "|r|0\n")
	}
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.rows_full|r\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsDDL))},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: closureOut.String()},
	}}
	_, err := New().Execute(context.Background(), "schema_snapshot_full", pgInput(ch, map[string]any{"tables": []any{"rows_full"}}))
	require.ErrorContains(t, err, "exceeding the")
	assert.Len(t, ch.execs, 4, "the data dump must remain untouched when the closure exceeds the set limit")
}

func TestSchemaRestoreFullExistingRefusesNewCascadeBeforeDelete(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.rows_full\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsDDL))},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: "public.child|r|0\n"},
	}}
	_, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"table": "public.rows_full", "snapshot": fullManifestForTest(t), "allow_existing": true,
	}))
	require.ErrorContains(t, err, "outside the snapshot set")
	assert.Len(t, ch.execs, 4, "a cascade introduced after capture must stop before DELETE")
}

func TestSchemaRestoreFullSetRefusesMissingCascadeChild(t *testing.T) {
	parentDDL := "CREATE TABLE public.parent (id integer PRIMARY KEY);\n"
	parentRows := "INSERT INTO public.parent (id) VALUES (1);\n"
	parent, err := encodeFullSnapshot("public.parent", parentDDL, parentRows, []string{"public.child"}, false)
	require.NoError(t, err)
	raw, err := json.Marshal([]string{parent})
	require.NoError(t, err)
	ch := &scriptedPGChannel{}
	_, err = New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{"snapshots": string(raw)}))
	require.ErrorContains(t, err, "requires cascade child")
	assert.Empty(t, ch.execs, "an incomplete closure must stop before any mutation")
}

func TestSchemaRestoreFullSetRestoresCascadeClosure(t *testing.T) {
	parentDDL := "CREATE SEQUENCE public.parent_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.parent (id serial PRIMARY KEY);\n" +
		"ALTER SEQUENCE public.parent_id_seq OWNED BY public.parent.id;\n"
	childDDL := "CREATE SEQUENCE public.child_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.child (id serial PRIMARY KEY, parent_id integer);\n" +
		"ALTER SEQUENCE public.child_id_seq OWNED BY public.child.id;\n" +
		"ALTER TABLE ONLY public.child ADD CONSTRAINT child_parent_fk FOREIGN KEY (parent_id) REFERENCES public.parent(id) ON DELETE CASCADE;\n"
	parentRows := "INSERT INTO public.parent (id) VALUES (1);\nSELECT pg_catalog.setval('public.parent_id_seq', 1, true);\n"
	childRows := "INSERT INTO public.child (id, parent_id) VALUES (1, 1);\nSELECT pg_catalog.setval('public.child_id_seq', 1, true);\n"
	parent, err := encodeFullSnapshot("public.parent", parentDDL, parentRows, []string{"public.child"}, false)
	require.NoError(t, err)
	child, err := encodeFullSnapshot("public.child", childDDL, childRows, nil, false)
	require.NoError(t, err)
	raw, err := json.Marshal([]string{child, parent})
	require.NoError(t, err)
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "\n"},
		{ExitCode: 0, Stdout: "\n"},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(childDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(childRows))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(parentDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(parentRows))},
	}}
	out, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{"snapshots": string(raw)}))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	script := decodedPayload(t, ch.execs[2])
	assert.Contains(t, script, "CREATE TABLE public.child")
	assert.Contains(t, script, "CREATE TABLE public.parent")
	assert.Contains(t, script, "INSERT INTO public.child")
	assert.Contains(t, script, "INSERT INTO public.parent")
	assert.Contains(t, script, "child_parent_fk")
	assert.Less(t, strings.Index(script, "INSERT INTO public.child"), strings.Index(script, "INSERT INTO public.parent"))
	assert.Less(t, strings.Index(script, "INSERT INTO public.parent"), strings.Index(script, "ADD CONSTRAINT child_parent_fk"))
}

func TestSchemaRestoreFullSetDefersForeignKeysUntilRows(t *testing.T) {
	parentDDL := "CREATE SEQUENCE public.parent_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.parent (id serial PRIMARY KEY);\n" +
		"ALTER SEQUENCE public.parent_id_seq OWNED BY public.parent.id;\n"
	childDDL := "CREATE SEQUENCE public.child_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.child (id serial PRIMARY KEY, parent_id integer, self_id integer);\n" +
		"ALTER SEQUENCE public.child_id_seq OWNED BY public.child.id;\n" +
		"ALTER TABLE ONLY public.child ADD CONSTRAINT child_parent_fk FOREIGN KEY (parent_id) REFERENCES public.parent(id);\n" +
		"ALTER TABLE ONLY public.child ADD CONSTRAINT child_self_fk FOREIGN KEY (self_id) REFERENCES public.child(id);\n"
	parentRows := "INSERT INTO public.parent (id) VALUES (1);\nSELECT pg_catalog.setval('public.parent_id_seq', 1, true);\n"
	childRows := "INSERT INTO public.child (id, parent_id, self_id) VALUES (1, 1, 1);\nSELECT pg_catalog.setval('public.child_id_seq', 1, true);\n"
	parent, err := encodeFullSnapshot("public.parent", parentDDL, parentRows, nil, false)
	require.NoError(t, err)
	child, err := encodeFullSnapshot("public.child", childDDL, childRows, nil, false)
	require.NoError(t, err)
	raw, err := json.Marshal([]string{child, parent})
	require.NoError(t, err)
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "\n"},
		{ExitCode: 0, Stdout: "\n"},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(childDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(childRows))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(parentDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(parentRows))},
	}}
	out, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{"snapshots": string(raw)}))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	script := decodedPayload(t, ch.execs[2])
	assert.Less(t, strings.Index(script, "INSERT INTO"), strings.Index(script, "setval"))
	assert.Less(t, strings.Index(script, "setval"), strings.Index(script, "ADD CONSTRAINT"))
	assert.Contains(t, script, "child_self_fk")
	assert.Contains(t, script, "child_parent_fk")
}

func TestSchemaRestoreFullExistingSetDropsAndReaddsForeignKeys(t *testing.T) {
	parentDDL := "CREATE SEQUENCE public.parent_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.parent (id serial PRIMARY KEY);\n" +
		"ALTER SEQUENCE public.parent_id_seq OWNED BY public.parent.id;\n"
	childDDL := "CREATE SEQUENCE public.child_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.child (id serial PRIMARY KEY, parent_id integer, self_id integer);\n" +
		"ALTER SEQUENCE public.child_id_seq OWNED BY public.child.id;\n" +
		"ALTER TABLE ONLY public.child ADD CONSTRAINT child_parent_fk FOREIGN KEY (parent_id) REFERENCES public.parent(id);\n" +
		"ALTER TABLE ONLY public.child ADD CONSTRAINT child_self_fk FOREIGN KEY (self_id) REFERENCES public.child(id);\n"
	parentRows := "INSERT INTO public.parent (id) VALUES (1);\nSELECT pg_catalog.setval('public.parent_id_seq', 1, true);\n"
	childRows := "INSERT INTO public.child (id, parent_id, self_id) VALUES (1, 1, 1);\nSELECT pg_catalog.setval('public.child_id_seq', 1, true);\n"
	parent, err := encodeFullSnapshot("public.parent", parentDDL, parentRows, nil, false)
	require.NoError(t, err)
	child, err := encodeFullSnapshot("public.child", childDDL, childRows, nil, false)
	require.NoError(t, err)
	raw, err := json.Marshal([]string{child, parent})
	require.NoError(t, err)
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.child\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(childDDL))},
		{ExitCode: 0},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: "public.parent\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(parentDDL))},
		{ExitCode: 0},
		{ExitCode: 0},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(childDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(childRows))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(parentDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(parentRows))},
	}}
	out, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"snapshots": string(raw), "allow_existing": true,
	}))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	script := decodedPayload(t, ch.execs[8])
	assert.Contains(t, script, "DROP CONSTRAINT \"child_parent_fk\"")
	assert.Contains(t, script, "DROP CONSTRAINT \"child_self_fk\"")
	assert.Contains(t, script, "DELETE FROM \"public\".\"child\"")
	assert.Contains(t, script, "DELETE FROM \"public\".\"parent\"")
	assert.Less(t, strings.Index(script, "DROP CONSTRAINT"), strings.Index(script, "INSERT INTO"))
	assert.Less(t, strings.Index(script, "setval"), strings.Index(script, "ADD CONSTRAINT"))
}
