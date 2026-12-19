package rollback

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/plan"
)

func TestBuiltinSnapshotDomain(t *testing.T) {
	assert.Equal(t, SnapshotDomainMySQL, BuiltinSnapshotDomain("mysql", "query"))
	assert.Equal(t, SnapshotDomainPostgres, BuiltinSnapshotDomain("pg", "query"))
	assert.Empty(t, BuiltinSnapshotDomain("mysql", "schema_restore"))
	assert.Empty(t, BuiltinSnapshotDomain("file", "copy"))
	assert.Empty(t, BuiltinSnapshotDomain("shell", "exec"))
}

func TestStepRecoveryFor(t *testing.T) {
	t.Run("no rollback spec is a gap, whatever the irreversible flag", func(t *testing.T) {
		ps := plan.PlanStep{Name: "drop", Module: "mysql", Action: "query", Irreversible: true}
		got := StepRecoveryFor(ps)
		assert.Equal(t, RecoveryNone, got.Mode)
		assert.True(t, got.Irreversible)
		assert.Equal(t, 0, got.UndoSteps)
	})

	t.Run("author undo steps", func(t *testing.T) {
		ps := plan.PlanStep{
			Module: "mysql", Action: "query",
			Rollback: &dsl.RollbackSpec{
				Strategy: "undo-action",
				Steps:    []dsl.Step{{Module: "mysql", Action: "query"}, {Module: "mysql", Action: "query"}},
			},
		}
		got := StepRecoveryFor(ps)
		assert.Equal(t, RecoveryUndo, got.Mode)
		assert.Equal(t, 2, got.UndoSteps)
		assert.Empty(t, got.BuiltinSnapshot)
	})

	t.Run("snapshot with paths", func(t *testing.T) {
		ps := plan.PlanStep{
			Module: "file", Action: "copy",
			Rollback: &dsl.RollbackSpec{
				Strategy:      "snapshot",
				SnapshotPaths: []string{"/etc/app.conf"},
			},
		}
		got := StepRecoveryFor(ps)
		assert.Equal(t, RecoverySnapshot, got.Mode)
		assert.Equal(t, 1, got.SnapshotPaths)
		assert.Empty(t, got.BuiltinSnapshot, "file.copy has no action-level automatic capture")
	})

	t.Run("snapshot of a database query gets the built-in capture", func(t *testing.T) {
		ps := plan.PlanStep{
			Module: "pg", Action: "query",
			Rollback: &dsl.RollbackSpec{Strategy: "snapshot"},
		}
		got := StepRecoveryFor(ps)
		assert.Equal(t, RecoverySnapshot, got.Mode)
		assert.Equal(t, SnapshotDomainPostgres, got.BuiltinSnapshot)
	})
}

func TestSummarizeRecovery(t *testing.T) {
	steps := []plan.PlanStep{
		// Undeclared: a compensation gap.
		{Name: "shell", Module: "shell", Action: "exec"},
		// Undeclared and irreversible.
		{Name: "drop", Module: "file", Action: "delete", Irreversible: true},
		// Author undo.
		{Name: "undo", Module: "mysql", Action: "query", Rollback: &dsl.RollbackSpec{Strategy: "undo-action", Steps: []dsl.Step{{Module: "mysql", Action: "query"}}}},
		// Snapshot (file paths).
		{Name: "snap", Module: "file", Action: "copy", Rollback: &dsl.RollbackSpec{Strategy: "snapshot", SnapshotPaths: []string{"/etc/x"}}},
		// Same step repeated by a second batch counts again.
		{Name: "snap", Module: "file", Action: "copy", Rollback: &dsl.RollbackSpec{Strategy: "snapshot", SnapshotPaths: []string{"/etc/x"}}},
	}
	got := SummarizeRecovery(steps)
	assert.Equal(t, 5, got.Steps)
	assert.Equal(t, 1, got.UndoSteps)
	assert.Equal(t, 2, got.SnapshotSteps)
	assert.Equal(t, 2, got.WithoutCompensation)
	assert.Equal(t, 1, got.IrreversibleWithoutCompensation)
}

// TestIrreversibleStepDoesNotSkipDeclaredRollback pins the behaviour the
// corrected spec text now states: the rollback manager does not consult the
// Irreversible flag. If a step carries a declared compensation it is
// attempted; the flag's job is the compile whitelist and the approval floor.
func TestIrreversibleStepDoesNotSkipDeclaredRollback(t *testing.T) {
	m := NewManager(WithWhitelistAll())
	rec := newExecRecorder()
	p := mkPlan([]plan.PlanStep{
		withRollback(plan.PlanStep{Name: "drop", Module: "file", Action: "delete", Irreversible: true},
			rbStep("restore", "file", "copy")),
	})

	res := m.Rollback(context.Background(), p, rec.fn())
	require.NotNil(t, res)
	assert.Equal(t, 2, rec.count(), "2 targets × 1 declared undo step: Irreversible does not suppress it")
}
