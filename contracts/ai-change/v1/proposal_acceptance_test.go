package aichange

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProposalAcceptanceMatchesClosedSchema(t *testing.T) {
	now := time.Now().UTC()
	a := NewProposalAcceptance(&ChangeProposal{ProposalID: "proposal-1", Revision: 1},
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"tenant-a", AcceptanceDraftCreated, ApprovalPending, now)
	a.ChangeID = "run-1"
	a.PlanHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	require.NoError(t, ValidateProposalAcceptance(a))

	a.Errors = nil
	assert.Error(t, ValidateProposalAcceptance(a), "errors is a required array, never null")
	a.Errors = []ErrorItem{}

	bad := *a
	bad.State = AcceptanceNeedsRepair
	bad.Errors = nil
	assert.Error(t, ValidateProposalAcceptance(&bad), "needs_repair must carry at least one error")

	a.State = AcceptanceNeedsRepair
	a.Errors = []ErrorItem{{Code: "plan_failed", Message: "no plan", Retryable: false}}
	require.NoError(t, ValidateProposalAcceptance(a))
}

func TestProposalAcceptanceManifestRequiresPlanAndChange(t *testing.T) {
	a := NewProposalAcceptance(&ChangeProposal{ProposalID: "proposal-1", Revision: 1},
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"tenant-a", AcceptanceAwaitingApproval, ApprovalPending, time.Now().UTC())
	digest := Digest{Alg: "sha256", Value: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}
	a.ManifestDigest = &digest
	assert.Error(t, ValidateProposalAcceptance(a), "manifest_digest without change_id/plan_hash must be refused")

	a.ChangeID = "run-1"
	a.PlanHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	require.NoError(t, ValidateProposalAcceptance(a))
}
