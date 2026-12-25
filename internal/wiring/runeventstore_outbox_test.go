package wiring

// Serve wires ChangeService with a RunEventStore decorator (and, with tenancy
// on, a TenantStore around it). ChangeService discovers the durable
// ChangeResolution outbox by type assertion on the serving store. A wrapper
// that does not forward the capability silently degrades every terminal
// AI-proposed change to inline delivery and makes the crash-recovery sweep
// see zero rows — invisibly, because raw-store unit tests still pass.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"
)

func outboxRecord(tenantID, key string) *state.ChangeResolutionOutboxRecord {
	now := time.Now().UTC()
	return &state.ChangeResolutionOutboxRecord{
		TenantID:       tenantID,
		IdempotencyKey: key,
		RunID:          "run-" + key,
		AlertID:        "alert-" + key,
		ResolutionID:   "res-" + key,
		PayloadJSON:    `{"resolution_id":"res-` + key + `"}`,
		ContentDigest:  "digest-" + key,
		NextAttemptAt:  now,
		CreatedAt:      now,
	}
}

func TestRunEventStoreForwardsChangeResolutionOutbox(t *testing.T) {
	ctx := context.Background()
	base, err := state.NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "runevent-outbox.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })
	wrapped := NewRunEventStore(base)

	rec := outboxRecord("acme", "evt-1")
	require.NoError(t, wrapped.EnqueueChangeResolution(ctx, rec))

	got, err := wrapped.GetChangeResolution(ctx, "acme", "evt-1")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "res-evt-1", got.ResolutionID)

	pending, err := wrapped.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)

	ok, err := wrapped.MarkChangeResolutionDelivered(ctx, "acme", "evt-1", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)

	got, err = wrapped.GetChangeResolution(ctx, "acme", "evt-1")
	require.NoError(t, err)
	assert.Equal(t, state.OutboxStatusDelivered, got.Status)
}

// The serve composition for tenancy is tenant.TenantStore(runEventStore(sqlite)).
// Both layers must forward the outbox capability; enqueue/get/mark stay tenant
// scoped, while the pending list is the cross-tenant sweep channel.
func TestServeStoreCompositionForwardsChangeResolutionOutbox(t *testing.T) {
	raw, err := state.NewSQLiteStore(context.Background(), filepath.Join(t.TempDir(), "serve-compose-outbox.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })

	svcStore := tenant.NewTenantStore(NewRunEventStore(raw), tenant.NewResolver(true), nil)
	acme := tenant.ContextWithTenant(context.Background(), "acme")
	globex := tenant.ContextWithTenant(context.Background(), "globex")

	rec := outboxRecord("acme", "compose-1")
	require.NoError(t, svcStore.EnqueueChangeResolution(acme, rec))

	got, err := svcStore.GetChangeResolution(acme, "", "compose-1")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "acme", got.TenantID)

	// Cross-tenant argument is refused; a different tenant's context cannot read it.
	_, err = svcStore.GetChangeResolution(acme, "globex", "compose-1")
	require.Error(t, err)
	assert.True(t, errors.Is(err, tenant.ErrCrossTenantAccess))
	_, err = svcStore.GetChangeResolution(globex, "acme", "compose-1")
	require.Error(t, err)
	assert.True(t, errors.Is(err, tenant.ErrCrossTenantAccess))

	// The pending sweep channel is platform-scoped: a root context (the sweep
	// loop carries no request tenant) still sees the row.
	pending, err := svcStore.PendingChangeResolutions(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)

	ok, err := svcStore.MarkChangeResolutionDelivered(acme, "", "compose-1", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
}
