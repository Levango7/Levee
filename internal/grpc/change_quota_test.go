package grpc

import (
	"context"
	"encoding/json"
	"sync/atomic"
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
	"github.com/nexus/levee/internal/tenant"
)

func newQuotaChangeEnv(t *testing.T) (*ChangeService, state.Store, context.Context, string) {
	t.Helper()
	ctx := context.Background()
	base := newTestStore(t)
	tm := tenant.NewTenantManager()
	record, err := tm.Create(ctx, "quota", "quota", tenant.Quota{MaxConcurrentChanges: 1})
	require.NoError(t, err)
	tenantCtx := tenant.ContextWithTenant(ctx, record.ID)
	store := tenant.NewTenantStore(base, tenant.NewResolver(true), tm.QuotaManager())
	require.NoError(t, store.CreateRun(tenantCtx, &state.Run{
		ID: "running", WorkflowName: "wf", Status: runstatus.StatusRunning,
	}))
	return NewChangeService(store, nil, nil, nil), store, tenantCtx, record.ID
}

func persistQuotaPlan(t *testing.T, ctx context.Context, store state.Store, runID string) {
	t.Helper()
	p := testPlan()
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	run, err := store.GetRun(ctx, runID)
	require.NoError(t, err)
	run.PlanJSON = string(raw)
	run.PlanHash = plan.ComputeHash(p)
	run.UpdatedAt = time.Now().UTC()
	require.NoError(t, store.UpdateRun(ctx, run))
}

func TestApplyChangeQuotaRefusalIsResourceExhausted(t *testing.T) {
	svc, store, ctx, _ := newQuotaChangeEnv(t)
	var calls atomic.Int32
	svc.engine = &EngineAdapter{Run: func(context.Context, string, bool, int32) (string, bool, string, error) {
		calls.Add(1)
		return "exec", true, "", nil
	}}
	created, err := svc.CreateChange(ctx, &pb.CreateChangeRequest{Label: "quota-apply"})
	require.NoError(t, err)
	persistQuotaPlan(t, ctx, store, created.GetId())
	run, err := store.GetRun(ctx, created.GetId())
	require.NoError(t, err)
	run.Status = runstatus.StatusApproved
	require.NoError(t, store.UpdateRun(ctx, run))

	_, err = svc.ApplyChange(ctx, &pb.ApplyChangeRequest{ChangeId: created.GetId()})
	require.Error(t, err)
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.Zero(t, calls.Load())
	run, err = store.GetRun(ctx, created.GetId())
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusApproved, run.Status)
}

func TestStartChangeQuotaRefusalIsResourceExhaustedAndDoesNotClaimKey(t *testing.T) {
	svc, store, ctx, _ := newQuotaChangeEnv(t)
	var calls atomic.Int32
	svc.engine = &EngineAdapter{Run: func(context.Context, string, bool, int32) (string, bool, string, error) {
		calls.Add(1)
		return "exec", true, "", nil
	}}
	created, err := svc.CreateChange(ctx, &pb.CreateChangeRequest{Label: "quota-start"})
	require.NoError(t, err)
	persistQuotaPlan(t, ctx, store, created.GetId())

	_, err = svc.StartChange(ctx, &pb.StartChangeRequest{
		ChangeId: created.GetId(), AutoApprove: true, IdempotencyKey: "quota-key",
	})
	require.Error(t, err)
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.Zero(t, calls.Load())
	record, err := store.(state.ChangeIdempotencyStore).GetChangeIdempotency(ctx, created.GetId(), "quota-key")
	require.NoError(t, err)
	assert.Nil(t, record)
	run, err := store.GetRun(ctx, created.GetId())
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusDraft, run.Status)
}

func TestRetryChangeQuotaRefusalIsResourceExhausted(t *testing.T) {
	svc, store, ctx, _ := newQuotaChangeEnv(t)
	created, err := svc.CreateChange(ctx, &pb.CreateChangeRequest{Label: "quota-retry"})
	require.NoError(t, err)
	run, err := store.GetRun(ctx, created.GetId())
	require.NoError(t, err)
	run.Status = runstatus.StatusFailed
	require.NoError(t, store.UpdateRun(ctx, run))
	var calls atomic.Int32
	svc.engine = &EngineAdapter{Retry: func(ctx context.Context, id string, _ bool, _ []string) error {
		calls.Add(1)
		_, err := store.UpdateRunStatusIf(ctx, id, runstatus.StatusFailed, runstatus.StatusRunning, time.Now().UTC())
		return err
	}}

	_, err = svc.RetryChange(ctx, &pb.RetryRequest{ChangeId: created.GetId()})
	require.Error(t, err)
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.Equal(t, int32(1), calls.Load())
	run, err = store.GetRun(ctx, created.GetId())
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusFailed, run.Status)
}
