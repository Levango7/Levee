package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/executor"
)

// A module refusal that happens before dispatch must fail the run without
// pretending that a rollback was needed or attempted.
func TestClosureRunner_PreDispatchRefusalSkipsEmptyRollback(t *testing.T) {
	store := newTestStore(t)
	cr := newTestClosureRunner(t, store)
	p := newTestPlan([][]string{{"host-a"}})
	exec := &mockExecutor{failOn: func(_ string, action string) error {
		if action == "upgrade" {
			return fmt.Errorf("wiring: step refused: %w",
				executor.NotExecuted(errors.New("destructive statement rejected")))
		}
		return nil
	}}

	result, err := cr.Run(context.Background(), p, exec.exec)
	require.NoError(t, err, "a pre-dispatch refusal is a run verdict, not a closure fault")
	require.NotNil(t, result)
	assert.Equal(t, PhaseFailed, result.Phase)
	assert.Nil(t, result.RollbackResult, "nothing ran, so no rollback may be attempted")
	assert.Equal(t, 1, exec.callsFor("upgrade"))
	assert.Zero(t, exec.callsFor("downgrade"), "no compensation may be dispatched")
	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "no forward step was dispatched")
	assertLocksReleased(t, store, "host-a")
}

// A dispatched failure keeps the existing semantics: compensation is attempted
// and the failed step is reported as having unknown side effects.
func TestClosureRunner_DispatchedFailureStillRollsBack(t *testing.T) {
	store := newTestStore(t)
	cr := newTestClosureRunner(t, store)
	p := newTestPlan([][]string{{"host-a"}})
	exec := &mockExecutor{failOn: func(_ string, action string) error {
		if action == "upgrade" {
			return errors.New("upgrade failed after dispatch")
		}
		return nil
	}}

	result, err := cr.Run(context.Background(), p, exec.exec)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, PhaseRolledBack, result.Phase)
	require.NotNil(t, result.RollbackResult)
	assert.Equal(t, 1, exec.callsFor("downgrade"))
	assert.Equal(t, 1, result.RollbackResult.UnknownSideEffects)
}

// A manual policy must not ask the operator to roll back a run whose only
// "failure" was a pre-dispatch refusal.
func TestClosureRunner_PreDispatchRefusalManualPolicyNeedsNoOperatorRollback(t *testing.T) {
	store := newTestStore(t)
	cr := newTestClosureRunner(t, store)
	p := newTestPlan([][]string{{"host-a"}})
	p.Rollback = &dsl.RollbackSpec{OnFailure: dsl.RollbackOnFailureManual}
	exec := &mockExecutor{failOn: func(_ string, action string) error {
		if action == "upgrade" {
			return executor.NotExecuted(errors.New("refused before dispatch"))
		}
		return nil
	}}

	result, err := cr.Run(context.Background(), p, exec.exec)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, PhaseFailed, result.Phase)
	assert.False(t, result.ManualRollbackRequired)
	assert.Nil(t, result.RollbackResult)
	assert.Zero(t, exec.callsFor("downgrade"))
}
