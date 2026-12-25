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
	"fmt"
	"sync"
	"time"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/authz"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/partition"
	"github.com/nexus/levee/internal/pause"
	"github.com/nexus/levee/internal/recommend/feedback"
	"github.com/nexus/levee/internal/state"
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

	// asyncApply tracks background executions started by StartChange. The RPC
	// returns as soon as the run is claimed, so graceful shutdown must wait for
	// these goroutines to settle instead of exiting with an accepted run stuck
	// in `running` (single-node SQLite has no takeover loop to converge it).
	asyncApply sync.WaitGroup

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

func ContextWithActor(ctx context.Context, actor string) context.Context {
	return ContextWithSubject(ctx, actor)
}

// actorKey is the context key type for the actor identity.
type actorKey struct{}

// --- CreateChange ----------------------------------------------------------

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
