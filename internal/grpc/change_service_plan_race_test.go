package grpc

// Plan-change integrity: a plan is the artifact an execution is pinned to.
// Re-planning an in-flight run is refused, and an approved run's reset CAS must
// win BEFORE the new artifact is written.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
)

func TestPlanChangeRejectsRunningRun(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC()
	require.NoError(t, store.CreateRun(context.Background(), &state.Run{
		ID: "run-plan-running", WorkflowName: "wf", Status: runstatus.StatusRunning,
		Creator: "alice", CreatedAt: now, UpdatedAt: now,
	}))
	svc := NewChangeService(store, nil, nil, nil)

	_, err := svc.PlanChange(context.Background(), &pb.PlanChangeRequest{ChangeId: "run-plan-running"})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "cannot re-plan")
}

// TestApplyChangePinsTheGatedPlanHash: the pin is only useful if ApplyChange
// actually sends the hash it verified. Capture the context value at the engine
// boundary.
func TestApplyChangePinsTheGatedPlanHash(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC()
	require.NoError(t, store.CreateRun(context.Background(), &state.Run{
		ID: "run-apply-pin", WorkflowName: "wf", Status: runstatus.StatusApproved,
		ApprovalStatus: state.ApprovalStatusApproved, ApprovalLevel: "high",
		Creator: "alice", CreatedAt: now, UpdatedAt: now,
	}))
	persisted := persistPlanOnRun(t, store, "run-apply-pin")

	var pinned string
	engine := &EngineAdapter{Run: func(ctx context.Context, _ string, _ bool, _ int32) (string, bool, string, error) {
		pinned = plan.ExpectedPlanHash(ctx)
		return "exec-1", true, "completed", nil
	}}
	svc := NewChangeService(store, engine, nil, nil)
	_, err := svc.ApplyChange(context.Background(), gateApplyReq("run-apply-pin"))
	require.NoError(t, err)
	assert.Equal(t, plan.ComputeHash(persisted), pinned, "the engine must receive the exact hash the gate verified")
}

// ApplyChange that claimed the run first. The plan write must never happen.
type casLosingStore struct {
	state.Store
	planWrites int
}

func (s *casLosingStore) UpdateRunApprovalStatusIf(context.Context, string, string, string, string, time.Time) (bool, error) {
	return false, nil
}

func (s *casLosingStore) UpdateRunPlan(ctx context.Context, id, raw, hash string, at time.Time) error {
	s.planWrites++
	return s.Store.UpdateRunPlan(ctx, id, raw, hash, at)
}

func TestPlanChangeDoesNotWritePlanWhenResetCASLoses(t *testing.T) {
	base := newTestStore(t)
	store := &casLosingStore{Store: base}
	engine := &EngineAdapter{Plan: func(_ context.Context, _ string, _ []string) (*pb.Plan, *StoredPlan, error) {
		p := testPlan()
		p.ID = "plan-raced-2"
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, nil, err
		}
		return &pb.Plan{ChangeId: "run-plan-race"}, &StoredPlan{JSON: string(raw), Hash: plan.ComputeHash(p)}, nil
	}}
	svc := NewChangeService(store, engine, nil, nil)

	now := time.Now().UTC()
	require.NoError(t, base.CreateRun(context.Background(), &state.Run{
		ID: "run-plan-race", WorkflowName: "wf", Status: runstatus.StatusApproved,
		ApprovalStatus: state.ApprovalStatusApproved, ApprovalLevel: "high",
		Creator: "alice", CreatedAt: now, UpdatedAt: now, PlanHash: "approved-plan-hash",
	}))

	_, err := svc.PlanChange(context.Background(), &pb.PlanChangeRequest{ChangeId: "run-plan-race"})
	require.Error(t, err, "losing the reset CAS must abort the re-plan")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "left approved state")
	assert.Zero(t, store.planWrites, "the new artifact must not be persisted after the CAS loss")

	run, gerr := base.GetRun(context.Background(), "run-plan-race")
	require.NoError(t, gerr)
	assert.Equal(t, "approved-plan-hash", run.PlanHash, "the approved artifact stays untouched")
}
