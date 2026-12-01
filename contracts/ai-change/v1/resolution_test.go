package aichange

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func officialResolutionJSON(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("examples/change-resolution.json")
	require.NoError(t, err)
	return raw
}

func officialResolution(t *testing.T) *ChangeResolution {
	t.Helper()
	r, err := ParseChangeResolution(officialResolutionJSON(t))
	require.NoError(t, err)
	return r
}

func TestOfficialResolutionHasRealDigestAndLearningEvidence(t *testing.T) {
	r := officialResolution(t)
	assert.Equal(t, "3ff1e8e1a83a66a79baeef49c5161e8015b34c9ee67f83a08c42dbcc619f24bf", r.ContentDigest.Value)
	assert.True(t, r.LearningEligible)
	assert.True(t, r.Audit.Verified)
	assert.NotEmpty(t, r.Verification.Checks)
	assert.NotEmpty(t, r.EvidenceRefs)
}

func TestResolutionJCSNumberAndKeyOrderEquivalence(t *testing.T) {
	raw := bytes.Replace(officialResolutionJSON(t), []byte(`"duration_seconds": 92`), []byte(`"duration_seconds": 92.0`), 1)
	require.NotEqual(t, officialResolutionJSON(t), raw)
	_, err := ParseChangeResolution(raw)
	require.NoError(t, err)
	var value interface{}
	require.NoError(t, json.Unmarshal(raw, &value))
	reordered, err := json.Marshal(value)
	require.NoError(t, err)
	_, err = ParseChangeResolution(reordered)
	require.NoError(t, err)
}

func TestResolutionRejectsDigestAndSchemaMutations(t *testing.T) {
	drift := bytes.Replace(officialResolutionJSON(t), []byte(`"summary": "The approved`), []byte(`"summary": "Changed`), 1)
	_, err := ParseChangeResolution(drift)
	assert.ErrorIs(t, err, ErrResolutionDigest)

	duplicate := bytes.Replace(officialResolutionJSON(t), []byte(`"sequence": 1,`), []byte(`"sequence": 1, "sequence": 2,`), 1)
	_, err = ParseChangeResolution(duplicate)
	assert.ErrorIs(t, err, ErrInvalidResolution)

	nestedUnknown := bytes.Replace(officialResolutionJSON(t), []byte(`"verification": {`), []byte(`"verification": {"unexpected": true,`), 1)
	_, err = ParseChangeResolution(nestedUnknown)
	assert.ErrorIs(t, err, ErrInvalidResolution)
}

func TestFinalizeDoesNotPromoteCompletedWithoutVerification(t *testing.T) {
	r := officialResolution(t)
	r.FinalState = FinalSucceeded
	r.AlertResolution = AlertUnknown
	r.Verification = Verification{Status: VerificationUnknown, Checks: []Check{}}
	r.LearningEligible = true // producer input is not authoritative
	require.NoError(t, r.Finalize())
	assert.False(t, r.LearningEligible)
	assert.NoError(t, r.Validate())
}

func TestFailureAndRollbackOutcomesRemainDistinct(t *testing.T) {
	tests := []struct {
		name     string
		final    string
		rollback string
	}{
		{"failed", FinalFailed, RollbackNotNeeded},
		{"partial", FinalPartiallyCompleted, RollbackNotNeeded},
		{"cancelled", FinalCancelled, RollbackNotNeeded},
		{"rolled back", FinalRolledBack, RollbackSucceeded},
		{"rollback partial", FinalRolledBack, RollbackPartial},
		{"rollback failed", FinalFailed, RollbackFailed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := officialResolution(t)
			r.FinalState = tc.final
			r.AlertResolution = AlertUnknown
			r.Verification = Verification{Status: VerificationUnknown, Checks: []Check{}}
			r.Rollback.Status = tc.rollback
			r.LearningEligible = true
			require.NoError(t, r.Finalize())
			assert.False(t, r.LearningEligible)
			assert.Equal(t, tc.final, r.FinalState)
			assert.Equal(t, tc.rollback, r.Rollback.Status)
		})
	}
}

func TestSemanticValidationCannotBeBypassedByDigest(t *testing.T) {
	r := officialResolution(t)
	r.Verification.Checks = []Check{}
	r.LearningEligible = false
	require.NoError(t, r.RefreshContentDigest())
	err := r.Validate()
	assert.True(t, errors.Is(err, ErrResolutionSemantic), "got %v", err)
}
