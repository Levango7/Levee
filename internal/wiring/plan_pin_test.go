package wiring

// The execution pin is the second half of the plan-artifact invariant: even if
// PlanChange finds a new window in the future, the engine must refuse to run a
// plan whose hash is not the one the apply/retry gate verified.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/plan"
)

func TestLoadStoredPlanHonoursExecutionPin(t *testing.T) {
	e, store := newTestEngine(t, "web-1")
	seedRun(t, store, "run-pin", testWorkflowYAML)

	_, stored, err := e.GeneratePlan(context.Background(), "run-pin", []string{"web-1"})
	require.NoError(t, err)
	require.NotEmpty(t, stored.Hash)
	require.NoError(t, store.UpdateRunPlan(context.Background(), "run-pin", stored.JSON, stored.Hash, time.Now().UTC()))

	// Matching pin: the gate verified this artifact.
	p, err := e.loadStoredPlan(plan.WithExpectedPlanHash(context.Background(), stored.Hash), "run-pin")
	require.NoError(t, err)
	require.NotNil(t, p)

	// Different pin: a concurrent re-plan replaced the artifact after the gate.
	_, err = e.loadStoredPlan(plan.WithExpectedPlanHash(context.Background(), "hash-from-another-plan"), "run-pin")
	require.ErrorIs(t, err, ErrPlanDrift)
	assert.Contains(t, err.Error(), "gate approved")

	// No pin keeps the direct-engine paths (rollback reconciliation, tests)
	// working: they verify the artifact against the run itself.
	_, err = e.loadStoredPlan(context.Background(), "run-pin")
	require.NoError(t, err)
}
