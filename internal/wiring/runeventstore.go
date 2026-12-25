// runeventstore.go is the single funnel for run lifecycle events. Run status
// transitions were scattered across six write sites in four packages (apply
// funnel, retry, takeover interrupt, pause/resume, CLI paths) — the reason
// four chatops event types sat with zero producers: every new flow had to
// remember to broadcast, and none did. Rather than auditing call sites
// forever, the funnel sits in the store seam: every successful run-status
// write, whatever flow wrote it, crosses exactly one decorator.
//
// A store decorator (not an engine option) because the writes happen below
// the engine — the same reason TenantStore wraps at this seam. The decorator
// is transparent everywhere else: methods it does not intercept forward
// untouched, so wrapping it around the serve store changes no behaviour
// except the events.

package wiring

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/state"
)

// RunEventSink receives one event per successful run-status transition.
// from/to are the run statuses as the store recorded them (runstatus
// vocabulary); at is the timestamp the write stamped. The sink is
// synchronous and trusted in-process: it runs before the write's caller
// proceeds, on the same goroutine, and must not block on external I/O —
// slow sinks belong behind their own queue.
type RunEventSink func(changeID, from, to string, at time.Time)

// RunEventStore wraps a state.Store and reports every successful run-status
// transition to the sink. The sink is installed via SetSink (serve sets it
// once the ChatOps bridge exists — the store is built first, and a nil sink
// simply drops events, which keeps the decorator inert in tests and in
// deployments without any event consumer).
type RunEventStore struct {
	state.Store

	mu   sync.RWMutex
	sink RunEventSink
}

// NewRunEventStore wraps base. The initial sink is nil: nothing is emitted
// until SetSink installs one.
func NewRunEventStore(base state.Store) *RunEventStore {
	return &RunEventStore{Store: base}
}

// Underlying exposes the wrapped store to the state.Underlying walk (the
// Unwrapper seam, same as TenantStore). Everything that needs the raw
// backend — driver dialect detection, the agent registry's deliberately
// un-tenanted path — must see through this decorator: before this method
// existed the walk stopped here, the agent registry judged the wrapped
// store "cannot persist agents" and served an Unimplemented stub.
//
// Optional atomic quota and idempotency capabilities are forwarded explicitly;
// a backend without them fails closed rather than silently losing enforcement.
func (s *RunEventStore) Underlying() state.Store { return s.Store }

// proposalAcceptance forwards the optional durable proposal-intake capability
// to the wrapped store. Without these explicit forwards this decorator hides
// the capability from ChangeService's type assertion, and every valid proposal
// is refused as "store lacks durable support" even though the backend has it.
func (s *RunEventStore) proposalAcceptance() (state.ProposalAcceptanceStore, error) {
	base, ok := s.Store.(state.ProposalAcceptanceStore)
	if !ok {
		return nil, errors.New("wiring: wrapped store does not support AI proposal acceptance")
	}
	return base, nil
}

func (s *RunEventStore) GetProposalAcceptance(ctx context.Context, tenantID, proposalID string, revision int) (*state.ProposalAcceptanceRecord, error) {
	base, err := s.proposalAcceptance()
	if err != nil {
		return nil, err
	}
	return base.GetProposalAcceptance(ctx, tenantID, proposalID, revision)
}

func (s *RunEventStore) GetProposalAcceptanceByKey(ctx context.Context, tenantID, idempotencyKey string) (*state.ProposalAcceptanceRecord, error) {
	base, err := s.proposalAcceptance()
	if err != nil {
		return nil, err
	}
	return base.GetProposalAcceptanceByKey(ctx, tenantID, idempotencyKey)
}

func (s *RunEventStore) ReserveProposalAcceptance(ctx context.Context, record *state.ProposalAcceptanceRecord) (*state.ProposalAcceptanceRecord, bool, error) {
	base, err := s.proposalAcceptance()
	if err != nil {
		return nil, false, err
	}
	return base.ReserveProposalAcceptance(ctx, record)
}

func (s *RunEventStore) ClaimProposalCompilation(ctx context.Context, tenantID, proposalID string, revision int, owner string, now, leaseUntil time.Time) (bool, error) {
	base, err := s.proposalAcceptance()
	if err != nil {
		return false, err
	}
	return base.ClaimProposalCompilation(ctx, tenantID, proposalID, revision, owner, now, leaseUntil)
}

func (s *RunEventStore) UpdateProposalAcceptance(ctx context.Context, record *state.ProposalAcceptanceRecord, owner string) (bool, error) {
	base, err := s.proposalAcceptance()
	if err != nil {
		return false, err
	}
	return base.UpdateProposalAcceptance(ctx, record, owner)
}

var _ state.ProposalAcceptanceStore = (*RunEventStore)(nil)

// aiProposalManifest forwards the optional governance-snapshot capability.
// Without it this decorator hides the capability from ChangeService's type
// assertion, the intake silently skips writing the manifest and the apply gate
// silently skips checking it — a fail-open gap that no unit test using a raw
// store can see. The serve path always wraps the store in this decorator.
func (s *RunEventStore) aiProposalManifest() (state.AIProposalManifestStore, error) {
	base, ok := s.Store.(state.AIProposalManifestStore)
	if !ok {
		return nil, errors.New("wiring: wrapped store does not support AI proposal manifests")
	}
	return base, nil
}

func (s *RunEventStore) GetAIProposalManifest(ctx context.Context, tenantID, proposalID string, revision int) (*state.AIProposalManifest, error) {
	base, err := s.aiProposalManifest()
	if err != nil {
		return nil, err
	}
	return base.GetAIProposalManifest(ctx, tenantID, proposalID, revision)
}

func (s *RunEventStore) PutAIProposalManifest(ctx context.Context, manifest *state.AIProposalManifest) error {
	base, err := s.aiProposalManifest()
	if err != nil {
		return err
	}
	return base.PutAIProposalManifest(ctx, manifest)
}

func (s *RunEventStore) ListAIProposalManifestsForChange(ctx context.Context, tenantID, changeID string) ([]*state.AIProposalManifest, error) {
	base, err := s.aiProposalManifest()
	if err != nil {
		return nil, err
	}
	return base.ListAIProposalManifestsForChange(ctx, tenantID, changeID)
}

var _ state.AIProposalManifestStore = (*RunEventStore)(nil)

// changeResolutionOutbox forwards the optional durable ChangeResolution outbox
// capability to the wrapped store. Without these explicit forwards this
// decorator hides the capability from ChangeService's type assertion: every
// terminal AI-proposed change silently falls back to inline delivery (losing
// the durability guarantee #578 built) and SweepResolutionOutbox returns 0 —
// a gap no unit test using a raw store can see. The serve path always wraps
// the store in this decorator.
func (s *RunEventStore) changeResolutionOutbox() (state.ChangeResolutionOutboxStore, error) {
	base, ok := s.Store.(state.ChangeResolutionOutboxStore)
	if !ok {
		return nil, errors.New("wiring: wrapped store does not support change resolution outbox")
	}
	return base, nil
}

func (s *RunEventStore) EnqueueChangeResolution(ctx context.Context, rec *state.ChangeResolutionOutboxRecord) error {
	base, err := s.changeResolutionOutbox()
	if err != nil {
		return err
	}
	return base.EnqueueChangeResolution(ctx, rec)
}

func (s *RunEventStore) GetChangeResolution(ctx context.Context, tenantID, idempotencyKey string) (*state.ChangeResolutionOutboxRecord, error) {
	base, err := s.changeResolutionOutbox()
	if err != nil {
		return nil, err
	}
	return base.GetChangeResolution(ctx, tenantID, idempotencyKey)
}

func (s *RunEventStore) PendingChangeResolutions(ctx context.Context, limit int) ([]*state.ChangeResolutionOutboxRecord, error) {
	base, err := s.changeResolutionOutbox()
	if err != nil {
		return nil, err
	}
	return base.PendingChangeResolutions(ctx, limit)
}

func (s *RunEventStore) MarkChangeResolutionDelivered(ctx context.Context, tenantID, idempotencyKey string, at time.Time) (bool, error) {
	base, err := s.changeResolutionOutbox()
	if err != nil {
		return false, err
	}
	return base.MarkChangeResolutionDelivered(ctx, tenantID, idempotencyKey, at)
}

func (s *RunEventStore) MarkChangeResolutionFailed(ctx context.Context, tenantID, idempotencyKey, lastErr string, next time.Time) (bool, error) {
	base, err := s.changeResolutionOutbox()
	if err != nil {
		return false, err
	}
	return base.MarkChangeResolutionFailed(ctx, tenantID, idempotencyKey, lastErr, next)
}

func (s *RunEventStore) MarkChangeResolutionUnsupported(ctx context.Context, tenantID, idempotencyKey string, at time.Time) (bool, error) {
	base, err := s.changeResolutionOutbox()
	if err != nil {
		return false, err
	}
	return base.MarkChangeResolutionUnsupported(ctx, tenantID, idempotencyKey, at)
}

var _ state.ChangeResolutionOutboxStore = (*RunEventStore)(nil)

// SetSink installs (or replaces) the transition sink. Safe to call at any
// time; serve sets it during startup, before the listeners open, so no
// transition can race the installation.
func (s *RunEventStore) SetSink(fn RunEventSink) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sink = fn
}

// CombineRunEventSinks fans one transition out to every non-nil sink, in
// order — the seam that lets the chat room projection and the full webhook
// mirror share the single funnel without one displacing the other. It returns
// nil when every sink is nil, which SetSink treats as "no consumer" (the
// decorator stays inert).
//
// Each sink is isolated: a panic is recovered and logged before the next sink
// runs, so one broken consumer cannot silence another. This is narrower than
// it sounds — a consumer that needs its events queued should queue them
// itself; the point here is only that a panic in one must not decide whether
// the others see the event.
func CombineRunEventSinks(sinks ...RunEventSink) RunEventSink {
	filtered := make([]RunEventSink, 0, len(sinks))
	for _, s := range sinks {
		if s != nil {
			filtered = append(filtered, s)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return func(changeID, from, to string, at time.Time) {
		for _, sink := range filtered {
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Warn("run event sink panicked (recovered)",
							"change_id", changeID, "to", to, "panic", r)
					}
				}()
				sink(changeID, from, to, at)
			}()
		}
	}
}

// emit delivers one transition. The sink must not be able to fail the write
// that produced the event — the same posture as the engine's GateObserver,
// whose notification path can never become a second failure reason for a
// run. A panicking sink is contained here and logged; the store's own
// result is returned untouched by the caller.
func (s *RunEventStore) emit(changeID, from, to string, at time.Time) {
	s.mu.RLock()
	sink := s.sink
	s.mu.RUnlock()
	if sink == nil || changeID == "" || from == to {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Warn("run event sink panicked (recovered)",
				"change_id", changeID, "to", to, "panic", r)
		}
	}()
	sink(changeID, from, to, at)
}

var errQuotaCapabilityUnavailable = errors.New("wiring: base store cannot enforce concurrent change quota")
var errIdempotencyCapabilityUnavailable = errors.New("wiring: base store cannot persist change idempotency")

func (s *RunEventStore) quotaStore() (state.RunQuotaStore, error) {
	store, ok := s.Store.(state.RunQuotaStore)
	if !ok {
		return nil, errQuotaCapabilityUnavailable
	}
	return store, nil
}

func (s *RunEventStore) idempotencyStore() (state.ChangeIdempotencyStore, error) {
	store, ok := s.Store.(state.ChangeIdempotencyStore)
	if !ok {
		return nil, errIdempotencyCapabilityUnavailable
	}
	return store, nil
}

func (s *RunEventStore) UpdateRunIfQuota(ctx context.Context, run *state.Run, fromStatus, tenantID string, limit int) error {
	store, err := s.quotaStore()
	if err != nil {
		return err
	}
	if err := store.UpdateRunIfQuota(ctx, run, fromStatus, tenantID, limit); err != nil {
		return err
	}
	s.emitStatusChange(run, fromStatus)
	return nil
}

func (s *RunEventStore) UpdateRunStatusIfQuota(ctx context.Context, id, from, to string, updatedAt time.Time, tenantID string, limit int) (bool, error) {
	store, err := s.quotaStore()
	if err != nil {
		return false, err
	}
	ok, err := store.UpdateRunStatusIfQuota(ctx, id, from, to, updatedAt, tenantID, limit)
	if ok {
		s.emit(id, from, to, updatedAt)
	}
	return ok, err
}

func (s *RunEventStore) UpdateRunStatusIfPlanHash(ctx context.Context, id, from, to, expectedPlanHash string, updatedAt time.Time) (bool, error) {
	ok, err := s.Store.UpdateRunStatusIfPlanHash(ctx, id, from, to, expectedPlanHash, updatedAt)
	if ok {
		s.emit(id, from, to, updatedAt)
	}
	return ok, err
}

func (s *RunEventStore) UpdateRunStatusIfPlanHashQuota(ctx context.Context, id, from, to, expectedPlanHash string, updatedAt time.Time, tenantID string, limit int) (bool, error) {
	store, err := s.quotaStore()
	if err != nil {
		return false, err
	}
	ok, err := store.UpdateRunStatusIfPlanHashQuota(ctx, id, from, to, expectedPlanHash, updatedAt, tenantID, limit)
	if ok {
		s.emit(id, from, to, updatedAt)
	}
	return ok, err
}

func (s *RunEventStore) UpdateRunApprovalStatusIfQuota(ctx context.Context, id, from, to, approvalStatus string, updatedAt time.Time, tenantID string, limit int) (bool, error) {
	store, err := s.quotaStore()
	if err != nil {
		return false, err
	}
	ok, err := store.UpdateRunApprovalStatusIfQuota(ctx, id, from, to, approvalStatus, updatedAt, tenantID, limit)
	if ok {
		s.emit(id, from, to, updatedAt)
	}
	return ok, err
}

func (s *RunEventStore) ClaimChangeExecutionQuota(ctx context.Context, record *state.ChangeIdempotency, fromStatus, toStatus string, updatedAt time.Time, tenantID string, limit int) (already, transitioned bool, err error) {
	store, err := s.quotaStore()
	if err != nil {
		return false, false, err
	}
	already, transitioned, err = store.ClaimChangeExecutionQuota(ctx, record, fromStatus, toStatus, updatedAt, tenantID, limit)
	if transitioned {
		s.emit(record.ChangeID, fromStatus, toStatus, updatedAt)
	}
	return already, transitioned, err
}

func (s *RunEventStore) GetChangeIdempotency(ctx context.Context, changeID, idempotencyKey string) (*state.ChangeIdempotency, error) {
	store, err := s.idempotencyStore()
	if err != nil {
		return nil, err
	}
	return store.GetChangeIdempotency(ctx, changeID, idempotencyKey)
}

func (s *RunEventStore) ClaimChangeExecution(ctx context.Context, record *state.ChangeIdempotency, fromStatus, toStatus string, updatedAt time.Time) (already, transitioned bool, err error) {
	store, err := s.idempotencyStore()
	if err != nil {
		return false, false, err
	}
	already, transitioned, err = store.ClaimChangeExecution(ctx, record, fromStatus, toStatus, updatedAt)
	if transitioned {
		s.emit(record.ChangeID, fromStatus, toStatus, updatedAt)
	}
	return already, transitioned, err
}

// UpdateRunStatusIf intercepts the CAS transition writes. Only an APPLIED
// transition emits: a (false, nil) result means the world already moved on
// and there is no transition to report.
func (s *RunEventStore) UpdateRunStatusIf(ctx context.Context, id string, from string, to string, updatedAt time.Time) (bool, error) {
	ok, err := s.Store.UpdateRunStatusIf(ctx, id, from, to, updatedAt)
	if ok {
		s.emit(id, from, to, updatedAt)
	}
	return ok, err
}

// UpdateRunApprovalStatusIf intercepts the approval-settlement CAS (the
// atomic status + approval_status write behind every approve/reject). The
// run-status half of the pair is the transition the sink cares about.
func (s *RunEventStore) UpdateRunApprovalStatusIf(ctx context.Context, id string, from string, to string, approvalStatus string, updatedAt time.Time) (bool, error) {
	ok, err := s.Store.UpdateRunApprovalStatusIf(ctx, id, from, to, approvalStatus, updatedAt)
	if ok {
		s.emit(id, from, to, updatedAt)
	}
	return ok, err
}

// UpdateRun intercepts full-row writes, which carry a status change on some
// paths (pause/resume, archive) and only metadata on others (replan persists
// the plan hash; kickoff stamps the approval level). Only a real status change
// emits — this path runs at operator frequency, never per-step.
//
// The reported `from` must be the status this write actually superseded. When
// the underlying store can hand that back atomically (state.RunStatusPrevReader)
// it is used and the whole read-modify-write is serialised by the store, so two
// concurrent full-row writers cannot make the loser emit a `from` it never
// covered. Stores without the capability fall back to a best-effort
// read-then-write (test doubles, non-SQL backends).
func (s *RunEventStore) UpdateRun(ctx context.Context, run *state.Run) error {
	if atomic, ok := s.Store.(state.RunStatusPrevReader); ok {
		prev, err := atomic.UpdateRunReturningPrevStatus(ctx, run)
		if err != nil {
			return err
		}
		s.emitStatusChange(run, prev)
		return nil
	}

	prev, _ := s.GetRun(ctx, run.ID)   // not overridden: the promoted method is the base's
	err := s.Store.UpdateRun(ctx, run) // the qualifier MUST stay: UpdateRun is shadowed by this method
	if err == nil && prev != nil {
		s.emitStatusChange(run, prev.Status)
	}
	return err
}

// emitStatusChange reports one full-row write's status transition, if it
// carried one. A metadata-only write (from == to) and an empty target status
// are both silent — the same guard the old inline read-then-write used. An
// empty `from` is deliberately NOT suppressed: a run created without a status
// really did transition from "", and emit's own from==to check already covers
// the only other degenerate case.
func (s *RunEventStore) emitStatusChange(run *state.Run, from string) {
	if run.Status == "" || run.Status == from {
		return
	}
	at := run.UpdatedAt
	if at.IsZero() {
		at = time.Now().UTC()
	}
	s.emit(run.ID, from, run.Status, at)
}
