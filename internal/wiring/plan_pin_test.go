package wiring

// The execution pin is the second half of the plan-artifact invariant: even if
// PlanChange finds a new window in the future, the engine must refuse to run a
// plan whose hash is not the one the apply/retry gate verified.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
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

// planChangedBeforeCASStore simulates the inverse of the grpc race: the retry
// has already loaded H1, then PlanChange writes H2 while the run is still
// failed, and only then does the retry try failed->running. Both writes are
// CASes on status=failed, so only binding the transition to H1 can stop it.
type planChangedBeforeCASStore struct {
	state.Store
	raced bool
}

func (s *planChangedBeforeCASStore) UpdateRunStatusIfPlanHash(ctx context.Context, id, from, to, expectedPlanHash string, updatedAt time.Time) (bool, error) {
	if !s.raced {
		s.raced = true
		if err := s.UpdateRunPlan(ctx, id, "{}", "changed-before-cas", updatedAt); err != nil {
			return false, err
		}
	}
	return s.Store.UpdateRunStatusIfPlanHash(ctx, id, from, to, expectedPlanHash, updatedAt)
}

// captureStatusHashStore captures the hash the retry CAS is bound to and
// refuses it, so the test can inspect the expected value without executing.
type captureStatusHashStore struct {
	state.Store
	expected string
}

func (s *captureStatusHashStore) UpdateRunStatusIfPlanHash(_ context.Context, _, _, _, expectedPlanHash string, _ time.Time) (bool, error) {
	s.expected = expectedPlanHash
	return false, nil
}

func TestRetryStatusCASUsesLegacyV1Hash(t *testing.T) {
	ctx := context.Background()
	base, err := state.NewSQLiteStore(ctx, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })
	require.NoError(t, base.UpsertTarget(ctx, &state.Target{
		ID: "tgt-web-1", Hostname: "web-1", Port: 22, ChannelType: "ssh",
		Status: "active", CreatedAt: time.Now().UTC(),
	}))
	store := &captureStatusHashStore{Store: base}
	e := NewEngine(store)
	seedRun(t, store, "run-plan-v1", testWorkflowYAML)

	p := &plan.Plan{
		ID: "legacy-id", WorkflowName: "legacy", TotalTargets: 1,
		Batches: []plan.Batch{{
			Index: 0, Targets: []string{"web-1"},
			Steps: []plan.PlanStep{{Name: "noop", Module: "shell", Action: "exec"}},
		}},
	}
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	require.NoError(t, store.UpdateRunPlan(ctx, "run-plan-v1", string(raw), plan.ComputeHashV1(p), time.Now().UTC()))
	ok, err := base.UpdateRunStatusIf(ctx, "run-plan-v1", runstatus.StatusDraft, runstatus.StatusFailed, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)

	err = e.retryChange(ctx, "run-plan-v1", false, []string{"web-1"})
	require.Error(t, err, "the capture store refuses the CAS")
	assert.Equal(t, plan.ComputeHashV1(p), store.expected,
		"the retry CAS must use the verified legacy V1 hash, not a recomputed V2 hash")
	assert.NotEqual(t, plan.ComputeHash(p), store.expected)
}

func TestRetryRefusesWhenPlanChangedBeforeStatusCAS(t *testing.T) {
	ctx := context.Background()
	base, err := state.NewSQLiteStore(ctx, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })
	require.NoError(t, base.UpsertTarget(ctx, &state.Target{
		ID: "tgt-web-1", Hostname: "web-1", Port: 22, ChannelType: "ssh",
		Status: "active", CreatedAt: time.Now().UTC(),
	}))

	store := &planChangedBeforeCASStore{Store: base}
	e := NewEngine(store)
	seedRun(t, store, "run-plan-inverse", testWorkflowYAML)
	_, stored, err := e.GeneratePlan(ctx, "run-plan-inverse", []string{"web-1"})
	require.NoError(t, err)
	require.NotEmpty(t, stored.Hash)
	now := time.Now().UTC()
	require.NoError(t, store.UpdateRunPlan(ctx, "run-plan-inverse", stored.JSON, stored.Hash, now))
	ok, err := base.UpdateRunStatusIf(ctx, "run-plan-inverse", runstatus.StatusDraft, runstatus.StatusFailed, now)
	require.NoError(t, err)
	require.True(t, ok)

	err = e.retryChange(ctx, "run-plan-inverse", false, []string{"web-1"})
	require.Error(t, err, "the plan-hash CAS must lose after PlanChange wrote a new artifact")
	assert.Contains(t, err.Error(), "status or plan changed")
	assert.True(t, store.raced, "the probe must actually write the competing plan")

	run, err := base.GetRun(ctx, "run-plan-inverse")
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusFailed, run.Status, "the retry must not execute")
	assert.Equal(t, "changed-before-cas", run.PlanHash)
}
