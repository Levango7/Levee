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

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/permission"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SettleApproval is the SINGLE settlement point that mirrors approval
// chain outcomes onto the run after any decision surface (gRPC
// ApproveChange/RejectChange, CLI approve/reject, ChatOps approve/
// reject, mobile deeplink) records a decision. It reads the run's
// approval rows' latest status and moves the run accordingly:
//
//   - approval approved (quorum reached)   → run "approved"
//   - approval rejected (one-vote veto)    → run "rejected"
//   - approval still pending (1/N votes)   → run UNTOUCHED (the quorum
//     gate: `min_approvers: 2` must not let the first vote through)
//   - no approval rows                     → SettleNone (legacy direct
//     behaviour; callers that already moved the run themselves keep
//     working — this is the pre-kickoff compatibility path)
//
// Settlement never downgrades a terminal run status (terminalRunStatuses).
//
// The method is idempotent: settling an already-settled run is a no-op.
// Errors are returned (not swallowed): a decision surface that cannot
// persist the run transition must not report success to its user, or the
// operator would believe a change approved while the apply gate still
// refuses it.
func (s *ChangeService) SettleApproval(ctx context.Context, runID string) (SettleState, error) {
	if s.store == nil {
		return SettleNone, fmt.Errorf("settle approval: store not configured")
	}

	// Load every approval row for the run (not just pending): the
	// decision just recorded may have moved it to approved/rejected.
	rows, err := s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: runID})
	if err != nil {
		return SettleNone, fmt.Errorf("settle approval: list approvals: %w", err)
	}
	if len(rows) == 0 {
		return SettleNone, nil
	}

	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		return SettleNone, fmt.Errorf("settle approval: get run: %w", err)
	}
	if run == nil {
		return SettleNone, fmt.Errorf("settle approval: run %q not found", runID)
	}

	// Approval signatures PlanHash (D-1 v2): a row NOT matching the run's
	// current plan is a dangling approval from an older plan and must not
	// settle this run. approvalPlanMatch owns the exact compatibility rule
	// (empty plan_hash = legacy, still honoured) and is shared with the apply
	// gate so the two can never disagree.
	matching := make([]*state.Approval, 0, len(rows))
	legacySettled := false
	for _, r := range rows {
		ok, legacy := approvalPlanMatch(r, run.PlanHash)
		if !ok {
			continue // approval attests to a different plan revision
		}
		if legacy {
			legacySettled = true
		}
		matching = append(matching, r)
	}
	if len(matching) == 0 {
		// No approval row is valid for the current plan: nothing decidable.
		// A prior plan's approved/rejected rows must not settle this run.
		return SettleNone, nil
	}
	if legacySettled && run.PlanHash != "" {
		log.Warn("settle approval: matched legacy (empty plan_hash) approval for an engine-born run; no plan binding",
			"run_id", runID, "plan_hash", run.PlanHash)
	}

	// Find the LIVE chain state: prefer a pending row (an in-progress
	// quorum), then a decided row, then expiry-only.
	var pending, approvedRow, rejectedRow bool
	for _, r := range matching {
		switch r.Status {
		case "pending":
			pending = true
		case "approved":
			approvedRow = true
		case "rejected":
			rejectedRow = true
		}
	}

	// Vote arithmetic happens on the approval row (decide() already did
	// it durably); settlement only mirrors the outcome.
	switch {
	case rejectedRow && !pending:
		// One-vote veto reached; no live pending row can outvote it.
		return SettleRejected, s.transitionRunForApproval(ctx, run, "rejected", "rejected")
	case approvedRow && !pending:
		return SettleApproved, s.transitionRunForApproval(ctx, run, "approved", "approved")
	case pending:
		// Quorum still in progress (e.g. 1/2): the run must NOT move.
		// Applying on a partial quorum is exactly the multi-approver
		// bypass this settlement exists to close.
		return SettlePending, nil
	default:
		// Only expired/superseded rows: nothing decidable.
		return SettleExpired, nil
	}
}

// requireApprovedPlan is the retry-side twin of ApplyChange's approval/plan
// binding. A retry executes the stored artifact without going through the
// apply status guard, so it must still prove that an approved row attests to
// the CURRENT plan hash. Without this, a re-plan of a failed run could be
// executed by retry before the new plan is approved. The legacy empty-hash
// rule stays compatible and is logged, matching apply.
func (s *ChangeService) requireApprovedPlan(ctx context.Context, run *state.Run) error {
	if s.approval == nil || run == nil {
		return nil
	}
	approvals, err := s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: run.ID, Status: "approved"})
	if err != nil {
		return status.Errorf(codes.Internal, "list approvals: %v", err)
	}
	matched, legacy := false, false
	for _, a := range approvals {
		if ok, lg := approvalPlanMatch(a, run.PlanHash); ok {
			matched, legacy = true, lg
			break
		}
	}
	if !matched {
		return status.Errorf(codes.FailedPrecondition,
			"change %q has no approved approval matching the current plan version %q; approve the current plan before retrying",
			run.ID, run.PlanHash)
	}
	if legacy {
		log.Warn("retry: authorising via legacy (empty plan_hash) approval; no plan binding", "run_id", run.ID)
	}
	return nil
}

// approvalPlanMatch reports whether an approval row authorises the given plan
// revision, and whether it matched only through the legacy (empty plan_hash)
// rule. Settlement and the apply gate MUST share this one predicate so the two
// gates can never disagree about which approval authorises which revision.
// The rule itself now lives on state.Approval.MatchesPlan, which the retry
// re-plan gate also calls — three gates, one implementation.
func approvalPlanMatch(row *state.Approval, planHash string) (matched, legacy bool) {
	return row.MatchesPlan(planHash)
}

// transitionRunForApproval moves the run to the approval outcome when
// it is still in a decidable state, honouring terminal protection. It
// returns nil when the run was already in (or beyond) the target state.
func (s *ChangeService) transitionRunForApproval(ctx context.Context, run *state.Run, status, approvalStatus string) error {
	// Terminal protection: a settled run is never resurrected or
	// demoted by a late approval outcome.
	if terminalRunStatuses[run.Status] && run.Status != status {
		log.Warn("settle approval: run already terminal; keeping status",
			"run_id", run.ID, "current", run.Status, "approval_outcome", status)
		return nil
	}
	if run.Status == status && run.ApprovalStatus == approvalStatus {
		return nil // already settled; idempotent
	}
	now := time.Now().UTC()
	// Single CAS for status + approval_status: a read-then full-row UpdateRun
	// could clobber a concurrent transition (e.g. apply moving approved ->
	// running between the GetRun in SettleApproval and this write). If the
	// CAS loses, the run moved concurrently and we leave it untouched.
	ok, err := s.store.UpdateRunApprovalStatusIf(ctx, run.ID, run.Status, status, approvalStatus, now)
	if err != nil {
		return fmt.Errorf("settle approval: update run %q to %s: %w", run.ID, status, err)
	}
	if !ok {
		log.Warn("settle approval: CAS lost; run moved concurrently, leaving status untouched",
			"run_id", run.ID, "outcome", status)
		return nil
	}
	return nil
}

// --- ApproveChange / RejectChange ------------------------------------------

// ApproveChange records an approval decision. When the approval service
// is configured it delegates to approval.Service.Approve; otherwise it
// performs a direct status transition to "approved".
func (s *ChangeService) ApproveChange(ctx context.Context, req *pb.ApproveRequest) (*pb.Change, error) {
	// Preflight (store configured + disconnect policy). Q1 = A 全拒: a new
	// approval is new work toward execution, so it is refused on the same
	// terms as a new apply, and ahead of GetRun so a partitioned serve does
	// not spend a doomed read.
	if err := s.preflightGuard(ctx); err != nil {
		return nil, err
	}

	run, err := s.store.GetRun(ctx, req.GetChangeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", req.GetChangeId())
	}

	// A vote is attributed to the authenticated subject, never to the
	// name in the request: an approver list checked against a
	// self-reported string authenticates nobody (see subject.go). A
	// claimed approver that disagrees with the credential is refused
	// outright rather than silently overridden, so a client cannot
	// mistake "it used my identity" for "my identity was ignored".
	approver, aerr := requireSubject(ctx, "approve")
	if aerr != nil {
		return nil, aerr
	}
	if claimed := req.GetApprover(); claimed != "" && claimed != approver {
		return nil, status.Errorf(codes.PermissionDenied,
			"approver %q does not match the authenticated subject %q", claimed, approver)
	}

	// Authorisation is a separate question from "is this name on the
	// approval list": the matrix decides whether the subject may approve
	// changes in this environment at all.
	if err := s.authorize(ctx, run, permission.ActionApprove, "approve"); err != nil {
		return nil, err
	}

	// An approval attests to a concrete plan. With an execution engine
	// wired, approving a run that has no persisted plan would bless a
	// change whose executable content can only be re-derived at apply
	// time — exactly the drift the plan artifact prevents. Refuse and
	// point at PlanChange. (Status-only deployments keep the legacy
	// free-flowing behaviour: no engine, no execution, no gate.)
	if s.engine != nil && s.engine.Run != nil && run.PlanJSON == "" {
		return nil, status.Errorf(codes.FailedPrecondition,
			"change %q has no persisted plan to approve: call PlanChange before approving", req.GetChangeId())
	}

	now := time.Now().UTC()
	oldStatus := run.Status

	// Delegate to the approval service when available.
	if s.approval != nil {
		// Find the pending approval for this run. We list all
		// approvals for the run and pick the first pending one.
		approvals, err := s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: req.GetChangeId(), Status: "pending"})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list approvals: %v", err)
		}
		if len(approvals) == 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "no pending approval for change %q", req.GetChangeId())
		}
		if err := s.approval.Approve(ctx, approvals[0].ID, approver); err != nil {
			return nil, mapApprovalError(err)
		}

		// Settle the run from the approval chain's durable state — NOT
		// from this one vote. `min_approvers: 2` must not let the first
		// vote flip the run to approved (the quorum gate lives in
		// approval.decide; settlement only mirrors its outcome).
		settled, err := s.SettleApproval(ctx, req.GetChangeId())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "settle approval: %v", err)
		}
		if settled == SettlePending {
			// Partial quorum: the decision is recorded but the change
			// is not approved yet. Report the in-progress state so the
			// caller (and the ChatOps card, and the audit trail) sees
			// the truth instead of a fabricated approval.
			run, err = s.store.GetRun(ctx, req.GetChangeId())
			if err != nil {
				return nil, status.Errorf(codes.Internal, "reload run: %v", err)
			}
			s.recordAudit(ctx, &state.Audit{
				ID:        newID("aud-"),
				RunID:     run.ID,
				Action:    state.AuditActionApprove,
				Actor:     approver,
				Target:    run.ID,
				Result:    state.AuditResultQuorumPending,
				Timestamp: now,
			})
			return runToPB(run), nil
		}
	}

	// Legacy no-approval-service path (or the quorum completed): the
	// run transitions to approved. With the approval service configured,
	// SettleApproval above already performed the durable transition;
	// without it this direct write preserves the pre-wiring behaviour.
	if s.approval == nil {
		run.Status = "approved"
		run.ApprovalStatus = state.ApprovalStatusApproved
		run.UpdatedAt = now
		if err := s.store.UpdateRun(ctx, run); err != nil {
			return nil, status.Errorf(codes.Internal, "update run: %v", err)
		}
	} else {
		run, err = s.store.GetRun(ctx, req.GetChangeId())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "reload run: %v", err)
		}
	}

	s.recordAudit(ctx, &state.Audit{
		ID:        newID("aud-"),
		RunID:     run.ID,
		Action:    state.AuditActionApprove,
		Actor:     approver,
		Target:    run.ID,
		Result:    runstatus.StatusApproved,
		Timestamp: now,
	})

	s.publishEvent(&pb.ChangeEvent{
		ChangeId:  run.ID,
		EventType: "status_changed",
		OldStatus: oldStatus,
		NewStatus: "approved",
		Message:   req.GetComment(),
		Timestamp: now.Unix(),
	})

	return runToPB(run), nil
}

// RejectChange records a rejection. A single rejection is enough to
// veto the change (one-vote-veto semantics).
func (s *ChangeService) RejectChange(ctx context.Context, req *pb.RejectRequest) (*pb.Change, error) {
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

	// Rejections are attributed the same way approvals are: a veto is
	// governance evidence, and a name typed into the body would forge it
	// exactly as well as it would forge an approval.
	rejecter, rerr := requireSubject(ctx, "reject")
	if rerr != nil {
		return nil, rerr
	}
	if claimed := req.GetRejecter(); claimed != "" && claimed != rejecter {
		return nil, status.Errorf(codes.PermissionDenied,
			"rejecter %q does not match the authenticated subject %q", claimed, rejecter)
	}

	// A rejection is a decision on the approval, and the matrix has no
	// separate verb for it: gating it under approve means a caller cannot
	// veto changes it would not be allowed to approve either.
	if err := s.authorize(ctx, run, permission.ActionApprove, "reject"); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	oldStatus := run.Status

	if s.approval != nil {
		approvals, err := s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: req.GetChangeId(), Status: "pending"})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list approvals: %v", err)
		}
		if len(approvals) == 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "no pending approval for change %q", req.GetChangeId())
		}
		if err := s.approval.Reject(ctx, approvals[0].ID, rejecter, req.GetReason()); err != nil {
			return nil, mapApprovalError(err)
		}
		// One-vote veto: the rejection is durable, settle the run from
		// the chain state (rejected rows have no pending outvoter).
		if _, err := s.SettleApproval(ctx, req.GetChangeId()); err != nil {
			return nil, status.Errorf(codes.Internal, "settle approval: %v", err)
		}
		run, err = s.store.GetRun(ctx, req.GetChangeId())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "reload run: %v", err)
		}
	} else {
		run.Status = "rejected"
		run.ApprovalStatus = state.ApprovalStatusRejected
		run.UpdatedAt = now
		if err := s.store.UpdateRun(ctx, run); err != nil {
			return nil, status.Errorf(codes.Internal, "update run: %v", err)
		}
	}

	s.recordAudit(ctx, &state.Audit{
		ID:        newID("aud-"),
		RunID:     run.ID,
		Action:    state.AuditActionReject,
		Actor:     rejecter,
		Target:    run.ID,
		Result:    runstatus.StatusRejected,
		Timestamp: now,
	})

	s.publishEvent(&pb.ChangeEvent{
		ChangeId:  run.ID,
		EventType: "status_changed",
		OldStatus: oldStatus,
		NewStatus: "rejected",
		Message:   req.GetReason(),
		Timestamp: now.Unix(),
	})

	return runToPB(run), nil
}

// mapApprovalError converts an approval-service error into a gRPC
// status error.
func mapApprovalError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, approval.ErrNotFound):
		return status.Errorf(codes.NotFound, "approval not found")
	case errors.Is(err, approval.ErrInvalidTransition):
		return status.Errorf(codes.FailedPrecondition, "invalid approval transition: %v", err)
	case errors.Is(err, approval.ErrUnauthorizedApprover):
		return status.Errorf(codes.PermissionDenied, "unauthorized approver: %v", err)
	case errors.Is(err, approval.ErrInitiatorExcluded):
		return status.Errorf(codes.PermissionDenied, "independent review required: %v", err)
	case errors.Is(err, approval.ErrDuplicateDecision):
		return status.Errorf(codes.AlreadyExists, "approver already decided: %v", err)
	default:
		return status.Errorf(codes.Internal, "approval: %v", err)
	}
}

// --- GetChange -------------------------------------------------------------
