package grpc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"
)

// The serving store in multi-tenant mode is the tenant-enforcing TenantStore.
// The resolution outbox sweep is a background loop with no request tenant:
// before this fix the sweep failed the type assertion on the wrapper (or, once
// forwarded, failed closed on the missing tenant on every mark). The sweep must
// go through the underlying store so it still delivers and settles rows.
func TestSweepResolutionOutboxWorksThroughTenantWrapper(t *testing.T) {
	svc, rec := newResolutionOutboxFixture(t)
	raw := svc.store
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{BaseURL: srv.URL, APIKey: "k"}))

	due := *rec
	due.TenantID = "acme"
	require.NotEmpty(t, due.IdempotencyKey)
	due.NextAttemptAt = time.Now().UTC().Add(-time.Minute)
	rawOutbox := raw.(state.ChangeResolutionOutboxStore)
	require.NoError(t, rawOutbox.EnqueueChangeResolution(context.Background(), &due))

	// Simulate the multi-tenant serving composition: TenantStore over the raw store.
	svc.store = tenant.NewTenantStore(raw, tenant.NewResolver(true), nil)

	delivered := svc.SweepResolutionOutbox(context.Background())
	assert.Equal(t, 1, delivered, "sweep must settle the due row without a request tenant")
	assert.Equal(t, int32(1), hits.Load())

	got, err := rawOutbox.GetChangeResolution(context.Background(), "acme", due.IdempotencyKey)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, state.OutboxStatusDelivered, got.Status)
}
