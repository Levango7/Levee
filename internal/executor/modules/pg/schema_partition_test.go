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

const partitionTreeDDL = `SET statement_timeout = 0;
SELECT pg_catalog.set_config('search_path', '', false);
CREATE TABLE "public"."events" ("id" integer NOT NULL, "at" timestamp without time zone NOT NULL) PARTITION BY RANGE ("at");
CREATE TABLE "public"."events_2026" ("id" integer NOT NULL, "at" timestamp without time zone NOT NULL);
ALTER TABLE ONLY "public"."events" ATTACH PARTITION "public"."events_2026" FOR VALUES FROM ('2026-01-01 00:00:00') TO ('2027-01-01 00:00:00');
ALTER TABLE ONLY "public"."events" ADD CONSTRAINT "events_pkey" PRIMARY KEY ("id", "at");
ALTER TABLE ONLY "public"."events_2026" ADD CONSTRAINT "events_2026_pkey" PRIMARY KEY ("id", "at");
ALTER INDEX "public"."events_pkey" ATTACH PARTITION "public"."events_2026_pkey";
CREATE INDEX "events_at_idx" ON ONLY "public"."events" USING "btree" ("at");
`

func partitionManifestForTest(t *testing.T) string {
	t.Helper()
	manifest, err := encodePartitionSchemaSnapshot("public.events", []string{"public.events_2026"}, partitionTreeDDL)
	require.NoError(t, err)
	return manifest
}

func TestValidatePartitionedSchemaRestoreScriptAcceptsCanonicalTree(t *testing.T) {
	require.NoError(t, validatePartitionedSchemaRestoreScript(partitionTreeDDL, "public.events", []string{"public.events_2026"}))
}

func TestValidatePartitionedSchemaRestoreScriptRefusesForeignTable(t *testing.T) {
	batch := partitionTreeDDL + "CREATE TABLE \"public\".\"other\" (\"id\" integer);\n"
	err := validatePartitionedSchemaRestoreScript(batch, "public.events", []string{"public.events_2026"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside the partition tree")
}

func TestValidatePartitionedSchemaRestoreScriptRefusesMissingMemberCreate(t *testing.T) {
	batch := strings.Replace(partitionTreeDDL,
		`CREATE TABLE "public"."events_2026" ("id" integer NOT NULL, "at" timestamp without time zone NOT NULL);`+"\n", "", 1)
	err := validatePartitionedSchemaRestoreScript(batch, "public.events", []string{"public.events_2026"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing CREATE TABLE for member")
}

func TestValidatePartitionedSchemaRestoreScriptRefusesParentWithoutPartitionBy(t *testing.T) {
	batch := strings.Replace(partitionTreeDDL, "PARTITION BY RANGE (\"at\")", "", 1)
	err := validatePartitionedSchemaRestoreScript(batch, "public.events", []string{"public.events_2026"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PARTITION BY")
}

func TestValidatePartitionedSchemaRestoreScriptRefusesAttachOfNonMember(t *testing.T) {
	batch := strings.Replace(partitionTreeDDL,
		`ATTACH PARTITION "public"."events_2026" FOR VALUES`,
		`ATTACH PARTITION "public"."events_2027" FOR VALUES`, 1)
	err := validatePartitionedSchemaRestoreScript(batch, "public.events", []string{"public.events_2026"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a member")
}

func TestValidatePartitionedSchemaRestoreScriptRefusesUnsupportedCommand(t *testing.T) {
	batch := partitionTreeDDL + "ALTER TABLE ONLY \"public\".\"events\" DROP COLUMN \"id\";\n"
	err := validatePartitionedSchemaRestoreScript(batch, "public.events", []string{"public.events_2026"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported ALTER TABLE command")
}

func TestEncodeDecodePartitionSnapshotRoundTrip(t *testing.T) {
	manifest := partitionManifestForTest(t)
	decoded, err := decodeSchemaSnapshot(manifest, "public.events")
	require.NoError(t, err)
	assert.True(t, decoded.Partitioned)
	assert.Equal(t, "public.events", decoded.Table)
	assert.Equal(t, []string{"public.events_2026"}, decoded.Members)
	assert.Equal(t, partitionTreeDDL, decoded.DDL)
}

func TestDecodePartitionSnapshotRejectsUnqualifiedMember(t *testing.T) {
	sum := sha256.Sum256([]byte(partitionTreeDDL))
	raw, err := json.Marshal(schemaSnapshot{
		Format: schemaSnapshotFormat, Table: "public.events", DDL: partitionTreeDDL,
		SHA256: hex.EncodeToString(sum[:]), Partitioned: true, Members: []string{"events_2026"},
	})
	require.NoError(t, err)
	_, err = decodeSchemaSnapshot(string(raw), "public.events")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "schema-qualified")
}

func TestDecodePartitionSnapshotRejectsTampering(t *testing.T) {
	manifest := partitionManifestForTest(t)
	tampered := strings.Replace(manifest, "events_at_idx", "events_at_idx2", 1)
	_, err := decodeSchemaSnapshot(tampered, "public.events")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SHA-256 mismatch")
}

func TestRestorePartitionedSnapshotRejectsExistingTree(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "1\n"},
	}}
	_, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"table": "public.events", "snapshot": partitionManifestForTest(t),
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
	assert.Len(t, ch.execs, 1, "an existing tree must stop before any DDL runs")
}

func TestRestorePartitionedSnapshotAppliesAndVerifies(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "0\n"},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(partitionTreeDDL))},
	}}
	out, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"table": "public.events", "snapshot": partitionManifestForTest(t),
	}))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	require.Len(t, ch.execs, 3)
	script := decodedPayload(t, ch.execs[1])
	assert.True(t, strings.HasPrefix(script, "BEGIN;"), "partition restore must be atomic")
	assert.True(t, strings.HasSuffix(strings.TrimSpace(script), "COMMIT;"))
	assert.Contains(t, script, "ATTACH PARTITION")
	assert.Contains(t, ch.execs[2], "-t '\"public\".\"events\"'")
	assert.Contains(t, ch.execs[2], "-t '\"public\".\"events_2026\"'")
}

func TestSchemaSnapshotDDLCapturesPartitionTree(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.events|p\n"},
		{ExitCode: 0, Stdout: "public.events_2026\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(partitionTreeDDL))},
	}}
	out, err := New().Execute(context.Background(), "schema_snapshot_ddl", pgInput(ch, map[string]any{
		"tables": []any{"events"}, "schema": "public",
	}))
	require.NoError(t, err)
	manifest, err := decodeSchemaSnapshot(out.Stdout, "public.events")
	require.NoError(t, err)
	assert.True(t, manifest.Partitioned)
	assert.Equal(t, []string{"public.events_2026"}, manifest.Members)
	assert.Contains(t, ch.execs[2], "-t '\"public\".\"events\"'")
	assert.Contains(t, ch.execs[2], "-t '\"public\".\"events_2026\"'")
}

func TestSchemaSnapshotFullRefusesPartitionedParent(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.events|p\n"},
		{ExitCode: 0, Stdout: "public.events_2026\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(partitionTreeDDL))},
	}}
	_, err := New().Execute(context.Background(), "schema_snapshot_full", pgInput(ch, map[string]any{
		"tables": []any{"events"}, "schema": "public",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "partitioned table")
}

func TestSchemaSnapshotDDLRefusesNonTableRelation(t *testing.T) {
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "public.users_idx|i\n"},
	}}
	_, err := New().Execute(context.Background(), "schema_snapshot_ddl", pgInput(ch, map[string]any{
		"tables": []any{"users_idx"}, "schema": "public",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a table or partitioned table")
}

func TestRestorePartitionedSnapshotInSet(t *testing.T) {
	manifest := partitionManifestForTest(t)
	raw, err := json.Marshal([]string{manifest})
	require.NoError(t, err)
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "|\n"},
		{ExitCode: 0},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(partitionTreeDDL))},
	}}
	out, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"snapshots": string(raw),
	}))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	script := decodedPayload(t, ch.execs[1])
	assert.True(t, strings.HasPrefix(script, "BEGIN;"))
	assert.Contains(t, script, "ATTACH PARTITION")
	assert.True(t, strings.HasSuffix(strings.TrimSpace(script), "COMMIT;"))
}
