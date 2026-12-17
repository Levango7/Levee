// run.go implements the execution closures of the EngineAdapter seam:
// Run drives the stored plan artifact through the ClosureRunner
// synchronously; Retry re-executes an explicit host subset (or a fresh
// plan when replan is requested); Rollback reverses the stored plan via
// rollback.Manager. All three honour the process-wide parallel-run cap and
// re-verify the plan artifact before touching any target.
//
// Snapshot wiring (design §4.4.4.2 / §4.4.6.3): when a snapshot store is
// configured (--engine-snapshot-dir / WithSnapshotDir), every execution
// installs a channel-aware remoteSnapshotter on the closure (capture
// before the first batch) and the matching SnapshotRestoreFunc on the
// rollback manager (restore instead of undo steps for strategy
// "snapshot"). Without a store both halves are disabled: capture is
// skipped (pre-wiring behaviour) and snapshot steps restore as "not
// wired" skips — never silent undo actions. Snapshots are keyed by the
// CHANGE id so the manual RollbackChange path (which knows no closure
// run id) finds them too.

package wiring

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/batch"
	"github.com/nexus/levee/internal/engine"
	"github.com/nexus/levee/internal/evidence"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/inventory"
	"github.com/nexus/levee/internal/lock"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/rollback"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/verify"
)

// acquire takes one of the parallel-run slots (non-blocking). The returned
// release func must be called when the run finishes.
func (e *Engine) acquire(changeID string) (func(), error) {
	select {
	case e.sem <- struct{}{}:
		return func() { <-e.sem }, nil
	default:
		return nil, fmt.Errorf("wiring: refusing to start change %q: %d changes are already executing (cap: --engine-max-parallel-runs=%d)",
			changeID, len(e.sem), e.maxParallelRuns)
	}
}

// newRunRunner builds a FRESH set of per-run subsystems. ClosureRunner is
// single-flight and its subsystems carry per-run state (locks keyed by run,
// materialised gates), so nothing here may be shared across runs.
//
// Policy choices (docs/design-engine-wiring.md §A2):
//   - batch/target error policies are abort: the first failure stops the
//     run and triggers rollback of executed batches;
//   - rollback whitelists every module: a change that can be planned can
//     be undone by the same machinery;
//   - declared workflow gates are materialised from the plan and enforced;
//     gates the engine cannot execute (unknown type, missing runtime for
//     slo/human checks) fail the run rather than silently passing;
//   - the host guard re-validates frozen targets between lock acquisition
//     and mutation (planning-time check alone is stale);
//   - post-rollback verification is wired, but stays inert unless the plan
//     opts in with rollback.verify_after (spec §7.1).
//
// newRunRunner builds a FRESH set of per-run subsystems. ClosureRunner is
// single-flight and its subsystems carry per-run state (locks keyed by run,
// materialised gates), so nothing here may be shared across runs.
//
// ctx is used only for the synchronous run-record read that resolves the
// rollback notification recipients; it is not retained.
func (e *Engine) newRunRunner(ctx context.Context, rx *runExec, changeID string) *engine.ClosureRunner {
	lockMgr := lock.NewLockManager(lock.NewLockStore(e.store), e.store)
	lockMgr.SetTTL(e.lockTTL)

	gateMgr := verify.NewGateManager()

	// Snapshot halves: the capture hook (engine.WithSnapshotter) and the
	// restore callback (rollback.WithSnapshotRestore) share one manager
	// over one store. Both stay nil when no snapshot dir is configured —
	// the closure then skips capture entirely (its nil check) and the
	// restore side records "not wired" skips.
	var snapHook engine.Snapshotter
	var runSnapHook engine.RunSnapshotter
	snapOpts := make([]rollback.ManagerOption, 0, 5)
	if rx != nil && e.snapshotDir != "" {
		if store, err := rollback.NewFileSnapshotStore(e.snapshotDir); err != nil {
			log.Error("snapshot store init failed; snapshot capture disabled", "error", err)
		} else if mgr, err := rollback.NewSnapshotManager(store); err != nil {
			log.Error("snapshot manager init failed; snapshot capture disabled", "error", err)
		} else {
			snapshotter := newRemoteSnapshotter(rx, mgr, changeID)
			snapHook = snapshotter
			// Same store, same channel cache, same condition — only the
			// cardinality differs (once per run, not once per step).
			runSnapHook = newRunRemoteSnapshotter(snapshotter)
			snapOpts = append(snapOpts,
				rollback.WithSnapshotRestore(snapshotter.RestoreForStep),
				rollback.WithRunID(changeID))
		}
	}

	rollbackMgr := rollback.NewManager(append([]rollback.ManagerOption{
		rollback.WithWhitelistAll(),
		rollback.WithConcurrency(e.rollbackConcurrency),
		rollback.WithStopOnError(false),
	}, snapOpts...)...)

	batchCtrlOpts := []batch.ControllerOption{
		batch.WithBatchErrorPolicy(batch.PolicyAbort),
		batch.WithTargetErrorPolicy(batch.PolicyAbort),
	}
	if e.execLimiter != nil {
		// Manager wraps the limiter with first-class ctx support
		// and stats; a zero wait timeout keeps Acquire bounded by
		// the caller's ctx (pure back-pressure, never a rejection).
		batchCtrlOpts = append(batchCtrlOpts,
			batch.WithConcurrencyManager(batch.NewConcurrencyManager(e.execLimiter, "batch", 0)))
	}
	if e.batchDefaultConcurrency > 0 {
		batchCtrlOpts = append(batchCtrlOpts,
			batch.WithDefaultBatchConcurrency(e.batchDefaultConcurrency))
	}
	if e.batchMaxConcurrency > 0 {
		batchCtrlOpts = append(batchCtrlOpts,
			batch.WithMaxBatchConcurrency(e.batchMaxConcurrency))
	}
	batchCtrl := batch.NewController(batchCtrlOpts...)

	store := e.store
	// Post-rollback verification (T037) is wired per run and reuses the same
	// gate manager that enforced this plan's declared gates. The verifier runs
	// in phase mode (nil gate list), so it re-runs exactly the post-apply
	// gates this plan declared — never a separate set. It only fires for plans
	// that opt in with rollback.verify_after: true (spec §7.1); for every
	// other plan this argument being non-nil changes nothing versus the nil it
	// used to be.
	//
	// The Grader goes on at the same time (WithGrader): the engine calls
	// VerifyAndGrade, so a verifier without one would classify the outcome
	// and throw the grade away, leaving PostVerifyResult.Grade empty and
	// notify / escalate / audit unreachable. rollback_grade.go documents what
	// each action does today and what is not wired yet.
	//
	// The timeout is passed rather than left at the default so a deployment
	// with slow gates can bound the detached verification (see
	// WithPostVerifyTimeout); zero keeps rollback.DefaultVerifyTimeout.
	actors := e.resolveRollbackActors(ctx, changeID)
	// The emergency override for the change calendar comes from the stored
	// workflow's own declaration, not from the tier risk scoring derived — see
	// declaresEmergency. An unreadable workflow grants nothing.
	calendarEmergency := e.declaresEmergencyFor(ctx, changeID)
	postVerifier, err := rollback.NewPostRollbackVerifier(gateMgr,
		rollback.WithGrader(e.newRunRollbackGrader(e.newRunNotifySink(actors), changeID)),
		rollback.WithVerifyTimeout(e.postVerifyTimeout))
	if err != nil {
		// Reachable only with a nil gate manager, which gateMgr never is
		// here. Fail soft rather than refuse the run: what is lost is an
		// advisory record, not a safety property.
		log.Error("post-rollback verifier init failed; post-rollback verification disabled", "error", err)
	}
	cr := engine.NewClosureRunner(store, lockMgr, gateMgr, rollbackMgr, batchCtrl, postVerifier,
		gateRecorderOption(store, changeID),
		engine.WithGateObserver(changeBoundGateObserver(changeID, e.gateObserver)),
		engine.WithHostGuard(func(ctx context.Context, hosts []string) error {
			if err := inventory.ValidateNotFrozen(ctx, store, hosts); err != nil {
				return err
			}
			// The same calendar the plan consulted, asked again now that the
			// change is about to touch targets: a freeze raised while the
			// change sat in approval must still stop it. Rollback never comes
			// through engine.ClosureRunner.Run, so this stays out of the
			// recovery path — TestCalendarGateIsForwardOnly pins that.
			return e.assertCalendarAllowsExecution(ctx, rx, hosts, calendarEmergency)
		}),
		// Gate runtime: the deployment capabilities declared gates may need
		// (Prometheus endpoint for slo, approval transport for human). It is the
		// same value GeneratePlan checks against, so a plan that was accepted is
		// always executable here — see Engine.gateRuntime.
		engine.WithGateRuntime(e.gateRuntime().WithChannels(rx.gateChannelProvider())),
	)
	if snapHook != nil {
		// The WithSnapshotter option is applied post-construction via a
		// dedicated setter to keep the constructor signature stable.
		cr.SetSnapshotter(snapHook)
		// The run-level baseline rides on the same store and the same
		// channel cache, so it is installed (or not) under exactly the same
		// condition as the step-level one — one --engine-snapshot-dir
		// decides both. It is a separate hook because its failure semantics
		// differ: a plan that declares a baseline and finds nothing installed
		// is refused before any mutation rather than silently skipped.
		cr.SetRunSnapshotter(runSnapHook)
	}
	return cr
}

// runChange is the EngineAdapter.Run closure. ChangeService has already
// verified the artifact gates and transitioned the run to "running" before
// invoking us; the artifact is re-verified here defensively.
func (e *Engine) runChange(ctx context.Context, changeID string, _ bool, maxConcurrency int32) (string, bool, string, error) {
	release, err := e.acquire(changeID)
	if err != nil {
		return "", false, "", err
	}
	defer release()

	p, err := e.loadStoredPlan(ctx, changeID)
	if err != nil {
		return "", false, "", err
	}
	if maxConcurrency > 0 {
		for i := range p.Batches {
			p.Batches[i].MaxConcurrency = int(maxConcurrency)
		}
	}
	return e.executePlan(ctx, changeID, p, false)
}

// executePlan drives the full closure once and persists batch/step rows
// under the change's run id (operator-visible evidence). Callers own the
// parallel-run slot (see acquire); executePlan itself does not take one.
//
// When an execution guard is attached (cluster mode), the whole closure
// runs fenced: the lease is claimed before dispatch, renewed by a
// background heartbeat (TTL/3, independent of step progress — slow steps
// never let the lease lapse), re-validated before evidence persistence,
// and released at the end. Losing the lease mid-flight surfaces as an
// engine.ErrFencedOut error chain: step dispatch stops immediately, the
// closure skips its automatic rollback (see closure.go), and this
// function refuses to persist the superseded evidence.
//
// resumable selects retry-from-interrupt semantics: when true, batches whose
// every (step, host) combination already has a "success" row from an
// idempotent module are skipped (their evidence is recorded as "skipped"),
// so a node that crashed mid-flight resumes from where it broke instead of
// re-running the whole plan. resumable MUST be true only when retrying a run
// that ended in the "interrupted" terminal state — for fresh applies and for
// failed/rolled_back retries it must be false (a rollback may have undone a
// previously-successful step, making the skip unsafe).
func (e *Engine) executePlan(ctx context.Context, changeID string, p *plan.Plan, resumable bool) (execRunID string, success bool, phase string, err error) {
	// Fencing begin: in cluster mode an execution without a lease would
	// be an invisible takeover candidate — refuse outright instead.
	var lease ExecutionLease
	if e.guard != nil {
		lease, err = e.guard.Begin(ctx, changeID)
		if err != nil {
			return "", false, "", fmt.Errorf("wiring: fenced execution of %q: %w", changeID, err)
		}
		defer func() { _ = lease.End(context.WithoutCancel(ctx)) }()
		stopHeartbeat := e.startLeaseHeartbeat(lease)
		defer stopHeartbeat()
	}

	// Resumable retry: drop batches that already completed idempotently and
	// persist "skipped" evidence for audit completeness. The engine then runs
	// the filtered plan unchanged.
	if resumable {
		skip, serr := e.completedIdempotentBatches(ctx, changeID, p)
		if serr == nil && len(skip) > 0 {
			resumePlan, skipped := buildResumePlan(p, skip)
			e.persistResumeEvidence(ctx, changeID, skipped)
			p = resumePlan
		}
	}

	// D-2 v2 design item 5 (fail-closed): a plan that declares
	// snapshot-based rollback requires a wired snapshot store — without
	// one, capture never happens and the rollback would discover
	// mid-unwind that its restore basis does not exist. Refuse BEFORE
	// any dispatch instead of skipping afterwards.
	if err := e.checkSnapshotCapability(p); err != nil {
		return "", false, "", err
	}

	rx, err := newRunExec(ctx, e, lease)
	if err != nil {
		return "", false, "", err
	}
	defer rx.close()

	// Fresh subsystem instances per execution (see newRunRunner). The
	// runner needs rx (the snapshotter captures over its channel cache),
	// so it is assembled AFTER the runExec exists.
	runner := e.newRunRunner(ctx, rx, changeID)

	res, runErr := runner.Run(ctx, p, rx.executeFunc())
	if res == nil {
		// Only possible for an extraordinary rand failure in Run.
		return "", false, "", errors.Join(
			fmt.Errorf("wiring: closure run for change %q produced no result", changeID), runErr)
	}

	// Evidence gate: a superseded executor must not persist its late
	// evidence — the takeover's interrupted state and its audit chain
	// must not be polluted by rows from an execution the cluster has
	// already written off. Dirty evidence is worse than missing
	// evidence (the takeover trace records what happened).
	if lease != nil {
		if oerr := lease.Owns(context.WithoutCancel(ctx)); oerr != nil {
			// ...but "missing evidence" is only honest if it is also RECORDED
			// as missing. Without this trace the run's empty step list reads
			// exactly like "nothing ran", when the truth is "steps ran and
			// their evidence was thrown away". internal/evidence turns this
			// event into the run's verdict.
			e.recordRunFact(ctx, changeID, state.EventEvidenceDiscarded, map[string]any{
				"reason": "lease_lost_before_persist",
				"error":  oerr.Error(),
			})
			return res.RunID, false, string(res.Phase), fmt.Errorf(
				"wiring: %q fenced out before evidence persistence: %w", changeID, oerr)
		}
	}

	persistErr := e.persistClosureResults(ctx, changeID, p, res, rx.snapshotOutputs())
	if persistErr != nil {
		// The outcome stands; what is unknown is how much of it was written.
		// Record that fact before the caller settles the status, so a reader
		// never has to infer it from an error string that goes nowhere.
		e.recordRunFact(ctx, changeID, state.EventEvidenceIncomplete, map[string]any{
			"reason": "persist_failed",
			"error":  persistErr.Error(),
		})
	}
	if runErr != nil {
		if persistErr != nil {
			runErr = errors.Join(runErr, fmt.Errorf("persisting step evidence: %w", persistErr))
		}
		return res.RunID, false, string(res.Phase), runErr
	}
	if persistErr != nil {
		// Execution outcome stands, but evidence is incomplete — report the
		// failure on top of the phase so the caller cannot mistake this for
		// a clean success.
		return res.RunID, false, string(res.Phase), fmt.Errorf("wiring: persisting step evidence: %w", persistErr)
	}
	return res.RunID, res.Phase == engine.PhaseCompleted, string(res.Phase), nil
}

// startLeaseHeartbeat renews the execution lease at TTL/3 from a
// background goroutine until the returned stop function is called.
// Renewal is deliberately decoupled from step progress: the TTL bounds
// post-crash detection latency, not execution duration, so a healthy
// executor running slow steps keeps its lease indefinitely. A failed
// renewal (fenced out) stops the loop — the step-dispatch Owns gate
// will surface the loss at the next structural write.
func (e *Engine) startLeaseHeartbeat(lease ExecutionLease) (stop func()) {
	interval := e.execLeaseTTL / 3
	if interval <= 0 {
		interval = time.Second
	}
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := lease.Heartbeat(context.Background()); err != nil {
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

// retryChange is the EngineAdapter.Retry closure. It re-executes synchronously
// and owns the run's status lifecycle (CAS into running, terminal write
// out) exactly like apply, so the RPC handler only reflects the outcome.
//
// Honest scope: with replan=false the host subset MUST be explicit (the
// RetryHost path passes it; deriving "failed hosts" from step rows cannot
// tell a still-failing host from one a previous retry already fixed).
// With replan=true a fresh plan is generated and persisted (for the request
// hosts or the stored plan's hosts). It is re-executed whole ONLY when an
// approved approval attests to that new plan version (legacy unbound rows
// included, via the same rule the apply gate uses). Otherwise the new plan
// is persisted but NOT executed: the run goes back to draft/pending with
// its pending approval rows superseded — exactly what PlanChange does for a
// re-planned run — and RetryChange reports FailedPrecondition. Invoking
// retry with replan is therefore a re-plan request, never a way to execute a
// fresh plan under the approval that covered the previous one.
func (e *Engine) retryChange(ctx context.Context, changeID string, replan bool, targetHosts []string) error {
	release, err := e.acquire(changeID)
	if err != nil {
		return err
	}
	defer release()

	p, loadedHash, err := e.loadStoredPlanWithHash(ctx, changeID)
	if err != nil {
		return err
	}
	// loadedHash is the hash loadStoredPlanWithHash actually verified (V2 or
	// legacy V1). The status CAS below is bound to it: PlanChange can win the
	// inverse ordering (write a new plan while the run is still failed, then
	// this retry CASes failed->running) unless the transition also requires
	// the plan hash it loaded.
	priorHash := loadedHash

	if replan {
		hosts := targetHosts
		if len(hosts) == 0 {
			hosts = globalTargets(p)
		}
		_, stored, err := e.GeneratePlan(ctx, changeID, hosts)
		if err != nil {
			return fmt.Errorf("wiring: replan: %w", err)
		}
		// D-1 v2 gate — this path used to skip approval entirely. A
		// re-plan mints a NEW plan version, and the approval that
		// authorised the previous one says nothing about this one;
		// executing the fresh plan under it is precisely the
		// "approve v1, execute v2" drift the apply gate refuses. Ask the
		// store whether any APPROVED row attests to the new hash, using
		// the same predicate settlement and apply use
		// (state.Approval.MatchesPlan) so the three gates cannot drift.
		authorised, legacy, err := e.planAuthorised(ctx, changeID, stored.Hash)
		if err != nil {
			return fmt.Errorf("wiring: replan approval check: %w", err)
		}
		run, err := e.store.GetRun(ctx, changeID)
		if err != nil || run == nil {
			return fmt.Errorf("wiring: get run for replan: %w", err)
		}
		now := utcNow()
		ok, uerr := e.store.UpdateRunPlanIfStatus(ctx, changeID, run.Status, stored.JSON, stored.Hash, now)
		if uerr != nil {
			return fmt.Errorf("wiring: persist replan: %w", uerr)
		}
		if !ok {
			return failedPrecondition(fmt.Errorf(
				"wiring: persist replan refused: change %q left status %q concurrently", changeID, run.Status))
		}
		run.PlanJSON = stored.JSON
		run.PlanHash = stored.Hash
		run.UpdatedAt = now
		if !authorised {
			// Fail closed. The new plan is durable (the operator asked
			// for it and may want to inspect it), but it is NOT executed:
			// hand the run back to the approval flow the way PlanChange
			// does for a re-planned run, so the next step is
			// approve -> apply instead of retry.
			if err := e.reenterApprovalFlow(ctx, run, priorHash); err != nil {
				return err
			}
			return fmt.Errorf("%w: change %q was re-planned to plan %s but no approved approval attests to that version; approve it, then apply the change",
				grpc.ErrReplanNeedsApproval, changeID, stored.Hash)
		}
		if legacy {
			log.Warn("retry replan: authorising via legacy (empty plan_hash) approval; no plan binding", "change_id", changeID)
		}
		// The approval check above attested to stored.Hash; pin the reload so
		// a concurrent PlanChange cannot substitute a different artifact
		// between that check and execution.
		p, err = e.loadStoredPlan(plan.WithExpectedPlanHash(ctx, stored.Hash), changeID)
		if err != nil {
			return err
		}
		loadedHash = stored.Hash
	} else if len(targetHosts) == 0 {
		return fmt.Errorf("wiring: retry without replan requires an explicit host subset (retry with target_hosts, or replan=true)")
	} else {
		p = narrowPlan(p, targetHosts)
		if len(p.Batches) == 0 {
			return fmt.Errorf("wiring: retry hosts %v match no batch of the stored plan", targetHosts)
		}
	}

	// Status lifecycle: only failed/rolled_back runs reach here (RPC guard);
	// CAS into running so a concurrent retry/apply cannot double-execute.
	run, err := e.store.GetRun(ctx, changeID)
	if err != nil || run == nil {
		return fmt.Errorf("wiring: get run for retry: %w", err)
	}
	old := run.Status

	// Before re-running: does this run's evidence describe what happened? A run
	// whose evidence was lost (fenced executor, failed persistence, dead owner)
	// may have already changed hosts, and this retry applies the plan again on
	// top of that. The retry is NOT refused — for `interrupted` the engine
	// resumes from the persisted prefix and leans on idempotency declarations —
	// but the decision is recorded on the run's own trace chain, so "we chose to
	// re-run an undocumented state" is a fact and not a reconstruction.
	if v, verr := evidence.ForRun(ctx, e.store, changeID, old); verr != nil {
		log.Warn("retry: evidence verdict unavailable", "run_id", changeID, "error", verr)
	} else if v.Kind.UnsafeToBlindRetry() {
		log.Warn("retrying a run whose outcome is not fully documented",
			"run_id", changeID, "verdict", string(v.Kind), "reason", v.Reason)
		e.recordRunFact(ctx, changeID, state.EventRetryOverUnknownOutcome, map[string]any{
			"verdict": string(v.Kind),
			"reason":  v.Reason,
		})
	}

	ok, err := e.store.UpdateRunStatusIfPlanHash(ctx, changeID, old, runstatus.StatusRunning, loadedHash, utcNow())
	if err != nil {
		return fmt.Errorf("wiring: retry transition: %w", err)
	}
	if !ok {
		return failedPrecondition(fmt.Errorf(
			"wiring: retry refused: change %q status or plan changed concurrently (no longer %q / %s)",
			changeID, old, loadedHash))
	}

	// A retry out of "interrupted" resumes from where the crashed execution
	// stopped: batches whose every step already succeeded via an idempotent
	// module are skipped. Other sources (failed/rolled_back) always re-run
	// the full plan — a rollback may have undone a previously-successful
	// step, so skipping would be unsafe.
	execRunID, _, phase, err := e.executePlan(ctx, changeID, p, old == runstatus.StatusInterrupted)
	final := runstatus.StatusFailed
	switch {
	case phase == string(engine.PhaseRolledBack),
		phase == string(engine.PhasePartialRollback),
		phase == string(engine.PhaseRollbackIncomplete):
		// D-2 v2 design item 4: each rollback verdict keeps its own run
		// status; a partial or incomplete rollback must not read as a
		// clean "rolled_back" (or as a plain failure).
		final = phase
	case err == nil && phase == string(engine.PhaseCompleted):
		final = runstatus.StatusCompleted
	}
	// Terminal write via CAS from the run status vocabulary: a
	// hand-spelled `from` stops matching every row the day the constant
	// is renamed, and the retry silently stops settling its runs.
	ok, casErr := e.store.UpdateRunStatusIf(ctx, changeID, runstatus.StatusRunning, final, utcNow())
	if casErr != nil {
		err = errors.Join(err, fmt.Errorf("wiring: retry final status write: %w", casErr))
	} else if !ok {
		err = errors.Join(err, fmt.Errorf("wiring: retry verdict superseded: change %q no longer running (concurrently transitioned)", changeID))
	}
	_ = e.store.CreateTrace(ctx, &state.Trace{
		ID:        newID("trc-"),
		RunID:     changeID,
		Event:     "retry_finished",
		Actor:     "engine",
		Timestamp: utcNow(),
	})
	// The run settled and retry_finished is its last trace, so the per-run
	// trace chain can close — same best-effort-but-loud contract as the
	// Apply funnel's seal in internal/grpc.
	if serr := audit.SealRunTraceChain(ctx, e.store, changeID); serr != nil {
		log.Warn("trace chain seal failed", "run_id", changeID, "error", serr)
	}
	if err != nil {
		return err
	}
	_ = execRunID
	return nil
}

// planAuthorised reports whether any APPROVED approval row for this change
// attests to planHash, and whether the match came from a legacy (unbound) row.
// It deliberately filters on status="approved": pending, rejected and
// superseded rows authorise nothing, and letting a pending row through would
// reintroduce the very drift this gate closes.
func (e *Engine) planAuthorised(ctx context.Context, changeID, planHash string) (matched, legacy bool, err error) {
	approvals, err := e.store.ListApprovals(ctx, state.ApprovalFilter{RunID: changeID, Status: "approved"})
	if err != nil {
		return false, false, err
	}
	for _, a := range approvals {
		if ok, lg := a.MatchesPlan(planHash); ok {
			return true, lg, nil
		}
	}
	return false, false, nil
}

// reenterApprovalFlow puts a re-planned run back into the approval flow:
// status draft, approval_status pending, and every still-pending approval row
// of the PREVIOUS plan version marked expired. This mirrors the supersede
// step kickoffApproval performs on a re-plan, for the same reason: an
// approval decision collected against the old plan says nothing about the
// new one, and leaving it pending would let a late vote settle the run.
//
// Rows are expired, never deleted — the audit trail keeps both versions. A
// failure to expire an individual row is logged and swallowed (the apply
// gate re-checks approvals anyway), but a failure to write the run itself is
// fatal: returning success with a run still in a failure terminal would
// misrepresent the change as re-planned.
func (e *Engine) reenterApprovalFlow(ctx context.Context, run *state.Run, supersededPlanHash string) error {
	now := utcNow()
	oldStatus := run.Status
	ok, err := e.store.UpdateRunApprovalStatusIf(ctx, run.ID, oldStatus,
		runstatus.StatusDraft, state.ApprovalStatusPending, now)
	if err != nil {
		return fmt.Errorf("wiring: re-enter approval flow for %q: %w", run.ID, err)
	}
	if !ok {
		return failedPrecondition(fmt.Errorf(
			"wiring: re-enter approval flow refused: change %q left status %q concurrently",
			run.ID, oldStatus))
	}
	run.Status = runstatus.StatusDraft
	run.ApprovalStatus = state.ApprovalStatusPending
	run.UpdatedAt = now
	approvals, err := e.store.ListApprovals(ctx, state.ApprovalFilter{RunID: run.ID, Status: "pending"})
	if err != nil {
		return fmt.Errorf("wiring: list pending approvals for %q: %w", run.ID, err)
	}
	for _, old := range approvals {
		// Keep a pending chain that a concurrent re-plan installed for a
		// NEWER hash; only the plan this retry superseded is ours to expire.
		if supersededPlanHash != "" && old.PlanHash != "" && old.PlanHash != supersededPlanHash {
			continue
		}
		actedAt := now
		old.Status = "expired"
		old.ActedAt = &actedAt
		if old.Comment == "" {
			old.Comment = "superseded by retry re-plan"
		}
		if err := e.store.UpdateApproval(ctx, old); err != nil {
			log.Warn("retry replan: superseding old pending approval failed",
				"change_id", run.ID, "approval_id", old.ID, "error", err)
		}
	}
	return nil
}

// rollbackChange is the EngineAdapter.Rollback closure: it reverses the
// stored plan with rollback.Manager (the same machinery the closure path
// uses on failure) and persists the undo evidence. The RPC handler owns
// the run's rolled_back status.
//
// With dryRun set it is a PREVIEW: the same plan is walked against the same
// execution ledger, but nothing is applied — no compensation runs, no
// snapshot is restored, no evidence is persisted and no run id is minted.
// The outcome names the hosts that WOULD be compensated and the hosts that
// would be left alone, which is what the console shows the operator before
// asking "now remediate?".
func (e *Engine) rollbackChange(ctx context.Context, changeID, _ string, _ bool, dryRun bool) (grpc.RollbackOutcome, error) {
	release, err := e.acquire(changeID)
	if err != nil {
		return grpc.RollbackOutcome{}, err
	}
	defer release()

	p, err := e.loadStoredPlan(ctx, changeID)
	if err != nil {
		return grpc.RollbackOutcome{}, err
	}

	// Manual rollback is deliberately OUTSIDE the fencing perimeter
	// (design §7.5-Q3): it does not transit through "running" and does
	// not register an execution lease. A node dying mid-rollback leaves
	// the run in its source (non-running) terminal state, where the
	// takeover loop's running-only scan never picks it up and an
	// operator can simply re-issue the rollback.
	rx, err := newRunExec(ctx, e, nil)
	if err != nil {
		return grpc.RollbackOutcome{}, err
	}
	defer rx.close()

	mgrOpts := []rollback.ManagerOption{
		rollback.WithWhitelistAll(),
		rollback.WithConcurrency(e.rollbackConcurrency),
		rollback.WithStopOnError(false),
	}
	if dryRun {
		// The manager must know it is previewing: a strategy-"snapshot"
		// step would otherwise restore the captured pre-apply state over
		// the target, and a preview that restores a snapshot is not a
		// preview.
		mgrOpts = append(mgrOpts, rollback.WithDryRun(true))
	}
	// Manual rollback shares the snapshot store: strategy-"snapshot"
	// steps restore their pre-apply capture (keyed by the CHANGE id, so
	// this path finds them without knowing any closure run id).
	var runSnap engine.RunSnapshotter
	if e.snapshotDir != "" {
		if store, err := rollback.NewFileSnapshotStore(e.snapshotDir); err != nil {
			log.Error("snapshot store init failed; manual rollback runs without snapshot restore", "error", err)
		} else if snapMgr, err := rollback.NewSnapshotManager(store); err != nil {
			log.Error("snapshot manager init failed; manual rollback runs without snapshot restore", "error", err)
		} else {
			snapshotter := newRemoteSnapshotter(rx, snapMgr, changeID)
			mgrOpts = append(mgrOpts,
				rollback.WithSnapshotRestore(snapshotter.RestoreForStep),
				rollback.WithRunID(changeID))
			// The run-level baseline (spec §7.2) is restored here too, after
			// the compensations. This is what makes `on_failure: manual`
			// compatible with a declared baseline: LE102 used to reject that
			// combination precisely because this path did not restore it, and
			// a baseline captured for a manual rollback to ignore is worse than
			// no baseline at all.
			runSnap = newRunRemoteSnapshotter(snapshotter)
		}
	}
	mgr := rollback.NewManager(mgrOpts...)

	// D-2 v2 design item 1: the manual path holds no BatchResults, so
	// its execution ledger derives from the persisted forward step
	// evidence (the steps table) — compensate what provably ran, and
	// nothing else. An unreadable evidence set fails closed: falling
	// back to the whole plan would restore the pre-D-2 over-broad undo.
	ledger, lerr := e.ledgerFromStoredSteps(ctx, changeID, p)
	if lerr != nil {
		return grpc.RollbackOutcome{}, lerr
	}

	// A preview executes nothing: the manager gets a nil execute function,
	// so every compensation step is recorded as "would have run" and the
	// snapshot restore is refused (WithDryRun above).
	var execFn rollback.ExecuteFunc
	if !dryRun {
		execFn = rx.executeFunc()
	}
	res := mgr.RollbackWithLedger(ctx, p, execFn, ledger)

	compensated, skipped, gaps := rollbackHostBuckets(res)
	if dryRun {
		// A preview persists NOTHING: no run id, no evidence rows, no
		// baseline restore. It answers the operator's question and stops.
		return grpc.RollbackOutcome{
			RolledBackHosts: compensated,
			SkippedHosts:    skipped,
			Gaps:            gaps,
		}, nil
	}

	// Run-level baseline restore, after the compensations for the same
	// reason as on the closure path: the run's pre-state is the last word on
	// the paths it covers.
	//
	// A failure here is JOINED onto the outcome rather than returned alone.
	// The compensations may well have succeeded, and reporting only "baseline
	// restore failed" would hide that — while reporting only success would
	// hide the baseline. The operator needs both facts, in that order.
	if runSnap != nil && p.RunSnapshot != nil {
		if rsErr := runSnap.RestoreRun(ctx, changeID, compensated, p.RunSnapshot); rsErr != nil {
			log.Error("manual rollback: run baseline restore failed; baseline may not be back on the targets",
				"change_id", changeID, "error", rsErr)
			res.Error = errors.Join(res.Error,
				fmt.Errorf("wiring: manual rollback restored compensations but not the run baseline: %w", rsErr))
			res.Success = false
		}
	}

	rbID := newID("rb-")
	persistErr := e.persistRollbackResults(ctx, changeID, res, rx.snapshotOutputs())
	hosts := compensated

	if !res.Success {
		cause := res.Error
		if cause == nil {
			cause = fmt.Errorf("partial rollback: some undo steps failed")
		}
		if persistErr != nil {
			cause = errors.Join(cause, fmt.Errorf("persisting rollback evidence: %w", persistErr))
		}
		// Classify it: the compensations ran and did not finish. Wrapping
		// rollback.ErrIncomplete is what lets the transport report an outcome
		// (Success=false, rollback_incomplete) instead of a server fault, while
		// the joined cause still names what failed.
		return grpc.RollbackOutcome{RunID: rbID, RolledBackHosts: hosts, SkippedHosts: skipped, Gaps: gaps},
			fmt.Errorf("%w: %w", rollback.ErrIncomplete, cause)
	}
	if persistErr != nil {
		return grpc.RollbackOutcome{RunID: rbID, RolledBackHosts: hosts, SkippedHosts: skipped, Gaps: gaps},
			fmt.Errorf("wiring: rollback succeeded but persisting evidence failed: %w", persistErr)
	}
	return grpc.RollbackOutcome{RunID: rbID, RolledBackHosts: hosts, SkippedHosts: skipped, Gaps: gaps}, nil
}

// planNeedsSnapshot reports whether any step of p declares the
// strategy-"snapshot" rollback basis (D-2 v2 design item 5).
func planNeedsSnapshot(p *plan.Plan) bool {
	for _, b := range p.Batches {
		for _, s := range b.Steps {
			if s.Rollback != nil && s.Rollback.Strategy == "snapshot" {
				return true
			}
		}
	}
	return false
}

// checkSnapshotCapability fails closed when p declares snapshot-based
// rollback but this engine cannot capture/restore (no
// --engine-snapshot-dir, or the store/manager cannot be constructed).
// Called before any dispatch so the gap surfaces as a refusal, never as
// a mid-rollback "restore not wired" skip (D-2 v2 design item 5).
func (e *Engine) checkSnapshotCapability(p *plan.Plan) error {
	if !planNeedsSnapshot(p) {
		return nil
	}
	if e.snapshotDir == "" {
		return fmt.Errorf("wiring: plan %q declares snapshot rollback but no snapshot store is configured (--engine-snapshot-dir); refusing to execute (fail-closed, D-2 v2)", p.ID)
	}
	snapStore, err := rollback.NewFileSnapshotStore(e.snapshotDir)
	if err != nil {
		return fmt.Errorf("wiring: plan %q declares snapshot rollback but the snapshot store at %q is unusable: %w (fail-closed, D-2 v2)", p.ID, e.snapshotDir, err)
	}
	if _, err := rollback.NewSnapshotManager(snapStore); err != nil {
		return fmt.Errorf("wiring: plan %q declares snapshot rollback but the snapshot manager is unusable: %w (fail-closed, D-2 v2)", p.ID, err)
	}
	return nil
}

// ledgerFromStoredSteps derives the manual-rollback execution ledger from
// persisted step evidence (D-2 v2 design item 1). Only rows that match a
// FORWARD plan step of p on its declaring batch/target count:
//   - status "success" → ran (MarkRan)
//   - status "failed" with an exit code → dispatched and failed
//     (MarkUnknown: it still needs its declared compensation; residue
//     undetermined)
//   - status "failed" with no exit code → refused before dispatch
//     (executor.ErrNotExecuted): no target command ran, so no compensation
//     is required and the row is ignored
//   - status "skipped" → resume marker, not a dispatch — ignored (the
//     original success row exists alongside it)
//
// Compensation idempotency: a forward step whose declared compensation
// ALREADY completed successfully on that host is marked Compensated, so a
// later rollback skips it instead of running its undo a second time (a
// non-idempotent undo — append a line, bump a counter, open a ticket — would
// land twice). Only SUCCESSFUL prior compensations count: a compensation that
// failed is exactly what the partial/incomplete remedy path exists to retry,
// and suppressing it would block the remedy. MarkRan/MarkUnknown clear the
// flag, so a re-applied step needs compensating again.
//
// The undo step names come from the plan, which is hash-bound and immutable
// (P1-1), so they are a reliable join key. A workflow that names an undo
// step identically to a forward step is the documented ambiguity left to the
// future compensation-idempotency extension point: such a run is REFUSED
// here rather than guessed at, because its undo rows are indistinguishable
// from forward evidence.
//
// With no forward evidence at all the ledger is empty and nothing is
// compensated — pre-engine runs cannot reach this path (loadStoredPlan
// refuses runs without a stored artifact).
func (e *Engine) ledgerFromStoredSteps(ctx context.Context, changeID string, p *plan.Plan) (*rollback.ExecutionLedger, error) {
	rows, err := e.store.ListSteps(ctx, state.StepFilter{RunID: changeID})
	if err != nil {
		return nil, fmt.Errorf("wiring: list steps for rollback ledger: %w", err)
	}
	forward, undoNames := indexPlanSteps(p)
	if err := refuseUndoNameCollisions(changeID, forward, undoNames); err != nil {
		return nil, err
	}
	// Evidence ordering. A compensation only counts if it completed AFTER the
	// most recent forward execution of the same step on that host: a retry
	// re-runs the stored plan and appends a NEW forward row, so an older undo
	// row must not be read as having restored the newer side effect. Rows
	// without a completion timestamp cannot be ordered, and the safe reading
	// of "cannot tell" is to compensate again (a repeated compensation is
	// visible; a wrongly-skipped one silently hides a gap).
	ledger, latestForward, latestUndo := readStepEvidence(rows, forward)
	// Applied after every MarkRan/MarkUnknown: MarkRan clears the compensated
	// flag, so the flag has to be set last.
	for host, steps := range forward {
		for step := range steps {
			if !ledger.Ran(host, step) {
				continue
			}
			fwdAt, ok := latestForward[host][step]
			if !ok {
				// No completion timestamp on the forward evidence, so a prior
				// compensation cannot be ordered against it. If one IS on
				// record, this is a genuine repeat-or-not question — hand it to
				// the manager, which refuses when the undo does not declare
				// itself idempotent, instead of guessing here.
				if undoSucceeded(latestUndo[host], undoNames[step]) {
					ledger.MarkCompensationUncertain(host, step)
				}
				continue
			}
			for undo := range undoNames[step] {
				if undoAt, ok := latestUndo[host][undo]; ok && undoAt.After(fwdAt) {
					ledger.MarkCompensated(host, step)
					break
				}
			}
		}
	}
	return ledger, nil
}

// undoSucceeded reports whether any of the step's compensation names has a
// successful completion recorded for this host.
func undoSucceeded(undoAt map[string]time.Time, undoNames map[string]bool) bool {
	for undo := range undoNames {
		if _, ok := undoAt[undo]; ok {
			return true
		}
	}
	return false
}

// indexPlanSteps returns the forward step names per host plus, per forward
// step, the step names its compensation writes to the evidence table. The
// snapshot strategy records a synthetic "snapshot:<step>" name (rollback
// Manager.restoreSnapshotStep), so a prior restore is recognisable the same way
// an executed undo command is.
func indexPlanSteps(p *plan.Plan) (forward, undoNames map[string]map[string]bool) {
	forward = make(map[string]map[string]bool)
	undoNames = make(map[string]map[string]bool)
	for _, b := range p.Batches {
		for _, s := range b.Steps {
			if undoNames[s.Name] == nil {
				undoNames[s.Name] = make(map[string]bool)
			}
			switch {
			case s.Rollback == nil:
			case s.Rollback.Strategy == "snapshot":
				undoNames[s.Name]["snapshot:"+s.Name] = true
			default:
				for _, rb := range s.Rollback.Steps {
					undoNames[s.Name][rb.Name] = true
				}
			}
		}
		for _, t := range b.Targets {
			if forward[t] == nil {
				forward[t] = make(map[string]bool)
			}
			for _, s := range b.Steps {
				forward[t][s.Name] = true
			}
		}
	}
	return forward, undoNames
}

// refuseUndoNameCollisions fails closed when an undo step name is also a
// forward step name: their evidence rows are then unseparable, and
// compensating would be a guess.
func refuseUndoNameCollisions(changeID string, forward, undoNames map[string]map[string]bool) error {
	for _, names := range undoNames {
		for name := range names {
			if collidesWithForward(name, forward) {
				return fmt.Errorf(
					"wiring: change %q declares rollback step %q whose name is also a forward step name: its undo evidence cannot be told apart from forward evidence; rename the rollback step (or declare it idempotent) before rolling back",
					changeID, name)
			}
		}
	}
	return nil
}

// readStepEvidence folds the persisted rows into an execution ledger and the
// two completion-time indexes the compensation check needs.
func readStepEvidence(rows []*state.Step, forward map[string]map[string]bool) (
	*rollback.ExecutionLedger, map[string]map[string]time.Time, map[string]map[string]time.Time) {
	ledger := rollback.NewExecutionLedger()
	latestForward := make(map[string]map[string]time.Time)
	latestUndo := make(map[string]map[string]time.Time)
	note := func(m map[string]map[string]time.Time, host, name string, at *time.Time) {
		if at == nil || at.IsZero() {
			return
		}
		if m[host] == nil {
			m[host] = make(map[string]time.Time)
		}
		if cur, ok := m[host][name]; !ok || at.After(cur) {
			m[host][name] = *at
		}
	}
	for _, row := range rows {
		if row == nil {
			continue
		}
		if !forward[row.Host][row.StepName] {
			// Undo evidence: only a SUCCESSFUL compensation counts.
			if row.Status == "success" {
				note(latestUndo, row.Host, row.StepName, row.CompletedAt)
			}
			continue
		}
		switch row.Status {
		case "success":
			note(latestForward, row.Host, row.StepName, row.CompletedAt)
			ledger.MarkRan(row.Host, row.StepName)
		case "failed":
			// No exit code means no process was started: the module refused
			// before dispatch (see runExec.exec). Treat it as never-run so a
			// manual rollback does not compensate untouched state.
			if row.ExitCode == nil {
				continue
			}
			note(latestForward, row.Host, row.StepName, row.CompletedAt)
			ledger.MarkUnknown(row.Host, row.StepName)
		}
	}
	return ledger, latestForward, latestUndo
}

// collidesWithForward reports whether name is also used as a forward step name
// on any host declared by the plan.
func collidesWithForward(name string, forward map[string]map[string]bool) bool {
	for _, steps := range forward {
		if steps[name] {
			return true
		}
	}
	return false
}

// --- stored plan helpers ----------------------------------------------------

// loadStoredPlan reads the persisted plan artifact and re-verifies its
// canonical hash. Mirrors the ChangeService gate defensively: the engine
// executes nothing it cannot prove is the approved plan.
func (e *Engine) loadStoredPlan(ctx context.Context, changeID string) (*plan.Plan, error) {
	p, _, err := e.loadStoredPlanWithHash(ctx, changeID)
	return p, err
}

// loadStoredPlanWithHash is loadStoredPlan plus the hash that was actually
// verified. The hash can be a V2 canonical digest or a legacy V1 64-hex
// digest; callers that CAS a status transition on it MUST use this value, not
// plan.ComputeHash (which only produces V2 and would make every V1 retry
// permanently fail its CAS).
func (e *Engine) loadStoredPlanWithHash(ctx context.Context, changeID string) (*plan.Plan, string, error) {
	run, err := e.store.GetRun(ctx, changeID)
	if err != nil {
		return nil, "", fmt.Errorf("wiring: get run: %w", err)
	}
	if run == nil {
		return nil, "", fmt.Errorf("wiring: change %q not found", changeID)
	}
	// Execution pin: the caller's gate verified a specific artifact hash. A
	// PlanChange between that gate and this reload can write a new plan and
	// hash; comparing against the pin turns that into a refusal instead of
	// executing an unapproved artifact.
	if expected := plan.ExpectedPlanHash(ctx); expected != "" && expected != run.PlanHash {
		return nil, "", failedPrecondition(fmt.Errorf(
			"%w (change %q: gate approved %s, store now holds %s)",
			ErrPlanDrift, changeID, expected, run.PlanHash))
	}
	if run.PlanJSON == "" {
		// A state refusal the operator can act on: plan (and re-approve)
		// first. Classified so the gateway answers 412, not 500.
		return nil, "", failedPrecondition(fmt.Errorf("%w (change %q)", ErrNoPersistedPlan, changeID))
	}
	var p plan.Plan
	if err := json.Unmarshal([]byte(run.PlanJSON), &p); err != nil {
		return nil, "", fmt.Errorf("wiring: stored plan for %q is corrupt: %w", changeID, err)
	}
	if !plan.VerifyHash(&p, run.PlanHash) {
		// Drift between the artifact and the hash the run carries. The
		// remedy is re-planning, so this is a state refusal (412).
		return nil, "", failedPrecondition(fmt.Errorf("%w (change %q)", ErrPlanDrift, changeID))
	}
	return &p, run.PlanHash, nil
}

// narrowPlan returns a copy of p restricted to the given hosts; batches left
// without targets are dropped, batch indices are preserved (the batch row
// key is the original batch_no).
func narrowPlan(p *plan.Plan, hosts []string) *plan.Plan {
	want := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		want[h] = true
	}
	out := &plan.Plan{
		ID:            p.ID,
		WorkflowName:  p.WorkflowName,
		CreatedAt:     p.CreatedAt,
		RiskScore:     p.RiskScore,
		RiskFactors:   p.RiskFactors,
		ApprovalFloor: p.ApprovalFloor,
		Approval:      p.Approval,
		Rollback:      p.Rollback,
		Gate:          p.Gate,
	}
	for _, b := range p.Batches {
		var keep []string
		for _, t := range b.Targets {
			if want[t] {
				keep = append(keep, t)
			}
		}
		if len(keep) == 0 {
			continue
		}
		nb := plan.Batch{
			Index:          b.Index,
			Targets:        keep,
			Steps:          b.Steps,
			MaxConcurrency: b.MaxConcurrency,
			Gate:           b.Gate,
		}
		out.Batches = append(out.Batches, nb)
	}
	for _, b := range out.Batches {
		out.TotalTargets += len(b.Targets)
	}
	return out
}

// globalTargets returns the de-duplicated target set of the plan.
func globalTargets(p *plan.Plan) []string {
	seen := make(map[string]bool)
	var out []string
	for _, b := range p.Batches {
		for _, t := range b.Targets {
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	return out
}

// rollbackHostBuckets sorts the hosts of a rollback into three buckets:
//
//   - compensated: the hosts whose compensation ran — or, in a preview, would
//     run. A commit changed these;
//   - skipped: the hosts the rollback deliberately left alone, because their
//     forward step never ran or an earlier rollback already compensated
//     them. These need nothing;
//   - gaps: the hosts with at least one step that has NO usable compensation
//     — none declared, refused by policy, or an undo that cannot be ordered
//     safely against a prior one. Those steps cannot be undone by any
//     rollback, so they need a human.
//
// The buckets are read off the step results rather than off a second
// execution: a preview and a commit walk the same plan against the same
// execution ledger, so their answers differ only in what was applied. That
// is what lets the console show the preview and then commit the same thing.
//
// A host may be in compensated AND gaps at once: one of its steps has a
// usable compensation (so the rollback WILL touch it) and another has none
// (so part of it stays changed no matter what). Folding that into one bucket
// would either hide the gap or hide the touch, and the operator needs both —
// so the buckets overlap rather than compete.
//
// skipped is the only exclusive bucket: a host lands there only when nothing
// would run AND nothing is missing. A host with a gap is never "skipped",
// because "skipped" means "needs nothing" and a gap means the opposite.
func rollbackHostBuckets(res *rollback.RollbackResult) (compensated, skipped, gaps []string) {
	if res == nil {
		return nil, nil, nil
	}
	seenCompensated := make(map[string]bool)
	seenSkipped := make(map[string]bool)
	seenGap := make(map[string]bool)
	for _, br := range res.BatchResults {
		for _, tr := range br.TargetResults {
			host := tr.Target
			wouldRun, gap := false, false
			for _, sr := range tr.StepResults {
				switch {
				case sr.DryRun:
					// Selected for compensation, stopped by the preview.
					wouldRun = true
				case sr.AlreadyCompensated || sr.NotExecuted:
					// Benign evidence skip: nothing to undo here.
				case sr.Skipped:
					// The step ran but no compensation could be applied.
					gap = true
				default:
					// Executed: the compensation ran.
					wouldRun = true
				}
			}
			if gap && !seenGap[host] {
				seenGap[host] = true
				gaps = append(gaps, host)
			}
			if wouldRun {
				if !seenCompensated[host] {
					seenCompensated[host] = true
					compensated = append(compensated, host)
				}
				continue
			}
			if !gap && !seenSkipped[host] {
				seenSkipped[host] = true
				skipped = append(skipped, host)
			}
		}
	}
	return compensated, skipped, gaps
}

// newID mints a prefixed random identifier (same shape as the gRPC layer's
// helpers, kept local so the engine does not import the service package).
func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is extraordinary; fall back to a fixed
		// prefix collision risk is not worth a panic.
		return prefix + "0000000000000000"
	}
	return prefix + hex.EncodeToString(b[:])
}

// gateRecorderOption builds the audit-backed sink that records per-gate verdicts
// and returns it as a ClosureOption. Construction fails only when the store is
// nil; in that case it returns a no-op option rather than wrapping a nil
// *audit.TraceRecorder in a non-nil interface, which would defeat the engine's
// `gateRecorder == nil` guard and panic on first use. Losing recording is
// acceptable (it is observability, not a safety property) — mirroring the
// fail-soft posture of the post-rollback verifier just above.
//
// changeID is not cosmetic: see gateTracer.
func gateRecorderOption(store state.Store, changeID string) engine.ClosureOption {
	rec, err := audit.NewTraceRecorder(store)
	if err != nil {
		log.Error("gate verdict recorder unavailable; gate verdicts will not be recorded", "error", err)
		return func(*engine.ClosureRunner) {}
	}
	return engine.WithGateRecorder(gateTracer{rec: rec, changeID: changeID})
}

// gateTracer re-keys a gate verdict onto the change row before writing it.
//
// ClosureRunner.Run mints its own ephemeral id (newRunID) and hands it to every
// subsystem as result.RunID; that id never becomes a row in `runs`, while
// trace.run_id is `FOREIGN KEY ... REFERENCES runs (id)` (schema.sql:132) with
// foreign keys ON. Recording under the engine's id therefore cannot land at all:
// every insert dies on the constraint, and because a failed audit write is
// deliberately non-fatal here, the symptom is a log line and an empty timeline
// rather than a failure. Measured, not reasoned — internal/wiring's loopback
// suite runs the real recorder and showed "FOREIGN KEY constraint failed" on
// every gate of every run.
//
// The change id is the identity that exists in `runs` and the one every reader
// already asks by (audit_service.go:488, change_service.go:3113, cmd_audit.go:194),
// so it is also the only key under which a gate verdict is ever retrievable.
// The engine's id is preserved in the row's output as exec_run_id, so a verdict
// can still be correlated with the batches/steps evidence keyed by it.
type gateTracer struct {
	rec      *audit.TraceRecorder
	changeID string
}

func (g gateTracer) RecordGate(ctx context.Context, execRunID, gateName, phase string, passed bool, detail map[string]any) (*state.Trace, error) {
	out := make(map[string]any, len(detail)+1)
	for k, v := range detail {
		out[k] = v
	}
	if execRunID != "" {
		out["exec_run_id"] = execRunID
	}
	return g.rec.RecordGate(ctx, g.changeID, gateName, phase, passed, out)
}

// changeBoundGateObserver stamps the persistent identity onto a verdict before
// the deployment's sink sees it.
//
// The engine cannot do this itself: ClosureRunner.Run mints an ephemeral id and
// every gate verdict it produces carries only that (see gateTracer, which has
// the same problem for the audit row). A chat card that reads "run-9ebe7dc4…"
// is not actionable by a human — the change is what an operator recognises and
// what every read path keys by — so the binding happens where the change id is
// actually in scope: here, at runner construction.
//
// A nil observer stays nil rather than becoming a closure that does nothing:
// the engine treats a nil observer as "not installed", and installing a
// non-nil one for a deployment that asked for nothing would make the
// "announcing is off" state unobservable from the outside.
func changeBoundGateObserver(changeID string, obs engine.GateObserver) engine.GateObserver {
	if obs == nil {
		return nil
	}
	return func(ctx context.Context, v engine.GateVerdict) {
		v.ChangeID = changeID
		obs(ctx, v)
	}
}
