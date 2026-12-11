package pg

// undo_apply_test.go pins the application half of D-5: the
// schema_undo_apply action takes a before/after snapshot pair,
// generates the reverse DDL and applies it through raw psql in
// one transaction. The properties that matter:
//
//   - the only input is generator output (the action never
//     accepts author SQL), so the destructive guard's boundary
//     is preserved even though the script contains DROP INDEX;
//   - ON_ERROR_STOP=1 is present, so a failing statement aborts
//     the transaction instead of reporting success;
//   - a password argument is refused, like every pg action;
//   - an identical before/after pair is a no-op, not a success
//     that claims to have changed something.

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
)

func TestSchemaUndoApplyAppliesGeneratedUndoInOneTransaction(t *testing.T) {
	ch := &mockChannel{result: &channel.ExecResult{ExitCode: 0}}
	out, err := New().Execute(context.Background(), "schema_undo_apply", input(ch, map[string]any{
		"before": pgBefore,
		"after":  pgAfter,
	}))
	require.NoError(t, err)
	assert.True(t, out.Changed, "a reverted schema is a change")
	assert.Equal(t, 0, out.ExitCode)

	cmd := ch.only(t)
	assert.Contains(t, cmd, "base64 -d", "SQL travels base64-piped to psql")
	assert.Contains(t, cmd, "ON_ERROR_STOP=1", "a failed statement must abort the transaction")
	lines := strings.Split(cmd, "\n")
	require.GreaterOrEqual(t, len(lines), 2)
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	require.NoError(t, err)
	script := string(raw)
	assert.True(t, strings.HasPrefix(script, "BEGIN;"), "multi-statement undo is atomic")
	assert.True(t, strings.HasSuffix(strings.TrimSpace(script), "COMMIT;"))
	assert.Contains(t, script, "ALTER TABLE public.users DROP COLUMN age;")
	assert.Contains(t, script, "ALTER TABLE public.users ADD COLUMN name text;")
	assert.Contains(t, script, "DROP INDEX idx_users_age;")
	assert.Contains(t, script, "CREATE INDEX idx_users_name ON public.users USING btree (name);")
}

func TestSchemaUndoApplyNoChangeIsNoOp(t *testing.T) {
	ch := &mockChannel{}
	out, err := New().Execute(context.Background(), "schema_undo_apply", input(ch, map[string]any{
		"before": pgBefore,
		"after":  pgBefore,
	}))
	require.NoError(t, err)
	assert.False(t, out.Changed, "identical snapshots revert nothing")
	assert.Empty(t, ch.execs, "no target touch when there is nothing to undo")
}

func TestSchemaUndoApplyRefusesPassword(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "schema_undo_apply", input(ch, map[string]any{
		"before":   pgBefore,
		"after":    pgAfter,
		"password": "hunter2",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "password")
	assert.Empty(t, ch.execs, "refusal happens before any target touch")
}

func TestSchemaUndoApplyFailClosedOnUnreadableSnapshot(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "schema_undo_apply", input(ch, map[string]any{
		"before": "CREATE TABLE public.users (id integer",
		"after":  pgAfter,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "before snapshot")
	assert.Empty(t, ch.execs, "a refused generation never reaches the target")
}

func TestSchemaUndoApplyMissingArgsRefused(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "schema_undo_apply", input(ch, map[string]any{
		"before": pgBefore,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after")
	assert.Empty(t, ch.execs)
}

func TestSchemaUndoApplyReportsApplyFailure(t *testing.T) {
	ch := &mockChannel{result: &channel.ExecResult{ExitCode: 1, Stderr: "psql: ERROR: column \"age\" does not exist"}}
	_, err := New().Execute(context.Background(), "schema_undo_apply", input(ch, map[string]any{
		"before": pgBefore,
		"after":  pgAfter,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "apply undo failed")
}
