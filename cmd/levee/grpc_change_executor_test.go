// grpc_change_executor_test.go pins the cluster v2 resume semantics: an
// interrupted run is re-driven via RetryChange (resumable batch-skipping),
// while a fresh run goes through ApplyChange.
package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/state"
)

// fakeChangeService records which method was called.
type fakeChangeService struct {
	applyCalled bool
	retryCalled bool
	applyReq    *pb.ApplyChangeRequest
	retryReq    *pb.RetryRequest
	applyResp   *pb.ApplyResponse
	retryResp   *pb.Change
	applyErr    error
	retryErr    error
}

func (f *fakeChangeService) ApplyChange(_ context.Context, req *pb.ApplyChangeRequest) (*pb.ApplyResponse, error) {
	f.applyCalled = true
	f.applyReq = req
	return f.applyResp, f.applyErr
}

func (f *fakeChangeService) RetryChange(_ context.Context, req *pb.RetryRequest) (*pb.Change, error) {
	f.retryCalled = true
	f.retryReq = req
	return f.retryResp, f.retryErr
}

func newExecutorTestStore(t *testing.T, run *state.Run) state.Store {
	t.Helper()
	ctx := context.Background()
	store, err := state.NewSQLiteStore(ctx, ":memory:")
	require.NoError(t, err)
	if run != nil {
		require.NoError(t, store.CreateRun(ctx, run))
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func newInterruptedTestStore(t *testing.T) state.Store {
	t.Helper()
	planJSON, err := json.Marshal(&plan.Plan{Batches: []plan.Batch{
		{Index: 0, Targets: []string{"db-a"}},
		{Index: 1, Targets: []string{"db-a", "db-b"}},
	}})
	require.NoError(t, err)
	return newExecutorTestStore(t, &state.Run{ID: "r1", Status: "interrupted", PlanJSON: string(planJSON)})
}

func TestExecute_InterruptedRun_ResumesViaRetry(t *testing.T) {
	svc := &fakeChangeService{
		retryResp: &pb.Change{Status: "completed"},
	}
	store := newInterruptedTestStore(t)

	ex := &grpcChangeExecutor{svc: svc, store: store}
	result, err := ex.Execute(context.Background(), "r1")

	require.NoError(t, err)
	assert.Equal(t, "completed", result)
	assert.True(t, svc.retryCalled, "interrupted run must resume via RetryChange")
	assert.False(t, svc.applyCalled, "interrupted run must NOT go through ApplyChange")
	assert.False(t, svc.retryReq.GetReplan(), "resume must not replan")
	assert.Equal(t, "r1", svc.retryReq.GetChangeId())
	assert.Equal(t, []string{"db-a", "db-b"}, svc.retryReq.GetTargetHosts(),
		"internal resume must narrow against the complete persisted plan, not an empty subset")
}

func TestExecute_FreshRun_GoesThroughApply(t *testing.T) {
	svc := &fakeChangeService{
		applyResp: &pb.ApplyResponse{Change: &pb.Change{Status: "completed"}, Success: true},
	}
	store := newExecutorTestStore(t, &state.Run{ID: "r1", Status: "approved"})

	ex := &grpcChangeExecutor{svc: svc, store: store}
	result, err := ex.Execute(context.Background(), "r1")

	require.NoError(t, err)
	assert.Equal(t, "completed", result)
	assert.True(t, svc.applyCalled, "fresh run must go through ApplyChange")
	assert.False(t, svc.retryCalled, "fresh run must NOT go through RetryChange")
	assert.Equal(t, "r1", svc.applyReq.GetChangeId())
	assert.False(t, svc.applyReq.GetAutoApprove(), "assigned runs are already approved")
}

func TestExecute_NilStore_GoesThroughApply(t *testing.T) {
	// When no store is wired (defensive), fall back to ApplyChange.
	svc := &fakeChangeService{
		applyResp: &pb.ApplyResponse{Change: &pb.Change{Status: "completed"}, Success: true},
	}

	ex := &grpcChangeExecutor{svc: svc, store: nil}
	result, err := ex.Execute(context.Background(), "r1")

	require.NoError(t, err)
	assert.Equal(t, "completed", result)
	assert.True(t, svc.applyCalled)
	assert.False(t, svc.retryCalled)
}

func TestExecute_RetryRolledBack(t *testing.T) {
	svc := &fakeChangeService{
		retryResp: &pb.Change{Status: "rolled_back"},
	}
	store := newInterruptedTestStore(t)

	ex := &grpcChangeExecutor{svc: svc, store: store}
	result, err := ex.Execute(context.Background(), "r1")

	require.NoError(t, err)
	assert.Equal(t, "rolled_back", result)
}

// D-2 v2: the run row keeps the precise verdict (rolled_back_partial /
// rollback_incomplete), while the assignment result vocabulary stays
// completed|failed|rolled_back — anything that is not a clean outcome
// records as "failed" so dispatch and operators treat it as needing
// attention.
func TestExecute_RetryPartialVerdictMapsToFailed(t *testing.T) {
	for _, st := range []string{"rolled_back_partial", "rollback_incomplete"} {
		st := st
		t.Run(st, func(t *testing.T) {
			svc := &fakeChangeService{
				retryResp: &pb.Change{Status: st},
			}
			store := newInterruptedTestStore(t)

			ex := &grpcChangeExecutor{svc: svc, store: store}
			result, err := ex.Execute(context.Background(), "r1")

			require.NoError(t, err)
			assert.Equal(t, "failed", result)
		})
	}
}

// A resume that comes back non-terminal (still running, interrupted again, or
// anything this switch has not seen) must not leak its run status into
// assignments.result: the vocabulary is frozen and state=done requires one of
// its members. The run row keeps the precise status.
func TestExecute_RetryNonTerminalStatusMapsToFailed(t *testing.T) {
	for _, st := range []string{"running", "interrupted", "paused", "pending", "planned", "approved"} {
		st := st
		t.Run(st, func(t *testing.T) {
			svc := &fakeChangeService{
				retryResp: &pb.Change{Status: st},
			}
			store := newInterruptedTestStore(t)

			ex := &grpcChangeExecutor{svc: svc, store: store}
			result, err := ex.Execute(context.Background(), "r1")

			require.NoError(t, err)
			assert.Equal(t, state.AssignResultFailed, result,
				"a non-terminal run status must not reach the assignment result column")
		})
	}
}
