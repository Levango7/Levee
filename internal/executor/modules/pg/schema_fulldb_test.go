package pg

// schema_fulldb_test.go pins the whole-database full-DML baseline.
// The per-table path refuses a trigger-bearing table outright; the
// whole-database path must capture one anyway (that is its purpose),
// restore it with user triggers suppressed for the duration of the
// single restore transaction, and refuse — offline where possible,
// and always before any mutation — when the snapshot cannot be a
// complete baseline: a post-capture table, a partitioned database,
// an empty database, or a tampered manifest.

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

func fulldbDDLFor(table string) string {
	return "CREATE TABLE " + table + " (id integer PRIMARY KEY, note text);\n"
}

func fulldbRowsFor(table string) string {
	return "INSERT INTO " + table + " (id, note) VALUES (1, 'baseline');\n"
}

// fulldbTriggerFnDDL is the catalog definition of the trigger
// function shared by the trigger-bearing tables in these tests.
// pg_dump's per-table dump omits it (it dumps the CREATE TRIGGER
// only), so the whole-database capture reads it from pg_trigger and
// prepends it; the scripted channel serves it here.
const fulldbTriggerFnDDL = "CREATE FUNCTION public.fulldb_audit_fn() RETURNS trigger\n" +
	"    LANGUAGE plpgsql\n" +
	"    AS $$ BEGIN INSERT INTO public.fulldb_audit VALUES (NEW.id); RETURN NEW; END $$;"

// fulldbTriggerDDL returns a pg_dump-shaped script for a
// trigger-bearing table: the table and the trigger that runs the
// shared function. The function itself is NOT in the script — the
// per-table pg_dump omits it — so a capture that did not read the
// function from the catalog would fail its self-containment check.
// The function is deliberately shared with the other table in the
// dedup test, so the two scripts carry the identical CREATE FUNCTION
// text once it is prepended.
func fulldbTriggerDDL(table, trigger string) string {
	return "CREATE TABLE " + table + " (id integer PRIMARY KEY, note text);\n" +
		"CREATE TRIGGER " + trigger + " AFTER INSERT ON " + table +
		" FOR EACH ROW EXECUTE FUNCTION public.fulldb_audit_fn();\n"
}

func fulldbManifestForTest(t *testing.T, table string) string {
	t.Helper()
	manifest, err := encodeFullSnapshot(table, fulldbDDLFor(table), fulldbRowsFor(table), nil, false)
	require.NoError(t, err)
	return manifest
}

// fulldbTriggerManifestForTest builds a member manifest exactly as
// the whole-database capture stores it for a trigger-bearing table:
// the catalog function definition prepended to the pg_dump script.
func fulldbTriggerManifestForTest(t *testing.T, table, trigger string) string {
	t.Helper()
	manifest, err := encodeFullSnapshot(table, fulldbTriggerFnDDL+";\n"+fulldbTriggerDDL(table, trigger), fulldbRowsFor(table), nil, true)
	require.NoError(t, err)
	return manifest
}

// fulldbCaptureScripted returns a channel that serves the whole
// sequence a schema_snapshot_full_db over tables issues: resolve the
// database, refuse partitioned relations, enumerate ordinary tables,
// then pg_dump schema and data for each table in catalog order.
func fulldbCaptureScripted(t *testing.T, database string, tables []string, partitioned bool) *scriptedPGChannel {
	t.Helper()
	partitionCount := "0"
	if partitioned {
		partitionCount = "1"
	}
	var listing strings.Builder
	for _, table := range tables {
		listing.WriteString(table + "\n")
	}
	results := []channel.ExecResult{
		{ExitCode: 0, Stdout: database + "\n"},
		{ExitCode: 0, Stdout: partitionCount + "\n"},
		{ExitCode: 0, Stdout: listing.String()},
	}
	for _, table := range tables {
		results = append(results,
			channel.ExecResult{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbDDLFor(table)))},
			channel.ExecResult{ExitCode: 0}, // trigger-function listing (empty: no user triggers)
			channel.ExecResult{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbRowsFor(table)))},
		)
	}
	return &scriptedPGChannel{results: results}
}

func TestSchemaSnapshotFullDBCapturesTriggerBearingTable(t *testing.T) {
	// The whole-database capture must NOT probe user triggers: a
	// trigger-bearing table is exactly what this path exists to
	// cover. The scripted channel has no trigger-check result
	// queued, so any trigger probe would fail the run.
	ch := fulldbCaptureScripted(t, "levee_replay", []string{"public.fulldb_a", "public.fulldb_b"}, false)
	out, err := New().Execute(context.Background(), "schema_snapshot_full_db", pgInput(ch, nil))
	require.NoError(t, err)
	assert.False(t, out.Changed, "capture is read-only")
	assert.Equal(t, 0, out.ExitCode)

	var wrapped fullDbSnapshot
	require.NoError(t, json.Unmarshal([]byte(out.Stdout), &wrapped))
	assert.Equal(t, fullDbSnapshotFormat, wrapped.Format)
	assert.Equal(t, "levee_replay", wrapped.Database)
	require.Len(t, wrapped.Tables, 2)
	// Every member is a per-table full-snapshot manifest carrying
	// its DDL and rows, so the restore can replay it verbatim.
	for i, table := range []string{"public.fulldb_a", "public.fulldb_b"} {
		manifest, err := decodeFullSnapshot(wrapped.Tables[i], table, true)
		require.NoError(t, err)
		assert.Equal(t, fulldbDDLFor(table), manifest.DDL)
		assert.Equal(t, fulldbRowsFor(table), manifest.Rows)
	}
	// Resolve the database, partition check, table listing, then
	// pg_dump, the trigger-function listing and the row dump per
	// table — and nothing else.
	assert.Len(t, ch.execs, 3+3*len(wrapped.Tables))
}

func TestSchemaSnapshotFullDBRefusesPartitionedDatabase(t *testing.T) {
	ch := fulldbCaptureScripted(t, "levee_replay", []string{"public.fulldb_a"}, true)
	_, err := New().Execute(context.Background(), "schema_snapshot_full_db", pgInput(ch, nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "partitioned table")
	assert.Len(t, ch.execs, 2, "the capture must stop before enumerating or dumping anything")
}

func TestSchemaSnapshotFullDBRefusesEmptyDatabase(t *testing.T) {
	ch := fulldbCaptureScripted(t, "levee_replay", nil, false)
	_, err := New().Execute(context.Background(), "schema_snapshot_full_db", pgInput(ch, nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no ordinary tables")
	assert.Len(t, ch.execs, 3)
}

func TestSchemaSnapshotFullDBRefusesOversizedDatabase(t *testing.T) {
	tables := make([]string, 0, maxDbFullSetSize+1)
	for i := 0; i <= maxDbFullSetSize; i++ {
		tables = append(tables, fmt.Sprintf("public.t%03d", i))
	}
	ch := fulldbCaptureScripted(t, "levee_replay", tables, false)
	_, err := New().Execute(context.Background(), "schema_snapshot_full_db", pgInput(ch, nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceed the")
	assert.Len(t, ch.execs, 3, "the bound is checked before any dump is issued")
}

func TestSchemaSnapshotFullDBRefusesPasswordArgument(t *testing.T) {
	ch := &scriptedPGChannel{}
	_, err := New().Execute(context.Background(), "schema_snapshot_full_db", pgInput(ch, map[string]any{
		"password": "hunter2",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "~/.pgpass")
	assert.Empty(t, ch.execs)
}

func TestSchemaRestoreFullDBAppliesBaselineWithTriggersSuppressed(t *testing.T) {
	tables := []string{"public.fulldb_a", "public.fulldb_b"}
	wrapped := fulldbWrappedForTest(t, "levee_replay", tables)
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "levee_replay\n"},    // current_database
		{ExitCode: 0, Stdout: "public.fulldb_a\n"}, // probe a
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbDDLFor("public.fulldb_a")))},
		{ExitCode: 0}, // trigger-function listing (empty: no user triggers)
		{ExitCode: 0, Stdout: "public.fulldb_a\npublic.fulldb_b\n"}, // coverage listing (memoized)
		{ExitCode: 0, Stdout: "public.fulldb_b\n"},                  // probe b
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbDDLFor("public.fulldb_b")))},
		{ExitCode: 0}, // trigger-function listing (empty: no user triggers)
		{ExitCode: 0}, // restore script
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbDDLFor("public.fulldb_a")))},
		{ExitCode: 0}, // trigger-function listing (empty)
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbRowsFor("public.fulldb_a")))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbDDLFor("public.fulldb_b")))},
		{ExitCode: 0}, // trigger-function listing (empty)
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbRowsFor("public.fulldb_b")))},
	}}
	out, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"snapshot":       wrapped,
		"allow_existing": true,
	}))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	assert.Equal(t, wrapped, out.Stdout, "the wrapped baseline is echoed back unchanged")

	script := decodedPayload(t, ch.execs[8])
	assert.True(t, strings.HasPrefix(script, "SET session_replication_role = replica;\n"),
		"user triggers must be suppressed before the baseline is replayed")
	assert.True(t, strings.HasSuffix(script, "SET session_replication_role = origin;\n"),
		"the suppression must be reset after the replay")
	assert.Contains(t, script, "BEGIN;")
	assert.Contains(t, script, "COMMIT;")
	assert.Contains(t, script, "DELETE FROM \"public\".\"fulldb_a\"")
	assert.Contains(t, script, "DELETE FROM \"public\".\"fulldb_b\"")
	assert.Contains(t, script, "INSERT INTO public.fulldb_a (id, note) VALUES (1, 'baseline')")
	assert.Contains(t, script, "INSERT INTO public.fulldb_b (id, note) VALUES (1, 'baseline')")
}

func TestSchemaRestoreFullDBRefusesPostCaptureTable(t *testing.T) {
	// A table created after capture is outside the baseline; a user
	// trigger could have written into it, so the restore must refuse
	// rather than silently skip it.
	tables := []string{"public.fulldb_a"}
	wrapped := fulldbWrappedForTest(t, "levee_replay", tables)
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "levee_replay\n"},
		{ExitCode: 0, Stdout: "public.fulldb_a\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbDDLFor("public.fulldb_a")))},
		{ExitCode: 0}, // trigger-function listing (empty: no user triggers)
		{ExitCode: 0, Stdout: "public.fulldb_a\npublic.fulldb_late\n"},
	}}
	_, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"snapshot":       wrapped,
		"allow_existing": true,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside the snapshot set")
	assert.Len(t, ch.execs, 5, "the coverage refusal must stop before any DELETE or INSERT")
}

func TestSchemaRestoreFullDBRefusesDatabaseMismatch(t *testing.T) {
	wrapped := fulldbWrappedForTest(t, "levee_replay", []string{"public.fulldb_a"})
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "other_db\n"},
	}}
	_, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"snapshot": wrapped,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match requested database")
	assert.Len(t, ch.execs, 1, "only the database resolution may run")
}

func TestSchemaRestoreFullDBRefusesTamperedManifestOffline(t *testing.T) {
	wrapped := fulldbWrappedForTest(t, "levee_replay", []string{"public.fulldb_a", "public.fulldb_b"})
	fields := map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(wrapped), &fields))
	tables := fields["tables"].([]any)
	tables[0] = "public.fulldb_a" + "\npublic.attacker"
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	// The wrapper hash is stale, which the decode catches before
	// anything but the database resolution runs.
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "levee_replay\n"},
	}}
	_, err = New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"snapshot": string(raw),
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SHA-256 mismatch")
	assert.Len(t, ch.execs, 1, "no target mutation may follow a tampered wrapper")
}

func TestDecodeFullDbSnapshotRejectsBadFormats(t *testing.T) {
	// Trailing data, an unsupported format, a malformed hash and a
	// non-full member must all refuse without touching the channel.
	good := fulldbWrappedForTest(t, "levee_replay", []string{"public.fulldb_a"})
	_, err := decodeFullDbSnapshot(good+"x", "levee_replay")
	require.ErrorContains(t, err, "trailing data")
	_, err = decodeFullDbSnapshot(good, "levee_replay")
	require.NoError(t, err)

	wrapped, err := json.Marshal(fullDbSnapshot{
		Format: "levee.pg.fulldb/v9", Database: "levee_replay", Tables: []string{"public.fulldb_a"},
		SHA256: "not-hex",
	})
	require.NoError(t, err)
	_, err = decodeFullDbSnapshot(string(wrapped), "levee_replay")
	require.ErrorContains(t, err, "unsupported whole-database snapshot format")

	wrapped, err = json.Marshal(fullDbSnapshot{
		Format: fullDbSnapshotFormat, Database: "levee_replay", Tables: []string{"public.fulldb_a"},
		SHA256: "not-hex",
	})
	require.NoError(t, err)
	_, err = decodeFullDbSnapshot(string(wrapped), "levee_replay")
	require.ErrorContains(t, err, "malformed")

	// A correctly signed wrapper whose member is not a
	// full-snapshot manifest is refused offline.
	sum := sha256.Sum256([]byte("CREATE TABLE x"))
	wrapped, err = json.Marshal(fullDbSnapshot{
		Format: fullDbSnapshotFormat, Database: "levee_replay", Tables: []string{"CREATE TABLE x"},
		SHA256: hex.EncodeToString(sum[:]),
	})
	require.NoError(t, err)
	_, err = decodeFullDbSnapshot(string(wrapped), "levee_replay")
	require.ErrorContains(t, err, "non-full-snapshot table manifest")
}

func TestSchemaRestorePerTableDoesNotSuppressTriggers(t *testing.T) {
	// The suppression is scoped to the whole-database path: the
	// per-table restore keeps its own behavior (it refuses trigger
	// tables at capture, so it never needs to suppress).
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "\n"}, // probe: table missing
		{ExitCode: 0},               // restore script
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fullRowsData))},
	}}
	_, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"table":    "public.rows_full",
		"snapshot": fullManifestForTest(t),
	}))
	require.NoError(t, err)
	assert.NotContains(t, decodedPayload(t, ch.execs[1]), "session_replication_role",
		"the per-table path must not carry the whole-database suppression")
}

// fulldbWrappedForTest builds the wrapper exactly as the capture does,
// so tests that only care about the restore side can feed it a valid
// baseline without scripting a capture.
func fulldbWrappedForTest(t *testing.T, database string, tables []string) string {
	t.Helper()
	manifests := make([]string, 0, len(tables))
	for _, table := range tables {
		manifests = append(manifests, fulldbManifestForTest(t, table))
	}
	wrapped, err := encodeFullDbSnapshot(database, manifests)
	require.NoError(t, err)
	return wrapped
}

func TestEncodeFullDbSnapshotTamperDetection(t *testing.T) {
	wrapped := fulldbWrappedForTest(t, "levee_replay", []string{"public.fulldb_a", "public.fulldb_b"})
	var manifest fullDbSnapshot
	require.NoError(t, json.Unmarshal([]byte(wrapped), &manifest))
	// A wrapper whose hash does not cover the recorded table list is
	// refused before any connection is used.
	manifest.Tables = append(manifest.Tables, "public.fulldb_c")
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	_, err = decodeFullDbSnapshot(string(raw), "levee_replay")
	require.ErrorContains(t, err, "SHA-256 mismatch")

	// The recorded hash is over the newline-joined table list, so a
	// wrapper that reorders tables without re-signing is refused too.
	var swapped fullDbSnapshot
	require.NoError(t, json.Unmarshal([]byte(wrapped), &swapped))
	swapped.Tables[0], swapped.Tables[1] = swapped.Tables[1], swapped.Tables[0]
	raw, err = json.Marshal(swapped)
	require.NoError(t, err)
	_, err = decodeFullDbSnapshot(string(raw), "levee_replay")
	require.ErrorContains(t, err, "SHA-256 mismatch")

	// A re-signed wrapper whose member is not a full-snapshot
	// manifest is refused offline.
	swapped.Tables = []string{"CREATE TABLE x"}
	sum := sha256.Sum256([]byte("CREATE TABLE x"))
	swapped.SHA256 = hex.EncodeToString(sum[:])
	raw, err = json.Marshal(swapped)
	require.NoError(t, err)
	_, err = decodeFullDbSnapshot(string(raw), "levee_replay")
	require.ErrorContains(t, err, "non-full-snapshot table manifest")
}

func TestSchemaSnapshotFullDBCapturesTriggerFunction(t *testing.T) {
	// A trigger-bearing table is captured whole: pg_dump names the
	// trigger, and the function it executes is read from the catalog
	// and prepended, so the stored script is self-contained.
	table := "public.fulldb_trigger"
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "levee_replay\n"},
		{ExitCode: 0, Stdout: "0\n"},
		{ExitCode: 0, Stdout: table + "\n"},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbTriggerDDL(table, "fulldb_trigger_write")))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbTriggerFnDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbRowsFor(table)))},
	}}
	out, err := New().Execute(context.Background(), "schema_snapshot_full_db", pgInput(ch, nil))
	require.NoError(t, err)
	assert.False(t, out.Changed, "capture is read-only")

	var wrapped fullDbSnapshot
	require.NoError(t, json.Unmarshal([]byte(out.Stdout), &wrapped))
	require.Len(t, wrapped.Tables, 1)
	manifest, err := decodeFullSnapshot(wrapped.Tables[0], table, true)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(manifest.DDL, "CREATE FUNCTION public.fulldb_audit_fn"),
		"the trigger function is defined before the trigger that runs it")
	assert.Contains(t, manifest.DDL, "CREATE TRIGGER fulldb_trigger_write")
	assert.Contains(t, manifest.DDL, "CREATE TABLE public.fulldb_trigger")
	// Resolve the database, partition check, table listing, then
	// pg_dump, the trigger-function listing and the row dump.
	assert.Len(t, ch.execs, 6)
}

func TestSchemaRestoreFullDBDedupesSharedTriggerFunction(t *testing.T) {
	// Two tables whose triggers run the same function: each member
	// script carries the identical CREATE FUNCTION, and the restore
	// emits it exactly once.
	manifests := []string{
		fulldbTriggerManifestForTest(t, "public.fulldb_a", "fulldb_a_write"),
		fulldbTriggerManifestForTest(t, "public.fulldb_b", "fulldb_b_write"),
	}
	wrapped, err := encodeFullDbSnapshot("levee_replay", manifests)
	require.NoError(t, err)
	ch := &scriptedPGChannel{results: []channel.ExecResult{
		{ExitCode: 0, Stdout: "levee_replay\n"},
		{ExitCode: 0, Stdout: "\n"}, // probe a: missing
		{ExitCode: 0, Stdout: "\n"}, // probe b: missing
		{ExitCode: 0},               // restore script
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbTriggerDDL("public.fulldb_a", "fulldb_a_write")))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbTriggerFnDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbRowsFor("public.fulldb_a")))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbTriggerDDL("public.fulldb_b", "fulldb_b_write")))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbTriggerFnDDL))},
		{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(fulldbRowsFor("public.fulldb_b")))},
	}}
	out, err := New().Execute(context.Background(), "schema_restore", pgInput(ch, map[string]any{
		"snapshot": wrapped,
	}))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	script := decodedPayload(t, ch.execs[3])
	assert.Equal(t, 1, strings.Count(script, "CREATE FUNCTION public.fulldb_audit_fn"),
		"the shared trigger function is created exactly once")
	assert.Contains(t, script, "CREATE TRIGGER fulldb_a_write")
	assert.Contains(t, script, "CREATE TRIGGER fulldb_b_write")
}
