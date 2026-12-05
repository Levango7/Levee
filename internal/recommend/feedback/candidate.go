// candidate.go defines the human-curated knowledge lifecycle. A successful
// remediation no longer becomes live recommendation knowledge directly: it
// produces a pending candidate. Only an explicit publish decision, made by a
// named human actor, adds the candidate's pattern and incident to the shared
// KnowledgeBase. A published candidate can be rolled back (removed from the
// live catalogue) and later republished as a new version.
package feedback

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/nexus/levee/internal/recommend"
)

// CandidateStatus is the lifecycle state of a knowledge candidate.
type CandidateStatus string

const (
	// CandidatePending means the outcome has been captured but the candidate
	// has never been published. It is not used for recommendations.
	CandidatePending CandidateStatus = "pending"
	// CandidatePublished means a human published this candidate; its pattern
	// and incident are live in the KnowledgeBase.
	CandidatePublished CandidateStatus = "published"
	// CandidateRejected means a human declined the candidate. It remains as
	// evidence and is not used for recommendations.
	CandidateRejected CandidateStatus = "rejected"
	// CandidateRolledBack means a previously published candidate was removed
	// from the live catalogue. It may be republished as a later version.
	CandidateRolledBack CandidateStatus = "rolled_back"
)

// CandidateDecision actions recorded on a candidate.
const (
	CandidateActionPublish  = "publish"
	CandidateActionReject   = "reject"
	CandidateActionRollback = "rollback"
)

// Candidate errors.
var (
	// ErrCandidateNotFound is returned when a candidate ID is not present.
	ErrCandidateNotFound = errors.New("feedback: candidate not found")
	// ErrCandidateInvalidActor is returned when a curation decision has no
	// attributable human actor.
	ErrCandidateInvalidActor = errors.New("feedback: candidate decision requires a human actor")
	// ErrCandidateInvalidState is returned when a decision is not valid for
	// the candidate's current state.
	ErrCandidateInvalidState = errors.New("feedback: candidate state does not allow this decision")
	// ErrCandidateVersionConflict is returned when a decision was based on a
	// stale candidate version. It prevents a delayed request from overriding a
	// newer human decision.
	ErrCandidateVersionConflict = errors.New("feedback: candidate version conflict")
)

// CandidateApplicability records the conditions under which a candidate was
// observed. It is evidence for the reviewer, not an automatic execution
// scope: publishing does not grant a target or environment any extra rights.
type CandidateApplicability struct {
	// Target is the component the outcome was observed on.
	Target string `json:"target"`
	// Symptoms lists the observed symptom strings.
	Symptoms []string `json:"symptoms,omitempty"`
	// RootCause is the diagnosed root cause captured with the outcome.
	RootCause string `json:"root_cause,omitempty"`
	// Tags are the matching tags derived from the target.
	Tags []string `json:"tags,omitempty"`
}

// CandidateDecision is one human decision in a candidate's history.
type CandidateDecision struct {
	// Action is publish, reject or rollback.
	Action string `json:"action"`
	// Actor is the authenticated human subject that made the decision.
	Actor string `json:"actor"`
	// Reason is the operator-supplied justification.
	Reason string `json:"reason,omitempty"`
	// Version is the publication version this decision applies to. It is 0
	// for reject decisions and the published version for publish/rollback.
	Version int `json:"version"`
	// At is the decision timestamp in UTC.
	At time.Time `json:"at"`
}

// KnowledgeCandidate is one success outcome proposed for the knowledge base.
// The source outcome is retained in the learner's record list; this type is
// the reviewable projection plus its decision history.
type KnowledgeCandidate struct {
	ID             string                       `json:"id"`
	CreatedAt      time.Time                    `json:"created_at"`
	SourceRecordID string                       `json:"source_record_id"`
	Status         CandidateStatus              `json:"status"`
	Version        int                          `json:"version"`
	Pattern        recommend.FixPattern         `json:"pattern"`
	Incident       recommend.HistoricalIncident `json:"incident"`
	Applicability  CandidateApplicability       `json:"applicability"`
	Evidence       []string                     `json:"evidence,omitempty"`
	Decision       *CandidateDecision           `json:"decision,omitempty"`
	History        []CandidateDecision          `json:"history,omitempty"`
	PublishedAt    *time.Time                   `json:"published_at,omitempty"`
	RolledBackAt   *time.Time                   `json:"rolled_back_at,omitempty"`
	// Legacy marks a candidate quarantined from a pre-curation snapshot,
	// where a single success had already been written into the live
	// catalogue. It must be reviewed like any other candidate.
	Legacy bool `json:"legacy,omitempty"`
}

// normalizedActor validates and trims a curation actor. Service identities are
// refused: final knowledge publication is a human decision (ADR-009).
func normalizedActor(actor string) (string, error) {
	actor = strings.TrimSpace(actor)
	if actor == "" || len(actor) > 128 {
		return "", ErrCandidateInvalidActor
	}
	for _, r := range actor {
		if r < 0x20 || r == 0x7f {
			return "", ErrCandidateInvalidActor
		}
	}
	if strings.HasPrefix(strings.ToLower(actor), "service:") {
		return "", fmt.Errorf("%w: service identity %q cannot publish knowledge", ErrCandidateInvalidActor, actor)
	}
	return actor, nil
}

// normalizedReason trims and bounds a decision reason.
func normalizedReason(reason string) string {
	reason = strings.TrimSpace(reason)
	if len(reason) > 2000 {
		reason = reason[:2000]
	}
	return reason
}

// candidateStateCopy snapshots mutable candidate fields for compensation when
// a decision cannot be persisted. History is copied because append may reuse
// its backing array.
func candidateStateCopy(c *KnowledgeCandidate) KnowledgeCandidate {
	cp := *c
	cp.History = append([]CandidateDecision(nil), c.History...)
	return cp
}

// requireCandidateVersion rejects a decision based on stale state before any
// KnowledgeBase mutation happens.
func requireCandidateVersion(c *KnowledgeCandidate, expected int) error {
	if c.Version != expected {
		return fmt.Errorf("feedback: candidate %s expected version %d, current %d: %w",
			c.ID, expected, c.Version, ErrCandidateVersionConflict)
	}
	return nil
}

// ListCandidates returns candidates newest first. An empty status returns all
// states; an unknown status returns no entries.
func (l *FeedbackLearner) ListCandidates(status CandidateStatus) []KnowledgeCandidate {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]KnowledgeCandidate, 0, len(l.candidates))
	for _, c := range l.candidates {
		if status != "" && c.Status != status {
			continue
		}
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// GetCandidate returns a copy of one candidate.
func (l *FeedbackLearner) GetCandidate(id string) (*KnowledgeCandidate, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	c := l.candidates[id]
	if c == nil {
		return nil, fmt.Errorf("feedback: get candidate %s: %w", id, ErrCandidateNotFound)
	}
	cp := *c
	return &cp, nil
}

// PublishCandidate adds the candidate's pattern and incident to the live
// KnowledgeBase. Only a pending or previously rolled-back candidate can be
// published, and expectedVersion must match the version the reviewer saw.
// Each publish increments the version. A decision is successful only after its
// snapshot is durably written; otherwise memory and the KnowledgeBase are
// compensated back to their previous state.
func (l *FeedbackLearner) PublishCandidate(id, actor, reason string, expectedVersion int) (*KnowledgeCandidate, error) {
	actor, err := normalizedActor(actor)
	if err != nil {
		return nil, err
	}
	reason = normalizedReason(reason)

	l.mu.Lock()
	defer l.mu.Unlock()
	return l.publishCandidateLocked(id, actor, reason, expectedVersion)
}

func (l *FeedbackLearner) publishCandidateLocked(id, actor, reason string, expectedVersion int) (*KnowledgeCandidate, error) {
	c := l.candidates[id]
	if c == nil {
		return nil, fmt.Errorf("feedback: publish candidate %s: %w", id, ErrCandidateNotFound)
	}
	if err := requireCandidateVersion(c, expectedVersion); err != nil {
		return nil, err
	}
	if c.Status != CandidatePending && c.Status != CandidateRolledBack {
		return nil, fmt.Errorf("feedback: publish candidate %s from %s: %w", id, c.Status, ErrCandidateInvalidState)
	}
	if l.kb == nil {
		return nil, errors.New("feedback: knowledge base not configured")
	}
	before := candidateStateCopy(c)
	if err := l.kb.AddPattern(c.Pattern); err != nil {
		return nil, fmt.Errorf("feedback: publish candidate %s: add pattern: %w", id, err)
	}
	if err := l.kb.AddIncident(c.Incident); err != nil {
		if rmErr := l.kb.RemovePattern(c.Pattern.ID); rmErr != nil {
			l.log.Warn("feedback: publish candidate rollback failed", "candidate_id", id, "error", rmErr)
		}
		return nil, fmt.Errorf("feedback: publish candidate %s: add incident: %w", id, err)
	}

	now := time.Now().UTC()
	c.Version++
	c.Status = CandidatePublished
	c.PublishedAt = &now
	decision := CandidateDecision{
		Action: CandidateActionPublish, Actor: actor, Reason: reason,
		Version: c.Version, At: now,
	}
	c.Decision = &decision
	c.History = append(c.History, decision)
	l.patterns[c.Pattern.ID] = c.Pattern
	l.incidents[c.Incident.ID] = c.Incident
	if err := l.persistSnapshotLocked(); err != nil {
		*c = before
		delete(l.patterns, c.Pattern.ID)
		delete(l.incidents, c.Incident.ID)
		if rmErr := l.kb.RemoveIncident(c.Incident.ID); rmErr != nil {
			l.log.Warn("feedback: unpersisted publish incident compensation failed", "candidate_id", id, "error", rmErr)
		}
		if rmErr := l.kb.RemovePattern(c.Pattern.ID); rmErr != nil {
			l.log.Warn("feedback: unpersisted publish pattern compensation failed", "candidate_id", id, "error", rmErr)
		}
		return nil, fmt.Errorf("feedback: publish candidate %s was not persisted and has been compensated: %w", id, err)
	}
	l.auditCurationLocked("knowledge:publish", actor, c)
	cp := *c
	l.log.Info("feedback: candidate published",
		"candidate_id", id, "version", c.Version, "actor", actor)
	return &cp, nil
}

// RejectCandidate records a human rejection. It never mutates the live
// knowledge base. expectedVersion is checked so a delayed rejection cannot
// override a newer publish/rollback decision. The rejection must be durable
// before it is reported as successful.
func (l *FeedbackLearner) RejectCandidate(id, actor, reason string, expectedVersion int) (*KnowledgeCandidate, error) {
	actor, err := normalizedActor(actor)
	if err != nil {
		return nil, err
	}
	reason = normalizedReason(reason)

	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.candidates[id]
	if c == nil {
		return nil, fmt.Errorf("feedback: reject candidate %s: %w", id, ErrCandidateNotFound)
	}
	if err := requireCandidateVersion(c, expectedVersion); err != nil {
		return nil, err
	}
	if c.Status != CandidatePending {
		return nil, fmt.Errorf("feedback: reject candidate %s from %s: %w", id, c.Status, ErrCandidateInvalidState)
	}
	before := candidateStateCopy(c)
	now := time.Now().UTC()
	decision := CandidateDecision{Action: CandidateActionReject, Actor: actor, Reason: reason, At: now}
	c.Status = CandidateRejected
	c.Decision = &decision
	c.History = append(c.History, decision)
	if err := l.persistSnapshotLocked(); err != nil {
		*c = before
		return nil, fmt.Errorf("feedback: reject candidate %s was not persisted and has been compensated: %w", id, err)
	}
	l.auditCurationLocked("knowledge:reject", actor, c)
	cp := *c
	l.log.Info("feedback: candidate rejected", "candidate_id", id, "actor", actor)
	return &cp, nil
}

// RollbackCandidate removes a published candidate from the live catalogue.
// expectedVersion must match the version the reviewer saw, so a delayed
// rollback cannot remove a newer publication. The decision is reported only
// after it is durable; a write failure restores memory and the live catalogue.
func (l *FeedbackLearner) RollbackCandidate(id, actor, reason string, expectedVersion int) (*KnowledgeCandidate, error) {
	actor, err := normalizedActor(actor)
	if err != nil {
		return nil, err
	}
	reason = normalizedReason(reason)

	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.candidates[id]
	if c == nil {
		return nil, fmt.Errorf("feedback: rollback candidate %s: %w", id, ErrCandidateNotFound)
	}
	if err := requireCandidateVersion(c, expectedVersion); err != nil {
		return nil, err
	}
	if c.Status != CandidatePublished {
		return nil, fmt.Errorf("feedback: rollback candidate %s from %s: %w", id, c.Status, ErrCandidateInvalidState)
	}
	if l.kb == nil {
		return nil, errors.New("feedback: knowledge base not configured")
	}
	before := candidateStateCopy(c)
	// Remove the incident first. If the pattern removal then fails, put the
	// incident back so the live catalogue does not keep an orphan.
	if err := l.kb.RemoveIncident(c.Incident.ID); err != nil {
		return nil, fmt.Errorf("feedback: rollback candidate %s: remove incident: %w", id, err)
	}
	if err := l.kb.RemovePattern(c.Pattern.ID); err != nil {
		if addErr := l.kb.AddIncident(c.Incident); addErr != nil {
			l.log.Warn("feedback: rollback candidate restore failed", "candidate_id", id, "error", addErr)
		}
		return nil, fmt.Errorf("feedback: rollback candidate %s: remove pattern: %w", id, err)
	}
	now := time.Now().UTC()
	decision := CandidateDecision{
		Action: CandidateActionRollback, Actor: actor, Reason: reason,
		Version: c.Version, At: now,
	}
	c.Status = CandidateRolledBack
	c.RolledBackAt = &now
	c.Decision = &decision
	c.History = append(c.History, decision)
	delete(l.patterns, c.Pattern.ID)
	delete(l.incidents, c.Incident.ID)
	if err := l.persistSnapshotLocked(); err != nil {
		*c = before
		l.patterns[c.Pattern.ID] = c.Pattern
		l.incidents[c.Incident.ID] = c.Incident
		if addErr := l.kb.AddIncident(c.Incident); addErr != nil {
			l.log.Warn("feedback: unpersisted rollback incident compensation failed", "candidate_id", id, "error", addErr)
		}
		if addErr := l.kb.AddPattern(c.Pattern); addErr != nil {
			l.log.Warn("feedback: unpersisted rollback pattern compensation failed", "candidate_id", id, "error", addErr)
		}
		return nil, fmt.Errorf("feedback: rollback candidate %s was not persisted and has been compensated: %w", id, err)
	}
	l.auditCurationLocked("knowledge:rollback", actor, c)
	cp := *c
	l.log.Info("feedback: candidate rolled back",
		"candidate_id", id, "version", c.Version, "actor", actor)
	return &cp, nil
}

// ListNegativeSamples returns failure and rollback outcomes newest first.
// These records are retained independently of the candidate lifecycle: a
// failure is evidence even when no candidate was ever created for it.
func (l *FeedbackLearner) ListNegativeSamples(limit int) []FeedbackRecord {
	if limit <= 0 || limit > maxListRecords {
		limit = maxListRecords
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]FeedbackRecord, 0)
	for _, rec := range l.records {
		if rec.Outcome.Success && !rec.Outcome.RollbackUsed {
			continue
		}
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
