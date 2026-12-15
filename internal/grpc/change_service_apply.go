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
	"time"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/permission"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/risk"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ApplyChange triggers execution of a planned change: it transitions the run
// to "running" and delegates to the EngineAdapter. With no engine wired it
// REFUSES with FailedPrecondition instead of performing the transition —
// unlike the CLI's `levee apply`, which stays status-only and exits 0 with a
// warning. Callers that script both entry points must not read exit 0 as
// "batches executed".
func (s *ChangeService) ApplyChange(ctx context.Context, req *pb.ApplyChangeRequest) (*pb.ApplyResponse, error) {
	prepared, err := s.prepareApply(ctx, req)
	if err != nil {
		return nil, err
	}
	return s.executeApply(ctx, prepared)
}

// preparedApply is the already-authorised, already-CASed execution. StartChange
// runs the same prepare path before returning, while ApplyChange waits inline.
type preparedApply struct {
	run       *state.Run
	request   *pb.ApplyChangeRequest
	oldStatus string
}

var errApplyAlreadyClaimed = errors.New("apply execution already claimed")

type applyStatusTransition func(ctx context.Context, id, from, to string, updatedAt time.Time) (bool, error)

func (s *ChangeService) prepareApply(ctx context.Context, req *pb.ApplyChangeRequest) (*preparedApply, error) {
	return s.prepareApplyWithTransition(ctx, req, nil)
}

func (s *ChangeService) prepareApplyWithTransition(ctx context.Context, req *pb.ApplyChangeRequest, transition applyStatusTransition) (*preparedApply, error) {
	// Preflight (store configured + disconnect policy), ahead of everything
	// else: a partitioned serve must not admit work it cannot fence, and it
	// must say so before it spends a database round trip that would fail
	// deeper with a less actionable error. See preflightGuard.
	if err := s.preflightGuard(ctx); err != nil {
		return nil, err
	}

	// dry_run on this RPC is refused rather than ignored. The proto says
	// "only print the plan and exit", and the plan-printing path is
	// PlanChange — whose dry_run IS honoured. Honouring the flag here
	// would mean either executing while the caller asked for a preview,
	// or silently dropping it; both lie to the caller, and the first one
	// executes a production change. A refusal names the endpoint that
	// does answer the question.
	if req.GetDryRun() {
		return nil, status.Error(codes.FailedPrecondition,
			"ApplyChange does not support dry_run: use PlanChange (whose dry_run is honoured) to preview the plan, or apply for real")
	}

	run, err := s.store.GetRun(ctx, req.GetChangeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", req.GetChangeId())
	}

	// Policy authorisation precedes every other judgement: whether the caller
	// may touch this change at all is a different question from whether the
	// change is in a state that permits the action.
	if err := s.authorize(ctx, run, permission.ActionApply, "apply"); err != nil {
		return nil, err
	}

	// Governance gate for AI proposals (contracts/ai-change/v1 §6.2 final clause;
	// ADR-009 §2.3(4)). Runs ahead of the state guard and every CAS, so a refusal
	// leaves the run untouched.
	//
	// Scope, decided with the product owner: only Changes that arrived through AI
	// intake are governed, identified by a row in ai_proposal_manifests. A Change
	// with no manifest is not gated at all — manual Changes and pre-upgrade
	// deployments keep their current behaviour.
	//
	// fail-closed on purpose: a store that cannot serve the manifest means the
	// governance chain cannot be proven, which is refused rather than waved
	// through, matching ErrAIProposalUnavailable. Accepting here would let an
	// AI-proposed Change execute with no verifiable binding to its approval.
	if err := s.verifyAIProposalGovernance(ctx, run); err != nil {
		return nil, err
	}

	// State guard: without auto-approve only approved runs may be applied.
	// Drafts deliberately require autoApprove too — treating "draft" as an
	// applyable state let unreviewed changes reach production whenever a
	// client simply forgot to route them through the approval flow.
	if !req.GetAutoApprove() && run.Status != runstatus.StatusApproved {
		return nil, status.Errorf(codes.FailedPrecondition, "change %q is in %q state, cannot apply", req.GetChangeId(), run.Status)
	}

	// No engine wired: refuse instead of faking success. A run left in
	// "running" that never completes is worse than an explicit refusal,
	// and the status transition below is deliberately NOT applied.
	if s.engine == nil || s.engine.Run == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"no engine wired in this deployment: apply performs no execution (status-only mode); plan/approve/status tracking remain available")
	}

	// The engine executes the plan artifact persisted on the run — never
	// one re-derived at apply time. A run without a stored plan (created
	// before engine wiring, or never planned) is refused with guidance;
	// a stored plan whose hash no longer matches means the plan was
	// replaced or the row corrupted after approval, and is refused too.
	// Both refusals run before the status CAS so a refused apply leaves
	// the run untouched.
	if run.PlanJSON == "" {
		return nil, status.Errorf(codes.FailedPrecondition,
			"change %q has no persisted plan: call PlanChange (then approve) before applying; runs created before engine wiring require a fresh plan",
			req.GetChangeId())
	}
	if err := verifyStoredPlanHash(run); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	}

	// Spec-mandated risk-level enforcement (leveelang-spec.md §8.1):
	// high / emergency changes MUST NOT be auto-approved. autoApprove is a
	// CLIENT-SUPPLIED request field, so without this gate any caller could
	// bypass the approval chain outright by setting it — it must therefore
	// stay ahead of the plan/approval binding below, which autoApprove
	// would otherwise skip.
	//
	// It sits after the plan-presence and plan-integrity refusals because
	// run.ApprovalLevel only carries a tier once a plan exists AND an approval
	// service is wired — kickoffApproval returns early otherwise. Since schema v9
	// this IS the tier column: the create path writes the client's priority to
	// runs.priority and validates it at the entrypoint, so a priority word can only
	// be read here on pre-v9 rows — which is why AutoApproveForbidden still accepts
	// low/normal/urgent rather than failing closed on them. Consequence worth naming:
	// a caller can no longer trip this refusal by sending priority "high" (it used to
	// land in this column and read as a high tier by accident). Escalation now comes
	// from the derived tier alone, and a plan whose floor is high or emergency is
	// still refused.
	// Refusing an unplanned run for "medium-risk auto-approval" buries the
	// actionable answer — call PlanChange — so the ordering is load-bearing,
	// not cosmetic. The risk/impact table's own low|medium|high scale reaches neither
	// column: score bands map to tiers (standard/high/emergency), which is what
	// MaxLevel consumes, and the priority vocabulary is closed by validation.
	if risk.AutoApproveForbidden(run.ApprovalLevel) && req.GetAutoApprove() {
		return nil, status.Errorf(codes.PermissionDenied,
			"change %q is a %s-risk change: auto_approve is not permitted (the spec forces auto_approve=false for high/emergency); approve the plan through the approval chain instead",
			req.GetChangeId(), run.ApprovalLevel)
	}

	// Approval/plan binding (D-1 v2): with an execution engine and an
	// approval service wired, the run may only be applied when an approval
	// row that ATTESTs TO THE CURRENT plan revision is actually approved.
	// This is the final defence against the "approve v1, re-plan to v2, apply
	// v2 under a v1 approval" drift: the state guard above proves status
	// 'approved', but not WHICH plan that approval covered.
	// approvalPlanMatch owns the compatibility rule (empty plan_hash = legacy,
	// still authorises) and is shared with settlement so both gates agree.
	// autoApprove is an explicit bypass and skips this check.
	if !req.GetAutoApprove() && s.approval != nil {
		approvals, aerr := s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: run.ID, Status: "approved"})
		if aerr != nil {
			return nil, status.Errorf(codes.Internal, "list approvals: %v", aerr)
		}
		matched, legacy := false, false
		for _, a := range approvals {
			if ok, lg := approvalPlanMatch(a, run.PlanHash); ok {
				matched, legacy = true, lg
				break
			}
		}
		if !matched {
			return nil, status.Errorf(codes.FailedPrecondition,
				"change %q has no approved approval matching the current plan version %q; re-plan invalidated the prior approval — approve the new plan before applying", req.GetChangeId(), run.PlanHash)
		}
		if legacy {
			log.Warn("apply: authorising via legacy (empty plan_hash) approval; no plan binding", "run_id", run.ID)
		}
	}

	// Transition to running via a compare-and-set on the current status.
	// The guard above is advisory; the CAS makes it atomic so two
	// concurrent ApplyChange calls cannot both pass the status check and
	// double-execute the run (or clobber each other's terminal state).
	now := time.Now().UTC()
	oldStatus := run.Status
	if transition == nil {
		transition = s.store.UpdateRunStatusIf
	}
	ok, err := transition(ctx, run.ID, oldStatus, runstatus.StatusRunning, now)
	if errors.Is(err, errApplyAlreadyClaimed) {
		return nil, err
	}
	if errors.Is(err, tenant.ErrQuotaExceeded) {
		return nil, status.Errorf(codes.ResourceExhausted, "concurrent change quota exceeded: %v", err)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "update run to running: %v", err)
	}
	if !ok {
		// Another actor transitioned the run first; surface the current
		// state so the caller can react without a second round trip.
		latest, lerr := s.store.GetRun(ctx, req.GetChangeId())
		if lerr == nil && latest != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "change %q is in %q state, cannot apply", req.GetChangeId(), latest.Status)
		}
		return nil, status.Errorf(codes.FailedPrecondition, "change %q cannot be applied: concurrent status change", req.GetChangeId())
	}
	run.Status = runstatus.StatusRunning
	run.UpdatedAt = now

	// Record a trace for the apply start.
	_ = s.store.CreateTrace(ctx, &state.Trace{
		ID:        newID("trc-"),
		RunID:     run.ID,
		Event:     "apply_started",
		Actor:     actorFromCtx(ctx),
		PrevHash:  "",
		CurrHash:  "",
		Timestamp: now,
	})

	// Publish a status-changed event for watchers.
	s.publishEvent(&pb.ChangeEvent{
		ChangeId:  run.ID,
		EventType: "status_changed",
		OldStatus: oldStatus,
		NewStatus: runstatus.StatusRunning,
		Message:   "apply triggered",
		Timestamp: now.Unix(),
	})

	return &preparedApply{run: run, request: req, oldStatus: oldStatus}, nil
}

func (s *ChangeService) executeApply(ctx context.Context, prepared *preparedApply) (*pb.ApplyResponse, error) {
	run, req := prepared.run, prepared.request
	// Pin the execution to the artifact the gate above verified. The engine
	// reloads by change id; without the pin a concurrent PlanChange could
	// swap both plan and hash before that reload.
	ctx = plan.WithExpectedPlanHash(ctx, run.PlanHash)
	// Delegate to the engine when available.
	execRunID, success, phase, err := s.engine.Run(ctx, req.GetChangeId(), req.GetAutoApprove(), req.GetMaxConcurrency())
	if err != nil {
		// Mark the run as failed — via CAS from "running". A failed CAS
		// means another actor (failover takeover, a concurrent pause)
		// already moved the run; the executor must not blindly overwrite
		// that state with "failed", and the winning actor owns the event.
		if !s.casRunStatus(ctx, run, runstatus.StatusFailed) {
			return &pb.ApplyResponse{
				Change:  runToPB(run),
				RunId:   execRunID,
				Success: false,
				Message: fmt.Sprintf("engine error: %v; status superseded to %q", err, run.Status),
			}, status.Errorf(codes.FailedPrecondition, "engine: %v (run status was concurrently changed to %q)", err, run.Status)
		}
		s.publishEvent(&pb.ChangeEvent{
			ChangeId:  run.ID,
			EventType: "status_changed",
			OldStatus: runstatus.StatusRunning,
			NewStatus: runstatus.StatusFailed,
			Message:   err.Error(),
			Timestamp: run.UpdatedAt.Unix(),
		})
		// The run settled and its trace set is final (apply_started, plus
		// anything the executor recorded), so the per-run trace chain can
		// close. Best-effort like audit.Record — the verdict is already
		// durably written — but loud on failure: unsealed rows surface as
		// empty_hash at the next verification.
		s.sealTraceChain(ctx, run.ID, "failed")
		s.recordFixOutcome(run, "failed")
		s.reportOpsMeshResult(ctx, run, "failed")
		// The status the gateway answers with: a refusal the engine already
		// classified keeps its code (a plan artifact that is missing or has
		// drifted is a state the operator can fix by re-planning —
		// FailedPrecondition → 412, not a server fault); every other engine
		// error stays Internal (500). The rule lives in engineStatus
		// (helpers.go) because this function is already at the house
		// cyclomatic ceiling.
		return &pb.ApplyResponse{
			Change:  runToPB(run),
			RunId:   execRunID,
			Success: false,
			Message: err.Error(),
		}, engineStatus(err)
	}
	finalStatus := runstatus.StatusFailed
	switch {
	case runstatus.IsRollbackVerdict(phase):
		// The engine ran its rollback flow. D-2 v2 design item 4: the
		// three-way verdict surfaces as its own run status so a clean
		// rollback ("rolled_back") is never conflated with a partial or
		// incomplete one — clients and UIs that do not know the new
		// values render them as text (design: 增量，不删旧值).
		//
		// Membership comes from runstatus.IsRollbackVerdict so this cannot
		// drift from the vocabulary; the three-way mapping itself is pinned
		// by TestClosurePhasesMapToRunStatuses in internal/engine.
		finalStatus = phase
	case success:
		finalStatus = runstatus.StatusCompleted
	}
	// Terminal write via CAS from "running": the run must still be ours
	// to settle. A failed CAS means a failover takeover (or any other
	// actor) interrupted the run mid-flight and already wrote a terminal
	// state; overwriting it would resurrect this executor's verdict over
	// the cluster's.
	if !s.casRunStatus(ctx, run, finalStatus) {
		return &pb.ApplyResponse{
			Change:  runToPB(run),
			RunId:   execRunID,
			Success: false,
			Message: fmt.Sprintf("status superseded to %q", run.Status),
		}, status.Errorf(codes.FailedPrecondition, "run status was concurrently changed to %q while executing", run.Status)
	}
	// Publish the terminal transition so WatchChange subscribers see
	// completion/failure like any other status change.
	s.publishEvent(&pb.ChangeEvent{
		ChangeId:  run.ID,
		EventType: "status_changed",
		OldStatus: runstatus.StatusRunning,
		NewStatus: finalStatus,
		Message:   finalStatus,
		Timestamp: run.UpdatedAt.Unix(),
	})
	// Seal the per-run trace chain now that the run settled — same
	// best-effort-but-loud contract as the engine-error branch above.
	s.sealTraceChain(ctx, run.ID, finalStatus)
	s.recordFixOutcome(run, finalStatus)
	s.reportOpsMeshResult(ctx, run, finalStatus)
	return &pb.ApplyResponse{
		Change:  runToPB(run),
		RunId:   execRunID,
		Success: success,
		Message: finalStatus,
	}, nil
}

// sealTraceChain best-effort seals the run's per-run trace chain after a
// terminal settle, logging a failure loudly. The contract lives in
// audit.SealRunTraceChain; the verdict is already durably written, so a
// refusing store must not fail the run — but the operator must see it.
func (s *ChangeService) sealTraceChain(ctx context.Context, runID, status string) {
	if serr := audit.SealRunTraceChain(ctx, s.store, runID); serr != nil {
		log.Warn("trace chain seal failed", "run_id", runID, "status", status, "error", serr)
	}
}
