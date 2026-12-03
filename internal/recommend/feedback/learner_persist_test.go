// learner_persist_test.go — the two closes of the roadmap's feedback
// residual: the PatternID stamp used to land on a copy nobody could read
// back, and the learner forgot everything on restart.
package feedback

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/recommend"
)

// TestRecordAndLearn_StampedCandidateIDIsReadable is the regression net for
// the copy-vs-pointer defect: Record used to store a value copy and return
// a pointer to the LOCAL copy, so Learn wrote its stamp into a record that
// GetRecord/ListRecords could never show. The stored record must carry the
// CandidateID.
func TestRecordAndLearn_StampedCandidateIDIsReadable(t *testing.T) {
	l := newTestLearner(t)

	rec, err := l.RecordAndLearn(sampleOutcome(true))
	require.NoError(t, err)
	require.NotEmpty(t, rec.CandidateID, "Learn must stamp the record it returns")
	assert.Empty(t, rec.PatternID, "a pending candidate is not a live pattern")

	got, err := l.GetRecord(rec.ID)
	require.NoError(t, err)
	assert.Equal(t, rec.CandidateID, got.CandidateID,
		"the STORED record must carry the CandidateID — Learn's stamp used to land on a copy")

	listed := l.ListRecords(10)
	require.Len(t, listed, 1)
	assert.Equal(t, rec.CandidateID, listed[0].CandidateID)
}

// TestFeedbackLearner_PersistsAcrossRestart closes "进程重启即失忆": a
// published candidate, its records, and its live pattern must survive a
// restart. A pending candidate must survive too, without becoming live.
func TestFeedbackLearner_PersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feedback.json")

	kb1 := recommend.NewKnowledgeBase()
	l1 := NewFeedbackLearner(FeedbackLearnerConfig{KnowledgeBase: kb1, PersistPath: path})
	rec, err := l1.RecordAndLearn(FixOutcome{
		Target: "checkout-api", Symptoms: "connection refused", RootCause: "runaway cron",
		FixAction: "kill stray cron job", Success: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, rec.CandidateID)
	require.FileExists(t, path, "a successful RecordAndLearn must write the snapshot")

	// A pending candidate must not participate in matching.
	matches, err := kb1.MatchPatterns("runaway cron", nil, nil)
	require.NoError(t, err)
	assert.Empty(t, matches, "an unpublished candidate must not be live knowledge")

	published, err := l1.PublishCandidate(rec.CandidateID, "alice", "reviewed lab evidence", 0)
	require.NoError(t, err)
	require.Equal(t, CandidatePublished, published.Status)

	// Restart: a fresh learner (and a fresh KB, as after a process boot)
	// over the same file must come back with the published knowledge.
	kb2 := recommend.NewKnowledgeBase()
	l2 := NewFeedbackLearner(FeedbackLearnerConfig{KnowledgeBase: kb2, PersistPath: path})

	stats := l2.GetStats()
	assert.Equal(t, 1, stats.TotalRecords, "records must survive the restart")
	assert.Equal(t, 1, stats.PublishedCandidates)
	assert.Equal(t, 0, stats.PendingCandidates)

	patterns := l2.ExportPatterns()
	require.Len(t, patterns, 1, "the published pattern must survive the restart")

	matches, err = kb2.MatchPatterns("runaway cron", nil, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, matches, "the shared knowledge base must be refilled with published knowledge")

	// The record's stamped CandidateID round-trips too.
	got, err := l2.GetRecord(rec.ID)
	require.NoError(t, err)
	assert.Equal(t, rec.CandidateID, got.CandidateID)
}

// TestFeedbackLearner_LegacySnapshotIsQuarantined closes the upgrade path:
// version-1 snapshots wrote every learned pattern straight into the live
// catalogue. Loading one must turn those patterns into pending candidates,
// not silently keep them live.
func TestFeedbackLearner_LegacySnapshotIsQuarantined(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feedback.json")
	legacy := `{
	  "records": [],
	  "stats": {},
	  "patterns": {"legacy-p1": {"id":"legacy-p1","name":"old fix","condition":"old root","fix":"restart","risk_level":"medium","tags":["svc"]}},
	  "incidents": {"legacy-p1": {"id":"legacy-p1","title":"old root on svc","root_cause":"old root","resolution":"restart","tags":["svc"],"severity":"warning","occurrences":1}}
	}`
	require.NoError(t, os.WriteFile(path, []byte(legacy), 0o600))

	kb := recommend.NewKnowledgeBase()
	l := NewFeedbackLearner(FeedbackLearnerConfig{KnowledgeBase: kb, PersistPath: path})

	matches, err := kb.MatchPatterns("old root", nil, nil)
	require.NoError(t, err)
	assert.Empty(t, matches, "pre-curation patterns must not stay live")
	assert.Empty(t, l.ExportPatterns())

	candidates := l.ListCandidates(CandidatePending)
	require.Len(t, candidates, 1)
	assert.True(t, candidates[0].Legacy)
	assert.Equal(t, "legacy-p1", candidates[0].ID)

	// Curation can still turn it into live knowledge.
	_, err = l.PublishCandidate("legacy-p1", "alice", "reviewed legacy pattern", 0)
	require.NoError(t, err)
	matches, err = kb.MatchPatterns("old root", nil, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, matches, "a reviewed legacy candidate can be published")
}

// TestFeedbackLearner_NonPublishedStatesStayOfflineAfterRestart is the
// reverse-direction guard: pending, rejected and rolled-back candidates must
// retain their state and history without ever being restored as live patterns.
func TestFeedbackLearner_NonPublishedStatesStayOfflineAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feedback.json")
	kb1 := recommend.NewKnowledgeBase()
	l1 := NewFeedbackLearner(FeedbackLearnerConfig{KnowledgeBase: kb1, PersistPath: path})
	outcome := func(root string) FixOutcome {
		o := sampleOutcome(true)
		o.RootCause = root
		return o
	}

	pending, err := l1.RecordAndLearn(outcome("pending-root"))
	require.NoError(t, err)
	rejected, err := l1.RecordAndLearn(outcome("rejected-root"))
	require.NoError(t, err)
	_, err = l1.RejectCandidate(rejected.CandidateID, "alice", "not applicable", 0)
	require.NoError(t, err)
	rolled, err := l1.RecordAndLearn(outcome("rolled-root"))
	require.NoError(t, err)
	_, err = l1.PublishCandidate(rolled.CandidateID, "alice", "publish", 0)
	require.NoError(t, err)
	_, err = l1.RollbackCandidate(rolled.CandidateID, "bob", "rollback", 1)
	require.NoError(t, err)
	live, err := l1.RecordAndLearn(outcome("live-root"))
	require.NoError(t, err)
	_, err = l1.PublishCandidate(live.CandidateID, "alice", "control", 0)
	require.NoError(t, err)

	kb2 := recommend.NewKnowledgeBase()
	l2 := NewFeedbackLearner(FeedbackLearnerConfig{KnowledgeBase: kb2, PersistPath: path})
	for _, tc := range []struct {
		name   string
		root   string
		id     string
		status CandidateStatus
		live   bool
	}{
		{name: "pending", root: "pending-root", id: pending.CandidateID, status: CandidatePending},
		{name: "rejected", root: "rejected-root", id: rejected.CandidateID, status: CandidateRejected},
		{name: "rolled_back", root: "rolled-root", id: rolled.CandidateID, status: CandidateRolledBack},
		{name: "published control", root: "live-root", id: live.CandidateID, status: CandidatePublished, live: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matches, err := kb2.MatchPatterns(tc.root, nil, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.live, len(matches) > 0, "live state after restart")
			got, err := l2.GetCandidate(tc.id)
			require.NoError(t, err)
			assert.Equal(t, tc.status, got.Status)
		})
	}
	rolledGot, err := l2.GetCandidate(rolled.CandidateID)
	require.NoError(t, err)
	assert.Equal(t, 1, rolledGot.Version)
	assert.Len(t, rolledGot.History, 2, "rollback history must survive restart")
}

// TestFeedbackLearner_CorruptSnapshotStartsFresh pins the best-effort load
// contract: a corrupt snapshot must not fail construction (the learner is
// auxiliary learning state, never the system of record).
func TestFeedbackLearner_CorruptSnapshotStartsFresh(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feedback.json")
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))

	l := NewFeedbackLearner(FeedbackLearnerConfig{
		KnowledgeBase: recommend.NewKnowledgeBase(),
		PersistPath:   path,
	})
	assert.Equal(t, 0, l.GetStats().TotalRecords, "a corrupt snapshot must start fresh, not crash")
}

// TestFeedbackLearner_NoPersistPathStaysInMemory pins the previous
// behaviour for callers that never opt in.
func TestFeedbackLearner_NoPersistPathStaysInMemory(t *testing.T) {
	l := newTestLearner(t)
	_, err := l.RecordAndLearn(sampleOutcome(true))
	require.NoError(t, err)
	assert.Equal(t, 1, l.GetStats().TotalRecords)
}
