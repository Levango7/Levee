package wiring

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/rollback"
)

const pgRestoreFixtureDDL = `SET statement_timeout = 0;
SELECT pg_catalog.set_config('search_path', '', false);
CREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;
CREATE TABLE public.users (id integer DEFAULT nextval('public.users_id_seq'::regclass) NOT NULL, email text NOT NULL);
ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;
ALTER TABLE ONLY public.users ALTER COLUMN id SET DEFAULT nextval('public.users_id_seq'::regclass);
ALTER TABLE ONLY public.users ADD CONSTRAINT users_pkey PRIMARY KEY (id);
CREATE INDEX users_email_idx ON public.users USING btree (email);
`

type pgSchemaFake struct {
	mu              sync.Mutex
	exists          bool
	ddl             string
	execs           []string
	commands        []string
	tables          map[string]*pgSchemaTable
	closureChildren map[string][]string
}

type pgSchemaTable struct {
	ddl      string
	rows     string
	baseline string
	exists   bool
}

type pgSchemaChannel struct{ fake *pgSchemaFake }

func (c *pgSchemaChannel) Connect(context.Context) error                   { return nil }
func (c *pgSchemaChannel) Close() error                                    { return nil }
func (c *pgSchemaChannel) IsConnected() bool                               { return true }
func (c *pgSchemaChannel) Upload(context.Context, string, io.Reader) error { return nil }
func (c *pgSchemaChannel) Download(context.Context, string) (io.Reader, error) {
	return nil, fmt.Errorf("not implemented")
}

func (c *pgSchemaChannel) Exec(_ context.Context, cmd string) (*channel.ExecResult, error) {
	c.fake.mu.Lock()
	defer c.fake.mu.Unlock()
	c.fake.commands = append(c.fake.commands, cmd)
	if c.fake.tables != nil {
		return c.fake.execSet(cmd)
	}
	if strings.Contains(cmd, "pg_dump ") {
		c.fake.execs = append(c.fake.execs, "PG_DUMP")
		if !c.fake.exists {
			return &channel.ExecResult{ExitCode: 1, Stderr: "relation does not exist"}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(c.fake.ddl))}, nil
	}
	lines := strings.Split(cmd, "\n")
	if len(lines) != 3 {
		return &channel.ExecResult{ExitCode: 127, Stderr: "unexpected command"}, nil
	}
	raw, err := base64.StdEncoding.DecodeString(lines[1])
	if err != nil {
		return nil, err
	}
	sql := string(raw)
	c.fake.execs = append(c.fake.execs, sql)
	switch {
	case strings.Contains(sql, "n.nspname || '.' || c.relname"):
		if !c.fake.exists {
			return &channel.ExecResult{ExitCode: 0, Stdout: "\n"}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: "public.users|r\n"}, nil
	case strings.HasPrefix(sql, "SELECT to_regclass") && strings.HasSuffix(sql, "IS NULL"):
		if c.fake.exists {
			return &channel.ExecResult{ExitCode: 0, Stdout: "f\n"}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: "t\n"}, nil
	case strings.HasPrefix(sql, "SELECT to_regclass") && strings.HasSuffix(sql, "IS NOT NULL"):
		if c.fake.exists {
			return &channel.ExecResult{ExitCode: 0, Stdout: "t\n"}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: "f\n"}, nil
	case strings.HasPrefix(sql, "SET statement_timeout"):
		c.fake.exists = true
		return &channel.ExecResult{ExitCode: 0}, nil
	default:
		return &channel.ExecResult{ExitCode: 127, Stderr: "unexpected SQL: " + sql}, nil
	}
}

func (f *pgSchemaFake) execSet(cmd string) (*channel.ExecResult, error) {
	if strings.Contains(cmd, "pg_dump ") {
		table := relationFromCommand(cmd)
		row := f.tables[table]
		f.execs = append(f.execs, "PG_DUMP:"+table)
		if row == nil || !row.exists {
			return &channel.ExecResult{ExitCode: 1, Stderr: "relation does not exist"}, nil
		}
		if strings.Contains(cmd, "--data-only") {
			return &channel.ExecResult{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(row.rows))}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: base64.StdEncoding.EncodeToString([]byte(row.ddl))}, nil
	}
	lines := strings.Split(cmd, "\n")
	if len(lines) != 3 {
		return &channel.ExecResult{ExitCode: 127, Stderr: "unexpected command"}, nil
	}
	raw, err := base64.StdEncoding.DecodeString(lines[1])
	if err != nil {
		return nil, err
	}
	sql := string(raw)
	f.execs = append(f.execs, sql)
	switch {
	case strings.HasPrefix(sql, "WITH RECURSIVE closure"):
		table := relationFromCommand(sql)
		var closure strings.Builder
		for _, child := range f.closureChildren[table] {
			closure.WriteString(child + "|r|0\n")
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: closure.String()}, nil
	case strings.Contains(sql, "n.nspname || '.' || c.relname"):
		table := relationFromCommand(sql)
		if row := f.tables[table]; row != nil && row.exists {
			return &channel.ExecResult{ExitCode: 0, Stdout: table + "|r\n"}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: "\n"}, nil
	case strings.HasPrefix(sql, "SELECT to_regclass") && strings.HasSuffix(sql, "IS NOT NULL"):
		table := relationFromCommand(sql)
		if row := f.tables[table]; row != nil && row.exists {
			return &channel.ExecResult{ExitCode: 0, Stdout: "t\n"}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: "f\n"}, nil
	case strings.HasPrefix(sql, "SELECT to_regclass") && strings.HasSuffix(sql, "IS NULL"):
		table := relationFromCommand(sql)
		if row := f.tables[table]; row != nil && row.exists {
			return &channel.ExecResult{ExitCode: 0, Stdout: "f\n"}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: "t\n"}, nil
	case strings.HasPrefix(sql, "SELECT COALESCE(to_regclass"):
		wantPipes := strings.Count(sql, "to_regclass(") - 1
		for _, row := range f.tables {
			if row.exists {
				return &channel.ExecResult{ExitCode: 0, Stdout: "existing\n"}, nil
			}
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: strings.Repeat("|", wantPipes) + "\n"}, nil
	case strings.HasPrefix(sql, "SELECT t.tgname"):
		return &channel.ExecResult{ExitCode: 0}, nil
	case strings.HasPrefix(sql, "SET statement_timeout"):
		for _, row := range f.tables {
			row.exists = true
		}
		return &channel.ExecResult{ExitCode: 0}, nil
	case strings.HasPrefix(sql, "BEGIN;"):
		if strings.Contains(sql, "DELETE FROM") {
			// Row restore: the schema is already back at its
			// baseline, so only rows are reloaded.
			for _, row := range f.tables {
				row.exists = true
			}
			return &channel.ExecResult{ExitCode: 0}, nil
		}
		// Schema undo apply: revert each table's DDL to its
		// captured baseline, modelling what the reverse DDL does
		// on a real target so the subsequent full-row restore's
		// baseline guard sees the pre-change schema.
		for _, row := range f.tables {
			if row.baseline != "" {
				row.ddl = row.baseline
			}
			row.exists = true
		}
		return &channel.ExecResult{ExitCode: 0}, nil
	default:
		return &channel.ExecResult{ExitCode: 127, Stderr: "unexpected SQL: " + sql}, nil
	}
}

func relationFromCommand(cmd string) string {
	const marker = `"public"."`
	if start := strings.Index(cmd, marker); start >= 0 {
		rest := cmd[start+len(marker):]
		if end := strings.Index(rest, `"`); end >= 0 {
			return "public." + rest[:end]
		}
	}
	const plain = "to_regclass('"
	if start := strings.Index(cmd, plain); start >= 0 {
		rest := cmd[start+len(plain):]
		if end := strings.Index(rest, "'"); end >= 0 {
			return "public." + strings.Trim(rest[:end], `"`)
		}
	}
	return ""
}

type pgSchemaFactory struct{ fake *pgSchemaFake }

func (f pgSchemaFactory) Create(channel.Target) (channel.Channel, error) {
	return &pgSchemaChannel{fake: f.fake}, nil
}

func newPGSchemaSnapshotter(t *testing.T, fake *pgSchemaFake) *remoteSnapshotter {
	t.Helper()
	reg := channel.NewChannelRegistry()
	reg.Register("local", pgSchemaFactory{fake: fake})
	dir := t.TempDir()
	e, store := newLoopEngine(t, &loopRecorder{}, WithChannelRegistry(reg), WithSnapshotDir(dir))
	seedLocalTargets(t, store, "web1")
	rx, err := newRunExec(context.Background(), e, nil)
	require.NoError(t, err)
	t.Cleanup(rx.close)
	snapshotStore, err := rollback.NewFileSnapshotStore(dir)
	require.NoError(t, err)
	mgr, err := rollback.NewSnapshotManager(snapshotStore)
	require.NoError(t, err)
	return newRemoteSnapshotter(rx, mgr, "chg-pg-schema")
}

func pgSchemaStep(sql string) plan.PlanStep {
	step := schemaStep(sql)
	step.Module = "pg"
	return step
}

func TestPGSnapshotterSchemaRestoreAfterDrop(t *testing.T) {
	fake := &pgSchemaFake{exists: true, ddl: pgRestoreFixtureDDL}
	s := newPGSchemaSnapshotter(t, fake)
	step := pgSchemaStep("DROP TABLE users")
	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))

	snaps, err := s.mgr.Store().List(context.Background(), "chg-pg-schema", "web1")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	payloads, err := rollback.ReadSnapshotPayloads(snaps[0].Path)
	require.NoError(t, err)
	assert.Contains(t, payloads[pgSchemaPayloadPrefix+"public.users"], schemaSnapshotFormatForTest)

	fake.exists = false
	require.NoError(t, s.RestoreForStep(context.Background(), "run-rollback", "web1", step))
	assert.True(t, fake.exists)
	assert.Equal(t, 2, countExactSQL(&schemaFake{execs: fake.execs}, "PG_DUMP"), "capture + verification")
	assert.Equal(t, 1, countSQL(&schemaFake{execs: fake.execs}, "SET statement_timeout"), "exactly one recovery script")
}

const schemaSnapshotFormatForTest = "levee.pg.schema/v1"

const pgMixedBeforeDDL = "CREATE TABLE public.users (id integer PRIMARY KEY, email text NOT NULL);\n"

const pgMixedAfterDDL = "CREATE TABLE public.users (id integer PRIMARY KEY, email text NOT NULL, age integer);\n"

const pgMixedFixtureRows = "INSERT INTO public.users (id, email) VALUES (1, 'a@b.c');\n"

func TestPGSnapshotterSchemaRestoreRefusesExistingTable(t *testing.T) {
	fake := &pgSchemaFake{exists: true, ddl: pgRestoreFixtureDDL}
	s := newPGSchemaSnapshotter(t, fake)
	step := pgSchemaStep("DROP TABLE users")
	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))

	err := s.RestoreForStep(context.Background(), "run-rollback", "web1", step)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no post-apply snapshot")
	assert.Equal(t, 0, countSQL(&schemaFake{execs: fake.execs}, "SET statement_timeout"), "no recovery overwrite")
}

func TestPGSnapshotterCapturesBothPayloadsForMixedDDLAndDML(t *testing.T) {
	// A single step that both alters the schema and changes rows
	// must capture a schema payload (for the in-place undo) and a
	// full payload (for the row baseline) for the same table,
	// instead of refusing the whole step.
	fake := &pgSchemaFake{tables: map[string]*pgSchemaTable{
		"public.users": {ddl: pgRestoreFixtureDDL, rows: pgMixedFixtureRows, exists: true},
	}}
	s := newPGSchemaSnapshotter(t, fake)
	step := pgSchemaStep("ALTER TABLE users ADD COLUMN age integer; INSERT INTO users (id, email) VALUES (1, 'a@b.c')")

	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))

	snaps, err := s.mgr.Store().List(context.Background(), "chg-pg-schema", "web1")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	payloads, err := rollback.ReadSnapshotPayloads(snaps[0].Path)
	require.NoError(t, err)
	assert.Contains(t, payloads[pgSchemaPayloadPrefix+"public.users"], schemaSnapshotFormatForTest)
	assert.Contains(t, payloads[pgFullPayloadPrefix+"public.users"], "levee.pg.full/v1")
}

func TestPGSnapshotterRestoresCrossTableSetInOneTransaction(t *testing.T) {
	parentDDL := "CREATE TABLE public.parent (id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY, child_id integer);\n" +
		"ALTER TABLE ONLY public.parent ADD CONSTRAINT parent_child_fk FOREIGN KEY (child_id) REFERENCES public.child(id);\n"
	childDDL := "CREATE TABLE public.child (id integer PRIMARY KEY, parent_id integer);\n" +
		"ALTER TABLE ONLY public.child ADD CONSTRAINT child_parent_fk FOREIGN KEY (parent_id) REFERENCES public.parent(id);\n"
	fake := &pgSchemaFake{tables: map[string]*pgSchemaTable{
		"public.parent": {ddl: parentDDL, exists: true},
		"public.child":  {ddl: childDDL, exists: true},
	}}
	s := newPGSchemaSnapshotter(t, fake)
	step := pgSchemaStep("DROP TABLE parent; DROP TABLE child")
	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))
	for _, row := range fake.tables {
		row.exists = false
	}
	require.NoError(t, s.RestoreForStep(context.Background(), "run-rollback", "web1", step))
	for name, row := range fake.tables {
		assert.True(t, row.exists, "%s must be restored", name)
	}
	var script string
	for _, sql := range fake.execs {
		if strings.HasPrefix(sql, "BEGIN;") {
			script = sql
			break
		}
	}
	require.NotEmpty(t, script, "multiple PG payloads must use one transaction")
	assert.Less(t, strings.LastIndex(script, "CREATE TABLE"), strings.Index(script, "ADD CONSTRAINT"))
	assert.Contains(t, script, "COMMIT;")
}

func TestPGSnapshotterSchemaUndoInPlace(t *testing.T) {
	// The change altered the table in place (name dropped, age
	// added, indexes swapped). The table still exists, so rollback
	// must revert it with the generated undo instead of refusing.
	before := "SET default_table_access_method = heap;\n\nCREATE TABLE public.users (\n    id integer NOT NULL,\n    name text\n);\n\nCREATE INDEX idx_users_name ON public.users USING btree (name);\n"
	after := "SET default_table_access_method = heap;\n\nCREATE TABLE public.users (\n    id integer NOT NULL,\n    age integer\n);\n\nCREATE INDEX idx_users_age ON public.users USING btree (age);\n"
	fake := &pgSchemaFake{tables: map[string]*pgSchemaTable{
		"public.users": {ddl: before, exists: true},
	}}
	s := newPGSchemaSnapshotter(t, fake)
	step := pgSchemaStep("ALTER TABLE users DROP COLUMN name, ADD COLUMN age integer")
	step.Args["host"] = "db"
	step.Args["port"] = "5544"
	step.Args["database"] = "demo"
	step.Args["user"] = "levee"

	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))
	fake.tables["public.users"].ddl = after
	require.NoError(t, s.CaptureAfterForStep(context.Background(), "run-apply", "web1", step))

	// The other target's newer after-state must never become this target's
	// undo basis, even though the change and step names are identical.
	addSchemaInventoryTarget(s.rx, "web2")
	time.Sleep(10 * time.Millisecond)
	fake.tables["public.users"].ddl = strings.ReplaceAll(after, "age", "wrong_target_column")
	require.NoError(t, s.CaptureAfterForStep(context.Background(), "run-apply", "web2", step))
	fake.tables["public.users"].ddl = after

	require.NoError(t, s.RestoreForStep(context.Background(), "run-rollback", "web1", step))

	// The generated undo drops the added column and index and
	// re-adds the dropped ones, applied as one transaction.
	var script string
	for _, sql := range fake.execs {
		if strings.HasPrefix(sql, "BEGIN;") {
			script = sql
			break
		}
	}
	require.NotEmpty(t, script, "a present table is reverted in place")
	assert.Contains(t, script, "ALTER TABLE public.users DROP COLUMN age;")
	assert.Contains(t, script, "ALTER TABLE public.users ADD COLUMN name text;")
	assert.Contains(t, script, "DROP INDEX idx_users_age;")
	assert.Contains(t, script, "CREATE INDEX idx_users_name ON public.users USING btree (name);")
	assert.Contains(t, script, "COMMIT;")
	assert.NotContains(t, script, "CREATE TABLE", "a present table is reverted in place, not rebuilt")
	require.NotEmpty(t, fake.commands)
	for _, cmd := range fake.commands {
		assert.Contains(t, cmd, "-h db -p 5544 -U levee",
			"capture, existence probe and undo must all use the plan's database connection")
		assert.Contains(t, cmd, " -d demo")
	}
}

func TestPGSnapshotterRestoresMissingTableWholeInsteadOfUndo(t *testing.T) {
	// The table was dropped: there is no in-place undo, so the
	// rollback rebuilds it whole from the before snapshot.
	fake := &pgSchemaFake{tables: map[string]*pgSchemaTable{
		"public.users": {ddl: pgRestoreFixtureDDL, exists: true},
	}}
	s := newPGSchemaSnapshotter(t, fake)
	step := pgSchemaStep("DROP TABLE users")
	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))

	fake.tables["public.users"].exists = false
	require.NoError(t, s.RestoreForStep(context.Background(), "run-rollback", "web1", step))
	assert.True(t, fake.tables["public.users"].exists)
	var script string
	for _, sql := range fake.execs {
		if strings.HasPrefix(sql, "SET statement_timeout") {
			script = sql
			break
		}
	}
	require.NotEmpty(t, script, "a missing table is rebuilt whole")
	assert.Contains(t, script, "CREATE TABLE public.users")
}

func TestPGSnapshotterCapturesAndRestoresRowsForDML(t *testing.T) {
	ddl := "CREATE SEQUENCE public.rows_full_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.rows_full (id serial PRIMARY KEY, name text NOT NULL);\n" +
		"ALTER SEQUENCE public.rows_full_id_seq OWNED BY public.rows_full.id;\n"
	rows := "INSERT INTO public.rows_full (id, name) VALUES (1, 'alice');\n" +
		"SELECT pg_catalog.setval('public.rows_full_id_seq', 1, true);\n"
	fake := &pgSchemaFake{tables: map[string]*pgSchemaTable{
		"public.rows_full": {ddl: ddl, rows: rows, exists: true},
	}}
	s := newPGSchemaSnapshotter(t, fake)
	step := pgSchemaStep("UPDATE rows_full SET name = 'changed' WHERE id = 1")
	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))

	snaps, err := s.mgr.Store().List(context.Background(), "chg-pg-schema", "web1")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	payloads, err := rollback.ReadSnapshotPayloads(snaps[0].Path)
	require.NoError(t, err)
	assert.Contains(t, payloads[pgFullPayloadPrefix+"public.rows_full"], "levee.pg.full/v1")
	require.NoError(t, s.RestoreForStep(context.Background(), "run-rollback", "web1", step))

	var script string
	for _, sql := range fake.execs {
		if strings.HasPrefix(sql, "BEGIN;") {
			script = sql
			break
		}
	}
	require.NotEmpty(t, script)
	assert.Contains(t, script, "DELETE FROM \"public\".\"rows_full\"")
	assert.Contains(t, script, "INSERT INTO public.rows_full")
	assert.Contains(t, script, "setval('public.rows_full_id_seq', 1, true)")
	assert.NotContains(t, script, "CREATE TABLE")
	assert.True(t, fake.tables["public.rows_full"].exists)
}

func TestPGSnapshotterCapturesCascadeClosure(t *testing.T) {
	// A parent table referenced by an inbound CASCADE foreign key
	// must capture its transitive closure with it, so a rollback
	// can rebuild the parent without cascading into rows the
	// snapshot never captured.
	parentDDL := "CREATE TABLE public.parent (id integer PRIMARY KEY);\n"
	parentRows := "INSERT INTO public.parent (id) VALUES (1);\n"
	childDDL := "CREATE TABLE public.child (id integer PRIMARY KEY, parent_id integer);\n" +
		"ALTER TABLE ONLY public.child ADD CONSTRAINT child_parent_fk FOREIGN KEY (parent_id) REFERENCES public.parent(id) ON DELETE CASCADE;\n"
	childRows := "INSERT INTO public.child (id, parent_id) VALUES (1, 1);\n"
	fake := &pgSchemaFake{tables: map[string]*pgSchemaTable{
		"public.parent": {ddl: parentDDL, rows: parentRows, exists: true},
		"public.child":  {ddl: childDDL, rows: childRows, exists: true},
	}, closureChildren: map[string][]string{"public.parent": {"public.child"}}}
	s := newPGSchemaSnapshotter(t, fake)
	step := pgSchemaStep("UPDATE parent SET id = 2 WHERE id = 1")
	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))

	snaps, err := s.mgr.Store().List(context.Background(), "chg-pg-schema", "web1")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	payloads, err := rollback.ReadSnapshotPayloads(snaps[0].Path)
	require.NoError(t, err)
	assert.Contains(t, payloads[pgFullPayloadPrefix+"public.parent"], "levee.pg.full/v1")
	assert.Contains(t, payloads[pgFullPayloadPrefix+"public.child"], "levee.pg.full/v1")
	assert.Contains(t, payloads[pgFullPayloadPrefix+"public.parent"], `"cascade_children":["public.child"]`)

	require.NoError(t, s.RestoreForStep(context.Background(), "run-rollback", "web1", step))
	assert.True(t, fake.tables["public.parent"].exists)
	assert.True(t, fake.tables["public.child"].exists)
}

func TestPGSnapshotterRestoresMixedDDLAndDML(t *testing.T) {
	// A mixed DDL+DML step (ALTER + INSERT) captures both a
	// schema payload and a full payload for the same table.
	// Rollback must revert the schema in place FIRST and only
	// then restore the row baseline, because the full-row
	// restore guard requires the current schema to equal the
	// baseline.
	fake := &pgSchemaFake{tables: map[string]*pgSchemaTable{
		"public.users": {ddl: pgMixedBeforeDDL, rows: pgMixedFixtureRows, baseline: pgMixedBeforeDDL, exists: true},
	}}
	s := newPGSchemaSnapshotter(t, fake)
	step := pgSchemaStep("ALTER TABLE users ADD COLUMN age integer; INSERT INTO users (id, email) VALUES (1, 'a@b.c')")

	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))
	snaps, err := s.mgr.Store().List(context.Background(), "chg-pg-schema", "web1")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	payloads, err := rollback.ReadSnapshotPayloads(snaps[0].Path)
	require.NoError(t, err)
	assert.Contains(t, payloads[pgSchemaPayloadPrefix+"public.users"], schemaSnapshotFormatForTest)
	assert.Contains(t, payloads[pgFullPayloadPrefix+"public.users"], "levee.pg.full/v1")

	// The change applied: the table now carries the new column.
	fake.tables["public.users"].ddl = pgMixedAfterDDL
	require.NoError(t, s.CaptureAfterForStep(context.Background(), "run-apply", "web1", step))

	require.NoError(t, s.RestoreForStep(context.Background(), "run-rollback", "web1", step))
	assert.True(t, fake.tables["public.users"].exists)

	// The schema undo (DROP COLUMN age) must run before the
	// row restore (DELETE + INSERT).
	undoIdx, rowIdx := -1, -1
	for i, sql := range fake.execs {
		if strings.Contains(sql, "ALTER TABLE public.users DROP COLUMN age;") && undoIdx < 0 {
			undoIdx = i
		}
		if strings.HasPrefix(sql, "BEGIN;") && strings.Contains(sql, "DELETE FROM") && rowIdx < 0 {
			rowIdx = i
		}
	}
	require.GreaterOrEqual(t, undoIdx, 0, "the schema change must be reverted in place")
	require.GreaterOrEqual(t, rowIdx, 0, "the row baseline must be restored")
	assert.Less(t, undoIdx, rowIdx, "schema must be reverted before rows are restored")
}
