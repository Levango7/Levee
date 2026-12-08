// tenant_isolation_e2e_test.go drives the ChangeService
// over the real TenantStore: two tenants each seed a run,
// and the service's list/read paths must scope to the
// caller's tenant.
//
// Why this test exists: the store-level isolation is
// comprehensively pinned (internal/tenant/store_test.go —
// invisible listings, cross-tenant write refusal, child-row
// injection, credential isolation, fail-closed without a
// tenant in context). But nothing proved the SERVICE layer
// does not bypass that scoping — a service method that
// read the base store or dropped the tenant from the
// context would return another tenant's rows while every
// store-level test stayed green. This test closes that
// link: the service must hand the caller's tenant-scoped
// context to the store.
//
// The full wire path (tenant-bound token -> gRPC metadata
// -> resolver) is exercised by the auth layer; this test
// pins the service->store scoping seam, which is the part
// the store tests cannot see.

package grpc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"
)

func newTenantIsolationEnv(t *testing.T) (*ChangeService, context.Context, context.Context, string, string) {
	t.Helper()
	ctx := context.Background()
	base := newTestStore(t)
	tm := tenant.NewTenantManager()
	recA, err := tm.Create(ctx, "tenant-a", "Tenant A", tenant.Quota{})
	require.NoError(t, err)
	recB, err := tm.Create(ctx, "tenant-b", "Tenant B", tenant.Quota{})
	require.NoError(t, err)

	store := tenant.NewTenantStore(base, tenant.NewResolver(true), tm.QuotaManager())
	ctxA := tenant.ContextWithTenant(ctx, recA.ID)
	ctxB := tenant.ContextWithTenant(ctx, recB.ID)

	// Seed one run per tenant through the scoped store, so
	// each tenant genuinely owns a row.
	require.NoError(t, store.CreateRun(ctxA, &state.Run{
		ID: "run-a", WorkflowName: "wf", Status: runstatus.StatusPending,
	}))
	require.NoError(t, store.CreateRun(ctxB, &state.Run{
		ID: "run-b", WorkflowName: "wf", Status: runstatus.StatusPending,
	}))

	return NewChangeService(store, nil, nil, nil), ctxA, ctxB, "run-a", "run-b"
}

func TestChangeServiceTenantIsolation(t *testing.T) {
	svc, ctxA, ctxB, runA, runB := newTenantIsolationEnv(t)

	// Tenant A lists only its own change.
	respA, err := svc.ListChanges(ctxA, &pb.ListChangesRequest{PageSize: 50})
	require.NoError(t, err)
	var idsA []string
	for _, c := range respA.GetChanges() {
		idsA = append(idsA, c.GetId())
	}
	assert.Contains(t, idsA, runA)
	assert.NotContains(t, idsA, runB,
		"tenant A must not see tenant B's change through the service list path")

	// Tenant B lists only its own change.
	respB, err := svc.ListChanges(ctxB, &pb.ListChangesRequest{PageSize: 50})
	require.NoError(t, err)
	var idsB []string
	for _, c := range respB.GetChanges() {
		idsB = append(idsB, c.GetId())
	}
	assert.Contains(t, idsB, runB)
	assert.NotContains(t, idsB, runA,
		"tenant B must not see tenant A's change through the service list path")

	// Cross-tenant read by id is refused, not returned.
	_, err = svc.GetChange(ctxA, &pb.GetChangeRequest{Id: runB})
	require.Error(t, err,
		"cross-tenant GetChange must be refused; returning the row would leak tenant B's change to tenant A")
}
