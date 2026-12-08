// AuditService implementation for the LEVEE gRPC API.
//
// AuditService exposes the tamper-evident audit subsystem: querying audit
// log entries and trace records, verifying hash-chain integrity, and
// producing per-run execution reports. All data is read from state.Store;
// hash-chain verification delegates to audit.ChainVerifier.
package grpc

import (
	"context"
	"errors"
	"fmt"

	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/authz"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/state"
)

// AuditService implements pb.AuditServiceServer. It reads audit data from
// state.Store and verifies hash chains via audit.ChainVerifier.
type AuditService struct {
	pb.UnimplementedAuditServiceServer

	store state.Store
	authz *authz.Authorizer // optional; nil means no policy configured
}

// WithAuthorizer installs the policy authorizer. Every row in this service is
// about a run, so the scope is that run's environment: an unfiltered request
// narrows to the runs the caller may see, and a request that names a run they
// may not is refused rather than quietly skipped.
func (s *AuditService) WithAuthorizer(a *authz.Authorizer) *AuditService {
	s.authz = a
	return s
}

// NewAuditService returns an AuditService backed by the given store. The
// store must be non-nil.
func NewAuditService(store state.Store) *AuditService {
	return &AuditService{store: store}
}

// auditStorePageSize is the number of audit rows fetched per store round
// trip while walking results for one GetAuditLog response.
const auditStorePageSize = 1000

const maxAuditIDLength = 128

// validateAuditID accepts the portable ID envelope rather than requiring the
// current run-<16 hex> generator shape: persisted audit rows can carry other
// prefixed IDs. It rejects path, SQL, control-character and oversized input.
func validateAuditID(field, id string) error {
	if id == "" || len(id) > maxAuditIDLength {
		return status.Errorf(codes.InvalidArgument, "invalid %s", field)
	}
	isAlphaNum := func(b byte) bool {
		return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
	}
	if !isAlphaNum(id[0]) {
		return status.Errorf(codes.InvalidArgument, "invalid %s", field)
	}
	for i := 1; i < len(id); i++ {
		if b := id[i]; !isAlphaNum(b) && b != '-' && b != '_' && b != '.' {
			return status.Errorf(codes.InvalidArgument, "invalid %s", field)
		}
	}
	return nil
}

// verifyRunPageSize is the page size used when VerifyHashChain walks all
// runs in the store (offset stepping until a short page).
const verifyRunPageSize = 1000

// auditRunScopes resolves the environment of the run an audit row belongs to,
// caching per request: this service walks rows in pages and many rows share a
// run, so the naive version would re-read the same run hundreds of times.
//
// `known` is false when the run could not be read at all. A caller under
// visibility filtering then loses the row rather than keeping it: an audit
// trail is the artifact that has to stay conservative about what it implies,
// and "default environment" is a guess about a run this service could not see.
type auditRunScopes struct {
	store state.Store
	cache map[string]auditRunScope
}

type auditRunScope struct {
	env   string
	known bool
}

func newAuditRunScopes(store state.Store) *auditRunScopes {
	return &auditRunScopes{store: store, cache: map[string]auditRunScope{}}
}

func (r *auditRunScopes) lookup(ctx context.Context, runID string) auditRunScope {
	if runID == "" {
		return auditRunScope{}
	}
	if s, ok := r.cache[runID]; ok {
		return s
	}
	run, err := r.store.GetRun(ctx, runID)
	s := auditRunScope{}
	if err == nil && run != nil {
		s.env, s.known = envOf(run), true
	}
	r.cache[runID] = s
	return s
}

// authorizeRequestedRun refuses a request that names runs outside the caller's
// view, as opposed to a request that asks for everything and gets the visible
// subset. Naming a run is an assertion of interest in it, so the answer is
// either the data or a refusal — never an empty page that looks like "nothing
// happened in that change".
func (s *AuditService) authorizeRequestedRun(ctx context.Context, runIDs []string, rpc string) error {
	if s.authz == nil || resourceVisibility(ctx, s.authz) == nil {
		return nil
	}
	scopes := newAuditRunScopes(s.store)
	for _, id := range runIDs {
		if id == "" {
			continue
		}
		if err := authorizeResourceRead(ctx, s.authz, scopes.lookup(ctx, id).env, rpc); err != nil {
			return err
		}
	}
	return nil
}

// GetAuditLog returns audit log entries matching the given filters, with
// pagination. Entries are sourced from state.Store.ListAudits and converted
// to pb.TraceEntry messages.
//
// Pagination semantics: the page token encodes how many FILTERED rows have
// already been returned. Each request re-walks the store from the start in
// auditStorePageSize-row fetches, skipping the first `skip` matching rows
// and collecting the next pageSize of them, while counting the global
// filtered total along the way. This keeps TotalSize stable across pages
// and never loses or duplicates a row at filter boundaries; the O(store)
// walk per request is an accepted MVP trade-off (audit volumes are small,
// and the alternative — offset tokens into a filtered stream — cannot be
// expressed by the store's row-offset pagination).
func (s *AuditService) GetAuditLog(ctx context.Context, req *pb.GetAuditLogRequest) (*pb.GetAuditLogResponse, error) {
	if req == nil {
		req = &pb.GetAuditLogRequest{}
	}
	if req.ChangeId != "" {
		if err := validateAuditID("change_id", req.ChangeId); err != nil {
			return nil, err
		}
	}
	if req.RunId != "" {
		if err := validateAuditID("run_id", req.RunId); err != nil {
			return nil, err
		}
	}
	if s.store == nil {
		return nil, status.Error(codes.FailedPrecondition, "store not configured")
	}

	pageSize := int(req.PageSize)
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}
	skip, err := parsePageToken(req.PageToken)
	if err != nil {
		return nil, err
	}

	named := make([]string, 0, 2)
	if req.RunId != "" {
		named = append(named, req.RunId)
	}
	if req.ChangeId != "" {
		named = append(named, req.ChangeId)
	}
	if err := s.authorizeRequestedRun(ctx, named, "GetAuditLog"); err != nil {
		return nil, err
	}
	visible := resourceVisibility(ctx, s.authz)
	scopes := newAuditRunScopes(s.store)

	entries := make([]*pb.TraceEntry, 0, pageSize)
	total := 0 // global count of filtered rows

	storeOffset := 0
	for {
		audits, ferr := s.store.ListAudits(ctx, state.AuditFilter{
			RunID:  req.RunId,
			Action: req.Action,
			Actor:  req.Actor,
			Limit:  auditStorePageSize,
			Offset: storeOffset,
		})
		if ferr != nil {
			return nil, status.Errorf(codes.Internal, "list audits: %v", ferr)
		}

		for _, a := range audits {
			if req.ChangeId != "" && a.RunID != req.ChangeId {
				continue
			}
			if visible != nil {
				scope := scopes.lookup(ctx, a.RunID)
				if !scope.known || !visible(scope.env) {
					continue
				}
			}
			ts := a.Timestamp.Unix()
			if req.Since > 0 && ts < req.Since {
				continue
			}
			if req.Until > 0 && ts > req.Until {
				continue
			}
			total++
			switch {
			case total <= skip:
				// Returned by an earlier page.
			case len(entries) < pageSize:
				entries = append(entries, auditToTraceEntry(a))
			}
		}

		if len(audits) < auditStorePageSize {
			break // store exhausted — global count is now exact
		}
		storeOffset += len(audits)
	}

	hasMore := total > skip+len(entries)
	nextToken := ""
	if hasMore {
		nextToken = fmt.Sprintf("%d", skip+len(entries))
	}

	return &pb.GetAuditLogResponse{
		Entries: entries,
		// TotalSize is the GLOBAL filtered count, stable across pages so
		// UI pagers can render a trustworthy total.
		TotalSize:     int32(total),
		NextPageToken: nextToken,
	}, nil
}

// ListAuditTraces returns trace records matching the given filters, with
// pagination. When RunIds is non-empty, traces for all matching runs are
// returned; otherwise ChangeId is used as a run-id filter.
func (s *AuditService) ListAuditTraces(ctx context.Context, req *pb.ListAuditTracesRequest) (*pb.ListAuditTracesResponse, error) {
	if req == nil {
		req = &pb.ListAuditTracesRequest{}
	}
	if req.ChangeId != "" {
		if err := validateAuditID("change_id", req.ChangeId); err != nil {
			return nil, err
		}
	}
	for _, id := range req.RunIds {
		if err := validateAuditID("run_ids", id); err != nil {
			return nil, err
		}
	}
	if s.store == nil {
		return nil, status.Error(codes.FailedPrecondition, "store not configured")
	}

	runIDs := req.RunIds
	if len(runIDs) == 0 && req.ChangeId != "" {
		runIDs = []string{req.ChangeId}
	}
	if err := s.authorizeRequestedRun(ctx, runIDs, "ListAuditTraces"); err != nil {
		return nil, err
	}
	visible := resourceVisibility(ctx, s.authz)
	scopes := newAuditRunScopes(s.store)

	// Pagination is decided here rather than after materialising one page,
	// because the walk below has to visit every matching row anyway to report an
	// exact total_size.
	pageSize := int(req.PageSize)
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}
	offset, err := parsePageToken(req.PageToken)
	if err != nil {
		return nil, err
	}

	entries := make([]*pb.TraceEntry, 0, pageSize)
	total := 0 // global count of filtered rows

	// Walk every matching row a store page at a time. This handler used to read
	// only the first maxPageSize rows and then page over that slice, so rows
	// past the cap were unreachable on the wire: `levee audit list <run>` showed
	// fewer rows than the same command against the local store, which reads
	// unbounded. GetAuditLog above already walks this way.
	named := runIDs
	if len(named) == 0 {
		named = []string{""} // one pass over the whole table
	}
	for _, rid := range named {
		storeOffset := 0
		for {
			traces, terr := s.store.ListTraces(ctx, state.TraceFilter{
				RunID:  rid,
				Limit:  auditStorePageSize,
				Offset: storeOffset,
			})
			if terr != nil {
				return nil, status.Errorf(codes.Internal, "list traces for run %q: %v", rid, terr)
			}

			for _, t := range traces {
				if visible != nil {
					scope := scopes.lookup(ctx, t.RunID)
					if !scope.known || !visible(scope.env) {
						continue
					}
				}
				ts := t.Timestamp.Unix()
				if req.Since > 0 && ts < req.Since {
					continue
				}
				if req.Until > 0 && ts > req.Until {
					continue
				}
				total++
				switch {
				case total <= offset:
					// Returned by an earlier page.
				case len(entries) < pageSize:
					entries = append(entries, traceToPB(t))
				}
			}

			if len(traces) < auditStorePageSize {
				break // store exhausted for this run — the count is now exact
			}
			storeOffset += len(traces)
		}
	}

	consumed := offset + len(entries)
	if consumed > total {
		consumed = total
	}

	return &pb.ListAuditTracesResponse{
		Entries:       entries,
		TotalSize:     int32(total),
		NextPageToken: buildPageToken(consumed, total),
	}, nil
}

// GetAuditTrace returns one trace row by its own id — the wire behind
// `levee audit show <trace-id>`. ListAuditTraces filters by run, so a caller
// holding only a trace id would otherwise have to walk every run to reach a row
// it already named.
//
// Existence is answered before visibility, the order GetRunReport uses: a row
// that is not there says so, and a row that IS there but belongs to a run
// outside the caller's view is refused rather than reported absent — otherwise
// "not found" would be a probe for which trace ids exist.
func (s *AuditService) GetAuditTrace(ctx context.Context, req *pb.GetAuditTraceRequest) (*pb.TraceEntry, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "nil request")
	}
	if req.TraceId == "" {
		return nil, status.Error(codes.InvalidArgument, "trace_id is required")
	}
	if s.store == nil {
		return nil, status.Error(codes.FailedPrecondition, "store not configured")
	}

	t, err := s.store.GetTrace(ctx, req.TraceId)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get trace: %v", err)
	}
	if t == nil {
		return nil, status.Errorf(codes.NotFound, "trace %q not found", req.TraceId)
	}

	// Scope is the row's run, because every row in this service is about a run
	// (see WithAuthorizer). trace.run_id is NOT NULL with a FOREIGN KEY … ON
	// DELETE CASCADE on both dialects, so the run is there whenever the row is;
	// a store error reading it is an error rather than a guess at the
	// environment, which is what an unreadable scope would amount to.
	run, err := s.store.GetRun(ctx, t.RunID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run for trace %q: %v", req.TraceId, err)
	}
	if err := authorizeResourceRead(ctx, s.authz, envOf(run), "GetAuditTrace"); err != nil {
		return nil, err
	}

	return traceToPB(t), nil
}

// VerifyHashChain verifies the integrity of the hash chain for the given run
// (or all runs when RunId is empty). It delegates to audit.ChainVerifier.
func (s *AuditService) VerifyHashChain(ctx context.Context, req *pb.VerifyHashChainRequest) (*pb.VerifyHashChainResponse, error) {
	if req == nil {
		req = &pb.VerifyHashChainRequest{}
	}
	if req.ChangeId != "" {
		if err := validateAuditID("change_id", req.ChangeId); err != nil {
			return nil, err
		}
	}
	if req.RunId != "" {
		if err := validateAuditID("run_id", req.RunId); err != nil {
			return nil, err
		}
	}
	if s.store == nil {
		return nil, status.Error(codes.FailedPrecondition, "store not configured")
	}

	verifier, err := audit.NewChainVerifier(s.store)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "create verifier: %v", err)
	}

	// Determine the set of run IDs to verify.
	runIDs := []string{}
	if req.RunId != "" {
		runIDs = append(runIDs, req.RunId)
	} else if req.ChangeId != "" {
		runIDs = append(runIDs, req.ChangeId)
	}
	if len(runIDs) > 0 {
		// Verifying a named chain is a read about that change.
		if err := s.authorizeRequestedRun(ctx, runIDs, "VerifyHashChain"); err != nil {
			return nil, err
		}
	} else {
		// Verifying everything verifies the runs this caller may see. A dev
		// team's integrity check is not entitled to learn which prod runs exist
		// — the response lists run IDs and per-row breakage.
		visible := resourceVisibility(ctx, s.authz)
		// Verify all runs, paging through the store with offset stepping
		// until a page comes back short (RunFilter supports Offset,
		// unlike AuditFilter). The previous single maxPageSize fetch
		// silently skipped runs beyond the first 1000 rows.
		for offset := 0; ; offset += verifyRunPageSize {
			runs, err := s.store.ListRuns(ctx, state.RunFilter{Limit: verifyRunPageSize, Offset: offset})
			if err != nil {
				return nil, status.Errorf(codes.Internal, "list runs: %v", err)
			}
			for _, r := range runs {
				if visible != nil && !visible(envOf(r)) {
					continue
				}
				runIDs = append(runIDs, r.ID)
			}
			if len(runs) < verifyRunPageSize {
				break
			}
		}
	}

	resp := &pb.VerifyHashChainResponse{
		Valid:           true,
		Runs:            make([]*pb.RunVerification, 0, len(runIDs)),
		EntriesVerified: 0,
	}

	for _, rid := range runIDs {
		result, err := verifier.Verify(ctx, rid)
		if err != nil {
			if errors.Is(err, audit.ErrNoTraces) || errors.Is(err, audit.ErrEmptyRunID) {
				// Skip runs with no traces.
				continue
			}
			return nil, status.Errorf(codes.Internal, "verify run %q: %v", rid, err)
		}

		rv := &pb.RunVerification{
			RunId:           rid,
			Valid:           result.Valid,
			EntriesVerified: int64(result.Count),
			Failures:        make([]*pb.AuditChainFailure, 0, len(result.Failures)),
		}
		if !result.Valid && len(result.Failures) > 0 {
			f := result.Failures[0]
			rv.BrokenEntryId = f.TraceID
			rv.BrokenReason = f.Type.String()
			resp.Valid = false
			if resp.BrokenEntryId == "" {
				resp.BrokenEntryId = f.TraceID
				resp.BrokenReason = f.Type.String()
			}
		}
		// Every tampered record, not just the first: the CLI prints the whole
		// list locally, and `--json` distinguishes rows by index/hashes.
		for _, f := range result.Failures {
			rv.Failures = append(rv.Failures, &pb.AuditChainFailure{
				TraceId:      f.TraceID,
				Index:        int32(f.Index),
				Expected:     f.Expected,
				Actual:       f.Actual,
				PrevExpected: f.PrevExpected,
				PrevActual:   f.PrevActual,
				Type:         int32(f.Type),
			})
		}
		resp.Runs = append(resp.Runs, rv)
		resp.EntriesVerified += rv.EntriesVerified
	}

	return resp, nil
}

// GetRunReport produces a summary report for a single run: status, timing,
// per-host results and optionally embedded logs.
func (s *AuditService) GetRunReport(ctx context.Context, req *pb.GetRunReportRequest) (*pb.RunReport, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "nil request")
	}
	if req.ChangeId == "" && req.RunId == "" {
		return nil, status.Error(codes.InvalidArgument, "change_id or run_id is required")
	}
	if req.ChangeId != "" {
		if err := validateAuditID("change_id", req.ChangeId); err != nil {
			return nil, err
		}
	}
	if req.RunId != "" {
		if err := validateAuditID("run_id", req.RunId); err != nil {
			return nil, err
		}
	}
	if s.store == nil {
		return nil, status.Error(codes.FailedPrecondition, "store not configured")
	}

	// Resolve the run. When ChangeId is given, treat it as the run ID.
	runID := req.RunId
	if runID == "" {
		runID = req.ChangeId
	}
	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get run: %v", err)
	}
	if run == nil {
		return nil, status.Errorf(codes.NotFound, "run %q not found", runID)
	}
	if err := authorizeResourceRead(ctx, s.authz, envOf(run), "GetRunReport"); err != nil {
		return nil, err
	}

	report := &pb.RunReport{
		ChangeId:   req.ChangeId,
		RunId:      run.ID,
		Status:     run.Status,
		StartedAt:  run.CreatedAt.Unix(),
		FinishedAt: run.UpdatedAt.Unix(),
	}
	if !run.UpdatedAt.IsZero() {
		report.DurationMs = run.UpdatedAt.Sub(run.CreatedAt).Milliseconds()
	}

	// Aggregate per-host results from steps.
	batches, err := s.store.ListBatches(ctx, state.BatchFilter{RunID: run.ID, Limit: maxPageSize})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list batches: %v", err)
	}

	hostResults := make([]*pb.HostResult, 0)
	var totalHosts, successHosts, failedHosts, skippedHosts int32

	for batchIdx, batch := range batches {
		steps, err := s.store.ListSteps(ctx, state.StepFilter{RunID: run.ID, BatchID: batch.ID, Limit: maxPageSize})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list steps for batch %q: %v", batch.ID, err)
		}
		for _, step := range steps {
			hr := &pb.HostResult{
				Host:       step.Host,
				Status:     step.Status,
				DurationMs: int64(step.DurationMs),
				BatchIndex: int32(batchIdx),
			}
			if step.Status == "failed" && step.Stderr != "" {
				hr.Error = step.Stderr
			}
			hostResults = append(hostResults, hr)
			totalHosts++
			switch step.Status {
			case "success", "succeeded":
				successHosts++
			case "failed":
				failedHosts++
			case "skipped":
				skippedHosts++
			}
		}
	}

	report.HostResults = hostResults
	report.TotalHosts = totalHosts
	report.SuccessHosts = successHosts
	report.FailedHosts = failedHosts
	report.SkippedHosts = skippedHosts

	// Optionally embed logs (trace entries).
	if req.IncludeLogs {
		traces, err := s.store.ListTraces(ctx, state.TraceFilter{RunID: run.ID, Limit: maxPageSize})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list traces: %v", err)
		}
		logs := make([]*pb.LogEntry, 0, len(traces))
		for _, t := range traces {
			logs = append(logs, &pb.LogEntry{
				RunId:     run.ID,
				Timestamp: t.Timestamp.UTC().Format(time.RFC3339),
				Level:     "INFO",
				Message:   t.Event,
				Source:    t.Actor,
			})
		}
		report.Logs = logs
	}

	return report, nil
}

// --- conversion helpers ------------------------------------------------------

// auditToTraceEntry converts a state.Audit to a pb.TraceEntry.
// auditToTraceEntry adapts an action-level audit row into a TraceEntry.
//
// Actor and the chain pair are carried across, not dropped: the audit view
// renders an actor column and the prev/curr chain links for every row, and a
// row that arrives without them shows an empty column and a broken link — the
// panel looks broken rather than the data. They are on state.Audit (the row IS
// a link in the global chain), so nothing needs inventing.
//
// Deliberately NOT carried: input / output / detail. Those live on state.Trace,
// not on state.Audit — an action row has no payload to show. The view renders
// them behind v-if, so an audit row simply has no evidence fragment; fabricating
// one would be worse. The trace path (ListAuditTraces -> traceToPB) does carry
// them, which is why the timeline view shows evidence and the log view does not.
func auditToTraceEntry(a *state.Audit) *pb.TraceEntry {
	if a == nil {
		return nil
	}
	return &pb.TraceEntry{
		Id:         a.ID,
		RunId:      a.RunID,
		Action:     a.Action,
		Actor:      a.Actor,
		TargetHost: a.Target,
		PrevHash:   a.PrevHash,
		CurrHash:   a.CurrHash,
		Timestamp:  a.Timestamp.Unix(),
		// Filled for the same reason the trace mapper fills it: the field means
		// "this row's sub-second remainder", and a row that silently reported
		// zero would be a lie on this path only.
		TimestampNanos: int32(a.Timestamp.Nanosecond()),
	}
}

// traceToPB converts a state.Trace to a pb.TraceEntry, through the shared
// mapping (trace_map.go) — the copy that lived here dropped the target, the
// actor and the whole Detail payload, which is why the audit view's evidence
// fragments were empty for trace rows.
func traceToPB(t *state.Trace) *pb.TraceEntry {
	return traceEntryToPB(t)
}
