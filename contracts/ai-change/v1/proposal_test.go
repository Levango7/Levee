package aichange

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var proposalFixtureTime = time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)

func officialProposalJSON(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("examples/change-proposal.json")
	require.NoError(t, err)
	return raw
}

func officialProposal(t *testing.T) *ChangeProposal {
	t.Helper()
	proposal, err := ParseChangeProposalForLEVEE(officialProposalJSON(t), proposalFixtureTime)
	require.NoError(t, err)
	return proposal
}

func proposalMutation(t *testing.T, mutate func(map[string]interface{})) []byte {
	t.Helper()
	var value map[string]interface{}
	require.NoError(t, json.Unmarshal(officialProposalJSON(t), &value))
	mutate(value)
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return raw
}

func TestOfficialProposalIsValidAndHasStableDigest(t *testing.T) {
	proposal := officialProposal(t)
	assert.Equal(t, RouteLEVEE, proposal.RoutingContext.Route)
	assert.Equal(t, "high", proposal.RoutingContext.RiskFloor)
	assert.NotNil(t, proposal.Inference.ModelConfidence)
	digest, err := proposal.Digest()
	require.NoError(t, err)
	assert.Equal(t, "a8c4f6db5dd3fc42b75ac8919553945d28e3397e1b8bae6e2b306432e03ce22e", digest)
}

func TestProposalDigestUsesJCSNumbersAndKeyOrder(t *testing.T) {
	raw := bytes.Replace(officialProposalJSON(t), []byte(`"model_confidence": 0.72`), []byte(`"model_confidence": 0.720`), 1)
	require.NotEqual(t, officialProposalJSON(t), raw)
	first, err := ParseChangeProposal(raw, proposalFixtureTime)
	require.NoError(t, err)
	second := officialProposal(t)
	firstDigest, err := first.Digest()
	require.NoError(t, err)
	secondDigest, err := second.Digest()
	require.NoError(t, err)
	assert.Equal(t, secondDigest, firstDigest)
}

func TestProposalRejectsRevisionTargetAndRouteViolations(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]interface{})
	}{
		{"missing previous revision", func(value map[string]interface{}) {
			value["revision"] = 2
		}},
		{"duplicate target", func(value map[string]interface{}) {
			scope := value["target_scope"].(map[string]interface{})
			target := scope["targets"].([]interface{})[0]
			scope["targets"] = append(scope["targets"].([]interface{}), target)
		}},
		{"environment mismatch", func(value map[string]interface{}) {
			scope := value["target_scope"].(map[string]interface{})
			target := scope["targets"].([]interface{})[0].(map[string]interface{})
			target["environment"] = "dev"
		}},
		{"local route to LEVEE", func(value map[string]interface{}) {
			value["routing_context"].(map[string]interface{})["route"] = RouteOpsMeshLocal
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseChangeProposalForLEVEE(proposalMutation(t, tc.mutate), proposalFixtureTime)
			assert.True(t, errors.Is(err, ErrProposalSemantic), "got %v", err)
		})
	}
}

func TestProposalAndEvidenceExpiryAreDistinct(t *testing.T) {
	_, err := ParseChangeProposal(officialProposalJSON(t), time.Date(2026, 11, 30, 9, 0, 1, 0, time.UTC))
	assert.ErrorIs(t, err, ErrProposalExpired)
	_, err = ParseChangeProposal(officialProposalJSON(t), time.Date(2026, 11, 30, 8, 30, 0, 0, time.UTC))
	assert.ErrorIs(t, err, ErrEvidenceExpired)
}

func TestProposalRejectsUnknownDuplicateAndCredentialMaterial(t *testing.T) {
	unknown := proposalMutation(t, func(value map[string]interface{}) {
		value["inference"].(map[string]interface{})["unexpected"] = true
	})
	_, err := ParseChangeProposal(unknown, proposalFixtureTime)
	assert.ErrorIs(t, err, ErrInvalidProposal)

	duplicate := bytes.Replace(officialProposalJSON(t), []byte(`"revision": 1,`), []byte(`"revision": 1, "revision": 2,`), 1)
	_, err = ParseChangeProposal(duplicate, proposalFixtureTime)
	assert.ErrorIs(t, err, ErrInvalidProposal)

	withDSN := proposalMutation(t, func(value map[string]interface{}) {
		value["proposed_change"].(map[string]interface{})["workflow_draft"] = "mysql://replica:secret-password@db03.prod.internal:3306/orders"
	})
	_, err = ParseChangeProposal(withDSN, proposalFixtureTime)
	assert.ErrorIs(t, err, ErrProposalSecret)

	withPrivateKey := proposalMutation(t, func(value map[string]interface{}) {
		value["proposed_change"].(map[string]interface{})["rollback_draft"] = "-----BEGIN PRIVATE KEY-----\nnot-a-real-key\n-----END PRIVATE KEY-----"
	})
	_, err = ParseChangeProposal(withPrivateKey, proposalFixtureTime)
	assert.ErrorIs(t, err, ErrProposalSecret)

	withSensitiveKey := proposalMutation(t, func(value map[string]interface{}) {
		target := value["target_scope"].(map[string]interface{})["targets"].([]interface{})[0].(map[string]interface{})
		target["labels"].(map[string]interface{})["db_password"] = "not-allowed"
	})
	_, err = ParseChangeProposal(withSensitiveKey, proposalFixtureTime)
	assert.ErrorIs(t, err, ErrProposalSecret)

	withCLIPassword := proposalMutation(t, func(value map[string]interface{}) {
		value["proposed_change"].(map[string]interface{})["workflow_draft"] = "mysql -uroot -pS3cr3t -e 'select 1'"
	})
	_, err = ParseChangeProposal(withCLIPassword, proposalFixtureTime)
	assert.ErrorIs(t, err, ErrProposalSecret)

	withAuthHeader := proposalMutation(t, func(value map[string]interface{}) {
		value["proposed_change"].(map[string]interface{})["workflow_draft"] = `curl -H "Authorization: Bearer abc.def" https://example.invalid`
	})
	_, err = ParseChangeProposal(withAuthHeader, proposalFixtureTime)
	assert.ErrorIs(t, err, ErrProposalSecret)
}
