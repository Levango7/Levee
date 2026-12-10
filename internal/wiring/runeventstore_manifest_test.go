package wiring

// Serve wires ChangeService with a RunEventStore decorator. The decorator must
// forward the AI governance-snapshot capability; otherwise the manifest write
// and the apply gate both disappear behind a failed type assertion and fail
// open. These tests drive a real SQLite backend through the decorator.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"
)

func TestRunEventStoreForwardsAIProposalManifests(t *testing.T) {
	ctx := context.Background()
	base, err := state.NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "runevent-manifest.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })
	wrapped := NewRunEventStore(base)

	m := &state.AIProposalManifest{
		TenantID: "acme", ProposalID: "p-1", Revision: 1, ChangeID: "run-1",
		PlanHash: "plan-1", ManifestDigest: "digest-1", MinApprovers: 2,
	}
	require.NoError(t, wrapped.PutAIProposalManifest(ctx, m))

	got, err := wrapped.GetAIProposalManifest(ctx, "acme", "p-1", 1)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "digest-1", got.ManifestDigest)

	list, err := wrapped.ListAIProposalManifestsForChange(ctx, "acme", "run-1")
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "p-1", list[0].ProposalID)
}

// The serve composition is tenant.TenantStore(runEventStore(sqlite)) when
// tenancy is on and runEventStore(sqlite) when it is off. Both layers must
// forward the manifest capability or the production gate is inert.
func TestServeStoreCompositionForwardsAIProposalManifests(t *testing.T) {
	raw, err := state.NewSQLiteStore(context.Background(), filepath.Join(t.TempDir(), "serve-compose.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })

	svcStore := tenant.NewTenantStore(NewRunEventStore(raw), tenant.NewResolver(true), nil)
	ctx := tenant.ContextWithTenant(context.Background(), "acme")
	m := &state.AIProposalManifest{
		ProposalID: "p-2", Revision: 1, ChangeID: "run-2",
		PlanHash: "plan-2", ManifestDigest: "digest-2", MinApprovers: 2,
	}
	require.NoError(t, svcStore.PutAIProposalManifest(ctx, m))

	got, err := svcStore.GetAIProposalManifest(ctx, "acme", "p-2", 1)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "digest-2", got.ManifestDigest)
}
