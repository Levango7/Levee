package tenant

// The serve composition wraps the store in TenantStore whenever tenancy is on.
// The AI governance snapshot must survive that wrapper: without the forward the
// manifest capability disappears, the intake silently skips writing the
// snapshot and the apply gate fails open.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/state"
)

func TestTenantStoreScopesAIProposalManifests(t *testing.T) {
	s, _ := newTenantStore(t, true)
	ctx := asACME(context.Background())

	m := &state.AIProposalManifest{
		ProposalID: "p-1", Revision: 1, ChangeID: "run-1",
		PlanHash: "plan-1", ManifestDigest: "digest-1", MinApprovers: 2,
	}
	require.NoError(t, s.PutAIProposalManifest(ctx, m), "tenant is taken from the context")
	assert.Equal(t, "acme", m.TenantID, "Put must stamp the resolved tenant")

	got, err := s.GetAIProposalManifest(ctx, "acme", "p-1", 1)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "digest-1", got.ManifestDigest)

	_, err = s.GetAIProposalManifest(ctx, "globex", "p-1", 1)
	assert.ErrorIs(t, err, ErrCrossTenantAccess, "a caller cannot name another tenant")

	globexCtx := asGlobex(context.Background())
	other, err := s.GetAIProposalManifest(globexCtx, "", "p-1", 1)
	require.NoError(t, err)
	assert.Nil(t, other, "another tenant's view must be empty")

	list, err := s.ListAIProposalManifestsForChange(ctx, "acme", "run-1")
	require.NoError(t, err)
	require.Len(t, list, 1)

	foreign := &state.AIProposalManifest{
		TenantID: "globex", ProposalID: "p-2", Revision: 1, ChangeID: "run-2",
		PlanHash: "plan-2", ManifestDigest: "digest-2", MinApprovers: 1,
	}
	assert.ErrorIs(t, s.PutAIProposalManifest(ctx, foreign), ErrCrossTenantAccess)
}
