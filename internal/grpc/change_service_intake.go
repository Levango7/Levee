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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/calendar"
	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/engine"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/inventory"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/permission"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/risk"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/sqlreview"
	"github.com/nexus/levee/internal/state"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CreateChange creates a new change (run) record in draft status. It is
// the gRPC analogue of `levee new`. The workflow file or template name
// is recorded but not yet parsed; that happens in PlanChange.
func (s *ChangeService) CreateChange(ctx context.Context, req *pb.CreateChangeRequest) (*pb.Change, error) {
	run, err := s.createChange(ctx, req, newID("run-"))
	if err != nil {
		return nil, err
	}
	return runToPB(run), nil
}

// createChange is the shared draft-creation path. The caller supplies the run
// ID so AI proposal intake can reserve it durably BEFORE creating the row; a
// retry after a crash then reuses the reservation instead of creating a second
// Change. CreateChange passes a fresh ID unchanged.
func (s *ChangeService) createChange(ctx context.Context, req *pb.CreateChangeRequest, runID string) (*state.Run, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}
	// req.dry_run is deliberately NOT consulted here, and that is not an
	// oversight: the proto says "only plan and return without applying",
	// and this RPC never applies anything — it creates a draft that waits
	// for a plan and an approval. The flag is therefore vacuous rather
	// than ignored, and its contract holds with or without it. (ApplyChange
	// is the opposite case: there the flag would change what runs, so it is
	// refused instead of silently executing — see ApplyChange.)
	// Creating a change takes the same pair InstantiateTemplate judges: the
	// change-scoped `plan` action and the environment the request declares
	// (empty falls back to permission.default_env inside Decide, and a
	// deployment with no default env refuses rather than guessing).
	if err := authorizeResource(ctx, s.authz, req.GetEnvironment(), permission.ActionPlan, "CreateChange"); err != nil {
		return nil, err
	}

	now := time.Now().UTC()

	// Priority defaults to "normal" when unspecified, and anything else must be
	// one of the declared values (state.Priority*). The field used to be stored
	// without a check, in the same column the approval ladder stores its derived
	// tier — so an arbitrary string could sit in a tier-typed column and every
	// reader downstream had to guess what it meant. Rejecting at the boundary is
	// what makes the two columns mean one thing each; the allowed list is rendered
	// from the same source the predicate consults, so the message cannot promise
	// something the check refuses.
	priority := req.GetPriority()
	if priority == "" {
		priority = state.PriorityNormal
	}
	if !state.IsPriority(priority) {
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid priority %q (allowed: %s)", priority, state.PriorityNamesJoined())
	}

	// The creator recorded for audit and governance must be the VERIFIED
	// subject when one exists, not the client-supplied actor label — the rule
	// and its reasoning live once, in creatorFromCtx (subject.go), because
	// every creation path has to agree on it.
	creator := creatorFromCtx(ctx)

	// A template-only create must persist the same rendered source that
	// InstantiateTemplate uses. An explicit workflowFile keeps its historical
	// precedence; templateName then remains descriptive metadata only.
	workflowSource := req.GetWorkflowFile()
	if strings.TrimSpace(workflowSource) == "" && strings.TrimSpace(req.GetTemplateName()) != "" && s.templates != nil {
		resolved, err := s.templates.resolveWorkflow(ctx, req.GetTemplateName(), req.GetParams())
		if err != nil {
			return nil, err
		}
		workflowSource = resolved
	}

	run := &state.Run{
		ID:             runID,
		WorkflowName:   workflowSource,
		TemplateName:   req.GetTemplateName(),
		Label:          req.GetLabel(),
		Team:           req.GetTeam(),
		Params:         pbToRunParams(req.GetParams()),
		Status:         "draft",
		ApprovalStatus: state.ApprovalStatusPending,
		// Priority is its own column since schema v9. Before that the create path
		// stored it in ApprovalLevel, which the approval ladder also overwrites with
		// the derived tier (standard/high/emergency) — two vocabularies sharing only
		// the spelling "high", which is why a pre-v9 row holding "high" cannot be
		// attributed and why the v9 backfill leaves that one value where it is. The
		// tier column deliberately stays empty here: it is filled by kickoffApproval
		// once a plan exists, and the auto-approval gate reads the tier, never this.
		Priority: priority,
		// ApprovalLevel is deliberately left at its zero value: it is the tier
		// column, and the tier only exists once a plan has been derived.
		CreatedAt:  now,
		UpdatedAt:  now,
		Creator:    creator,
		IncidentID: req.GetEnvironment(),
	}
	if err := s.store.CreateRun(ctx, run); err != nil {
		return nil, status.Errorf(codes.Internal, "create run: %v", err)
	}

	// Record an audit entry for the creation.
	s.recordAudit(ctx, &state.Audit{
		ID:        newID("aud-"),
		RunID:     runID,
		Action:    state.AuditActionCreate,
		Actor:     run.Creator,
		Target:    req.GetTemplateName(),
		Result:    runstatus.StatusDraft,
		Timestamp: now,
	})

	log.Info("change created", "run_id", runID, "template", req.GetTemplateName(), "actor", run.Creator)
	return run, nil
}

// --- CloneChange -----------------------------------------------------------

// CloneChange creates a new run by copying the workflow, template and
// parameters of an existing run. The source run is not modified. The
// new run starts in draft status.
func (s *ChangeService) CloneChange(ctx context.Context, req *pb.CloneChangeRequest) (*pb.Change, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	src, err := s.store.GetRun(ctx, req.GetSourceChangeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get source run: %v", err)
	}
	if src == nil {
		return nil, status.Errorf(codes.NotFound, "source change %q not found", req.GetSourceChangeId())
	}
	// Authorised against the environment the NEW change lands in: the override
	// when given, otherwise the source's. Judging the source alone would let a
	// caller who may plan in dev clone a prod change into prod.
	cloneEnv := req.GetEnvironment()
	if cloneEnv == "" {
		cloneEnv = envOf(src)
	}
	if err := authorizeResource(ctx, s.authz, cloneEnv, permission.ActionPlan, "CloneChange"); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	runID := newID("run-")

	// Merge source params with override params.
	params := make(map[string]string)
	_ = json.Unmarshal([]byte(src.Params), &params)
	for k, v := range req.GetParams() {
		params[k] = v
	}

	env := req.GetEnvironment()
	if env == "" {
		env = src.IncidentID
	}

	// A clone carries the source's name and team unless the request overrides
	// either. The request fields have always been in the proto; until schema v11
	// they were not stored, so the first read of a clone showed the derived name
	// and an empty team.
	label := src.Label
	if v := strings.TrimSpace(req.GetLabel()); v != "" {
		label = v
	}
	team := src.Team

	run := &state.Run{
		ID:             runID,
		WorkflowName:   src.WorkflowName,
		TemplateName:   src.TemplateName,
		Label:          label,
		Team:           team,
		Params:         pbToRunParams(params),
		Status:         "draft",
		ApprovalStatus: state.ApprovalStatusPending,
		ApprovalLevel:  src.ApprovalLevel,
		// A clone is a new attempt at the same change, so it carries the source's
		// priority claim with it; before the split this value was copied inside
		// ApprovalLevel and the two could not be told apart afterwards.
		Priority:   src.Priority,
		CreatedAt:  now,
		UpdatedAt:  now,
		Creator:    creatorFromCtx(ctx),
		IncidentID: env,
	}
	if err := s.store.CreateRun(ctx, run); err != nil {
		return nil, status.Errorf(codes.Internal, "create cloned run: %v", err)
	}

	s.recordAudit(ctx, &state.Audit{
		ID:        newID("aud-"),
		RunID:     runID,
		Action:    state.AuditActionClone,
		Actor:     run.Creator,
		Target:    req.GetSourceChangeId(),
		Result:    runstatus.StatusDraft,
		Timestamp: now,
	})

	log.Info("change cloned", "new_run_id", runID, "source_run_id", req.GetSourceChangeId())
	return runToPB(run), nil
}

// --- PlanChange ------------------------------------------------------------

// PlanChange generates an execution plan for a change without applying
// it. When the EngineAdapter is configured, it delegates to
// EngineAdapter.Plan; otherwise it returns a minimal placeholder plan
// derived from the stored run metadata.
// precheckPlanChange applies the three "may this request touch the plan"
// preconditions: policy, in-flight state, and frozen targets. Kept out of
// PlanChange to preserve its cyclomatic budget.
func (s *ChangeService) precheckPlanChange(ctx context.Context, run *state.Run, req *pb.PlanChangeRequest) error {
	// Policy first, exactly like apply: `plan` is a write. It persists the
	// canonical plan on the run, kicks off (or supersedes) the approval
	// chain, and re-planning an approved change resets it to draft. Leaving
	// this RPC ungated let any authenticated caller undo somebody else's
	// approval by asking for a fresh plan.
	if err := s.authorize(ctx, run, permission.ActionPlan, "plan"); err != nil {
		return err
	}
	// A plan is the artifact an execution is pinned to. Re-planning an
	// in-flight run would swap it under the executor.
	if err := rejectInFlightReplan(run, req.GetChangeId()); err != nil {
		return err
	}
	// Frozen-target guard (first enforcement point): planning against a
	// frozen host is rejected up front. Execution-time re-validation lives
	// in the engine's host guard.
	if err := inventory.ValidateNotFrozen(ctx, s.store, req.GetTargetHosts()); err != nil {
		return status.Errorf(codes.FailedPrecondition, "%v", err)
	}
	return nil
}

// rejectInFlightReplan keeps re-planning from swapping the artifact under an
// executing run. Kept out of PlanChange so the house cyclomatic budget stays
// intact.
func rejectInFlightReplan(run *state.Run, changeID string) error {
	switch run.Status {
	case runstatus.StatusRunning, runstatus.StatusPaused, runstatus.StatusRollingBackLegacy:
		return status.Errorf(codes.FailedPrecondition,
			"cannot re-plan change %q while it is %q: the execution is pinned to the approved plan",
			changeID, run.Status)
	}
	return nil
}

// persistReplannedArtifact writes a re-planned artifact only while the run is
// still in the status the precheck observed. Keeping the CAS and its governed
// refusals in one helper preserves PlanChange's cyclomatic budget; the write
// must not land after a retry/apply has moved the run.
func (s *ChangeService) persistReplannedArtifact(ctx context.Context, changeID, expectedStatus, planJSON, planHash string, now time.Time) error {
	ok, err := s.store.UpdateRunPlanIfStatus(ctx, changeID, expectedStatus, planJSON, planHash, now)
	if err != nil {
		return status.Errorf(codes.Internal, "persist plan on run: %v", err)
	}
	if !ok {
		return status.Errorf(codes.FailedPrecondition,
			"change %q left status %q while re-planning; the new plan was not persisted",
			changeID, expectedStatus)
	}
	return nil
}

// recordPlanTier writes the approval tier as a targeted column update. It
// returns an error rather than logging because PlanChange treats an
// unrecordable tier as fatal: the apply auto-approval gate reads this column.
func (s *ChangeService) recordPlanTier(ctx context.Context, run *state.Run, tier, expectedPlanHash string, now time.Time) error {
	run.ApprovalLevel = tier
	ok, err := s.store.UpdateRunApprovalLevelIfPlanHash(ctx, run.ID, expectedPlanHash, tier, now)
	if err != nil {
		return status.Errorf(codes.Internal, "record approval tier: %v", err)
	}
	if !ok {
		return status.Errorf(codes.FailedPrecondition,
			"change %q superseded before its approval tier could be recorded", run.ID)
	}
	return nil
}

// claimKickoffTier is the plan-hash gate for approval kickoff. It runs
// BEFORE any pending chain is expired or a new one is created: a plan that
// was superseded between parse and kickoff must not get a chain bound to the
// old hash, and the current artifact must not lose its pending approval to a
// stale kickoff. A 0-row CAS is therefore an error, not a log line.
func (s *ChangeService) claimKickoffTier(ctx context.Context, run *state.Run, tier string) error {
	now := time.Now().UTC()
	ok, err := s.store.UpdateRunApprovalLevelIfPlanHash(ctx, run.ID, run.PlanHash, tier, now)
	if err != nil {
		return fmt.Errorf("persist approval tier: %w", err)
	}
	if !ok {
		return fmt.Errorf("plan was superseded before approval kickoff")
	}
	run.ApprovalLevel = tier
	run.UpdatedAt = now
	return nil
}

func (s *ChangeService) PlanChange(ctx context.Context, req *pb.PlanChangeRequest) (*pb.Plan, error) {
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

	// Policy and state preconditions: see precheckPlanChange. They are kept
	// together because all three answer "may this request touch the plan at
	// all", before any artifact work happens.
	if err := s.precheckPlanChange(ctx, run, req); err != nil {
		return nil, err
	}

	// Delegate to the engine when available.
	if s.engine != nil && s.engine.Plan != nil {
		planMsg, stored, err := s.engine.Plan(ctx, req.GetChangeId(), req.GetTargetHosts())
		if err != nil {
			// A failed SQL review refuses the plan before anything is
			// written, and the refusal itself is evidence: record which
			// change tried to plan SQL the rule engine failed. Like every
			// audit write it is non-fatal for the RPC that triggered it.
			if errors.Is(err, sqlreview.ErrReviewFailed) {
				s.recordAudit(ctx, &state.Audit{
					ID:        newID("aud-"),
					RunID:     req.GetChangeId(),
					Action:    state.AuditActionSQLReview,
					Actor:     actorFromCtx(ctx),
					Result:    state.AuditResultFailed,
					Timestamp: time.Now().UTC(),
				})
				return nil, status.Error(codes.FailedPrecondition, err.Error())
			}
			// A closed change window, an unexecutable declared gate and a
			// calendar freeze are all refusals the operator can act on, not
			// server faults: report them like the approval-quorum refusal below
			// instead of burying them in Internal.
			if errors.Is(err, dsl.ErrWindowClosed) || errors.Is(err, engine.ErrGateNotExecutable) ||
				errors.Is(err, calendar.ErrFrozen) {
				return nil, status.Error(codes.FailedPrecondition, err.Error())
			}
			// Everything else: a refusal the engine already classified KEEPS
			// its code (the wiring layer knows whether the request was
			// malformed — InvalidArgument — or the state forbids it —
			// FailedPrecondition), and an unclassified engine error is a
			// server fault. The rule lives in planStatus (helpers.go) because
			// this function is already at the house cyclomatic ceiling.
			return nil, planStatus(err)
		}
		// Persist the canonical plan artifact on the run (A1). Apply
		// executes exactly this JSON and re-verifies its hash, so the
		// approved change can never drift from the planned one. Dry runs
		// are previews and persist nothing.
		if planMsg != nil && stored != nil && stored.JSON != "" && !req.GetDryRun() {
			prevHash := run.PlanHash
			now := time.Now().UTC()
			// Approval binding (D-1 v2): an approval attests to a specific
			// plan. When a NEW plan is persisted on an already-approved run,
			// the approval no longer applies. The reset CAS must run BEFORE
			// the plan write: if a concurrent apply wins approved->running,
			// the CAS loses and we abort without touching the artifact. The
			// old order wrote the new plan first, then lost the reset CAS —
			// leaving a running run whose persisted plan was never approved.
			if run.Status == runstatus.StatusApproved && stored.Hash != "" && stored.Hash != prevHash {
				if ok, cerr := s.store.UpdateRunApprovalStatusIf(ctx, req.GetChangeId(),
					runstatus.StatusApproved, runstatus.StatusDraft, state.ApprovalStatusPending, now); cerr != nil {
					return nil, status.Errorf(codes.Internal, "reset run to draft after re-plan: %v", cerr)
				} else if !ok {
					return nil, status.Errorf(codes.FailedPrecondition,
						"change %q left approved state while re-planning; the new plan was not persisted",
						req.GetChangeId())
				}
				// Mirror the CAS outcome onto the in-memory run so the
				// kickoff below cannot write the stale 'approved' back.
				run.Status = runstatus.StatusDraft
				run.ApprovalStatus = state.ApprovalStatusPending
			}
			// A status-conditional plan write. The status CAS is the second
			// half of the precheck: if a retry/apply moved the run out of the
			// state we observed between precheck and here, the write matches
			// no row and we abort before touching the artifact.
			if err := s.persistReplannedArtifact(ctx, req.GetChangeId(), run.Status,
				stored.JSON, stored.Hash, now); err != nil {
				return nil, err
			}
			// Mirror the persisted plan onto the in-memory run so the
			// kickoff below signs and reads the CURRENT artifact (it
			// early-returns on empty PlanJSON).
			run.PlanJSON = stored.JSON
			run.PlanHash = stored.Hash
			run.UpdatedAt = now
			// SQL review evidence: the verdict rides inside the artifact
			// (plan_hash binds it, and the approval chain below signs that
			// hash), and this row is the hash-chained event that a review
			// happened, naming the artifact it scored. A warn verdict is
			// recorded as passed — the gate passed; the warn detail lives in
			// the artifact and the report. Runs whose workflow has no
			// reviewable SQL surface carry no row (absence of evidence, not
			// a clean pass).
			var pl plan.Plan
			if json.Unmarshal([]byte(stored.JSON), &pl) == nil && pl.SQLReview != nil {
				s.recordAudit(ctx, &state.Audit{
					ID:        newID("aud-"),
					RunID:     req.GetChangeId(),
					Action:    state.AuditActionSQLReview,
					Actor:     actorFromCtx(ctx),
					Target:    stored.Hash,
					Result:    state.AuditResultPassed,
					Timestamp: time.Now().UTC(),
				})
			}
			// Record the derived tier even when no approval chain is going to be
			// created. kickoffApproval writes the tier as a side effect of
			// creating the chain, but a deployment with an engine and no approval
			// service never reaches that code — so without this the tier column
			// keeps whatever it held before the plan existed ('' for a run created
			// after schema v9, since priority moved to its own column) and the
			// auto-approval gate at ApplyChange would see no floor and let an
			// irreversible change through unreviewed. Failing here is deliberate:
			// a change whose tier cannot be recorded cannot be gated correctly
			// either. (Before the split this line also masked a second bug: the
			// column could still be holding the client's priority, so "high" read
			// as a tier by accident.)
			if s.approval == nil {
				if tier := derivedApprovalTier(run); tier != "" && run.ApprovalLevel != tier {
					// Targeted column write, not a full-row UpdateRun: the
					// in-memory run still carries the status from before the
					// plan write, and a concurrent retry may have moved it to
					// running. The plan-hash condition also refuses to stamp
					// this tier onto a newer artifact.
					if err := s.recordPlanTier(ctx, run, tier, stored.Hash, now); err != nil {
						return nil, err
					}
				}
			}
			// Approval kickoff (R4 routing): now that the artifact (with
			// its risk floor) is durable, start the approval chain the
			// workflow declared — nobody did this before, so
			// ApproveChange could only ever find manually-seeded
			// records. The tier is max(workflow declaration, plan floor):
			// the floor can RAISE but never LOWER the declared level.
			// A chain that cannot meet its own tier aborts the plan:
			// handing back a plan whose approval is pre-satisfied by its
			// author is worse than refusing to plan.
			if kerr := s.kickoffApproval(ctx, run, "", prevHash); kerr != nil {
				return nil, status.Errorf(codes.FailedPrecondition, "%v", kerr)
			}
		}
		return planMsg, nil
	}

	// Fallback: return a minimal plan with no batches. This keeps the
	// RPC usable in query-only mode.
	return &pb.Plan{
		ChangeId:      req.GetChangeId(),
		TargetHosts:   req.GetTargetHosts(),
		Batches:       []*pb.Batch{},
		ImpactSummary: "no engine configured; empty plan",
	}, nil
}

// ErrApprovalUnderprovisioned is returned by PlanChange when the change's
// approval tier demands more independent reviewers than the workflow can
// supply. It is a governance refusal, not a transient failure: the plan
// is not persisted and the change must be re-declared with approvers.
var ErrApprovalUnderprovisioned = errors.New("approval under-provisioned")

// withoutIdentity drops one name from an approver set (used to apply the
// exclude_initiator rule). Order is preserved so the audit trail lists
// approvers as the author declared them.
func withoutIdentity(approvers []string, identity string) []string {
	if identity == "" {
		return approvers
	}
	out := make([]string, 0, len(approvers))
	for _, a := range approvers {
		if a != identity {
			out = append(out, a)
		}
	}
	return out
}

// kickoffApproval starts the approval chain for a freshly planned run
// (design: 计划→审批 gating). Before this existed, a workflow's
// approval declaration never produced a pending approval record —
// ApproveChange could only find manually seeded rows, so the approval
// chain was effectively manual. This closes the loop:
//
//   - the tier is max(workflow's declared level, plan's ApprovalFloor) —
//     the floor (any irreversible step ⇒ at least high) can RAISE but
//     never LOWER the declaration (R4);
//   - the approver set comes from the workflow declaration; without one
//     the run's creator becomes the sole approver with a 24h expiry
//     (fail-safe default: an unreviewed workflow still gets a real
//     approval record rather than none);
//   - idempotent: a re-plan of an already-kicked-off run replaces its
//     pending approval (the old pending row is superseded by a fresh
//     one matching the new plan).
//
// Failures are logged, never fatal: planning must succeed even when the
// approval subsystem is degraded (the apply gate re-checks approval
// anyway, so a missing kickoff cannot let an unapproved change run).
// The exception is a governance refusal — a chain that cannot satisfy its
// own tier returns ErrApprovalUnderprovisioned, because letting the plan
// through would hand the caller a rubber stamp.
// supersedePendingApprovals expires the pending rows that belong to the plan
// version a re-plan/takeover just replaced. Rows for a different non-empty
// hash are left alone: a concurrent re-plan may already have installed a
// pending chain for a newer artifact, and expiring it would leave the current
// plan with no approval. Legacy empty-hash rows are expired as before.
func (s *ChangeService) supersedePendingApprovals(ctx context.Context, run *state.Run, supersededPlanHash string) {
	approvals, err := s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: run.ID, Status: "pending"})
	if err != nil {
		return
	}
	for _, old := range approvals {
		if supersededPlanHash != "" && old.PlanHash != "" && old.PlanHash != supersededPlanHash {
			continue
		}
		// Mark the superseded row expired so the pending list stays clean;
		// the audit trail keeps both (the old row is updated, not deleted).
		now := time.Now().UTC()
		old.Status = "expired"
		old.ActedAt = &now
		if err := approval.MarkSuperseded(old, "superseded by re-plan"); err != nil {
			log.Warn("approval kickoff: superseded row's chain metadata unreadable; reason not recorded",
				"run_id", run.ID, "approval_id", old.ID, "error", err)
		}
		if err := s.store.UpdateApproval(ctx, old); err != nil {
			log.Warn("approval kickoff: superseding old pending approval failed", "run_id", run.ID, "approval_id", old.ID, "error", err)
		}
	}
}

func (s *ChangeService) kickoffApproval(ctx context.Context, run *state.Run, manifestDigest, supersededPlanHash string) error {
	if s.approval == nil || run == nil || run.PlanJSON == "" {
		return nil
	}

	// The approval floor ships inside the persisted artifact.
	var p plan.Plan
	if err := json.Unmarshal([]byte(run.PlanJSON), &p); err != nil {
		log.Warn("approval kickoff: plan artifact unparsable; skipping", "run_id", run.ID, "error", err)
		return nil
	}
	if !plan.VerifyHash(&p, run.PlanHash) {
		log.Warn("approval kickoff: plan artifact hash mismatch; skipping", "run_id", run.ID)
		return nil
	}

	// Workflow approval is persisted in the artifact and covered by the
	// versioned plan hash. V1 legacy artifacts predate this field, so they
	// retain the old inline-source fallback.
	spec := p.Approval
	if spec == nil {
		spec = parseInlineApprovalSpec(run.WorkflowName)
	}
	declared := ""
	if spec != nil {
		declared = spec.Level
	}
	if aiRiskFloorFromRun(run) == "high" && declared != "" && declared != approval.LevelHigh {
		return fmt.Errorf("%w: AI proposal change requires approval.level=high; the workflow declares %q",
			ErrApprovalUnderprovisioned, declared)
	}

	// One definition of the routing rule, shared with PlanChange's tier
	// recording (see derivedApprovalTier).
	tier := derivedApprovalTier(run)
	if tier == "" {
		tier = approval.LevelStandard
	}

	// Quorum comes from the TIER, not from what the workflow happened to
	// write: routing a change to high is the statement that two humans
	// must review it. A workflow that declares nothing used to fall back
	// to "the creator, alone, one vote" — which silently turned every
	// undeclared high-tier change (including anything the risk floor
	// raised, i.e. any irreversible step) into a self-approval.
	minApprovers, err := approval.MinApproversFor(tier)
	if err != nil {
		return fmt.Errorf("approval kickoff: %w", err)
	}
	approvers := []string{}
	if spec != nil {
		approvers = spec.Approvers
		// A workflow may tighten its own quorum, never loosen the tier's.
		if spec.MinApprovers > minApprovers {
			minApprovers = spec.MinApprovers
		}
	}

	// exclude_initiator: forced for the high tier (spec 605), otherwise
	// whatever the author declared. Emergency keeps its single fast
	// approver — see approval.ForcesInitiatorExclusion.
	excludeInitiator := approval.ForcesInitiatorExclusion(tier)
	if !excludeInitiator && spec != nil {
		excludeInitiator = spec.ExcludeInitiator
	}

	if len(approvers) == 0 && !excludeInitiator && minApprovers <= 1 {
		// Standard tier, no declaration: keep the fail-safe record that
		// names the creator, so an unreviewed workflow still leaves a
		// real approval trail. Higher tiers cannot take this shortcut.
		approvers = []string{run.Creator}
	}

	// The set that can actually reach the quorum, after independence is
	// applied. Checking this at plan time rather than at decision time
	// means an unsatisfiable chain is refused before anyone is told to go
	// approve it.
	votable := approvers
	if excludeInitiator {
		votable = withoutIdentity(approvers, run.Creator)
	}
	if len(votable) < minApprovers {
		return fmt.Errorf(
			"%w: %s-level change needs %d independent approver(s) but the workflow declares %d votable (%v); "+
				"declare approval.approvers with people other than the change creator",
			ErrApprovalUnderprovisioned, tier, minApprovers, len(votable), approvers)
	}

	// Claim this kickoff against the plan version it parsed. The check is a
	// CAS on plan_hash and runs before any pending chain is touched: a stale
	// kickoff must not expire the newer plan's approval or create a chain
	// bound to an artifact the run no longer holds.
	if err := s.claimKickoffTier(ctx, run, tier); err != nil {
		return fmt.Errorf("approval kickoff: %w", err)
	}

	// Supersede pending approvals for the version this kickoff replaced.
	s.supersedePendingApprovals(ctx, run, supersededPlanHash)

	created, err := s.approval.Create(ctx, approval.CreateRequest{
		RunID:            run.ID,
		Level:            tier,
		Approvers:        approvers,
		MinApprovers:     minApprovers,
		ExpiresAt:        s.approvalExpiryFor(tier),
		PlanHash:         run.PlanHash,
		ManifestDigest:   manifestDigest,
		Initiator:        run.Creator,
		ExcludeInitiator: excludeInitiator,
	})
	if err != nil {
		log.Warn("approval kickoff: create failed; apply gate still enforces approval", "run_id", run.ID, "level", tier, "error", err)
		return nil
	}

	// The outcome is that the chain exists; the derived tier was already
	// recorded by claimKickoffTier as a targeted approval_level write.
	// here. It used to be (`Result: tier`, a value that is neither an outcome
	// nor a run status), and it is not lost by dropping it: this row's Target
	// IS the approval id, whose row carries `level`, and the run carries
	// ApprovalLevel. Duplicating it in a vocabulary column cost the column its
	// meaning — every result is now a token the column can be queried by.
	s.recordAudit(ctx, &state.Audit{
		ID:        newID("aud-"),
		RunID:     run.ID,
		Action:    state.AuditActionApprovalKickoff,
		Actor:     "system",
		Target:    created.ID,
		Result:    state.AuditResultSuccess,
		Timestamp: time.Now().UTC(),
	})
	log.Info("approval chain kicked off",
		"run_id", run.ID,
		"level", tier,
		"declared", declared,
		"floor", p.ApprovalFloor,
		"min_approvers", minApprovers)

	// Post-create observer (ChatOps card, Jira mirror, ...): the record
	// is durable, so mirror failures can only lose visibility, never
	// correctness. Fan-out over every installed observer, each panic-
	// recovered: one misbehaving mirror must not kill the chain or the
	// other mirrors' delivery.
	for _, fn := range s.onApprovalCreate {
		func() {
			defer func() { _ = recover() }()
			fn(created)
		}()
	}
	return nil
}

// parseInlineApprovalSpec extracts the approval declaration from an
// inline workflow YAML source. Returns nil when the source is not
// inline YAML or carries no approval declaration — callers treat that
// as "no declaration" and let the risk floor drive the tier.
func parseInlineApprovalSpec(src string) *dsl.ApprovalSpec {
	src = strings.TrimSpace(src)
	if src == "" {
		return nil
	}
	// Path-shaped sources (single line with a separator, no newlines)
	// are workflow files the gRPC layer cannot read; treat as no
	// declaration — the floor alone drives the tier.
	if !strings.ContainsAny(src, "\n\r") && (strings.ContainsAny(src, `/\`) || !strings.Contains(src, " ")) {
		return nil
	}
	wf, err := dsl.NewParser().ParseBytes([]byte(src))
	if err != nil || wf == nil {
		return nil
	}
	return wf.Approval
}

// derivedApprovalTier computes a change's approval tier from its
// persisted plan artifact: max(workflow declaration, plan floor). It is
// the single definition of that rule — kickoffApproval routes the chain
// with it, and PlanChange records it so no governance gate has to guess.
//
// Returns "" when the artifact is missing or unparsable, which callers
// must NOT read as "standard": an unplanned run has no tier at all.
func derivedApprovalTier(run *state.Run) string {
	if run == nil || run.PlanJSON == "" {
		return ""
	}
	var p plan.Plan
	if err := json.Unmarshal([]byte(run.PlanJSON), &p); err != nil {
		return ""
	}
	spec := p.Approval
	if spec == nil {
		spec = parseInlineApprovalSpec(run.WorkflowName)
	}
	declared := ""
	if spec != nil {
		declared = spec.Level
	}
	tier := risk.MaxLevel(declared, p.ApprovalFloor)
	if tier == "" {
		tier = approval.LevelStandard
	}
	// AI-generated proposals carry their intake floor on the run. A later
	// PlanChange (including a human re-plan) must not lower it, and the
	// emergency fast lane must not replace the two-person high chain.
	if aiRiskFloorFromRun(run) == "high" && tier != approval.LevelHigh {
		tier = approval.LevelHigh
	}
	return tier
}

// verifyStoredPlanHash recomputes the canonical hash of the plan JSON
// persisted on the run and compares it with run.PlanHash. A mismatch (or
// an unparsable artifact) means the stored plan drifted from the one that
// was approved; callers must refuse to execute and demand a re-plan.
func verifyStoredPlanHash(run *state.Run) error {
	var p plan.Plan
	if err := json.Unmarshal([]byte(run.PlanJSON), &p); err != nil {
		return fmt.Errorf("stored plan for change %q is corrupt and cannot be verified: %v (re-plan required)", run.ID, err)
	}
	if !plan.VerifyHash(&p, run.PlanHash) {
		return fmt.Errorf("stored plan for change %q does not match its plan hash (plan replaced or corrupted since approval; re-plan required)", run.ID)
	}
	return nil
}

// --- ApplyChange -----------------------------------------------------------
