//go:build pgreplay

package pg

// Opt-in real-server proof, driven by scripts/replay_pg_schema.py. The Python
// launcher owns the disposable SSH+PostgreSQL container; this test uses the
// production SSH channel and strict known_hosts verification.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
	sshchannel "github.com/nexus/levee/internal/channel/ssh"
	"github.com/nexus/levee/internal/executor"
)

type replayTarget struct {
	port int
	key  string
}

func (t replayTarget) Host() string { return "127.0.0.1" }
func (t replayTarget) Port() int    { return t.port }
func (t replayTarget) Type() string { return "ssh" }
func (t replayTarget) Credentials() channel.CredentialRef {
	return channel.CredentialRef{Username: "postgres", KeyPath: t.key}
}

type countingReplayChannel struct {
	channel.Channel
	execs int
}

func (c *countingReplayChannel) Exec(ctx context.Context, command string) (*channel.ExecResult, error) {
	c.execs++
	return c.Channel.Exec(ctx, command)
}

func TestRealPostgresSchemaReplay(t *testing.T) {
	if os.Getenv("LEVEE_PG_REPLAY") != "1" {
		t.Skip("run scripts/replay_pg_schema.py for the isolated real-server proof")
	}
	port, err := strconv.Atoi(os.Getenv("LEVEE_PG_REPLAY_PORT"))
	require.NoError(t, err)
	key := os.Getenv("LEVEE_PG_REPLAY_KEY")
	knownHosts := os.Getenv("LEVEE_PG_REPLAY_KNOWN_HOSTS")
	require.NotEmpty(t, key)
	require.NotEmpty(t, knownHosts)

	ctx := context.Background()
	target := replayTarget{port: port, key: key}
	transport, err := sshchannel.NewChannel(target, &sshchannel.Config{
		StrictHostCheck: true,
		KnownHostsPath:  knownHosts,
		ConnectTimeout:  10 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, transport.Connect(ctx))
	t.Cleanup(func() { _ = transport.Close() })
	ch := &countingReplayChannel{Channel: transport}
	conn := pgConn{Host: "127.0.0.1", Port: "5432", User: "postgres", Database: "postgres"}
	input := func(args map[string]any) executor.ModuleInput {
		args["database"] = "postgres"
		return executor.ModuleInput{Args: args, Target: target, Channel: ch}
	}

	seed, err := runPsql(ctx, ch, conn, `CREATE TABLE public.users (
		id serial PRIMARY KEY,
		email text NOT NULL UNIQUE,
		parent_id integer REFERENCES public.users(id)
	);
	CREATE INDEX users_email_idx ON public.users USING btree (email);`)
	require.NoError(t, err)
	require.Zero(t, seed.ExitCode, seed.Stderr)

	capture, err := New().Execute(ctx, "schema_snapshot_ddl", input(map[string]any{
		"tables": []any{"users"}, "schema": "public",
	}))
	require.NoError(t, err)
	assert.False(t, capture.Changed)
	manifest := capture.Stdout
	assert.Contains(t, manifest, schemaSnapshotFormat)
	t.Logf("captured %d bytes of versioned schema evidence", len(manifest))

	// Simulate the failed change's only recoverable end state: the original
	// relation is gone. Restore must recreate it and verify a fresh dump.
	drop, err := runPsql(ctx, ch, conn, "DROP TABLE public.users")
	require.NoError(t, err)
	require.Zero(t, drop.ExitCode, drop.Stderr)
	restored, err := New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "public.users", "snapshot": manifest,
	}))
	require.NoError(t, err)
	assert.True(t, restored.Changed)

	check, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM pg_constraint WHERE conrelid = 'public.users'::regclass AND contype IN ('p', 'f', 'u')),
		(SELECT count(*) FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'users')`)
	require.NoError(t, err)
	require.Zero(t, check.ExitCode, check.Stderr)
	assert.Equal(t, "3|3", strings.TrimSpace(check.Stdout), "PK + self FK + unique; their indexes + the secondary index")

	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "public.users", "snapshot": manifest,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")

	// Even a correctly re-checksummed malicious payload must fail offline,
	// before another command reaches PostgreSQL.
	var tampered map[string]any
	require.NoError(t, json.Unmarshal([]byte(manifest), &tampered))
	tampered["ddl"] = tampered["ddl"].(string) + "\nDROP TABLE public.users;\n"
	sum := sha256.Sum256([]byte(tampered["ddl"].(string)))
	tampered["sha256"] = hex.EncodeToString(sum[:])
	rawTampered, err := json.Marshal(tampered)
	require.NoError(t, err)
	before := ch.execs
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "public.users", "snapshot": string(rawTampered),
	}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "outside the pg_dump restrict pair")
	require.Equal(t, before, ch.execs, "tampered input must not reach the server")
	t.Log("REAL_PG_REPLAY PASS: capture, drop, restore, catalog checks, existing-table refusal, tamper refusal")

	// IDENTITY + a cyclic cross-table FK: grouped recovery must create both base
	// tables before adding either constraint, inside one transaction.
	seedSet, err := runPsql(ctx, ch, conn, `CREATE TABLE public.parent (
		id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		child_id integer
	);
	CREATE TABLE public.child (
		id integer PRIMARY KEY,
		parent_id integer
	);
	ALTER TABLE public.parent ADD CONSTRAINT parent_child_fk FOREIGN KEY (child_id) REFERENCES public.child(id);
	ALTER TABLE public.child ADD CONSTRAINT child_parent_fk FOREIGN KEY (parent_id) REFERENCES public.parent(id);`)
	require.NoError(t, err)
	require.Zero(t, seedSet.ExitCode, seedSet.Stderr)
	parentCapture, err := New().Execute(ctx, "schema_snapshot_ddl", input(map[string]any{"tables": []any{"parent"}}))
	require.NoError(t, err)
	childCapture, err := New().Execute(ctx, "schema_snapshot_ddl", input(map[string]any{"tables": []any{"child"}}))
	require.NoError(t, err)
	rawSet, err := json.Marshal([]string{childCapture.Stdout, parentCapture.Stdout})
	require.NoError(t, err)
	_, err = runPsql(ctx, ch, conn, "DROP TABLE public.parent, public.child")
	require.NoError(t, err)
	restoredSet, err := New().Execute(ctx, "schema_restore", input(map[string]any{"snapshots": string(rawSet)}))
	require.NoError(t, err)
	assert.True(t, restoredSet.Changed)
	setCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM pg_constraint WHERE conrelid IN ('public.parent'::regclass, 'public.child'::regclass) AND contype IN ('p', 'f')),
		(SELECT attidentity FROM pg_attribute WHERE attrelid = 'public.parent'::regclass AND attname = 'id')`)
	require.NoError(t, err)
	assert.Equal(t, "4|a", strings.TrimSpace(setCheck.Stdout), "two PKs + two FKs; parent ID is ALWAYS IDENTITY")
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{"snapshots": string(rawSet)}))
	require.ErrorContains(t, err, "already exists")

	var childTampered map[string]any
	require.NoError(t, json.Unmarshal([]byte(childCapture.Stdout), &childTampered))
	originalChildDDL := childTampered["ddl"].(string)
	mutatedChildDDL := strings.ReplaceAll(originalChildDDL, `"public"."parent"("id")`, `"public"."other"("id")`)
	mutatedChildDDL = strings.ReplaceAll(mutatedChildDDL, `"public"."parent"(id)`, `"public"."other"(id)`)
	mutatedChildDDL = strings.ReplaceAll(mutatedChildDDL, "public.parent(id)", "public.other(id)")
	require.NotEqual(t, originalChildDDL, mutatedChildDDL, "the tamper test must change real pg_dump bytes")
	childTampered["ddl"] = mutatedChildDDL
	tamperedSum := sha256.Sum256([]byte(childTampered["ddl"].(string)))
	childTampered["sha256"] = hex.EncodeToString(tamperedSum[:])
	rawTamperedChild, err := json.Marshal(childTampered)
	require.NoError(t, err)
	rawTamperedSet, err := json.Marshal([]string{string(rawTamperedChild), parentCapture.Stdout})
	require.NoError(t, err)
	beforeSet := ch.execs
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{"snapshots": string(rawTamperedSet)}))
	require.ErrorContains(t, err, "outside the snapshot set")
	assert.Equal(t, beforeSet, ch.execs, "an out-of-set FK must be rejected before any server command")

	// The deferred constraint fails only after every base table was created.
	// ON_ERROR_STOP must roll the entire transaction back rather than leaving a
	// half-restored parent/child pair behind.
	seedRollback, err := runPsql(ctx, ch, conn, `CREATE TABLE public.parent_fail (id integer PRIMARY KEY);
	CREATE TABLE public.child_fail (id integer PRIMARY KEY, parent_id text);`)
	require.NoError(t, err)
	require.Zero(t, seedRollback.ExitCode, seedRollback.Stderr)
	parentFail, err := New().Execute(ctx, "schema_snapshot_ddl", input(map[string]any{"tables": []any{"parent_fail"}}))
	require.NoError(t, err)
	childFail, err := New().Execute(ctx, "schema_snapshot_ddl", input(map[string]any{"tables": []any{"child_fail"}}))
	require.NoError(t, err)
	_, err = runPsql(ctx, ch, conn, "DROP TABLE public.parent_fail, public.child_fail")
	require.NoError(t, err)
	var failFields map[string]any
	require.NoError(t, json.Unmarshal([]byte(childFail.Stdout), &failFields))
	failFields["ddl"] = failFields["ddl"].(string) + "\nALTER TABLE ONLY public.child_fail ADD CONSTRAINT bad_fk FOREIGN KEY (parent_id) REFERENCES public.parent_fail(id);\n"
	failSum := sha256.Sum256([]byte(failFields["ddl"].(string)))
	failFields["sha256"] = hex.EncodeToString(failSum[:])
	rawFailChild, err := json.Marshal(failFields)
	require.NoError(t, err)
	rawFailSet, err := json.Marshal([]string{string(rawFailChild), parentFail.Stdout})
	require.NoError(t, err)
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{"snapshots": string(rawFailSet)}))
	require.Error(t, err, "an incompatible FK must fail the transaction")
	rollbackCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		COALESCE(to_regclass('public.parent_fail')::text, '') || '|' || COALESCE(to_regclass('public.child_fail')::text, '')`)
	require.NoError(t, err)
	assert.Equal(t, "|", strings.TrimSpace(rollbackCheck.Stdout), "a deferred FK failure must roll back both base tables")
	t.Log("REAL_PG_SET_REPLAY PASS: plain IDENTITY, cyclic FKs, one transaction, existing-set and out-of-set tamper refusal, deferred-failure rollback")

	// Partitioned table: the whole tree is one snapshot, restored in a
	// single transaction, and verified against a fresh multi-table dump.
	seedPart, err := runPsql(ctx, ch, conn, `CREATE TABLE public.events (id integer NOT NULL, at timestamp without time zone NOT NULL) PARTITION BY RANGE (at);
	CREATE TABLE public.events_2026 (id integer NOT NULL, at timestamp without time zone NOT NULL);
	CREATE TABLE public.events_2027 (id integer NOT NULL, at timestamp without time zone NOT NULL);
	ALTER TABLE ONLY public.events ATTACH PARTITION public.events_2026 FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
	ALTER TABLE ONLY public.events ATTACH PARTITION public.events_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
	ALTER TABLE ONLY public.events ADD CONSTRAINT events_pkey PRIMARY KEY (id, at);
	ALTER TABLE ONLY public.events_2026 ADD CONSTRAINT events_2026_pkey PRIMARY KEY (id, at);
	ALTER TABLE ONLY public.events_2027 ADD CONSTRAINT events_2027_pkey PRIMARY KEY (id, at);
	CREATE INDEX events_at_idx ON ONLY public.events USING btree (at);`)
	require.NoError(t, err)
	require.Zero(t, seedPart.ExitCode, seedPart.Stderr)
	partCapture, err := New().Execute(ctx, "schema_snapshot_ddl", input(map[string]any{
		"tables": []any{"events"}, "schema": "public",
	}))
	require.NoError(t, err)
	var partManifest schemaSnapshot
	require.NoError(t, json.Unmarshal([]byte(partCapture.Stdout), &partManifest))
	assert.True(t, partManifest.Partitioned)
	require.Len(t, partManifest.Members, 2)
	assert.Contains(t, partManifest.Members, "public.events_2026")
	assert.Contains(t, partManifest.Members, "public.events_2027")
	_, err = runPsql(ctx, ch, conn, "DROP TABLE public.events")
	require.NoError(t, err)
	partRestored, err := New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "public.events", "snapshot": partCapture.Stdout,
	}))
	require.NoError(t, err)
	assert.True(t, partRestored.Changed)
	partCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM pg_partition_tree('public.events')),
		(SELECT count(*) FROM pg_constraint WHERE conrelid IN ('public.events'::regclass, 'public.events_2026'::regclass, 'public.events_2027'::regclass) AND contype = 'p'),
		(SELECT count(*) FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'events' AND indexname = 'events_at_idx')`)
	require.NoError(t, err)
	assert.Equal(t, "3|3|1", strings.TrimSpace(partCheck.Stdout), "parent + two partitions; three PKs; the partitioned secondary index on the parent")
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "public.events", "snapshot": partCapture.Stdout,
	}))
	require.ErrorContains(t, err, "already exists")

	var partTampered map[string]any
	require.NoError(t, json.Unmarshal([]byte(partCapture.Stdout), &partTampered))
	partDDL := partTampered["ddl"].(string)
	mutatedPartDDL := strings.Replace(partDDL,
		`ATTACH PARTITION "public"."events_2026" FOR VALUES`,
		`ATTACH PARTITION "public"."other" FOR VALUES`, 1)
	require.NotEqual(t, partDDL, mutatedPartDDL, "the tamper test must change real pg_dump bytes")
	partTampered["ddl"] = mutatedPartDDL
	partSum := sha256.Sum256([]byte(mutatedPartDDL))
	partTampered["sha256"] = hex.EncodeToString(partSum[:])
	rawPartTampered, err := json.Marshal(partTampered)
	require.NoError(t, err)
	beforePart := ch.execs
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "public.events", "snapshot": string(rawPartTampered),
	}))
	require.ErrorContains(t, err, "not a member")
	assert.Equal(t, beforePart, ch.execs, "an out-of-tree attach must be rejected before any server command")
	t.Log("REAL_PG_PARTITION_REPLAY PASS: tree capture, drop, single-transaction restore, catalog checks, existing-tree refusal, out-of-tree attach refusal")

	// In-place undo with named constraints and a serial column:
	// the change adds a CHECK constraint, a plain column and a
	// serial column; the generated undo must drop them in
	// dependency order and leave the table byte-identical to
	// the before snapshot.
	seedUndo, err := runPsql(ctx, ch, conn, `CREATE TABLE public.undo_users (
		id serial PRIMARY KEY,
		email text NOT NULL UNIQUE
	);`)
	require.NoError(t, err)
	require.Zero(t, seedUndo.ExitCode, seedUndo.Stderr)
	undoBefore, err := New().Execute(ctx, "schema_snapshot_ddl", input(map[string]any{
		"tables": []any{"undo_users"}, "schema": "public",
	}))
	require.NoError(t, err)
	mutateUndo, err := runPsql(ctx, ch, conn, `ALTER TABLE public.undo_users ADD COLUMN age integer;
	ALTER TABLE public.undo_users ADD CONSTRAINT undo_users_age_check CHECK (age >= 0);
	ALTER TABLE public.undo_users ADD COLUMN nickname serial;`)
	require.NoError(t, err)
	require.Zero(t, mutateUndo.ExitCode, mutateUndo.Stderr)
	undoAfter, err := New().Execute(ctx, "schema_snapshot_ddl", input(map[string]any{
		"tables": []any{"undo_users"}, "schema": "public",
	}))
	require.NoError(t, err)
	undoOut, err := New().Execute(ctx, "schema_undo", input(map[string]any{
		"before": undoBefore.Stdout, "after": undoAfter.Stdout,
	}))
	require.NoError(t, err)
	assert.False(t, undoOut.Changed)
	assert.Contains(t, undoOut.Stdout, "ALTER TABLE public.undo_users DROP CONSTRAINT undo_users_age_check;")
	assert.Contains(t, undoOut.Stdout, "ALTER TABLE public.undo_users DROP COLUMN age;")
	assert.Contains(t, undoOut.Stdout, "ALTER TABLE public.undo_users DROP COLUMN nickname;")
	// The serial nickname column's owned sequence is cascaded
	// away by the DROP COLUMN itself, so no separate DROP
	// SEQUENCE is emitted.
	assert.NotContains(t, undoOut.Stdout, "DROP SEQUENCE public.undo_users_nickname_seq;")
	undoApplied, err := New().Execute(ctx, "schema_undo_apply", input(map[string]any{
		"before": undoBefore.Stdout, "after": undoAfter.Stdout,
	}))
	require.NoError(t, err)
	assert.True(t, undoApplied.Changed)
	undoCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM pg_attribute WHERE attrelid = 'public.undo_users'::regclass AND attnum > 0 AND NOT attisdropped),
		(SELECT count(*) FROM pg_constraint WHERE conrelid = 'public.undo_users'::regclass),
		(SELECT count(*) FROM pg_class WHERE relkind = 'S' AND relnamespace = 'public'::regnamespace AND relname LIKE 'undo_users%')`)
	require.NoError(t, err)
	require.Zero(t, undoCheck.ExitCode, undoCheck.Stderr)
	assert.Equal(t, "2|2|1", strings.TrimSpace(undoCheck.Stdout), "columns back to id+email; PK+UNIQUE constraints; only the owned id sequence remains")

	// Full row recovery: values and sequence state must survive a DROP, not just
	// the table definition. This also exercises JSONB, bytea, arrays and NULLs.
	seedFull, err := runPsql(ctx, ch, conn, `CREATE TABLE public.rows_full (
		id serial PRIMARY KEY,
		name text NOT NULL,
		amount numeric,
		payload jsonb,
		raw bytea,
		tags text[]
	);
	INSERT INTO public.rows_full (name, amount, payload, raw, tags) VALUES
		('alice', -12.50, '{"k":1}', '\xdeadbeef', '{a,b}'),
		('quote''s', 0, NULL, NULL, NULL);`)
	require.NoError(t, err)
	require.Zero(t, seedFull.ExitCode, seedFull.Stderr)
	fullCapture, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"rows_full"}}))
	require.NoError(t, err)
	assert.False(t, fullCapture.Changed)
	_, err = runPsql(ctx, ch, conn, "DROP TABLE public.rows_full")
	require.NoError(t, err)
	fullRestored, err := New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "public.rows_full", "snapshot": fullCapture.Stdout,
	}))
	require.NoError(t, err)
	assert.True(t, fullRestored.Changed)
	fullCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM public.rows_full),
		(SELECT max(id) FROM public.rows_full),
		(SELECT nextval('public.rows_full_id_seq')),
		(SELECT name || '|' || amount::text || '|' || coalesce(payload::text, '') || '|' || coalesce(raw::text, '') || '|' || coalesce(array_to_string(tags, ','), '') FROM public.rows_full WHERE id = 1),
		(SELECT name || '|' || amount::text || '|' || coalesce(payload::text, '') || '|' || coalesce(raw::text, '') || '|' || coalesce(array_to_string(tags, ','), '') FROM public.rows_full WHERE id = 2)`)
	require.NoError(t, err)
	assert.Equal(t, "2|2|3|alice|-12.50|{\"k\": 1}|\\xdeadbeef|a,b|quote's|0|||", strings.TrimSpace(fullCheck.Stdout))
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "public.rows_full", "snapshot": fullCapture.Stdout,
	}))
	require.ErrorContains(t, err, "already exists")

	// Full sets defer both self and cross-table FKs until after rows and setval.
	seedFullSet, err := runPsql(ctx, ch, conn, `CREATE TABLE public.parent_full (id serial PRIMARY KEY);
	CREATE TABLE public.child_full (id serial PRIMARY KEY, parent_id integer, self_id integer);
	INSERT INTO public.parent_full (id) VALUES (1);
	INSERT INTO public.child_full (id, parent_id, self_id) VALUES (1, 1, 1);
	ALTER TABLE public.child_full ADD CONSTRAINT child_parent_fk FOREIGN KEY (parent_id) REFERENCES public.parent_full(id);
	ALTER TABLE public.child_full ADD CONSTRAINT child_self_fk FOREIGN KEY (self_id) REFERENCES public.child_full(id);`)
	require.NoError(t, err)
	require.Zero(t, seedFullSet.ExitCode, seedFullSet.Stderr)
	parentFull, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"parent_full"}}))
	require.NoError(t, err)
	childFull, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"child_full"}}))
	require.NoError(t, err)
	rawFullSet, err := json.Marshal([]string{childFull.Stdout, parentFull.Stdout})
	require.NoError(t, err)
	_, err = runPsql(ctx, ch, conn, "DROP TABLE public.parent_full, public.child_full")
	require.NoError(t, err)
	fullSetRestored, err := New().Execute(ctx, "schema_restore", input(map[string]any{"snapshots": string(rawFullSet)}))
	require.NoError(t, err)
	assert.True(t, fullSetRestored.Changed)
	fullSetCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM pg_constraint WHERE conrelid IN ('public.parent_full'::regclass, 'public.child_full'::regclass) AND contype IN ('p', 'f')),
		(SELECT count(*) FROM public.parent_full),
		(SELECT count(*) FROM public.child_full),
		(SELECT nextval('public.child_full_id_seq'))`)
	require.NoError(t, err)
	assert.Equal(t, "4|1|1|1", strings.TrimSpace(fullSetCheck.Stdout), "two PKs + self FK + cross FK; both rows and child sequence restored")

	// DML rollback is the other half: the table still exists. Only an exact
	// current-schema match permits replacing rows, and constraints must be
	// dropped and re-added inside the same transaction.
	mutateFull, err := runPsql(ctx, ch, conn, `UPDATE public.rows_full SET name = 'changed', amount = 99 WHERE id = 1;
	INSERT INTO public.rows_full (id, name) VALUES (99, 'intruder');`)
	require.NoError(t, err)
	require.Zero(t, mutateFull.ExitCode, mutateFull.Stderr)
	dmlRestored, err := New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "public.rows_full", "snapshot": fullCapture.Stdout, "allow_existing": true,
	}))
	require.NoError(t, err)
	assert.True(t, dmlRestored.Changed)
	dmlCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM public.rows_full),
		(SELECT count(*) FROM public.rows_full WHERE id = 99),
		(SELECT name FROM public.rows_full WHERE id = 1),
		(SELECT nextval('public.rows_full_id_seq'))`)
	require.NoError(t, err)
	assert.Equal(t, "2|0|alice|3", strings.TrimSpace(dmlCheck.Stdout), "DML changes and the extra row are rolled back; sequence returns to baseline")

	mutateFullSet, err := runPsql(ctx, ch, conn, "UPDATE public.child_full SET parent_id = NULL, self_id = NULL")
	require.NoError(t, err)
	require.Zero(t, mutateFullSet.ExitCode, mutateFullSet.Stderr)
	fullSetDMLRestored, err := New().Execute(ctx, "schema_restore", input(map[string]any{
		"snapshots": string(rawFullSet), "allow_existing": true,
	}))
	require.NoError(t, err)
	assert.True(t, fullSetDMLRestored.Changed)
	fullSetDMLCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT parent_id FROM public.child_full),
		(SELECT self_id FROM public.child_full),
		(SELECT count(*) FROM pg_constraint WHERE conrelid = 'public.child_full'::regclass AND contype = 'f')`)
	require.NoError(t, err)
	assert.Equal(t, "1|1|2", strings.TrimSpace(fullSetDMLCheck.Stdout), "self and cross-table relationships and both constraints are restored")

	// A parent-row baseline alone cannot undo children removed by an inbound
	// cascading FK, so the capture records the transitive closure and the
	// restore set must contain every closure member. Capturing the parent
	// records the child; capturing the set and restoring it after a cascade
	// delete must bring both tables back to baseline.
	seedCascade, err := runPsql(ctx, ch, conn, `CREATE TABLE public.cascade_parent (id integer PRIMARY KEY);
	CREATE TABLE public.cascade_child (
		id integer PRIMARY KEY,
		parent_id integer REFERENCES public.cascade_parent(id) ON DELETE CASCADE
	);
	INSERT INTO public.cascade_parent VALUES (1);
	INSERT INTO public.cascade_child VALUES (1, 1);`)
	require.NoError(t, err)
	require.Zero(t, seedCascade.ExitCode, seedCascade.Stderr)
	cascadeParent, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"cascade_parent"}}))
	require.NoError(t, err)
	var cascadeHeader struct {
		Table           string   `json:"table"`
		CascadeChildren []string `json:"cascade_children"`
	}
	require.NoError(t, json.Unmarshal([]byte(cascadeParent.Stdout), &cascadeHeader))
	assert.Equal(t, "public.cascade_parent", cascadeHeader.Table)
	assert.Equal(t, []string{"public.cascade_child"}, cascadeHeader.CascadeChildren)
	cascadeChild, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"cascade_child"}}))
	require.NoError(t, err)
	rawCascadeSet, err := json.Marshal([]string{cascadeChild.Stdout, cascadeParent.Stdout})
	require.NoError(t, err)
	mutateCascade, err := runPsql(ctx, ch, conn, "DELETE FROM public.cascade_parent WHERE id = 1")
	require.NoError(t, err)
	require.Zero(t, mutateCascade.ExitCode, mutateCascade.Stderr)
	cascadeRestored, err := New().Execute(ctx, "schema_restore", input(map[string]any{
		"snapshots": string(rawCascadeSet), "allow_existing": true,
	}))
	require.NoError(t, err)
	assert.True(t, cascadeRestored.Changed)
	cascadeCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM public.cascade_parent),
		(SELECT count(*) FROM public.cascade_child)`)
	require.NoError(t, err)
	assert.Equal(t, "1|1", strings.TrimSpace(cascadeCheck.Stdout), "cascade delete rolled back for both parent and child")

	// User triggers can write to arbitrary tables too. pg_dump includes them in
	// the table schema and the existing AST boundary must refuse the capture.
	seedTrigger, err := runPsql(ctx, ch, conn, `CREATE TABLE public.trigger_full (id integer PRIMARY KEY);
	CREATE TABLE public.trigger_audit (id integer);
	CREATE FUNCTION public.trigger_full_audit() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN INSERT INTO public.trigger_audit VALUES (NEW.id); RETURN NEW; END;
	$$;
	CREATE TRIGGER trigger_full_write AFTER INSERT ON public.trigger_full
	FOR EACH ROW EXECUTE FUNCTION public.trigger_full_audit();`)
	require.NoError(t, err)
	require.Zero(t, seedTrigger.ExitCode, seedTrigger.Stderr)
	_, err = New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"trigger_full"}}))
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "trig")
	t.Log("REAL_PG_FULL_REPLAY PASS: rows, sequence setval, NULL/JSONB/bytea/array values, self+cross FK after rows, existing-table refusal, DML rollback, inbound-cascade closure capture+restore, trigger refusal")
}

// TestRealPostgresCascadeClosureReplay proves the inbound cascade
// closure semantics on a live server: multi-level transitivity,
// self-reference exclusion and cyclic de-duplication, plus a
// multi-level restore that rebuilds the whole chain after a
// cascading delete.
func TestRealPostgresCascadeClosureReplay(t *testing.T) {
	if os.Getenv("LEVEE_PG_REPLAY") != "1" {
		t.Skip("run scripts/replay_pg_schema.py for the isolated real-server proof")
	}
	port, err := strconv.Atoi(os.Getenv("LEVEE_PG_REPLAY_PORT"))
	require.NoError(t, err)
	key := os.Getenv("LEVEE_PG_REPLAY_KEY")
	knownHosts := os.Getenv("LEVEE_PG_REPLAY_KNOWN_HOSTS")
	require.NotEmpty(t, key)
	require.NotEmpty(t, knownHosts)

	ctx := context.Background()
	target := replayTarget{port: port, key: key}
	transport, err := sshchannel.NewChannel(target, &sshchannel.Config{
		StrictHostCheck: true,
		KnownHostsPath:  knownHosts,
		ConnectTimeout:  10 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, transport.Connect(ctx))
	t.Cleanup(func() { _ = transport.Close() })
	ch := &countingReplayChannel{Channel: transport}
	conn := pgConn{Host: "127.0.0.1", Port: "5432", User: "postgres", Database: "postgres"}
	input := func(args map[string]any) executor.ModuleInput {
		args["database"] = "postgres"
		return executor.ModuleInput{Args: args, Target: target, Channel: ch}
	}

	// Multi-level chain: grandparent <- mid <- leaf, all CASCADE.
	seed, err := runPsql(ctx, ch, conn, `CREATE TABLE public.closure_grand (id integer PRIMARY KEY);
CREATE TABLE public.closure_mid (
	id integer PRIMARY KEY,
	grand_id integer REFERENCES public.closure_grand(id) ON DELETE CASCADE
);
CREATE TABLE public.closure_leaf (
	id integer PRIMARY KEY,
	mid_id integer REFERENCES public.closure_mid(id) ON DELETE CASCADE
);
INSERT INTO public.closure_grand VALUES (1);
INSERT INTO public.closure_mid VALUES (1, 1);
INSERT INTO public.closure_leaf VALUES (1, 1);`)
	require.NoError(t, err)
	require.Zero(t, seed.ExitCode, seed.Stderr)

	readHeader := func(raw string) (string, []string) {
		var header struct {
			Table           string   `json:"table"`
			CascadeChildren []string `json:"cascade_children"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &header))
		return header.Table, header.CascadeChildren
	}
	grand, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"closure_grand"}}))
	require.NoError(t, err)
	_, grandChildren := readHeader(grand.Stdout)
	assert.Equal(t, []string{"public.closure_leaf", "public.closure_mid"}, grandChildren, "closure is transitive and ordered")

	mid, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"closure_mid"}}))
	require.NoError(t, err)
	_, midChildren := readHeader(mid.Stdout)
	assert.Equal(t, []string{"public.closure_leaf"}, midChildren, "mid closure contains only the leaf")

	leaf, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"closure_leaf"}}))
	require.NoError(t, err)
	_, leafChildren := readHeader(leaf.Stdout)
	assert.Empty(t, leafChildren, "a leaf has no inbound cascade children")

	// Restoring the whole chain after a cascading delete must
	// bring every level back to baseline.
	rawGrandSet, err := json.Marshal([]string{leaf.Stdout, mid.Stdout, grand.Stdout})
	require.NoError(t, err)
	delGrand, err := runPsql(ctx, ch, conn, "DELETE FROM public.closure_grand WHERE id = 1")
	require.NoError(t, err)
	require.Zero(t, delGrand.ExitCode, delGrand.Stderr)
	grandRestored, err := New().Execute(ctx, "schema_restore", input(map[string]any{
		"snapshots": string(rawGrandSet), "allow_existing": true,
	}))
	require.NoError(t, err)
	assert.True(t, grandRestored.Changed)
	grandCheck, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM public.closure_grand),
		(SELECT count(*) FROM public.closure_mid),
		(SELECT count(*) FROM public.closure_leaf)`)
	require.NoError(t, err)
	assert.Equal(t, "1|1|1", strings.TrimSpace(grandCheck.Stdout), "multi-level cascade delete rolled back for the whole chain")

	// A self-referencing cascade FK is excluded from the table's
	// own closure, so the capture still succeeds.
	selfSeed, err := runPsql(ctx, ch, conn, `CREATE TABLE public.closure_self (
	id integer PRIMARY KEY,
	parent_id integer REFERENCES public.closure_self(id) ON DELETE CASCADE
);
INSERT INTO public.closure_self VALUES (1, NULL);`)
	require.NoError(t, err)
	require.Zero(t, selfSeed.ExitCode, selfSeed.Stderr)
	self, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"closure_self"}}))
	require.NoError(t, err)
	_, selfChildren := readHeader(self.Stdout)
	assert.Empty(t, selfChildren, "a self-referencing cascade FK is excluded from its own closure")

	// Mutual cascade references form a cycle; the closure lists
	// the other table once and terminates.
	cycleSeed, err := runPsql(ctx, ch, conn, `CREATE TABLE public.closure_a (id integer PRIMARY KEY);
CREATE TABLE public.closure_b (
	id integer PRIMARY KEY,
	a_id integer REFERENCES public.closure_a(id) ON DELETE CASCADE
);
ALTER TABLE public.closure_a ADD COLUMN b_id integer REFERENCES public.closure_b(id) ON DELETE CASCADE;`)
	require.NoError(t, err)
	require.Zero(t, cycleSeed.ExitCode, cycleSeed.Stderr)
	a, err := New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"closure_a"}}))
	require.NoError(t, err)
	_, aChildren := readHeader(a.Stdout)
	assert.Equal(t, []string{"public.closure_b"}, aChildren, "a cyclic reference is listed once and does not recurse forever")

	t.Log("REAL_PG_CASCADE_CLOSURE PASS: multi-level transitivity, multi-level restore, self-reference exclusion, cyclic de-duplication")
}

// TestRealPostgresDatabaseReplay proves the whole-database recovery path
// on a live server: one capture of every schema object in one database,
// DROP DATABASE as the failed change's only recoverable end state, and a
// restore that recreates the database and verifies a fresh dump.
func TestRealPostgresDatabaseReplay(t *testing.T) {
	if os.Getenv("LEVEE_PG_REPLAY") != "1" {
		t.Skip("run scripts/replay_pg_schema.py --suite pg-db for the isolated real-server proof")
	}
	port, err := strconv.Atoi(os.Getenv("LEVEE_PG_REPLAY_PORT"))
	require.NoError(t, err)
	key := os.Getenv("LEVEE_PG_REPLAY_KEY")
	knownHosts := os.Getenv("LEVEE_PG_REPLAY_KNOWN_HOSTS")
	require.NotEmpty(t, key)
	require.NotEmpty(t, knownHosts)

	ctx := context.Background()
	target := replayTarget{port: port, key: key}
	transport, err := sshchannel.NewChannel(target, &sshchannel.Config{
		StrictHostCheck: true,
		KnownHostsPath:  knownHosts,
		ConnectTimeout:  10 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, transport.Connect(ctx))
	t.Cleanup(func() { _ = transport.Close() })
	ch := &countingReplayChannel{Channel: transport}
	root := pgConn{Host: "127.0.0.1", Port: "5432", User: "postgres", Database: "postgres"}
	input := func(args map[string]any) executor.ModuleInput {
		return executor.ModuleInput{Args: args, Target: target, Channel: ch}
	}

	// The failed change's only recoverable end state: the whole database
	// is gone. Recovery needs one baseline over every object at once.
	created, err := runPsql(ctx, ch, root, "CREATE DATABASE levee_db_test")
	require.NoError(t, err)
	require.Zero(t, created.ExitCode, created.Stderr)
	dbConn := root
	dbConn.Database = "levee_db_test"
	seed, err := runPsql(ctx, ch, dbConn, `CREATE SCHEMA app;
	CREATE SEQUENCE app.order_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;
	CREATE TABLE app.orders (id integer DEFAULT nextval('app.order_seq'::regclass) NOT NULL, note text NOT NULL);
	ALTER SEQUENCE app.order_seq OWNED BY app.orders.id;
	ALTER TABLE ONLY app.orders ALTER COLUMN id SET DEFAULT nextval('app.order_seq'::regclass);
	ALTER TABLE ONLY app.orders ADD CONSTRAINT orders_pkey PRIMARY KEY (id);
	CREATE INDEX orders_note_idx ON app.orders USING btree (note);
	CREATE TABLE public.standalone (id integer PRIMARY KEY, payload jsonb);`)
	require.NoError(t, err)
	require.Zero(t, seed.ExitCode, seed.Stderr)

	capture, err := New().Execute(ctx, "schema_snapshot_db", input(map[string]any{
		"database": "levee_db_test",
	}))
	require.NoError(t, err)
	assert.False(t, capture.Changed, "capture is read-only")
	manifest := capture.Stdout
	assert.Contains(t, manifest, dbSnapshotFormat)
	t.Logf("captured %d bytes of whole-database evidence", len(manifest))

	dropped, err := runPsql(ctx, ch, root, "DROP DATABASE levee_db_test")
	require.NoError(t, err)
	require.Zero(t, dropped.ExitCode, dropped.Stderr)

	restored, err := New().Execute(ctx, "schema_restore_db", input(map[string]any{
		"database": "levee_db_test", "snapshot": manifest,
	}))
	require.NoError(t, err)
	assert.True(t, restored.Changed)

	check, err := runPsqlRead(ctx, ch, dbConn, `SELECT
		(SELECT count(*) FROM pg_class WHERE relnamespace = 'app'::regnamespace AND relkind IN ('r','S','i')),
		(SELECT count(*) FROM pg_constraint WHERE conrelid = 'app.orders'::regclass AND contype = 'p'),
		(SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relname = 'standalone')`)
	require.NoError(t, err)
	require.Zero(t, check.ExitCode, check.Stderr)
	assert.Equal(t, "4|1|1", strings.TrimSpace(check.Stdout), "sequence, table, PK index, secondary index; PK constraint; standalone table")

	_, err = New().Execute(ctx, "schema_restore_db", input(map[string]any{
		"database": "levee_db_test", "snapshot": manifest,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")

	// Even a correctly re-checksummed malicious payload must fail offline,
	// before another command reaches PostgreSQL. The DROP DATABASE is
	// smuggled inside the pg_dump restrict pair so the whole-database
	// AST whitelist — not the pair guard — is what must reject it.
	var tampered map[string]any
	require.NoError(t, json.Unmarshal([]byte(manifest), &tampered))
	dump := tampered["ddl"].(string)
	unrestrict := strings.Index(dump, "\\unrestrict")
	require.GreaterOrEqual(t, unrestrict, 0, "capture carries the restrict pair")
	dump = dump[:unrestrict] + "DROP DATABASE levee_db_test;\n" + dump[unrestrict:]
	tampered["ddl"] = dump
	sum := sha256.Sum256([]byte(tampered["ddl"].(string)))
	tampered["sha256"] = hex.EncodeToString(sum[:])
	rawTampered, err := json.Marshal(tampered)
	require.NoError(t, err)
	before := ch.execs
	_, err = New().Execute(ctx, "schema_restore_db", input(map[string]any{
		"database": "levee_db_test", "snapshot": string(rawTampered),
	}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported statement type")
	require.Equal(t, before, ch.execs, "tampered input must not reach the server")
	t.Log("REAL_PG_DB_REPLAY PASS: whole-database capture, DROP DATABASE, recreate, catalog checks, existing-database refusal, tamper refusal")
}

// TestRealPostgresHAReplay proves the whole-database recovery path
// survives a failover: capture on a primary streaming to a standby,
// destroy the database on the primary, stop the primary and promote
// the standby, then restore on the promoted node and verify a fresh
// dump. It also proves a restore cannot be mistaken for a success
// against a read-only standby.
func TestRealPostgresHAReplay(t *testing.T) {
	if os.Getenv("LEVEE_PG_REPLAY") != "1" {
		t.Skip("run scripts/replay_pg_schema.py --suite pg-ha for the isolated real-server proof")
	}
	port, err := strconv.Atoi(os.Getenv("LEVEE_PG_REPLAY_PORT"))
	require.NoError(t, err)
	key := os.Getenv("LEVEE_PG_REPLAY_KEY")
	knownHosts := os.Getenv("LEVEE_PG_REPLAY_KNOWN_HOSTS")
	require.NotEmpty(t, key)
	require.NotEmpty(t, knownHosts)

	ctx := context.Background()
	target := replayTarget{port: port, key: key}
	transport, err := sshchannel.NewChannel(target, &sshchannel.Config{
		StrictHostCheck: true,
		KnownHostsPath:  knownHosts,
		ConnectTimeout:  10 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, transport.Connect(ctx))
	t.Cleanup(func() { _ = transport.Close() })
	ch := &countingReplayChannel{Channel: transport}
	primary := pgConn{Host: "127.0.0.1", Port: "5432", User: "postgres", Database: "postgres"}
	standby := pgConn{Host: "127.0.0.1", Port: "5433", User: "postgres", Database: "postgres"}
	input := func(args map[string]any) executor.ModuleInput {
		return executor.ModuleInput{Args: args, Target: target, Channel: ch}
	}

	// The lab topology is live: the primary accepts writes, the
	// standby is in recovery.
	primaryState, err := runPsqlRead(ctx, ch, primary, "SELECT pg_is_in_recovery()")
	require.NoError(t, err)
	require.Zero(t, primaryState.ExitCode, primaryState.Stderr)
	assert.Equal(t, "f", strings.TrimSpace(primaryState.Stdout), "primary must not be in recovery")
	standbyState, err := runPsqlRead(ctx, ch, standby, "SELECT pg_is_in_recovery()")
	require.NoError(t, err)
	require.Zero(t, standbyState.ExitCode, standbyState.Stderr)
	assert.Equal(t, "t", strings.TrimSpace(standbyState.Stdout), "standby must be in recovery")

	created, err := runPsql(ctx, ch, primary, "CREATE DATABASE levee_ha_test")
	require.NoError(t, err)
	require.Zero(t, created.ExitCode, created.Stderr)
	dbConn := primary
	dbConn.Database = "levee_ha_test"
	seed, err := runPsql(ctx, ch, dbConn, `CREATE SCHEMA app;
	CREATE SEQUENCE app.order_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;
	CREATE TABLE app.orders (id integer DEFAULT nextval('app.order_seq'::regclass) NOT NULL, note text NOT NULL);
	ALTER SEQUENCE app.order_seq OWNED BY app.orders.id;
	ALTER TABLE ONLY app.orders ALTER COLUMN id SET DEFAULT nextval('app.order_seq'::regclass);
	ALTER TABLE ONLY app.orders ADD CONSTRAINT orders_pkey PRIMARY KEY (id);
	CREATE INDEX orders_note_idx ON app.orders USING btree (note);
	CREATE TABLE public.standalone (id integer PRIMARY KEY, payload jsonb);`)
	require.NoError(t, err)
	require.Zero(t, seed.ExitCode, seed.Stderr)

	capture, err := New().Execute(ctx, "schema_snapshot_db", input(map[string]any{
		"database": "levee_ha_test",
	}))
	require.NoError(t, err)
	assert.False(t, capture.Changed, "capture is read-only")
	manifest := capture.Stdout
	assert.Contains(t, manifest, dbSnapshotFormat)
	t.Logf("captured %d bytes of whole-database evidence", len(manifest))

	// The failed change's only recoverable end state: the database
	// is gone on the primary and the drop streams to the standby.
	dropped, err := runPsql(ctx, ch, primary, "DROP DATABASE levee_ha_test")
	require.NoError(t, err)
	require.Zero(t, dropped.ExitCode, dropped.Stderr)
	require.Eventually(t, func() bool {
		probe, err := runPsqlRead(ctx, ch, standby, "SELECT count(*) FROM pg_database WHERE datname = 'levee_ha_test'")
		return err == nil && probe.ExitCode == 0 && strings.TrimSpace(probe.Stdout) == "0"
	}, 30*time.Second, 500*time.Millisecond, "DROP DATABASE must stream to the standby")

	// A restore cannot run against a read-only standby: with the
	// database gone, the probe passes but CREATE DATABASE is
	// rejected before it can be mistaken for a success.
	_, err = New().Execute(ctx, "schema_restore_db", input(map[string]any{
		"database": "levee_ha_test", "snapshot": manifest, "port": "5433",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only")

	// Failover: the primary is stopped and the standby is promoted.
	stopped, err := ch.Exec(ctx, "pg_ctl -D /var/lib/postgresql/data -m fast -w stop")
	require.NoError(t, err)
	assert.Zero(t, stopped.ExitCode, stopped.Stderr)
	promoted, err := ch.Exec(ctx, "pg_ctl -D /var/lib/postgresql/standby -w promote")
	require.NoError(t, err)
	assert.Zero(t, promoted.ExitCode, promoted.Stderr)
	require.Eventually(t, func() bool {
		state, err := runPsqlRead(ctx, ch, standby, "SELECT pg_is_in_recovery()")
		return err == nil && state.ExitCode == 0 && strings.TrimSpace(state.Stdout) == "f"
	}, 30*time.Second, 500*time.Millisecond, "promoted standby must accept writes")

	// Restore on the promoted node and verify a fresh dump.
	restored, err := New().Execute(ctx, "schema_restore_db", input(map[string]any{
		"database": "levee_ha_test", "snapshot": manifest, "port": "5433",
	}))
	require.NoError(t, err)
	assert.True(t, restored.Changed)

	restoredConn := standby
	restoredConn.Database = "levee_ha_test"
	check, err := runPsqlRead(ctx, ch, restoredConn, `SELECT
		(SELECT count(*) FROM pg_class WHERE relnamespace = 'app'::regnamespace AND relkind IN ('r','S','i')),
		(SELECT count(*) FROM pg_constraint WHERE conrelid = 'app.orders'::regclass AND contype = 'p'),
		(SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relname = 'standalone')`)
	require.NoError(t, err)
	require.Zero(t, check.ExitCode, check.Stderr)
	assert.Equal(t, "4|1|1", strings.TrimSpace(check.Stdout), "sequence, table, PK index, secondary index; PK constraint; standalone table")

	_, err = New().Execute(ctx, "schema_restore_db", input(map[string]any{
		"database": "levee_ha_test", "snapshot": manifest, "port": "5433",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
	t.Log("REAL_PG_HA_REPLAY PASS: primary+standby capture, read-only standby refusal, DROP DATABASE streamed, failover promote, restore on promoted node, catalog checks, existing-database refusal")
}

// TestRealPostgresFullDbReplay proves the whole-database full-DML
// baseline on a live server: a table with a user trigger — which
// the per-table full snapshot refuses — is captured together with
// every other ordinary table, a DML change fires the trigger into
// an audit table, and the whole-database restore returns every
// table, including the trigger-written audit table, to baseline
// with user triggers suppressed for the restore transaction.
func TestRealPostgresFullDbReplay(t *testing.T) {
	if os.Getenv("LEVEE_PG_REPLAY") != "1" {
		t.Skip("run scripts/replay_pg_schema.py --suite pg-fulldb for the isolated real-server proof")
	}
	port, err := strconv.Atoi(os.Getenv("LEVEE_PG_REPLAY_PORT"))
	require.NoError(t, err)
	key := os.Getenv("LEVEE_PG_REPLAY_KEY")
	knownHosts := os.Getenv("LEVEE_PG_REPLAY_KNOWN_HOSTS")
	require.NotEmpty(t, key)
	require.NotEmpty(t, knownHosts)

	ctx := context.Background()
	target := replayTarget{port: port, key: key}
	transport, err := sshchannel.NewChannel(target, &sshchannel.Config{
		StrictHostCheck: true,
		KnownHostsPath:  knownHosts,
		ConnectTimeout:  10 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, transport.Connect(ctx))
	t.Cleanup(func() { _ = transport.Close() })
	ch := &countingReplayChannel{Channel: transport}
	conn := pgConn{Host: "127.0.0.1", Port: "5432", User: "postgres", Database: "postgres"}
	input := func(args map[string]any) executor.ModuleInput {
		args["database"] = "postgres"
		return executor.ModuleInput{Args: args, Target: target, Channel: ch}
	}

	// A partitioned table must refuse the whole-database capture:
	// partition trees are owned by the per-table partition manifest.
	seedPart, err := runPsql(ctx, ch, conn, `CREATE TABLE public.fulldb_part (id integer, at timestamp without time zone) PARTITION BY RANGE (at);
	CREATE TABLE public.fulldb_part_2026 PARTITION OF public.fulldb_part FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');`)
	require.NoError(t, err)
	require.Zero(t, seedPart.ExitCode, seedPart.Stderr)
	_, err = New().Execute(ctx, "schema_snapshot_full_db", input(map[string]any{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "partitioned table")
	dropPart, err := runPsql(ctx, ch, conn, "DROP TABLE public.fulldb_part")
	require.NoError(t, err)
	require.Zero(t, dropPart.ExitCode, dropPart.Stderr)

	seed, err := runPsql(ctx, ch, conn, `CREATE TABLE public.fulldb_main (id integer PRIMARY KEY, note text);
	CREATE TABLE public.fulldb_audit (id integer, action text);
	CREATE TABLE public.fulldb_other (id integer PRIMARY KEY, note text);
	CREATE FUNCTION public.fulldb_main_audit() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN INSERT INTO public.fulldb_audit VALUES (NEW.id, 'insert'); RETURN NEW; END;
	$$;
	CREATE TRIGGER fulldb_main_write AFTER INSERT ON public.fulldb_main
	FOR EACH ROW EXECUTE FUNCTION public.fulldb_main_audit();
	INSERT INTO public.fulldb_main VALUES (1, 'one'), (2, 'two');
	INSERT INTO public.fulldb_other VALUES (1, 'other');`)
	require.NoError(t, err)
	require.Zero(t, seed.ExitCode, seed.Stderr)

	// The per-table full snapshot still refuses the trigger table.
	_, err = New().Execute(ctx, "schema_snapshot_full", input(map[string]any{"tables": []any{"public.fulldb_main"}}))
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "trig")

	// The whole-database capture succeeds despite the trigger, and
	// carries every ordinary table in one wrapped manifest.
	capture, err := New().Execute(ctx, "schema_snapshot_full_db", input(map[string]any{}))
	require.NoError(t, err)
	assert.False(t, capture.Changed, "capture is read-only")
	manifest := capture.Stdout
	assert.Contains(t, manifest, fullDbSnapshotFormat)
	var header struct {
		Format   string   `json:"format"`
		Database string   `json:"database"`
		Tables   []string `json:"tables"`
	}
	require.NoError(t, json.Unmarshal([]byte(manifest), &header))
	assert.Equal(t, "postgres", header.Database)
	assert.Len(t, header.Tables, 3, "main + audit + other")
	for _, tableManifest := range header.Tables {
		assert.Contains(t, tableManifest, fullSnapshotFormat)
	}
	t.Logf("captured %d bytes of whole-database full evidence", len(manifest))

	// A DML change that fires the trigger into the audit table.
	mutate, err := runPsql(ctx, ch, conn, `INSERT INTO public.fulldb_main VALUES (3, 'three');
	UPDATE public.fulldb_other SET note = 'changed' WHERE id = 1;`)
	require.NoError(t, err)
	require.Zero(t, mutate.ExitCode, mutate.Stderr)
	fired, err := runPsqlRead(ctx, ch, conn, "SELECT count(*) FROM public.fulldb_audit")
	require.NoError(t, err)
	require.Zero(t, fired.ExitCode, fired.Stderr)
	assert.Equal(t, "3", strings.TrimSpace(fired.Stdout), "the AFTER INSERT trigger fired for rows 1, 2 and 3")

	// Restore returns every table, including the trigger-written
	// audit table, to baseline with user triggers suppressed.
	restored, err := New().Execute(ctx, "schema_restore", input(map[string]any{
		"snapshot": manifest, "allow_existing": true,
	}))
	require.NoError(t, err)
	assert.True(t, restored.Changed)
	check, err := runPsqlRead(ctx, ch, conn, `SELECT
		(SELECT count(*) FROM public.fulldb_main),
		(SELECT count(*) FROM public.fulldb_audit),
		(SELECT note FROM public.fulldb_other WHERE id = 1)`)
	require.NoError(t, err)
	require.Zero(t, check.ExitCode, check.Stderr)
	assert.Equal(t, "2|2|other", strings.TrimSpace(check.Stdout), "rows rolled back, the trigger-written audit row from the mutation removed, other table restored")

	// A table created after capture is outside the baseline, so the
	// coverage guard must refuse rather than silently skip it.
	late, err := runPsql(ctx, ch, conn, "CREATE TABLE public.fulldb_late (id integer PRIMARY KEY)")
	require.NoError(t, err)
	require.Zero(t, late.ExitCode, late.Stderr)
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{
		"snapshot": manifest, "allow_existing": true,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside the snapshot set")
	dropLate, err := runPsql(ctx, ch, conn, "DROP TABLE public.fulldb_late")
	require.NoError(t, err)
	require.Zero(t, dropLate.ExitCode, dropLate.Stderr)

	// A re-checksummed malicious payload must fail offline before
	// any command reaches PostgreSQL.
	var tampered map[string]any
	require.NoError(t, json.Unmarshal([]byte(manifest), &tampered))
	tables := tampered["tables"].([]any)
	first := tables[0].(string)
	var firstManifest map[string]any
	require.NoError(t, json.Unmarshal([]byte(first), &firstManifest))
	firstManifest["ddl"] = firstManifest["ddl"].(string) + "\nDROP TABLE public.fulldb_main;\n"
	sum := sha256.Sum256([]byte(firstManifest["ddl"].(string) + "\n" + firstManifest["rows"].(string)))
	firstManifest["sha256"] = hex.EncodeToString(sum[:])
	firstJSON, err := json.Marshal(firstManifest)
	require.NoError(t, err)
	tables[0] = string(firstJSON)
	tampered["tables"] = tables
	tamperedSum := sha256.Sum256([]byte(strings.Join(toStrings(tables), "\n")))
	tampered["sha256"] = hex.EncodeToString(tamperedSum[:])
	rawTampered, err := json.Marshal(tampered)
	require.NoError(t, err)
	before := ch.execs
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{
		"snapshot": string(rawTampered), "allow_existing": true,
	}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "outside the pg_dump restrict pair")
	after := ch.execs
	assert.Equal(t, before+1, after, "only the read-only database resolution may run")
	t.Log("REAL_PG_FULLDB_REPLAY PASS: trigger-bearing table captured, whole-DB restore rolls back rows and trigger-written audit rows, coverage refusal for a post-capture table, tamper refusal")
}

func toStrings(any []any) []string {
	out := make([]string, 0, len(any))
	for _, v := range any {
		out = append(out, v.(string))
	}
	return out
}
