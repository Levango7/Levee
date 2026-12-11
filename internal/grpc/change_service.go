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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/authz"
	"github.com/nexus/levee/internal/calendar"
	"github.com/nexus/levee/internal/dbchange"
	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/engine"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/inventory"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/partition"
	"github.com/nexus/levee/internal/pause"
	"github.com/nexus/levee/internal/permission"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/recommend/feedback"
	"github.com/nexus/levee/internal/retrybudget"
	"github.com/nexus/levee/internal/risk"
	"github.com/nexus/levee/internal/rollback"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/sqlreview"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"

	grpcpkg "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ChangeService implements pb.ChangeServiceServer. It embeds
// UnimplementedChangeServiceServer for forward compatibility so that
// newly added RPCs default to Unimplemented rather than panicking.
type ChangeService struct {
	pb.UnimplementedChangeServiceServer

	store     state.Store
	engine    *EngineAdapter
	approval  *approval.Service
	pause     *pause.PauseManager
	templates *TemplateService

	// onApprovalCreate fires after kickoffApproval durably created a
	// pending approval record. Mirrors approval.Service's
	// DecisionObserver contract: observer errors are ignored so a
	// failing side channel (ChatOps / Jira mirrors) can never fail the
	// approval chain itself. Nil is a no-op.
	//
	// A SLICE, not a single slot: the slot used to be last-write-wins, and
	// serve gives it to the Jira mirror — wiring a second mirror (ChatOps
	// approval bridge) would have SILENTLY DISPLACED Jira. Wiring order is
	// construction-time (single-threaded), so the slice needs no lock.
	onApprovalCreate []func(a *approval.Approval)

	// feedback is the optional effect-learning loop. When set, every apply
	// verdict is recorded as a FixOutcome (see recordFixOutcome). Nil is a
	// no-op.
	feedback *feedback.FeedbackLearner

	// opsMesh is the optional OpsMesh platform client. When set, alert-driven
	// fix outcomes are reported back (see reportOpsMeshResult). Nil is a
	// no-op.
	opsMesh *opsmesh.OpsMeshClient

	// opsMeshResolutionOnce keeps the "platform has no /resolution endpoint"
	// notice to one line per process. The gap is a stable platform fact, not a
	// per-run event: repeating it on every alert-driven run would bury real
	// report failures under noise and read as if each run had failed.
	opsMeshResolutionOnce sync.Once

	// authz decides change-scoped governance actions against the deployment's
	// permission matrix and role tree. Nil means the deployment declared no
	// policy: admission then rests on authentication alone, which the serving
	// process announces at startup rather than deciding silently per request.
	authz *authz.Authorizer

	// bulkAuth authorises the fleet-wide pause-all / resume-all actions,
	// using the SAME checker the CLI honours (pause.PermissionChecker,
	// keyed on the acting actor with the pause:all / resume:all
	// permissions). Nil means "no grant list configured", which is
	// deliberately NOT a denial — see WithBulkPauseAuthorizer.
	bulkAuth pause.PermissionChecker

	// eventBus distributes change events to WatchChange subscribers.
	// It is lazily initialised on first subscription.
	eventMu  sync.Mutex
	eventBus *eventBus

	// approvalExpiry maps an approval tier to the timeout stamped on the
	// kickoff approval record (standard / high / emergency → the deployed
	// approval timeouts). Nil keeps the historical hardcoded 24h, which is
	// what deployments without the resolver get: a wrong-but-known value
	// rather than a silent no-timeout. serve always installs the resolver
	// from config.Approval, making the three documented timeouts real.
	approvalExpiry func(level string) time.Time

	// partition optionally refuses new apply and new approval while the
	// control-plane database is unreachable. Nil means no such policy is
	// configured, which is the state of a deployment that never wired one
	// (every non-cluster deployment, and every test) — those behave exactly
	// as before rather than gaining a refusal they did not ask for.
	//
	// Why apply and approve and nothing else: those are the two entries that
	// can put a change on a path to execution. Plan generation already reads
	// the database and fails on its own when the database is gone; read paths
	// are answered from the database too, so a partitioned serve degrades
	// them honestly without a policy. The policy exists for the writes,
	// because a write that proceeds without a reachable control plane is the
	// unfenced execution the whole design refuses.
	partition *partition.Checker
}

// NewChangeService constructs a ChangeService backed by the given
// store. The engine, approval and pause dependencies are optional; when
// nil, the corresponding RPCs return codes.Unimplemented or fall back
// to a store-only code path. This keeps the service usable in
// reduced-functionality deployments.
func NewChangeService(
	store state.Store,
	engine *EngineAdapter,
	appr *approval.Service,
	pauseMgr *pause.PauseManager,
) *ChangeService {
	return &ChangeService{
		store:    store,
		engine:   engine,
		approval: appr,
		pause:    pauseMgr,
	}
}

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

// --- helpers ---------------------------------------------------------------

// newID generates a random hex ID with the supplied prefix, e.g.
// "run-" → "run-a1b2c3...". It panics only when crypto/rand fails,
// which indicates a broken system RNG; the recovery interceptor
// converts such panics into codes.Internal.
//
// SA-012 exemption (review decision): the panic-then-recover posture is a
// deliberate per-service strategy — every call site sits behind the
// recovery interceptor, which turns RNG failure into a clean codes.Internal
// instead of a timestamp fallback. This site is intentionally NOT converted
// to the (string, error) hard-fail convention in this round.
func newID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// This should never happen on a healthy system. We panic
		// rather than silently return a duplicate/empty ID; the
		// recovery interceptor will convert this into a clean
		// codes.Internal gRPC error.
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return prefix + hex.EncodeToString(b)
}

// recordAudit persists an audit entry and seals the audit hash chain over it
// (audit.Record), downgrading failures to a logged warning instead of silently
// discarding them. Audit writes are deliberately non-fatal for the RPC that
// triggered them (the primary state change has already been committed to the
// store), but the old `_ = s.store.CreateAudit(...)` pattern made the loss
// invisible.
//
// The parameter is named entry rather than audit so it does not shadow the
// internal/audit package this function now calls into.
func (s *ChangeService) recordAudit(ctx context.Context, entry *state.Audit) {
	if err := audit.Record(ctx, s.store, entry); err != nil {
		log.Warn("audit write failed",
			"run_id", entry.RunID,
			"action", entry.Action,
			"audit_id", entry.ID,
			"error", err)
	}
}

// runToPB converts a state.Run to a pb.Change. The two types have
// overlapping but not identical fields; this helper centralises the
// mapping so every RPC that returns a Change uses the same conversion.
func runToPB(r *state.Run) *pb.Change {
	if r == nil {
		return nil
	}
	params := make(map[string]string)
	if r.Params != "" {
		// Best-effort decode; on error we leave params empty rather
		// than failing the whole RPC, since params are informational.
		_ = json.Unmarshal([]byte(r.Params), &params)
	}
	return &pb.Change{
		Id: r.ID,
		// Label: the author's own name when they gave one (schema v11), and
		// otherwise the DERIVED name — WorkflowName's contract is the workflow
		// SOURCE (for a template-instantiated run that is the rendered document),
		// and mapping it straight onto the label put a YAML blob where the board
		// prints a change's name. The derived half is a stand-in, not an authored
		// value: '' means "not stated", and nothing stores it as if authored.
		Label:  labelOf(r),
		Status: r.Status,
		// Priority comes from its own column since schema v9. A pre-v9 row whose
		// value could not be attributed (the shared spelling "high") reads as no
		// priority at all, which is honest: inventing one would report a state the
		// engine never recorded.
		Priority:     r.Priority,
		WorkflowFile: r.WorkflowName,
		TemplateName: r.TemplateName,
		Params:       params,
		CreatedAt:    r.CreatedAt.Unix(),
		UpdatedAt:    r.UpdatedAt.Unix(),
		CreatedBy:    r.Creator,
		Team:         r.Team,
		Environment:  r.IncidentID, // reuse field as environment marker
	}
}

// labelOf is the one place that decides what a change is CALLED.
//
// Stored label first, derived workflow name second: before schema v11 the
// stored value did not exist and every read derived it, which was the right
// behaviour then. A row written since carries the author's words, and
// returning the derived name for it would discard them.
func labelOf(r *state.Run) string {
	if strings.TrimSpace(r.Label) != "" {
		return r.Label
	}
	return dsl.DisplayName(r.WorkflowName)
}

// pbToRunParams serialises a pb params map to the JSON string expected
// by state.Run.Params.
func pbToRunParams(params map[string]string) string {
	if len(params) == 0 {
		return "{}"
	}
	b, err := json.Marshal(params)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// actorFromCtx extracts the actor identity from the context. The value is
// populated by the logging interceptors from the "x-actor" gRPC metadata
// key (and by the REST gateway's middleware from the X-Acting-As header).
//
// SECURITY: LEVEE authenticates requests with a shared bearer token, so
// an actor name is an ASSERTION by the client, not a proof of identity —
// any token holder may claim any actor string (sanitized). It is suitable
// for audit-trail attribution and UX only, never for authorization
// decisions. Falls back to "grpc-user" when unset.
func actorFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(actorKey{}).(string); ok && v != "" {
		return v
	}
	return "grpc-user"
}

// envOf returns the environment a change belongs to. The column is
// IncidentID — CreateChange stores the requested environment there, and the
// approval/risk layers already read it as the environment marker.
func envOf(run *state.Run) string {
	if run == nil {
		return ""
	}
	return run.IncidentID
}

// authorize answers whether the caller may perform a governance action on this
// change. A nil authorizer short-circuits: no policy configured, nothing to
// decide. Every refusal names the scope it judged, because "permission denied"
// without the team/env/action triple is the kind of message operators cannot
// act on — and `levee authz explain` takes exactly those three.
func (s *ChangeService) authorize(ctx context.Context, run *state.Run, action, rpc string) error {
	return authorizeResource(ctx, s.authz, envOf(run), action, rpc)
}

// authorizeRead is the read-gate half of authorize. Writes require a subject the
// policy can judge; reads deliberately admit an unattributable caller (see
// authz.AdmitsRead for why), so this can only refuse a caller the registry DOES
// know and whose team is not granted `view` on this environment.
//
// The refusal names subject/env and points at `authz explain`, because a
// dashboard that shows fewer changes than expected is otherwise indistinguishable
// from a store that has fewer changes.
func (s *ChangeService) authorizeRead(ctx context.Context, run *state.Run, rpc string) error {
	return authorizeResourceRead(ctx, s.authz, envOf(run), rpc)
}

// authorizeReadOf resolves the change first, because the environment a read is
// judged against lives on the run. A missing run is not a policy question: the
// caller learns "not found" from the handler that loads it, so this returns nil
// and lets that handler produce the accurate answer.
func (s *ChangeService) authorizeReadOf(ctx context.Context, changeID, rpc string) error {
	if s.authz == nil || changeID == "" {
		return nil
	}
	run, err := s.store.GetRun(ctx, changeID)
	if err != nil || run == nil {
		return nil
	}
	return s.authorizeRead(ctx, run, rpc)
}

// envVisibilityPredicate returns nil when this caller may see every
// environment, or a predicate over runs naming the ones they may. It is the list
// counterpart of authorizeRead: a list must narrow to what the caller may see
// instead of refusing outright, because refusing would hide the changes they ARE
// allowed to see and turn a permissions question into an empty dashboard.
func (s *ChangeService) envVisibilityPredicate(ctx context.Context) func(*state.Run) bool {
	byEnv := resourceVisibility(ctx, s.authz)
	if byEnv == nil {
		return nil
	}
	return func(run *state.Run) bool { return byEnv(envOf(run)) }
}

// ContextWithActor returns a context carrying the actor name used for
// audit attribution by service-layer calls. It exists for in-process
// callers (the CLI's local mode calls services directly, bypassing the
// gRPC/REST interceptors that normally set the actor). Being in-process,
// the caller IS the trust boundary, so the name also becomes the verified
// subject for governance decisions — see subject.go. Remote callers get
// their subject from the auth layer and cannot reach this function.
func ContextWithActor(ctx context.Context, actor string) context.Context {
	return ContextWithSubject(ctx, actor)
}

// actorKey is the context key type for the actor identity.
type actorKey struct{}

// --- CreateChange ----------------------------------------------------------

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

// runParam reads one string parameter from the run's params JSON. Missing
// key, malformed JSON and non-string values all yield "" — callers treat
// empty as absent.
func runParam(run *state.Run, key string) string {
	if run == nil || run.Params == "" {
		return ""
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(run.Params), &params); err != nil {
		return ""
	}
	v, _ := params[key].(string)
	return v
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
		if rerr := s.opsMesh.ReportResolution(ctx, alertID, resolution); rerr != nil {
			log.Warn("opsmesh: report v1 resolution failed", "run_id", run.ID, "alert_id", alertID, "resolution_id", resolution.ResolutionID, "error", rerr)
		}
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
