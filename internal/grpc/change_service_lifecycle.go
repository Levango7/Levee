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
	"strings"
	"time"

	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/pause"
	"github.com/nexus/levee/internal/permission"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/retrybudget"
	"github.com/nexus/levee/internal/risk"
	"github.com/nexus/levee/internal/rollback"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// casRunStatus settles a run from "running" to final via a compare-and-set.
// It reports whether this executor won the settle and mutates run in place
// with the authoritative status:
//
//   - CAS success (true): run.Status/UpdatedAt reflect final; the caller
//     owns the terminal transition and publishes it.
//   - CAS failure (false): another actor (failover takeover → interrupted,
//     a concurrent pause → paused) already moved the run; run is re-read so
//     run.Status names the winner's state. The caller must NOT publish a
//     transition — the winning actor owns the event.
//   - Store error (false): run.Status stays final (best effort); the
//     caller reports the error it already has.
//
// This is the single choke point that keeps a late executor from over-
// writing a terminal state another actor already wrote (B1).
func (s *ChangeService) casRunStatus(ctx context.Context, run *state.Run, final string) (won bool) {
	now := time.Now().UTC()
	// From-side through the vocabulary: this CAS is the choke point that
	// keeps a late executor from overwriting another actor's terminal
	// state. A hand-spelled `from` that stops matching makes every late
	// executor WIN the CAS it must lose — the exact overwrite this
	// function exists to prevent.
	ok, err := s.store.UpdateRunStatusIf(ctx, run.ID, runstatus.StatusRunning, final, now)
	if err != nil {
		log.Warn("terminal status CAS failed", "run_id", run.ID, "error", err)
		return false
	}
	if ok {
		run.Status = final
		run.UpdatedAt = now
		return true
	}
	// Lost the race: surface the winner's state.
	if latest, lerr := s.store.GetRun(ctx, run.ID); lerr == nil && latest != nil {
		run.Status = latest.Status
		run.UpdatedAt = latest.UpdatedAt
	}
	return false
}

func (s *ChangeService) PauseChange(ctx context.Context, req *pb.PauseRequest) (*pb.Change, error) {
	return s.transitionStatus(ctx, req.GetChangeId(), "paused", "pause", req.GetReason())
}

// ResumeChange resumes a paused change.
func (s *ChangeService) ResumeChange(ctx context.Context, req *pb.PauseRequest) (*pb.Change, error) {
	return s.transitionStatus(ctx, req.GetChangeId(), "running", "resume", req.GetReason())
}

// transitionStatus is the shared implementation for Pause/Resume. It
// loads the run, validates the transition, updates the store and
// records an audit entry. The action parameter is recorded in the
// audit log; the newStatus parameter is the target status.
func (s *ChangeService) transitionStatus(ctx context.Context, runID, newStatus, action, reason string) (*pb.Change, error) {
	return s.transitionStatusWith(ctx, runID, newStatus, action, reason, permissionActionForStatus(action), false)
}

// permissionActionForStatus maps a pause/resume audit action to the matrix
// action that authorises it. Both spellings come from different owners
// (state.AuditAction* / permission.Action*), so the mapping is written out
// rather than assumed equal: a rename on either side has to come through here.
func permissionActionForStatus(action string) string {
	switch action {
	case "pause":
		return permission.ActionPause
	case "resume":
		return permission.ActionResume
	case state.AuditActionCancel:
		return permission.ActionCancel
	default:
		return action
	}
}

// transitionStatusWith is the shared implementation for Pause/Resume/Cancel. It
// loads the run, authorises the caller against the run's own environment,
// validates the transition, updates the store and records an audit entry. The
// action parameter is recorded in the audit log; permissionAction is the matrix
// action that authorises it; force relaxes the state guard (cancel only).
func (s *ChangeService) transitionStatusWith(ctx context.Context, runID, newStatus, action, reason, permissionAction string, force bool) (*pb.Change, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", runID)
	}

	// Authorised against the run's DECLARED environment, which is why the gate
	// sits after the load: a caller who may not act in this change's
	// environment must not be able to stop, pause or resume it. The refusal
	// precedes every effect below — status write, audit row, event, trace seal.
	if err := authorizeResource(ctx, s.authz, envOf(run), permissionAction, "change status transition"); err != nil {
		return nil, err
	}

	// Delegate to the pause manager when available — it enforces the
	// full state machine and writes its own audit entries. Only the two
	// statuses it owns go through it; a cancel falls through to the direct
	// transition, exactly as before this gate was added.
	if s.pause != nil && (newStatus == runstatus.StatusPaused || newStatus == runstatus.StatusRunning) {
		switch newStatus {
		case "paused":
			if err := s.pause.PauseRun(ctx, runID, actorFromCtx(ctx)); err != nil {
				return nil, mapPauseError(err, runID)
			}
		case "running":
			if err := s.pause.ResumeRun(ctx, runID, actorFromCtx(ctx)); err != nil {
				return nil, mapPauseError(err, runID)
			}
		}
		// Reload to pick up the pause manager's changes.
		run, err = s.store.GetRun(ctx, runID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "reload run: %v", err)
		}
		if run == nil {
			// Deleted between the first load and the reload; surfacing the
			// zero-value run as a "paused"/"running" change would lie.
			return nil, status.Errorf(codes.NotFound, "change %q not found", runID)
		}
		return runToPB(run), nil
	}

	// Fallback: direct status transition.
	oldStatus := run.Status
	if !force && !isValidTransition(oldStatus, newStatus) {
		return nil, status.Errorf(codes.FailedPrecondition, "cannot transition from %q to %q (use force=true to override)", oldStatus, newStatus)
	}
	now := time.Now().UTC()
	run.Status = newStatus
	run.UpdatedAt = now
	if err := s.store.UpdateRun(ctx, run); err != nil {
		return nil, status.Errorf(codes.Internal, "update run: %v", err)
	}

	s.recordAudit(ctx, &state.Audit{
		ID:        newID("aud-"),
		RunID:     runID,
		Action:    action,
		Actor:     actorFromCtx(ctx),
		Target:    runID,
		Result:    newStatus,
		Timestamp: now,
	})

	s.publishEvent(&pb.ChangeEvent{
		ChangeId:  runID,
		EventType: "status_changed",
		OldStatus: oldStatus,
		NewStatus: newStatus,
		Message:   reason,
		Timestamp: now.Unix(),
	})

	// Both direct-transition paths land here: pause/resume (via
	// transitionStatus) and cancel (via transitionStatusWithForce). A
	// Both direct-transition paths land here: pause/resume and cancel, which
	// share this implementation (transitionStatusWith). A TERMINAL transition
	// closes the run's trace set, so its per-run trace chain can seal; mid-run
	// transitions (paused/running) must not seal —
	// every trace written afterwards would land outside the chain and
	// surface as empty_hash at verification. Same best-effort-but-loud
	// contract as the Apply funnel's seal.
	if runstatus.IsTerminal(newStatus) {
		s.sealTraceChain(ctx, runID, newStatus)
	}

	return runToPB(run), nil
}

// mapPauseError converts a pause-manager error into a gRPC status error.
// Matching uses errors.Is against the sentinel errors exported by
// internal/pause; the previous substring sniffing misclassified wrapped
// errors and broke whenever a message was reworded.
func mapPauseError(err error, runID string) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, pause.ErrRunNotFound):
		return status.Errorf(codes.NotFound, "change %q not found", runID)
	case errors.Is(err, pause.ErrNotPausable), errors.Is(err, pause.ErrNotResumable):
		return status.Errorf(codes.FailedPrecondition, "%v", err)
	case errors.Is(err, pause.ErrPermissionDenied):
		return status.Errorf(codes.PermissionDenied, "%v", err)
	case errors.Is(err, pause.ErrEmptyRunID), errors.Is(err, pause.ErrEmptyActor):
		return status.Errorf(codes.InvalidArgument, "%v", err)
	default:
		return status.Errorf(codes.Internal, "pause: %v", err)
	}
}

// isValidTransition reports whether a direct status transition is
// legal. This is a simplified subset of the full state machine; the
// pause manager enforces the complete rules when available.
//
// Status vocabulary (see TemplateService.InstantiateTemplate for where
// each is produced):
//
//	draft    — created by CreateChange/CloneChange
//	pending  — created by InstantiateTemplate (normal)
//	planned  — created by InstantiateTemplate (dry-run preview)
//	approved — approved draft/pending
//	running / paused / completed / failed / cancelled /
//	rolled_back / rejected / archived — lifecycle states
//	rolled_back_partial / rollback_incomplete — terminal: D-2 v2 rollback
//	          verdicts (some compensation missing / none completed);
//	          distinct from rolled_back so a clean rollback is never
//	          claimed when state was not fully restored
//	interrupted — terminal: the executor node died mid-flight and the
//	              cluster takeover settled the run (cluster mode only);
//	              re-drive explicitly via RetryChange
func isValidTransition(from, to string) bool {
	switch to {
	case runstatus.StatusPaused:
		return from == runstatus.StatusRunning || from == runstatus.StatusPending
	case runstatus.StatusRunning:
		// planned/draft enter running only via ApplyChange with
		// auto-approve; listing them here keeps Cancel/Pause-style direct
		// transitions consistent with that vocabulary.
		return from == runstatus.StatusPaused || from == runstatus.StatusPending ||
			from == runstatus.StatusApproved || from == runstatus.StatusDraft ||
			from == runstatus.StatusPlanned
	case runstatus.StatusCancelled:
		// interrupted is a TAKEOVER terminal: the executor died and the
		// cluster wrote the verdict — cancelling afterwards would rewrite
		// history the audit chain already recorded.
		return from != runstatus.StatusCompleted && from != runstatus.StatusCancelled &&
			from != runstatus.StatusArchived && from != runstatus.StatusInterrupted
	// archived: every terminal outcome is archivable, including the D-2 v2
	// rollback verdicts (rolled_back_partial / rollback_incomplete) — an
	// operator must be able to seal the history of a partially-rolled-back
	// change exactly like a clean one.
	case runstatus.StatusArchived:
		return from == runstatus.StatusCompleted || from == runstatus.StatusFailed ||
			from == runstatus.StatusCancelled || from == runstatus.StatusRolledBack ||
			from == runstatus.StatusRolledBackPartial || from == runstatus.StatusRollbackIncomplete ||
			from == runstatus.StatusInterrupted || from == runstatus.StatusDraft ||
			from == runstatus.StatusPlanned
	default:
		return false
	}
}

// --- PauseAll / ResumeAll --------------------------------------------------

// PauseAll pauses every running or pending change, optionally
// restricted to the supplied teams/environments. It returns the IDs of
// the changes that were paused and those that were skipped (e.g.
// already completed).
func (s *ChangeService) PauseAll(ctx context.Context, req *pb.PauseAllRequest) (*pb.PauseAllResponse, error) {
	return s.bulkTransition(ctx, runstatus.StatusPaused, state.AuditActionPauseAll, req.GetTeams(), req.GetEnvironments(), req.GetReason())
}

// ResumeAll resumes every paused change.
func (s *ChangeService) ResumeAll(ctx context.Context, req *pb.PauseAllRequest) (*pb.PauseAllResponse, error) {
	return s.bulkTransition(ctx, runstatus.StatusRunning, state.AuditActionResumeAll, req.GetTeams(), req.GetEnvironments(), req.GetReason())
}

// bulkTransition is the shared implementation for PauseAll/ResumeAll.
func (s *ChangeService) bulkTransition(ctx context.Context, targetStatus, action string, teams, envs []string, reason string) (*pb.PauseAllResponse, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	// Authorise the fleet-wide action before a single run is read or touched.
	// The decision is made on the VERIFIED subject, not the audit actor:
	// actorFromCtx documents itself as "never for authorization decisions",
	// and under a shared --token any holder may claim any actor string — a
	// grant list keyed on that name is a lock you can hand the key to by
	// shouting its name. Callers with nothing to prove are refused rather than
	// allowed, because this is a write that stops every change at once.
	if s.bulkAuth != nil {
		granted := pause.PermissionPauseAll
		if targetStatus == "running" {
			granted = pause.PermissionResumeAll
		}
		subject := SubjectFromContext(ctx)
		// Ask the checker in every case, including "no subject": its denial
		// recorder is what puts `permission.denied` in the audit table, and a
		// rejected fleet-wide action with no provable name is exactly the kind
		// of event an auditor asks about.
		grantedOK := s.bulkAuth.HasPermission(subject, granted)
		if subject == "" {
			return nil, status.Errorf(codes.Unauthenticated,
				"%s requires a provable identity: the bulk grant list cannot judge an asserted "+
					"actor name. Authenticate with a named token (--auth-token name=secret), SSO or OIDC.",
				action)
		}
		if !grantedOK {
			return nil, status.Errorf(codes.PermissionDenied,
				"%s denied for subject %q: %q is not granted (see `levee authz explain --subject %s`)",
				action, subject, granted, subject)
		}
	}

	// Candidate filter applied before isValidTransition. ResumeAll may
	// ONLY touch runs whose current status is "paused": the generic
	// running-transition rule (paused|pending|approved|draft|planned →
	// running) would otherwise let ResumeAll silently start drafts,
	// pending approvals and completed-cycle runs, which is not what
	// "resume" means. PauseAll keeps its existing sources via
	// isValidTransition below.
	allowedSources := map[string]bool{}
	if targetStatus == "running" {
		allowedSources["paused"] = true
	}

	runs, err := s.store.ListRuns(ctx, state.RunFilter{Limit: 0})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list runs: %v", err)
	}

	teamSet := toSet(teams)
	envSet := toSet(envs)

	resp := &pb.PauseAllResponse{}
	now := time.Now().UTC()
	for _, run := range runs {
		// Apply team/environment filters. We reuse the IncidentID
		// field as the environment marker; teams are not currently
		// stored on the run, so the team filter is best-effort.
		if len(envSet) > 0 && !envSet[run.IncidentID] {
			continue
		}
		_ = teamSet // team filtering would go here once runs carry a team field.

		if len(allowedSources) > 0 && !allowedSources[run.Status] {
			resp.SkippedChangeIds = append(resp.SkippedChangeIds, run.ID)
			continue
		}

		if !isValidTransition(run.Status, targetStatus) {
			resp.SkippedChangeIds = append(resp.SkippedChangeIds, run.ID)
			continue
		}

		oldStatus := run.Status
		run.Status = targetStatus
		run.UpdatedAt = now
		if err := s.store.UpdateRun(ctx, run); err != nil {
			log.Warn("bulk transition failed for run", "run_id", run.ID, "error", err)
			resp.SkippedChangeIds = append(resp.SkippedChangeIds, run.ID)
			continue
		}
		resp.PausedChangeIds = append(resp.PausedChangeIds, run.ID)

		s.recordAudit(ctx, &state.Audit{
			ID:        newID("aud-"),
			RunID:     run.ID,
			Action:    action,
			Actor:     actorFromCtx(ctx),
			Target:    run.ID,
			Result:    targetStatus,
			Timestamp: now,
		})

		s.publishEvent(&pb.ChangeEvent{
			ChangeId:  run.ID,
			EventType: "status_changed",
			OldStatus: oldStatus,
			NewStatus: targetStatus,
			Message:   reason,
			Timestamp: now.Unix(),
		})
	}
	resp.Count = int32(len(resp.PausedChangeIds))
	return resp, nil
}

// toSet converts a slice to a set for fast membership testing.
func toSet(items []string) map[string]bool {
	set := make(map[string]bool, len(items))
	for _, item := range items {
		set[item] = true
	}
	return set
}

// --- CancelChange ----------------------------------------------------------

// CancelChange cancels a change. Cancellation is terminal: the run
// cannot be resumed after being cancelled.
func (s *ChangeService) CancelChange(ctx context.Context, req *pb.CancelRequest) (*pb.Change, error) {
	return s.transitionStatusWith(ctx, req.GetChangeId(), runstatus.StatusCancelled, state.AuditActionCancel,
		req.GetReason(), permission.ActionCancel, req.GetForce())
}

// --- RetryChange / RetryHost -----------------------------------------------

// RetryChange re-executes a failed change. When the EngineAdapter is
// configured it delegates to EngineAdapter.Retry; otherwise it
// transitions the run back to "draft" so it can be re-planned.
func (s *ChangeService) RetryChange(ctx context.Context, req *pb.RetryRequest) (*pb.Change, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	run, err := s.store.GetRun(ctx, req.GetChangeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", req.GetChangeId())
	}
	// A retry re-drives execution through the full approval/fencing/evidence
	// gates, so it takes the execution action, not a separate `retry` verb the
	// matrix does not have. The gate precedes the budget check below so a
	// refusal is never reported as an exhausted budget.
	if err := s.authorize(ctx, run, permission.ActionApply, "retry"); err != nil {
		return nil, err
	}

	// interrupted (cluster takeover verdict) is retryable by design
	// (design-cluster-failover.md §7.5-Q1): the takeover deliberately
	// never re-executes anything, so RetryChange is the machine entry
	// point for re-driving an interrupted change from its clean,
	// hash-bound plan. It is NOT auto-resume: retry is a fresh, explicit
	// execution through the full approval/fencing/evidence gates.
	//
	// D-2 v2: rolled_back_partial / rollback_incomplete are retryable too
	// — they are failure-family terminals (the forward apply failed and
	// the rollback did not fully settle the state), and without a retry
	// entry they would be dead-end statuses the apply path refuses
	// (status guard: approved only).
	// Admission set lives in runstatus.RetryAdmitted — the single source of
	// truth for the run status vocabulary (see internal/runstatus). Both the
	// guard and the message are derived from that one list, so the operator
	// text cannot drift from the behaviour either.
	if !runstatus.InRetryAdmitted(run.Status) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"can only retry %s changes; current status: %q",
			runstatus.JoinRetryAdmitted(), run.Status)
	}

	// Retry budget: the cap is a documented product promise
	// (docs/levee-api.md: 重试次数有上限（默认 3），超限升级人工) and this
	// RPC used to be the way around it — it did not count at all, so a
	// console user could retry past the limit the CLI enforces. Checked
	// BEFORE the replan branch on purpose: replan re-generates a plan and
	// re-executes, so exempting it would make it the new bypass.
	//
	// The escalation the docs name (超限升级人工) stays reachable: re-planning
	// through PlanChange + approval + apply is a different lifecycle and is
	// not a retry (and is judged by its own `plan` authorization).
	runAttempts, err := retrybudget.RunUsage(ctx, s.store, run.ID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "count retries: %v", err)
	}
	if retrybudget.Exhausted(runAttempts) {
		return nil, status.Errorf(codes.ResourceExhausted,
			"change %q has reached the retry limit (%d/%d); escalate instead of retrying (re-plan and apply, or clone the change)",
			run.ID, runAttempts, retrybudget.MaxAttempts)
	}

	oldStatus := run.Status

	// Retry executes a persisted plan without going through ApplyChange's
	// status guard, so the AI governance gate must run here too: otherwise a
	// failed AI change could re-execute after its manifest expired, or after
	// its plan/approval binding drifted. A replan is exempt because it does
	// not execute the old plan; the engine hands the new plan back for a fresh
	// approval instead.
	if !req.GetReplan() {
		if err := s.verifyAIProposalGovernance(ctx, run); err != nil {
			return nil, err
		}
		// Non-replan executes the stored artifact; pin it to the hash this
		// path just gated. (A replan mints a new artifact and checks its own
		// approval, so it must not be pinned to the old hash.)
		ctx = plan.WithExpectedPlanHash(ctx, run.PlanHash)
	}

	if s.engine != nil && s.engine.Retry != nil {
		// Only the executing path needs the approval/plan binding; the
		// no-engine fallback below merely resets the run to draft.
		if !req.GetReplan() {
			if err := s.requireApprovedPlan(ctx, run); err != nil {
				return nil, err
			}
		}
		if err := s.engine.Retry(ctx, req.GetChangeId(), req.GetReplan(), req.GetTargetHosts()); err != nil {
			// A re-plan that no approved approval covers is a governance
			// outcome, not an engine fault: the engine persisted the fresh
			// plan and handed the run back to the approval flow without
			// executing anything. Report it as FailedPrecondition so the
			// operator is told to approve the new plan (REST: 412) instead
			// of seeing an opaque 500.
			if errors.Is(err, tenant.ErrQuotaExceeded) {
				return nil, status.Errorf(codes.ResourceExhausted, "concurrent change quota exceeded: %v", err)
			}
			if errors.Is(err, ErrReplanNeedsApproval) {
				return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
			}
			// The engine's retry transition is a plan-hash-bound CAS. A lost
			// CAS is a governed conflict (the stored plan changed under the
			// retry), not an internal fault: preserve the engine's 412 code.
			if st, ok := status.FromError(err); ok && st.Code() == codes.FailedPrecondition {
				return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
			}
			return nil, status.Errorf(codes.Internal, "engine retry: %v", err)
		}
		// The engine retried synchronously and owns the run's status
		// lifecycle (CAS into "running", terminal write out). Re-read the
		// run so the response, audit and event reflect the actual outcome
		// instead of blindly claiming "running".
		run, err = s.store.GetRun(ctx, req.GetChangeId())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "get run after retry: %v", err)
		}
		if run == nil {
			return nil, status.Errorf(codes.NotFound, "change %q not found", req.GetChangeId())
		}
		now := time.Now().UTC()
		s.recordAudit(ctx, &state.Audit{
			ID:        newID("aud-"),
			RunID:     run.ID,
			Action:    state.AuditActionRetry,
			Actor:     actorFromCtx(ctx),
			Target:    run.ID,
			Result:    run.Status,
			Timestamp: now,
		})
		s.publishEvent(&pb.ChangeEvent{
			ChangeId:  run.ID,
			EventType: "status_changed",
			OldStatus: oldStatus,
			NewStatus: run.Status,
			Message:   "retry finished",
			Timestamp: now.Unix(),
		})
		return runToPB(run), nil
	}

	// No-engine fallback: reset the run to "draft" so it can be re-planned
	// and re-applied, matching this function's contract — claiming "running"
	// without an executor left the change stuck in a state nothing would
	// ever finish.
	newStatus := runstatus.StatusDraft
	now := time.Now().UTC()
	ok, err := s.store.UpdateRunStatusIf(ctx, run.ID, oldStatus, newStatus, now)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "update run: %v", err)
	}
	if !ok {
		return nil, status.Errorf(codes.FailedPrecondition,
			"change %q left status %q while retrying; the outcome was not recorded",
			run.ID, oldStatus)
	}
	run.Status = newStatus
	run.UpdatedAt = now

	s.recordAudit(ctx, &state.Audit{
		ID:        newID("aud-"),
		RunID:     run.ID,
		Action:    state.AuditActionRetry,
		Actor:     actorFromCtx(ctx),
		Target:    run.ID,
		Result:    newStatus,
		Timestamp: now,
	})

	s.publishEvent(&pb.ChangeEvent{
		ChangeId:  run.ID,
		EventType: "status_changed",
		OldStatus: oldStatus,
		NewStatus: newStatus,
		Message:   "retry triggered",
		Timestamp: now.Unix(),
	})

	return runToPB(run), nil
}

// RetryHost retries a specific subset of hosts within a change. It does
// not change the overall run status; it merely records the retry
// intent and (when the engine is available) triggers re-execution on
// the specified hosts.
func (s *ChangeService) RetryHost(ctx context.Context, req *pb.RetryHostRequest) (*pb.Change, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	run, err := s.store.GetRun(ctx, req.GetChangeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", req.GetChangeId())
	}

	// An empty host list is not "all hosts" here — RetryChange is the RPC
	// for that (its host subset is optional). Accepting it silently would
	// record a retry that retried nothing, which is worse than a refusal:
	// the audit row would claim work that never happened.
	if len(req.GetHosts()) == 0 {
		return nil, status.Errorf(codes.InvalidArgument,
			"retry-host requires an explicit host list; use RetryChange to retry every failed host")
	}
	// Same execution action as RetryChange; checked before the budget loop so a
	// refusal is always the permission one.
	if err := s.authorize(ctx, run, permission.ActionApply, "retry-host"); err != nil {
		return nil, err
	}

	// Per-host budget, checked BEFORE the engine call so a refused retry
	// does not execute: the budget is the refused thing, not a report
	// afterwards. Same implementation the CLI's retry-host uses
	// (internal/retrybudget), so the two cannot disagree about the cap.
	exhausted := make([]string, 0, len(req.GetHosts()))
	for _, host := range req.GetHosts() {
		attempts, err := retrybudget.HostUsage(ctx, s.store, run.ID, host)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "count retries: %v", err)
		}
		if retrybudget.Exhausted(attempts) {
			exhausted = append(exhausted, host)
		}
	}
	if len(exhausted) > 0 {
		return nil, status.Errorf(codes.ResourceExhausted,
			"host(s) %s in change %q have reached the retry limit (%d each); escalate instead of retrying",
			strings.Join(exhausted, ", "), run.ID, retrybudget.MaxAttempts)
	}

	// Same governance gate as RetryChange: this path executes the stored plan
	// for a host subset without passing through ApplyChange's guards.
	if err := s.verifyAIProposalGovernance(ctx, run); err != nil {
		return nil, err
	}
	ctx = plan.WithExpectedPlanHash(ctx, run.PlanHash)

	if s.engine != nil && s.engine.Retry != nil {
		// The no-engine path only records retry intent; only an actual
		// execution must prove an approved plan for the current hash.
		if err := s.requireApprovedPlan(ctx, run); err != nil {
			return nil, err
		}
		if err := s.engine.Retry(ctx, req.GetChangeId(), false, req.GetHosts()); err != nil {
			if st, ok := status.FromError(err); ok && st.Code() == codes.FailedPrecondition {
				return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
			}
			return nil, status.Errorf(codes.Internal, "engine retry-host: %v", err)
		}
	}

	now := time.Now().UTC()
	// One row per host, in the shape the retry budget reads. This path used to
	// write a single row with Action "retry-host" and a comma-joined host list
	// as its Target, while cmd/levee's countHostRetries counts rows by
	// Action == "retry_host" and Target == "<run>/<host>" — so a retry through
	// the API was invisible to the CLI's per-host budget, and the cap the CLI
	// documents ("重试次数有上限（默认 3）", docs/levee-api.md) could be exceeded
	// by retrying here instead. Writing per host also matches what a
	// multi-host retry IS: N independent retries, one per host.
	for _, host := range req.GetHosts() {
		s.recordAudit(ctx, &state.Audit{
			ID:        newID("aud-"),
			RunID:     run.ID,
			Action:    state.AuditActionRetryHost,
			Actor:     actorFromCtx(ctx),
			Target:    state.AuditTargetHost(run.ID, host),
			Result:    run.Status,
			Timestamp: now,
		})
	}

	return runToPB(run), nil
}

// --- RollbackChange --------------------------------------------------------

// RollbackChange rolls back a completed or failed change. It delegates
// to the EngineAdapter when available.
func (s *ChangeService) RollbackChange(ctx context.Context, req *pb.RollbackRequest) (*pb.RollbackResponse, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	run, err := s.store.GetRun(ctx, req.GetChangeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", req.GetChangeId())
	}

	if err := s.authorize(ctx, run, permission.ActionRollback, "rollback"); err != nil {
		return nil, err
	}

	// D-2 v2: rolled_back_partial / rollback_incomplete are exactly the
	// states a manual rollback exists to remediate — the automatic
	// compensation left a gap, and finishing it must not require a
	// re-apply first. A clean rolled_back stays excluded: there is
	// nothing left to undo (double-undo protection).
	// Admission set lives in runstatus.RollbackAdmitted (see internal/runstatus);
	// the message is derived from the same list.
	if !runstatus.InRollbackAdmitted(run.Status) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"can only rollback %s changes; current status: %q",
			runstatus.JoinRollbackAdmitted(), run.Status)
	}

	// Spec-mandated risk-level enforcement (leveelang-spec.md §8.1):
	// high / emergency changes MUST NOT be auto-approved. Rollback is
	// itself a destructive production action, so the same rule that guards
	// apply guards it here.
	if risk.AutoApproveForbidden(run.ApprovalLevel) && req.GetAutoApprove() {
		return nil, status.Errorf(codes.PermissionDenied,
			"change %q is a %s-risk change: auto_approve is not permitted on rollback (the spec forces auto_approve=false for high/emergency)",
			req.GetChangeId(), run.ApprovalLevel)
	}

	now := time.Now().UTC()
	oldStatus := run.Status

	// Rollback also re-loads the plan to drive compensations; pin it to the
	// artifact the run is currently approved against.
	ctx = plan.WithExpectedPlanHash(ctx, run.PlanHash)
	// Delegate to the engine when available.
	if s.engine != nil && s.engine.Rollback != nil {
		out, err := s.engine.Rollback(ctx, req.GetChangeId(), req.GetRunId(), req.GetAutoApprove(), req.GetDryRun())
		// An incomplete rollback is an OUTCOME, not a server fault. Before this
		// branch existed every non-nil error became codes.Internal and the run was
		// never rewritten — so a manual attempt that dispatched compensations and
		// could not finish left the record claiming the pre-attempt status while
		// the targets had already been touched. Report it truthfully instead:
		// Success=false plus a status that says what happened, and it stays inside
		// the rollback-admitted set so the operator can try again.
		incomplete := errors.Is(err, rollback.ErrIncomplete)
		if err != nil && !incomplete {
			return nil, status.Errorf(codes.Internal, "engine rollback: %v", err)
		}
		if req.GetDryRun() {
			// A preview persists NOTHING: no run status rewrite, no audit
			// row, no event. It answers "what would this do?" and stops.
			//
			// This branch exists because the flag used to be ignored
			// altogether: the console's remediation wizard asked the
			// endpoint for a preview and got a real rollback — the
			// compensations ran on production hosts BEFORE the operator
			// was asked to confirm, and the dialog then reported the
			// already-executed hosts as "still to do".
			return &pb.RollbackResponse{
				Change:          runToPB(run),
				Success:         true,
				RolledBackHosts: out.RolledBackHosts,
				SkippedHosts:    out.SkippedHosts,
				Message:         rollbackPreviewMessage(out),
			}, nil
		}
		newStatus := runstatus.StatusRolledBack
		message := "rollback completed"
		if incomplete {
			newStatus = runstatus.StatusRollbackIncomplete
			message = fmt.Sprintf("rollback incomplete: %v", err)
			log.Warn("manual rollback did not fully restore the targets; status records the outcome",
				"change_id", run.ID, "error", err)
		}
		now := time.Now().UTC()
		// Bind the terminal write to the plan the engine compensated. A
		// PlanChange is allowed while a failed/completed run is rolled back;
		// matching only status would record a plan that never ran.
		ok, err := s.store.UpdateRunStatusIfPlanHash(ctx, run.ID, oldStatus, newStatus, run.PlanHash, now)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "update run after rollback: %v", err)
		}
		if !ok {
			return nil, status.Errorf(codes.FailedPrecondition,
				"change %q left status %q while rolling back; the outcome was not recorded",
				run.ID, oldStatus)
		}
		run.Status = newStatus
		run.UpdatedAt = now

		s.recordAudit(ctx, &state.Audit{
			ID:        newID("aud-"),
			RunID:     run.ID,
			Action:    state.AuditActionRollback,
			Actor:     actorFromCtx(ctx),
			Target:    out.RunID,
			Result:    newStatus,
			Timestamp: now,
		})

		s.publishEvent(&pb.ChangeEvent{
			ChangeId:  run.ID,
			EventType: "status_changed",
			OldStatus: oldStatus,
			NewStatus: newStatus,
			Message:   message,
			Timestamp: now.Unix(),
		})

		return &pb.RollbackResponse{
			Change:          runToPB(run),
			RollbackRunId:   out.RunID,
			Success:         !incomplete,
			RolledBackHosts: out.RolledBackHosts,
			SkippedHosts:    out.SkippedHosts,
			Message:         message,
		}, nil
	}

	// Fallback: just mark the run as rolled_back.
	if req.GetDryRun() {
		// No engine is wired, so there is no plan to walk and no
		// compensation to dispatch. A preview can only say that the
		// commit would change the record and touch no host — and it must
		// not change the record itself: a preview that rewrites the run
		// is the very bug this branch exists to end.
		return &pb.RollbackResponse{
			Change:  runToPB(run),
			Success: true,
			Message: "rollback preview: no execution engine is wired, so the rollback would only mark the change rolled back; no host would be compensated",
		}, nil
	}
	ok, err := s.store.UpdateRunStatusIfPlanHash(ctx, run.ID, oldStatus, runstatus.StatusRolledBack, run.PlanHash, now)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "update run: %v", err)
	}
	if !ok {
		return nil, status.Errorf(codes.FailedPrecondition,
			"change %q left status %q while rolling back; the outcome was not recorded",
			run.ID, oldStatus)
	}
	run.Status = runstatus.StatusRolledBack
	run.UpdatedAt = now

	// Honour caller-supplied run scoping: when the request identifies the
	// original execution run, record the rollback against it so audits and
	// traces group both under the same execution.
	rollbackRunID := run.ID
	if req.GetRunId() != "" {
		rollbackRunID = req.GetRunId()
	}

	s.recordAudit(ctx, &state.Audit{
		ID:        newID("aud-"),
		RunID:     run.ID,
		Action:    state.AuditActionRollback,
		Actor:     actorFromCtx(ctx),
		Target:    rollbackRunID,
		Result:    runstatus.StatusRolledBack,
		Timestamp: now,
	})

	s.publishEvent(&pb.ChangeEvent{
		ChangeId:  run.ID,
		EventType: "status_changed",
		OldStatus: oldStatus,
		NewStatus: "rolled_back",
		Message:   "rollback completed",
		Timestamp: now.Unix(),
	})

	return &pb.RollbackResponse{
		Change:        runToPB(run),
		RollbackRunId: rollbackRunID,
		Success:       true,
		Message:       "rollback completed (no engine; status only)",
	}, nil
}

// rollbackPreviewMessage renders a rollback preview's three buckets into one
// line the console can show verbatim: the hosts that would be compensated,
// the hosts that would be left alone, and the hosts with steps that have no
// usable compensation.
//
// The third group is named separately because it is neither of the other
// two: a step with no declared compensation (or one the policy refuses) is
// not "skipped" — it cannot be undone by ANY rollback, so reporting it as
// skipped would tell the operator it needs nothing.
//
// The wording says "steps", not "hosts", on purpose: a host can be in both
// the compensated list and the gap list (one of its steps has a usable
// compensation, another has none), so the count is of hosts carrying at
// least one such step — and the rollback still touches those hosts for the
// other steps.
func rollbackPreviewMessage(out RollbackOutcome) string {
	msg := fmt.Sprintf("rollback preview: %d host(s) would be compensated, %d would be left alone",
		len(out.RolledBackHosts), len(out.SkippedHosts))
	if len(out.Gaps) > 0 {
		msg += fmt.Sprintf(", %d host(s) carry steps with no usable compensation (the rollback cannot undo those steps — they need a human)", len(out.Gaps))
	}
	return msg
}

// --- approval settlement ----------------------------------------------------

// SettleState is the outcome of SettleApproval.
type SettleState int

const (
	// SettleNone means no approval rows exist for the run (nothing to
	// settle — the pre-kickoff behaviour, where a decision surface acted
	// directly on the run).
	SettleNone SettleState = iota
	// SettlePending means the approval chain is still in progress
	// (partial quorum, e.g. 1/2 approves). The run MUST stay in its
	// pre-decision state so a later apply cannot ride an unfinished
	// quorum.
	SettlePending
	// SettleApproved means the quorum was reached; the run moved to
	// "approved".
	SettleApproved
	// SettleRejected means a one-vote veto landed; the run moved to
	// "rejected".
	SettleRejected
	// SettleExpired means the only approval rows are expired (kicked
	// off, then superseded by a re-plan, and nobody decided). The run
	// stays untouched — the fresh pending row from the re-plan is what
	// the next decision settles on.
	SettleExpired
)

// terminalRunStatuses lists run statuses that settlement must never
// overwrite. A run already approved/rejected/running/settled carries a
// stronger verdict than any late-settling approval row: approval rows
// can be re-kicked-off by re-plans, and an approval that settled long
// after the run moved on (expired silently, decided by a stale approver
// path) must not resurrect or demote the run.
var terminalRunStatuses = map[string]bool{
	runstatus.StatusApproved:  true,
	runstatus.StatusRejected:  true,
	runstatus.StatusRunning:   true,
	runstatus.StatusCompleted: true,
	runstatus.StatusFailed:    true,
	// D-2 v2 rollback verdicts: terminal like rolled_back — a late
	// settlement must not resurrect or demote them either.
	runstatus.StatusRolledBack:         true,
	runstatus.StatusRolledBackPartial:  true,
	runstatus.StatusRollbackIncomplete: true,
	runstatus.StatusCancelled:          true,
	runstatus.StatusArchived:           true,
	runstatus.StatusInterrupted:        true,
}
