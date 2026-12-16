package grpc

// change_service.go implements pb.ChangeServiceServer, the gRPC service
// covering LEVEE's full change lifecycle: create → plan → approve →
// apply → verify → rollback → archive. This is the largest and most
// important of the five gRPC services.
//
// Implementation strategy:
//
//   - Simple queries (GetChange, ListChanges, GetLogs, GetDiff, GetTrace)
//     call the state Store directly and convert the result to pb types.
//   - Lifecycle transitions (Pause, Resume, Cancel, Approve, Reject,
//     Archive) update the Run row in the store and record an audit
//     entry; the heavy lifting (engine execution, approval state
//     machine) is delegated to the internal packages when the
//     corresponding dependency is non-nil.
//   - Complex operations (ApplyChange, PlanChange, RollbackChange,
//     RetryChange) delegate to the EngineAdapter seam. When the seam
//     is nil they return codes.Unimplemented, keeping the server
//     usable in query-only deployments.
//   - Streaming RPCs (WatchChange, StreamLogs) use a channel +
//     goroutine pattern: a watcher subscribes to a per-change event
//     bus, and a forwarder goroutine pumps events into the gRPC
//     stream until the client disconnects or the change reaches a
//     terminal state.
//
// All errors are mapped to gRPC codes via the status package. Internal
// errors use codes.Internal; not-found uses codes.NotFound; invalid
// state transitions use codes.FailedPrecondition.

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/authz"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/partition"
	"github.com/nexus/levee/internal/pause"
	"github.com/nexus/levee/internal/recommend/feedback"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WithTemplateService enables CreateChange to resolve templateName into the
// rendered workflow source. A reduced service without it keeps the legacy
// metadata-only draft behaviour; the production serve composition always wires
// the shared TemplateService, so its template-created drafts can be planned.
func (s *ChangeService) WithTemplateService(templates *TemplateService) *ChangeService {
	s.templates = templates
	return s
}

// WithApprovalCreateObserver installs a post-create observer on the
// service. It fires after kickoffApproval durably created the pending
// approval (the same moment the ChatOps / Jira mirrors want to react
// to). Observers are FAN-OUT — every install is kept, none displaces a
// previously installed one — and each call is panic-recovered, so one
// misbehaving mirror cannot take the service down. Observer failures are
// logged by the bridge, never by this service — the local chain stays
// the system of record. Pass nil to remove every installed observer.
func (s *ChangeService) WithApprovalCreateObserver(fn func(a *approval.Approval)) *ChangeService {
	if fn == nil {
		s.onApprovalCreate = nil
		return s
	}
	s.onApprovalCreate = append(s.onApprovalCreate, fn)
	return s
}

// WithApprovalExpiryResolver installs the tier→timeout mapping used to stamp
// ExpiresAt on kickoff approvals. Without it the kickoff keeps the legacy
// hardcoded 24h; with it, the deployment's approval.standard_timeout /
// high_timeout / emergency_supplement become the enforceable truth (paired
// with the serve-side expiry sweeper, which settles records past their
// ExpiresAt). Returning a zero time from the resolver means "no timeout"
// for that tier: the record then never expires, which CheckExpiry treats as
// the documented skip.
func (s *ChangeService) WithApprovalExpiryResolver(fn func(level string) time.Time) *ChangeService {
	s.approvalExpiry = fn
	return s
}

// WithPartitionChecker installs the disconnect policy (docs/design-disconnect-
// policy.md, Q1 = A 全拒): while the checker reports the control-plane database
// unreachable, ApplyChange and ApproveChange refuse with FailedPrecondition
// and a reason that names the condition. Pass nil to remove the policy.
//
// The check is a fresh probe per guarded call, not a cached flag — see
// internal/partition for why a stale "reachable" is the one failure this
// policy must not have. Deployments that do not wire a checker (single-node,
// tests, reduced-functionality servers) keep the historical behaviour.
func (s *ChangeService) WithPartitionChecker(c *partition.Checker) *ChangeService {
	s.partition = c
	return s
}

// preflightGuard holds the checks that must pass before a guarded write
// touches the store: the store is configured, and — when the disconnect
// policy is armed — the control-plane database is reachable. Both are
// refusals the caller can act on, and both belong ahead of the first read so
// a partitioned serve neither spends a doomed round trip nor reports a
// generic internal error for a condition the operator can name.
func (s *ChangeService) preflightGuard(ctx context.Context) error {
	if s.store == nil {
		return status.Error(codes.Internal, "store not configured")
	}
	return s.partitionGuard(ctx)
}

// partitionGuard returns a FailedPrecondition error when the disconnect
// policy is installed and the database is unreachable, and nil otherwise.
// The message names the condition rather than reporting a generic internal
// error: an operator at a partition site needs to learn "the platform is
// refusing because it cannot prove execution authority", not "something
// broke". The gRPC code is FailedPrecondition (a state of the world the
// caller can act on) rather than Internal (a bug), and deliberately not
// Unavailable — the server is up and answering; it is the database behind it
// that is gone, and a 5xx-shaped answer would invite a retry storm against a
// serve that cannot help.
func (s *ChangeService) partitionGuard(ctx context.Context) error {
	if s.partition == nil {
		return nil
	}
	if err := s.partition.Check(ctx); err != nil {
		return status.Errorf(codes.FailedPrecondition,
			"control plane database unreachable (%v): refusing new work while partitioned — execution authority cannot be established, so apply and approval are fail-closed (see docs/design-disconnect-policy.md)",
			err)
	}
	return nil
}

// approvalExpiryFor resolves the expiry for a tier, falling back to the
// historical hardcoded 24h when no resolver is installed (see the field
// comment for why the fallback is a known value, not a silent zero).
func (s *ChangeService) approvalExpiryFor(level string) time.Time {
	if s.approvalExpiry != nil {
		return s.approvalExpiry(level)
	}
	return time.Now().UTC().Add(24 * time.Hour)
}

// WithAuthorizer installs the policy authorizer consulted by the
// change-scoped governance actions (plan / apply / rollback / approve / reject)
// and by the change read paths (view). The fleet surfaces — inventory,
// template library, audit trail, system — take the same authorizer through
// their own WithAuthorizer methods; see resource_authz.go for what each asks
// for. Nil disables policy enforcement, which is the state of every deployment
// that never wrote a permission matrix.
func (s *ChangeService) WithAuthorizer(a *authz.Authorizer) *ChangeService {
	s.authz = a
	return s
}

// WithBulkPauseAuthorizer installs the checker that decides whether the
// acting caller may pause or resume EVERY change at once. It closes the
// divergence where `levee pause all` enforced a grant list but the
// equivalent API call did not, so an operator's configured permission set
// changed nothing over the wire.
//
// Pass nil to leave the actions unauthorised-by-absence-of-policy: bulk
// pause stays available to every authenticated caller. That is a
// deliberate difference from pause.PauseManager, which treats a nil
// checker as "deny everything": pause-all is the mitigation an operator
// reaches for DURING an incident, and removing it because a grant list
// was never written converts a configuration gap into an outage. The
// trade is only honest if the posture is visible, so the server logs it
// at startup (cmd_serve) rather than deciding silently per request.
func (s *ChangeService) WithBulkPauseAuthorizer(a pause.PermissionChecker) *ChangeService {
	s.bulkAuth = a
	return s
}

// SetFeedbackLearner attaches the effect-learning loop: every apply verdict
// is fed to the learner as a FixOutcome (the applied workflow WAS the fix;
// its verdict is the outcome). Nil disables outcome recording.
func (s *ChangeService) SetFeedbackLearner(l *feedback.FeedbackLearner) *ChangeService {
	s.feedback = l
	return s
}

// SetOpsMeshReporter attaches the OpsMesh platform integration client: the
// outcome of ALERT-DRIVEN fixes (runs whose params carry an alert_id) is
// reported back so the platform can close its alert. Nil disables reporting.
func (s *ChangeService) SetOpsMeshReporter(c *opsmesh.OpsMeshClient) *ChangeService {
	s.opsMesh = c
	return s
}

// recordFixOutcome feeds an apply verdict into the effect-learning loop.
// Successes synthesise new knowledge-base patterns; failures count against
// known patterns. Best-effort: a learner error is logged, never propagated —
// learning is auxiliary, the verdict is already durably settled.
//
// Precision note (honest by construction): at this layer the outcome's
// symptom / root-cause text is the workflow name, and the target comes from
// the run's params (the recommendation bridge stamps "target" there). The
// richer incident→fix correlation belongs to the conversation flow and can
// stamp more precise fields later without changing this contract.
// Cancellations are deliberately NOT recorded — abandoning a change is not
// an outcome of a fix.
func (s *ChangeService) recordFixOutcome(run *state.Run, status string) {
	if s.feedback == nil || run == nil {
		return
	}
	target := runParam(run, "target")
	if target == "" {
		target = run.ID
	}
	outcome := feedback.FixOutcome{
		IncidentID: run.ID,
		// AlertID is the ALERT's id (set for alert-driven fixes); the
		// recommendation id is a different identifier and is deliberately
		// not stuffed into this field.
		AlertID:      runParam(run, "alert_id"),
		Target:       target,
		Symptoms:     run.WorkflowName,
		RootCause:    run.WorkflowName,
		FixAction:    run.WorkflowName,
		Success:      status == runstatus.StatusCompleted,
		RollbackUsed: runstatus.IsRollbackVerdict(status),
		Timestamp:    time.Now().UTC(),
	}
	if _, err := s.feedback.RecordAndLearn(outcome); err != nil {
		log.Warn("feedback: record run outcome failed", "run_id", run.ID, "error", err)
	}
}

// reportOpsMeshResult reports an ALERT-DRIVEN fix's outcome back to OpsMesh
// as an independent Resolution; it never substitutes for ack/silence and does
// not itself publish learning data. Runs without an alert_id are skipped.
// Best-effort: a report failure is logged, never propagated — the run's verdict
// and local audit conclusion are already durably settled.
func (s *ChangeService) reportOpsMeshResult(ctx context.Context, run *state.Run, status string) {
	if s.opsMesh == nil || run == nil {
		return
	}
	alertID := runParam(run, "alert_id")
	if alertID == "" {
		return
	}
	steps, err := s.store.ListSteps(ctx, state.StepFilter{RunID: run.ID, Limit: 1000})
	if err != nil {
		log.Warn("opsmesh: list steps for report failed; reporting with zero counts",
			"run_id", run.ID, "error", err)
	}
	failed := 0
	for _, st := range steps {
		if st.Status == runstatus.StatusFailed {
			failed++
		}
	}
	resolution, buildErr := s.buildOpsMeshResolution(ctx, run, status, steps)
	if buildErr != nil {
		log.Warn("opsmesh: build v1 resolution failed; result remains local", "run_id", run.ID, "alert_id", alertID, "error", buildErr)
		return
	}
	if resolution != nil {
		// LEV-RES-P0-01：先入队后投递 —— 见 resolution_outbox.go 的三条语义。
		s.enqueueAndDeliverResolution(ctx, run, alertID, resolution)
		return
	}
	result := &opsmesh.FixResult{
		AlertID:      alertID,
		Success:      status == runstatus.StatusCompleted,
		Summary:      fmt.Sprintf("workflow %s settled as %s", run.WorkflowName, status),
		WorkflowID:   run.ID,
		Duration:     run.UpdatedAt.Sub(run.CreatedAt),
		StepsTotal:   len(steps),
		StepsFailed:  failed,
		RollbackUsed: runstatus.IsRollbackVerdict(status),
		Timestamp:    time.Now().UTC(),
	}
	if rerr := s.opsMesh.ReportResult(ctx, alertID, result); rerr != nil {
		if errors.Is(rerr, opsmesh.ErrResolutionUnsupported) {
			// The run's verdict is already settled; this only means the platform
			// could not be told. Say so once, clearly, and stop: a 404 here is a
			// known platform gap (no /resolution endpoint), not this run failing.
			s.opsMeshResolutionOnce.Do(func() {
				log.Info("opsmesh: platform has no alert-resolution endpoint; "+
					"alert-driven fix outcomes are not delivered (reported once per process)",
					"run_id", run.ID, "alert_id", alertID)
			})
			return
		}
		log.Warn("opsmesh: report result failed",
			"run_id", run.ID, "alert_id", alertID, "error", rerr)
	}
}

func newEventBus() *eventBus {
	return &eventBus{subs: make(map[string]map[chan *pb.ChangeEvent]struct{})}
}

// getEventBus lazily initialises the event bus on the service.
func (s *ChangeService) getEventBus() *eventBus {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	if s.eventBus == nil {
		s.eventBus = newEventBus()
	}
	return s.eventBus
}

// subscribe registers a new subscriber for the given change ID and
// returns the channel on which events will be delivered.
func (b *eventBus) subscribe(changeID string) chan *pb.ChangeEvent {
	ch := make(chan *pb.ChangeEvent, 16)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subs[changeID] == nil {
		b.subs[changeID] = make(map[chan *pb.ChangeEvent]struct{})
	}
	b.subs[changeID][ch] = struct{}{}
	return ch
}

// unsubscribe removes a subscriber.
func (b *eventBus) unsubscribe(changeID string, ch chan *pb.ChangeEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if subs, ok := b.subs[changeID]; ok {
		delete(subs, ch)
		if len(subs) == 0 {
			delete(b.subs, changeID)
		}
	}
}

// publishEvent fans an event out to all subscribers of the change. It
// is non-blocking: subscribers whose channel buffer is full are
// skipped (the event is dropped for that subscriber). This prevents one
// slow watcher from blocking the publisher.
func (s *ChangeService) publishEvent(ev *pb.ChangeEvent) {
	s.eventMu.Lock()
	bus := s.eventBus
	s.eventMu.Unlock()
	if bus == nil {
		return
	}
	// The fan-out iterates the live subscriber map, so it must hold bus.mu
	// for the whole loop: unsubscribe deletes entries from it concurrently,
	// and iterating an unsynchronised map while another goroutine writes it
	// is a data race (and can crash the process on map corruption). The
	// sends are non-blocking (select/default), so the lock is never held
	// longer than the map walk itself.
	bus.mu.Lock()
	defer bus.mu.Unlock()
	for ch := range bus.subs[ev.GetChangeId()] {
		select {
		case ch <- ev:
		default:
			// Channel full; drop the event for this subscriber. The
			// counter keeps the loss observable (exposed via the event
			// bus stats) instead of failing completely silently.
			atomic.AddInt64(&bus.dropped, 1)
			log.WarnCtx(context.Background(), "change event dropped for slow subscriber",
				"change_id", ev.GetChangeId(), "event_type", ev.GetEventType(), "total_dropped", atomic.LoadInt64(&bus.dropped))
		}
	}
}
