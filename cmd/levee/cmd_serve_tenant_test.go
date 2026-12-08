package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ggrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/config"
	leveegrpc "github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"
	"github.com/nexus/levee/internal/wiring"
)

func TestWireServeTenancySharesLiveStateWithGuardAndQuotaStore(t *testing.T) {
	manager := tenant.NewTenantManager()
	acme, err := manager.Create(context.Background(), "acme", "", tenant.Quota{MaxConcurrentChanges: 1})
	require.NoError(t, err)
	ctx := tenant.ContextWithTenant(context.Background(), acme.ID)
	path := filepath.Join(t.TempDir(), "tenants.yaml")
	require.NoError(t, saveTenantRegistry(path, managerToRegistry(manager)))

	base, err := state.NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "serve.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })
	cfg := &config.Config{Tenant: config.TenantConfig{Enabled: true}}
	credentials := []leveegrpc.TokenIdentity{{Token: "tenant-token", Tenant: acme.ID}}
	runEvents := wiring.NewRunEventStore(base)
	store, guard, err := wireServeTenancy(runEvents, cfg, credentials, nil, manager, path)
	require.NoError(t, err)
	require.NotNil(t, guard)

	for _, id := range []string{"one", "two"} {
		require.NoError(t, store.CreateRun(ctx, &state.Run{ID: id, Status: runstatus.StatusApproved}))
	}
	now := time.Now().UTC()
	ok, err := store.UpdateRunStatusIf(ctx, "one", runstatus.StatusApproved, runstatus.StatusRunning, now)
	require.NoError(t, err)
	require.True(t, ok)

	registry := managerToRegistry(manager)
	registry.Tenants[0].Status = "suspended"
	registry.Tenants[0].MaxConcurrentChanges = 2
	require.NoError(t, saveTenantRegistry(path, registry))
	future := time.Now().UTC().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, future, future))

	called := false
	_, err = guard.UnaryServerInterceptor()(ctx, nil, &ggrpc.UnaryServerInfo{FullMethod: "/levee.ChangeService/GetChange"},
		func(context.Context, any) (any, error) {
			called = true
			return nil, nil
		})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.False(t, called)

	ok, err = store.UpdateRunStatusIf(ctx, "one", runstatus.StatusRunning, runstatus.StatusCompleted, now)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = store.UpdateRunStatusIf(ctx, "two", runstatus.StatusApproved, runstatus.StatusRunning, now)
	require.NoError(t, err, "the scoped store must use the guard's reloaded quota manager")
	assert.True(t, ok)

	require.NoError(t, store.CreateRun(ctx, &state.Run{ID: "three", Status: runstatus.StatusPaused}))
	ok, err = store.UpdateRunStatusIf(ctx, "two", runstatus.StatusRunning, runstatus.StatusCompleted, now)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, store.CreateRun(ctx, &state.Run{ID: "four", Status: runstatus.StatusApproved}))
	ok, err = store.UpdateRunStatusIf(ctx, "four", runstatus.StatusApproved, runstatus.StatusRunning, now)
	require.NoError(t, err)
	require.True(t, ok)
	quota, err := manager.QuotaManager().GetQuota(acme.ID)
	require.NoError(t, err)
	require.Equal(t, 2, quota.MaxConcurrentChanges)
	for _, id := range []string{"one", "two", "four"} {
		run, err := base.GetRun(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, run)
		require.Equal(t, acme.ID, run.TenantID)
		if id == "four" {
			require.Equal(t, runstatus.StatusRunning, run.Status)
		} else {
			require.Equal(t, runstatus.StatusCompleted, run.Status)
		}
	}
	require.NoError(t, store.CreateRun(ctx, &state.Run{ID: "five", Status: runstatus.StatusApproved}))
	ok, err = store.UpdateRunStatusIf(ctx, "five", runstatus.StatusApproved, runstatus.StatusRunning, now)
	require.NoError(t, err)
	require.True(t, ok)
	three, err := store.GetRun(ctx, "three")
	require.NoError(t, err)
	require.NotNil(t, three)
	require.Equal(t, runstatus.StatusPaused, three.Status)
	require.Equal(t, acme.ID, three.TenantID)
	three.Status = runstatus.StatusRunning
	three.UpdatedAt = now
	err = store.UpdateRun(ctx, three)
	assert.ErrorIs(t, err, tenant.ErrQuotaExceeded, "the event decorator must not hide quota admission from full-row resume")
	unchanged, err := base.GetRun(ctx, "three")
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusPaused, unchanged.Status)
}
