package state

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/runstatus"
)

// exerciseRunPlanCAS pins the two narrow writes the plan-pinning follow-up
// added: a plan write guarded by the status the caller observed, and a tier
// write guarded by the plan hash. Both must leave every other column alone.
func exerciseRunPlanCAS(t *testing.T, store Store, runID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()

	require.NoError(t, store.CreateRun(ctx, &Run{
		ID: runID, WorkflowName: "wf", Status: runstatus.StatusFailed,
		Creator: "alice", CreatedAt: now, UpdatedAt: now, PlanHash: "old-hash",
	}))

	// Matching status: the plan lands.
	ok, err := store.UpdateRunPlanIfStatus(ctx, runID, runstatus.StatusFailed, "{}", "h1", now)
	require.NoError(t, err)
	assert.True(t, ok)
	run, err := store.GetRun(ctx, runID)
	require.NoError(t, err)
	assert.Equal(t, "h1", run.PlanHash)

	// The retry CAS moves the row; the same plan write must now lose.
	ok, err = store.UpdateRunStatusIf(ctx, runID, runstatus.StatusFailed, runstatus.StatusRunning, now)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = store.UpdateRunPlanIfStatus(ctx, runID, runstatus.StatusFailed, "{}", "h2", now)
	require.NoError(t, err)
	assert.False(t, ok, "a plan write after failed->running must lose its status CAS")

	// The tier write is conditional on the current plan hash and must not
	// touch status.
	ok, err = store.UpdateRunApprovalLevelIfPlanHash(ctx, runID, "h1", "high", now)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = store.UpdateRunApprovalLevelIfPlanHash(ctx, runID, "h2", "emergency", now)
	require.NoError(t, err)
	assert.False(t, ok, "a tier write for a superseded plan must lose")

	run, err = store.GetRun(ctx, runID)
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusRunning, run.Status, "tier write must not clobber status")
	assert.Equal(t, "h1", run.PlanHash, "plan write after the CAS loss must not land")
	assert.Equal(t, "high", run.ApprovalLevel)
}

func TestUpdateRunPlanIfStatusAndApprovalLevel(t *testing.T) {
	exerciseRunPlanCAS(t, newTestStore(t), "run-plan-cas-sqlite")
}

func TestPGUpdateRunPlanIfStatusAndApprovalLevel(t *testing.T) {
	store, cleanup := newPGTestStore(t)
	defer cleanup()
	exerciseRunPlanCAS(t, store, "run-plan-cas-pg")
}
