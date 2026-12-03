package feedback

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pendingCandidate(t *testing.T, l *FeedbackLearner) *KnowledgeCandidate {
	t.Helper()
	rec, err := l.RecordAndLearn(sampleOutcome(true))
	require.NoError(t, err)
	require.NotEmpty(t, rec.CandidateID)
	c, err := l.GetCandidate(rec.CandidateID)
	require.NoError(t, err)
	require.Equal(t, CandidatePending, c.Status)
	return c
}

func TestCandidateLifecycle_PublishRollbackRepublish(t *testing.T) {
	l := newTestLearner(t)
	c := pendingCandidate(t, l)

	assert.Equal(t, "order-service", c.Applicability.Target)
	assert.Equal(t, []string{"high RSS, GC pause > 1s"}, c.Applicability.Symptoms)
	assert.Equal(t, "heap exhaustion", c.Applicability.RootCause)

	published, err := l.PublishCandidate(c.ID, "alice", "lab run reproduced")
	require.NoError(t, err)
	assert.Equal(t, CandidatePublished, published.Status)
	assert.Equal(t, 1, published.Version)
	assert.NotNil(t, published.PublishedAt)
	assert.Equal(t, "alice", published.Decision.Actor)
	assert.Len(t, published.History, 1)

	matches, err := l.kb.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, matches)

	rolled, err := l.RollbackCandidate(c.ID, "bob", "regression found")
	require.NoError(t, err)
	assert.Equal(t, CandidateRolledBack, rolled.Status)
	assert.Equal(t, 1, rolled.Version, "rollback does not consume a new version")
	assert.NotNil(t, rolled.RolledBackAt)
	assert.Len(t, rolled.History, 2)

	matches, err = l.kb.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, err)
	assert.Empty(t, matches, "a rolled-back candidate must leave the live catalogue")
	assert.Empty(t, l.ExportPatterns())

	// The failure becomes a negative sample and the candidate can be
	// republished as version 2 after review.
	_, err = l.RecordAndLearn(FixOutcome{
		Target: "order-service", Symptoms: "heap exhaustion", RootCause: "heap exhaustion",
		FixAction: "restart", Success: false, RollbackUsed: true,
	})
	require.NoError(t, err)
	negatives := l.ListNegativeSamples(10)
	require.Len(t, negatives, 1)
	assert.True(t, negatives[0].Outcome.RollbackUsed)

	republished, err := l.PublishCandidate(c.ID, "carol", "fixed applicability")
	require.NoError(t, err)
	assert.Equal(t, CandidatePublished, republished.Status)
	assert.Equal(t, 2, republished.Version)
	assert.Len(t, republished.History, 3)
	matches, err = l.kb.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, matches)
}

func TestCandidateLifecycle_RejectIsTerminal(t *testing.T) {
	l := newTestLearner(t)
	c := pendingCandidate(t, l)

	rejected, err := l.RejectCandidate(c.ID, "alice", "not enough evidence")
	require.NoError(t, err)
	assert.Equal(t, CandidateRejected, rejected.Status)
	assert.Equal(t, CandidateActionReject, rejected.Decision.Action)
	assert.Empty(t, l.ExportPatterns())

	_, err = l.PublishCandidate(c.ID, "alice", "try anyway")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrCandidateInvalidState))
}

func TestCandidateLifecycle_RequiresHumanActor(t *testing.T) {
	l := newTestLearner(t)
	c := pendingCandidate(t, l)

	for _, actor := range []string{"", "  ", "service:opsmesh", "service:agent"} {
		_, err := l.PublishCandidate(c.ID, actor, "automated")
		require.Error(t, err, "actor %q must be refused", actor)
		assert.True(t, errors.Is(err, ErrCandidateInvalidActor))
	}
	got, err := l.GetCandidate(c.ID)
	require.NoError(t, err)
	assert.Equal(t, CandidatePending, got.Status, "a refused decision must not mutate the candidate")
}

func TestCandidateLifecycle_ErrorsAndFilters(t *testing.T) {
	l := newTestLearner(t)
	c := pendingCandidate(t, l)

	_, err := l.GetCandidate("missing")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrCandidateNotFound))

	_, err = l.RejectCandidate("missing", "alice", "")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrCandidateNotFound))

	_, err = l.RollbackCandidate(c.ID, "alice", "never published")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrCandidateInvalidState))

	assert.Len(t, l.ListCandidates(""), 1)
	assert.Len(t, l.ListCandidates(CandidatePending), 1)
	assert.Empty(t, l.ListCandidates(CandidatePublished))
	assert.Empty(t, l.ListCandidates("unknown"))
}

func TestNegativeSamples_RetainFailuresWithoutCandidates(t *testing.T) {
	l := newTestLearner(t)
	_, err := l.RecordAndLearn(FixOutcome{
		Target: "db-1", Symptoms: "lag", RootCause: "unknown", FixAction: "none",
		Success: false,
	})
	require.NoError(t, err)
	negatives := l.ListNegativeSamples(10)
	require.Len(t, negatives, 1)
	assert.False(t, negatives[0].Outcome.Success)
	assert.Empty(t, l.ListCandidates(""), "a failure alone must not create a positive candidate")
}
