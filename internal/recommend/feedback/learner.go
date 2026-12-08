// learner.go implements the FeedbackLearner that consumes FixOutcome records,
// persists them as FeedbackRecords, and distils them into KnowledgeBase
// entries.
//
// The learner keeps two indexes alongside the raw record list:
//
//   - stats:    per-PatternID aggregate counters (uses / successes / failures).
//   - patterns: the FixPattern values that the learner itself synthesised
//               from successful outcomes, keyed by PatternID. Patterns that
//               were supplied by the caller (record.PatternID already set)
//               are NOT inserted here; they are assumed to live in the
//               KnowledgeBase already.
//
// All public methods take the write lock when mutating and the read lock when
// reading. The learner never panics; validation errors are returned through
// error returns.

package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/recommend"
	"github.com/nexus/levee/internal/state"
)

// --- Sentinel errors ---------------------------------------------------------

var (
	// ErrEmptyTarget is returned when Record is called with an outcome
	// whose Target is empty.
	ErrEmptyTarget = errors.New("feedback: empty target")
	// ErrEmptyFixAction is returned when Record is called with an
	// outcome whose FixAction is empty.
	ErrEmptyFixAction = errors.New("feedback: empty fix action")
	// ErrRecordNotFound is returned when GetRecord is called with an
	// ID that is not present.
	ErrRecordNotFound = errors.New("feedback: record not found")
)

// --- Limits ------------------------------------------------------------------

const (
	// maxTopPatterns is the maximum number of PatternStat entries
	// returned in LearningStats.TopPatterns.
	maxTopPatterns = 10
	// maxRecentRecords is the maximum number of FeedbackRecord
	// entries returned in LearningStats.RecentRecords.
	maxRecentRecords = 10
	// maxListRecords is the default cap on ListRecords when the
	// caller passes a non-positive limit.
	maxListRecords = 100
)

// --- FeedbackLearner ---------------------------------------------------------

// FeedbackLearner consumes FixOutcome records, persists them as
// FeedbackRecords, and feeds the learned patterns back into a
// recommend.KnowledgeBase.
//
// A FeedbackLearner is safe for concurrent use by any number of goroutines.
// The zero value is not usable; callers must use NewFeedbackLearner.
type FeedbackLearner struct {
	kb *recommend.KnowledgeBase
	// records holds POINTERS: Learn stamps PatternID onto the stored record,
	// so the record returned by Record must be the stored element itself.
	// (It used to store a value copy and return a pointer to the local copy —
	// Learn wrote the PatternID into a record nobody could read back, and
	// GetRecord/ListRecords served records with a permanently empty
	// PatternID.)
	records []*FeedbackRecord
	// stats aggregates per-pattern counters. The key is PatternID.
	stats map[string]*PatternStat
	// patterns stores the FixPattern values that the learner
	// synthesised from successful outcomes, keyed by PatternID. It
	// is the source for ExportPatterns.
	patterns map[string]recommend.FixPattern
	// incidents stores the HistoricalIncident values synthesised alongside
	// the patterns — the other half of what Learn feeds the knowledge base,
	// and without which a restart would lose the incident-side matches.
	incidents map[string]recommend.HistoricalIncident
	// candidates stores every candidate produced by a successful outcome,
	// including rejected and rolled-back ones. Only published candidates are
	// copied into patterns/incidents and the live KnowledgeBase.
	candidates map[string]*KnowledgeCandidate
	// auditStore, when non-nil, receives an audit row for every curation
	// decision (publish / reject / rollback). The JSON snapshot records WHAT
	// was decided but carries no hash, so a snapshot alone cannot answer
	// "who changed this, and when" to a reader who suspects tampering --
	// the roadmap registered exactly that gap ("尚未接入防篡改审计哈希链").
	// Wiring decisions into the WORM audit chain means every curation now
	// leaves a hash-chained row next to the snapshot.
	auditStore state.Store
	// lastAuditErr holds the most recent audit-write failure. A failure never
	// blocks the decision (audit.Record is non-fatal for the same reason),
	// but it must stay visible: an unrecorded curation is exactly the state
	// the chain exists to prevent, so the caller and the UI need to see it.
	lastAuditErr error
	// persistPath is the JSON snapshot file. Empty disables persistence
	// (the learner stays an in-memory object, useful for tests).
	persistPath string
	mu          sync.RWMutex
	log         *slog.Logger
}

// FeedbackLearnerConfig is the configuration for NewFeedbackLearner.
type FeedbackLearnerConfig struct {
	// KnowledgeBase is the target knowledge base that the learner
	// feeds new patterns and incidents into. It must be non-nil.
	KnowledgeBase *recommend.KnowledgeBase

	// Logger is the optional structured logger. When nil the
	// package-level singleton logger is used.
	Logger *slog.Logger

	// PersistPath is the optional JSON snapshot path. When non-empty the
	// learner loads existing state at construction (a missing file is a
	// fresh start, not an error) and writes a snapshot after every
	// successful Record / Learn, so a restart no longer forgets every
	// learned pattern — the residual the roadmap called out
	// ("全内存、进程重启即失忆"). A corrupt or unreadable file is logged
	// and treated as a fresh start: the learner is best-effort learning
	// state, never the system of record (runs and the audit chain are).
	PersistPath string

	// AuditStore is the optional WORM-capable store that receives a
	// hash-chained audit row for every curation decision. When nil, curations
	// behave exactly as before (snapshot only) — CLI and other read-only
	// consumers do not need it. PersistPath alone answers "what was
	// decided" but cannot answer "who decided it, provably"; pairing the two
	// is what closes the roadmap's "未接入防篡改审计哈希链" residual.
	AuditStore state.Store
}

// NewFeedbackLearner returns a learner ready to record outcomes. The
// KnowledgeBase in cfg must be non-nil; a nil KnowledgeBase causes the
// returned learner to return errors on every Record call (it does not
// panic). When PersistPath is set the existing snapshot (if any) is loaded
// best-effort — see FeedbackLearnerConfig.PersistPath.
func NewFeedbackLearner(cfg FeedbackLearnerConfig) *FeedbackLearner {
	l := cfg.Logger
	if l == nil {
		l = log.Logger()
	}
	lrn := &FeedbackLearner{
		kb:          cfg.KnowledgeBase,
		stats:       make(map[string]*PatternStat),
		patterns:    make(map[string]recommend.FixPattern),
		incidents:   make(map[string]recommend.HistoricalIncident),
		candidates:  make(map[string]*KnowledgeCandidate),
		persistPath: cfg.PersistPath,
		auditStore:  cfg.AuditStore,
		log:         l,
	}
	if lrn.persistPath != "" {
		lrn.loadPersisted()
	}
	return lrn
}

// --- Curation audit ----------------------------------------------------------

// LastAuditErr returns the most recent audit-write failure, or nil. A
// curation decision that could not be audited still succeeds — the snapshot
// is written, the catalogue changes — but the operator needs to know the
// decision left no hash-chained evidence, which is a different and worse
// state than "decided and recorded".
func (l *FeedbackLearner) LastAuditErr() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastAuditErr
}

// auditCurationLocked records one curation decision on the WORM audit chain.
// Callers must hold the write lock. A nil audit store is a no-op: CLI and
// other consumers construct the learner without one.
//
// Failures are stored in lastAuditErr and logged, never returned — mirroring
// audit.Record's own contract that an audit write is non-fatal for the
// operation, because a lost row is preferable to a lost decision. The next
// Verify surfaces the unsealed gap.
func (l *FeedbackLearner) auditCurationLocked(action, actor string, candidate *KnowledgeCandidate) {
	if l.auditStore == nil || candidate == nil {
		return
	}
	entry := &state.Audit{
		ID:     uuid.NewString(),
		Action: action,
		Actor:  actor,
		Target: candidate.ID,
		Result: string(candidate.Status),
	}
	if err := audit.Record(context.Background(), l.auditStore, entry); err != nil {
		l.lastAuditErr = err
		l.log.Warn("feedback: curation audit write failed",
			"candidate_id", candidate.ID,
			"action", action,
			"error", err)
		return
	}
	l.lastAuditErr = nil
}

// --- Record ------------------------------------------------------------------

// Record validates the outcome, wraps it in a FeedbackRecord with a fresh
// UUID, appends it to the record list, and updates the per-pattern stats.
// It does NOT interact with the KnowledgeBase; call Learn (or
// RecordAndLearn) to feed the record into the knowledge base.
//
// Record returns ErrEmptyTarget when outcome.Target is empty and
// ErrEmptyFixAction when outcome.FixAction is empty.
func (l *FeedbackLearner) Record(outcome FixOutcome) (*FeedbackRecord, error) {
	if outcome.Target == "" {
		return nil, ErrEmptyTarget
	}
	if outcome.FixAction == "" {
		return nil, ErrEmptyFixAction
	}

	now := time.Now().UTC()
	createdAt := outcome.Timestamp
	if createdAt.IsZero() {
		createdAt = now
	}

	rec := FeedbackRecord{
		ID:        uuid.NewString(),
		Outcome:   outcome,
		CreatedAt: createdAt,
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, &rec)
	stored := l.records[len(l.records)-1]
	// PatternID is not set by Record (it is assigned by Learn when a
	// new pattern is synthesised), so there is nothing to aggregate
	// here. Stats are updated in Learn once the pattern relationship
	// is known.
	l.log.Debug("feedback: record stored",
		"id", stored.ID,
		"target", stored.Outcome.Target,
		"success", stored.Outcome.Success,
		"pattern_id", stored.PatternID,
	)
	l.persistLocked()
	return stored, nil
}

// --- Learn -------------------------------------------------------------------

// Learn records what an outcome means for future recommendations. The rules
// are:
//
//   - Success and no PatternID: synthesise a pending knowledge candidate from
//     the outcome and stamp the record with its CandidateID. The candidate is
//     NOT added to the live KnowledgeBase; only PublishCandidate does that.
//   - Success and PatternID set: increment the pattern's success counter.
//   - Failure and PatternID set: increment the pattern's failure counter.
//   - Failure and no PatternID: retain the negative sample for review; no
//     KnowledgeBase mutation is performed.
//
// Learn returns an error only for an unusable record or a learner without a
// KnowledgeBase. Candidate creation itself cannot fail, so a single success
// can never abort the run verdict that produced it.
func (l *FeedbackLearner) Learn(record *FeedbackRecord) error {
	if record == nil {
		return errors.New("feedback: learn: nil record")
	}
	if l.kb == nil {
		return errors.New("feedback: knowledge base not configured")
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	outcome := record.Outcome
	switch {
	case outcome.Success && record.PatternID == "":
		if record.CandidateID != "" {
			// Learn is idempotent for a record that already produced a
			// candidate. A retry must not create a second candidate.
			break
		}
		// A single success is evidence, not published knowledge. It
		// becomes a pending candidate and is deliberately NOT added to
		// the live KnowledgeBase (ADR-009).
		cid := uuid.NewString()
		candidate := newCandidateFromOutcome(cid, record.ID, outcome)
		l.candidates[cid] = candidate
		record.CandidateID = cid
		l.log.Info("feedback: knowledge candidate created",
			"candidate_id", cid,
			"source_record_id", record.ID,
			"name", candidate.Pattern.Name,
			"target", outcome.Target,
		)

	case outcome.Success && record.PatternID != "":
		l.bumpSuccessLocked(record.PatternID)
		l.log.Debug("feedback: pattern success recorded",
			"pattern_id", record.PatternID)

	case !outcome.Success && record.PatternID != "":
		l.bumpFailureLocked(record.PatternID)
		l.log.Debug("feedback: pattern failure recorded",
			"pattern_id", record.PatternID)

	default:
		// Failure with no pattern: nothing to learn.
		l.log.Debug("feedback: failure without pattern; nothing to learn",
			"target", outcome.Target)
	}
	l.persistLocked()
	return nil
}

// bumpSuccessLocked increments the success counter for the given pattern.
// The caller must hold l.mu.
func (l *FeedbackLearner) bumpSuccessLocked(patternID string) {
	st := l.stats[patternID]
	if st == nil {
		st = &PatternStat{PatternID: patternID}
		l.stats[patternID] = st
	}
	st.Successes++
	st.Uses = maxInt(st.Uses, st.Successes+st.Failures)
	st.SuccessRate = float64(st.Successes) / float64(st.Uses)
}

// bumpFailureLocked increments the failure counter for the given pattern.
// The caller must hold l.mu.
func (l *FeedbackLearner) bumpFailureLocked(patternID string) {
	st := l.stats[patternID]
	if st == nil {
		st = &PatternStat{PatternID: patternID}
		l.stats[patternID] = st
	}
	st.Failures++
	st.Uses = maxInt(st.Uses, st.Successes+st.Failures)
	st.SuccessRate = float64(st.Successes) / float64(st.Uses)
}

// maxInt returns the larger of a and b.
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// --- RecordAndLearn ----------------------------------------------------------

// RecordAndLearn is the convenience wrapper that calls Record then Learn.
// When Record fails the error is returned and Learn is not called. When
// Learn fails the record has already been stored; the caller receives the
// record together with the Learn error so it can retry Learn if it wishes.
func (l *FeedbackLearner) RecordAndLearn(outcome FixOutcome) (*FeedbackRecord, error) {
	rec, err := l.Record(outcome)
	if err != nil {
		return nil, err
	}
	if lerr := l.Learn(rec); lerr != nil {
		return rec, lerr
	}
	return rec, nil
}

// --- GetStats ----------------------------------------------------------------

// GetStats returns a point-in-time snapshot of the learner. The returned
// value is a deep copy and safe for the caller to mutate.
func (l *FeedbackLearner) GetStats() *LearningStats {
	l.mu.RLock()
	defer l.mu.RUnlock()

	stats := &LearningStats{
		TotalRecords: len(l.records),
	}
	for i := range l.records {
		if l.records[i].Outcome.Success && !l.records[i].Outcome.RollbackUsed {
			stats.SuccessCount++
		} else {
			stats.FailureCount++
			stats.NegativeSamples++
		}
	}
	for _, c := range l.candidates {
		switch c.Status {
		case CandidatePending:
			stats.PendingCandidates++
		case CandidatePublished:
			stats.PublishedCandidates++
		case CandidateRejected:
			stats.RejectedCandidates++
		case CandidateRolledBack:
			stats.RolledBackCandidates++
		}
	}
	if stats.TotalRecords > 0 {
		stats.SuccessRate = float64(stats.SuccessCount) / float64(stats.TotalRecords)
	}
	stats.TopPatterns = l.topPatternsLocked()
	stats.RecentRecords = l.recentRecordsLocked()
	return stats
}

// topPatternsLocked returns the top patterns sorted by descending SuccessRate
// then by descending Uses. The caller must hold l.mu in read mode.
func (l *FeedbackLearner) topPatternsLocked() []PatternStat {
	out := make([]PatternStat, 0, len(l.stats))
	for _, st := range l.stats {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SuccessRate != out[j].SuccessRate {
			return out[i].SuccessRate > out[j].SuccessRate
		}
		return out[i].Uses > out[j].Uses
	})
	if len(out) > maxTopPatterns {
		out = out[:maxTopPatterns]
	}
	return out
}

// recentRecordsLocked returns the most recent records ordered by descending
// CreatedAt. The caller must hold l.mu in read mode.
func (l *FeedbackLearner) recentRecordsLocked() []FeedbackRecord {
	out := make([]FeedbackRecord, len(l.records))
	for i, rec := range l.records {
		out[i] = *rec
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if len(out) > maxRecentRecords {
		out = out[:maxRecentRecords]
	}
	return out
}

// --- GetRecord ---------------------------------------------------------------

// GetRecord returns the record with the given ID. It returns
// ErrRecordNotFound when no such record exists.
func (l *FeedbackLearner) GetRecord(id string) (*FeedbackRecord, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, rec := range l.records {
		if rec.ID == id {
			cp := *rec
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("feedback: get record %s: %w", id, ErrRecordNotFound)
}

// --- ListRecords -------------------------------------------------------------

// ListRecords returns the most recent records ordered by descending
// CreatedAt, up to limit entries. When limit is non-positive a default cap
// of maxListRecords is applied. The returned slice is a copy and safe for
// the caller to mutate.
func (l *FeedbackLearner) ListRecords(limit int) []FeedbackRecord {
	if limit <= 0 {
		limit = maxListRecords
	}
	l.mu.RLock()
	defer l.mu.RUnlock()

	out := make([]FeedbackRecord, len(l.records))
	for i, rec := range l.records {
		out[i] = *rec
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// --- ExportPatterns ----------------------------------------------------------

// ExportPatterns returns the FixPattern values that a human has published.
// Pending, rejected and rolled-back candidates are deliberately excluded.
// Patterns supplied by the caller (record.PatternID already set) are not
// included. The returned slice is ordered by pattern ID for deterministic
// output and is safe for the caller to mutate.
func (l *FeedbackLearner) ExportPatterns() []recommend.FixPattern {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]recommend.FixPattern, 0, len(l.patterns))
	for _, p := range l.patterns {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// --- Persistence -------------------------------------------------------------

// feedbackSnapshotVersion is the on-disk schema version. Version 1 was the
// pre-curation format where every learned pattern was live. Version 2 adds
// candidates and treats only published candidates as live knowledge.
const feedbackSnapshotVersion = 2

// feedbackSnapshot is the on-disk shape of the learner's state. It carries
// everything needed to rebuild the in-memory learner AND refill the shared
// KnowledgeBase after a restart. The Patterns/Incidents maps are a projection
// of published candidates only; the candidates map is authoritative.
type feedbackSnapshot struct {
	SchemaVersion int                                     `json:"schema_version,omitempty"`
	Records       []*FeedbackRecord                       `json:"records"`
	Stats         map[string]*PatternStat                 `json:"stats"`
	Patterns      map[string]recommend.FixPattern         `json:"patterns"`
	Incidents     map[string]recommend.HistoricalIncident `json:"incidents"`
	Candidates    map[string]*KnowledgeCandidate          `json:"candidates,omitempty"`
}

// loadPersisted reads the snapshot (best-effort) and rebuilds learner state
// plus the live KnowledgeBase. Only candidates a human published are live. A
// version-1 snapshot has no candidate list: its auto-published patterns are
// quarantined as pending candidates instead of silently staying live, so a
// deployment upgrading to curation semantics cannot keep uncurated knowledge.
// A missing file is a fresh start; a corrupt file is logged and treated as one
// — the learner is auxiliary learning state, never the system of record.
func (l *FeedbackLearner) loadPersisted() {
	raw, err := os.ReadFile(l.persistPath)
	if err != nil {
		if !os.IsNotExist(err) {
			l.log.Warn("feedback: cannot read snapshot; starting fresh",
				"path", l.persistPath, "error", err)
		}
		return
	}
	var snap feedbackSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		l.log.Warn("feedback: snapshot unreadable; starting fresh",
			"path", l.persistPath, "error", err)
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = snap.Records
	if snap.Stats != nil {
		l.stats = snap.Stats
	}
	if snap.Candidates == nil && len(snap.Patterns) > 0 {
		l.quarantineLegacyLocked(&snap)
	} else {
		l.candidates = snap.Candidates
		if l.candidates == nil {
			l.candidates = make(map[string]*KnowledgeCandidate)
		}
		l.rebuildLiveLocked()
	}
	l.log.Info("feedback: snapshot loaded",
		"path", l.persistPath,
		"schema_version", snap.SchemaVersion,
		"records", len(l.records),
		"candidates", len(l.candidates),
		"published_patterns", len(l.patterns),
		"published_incidents", len(l.incidents))
}

// quarantineLegacyLocked converts a pre-curation snapshot's live patterns into
// pending candidates. The caller must hold l.mu. Nothing is added to the live
// KnowledgeBase: an old single-success pattern has never passed review.
func (l *FeedbackLearner) quarantineLegacyLocked(snap *feedbackSnapshot) {
	l.candidates = make(map[string]*KnowledgeCandidate, len(snap.Patterns))
	for id, p := range snap.Patterns {
		inc, ok := snap.Incidents[id]
		if !ok {
			inc = recommend.HistoricalIncident{
				ID: id, Title: p.Name, Resolution: p.Fix, Tags: p.Tags,
				Severity: "warning", CreatedAt: time.Now().UTC(), Occurrences: 1,
			}
		}
		sourceID := ""
		createdAt := inc.CreatedAt
		for _, rec := range l.records {
			if rec != nil && rec.PatternID == id {
				sourceID = rec.ID
				createdAt = rec.CreatedAt
				break
			}
		}
		if createdAt.IsZero() {
			createdAt = time.Now().UTC()
		}
		target := ""
		if len(inc.Tags) > 0 {
			target = strings.ToLower(strings.TrimSpace(inc.Tags[0]))
		} else if len(p.Tags) > 0 {
			target = strings.ToLower(strings.TrimSpace(p.Tags[0]))
		}
		l.candidates[id] = &KnowledgeCandidate{
			ID:             id,
			CreatedAt:      createdAt,
			SourceRecordID: sourceID,
			Status:         CandidatePending,
			Pattern:        p,
			Incident:       inc,
			Applicability: CandidateApplicability{
				Target:    target,
				Symptoms:  inc.Symptoms,
				RootCause: inc.RootCause,
				Tags:      p.Tags,
			},
			Evidence: evidenceIDs(l.records, id),
			Legacy:   true,
		}
	}
	l.log.Warn("feedback: pre-curation patterns quarantined as pending candidates; they do not participate in recommendations until published",
		"candidates", len(l.candidates), "path", l.persistPath)
}

// rebuildLiveLocked repopulates patterns/incidents and the KnowledgeBase from
// published candidates only. The caller must hold l.mu.
func (l *FeedbackLearner) rebuildLiveLocked() {
	l.patterns = make(map[string]recommend.FixPattern)
	l.incidents = make(map[string]recommend.HistoricalIncident)
	for _, c := range l.candidates {
		if c == nil || c.Status != CandidatePublished {
			continue
		}
		l.patterns[c.Pattern.ID] = c.Pattern
		l.incidents[c.Incident.ID] = c.Incident
		if l.kb == nil {
			continue
		}
		if err := l.kb.AddPattern(c.Pattern); err != nil {
			l.log.Warn("feedback: re-add published pattern failed",
				"candidate_id", c.ID, "pattern_id", c.Pattern.ID, "error", err)
		}
		if err := l.kb.AddIncident(c.Incident); err != nil {
			l.log.Warn("feedback: re-add published incident failed",
				"candidate_id", c.ID, "incident_id", c.Incident.ID, "error", err)
		}
	}
}

// evidenceIDs returns the record IDs that reference a pattern/candidate.
func evidenceIDs(records []*FeedbackRecord, patternID string) []string {
	var ids []string
	for _, rec := range records {
		if rec != nil && (rec.PatternID == patternID || rec.CandidateID == patternID) {
			ids = append(ids, rec.ID)
		}
	}
	return ids
}

// persistLocked writes the snapshot atomically (temp file + rename). The
// caller must hold l.mu. Failures are logged, never returned: persistence is
// durability of LEARNING, and a failed write must not fail the run outcome
// that produced it. Human curation decisions use persistSnapshotLocked
// instead, because reporting an unpersisted publish/rollback as successful is
// not safe.
func (l *FeedbackLearner) persistLocked() {
	if err := l.persistSnapshotLocked(); err != nil {
		l.log.Warn("feedback: persist snapshot failed", "path", l.persistPath, "error", err)
	}
}

// persistSnapshotLocked durably commits the snapshot or returns an error. The
// caller must hold l.mu. An empty persistPath is an intentional in-memory
// configuration and succeeds; curation callers use that only in tests.
func (l *FeedbackLearner) persistSnapshotLocked() error {
	if l.persistPath == "" {
		return nil
	}
	snap := feedbackSnapshot{
		SchemaVersion: feedbackSnapshotVersion,
		Records:       l.records,
		Stats:         l.stats,
		Patterns:      l.patterns,
		Incidents:     l.incidents,
		Candidates:    l.candidates,
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}
	tmp := l.persistPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	if err := os.Rename(tmp, l.persistPath); err != nil {
		return fmt.Errorf("rename snapshot: %w", err)
	}
	return nil
}

// LoadInto restores a persisted snapshot into kb without constructing a
// learner — for read-only consumers (the CLI) that want learned patterns in
// their recommend engine but never record outcomes themselves (the serve
// path owns the effect-learning loop). Empty path or a missing/corrupt file
// is a no-op-with-log, same best-effort contract as the learner's own load.
func LoadInto(kb *recommend.KnowledgeBase, path string) {
	if kb == nil || path == "" {
		return
	}
	l := &FeedbackLearner{
		kb:          kb,
		stats:       make(map[string]*PatternStat),
		patterns:    make(map[string]recommend.FixPattern),
		incidents:   make(map[string]recommend.HistoricalIncident),
		candidates:  make(map[string]*KnowledgeCandidate),
		persistPath: path,
		log:         log.Logger(),
	}
	l.loadPersisted()
}

// --- Outcome -> KB entry helpers ---------------------------------------------

// newCandidateFromOutcome projects a successful outcome into a pending
// knowledge candidate. The pattern and incident are derived but remain
// inactive until a human publishes the candidate.
func newCandidateFromOutcome(cid, sourceRecordID string, o FixOutcome) *KnowledgeCandidate {
	pattern := newPatternFromOutcome(cid, o)
	incident := newIncidentFromOutcome(cid, o)
	target := strings.ToLower(strings.TrimSpace(o.Target))
	var symptoms []string
	if o.Symptoms != "" {
		symptoms = append(symptoms, o.Symptoms)
	}
	return &KnowledgeCandidate{
		ID:             cid,
		CreatedAt:      time.Now().UTC(),
		SourceRecordID: sourceRecordID,
		Status:         CandidatePending,
		Pattern:        pattern,
		Incident:       incident,
		Applicability: CandidateApplicability{
			Target:    target,
			Symptoms:  symptoms,
			RootCause: o.RootCause,
			Tags:      []string{target},
		},
		Evidence: []string{sourceRecordID},
	}
}

// newPatternFromOutcome synthesises a FixPattern from a successful outcome.
// The condition is the quoted root cause (or symptoms when the root cause
// is empty) so that the pattern matches future diagnoses with the same
// textual signature.
func newPatternFromOutcome(pid string, o FixOutcome) recommend.FixPattern {
	condition := regexp.QuoteMeta(o.RootCause)
	if condition == "" {
		condition = regexp.QuoteMeta(o.Symptoms)
	}
	if condition == "" {
		// Fall back to a permissive match keyed on the target so
		// the pattern is still useful when both root cause and
		// symptoms are empty.
		condition = regexp.QuoteMeta(o.Target)
	}
	name := o.FixAction
	if len(name) > 60 {
		name = name[:60]
	}
	return recommend.FixPattern{
		ID:        pid,
		Name:      name,
		Condition: condition,
		Fix:       o.FixAction,
		Workflow:  "",
		RiskLevel: recommend.RiskMedium,
		Tags:      []string{strings.ToLower(o.Target)},
	}
}

// newIncidentFromOutcome synthesises a HistoricalIncident from a successful
// outcome. The incident records what was wrong and how it was fixed so the
// matcher can surface it for similar future problems.
func newIncidentFromOutcome(pid string, o FixOutcome) recommend.HistoricalIncident {
	title := o.RootCause
	if title == "" {
		title = o.Symptoms
	}
	if title == "" {
		title = o.Target
	}
	title = fmt.Sprintf("%s on %s", title, o.Target)

	symptoms := []string{}
	if o.Symptoms != "" {
		symptoms = append(symptoms, o.Symptoms)
	}

	severity := "warning"
	if o.RollbackUsed {
		severity = "critical"
	}

	return recommend.HistoricalIncident{
		ID:          pid,
		Title:       title,
		Symptoms:    symptoms,
		RootCause:   o.RootCause,
		Resolution:  o.FixAction,
		Workflow:    "",
		Tags:        []string{strings.ToLower(o.Target)},
		Severity:    severity,
		CreatedAt:   time.Now().UTC(),
		Occurrences: 1,
	}
}
