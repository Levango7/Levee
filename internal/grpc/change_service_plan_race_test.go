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

	"github.com/nexus/levee/internal/approval"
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

func (s *casLosingStore) UpdateRunPlanIfStatus(ctx context.Context, id, status, raw, hash string, at time.Time) (bool, error) {
	s.planWrites++
	return s.Store.UpdateRunPlanIfStatus(ctx, id, status, raw, hash, at)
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

// statusRaceStore simulates the residual retry race: PlanChange's precheck
// observed "failed", then a retry CASes failed->running before the plan write.
type statusRaceStore struct {
	state.Store
	transitioned bool
}

func (s *statusRaceStore) UpdateRunPlanIfStatus(ctx context.Context, id, expected, raw, hash string, at time.Time) (bool, error) {
	if !s.transitioned {
		ok, err := s.UpdateRunStatusIf(ctx, id, runstatus.StatusFailed, runstatus.StatusRunning, at)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, context.Canceled
		}
		s.transitioned = true
	}
	return s.Store.UpdateRunPlanIfStatus(ctx, id, expected, raw, hash, at)
}

func TestPlanChangeDoesNotWritePlanWhenRetryStarts(t *testing.T) {
	base := newTestStore(t)
	store := &statusRaceStore{Store: base}
	engine := &EngineAdapter{Plan: func(_ context.Context, _ string, _ []string) (*pb.Plan, *StoredPlan, error) {
		p := testPlan()
		p.ID = "plan-raced-retry"
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, nil, err
		}
		return &pb.Plan{ChangeId: "run-plan-retry"}, &StoredPlan{JSON: string(raw), Hash: plan.ComputeHash(p)}, nil
	}}
	svc := NewChangeService(store, engine, nil, nil)

	now := time.Now().UTC()
	require.NoError(t, base.CreateRun(context.Background(), &state.Run{
		ID: "run-plan-retry", WorkflowName: "wf", Status: runstatus.StatusFailed,
		Creator: "alice", CreatedAt: now, UpdatedAt: now, PlanHash: "approved-old-hash",
	}))

	_, err := svc.PlanChange(context.Background(), &pb.PlanChangeRequest{ChangeId: "run-plan-retry"})
	require.Error(t, err, "the plan write must lose to a concurrent retry")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "left status")
	assert.True(t, store.transitioned, "the probe must actually simulate the retry CAS")

	run, gerr := base.GetRun(context.Background(), "run-plan-retry")
	require.NoError(t, gerr)
	assert.Equal(t, runstatus.StatusRunning, run.Status, "the retry's running status must survive")
	assert.Equal(t, "approved-old-hash", run.PlanHash, "the retry must keep the artifact it loaded")
}

// tierRaceStore simulates a retry CAS between the plan write and the
// approval-tier write. The tier write must be a targeted column update, not a
// full-row UpdateRun with the stale in-memory status.
type tierRaceStore struct {
	state.Store
	transitioned bool
}

func (s *tierRaceStore) UpdateRunApprovalLevelIfPlanHash(ctx context.Context, id, hash, level string, at time.Time) (bool, error) {
	if !s.transitioned {
		ok, err := s.UpdateRunStatusIf(ctx, id, runstatus.StatusFailed, runstatus.StatusRunning, at)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, context.Canceled
		}
		s.transitioned = true
	}
	return s.Store.UpdateRunApprovalLevelIfPlanHash(ctx, id, hash, level, at)
}

func TestPlanChangeTierWriteDoesNotClobberRetryStatus(t *testing.T) {
	base := newTestStore(t)
	store := &tierRaceStore{Store: base}
	engine := &EngineAdapter{Plan: func(_ context.Context, _ string, _ []string) (*pb.Plan, *StoredPlan, error) {
		p := testPlan()
		p.ID = "plan-tier-race"
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, nil, err
		}
		return &pb.Plan{ChangeId: "run-tier-race"}, &StoredPlan{JSON: string(raw), Hash: plan.ComputeHash(p)}, nil
	}}
	svc := NewChangeService(store, engine, nil, nil)

	now := time.Now().UTC()
	require.NoError(t, base.CreateRun(context.Background(), &state.Run{
		ID: "run-tier-race", WorkflowName: "wf", Status: runstatus.StatusFailed,
		Creator: "alice", CreatedAt: now, UpdatedAt: now, PlanHash: "old-hash",
	}))

	_, err := svc.PlanChange(context.Background(), &pb.PlanChangeRequest{ChangeId: "run-tier-race"})
	require.NoError(t, err)
	assert.True(t, store.transitioned, "the probe must actually simulate the retry CAS")

	run, gerr := base.GetRun(context.Background(), "run-tier-race")
	require.NoError(t, gerr)
	assert.Equal(t, runstatus.StatusRunning, run.Status, "the tier write must not resurrect the stale status")
	assert.Equal(t, "standard", run.ApprovalLevel)
}

func TestRetryRequiresApprovalForCurrentPlan(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC()
	require.NoError(t, store.CreateRun(context.Background(), &state.Run{
		ID: "run-retry-approval", WorkflowName: "wf", Status: runstatus.StatusFailed,
		Creator: "alice", CreatedAt: now, UpdatedAt: now,
		PlanHash: "plan-v2", PlanJSON: "{}",
	}))
	// An approved row signed for the PREVIOUS plan must not authorise a retry
	// of the newly persisted plan.
	require.NoError(t, store.CreateApproval(context.Background(), &state.Approval{
		ID: "ap-retry-old", RunID: "run-retry-approval", Level: "high",
		Status: "approved", PlanHash: "plan-v1",
	}))

	retries := 0
	engine := &EngineAdapter{Retry: func(context.Context, string, bool, []string) error {
		retries++
		return nil
	}}
	svc := NewChangeService(store, engine, approval.NewService(&kickoffStoreAdapter{store: store}), nil)

	_, err := svc.RetryChange(context.Background(), &pb.RetryRequest{
		ChangeId: "run-retry-approval", TargetHosts: []string{"web-1"},
	})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "no approved approval matching the current plan")
	assert.Zero(t, retries, "the engine must not run a plan with no matching approval")
}
