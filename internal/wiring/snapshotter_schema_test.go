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
	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/rollback"
)

// schemaFake is a tiny MySQL target: it knows whether users exists, returns
// canonical SHOW CREATE output, and records the CREATE that restores it.
type schemaFake struct {
	mu       sync.Mutex
	exists   bool
	ddl      string
	execs    []string
	commands []string
}

type schemaChannel struct{ fake *schemaFake }

func (c *schemaChannel) Connect(context.Context) error                   { return nil }
func (c *schemaChannel) Close() error                                    { return nil }
func (c *schemaChannel) IsConnected() bool                               { return true }
func (c *schemaChannel) Upload(context.Context, string, io.Reader) error { return nil }
func (c *schemaChannel) Download(context.Context, string) (io.Reader, error) {
	return nil, fmt.Errorf("not implemented")
}

func (c *schemaChannel) Exec(_ context.Context, cmd string) (*channel.ExecResult, error) {
	c.fake.mu.Lock()
	defer c.fake.mu.Unlock()
	c.fake.commands = append(c.fake.commands, cmd)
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
	case strings.Contains(sql, "SHOW CREATE TABLE"):
		if !c.fake.exists {
			return &channel.ExecResult{ExitCode: 1, Stderr: "relation does not exist"}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: "users\t" + c.fake.ddl}, nil
	case strings.HasPrefix(sql, "SELECT COUNT(*) FROM information_schema.tables"):
		if c.fake.exists {
			return &channel.ExecResult{ExitCode: 0, Stdout: "1"}, nil
		}
		return &channel.ExecResult{ExitCode: 0, Stdout: "0"}, nil
	case strings.HasPrefix(sql, "CREATE TABLE"):
		c.fake.exists = true
		return &channel.ExecResult{ExitCode: 0}, nil
	case strings.HasPrefix(sql, "ALTER TABLE"):
		// The undo path applies generated ALTERs; record them.
		return &channel.ExecResult{ExitCode: 0}, nil
	default:
		return &channel.ExecResult{ExitCode: 127, Stderr: "unexpected SQL: " + sql}, nil
	}
}

type schemaFactory struct{ fake *schemaFake }

func (f schemaFactory) Create(channel.Target) (channel.Channel, error) {
	return &schemaChannel{fake: f.fake}, nil
}

func newSchemaSnapshotter(t *testing.T, fake *schemaFake) *remoteSnapshotter {
	t.Helper()
	reg := channel.NewChannelRegistry()
	reg.Register("local", schemaFactory{fake: fake})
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
	return newRemoteSnapshotter(rx, mgr, "chg-schema")
}

func addSchemaInventoryTarget(rx *runExec, host string) {
	other := *rx.targets["web1"]
	other.Hostname = host
	rx.targets[host] = &other
}

func schemaStep(sql string) plan.PlanStep {
	return plan.PlanStep{
		Name: "drop-users", Module: "mysql", Action: "query",
		Args:     map[string]any{"sql": sql},
		Rollback: &dsl.RollbackSpec{Strategy: "snapshot"},
	}
}

func TestSnapshotterSchemaRestoreAfterDrop(t *testing.T) {
	fake := &schemaFake{exists: true, ddl: "CREATE TABLE `users` (\n  `id` int NOT NULL\n)"}
	s := newSchemaSnapshotter(t, fake)
	step := schemaStep("DROP TABLE users")
	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))

	snaps, err := s.mgr.Store().List(context.Background(), "chg-schema", "web1")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	payloads, err := rollback.ReadSnapshotPayloads(snaps[0].Path)
	require.NoError(t, err)
	assert.Equal(t, "users\t"+fake.ddl, payloads[mysqlSchemaPayloadPrefix+"users"])

	// The failed apply dropped the table. Restore must recreate only because it
	// is missing, then verify the exact definition came back.
	fake.exists = false
	require.NoError(t, s.RestoreForStep(context.Background(), "run-rollback", "web1", step))
	assert.True(t, fake.exists)
	assert.Equal(t, 2, countSQL(fake, "SHOW CREATE TABLE"), "capture + verification")
	assert.Equal(t, 1, countExactSQL(fake, "CREATE TABLE `users`"), "exactly one recovery CREATE")
}

func TestSnapshotterSchemaRestoreRefusesExistingTableWithoutAfterSnapshot(t *testing.T) {
	// An existing table with no post-apply snapshot cannot be
	// reverted in place: the after-state is unknown, so the undo
	// generator has no baseline. Fail closed rather than guess.
	fake := &schemaFake{exists: true, ddl: "CREATE TABLE `users` (id int)"}
	s := newSchemaSnapshotter(t, fake)
	step := schemaStep("DROP TABLE users")
	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))

	err := s.RestoreForStep(context.Background(), "run-rollback", "web1", step)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no post-apply snapshot")
	assert.Equal(t, 0, countExactSQL(fake, "CREATE TABLE `users`"), "no recovery overwrite is attempted")
}

func TestSnapshotterSchemaUndoInPlace(t *testing.T) {
	// The change altered the table in place (name dropped, age
	// added). The table still exists, so rollback must revert it
	// with the generated undo instead of refusing.
	before := "CREATE TABLE `users` (\n  `id` int NOT NULL,\n  `name` varchar(64) NOT NULL\n)"
	after := "CREATE TABLE `users` (\n  `id` int NOT NULL,\n  `age` int NOT NULL\n)"
	fake := &schemaFake{exists: true, ddl: before}
	s := newSchemaSnapshotter(t, fake)
	step := schemaStep("ALTER TABLE users DROP COLUMN name, ADD COLUMN age int NOT NULL")
	step.Args["host"] = "db"
	step.Args["port"] = "3307"
	step.Args["database"] = "demo"
	step.Args["user"] = "levee"

	require.NoError(t, s.CaptureForStep(context.Background(), "run-apply", "web1", step))
	fake.ddl = after
	require.NoError(t, s.CaptureAfterForStep(context.Background(), "run-apply", "web1", step))

	// A later after-snapshot for another target is a poison pill: selecting
	// the globally newest step snapshot would generate undo from the wrong DDL.
	addSchemaInventoryTarget(s.rx, "web2")
	time.Sleep(10 * time.Millisecond)
	fake.ddl = "CREATE TABLE `users` (\n  `id` int NOT NULL,\n  `wrong_target_column` int\n)"
	require.NoError(t, s.CaptureAfterForStep(context.Background(), "run-apply", "web2", step))
	fake.ddl = after

	require.NoError(t, s.RestoreForStep(context.Background(), "run-rollback", "web1", step))

	// The generated undo drops the added column and re-adds the
	// dropped one, applied as ALTER statements on the target.
	assert.Equal(t, 1, countExactSQL(fake, "ALTER TABLE `users` DROP COLUMN `age`"),
		"the added column must be dropped")
	assert.Equal(t, 1, countExactSQL(fake, "ALTER TABLE `users` ADD COLUMN name varchar(64) not null"),
		"the dropped column must be re-added")
	assert.Equal(t, 0, countExactSQL(fake, "CREATE TABLE `users`"),
		"a present table is reverted in place, not rebuilt")
	require.NotEmpty(t, fake.commands)
	for _, cmd := range fake.commands {
		assert.Contains(t, cmd, " -h db -P 3307 -u levee demo\n",
			"capture, existence probe and undo must all use the plan's database connection")
	}
	assert.Equal(t, 1, countSQL(fake, "table_schema = DATABASE() AND table_name = 'users'"),
		"catalog values must be SQL string literals, not backtick-quoted identifiers")
}

func TestSnapshotterCaptureAfterIsNoOpForNonSnapshotSteps(t *testing.T) {
	fake := &schemaFake{exists: true, ddl: "CREATE TABLE `users` (id int)"}
	s := newSchemaSnapshotter(t, fake)
	step := plan.PlanStep{
		Name: "plain", Module: "file", Action: "copy",
		Rollback: &dsl.RollbackSpec{Strategy: "undo-action"},
	}
	require.NoError(t, s.CaptureAfterForStep(context.Background(), "run-apply", "web1", step))
	snaps, err := s.mgr.Store().List(context.Background(), "chg-schema", "web1")
	require.NoError(t, err)
	assert.Empty(t, snaps, "no after-snapshot for a non-snapshot-strategy step")
}

func TestSnapshotterSchemaCaptureRejectsMixedDML(t *testing.T) {
	fake := &schemaFake{exists: true, ddl: "CREATE TABLE `users` (id int)"}
	s := newSchemaSnapshotter(t, fake)
	step := schemaStep("DROP TABLE users; UPDATE users SET active = true WHERE id = 1")

	err := s.CaptureForStep(context.Background(), "run-apply", "web1", step)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "supports DDL only")
}

func countExactSQL(fake *schemaFake, prefix string) int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	n := 0
	for _, sql := range fake.execs {
		if strings.HasPrefix(sql, prefix) {
			n++
		}
	}
	return n
}

func countSQL(fake *schemaFake, prefix string) int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	n := 0
	for _, sql := range fake.execs {
		if strings.Contains(sql, prefix) {
			n++
		}
	}
	return n
}
