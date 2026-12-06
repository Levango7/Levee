package feedback

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/recommend"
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

	published, err := l.PublishCandidate(c.ID, "alice", "lab run reproduced", 0)
	require.NoError(t, err)
	assert.Equal(t, CandidatePublished, published.Status)
	assert.Equal(t, 1, published.Version)
	assert.NotNil(t, published.PublishedAt)
	assert.Equal(t, "alice", published.Decision.Actor)
	assert.Len(t, published.History, 1)

	matches, err := l.kb.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, matches)

	rolled, err := l.RollbackCandidate(c.ID, "bob", "regression found", 1)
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

	republished, err := l.PublishCandidate(c.ID, "carol", "fixed applicability", 1)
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

	rejected, err := l.RejectCandidate(c.ID, "alice", "not enough evidence", 0)
	require.NoError(t, err)
	assert.Equal(t, CandidateRejected, rejected.Status)
	assert.Equal(t, CandidateActionReject, rejected.Decision.Action)
	assert.Empty(t, l.ExportPatterns())

	_, err = l.PublishCandidate(c.ID, "alice", "try anyway", 0)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrCandidateInvalidState))
}

func TestCandidateLifecycle_RequiresHumanActor(t *testing.T) {
	l := newTestLearner(t)
	c := pendingCandidate(t, l)

	for _, actor := range []string{"", "  ", "service:opsmesh", "service:agent"} {
		_, err := l.PublishCandidate(c.ID, actor, "automated", 0)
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

	_, err = l.RejectCandidate("missing", "alice", "", 0)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrCandidateNotFound))

	_, err = l.RollbackCandidate(c.ID, "alice", "never published", 0)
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

func TestCandidateLifecycle_StaleVersionCannotOverrideNewerDecision(t *testing.T) {
	l := newTestLearner(t)
	c := pendingCandidate(t, l)

	_, err := l.PublishCandidate(c.ID, "alice", "v1", 0)
	require.NoError(t, err)
	_, err = l.RollbackCandidate(c.ID, "alice", "rollback v1", 1)
	require.NoError(t, err)
	republished, err := l.PublishCandidate(c.ID, "alice", "v2", 1)
	require.NoError(t, err)
	require.Equal(t, 2, republished.Version)

	// A delayed rollback based on v1 must not remove the newer v2.
	_, err = l.RollbackCandidate(c.ID, "bob", "stale rollback", 1)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrCandidateVersionConflict))
	got, err := l.GetCandidate(c.ID)
	require.NoError(t, err)
	assert.Equal(t, CandidatePublished, got.Status)
	assert.Equal(t, 2, got.Version)
	assert.Len(t, got.History, 3, "a stale decision must not append history")
	matches, err := l.kb.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, matches, "a stale rollback must not remove live v2 knowledge")
}

func TestCandidateDecision_PublishPersistenceFailureCompensates(t *testing.T) {
	l := newTestLearner(t)
	c := pendingCandidate(t, l)
	l.persistPath = filepath.Join(t.TempDir(), "missing", "feedback.json")

	_, err := l.PublishCandidate(c.ID, "alice", "disk must fail", 0)
	require.Error(t, err)
	got, getErr := l.GetCandidate(c.ID)
	require.NoError(t, getErr)
	assert.Equal(t, CandidatePending, got.Status)
	assert.Equal(t, 0, got.Version)
	assert.Empty(t, got.History)
	assert.Empty(t, l.ExportPatterns())
	matches, matchErr := l.kb.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, matchErr)
	assert.Empty(t, matches, "an unpersisted publish must not remain live in memory")
}

func TestCandidateDecision_RejectPersistenceFailureCompensates(t *testing.T) {
	l := newTestLearner(t)
	c := pendingCandidate(t, l)
	l.persistPath = filepath.Join(t.TempDir(), "missing", "feedback.json")

	_, err := l.RejectCandidate(c.ID, "alice", "disk must fail", 0)
	require.Error(t, err)
	got, getErr := l.GetCandidate(c.ID)
	require.NoError(t, getErr)
	assert.Equal(t, CandidatePending, got.Status)
	assert.Empty(t, got.History)
}

func TestCandidateDecision_RollbackPersistenceFailureCompensates(t *testing.T) {
	l := newTestLearner(t)
	c := pendingCandidate(t, l)
	goodPath := filepath.Join(t.TempDir(), "feedback.json")
	l.persistPath = goodPath
	_, err := l.PublishCandidate(c.ID, "alice", "publish v1", 0)
	require.NoError(t, err)

	// The rollback cannot be reported when its snapshot cannot be written.
	l.persistPath = filepath.Join(t.TempDir(), "missing", "feedback.json")
	_, err = l.RollbackCandidate(c.ID, "bob", "disk must fail", 1)
	require.Error(t, err)
	got, getErr := l.GetCandidate(c.ID)
	require.NoError(t, getErr)
	assert.Equal(t, CandidatePublished, got.Status)
	assert.Equal(t, 1, got.Version)
	assert.Len(t, got.History, 1)
	matches, matchErr := l.kb.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, matchErr)
	assert.NotEmpty(t, matches, "an unpersisted rollback must remain live, matching the last durable state")

	// Once storage is healthy, the same expected version can be retried. A
	// restart must not resurrect the rolled-back knowledge.
	l.persistPath = goodPath
	_, err = l.RollbackCandidate(c.ID, "bob", "retry rollback", 1)
	require.NoError(t, err)
	kb2 := recommend.NewKnowledgeBase()
	l2 := NewFeedbackLearner(FeedbackLearnerConfig{KnowledgeBase: kb2, PersistPath: goodPath})
	matches, matchErr = kb2.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, matchErr)
	assert.Empty(t, matches, "a durable rollback must stay rolled back after restart")
	assert.Equal(t, 1, l2.GetStats().RolledBackCandidates)
}
