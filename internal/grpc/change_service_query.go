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
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/dbchange"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/permission"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"

	grpcpkg "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetApprovals reads a change's approval chain. The chain was internal-only,
// so an operator looking at a pending change could be told "awaiting approval"
// and nothing else -- not who was asked, how many votes the quorum needs, or
// which plan version a decision attests to. That is the entrap the roadmap's
// approval-centre row names: a vote that cannot land because the quorum is
// short, because the approver is the initiator, or because the plan moved, all
// look the same as "nobody has approved yet".
//
// A chain is not a row per approver: who was asked, the quorum and every
// decision travel together, and the row that carries them stores that part as
// JSON in its comment column. The mapping lives in internal/approval (the
// domain owner), so this reader and the writer cannot disagree about the shape.
//
// Reads are gated like every other read (`view`, on the run's own environment),
// and a deployment without a policy keeps answering.
func (s *ChangeService) GetApprovals(ctx context.Context, req *pb.GetApprovalsRequest) (*pb.GetApprovalsResponse, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}
	if req.GetChangeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "change id is required")
	}
	run, err := s.store.GetRun(ctx, req.GetChangeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", req.GetChangeId())
	}
	if err := authorizeResourceRead(ctx, s.authz, envOf(run), "GetApprovals"); err != nil {
		return nil, err
	}
	rows, err := s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: req.GetChangeId()})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list approvals: %v", err)
	}
	// Stable order across refreshes: a page whose chains shuffle reads as a
	// different chain set each time. The UI keeps its own order on top.
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Level != rows[j].Level {
			return rows[i].Level < rows[j].Level
		}
		return rows[i].ID < rows[j].ID
	})
	out := &pb.GetApprovalsResponse{}
	for _, row := range rows {
		chain, err := approval.ApprovalFromState(row)
		if err != nil {
			// One unreadable row must not hide the chains around it, and it
			// must not be reported as an empty chain either: say which row.
			return nil, status.Errorf(codes.Internal,
				"read approval chain %q: %v", row.ID, err)
		}
		info := &pb.ApprovalInfo{
			Id:               chain.ID,
			ChangeId:         chain.RunID,
			Level:            chain.Level,
			Status:           string(chain.Status),
			Approvers:        chain.Approvers,
			MinApprovers:     int32(chain.MinApprovers),
			PlanHash:         chain.PlanHash,
			Legacy:           chain.PlanHash == "",
			Initiator:        chain.Initiator,
			ExcludeInitiator: chain.ExcludeInitiator,
			// A bound chain whose hash is no longer the run's is a verdict on
			// a superseded plan. An empty run hash counts as not stale: the
			// comparison needs both sides, and "no current plan" is the store
			// saying the run has not (re)planned, not that the chain rotted.
			Stale: chain.PlanHash != "" && run.PlanHash != "" && chain.PlanHash != run.PlanHash,
		}
		if !chain.ExpiresAt.IsZero() {
			info.ExpiresAt = chain.ExpiresAt.Unix()
		}
		for _, d := range chain.Decisions {
			pd := &pb.ApprovalDecision{
				Approver: d.Approver,
				Action:   d.Action,
				Reason:   d.Reason,
			}
			if !d.At.IsZero() {
				pd.DecidedAt = d.At.Unix()
			}
			info.Decisions = append(info.Decisions, pd)
		}
		out.Approvals = append(out.Approvals, info)
	}
	return out, nil
}

// GetDBChangeTicket returns the composed DB change ticket for one change.
// It mirrors `levee dbchange show` — the same read model composed from
// run, plan artifact, approvals, trace/audit chains and step evidence.
// The ticket is a READ MODEL: nothing is written back, and no field is
// re-derived from a live probe that the plan-time gate did not already make.
func (s *ChangeService) GetDBChangeTicket(ctx context.Context, req *pb.GetDBChangeTicketRequest) (*pb.DBChangeTicket, error) {
	tk, err := s.collectDBChangeTicket(ctx, req.GetChangeId())
	if err != nil {
		return nil, err
	}
	return toPBDBChangeTicket(tk), nil
}

// DBChangeTicketDocument renders the same ticket as a Markdown document.
//
// It exists for the REST export path (`GET /changes/<id>/ticket?format=markdown`)
// and shares the collection and the authorisation with the JSON path, so the
// document can never show a change the caller is not allowed to read. The
// renderer itself lives in internal/dbchange — one renderer for both outputs,
// because a printed sheet that says something different from the screen is
// worse than no printed sheet.
func (s *ChangeService) DBChangeTicketDocument(ctx context.Context, changeID string) (string, error) {
	tk, err := s.collectDBChangeTicket(ctx, changeID)
	if err != nil {
		return "", err
	}
	return dbchange.Markdown(tk, dbchange.MarkdownOptions{}), nil
}

// DBChangeTicketPrintableHTML renders the same ticket as a standalone,
// printable HTML document (the "打印 / 另存为 PDF" surface).
//
// It is rendered FROM the Markdown document rather than from the ticket
// struct: one renderer, one set of facts. A second renderer that read the
// struct directly would be a second opinion about the same change, and the
// printed sheet is exactly the artefact that must not disagree with the
// screen.
//
// autoPrint adds the static `window.print()` call; the console's button asks
// for it so the browser's print sheet (and its "save as PDF") is already open.
func (s *ChangeService) DBChangeTicketPrintableHTML(ctx context.Context, changeID string, autoPrint bool) (string, error) {
	tk, err := s.collectDBChangeTicket(ctx, changeID)
	if err != nil {
		return "", err
	}
	return dbchange.HTML(tk, dbchange.HTMLOptions{AutoPrint: autoPrint}), nil
}

// collectDBChangeTicket is the shared body of the JSON and document paths:
// fetch the run, check the caller may read it, then build the ticket.
func (s *ChangeService) collectDBChangeTicket(ctx context.Context, changeID string) (*dbchange.Ticket, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}
	if changeID == "" {
		return nil, status.Error(codes.InvalidArgument, "change id is required")
	}
	run, err := s.store.GetRun(ctx, changeID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", changeID)
	}
	if err := authorizeResourceRead(ctx, s.authz, envOf(run), "GetDBChangeTicket"); err != nil {
		return nil, err
	}

	tk, err := dbchange.Collect(ctx, s.store, changeID)
	if err != nil {
		if errors.Is(err, dbchange.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "change %q not found", changeID)
		}
		return nil, status.Errorf(codes.Internal, "collect dbchange ticket: %v", err)
	}
	return tk, nil
}

// toPBDBChangeTicket converts the internal dbchange.Ticket to the wire format.
func toPBDBChangeTicket(tk *dbchange.Ticket) *pb.DBChangeTicket {
	if tk == nil {
		return nil
	}
	return &pb.DBChangeTicket{
		Change:    toPBChangeSection(tk.Change),
		Sql:       toPBSQLSection(tk.SQL),
		Rollback:  toPBRollbackSection(tk.Rollback),
		Window:    toPBWindowSection(tk.Window),
		Approval:  toPBApprovalSection(tk.Approval),
		Execution: toPBExecutionSection(tk.Execution),
		Audit:     toPBAuditSection(tk.Audit),
	}
}

func toPBChangeSection(cs dbchange.ChangeSection) *pb.ChangeSection {
	return &pb.ChangeSection{
		Id:          cs.ID,
		Label:       cs.Label,
		Status:      cs.Status,
		Priority:    cs.Priority,
		Environment: cs.Environment,
		Creator:     cs.Creator,
		Workflow:    cs.Workflow,
		Template:    cs.Template,
		PlanHash:    cs.PlanHash,
		PlanState:   cs.PlanState,
		CreatedAt:   cs.CreatedAt.Unix(),
		UpdatedAt:   cs.UpdatedAt.Unix(),
	}
}

func toPBSQLSection(ss dbchange.SQLSection) *pb.SQLSection {
	steps := make([]*pb.SQLStep, len(ss.Steps))
	for i, s := range ss.Steps {
		steps[i] = &pb.SQLStep{Step: s.Step, Sql: s.SQL}
	}
	var review *pb.SQLReviewSummary
	if ss.Review != nil {
		review = &pb.SQLReviewSummary{
			Verdict:   ss.Review.Verdict,
			FailCount: int32(ss.Review.FailCount),
			WarnCount: int32(ss.Review.WarnCount),
		}
		for _, f := range ss.Review.Findings {
			review.Findings = append(review.Findings, &pb.SQLReviewFinding{
				Rule:      f.Rule,
				Severity:  f.Severity,
				Step:      f.Step,
				Statement: int32(f.Statement),
				Message:   f.Message,
			})
		}
	}
	return &pb.SQLSection{
		Steps:  steps,
		Review: review,
		HasSql: ss.HasSQL,
	}
}

func toPBRollbackSection(rs dbchange.RollbackSection) *pb.RollbackSection {
	undos := make([]*pb.StepUndo, len(rs.StepUndos))
	for i, u := range rs.StepUndos {
		undos[i] = &pb.StepUndo{
			Step:         u.Step,
			Strategy:     u.Strategy,
			UndoSteps:    int32(u.UndoSteps),
			Irreversible: u.Irreversible,
		}
	}
	return &pb.RollbackSection{
		Strategy:      rs.Strategy,
		OnFailure:     rs.OnFailure,
		VerifyAfter:   rs.VerifyAfter,
		SnapshotPaths: rs.SnapshotPaths,
		StepUndos:     undos,
		HasUndo:       rs.HasUndo,
	}
}

func toPBWindowSection(ws dbchange.WindowSection) *pb.WindowSection {
	return &pb.WindowSection{
		EnforcedAt:      ws.EnforcedAt,
		PersistedPerRun: ws.PersistedPerRun,
		Note:            ws.Note,
	}
}

func toPBApprovalSection(as dbchange.ApprovalSection) *pb.ApprovalSection {
	decisions := make([]*pb.ApprovalDecision, len(as.Decisions))
	for i, d := range as.Decisions {
		decisions[i] = &pb.ApprovalDecision{
			Approver:  d.Approver,
			Action:    d.Action,
			Reason:    d.Reason,
			DecidedAt: d.At.Unix(),
		}
	}
	return &pb.ApprovalSection{
		Level:          as.Level,
		Status:         as.Status,
		Approvers:      as.Approvers,
		Decisions:      decisions,
		PendingCount:   int32(as.PendingCount),
		ApprovedCount:  int32(as.ApprovedCount),
		RejectedCount:  int32(as.RejectedCount),
		MatchesPlan:    as.MatchesPlan,
		LegacyApproval: as.LegacyApproval,
		StaleApproval:  as.StaleApproval,
		HasApproval:    as.HasApproval,
	}
}

func toPBExecutionSection(es dbchange.ExecutionSection) *pb.ExecutionSection {
	return &pb.ExecutionSection{
		Verdict:      es.Verdict,
		Reason:       es.Reason,
		Batches:      int32(es.Batches),
		Steps:        int32(es.Steps),
		TotalTargets: int32(es.TotalTargets),
		HasEvidence:  es.HasEvidence,
	}
}

func toPBAuditSection(as dbchange.AuditSection) *pb.AuditSection {
	return &pb.AuditSection{
		Valid:        as.Valid,
		Count:        int32(as.Count),
		LegacyCount:  int32(as.LegacyCount),
		Verified:     as.Verified,
		Unverifiable: as.Unverifiable,
		VerifyError:  as.VerifyError,
	}
}

// --- PauseChange / ResumeChange --------------------------------------------

// PauseChange pauses a single change. It delegates to the pause
// manager when available; otherwise it performs a direct status
// transition in the store.
// GetChange returns a single change by ID. It returns codes.NotFound
// when the change does not exist.
func (s *ChangeService) GetChange(ctx context.Context, req *pb.GetChangeRequest) (*pb.Change, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	run, err := s.store.GetRun(ctx, req.GetId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", req.GetId())
	}
	if err := s.authorizeRead(ctx, run, "get"); err != nil {
		return nil, err
	}
	out := runToPB(run)
	// include_plan asks for the run's latest stored plan. The artifact is the
	// canonical plan.Plan JSON persisted at planning time; a missing or
	// unparsable one degrades to "no plan attached" (nil) rather than erroring —
	// the change itself is still readable, and inventing an empty plan would be
	// claiming a plan shape the store never held.
	if req.GetIncludePlan() && run.PlanJSON != "" {
		var p plan.Plan
		if err := json.Unmarshal([]byte(run.PlanJSON), &p); err == nil {
			out.Plan = PlanToPB(run.ID, &p)
		} else {
			log.Warn("GetChange include_plan: stored plan unparsable; returning change without plan",
				"run_id", run.ID, "error", err)
		}
	}
	return out, nil
}

// --- ListChanges -----------------------------------------------------------

// listChangesScanCap bounds how many store rows one filtered ListChanges
// call may scan when client-side filtering is active.
const listChangesScanCap = 10000

// ListChanges lists changes matching the supplied filter. Pagination is
// offset-based using the page token; the page size defaults to 50 when
// not specified.
//
// The store can only filter by a single status. When the request carries
// multiple statuses or a label substring, filtering has to happen here,
// so we page through the store with increasing offsets until enough
// matching changes are collected or the source is exhausted — capped at
// listChangesScanCap rows for page collection. Counting is a separate concern:
// simple filters use native COUNT; complex filters count in batches with the
// same visibility predicates, because returning a plausible-looking page length
// as the total is worse than paying for an accurate count.
func (s *ChangeService) ListChanges(ctx context.Context, req *pb.ListChangesRequest) (*pb.ListChangesResponse, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	// Clamp like every other list path in this file: the size comes from the
	// caller and is fed straight into `make([]*pb.Change, 0, pageSize)` below,
	// so an unbounded value there is a host-controlled memory sink.
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}

	offset, err := parsePageToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}

	statuses := req.GetStatuses()
	labelContains := req.GetLabelContains()

	// The store filters natively only when at most one status and no
	// label filter is requested. With multiple statuses the store's
	// single-status filter would wrongly exclude matches, so it must be
	// left empty and matching done client-side via matchStatuses.
	storeStatus := ""
	switch {
	case len(statuses) == 1:
		storeStatus = statuses[0]
	case len(statuses) > 1:
		storeStatus = ""
	}
	clientFiltered := len(statuses) > 1 || labelContains != ""

	// Read visibility is an environment predicate and RunFilter can only carry
	// ONE IncidentID, so a caller with a restricted view has to take the scan
	// path. Everyone else — no policy, no matrix, or an unattributable caller
	// (see authz.AdmitsRead) — keeps the store-paged fast path unchanged.
	maySee := s.envVisibilityPredicate(ctx)
	if maySee != nil {
		clientFiltered = true
	}

	// TotalSize is the number of matching rows in the caller's visible result
	// set, never the length of the current page. Native COUNT covers the simple
	// path; complex filters use the same predicates in a batched count scan.
	totalSize, err := s.countChanges(ctx, statuses, labelContains, storeStatus, clientFiltered, maySee)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "count runs: %v", err)
	}

	var (
		changes   []*pb.Change
		nextToken string
	)

	if !clientFiltered {
		// Fast path: the store applies status (or none) plus offset/limit.
		runs, err := s.store.ListRuns(ctx, state.RunFilter{
			Status: storeStatus,
			Limit:  pageSize,
			Offset: offset,
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list runs: %v", err)
		}
		for _, run := range runs {
			changes = append(changes, runToPB(run))
		}
		if len(changes) == pageSize {
			nextToken = fmt.Sprintf("%d", offset+pageSize)
		}
		return &pb.ListChangesResponse{
			Changes:       changes,
			NextPageToken: nextToken,
			TotalSize:     totalSize,
		}, nil
	}

	// Filtered path: scan store pages with offset stepping until enough
	// matches accumulate or the source is exhausted. fetchOffset tracks
	// the STORE-level offset (which is what the page token encodes);
	// scanned counts rows examined against the safety cap.
	var (
		scanned     int
		fetchOffset = offset
		exhausted   bool
	)
	changes = make([]*pb.Change, 0, pageSize)
	for len(changes) < pageSize && !exhausted && scanned < listChangesScanCap {
		batch := pageSize - len(changes)
		if remaining := listChangesScanCap - scanned; batch > remaining {
			batch = remaining
		}
		runs, err := s.store.ListRuns(ctx, state.RunFilter{
			Status: storeStatus,
			Limit:  batch,
			Offset: fetchOffset,
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list runs: %v", err)
		}
		scanned += len(runs)
		fetchOffset += len(runs)
		if len(runs) < batch {
			exhausted = true
		}
		for _, run := range runs {
			c := runToPB(run)
			if !matchLabelContains(c, labelContains) {
				continue
			}
			if !matchStatuses(c, statuses) {
				continue
			}
			if maySee != nil && !maySee(run) {
				// Not a permission error — the row is simply not in this
				// caller's view. A list is the one read where refusing the
				// whole request would hide the rows it MAY show.
				continue
			}
			if len(changes) < pageSize {
				changes = append(changes, c)
			}
		}
	}

	// A full page that did not exhaust the source may have more; the next
	// request resumes at the store offset this scan consumed.
	if len(changes) == pageSize && !exhausted {
		nextToken = fmt.Sprintf("%d", fetchOffset)
	}
	return &pb.ListChangesResponse{
		Changes:       changes,
		NextPageToken: nextToken,
		TotalSize:     totalSize,
	}, nil
}

// countChanges counts the whole visible result set. Simple filters use the
// store's native COUNT when available. Complex filters cannot be reduced to a
// safe SQL count without duplicating label and visibility semantics, so they
// use bounded batches and exactly the same predicates as the listing path.
func (s *ChangeService) countChanges(ctx context.Context, statuses []string, labelContains, storeStatus string, clientFiltered bool, maySee func(*state.Run) bool) (int32, error) {
	if !clientFiltered {
		if counter, ok := s.store.(state.RunCounter); ok {
			count, err := counter.CountRuns(ctx, state.RunFilter{Status: storeStatus})
			if err != nil {
				return 0, err
			}
			return int32(count), nil
		}
	}

	const batchSize = 1000
	total := 0
	for offset := 0; ; {
		runs, err := s.store.ListRuns(ctx, state.RunFilter{
			Status: storeStatus,
			Limit:  batchSize,
			Offset: offset,
		})
		if err != nil {
			return 0, err
		}
		for _, run := range runs {
			candidate := runToPB(run)
			if !matchLabelContains(candidate, labelContains) || !matchStatuses(candidate, statuses) {
				continue
			}
			if maySee != nil && !maySee(run) {
				continue
			}
			total++
		}
		if len(runs) < batchSize {
			break
		}
		offset += len(runs)
	}
	return int32(total), nil
}

// matchLabelContains reports whether the change's label contains the
// supplied substring. An empty substring matches everything.
func matchLabelContains(c *pb.Change, substr string) bool {
	if substr == "" {
		return true
	}
	return strings.Contains(c.GetLabel(), substr)
}

// matchStatuses reports whether the change's status is in the supplied
// set. An empty set matches everything.
func matchStatuses(c *pb.Change, statuses []string) bool {
	if len(statuses) == 0 {
		return true
	}
	for _, st := range statuses {
		if c.GetStatus() == st {
			return true
		}
	}
	return false
}

// --- ArchiveChange ---------------------------------------------------------

// ArchiveChange marks a change as archived. When purgeArtifacts is
// true, the associated batches, steps and traces are also deleted.
func (s *ChangeService) ArchiveChange(ctx context.Context, req *pb.ArchiveRequest) (*pb.Change, error) {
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

	if run.Status == "archived" {
		return runToPB(run), nil
	}

	// Archiving is records management, not a lifecycle step: it hides a
	// finished change from the active lists and — with purge_artifacts — deletes
	// its evidence. The matrix has no `archive` verb, and the established home
	// for "management without a lifecycle verb" is `admin` (CreateGroup,
	// RegisterAgent, RemoveAgent). Gating it on `cancel` would hand everyone who
	// may stop a RUNNING change the right to purge a FINISHED one's evidence.
	if err := s.authorize(ctx, run, permission.ActionAdmin, "archive"); err != nil {
		return nil, err
	}

	// Archiving is for finished work. Running/paused changes still own
	// live execution state (an executor may be mid-step or waiting to
	// resume) and must be cancelled or completed first. Everything else —
	// completed|failed|cancelled|rejected|approved|pending|draft and
	// rolled_back — may be archived.
	switch run.Status {
	case "running", "paused":
		return nil, status.Errorf(codes.FailedPrecondition,
			"cannot archive change %q while %q; cancel it instead", req.GetChangeId(), run.Status)
	}

	oldStatus := run.Status
	now := time.Now().UTC()
	run.Status = "archived"
	run.UpdatedAt = now
	if err := s.store.UpdateRun(ctx, run); err != nil {
		return nil, status.Errorf(codes.Internal, "update run: %v", err)
	}

	if req.GetPurgeArtifacts() {
		// Delete associated batches and steps. Traces are deliberately
		// retained: the store enforces a WORM constraint on trace
		// records (immutable audit evidence), so purge covers runtime
		// artifacts only.
		batches, _ := s.store.ListBatches(ctx, state.BatchFilter{RunID: req.GetChangeId()})
		for _, b := range batches {
			steps, _ := s.store.ListSteps(ctx, state.StepFilter{RunID: req.GetChangeId(), BatchID: b.ID})
			for _, st := range steps {
				_ = s.store.DeleteStep(ctx, st.ID)
			}
			_ = s.store.DeleteBatch(ctx, b.ID)
		}
	}

	s.recordAudit(ctx, &state.Audit{
		ID:        newID("aud-"),
		RunID:     run.ID,
		Action:    state.AuditActionArchive,
		Actor:     actorFromCtx(ctx),
		Target:    run.ID,
		Result:    runstatus.StatusArchived,
		Timestamp: now,
	})

	s.publishEvent(&pb.ChangeEvent{
		ChangeId:  run.ID,
		EventType: "status_changed",
		OldStatus: oldStatus,
		NewStatus: "archived",
		Message:   "archived",
		Timestamp: now.Unix(),
	})

	return runToPB(run), nil
}

// --- GetLogs ---------------------------------------------------------------

// GetLogs returns log entries for a change. Logs are reconstructed from
// the step stdout/stderr fields (stdout maps to INFO, stderr to ERROR).
//
// All steps of the run are fetched before any limit is applied: the old
// code passed the caller's limit straight into ListSteps, silently
// dropping later steps even when earlier ones were filtered out by
// level/since — truncation must happen AFTER filtering to be correct.
func (s *ChangeService) GetLogs(ctx context.Context, req *pb.GetLogsRequest) (*pb.GetLogsResponse, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	// Validate the level filter up front. Only INFO/ERROR exist in this
	// projection of step output; anything else would silently match no
	// entries and look like an empty log.
	var levelFilter map[string]bool
	if levels := req.GetLevels(); len(levels) > 0 {
		levelFilter = make(map[string]bool, len(levels))
		for _, l := range levels {
			up := strings.ToUpper(l)
			if up != "INFO" && up != "ERROR" {
				return nil, status.Errorf(codes.InvalidArgument, "unsupported level %q (only INFO/ERROR exist)", l)
			}
			levelFilter[up] = true
		}
	}

	// Step output is change content: a caller who may not read the change may
	// not read its logs either.
	if err := s.authorizeReadOf(ctx, req.GetChangeId(), "logs"); err != nil {
		return nil, err
	}

	runID := req.GetChangeId()
	if req.GetRunId() != "" {
		runID = req.GetRunId()
		// The request names BOTH a change and a run, and the data is read by
		// whichever run id wins. Judging only the change would let a caller
		// entitled to read one change pull ANOTHER environment's step output
		// (stdout/stderr — command text and credential echoes) by swapping
		// the run id. Every id that reaches the store is judged.
		if err := s.authorizeReadOf(ctx, runID, "logs"); err != nil {
			return nil, err
		}
	}

	steps, err := s.store.ListSteps(ctx, state.StepFilter{RunID: runID})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list steps: %v", err)
	}

	since := req.GetSince()

	entries := make([]*pb.LogEntry, 0, len(steps)*2)
	for _, step := range steps {
		// Since filter: only emit steps that started at/after the given
		// Unix timestamp. Steps with a nil StartedAt have no known time
		// and are skipped whenever a lower bound is requested.
		if since > 0 && (step.StartedAt == nil || step.StartedAt.Unix() < since) {
			continue
		}
		if step.Stdout != "" && (levelFilter == nil || levelFilter["INFO"]) {
			entries = append(entries, &pb.LogEntry{
				RunId:     runID,
				Timestamp: formatTime(step.StartedAt),
				Level:     "INFO",
				Message:   step.Stdout,
				Source:    step.Host,
			})
		}
		if step.Stderr != "" && (levelFilter == nil || levelFilter["ERROR"]) {
			entries = append(entries, &pb.LogEntry{
				RunId:     runID,
				Timestamp: formatTime(step.StartedAt),
				Level:     "ERROR",
				Message:   step.Stderr,
				Source:    step.Host,
			})
		}
	}

	// Apply the limit last, after all filtering.
	truncated := false
	if req.GetLimit() > 0 && int32(len(entries)) > req.GetLimit() {
		entries = entries[:req.GetLimit()]
		truncated = true
	}

	return &pb.GetLogsResponse{Entries: entries, Truncated: truncated}, nil
}

// formatTime renders a *time.Time as an RFC3339 string, returning an
// empty string when the pointer is nil.
func formatTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// --- GetDiff ---------------------------------------------------------------

// GetDiff returns a diff of the changes made by a run. The current
// implementation returns a placeholder; a real diff requires snapshot
// comparison support from the rollback package.
func (s *ChangeService) GetDiff(ctx context.Context, req *pb.GetDiffRequest) (*pb.GetDiffResponse, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	runID := req.GetChangeId()
	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", runID)
	}
	if aerr := s.authorizeRead(ctx, run, "diff"); aerr != nil {
		return nil, aerr
	}
	if req.GetRunId() != "" {
		// The response echoes the requested run filter. The diff itself is
		// change-scoped, but echoing an id the caller may not read would
		// answer a question about another environment's run — even only
		// that it exists.
		if aerr := s.authorizeReadOf(ctx, req.GetRunId(), "diff"); aerr != nil {
			return nil, aerr
		}
	}

	format := req.GetFormat()
	if format == "" {
		format = "unified"
	}

	// Build a simple textual diff from the step records. Each step
	// contributes a header line and its stdout/stderr.
	steps, err := s.store.ListSteps(ctx, state.StepFilter{RunID: runID})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list steps: %v", err)
	}

	var sb strings.Builder
	for _, step := range steps {
		fmt.Fprintf(&sb, "--- %s @ %s\n", step.Host, step.StepName)
		fmt.Fprintf(&sb, "+++ %s @ %s (after)\n", step.Host, step.StepName)
		if step.Stdout != "" {
			sb.WriteString(step.Stdout)
			if !strings.HasSuffix(step.Stdout, "\n") {
				sb.WriteByte('\n')
			}
		}
		if step.Stderr != "" {
			sb.WriteString("--- stderr ---\n")
			sb.WriteString(step.Stderr)
			if !strings.HasSuffix(step.Stderr, "\n") {
				sb.WriteByte('\n')
			}
		}
	}

	return &pb.GetDiffResponse{
		ChangeId: runID,
		RunId:    req.GetRunId(),
		Diff:     sb.String(),
		Format:   format,
	}, nil
}

// --- GetTrace --------------------------------------------------------------

// GetTrace returns the audit trace entries for a change. When verify
// is true, the hash chain is verified and the result is included in
// the response.
func (s *ChangeService) GetTrace(ctx context.Context, req *pb.GetTraceRequest) (*pb.GetTraceResponse, error) {
	if s.store == nil {
		return nil, status.Error(codes.Internal, "store not configured")
	}

	runID := req.GetChangeId()
	if req.GetRunId() != "" {
		// Explicit run filter wins over the change-wide default.
		runID = req.GetRunId()
	}
	run, err := s.store.GetRun(ctx, req.GetChangeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "change %q not found", req.GetChangeId())
	}
	if aerr := s.authorizeRead(ctx, run, "trace"); aerr != nil {
		return nil, aerr
	}
	if req.GetRunId() != "" {
		// Trace rows are read by the run id that wins over the change-wide
		// default, so THAT id is judged too — same rule as GetLogs: judging
		// the change and then reading another environment's run would let a
		// caller entitled to one change walk another environment's audit
		// trail.
		if aerr := s.authorizeReadOf(ctx, req.GetRunId(), "trace"); aerr != nil {
			return nil, aerr
		}
	}

	traces, err := s.store.ListTraces(ctx, state.TraceFilter{RunID: runID})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list traces: %v", err)
	}

	entries := make([]*pb.TraceEntry, 0, len(traces))
	for _, t := range traces {
		// The shared mapping (trace_map.go): the inline copy this replaces
		// reported the ACTOR in the target-host column, so nothing in the
		// console could say which host a step ran on.
		entries = append(entries, traceEntryToPB(t))
	}
	resp := &pb.GetTraceResponse{
		RunId:   runID,
		Entries: entries,
	}

	if req.GetVerify() {
		valid, msg := verifyTraceChain(runID, traces)
		resp.HashChainValid = valid
		resp.VerificationMessage = msg
	}

	return resp, nil
}

// verifyTraceChain verifies a run's trace chain with the SAME verifier the
// /audit/verify endpoint uses (audit.VerifyTraces — the body of
// audit.ChainVerifier.Verify).
//
// Why this matters: the check that used to live here compared only the
// CONTINUITY of the chain (each record's PrevHash against the previous
// record's CurrHash). A chain whose CONTENT was rewritten — and whose hashes
// were left alone — passed it, while /audit/verify, which recomputes every
// digest, reported the same chain as tampered. One chain, two answers, and
// the console's "哈希链完整" was the optimistic one.
//
// The message is a contract, not prose: the console maps its stable prefix to
// a verdict (see web/src/views/ChangeDetailView.vue and docs/levee-api.md
// §13.2b):
//
//	"hash chain valid: ..."        — every record verified
//	"hash chain not sealed yet: ..." — the run has not settled; its tail rows
//	                                 carry no hash yet (NOT tampering)
//	"hash chain broken: ..."       — a record failed verification
//	"no traces to verify"          — nothing to check
//
// An unsealed tail is reported as a failure by the verifier (fail closed: a
// cleared hash must never read as "fine"), but it is named apart from
// tampering so an operator is not sent hunting for an attacker who does not
// exist.
func verifyTraceChain(runID string, traces []*state.Trace) (bool, string) {
	if len(traces) == 0 {
		return true, "no traces to verify"
	}
	result := audit.VerifyTraces(runID, traces)
	if result.Valid {
		msg := fmt.Sprintf("hash chain valid: %d records verified", result.Count)
		if result.LegacyCount > 0 {
			msg += fmt.Sprintf(" (%d under the legacy V1 encoding)", result.LegacyCount)
		}
		return true, msg
	}
	unsealed := 0
	for _, f := range result.Failures {
		if f.Type == audit.FailureEmptyHash {
			unsealed++
		}
	}
	if unsealed == len(result.Failures) {
		return false, fmt.Sprintf(
			"hash chain not sealed yet: %d of %d records carry no hash (the run has not settled)",
			unsealed, result.Count)
	}
	first := result.Failures[0]
	return false, fmt.Sprintf(
		"hash chain broken: %d of %d records failed verification (first: %s at %s)",
		len(result.Failures), result.Count, first.Type, first.TraceID)
}

// --- WatchChange (streaming) -----------------------------------------------

// WatchChange streams change events to the client. It subscribes to
// the per-change event bus and forwards events until the client
// disconnects, the context is cancelled, or the change reaches a
// terminal state.
//
// When IncludeCurrentState is true, the current state of the change is
// emitted as the first event.
func (s *ChangeService) WatchChange(req *pb.WatchChangeRequest, stream grpcpkg.ServerStreamingServer[pb.ChangeEvent]) error {
	if s.store == nil {
		return status.Error(codes.Internal, "store not configured")
	}

	ctx := stream.Context()
	changeID := req.GetChangeId()

	// Validate the change exists.
	run, err := s.store.GetRun(ctx, changeID)
	if err != nil {
		return status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return status.Errorf(codes.NotFound, "change %q not found", changeID)
	}
	if err := s.authorizeRead(ctx, run, "watch"); err != nil {
		return err
	}

	// Optionally emit the current state as the first event.
	if req.GetIncludeCurrentState() {
		if err := stream.Send(&pb.ChangeEvent{
			ChangeId:  changeID,
			EventType: "status_changed",
			NewStatus: run.Status,
			Message:   "current state",
			Timestamp: time.Now().Unix(),
		}); err != nil {
			return status.Errorf(codes.Internal, "send current state: %v", err)
		}
	}

	// Subscribe to the event bus.
	bus := s.getEventBus()
	ch := bus.subscribe(changeID)
	defer bus.unsubscribe(changeID, ch)

	// Build the event-type filter set.
	typeFilter := toSet(req.GetEventTypes())

	// Pump events to the stream until the context is cancelled or
	// the change reaches a terminal state.
	//
	// The set is runstatus.Terminal — the single source of truth. This used
	// to be a fifth hand-maintained copy of the vocabulary, which is how a
	// status could become terminal in the state machine while the watch
	// stream kept it open forever.
	terminalStates := map[string]bool{}
	for _, s := range runstatus.Terminal {
		terminalStates[s] = true
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			// Apply event-type filter.
			if len(typeFilter) > 0 && !typeFilter[ev.GetEventType()] {
				continue
			}
			if err := stream.Send(ev); err != nil {
				return status.Errorf(codes.Internal, "send event: %v", err)
			}
			// Stop when the change reaches a terminal state.
			if terminalStates[ev.GetNewStatus()] {
				return nil
			}
		}
	}
}

// --- StreamLogs (streaming) ------------------------------------------------

// StreamLogs streams log entries for a change. It first replays
// historical logs from the store, then (when follow is true) tails
// new logs by polling the store for new step records.
func (s *ChangeService) StreamLogs(req *pb.StreamLogsRequest, stream grpcpkg.ServerStreamingServer[pb.LogEntry]) error {
	if s.store == nil {
		return status.Error(codes.Internal, "store not configured")
	}

	ctx := stream.Context()
	runID := req.GetChangeId()
	if req.GetRunId() != "" {
		runID = req.GetRunId()
	}

	if err := s.authorizeReadOf(ctx, req.GetChangeId(), "stream logs"); err != nil {
		return err
	}
	if req.GetRunId() != "" {
		// The stream reads by the run id that wins over the change-wide
		// default; judging only the change would replay another
		// environment's step output to a caller entitled to one change.
		if err := s.authorizeReadOf(ctx, req.GetRunId(), "stream logs"); err != nil {
			return err
		}
	}

	// Replay historical logs. Alongside the per-step ID set we track the
	// newest replayed start timestamp as a watermark so the tail loop can
	// skip anything older than what has already been sent.
	var lastStepTs int64
	steps, err := s.store.ListSteps(ctx, state.StepFilter{RunID: runID})
	if err != nil {
		return status.Errorf(codes.Internal, "list steps: %v", err)
	}
	levelSet := toSet(req.GetLevels())
	seen := make(map[string]bool, len(steps))
	for _, step := range steps {
		seen[step.ID] = true
		if step.StartedAt != nil && step.StartedAt.Unix() > lastStepTs {
			lastStepTs = step.StartedAt.Unix()
		}
		if err := sendStepLogs(stream, runID, step, levelSet); err != nil {
			return err
		}
	}

	if !req.GetFollow() {
		return nil
	}

	// Tail new logs by polling INCREMENTALLY: every tick only steps that
	// are both unseen and at/after the watermark are emitted, instead of
	// rescanning the full history each time. We use a 1-second poll
	// interval; a production implementation would use a notification
	// channel from the executor, but polling is sufficient for the MVP
	// and avoids coupling the gRPC layer to the executor's internals.
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	const maxSeenEntries = 5000

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			steps, err := s.store.ListSteps(ctx, state.StepFilter{RunID: runID})
			if err != nil {
				log.Warn("stream logs: list steps failed", "run_id", runID, "error", err)
				continue
			}
			newest := lastStepTs
			for _, step := range steps {
				if seen[step.ID] {
					continue
				}
				seen[step.ID] = true
				// Older than the watermark: already covered by a previous
				// iteration (or evicted by pruning) — never re-emit.
				if step.StartedAt != nil && step.StartedAt.Unix() < lastStepTs {
					continue
				}
				if step.StartedAt != nil && step.StartedAt.Unix() > newest {
					newest = step.StartedAt.Unix()
				}
				if err := sendStepLogs(stream, runID, step, levelSet); err != nil {
					return err
				}
			}
			lastStepTs = newest

			// The seen set grows without bound on long-lived streams;
			// once past maxSeenEntries, rebuild it from the current
			// snapshot. Already-emitted steps stay suppressed because
			// they are all at or below the watermark.
			if len(seen) > maxSeenEntries {
				fresh := make(map[string]bool, len(steps))
				for _, step := range steps {
					fresh[step.ID] = true
				}
				seen = fresh
			}
		}
	}
}

// sendStepLogs emits the stdout/stderr of a step as LogEntry messages
// on the supplied stream. It applies the level filter and returns the
// first send error (which aborts the stream).
func sendStepLogs(stream grpcpkg.ServerStreamingServer[pb.LogEntry], runID string, step *state.Step, levelSet map[string]bool) error {
	emit := func(level, msg string) error {
		if len(levelSet) > 0 && !levelSet[level] {
			return nil
		}
		return stream.Send(&pb.LogEntry{
			RunId:     runID,
			Timestamp: formatTime(step.StartedAt),
			Level:     level,
			Message:   msg,
			Source:    step.Host,
		})
	}
	if step.Stdout != "" {
		if err := emit("INFO", step.Stdout); err != nil {
			return status.Errorf(codes.Internal, "send log: %v", err)
		}
	}
	if step.Stderr != "" {
		if err := emit("ERROR", step.Stderr); err != nil {
			return status.Errorf(codes.Internal, "send log: %v", err)
		}
	}
	return nil
}

// --- event bus -------------------------------------------------------------

// eventBus distributes change events to subscribers. It is a simple
// fan-out bus: each change ID has a set of subscriber channels; when
// an event is published, it is sent to every subscriber's channel
// (non-blocking; slow subscribers drop events).
type eventBus struct {
	mu   sync.Mutex
	subs map[string]map[chan *pb.ChangeEvent]struct{}
	// dropped counts events discarded because a subscriber channel was
	// full. Atomic: incremented on the publisher's goroutine.
	dropped int64
}

// newEventBus creates a ready-to-use eventBus.
