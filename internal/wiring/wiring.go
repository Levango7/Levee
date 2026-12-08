// Package wiring assembles LEVEE's execution engine: it binds the
// plan/batch/lock/verify/rollback subsystems behind the gRPC EngineAdapter
// seam so production deployments (serve, CLI local mode) can execute real
// changes instead of tracking status only.
//
// Design (docs/design-engine-wiring.md):
//
//   - Plans are generated from the run's workflow source (the rendered YAML
//     stored in run.WorkflowName by InstantiateTemplate, or a workflow file
//     path set by CreateChange) and persisted as the canonical plan_json
//     artifact — Apply then executes exactly what was approved.
//   - Every execution builds a fresh per-run set of subsystem instances
//     (lock manager, gate manager, rollback manager, batch controller):
//     ClosureRunner is single-flight and must not be shared across runs.
//   - Step dispatch resolves each target through the inventory store,
//     expands its credential reference through an optional resolver and
//     dials a channel from an injectable registry (channel.DefaultRegistry
//     in production; a loopback registry in tests).
package wiring

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	"github.com/nexus/levee/internal/calendar"
	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/engine"
	"github.com/nexus/levee/internal/notify"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/verify"

	// Register the built-in transports on channel.DefaultRegistry().
	_ "github.com/nexus/levee/internal/channel/local"
	_ "github.com/nexus/levee/internal/channel/ssh"
	_ "github.com/nexus/levee/internal/channel/winrm"
)

// CredentialResolver expands a target's stored credential reference (the
// credential name kept in state.Target.CredentialRef) into transport
// credentials. Backed by the encrypted credential store; nil disables
// resolution and channels are then dialled unauthenticated.
type CredentialResolver interface {
	ResolveTargetCredential(ctx context.Context, ref string) (*channel.CredentialRef, error)
}

// ExecutionLease is the fencing handle an executor holds for the
// duration of one run. It is the cluster-mode counterpart of "the
// process is still executing this run": the lease is renewed
// independently of step progress, and a failover takeover that observes
// it expired settles the run and invalidates every subsequent write by
// the old owner.
type ExecutionLease interface {
	// Owns re-validates AND renews the lease. Call it before every
	// structural write (step dispatch, evidence persistence); it returns
	// engine.ErrFencedOut (or an error wrapping it) once ownership is
	// lost — the caller must stop immediately without rolling back.
	Owns(ctx context.Context) error
	// Heartbeat extends the lease from the background renewal loop.
	Heartbeat(ctx context.Context) error
	// End releases the lease when the execution settles normally; a
	// no-op when ownership was already lost (zombie End is harmless).
	End(ctx context.Context) error
}

// ExecutionGuard issues execution leases. A nil guard (the default, and
// every single-node deployment) means fencing is disabled: executions
// proceed unregistered, exactly as before the cluster-failover work. A
// non-nil guard makes unleased execution IMPOSSIBLE — Begin failure
// refuses the run outright (a cluster-mode run without a lease would be
// an invisible takeover candidate).
type ExecutionGuard interface {
	// Begin claims the execution lease for runID; a non-nil error
	// (wrapping engine.ErrFencedOut when another live owner holds the
	// run) means the execution must not start.
	Begin(ctx context.Context, runID string) (ExecutionLease, error)
}

// Default tuning constants for the assembled engine.
const (
	// DefaultLockTTL bounds a held target lock; the per-run runner renews
	// nothing, so it must comfortably exceed a normal apply.
	DefaultLockTTL = 5 * time.Minute
	// DefaultMaxParallelRuns caps concurrently executing runs inside one
	// process; additional applies fast-fail rather than queue.
	DefaultMaxParallelRuns = 4
	// DefaultRollbackConcurrency bounds per-target rollback parallelism.
	DefaultRollbackConcurrency = 2
	// DefaultExecLeaseTTL is the execution-lease TTL used when a guard
	// is attached without an explicit TTL. Mirrors
	// cluster.DefaultExecLeaseTTL; the constant lives here too so the
	// single-node package does not import cluster just for a default.
	DefaultExecLeaseTTL = 30 * time.Second
)

// Engine is the assembled execution engine. It holds only shared,
// goroutine-safe dependencies (store, resolver, registry); per-run
// subsystems are built fresh for every apply. Construct with NewEngine.
type Engine struct {
	store    state.Store
	resolver CredentialResolver
	registry *channel.ChannelRegistry

	lockTTL             time.Duration
	maxParallelRuns     int
	rollbackConcurrency int
	gatePrometheusURL   string

	// gateApprover is the transport behind workflow `human` gates. Nil (the
	// default) means no human-approval transport is wired, and then a plan
	// declaring a human check is REFUSED at GeneratePlan rather than failing
	// when the first gate phase materialises it — which for a post-apply or
	// post-batch declaration is after the batches already modified targets.
	// See WithGateApprover and engine.PlanGateBlockers.
	gateApprover verify.HumanApprover

	// gatePluginResolver resolves declared plugin-check names against the
	// plugin registry. Nil (the default) means no plugin gates can execute,
	// and then a plan declaring one is REFUSED at plan time — the same
	// fail-closed shape as slo/human above. Serve installs it from the
	// registry; `levee converse` and CLI-local runs leave it unwired and
	// their plans are refused if they declare plugin checks.
	gatePluginResolver verify.PluginResolver
	// snapshotDir roots the pre-apply snapshot store. Empty (the default)
	// disables snapshot capture/restore: workflows declaring
	// strategy "snapshot" run with capture skipped (the pre-wiring
	// behaviour) rather than failing — an operator opting in later only
	// needs the flag, not a workflow rewrite.
	snapshotDir string

	// notifier is the transport rollback grade actions deliver through
	// (notify / escalate / audit callbacks). Nil (the default) means grades
	// are still classified and logged, just not delivered: a deployment
	// without a message bus must not fail a rollback over a missing
	// notification channel, and the alternative — pretending it was
	// delivered — would be worse than saying so in a log line.
	notifier *notify.NotificationManager

	// gateObserver reacts to per-gate verdicts outside the audit trail — the
	// chatops bridge today (see chatopsbridge.OnGateVerdict). Nil (the default)
	// means verdicts are recorded and acted on exactly as before, just not
	// announced: a deployment without a configured chat bot must not lose a
	// verdict over a missing channel. Installed via WithGateObserver.
	gateObserver engine.GateObserver

	// postVerifyTimeout bounds one post-rollback verification. Zero means
	// rollback.DefaultVerifyTimeout. See WithPostVerifyTimeout.
	postVerifyTimeout time.Duration

	// guard issues execution leases in cluster mode; nil = fencing
	// disabled (single-node). execLeaseTTL is the lease lifetime the
	// guard issues/renews with; heartbeats run at TTL/3.
	guard        ExecutionGuard
	execLeaseTTL time.Duration
	execNodeID   string

	// calendar is the organisation change calendar consulted before a plan
	// artifact exists and again before the first mutation. Nil (the default)
	// leaves the freeze gate inert and says so on every plan — see
	// WithChangeCalendar.
	calendar *calendar.CalendarService

	// pluginActionPolicy is the deployment's plugin action classification:
	// destructive declarations, reversible declarations, and installed module
	// names. The zero value (the default) leaves the built-in vocabulary as
	// the whole list. See WithPluginActionPolicy.
	pluginActionPolicy dsl.PluginActionPolicy

	// executor tuning knobs (executor.*): the deployment-level
	// new-connection limiter (global / per-channel / per-target
	// tiers) and the in-batch concurrency default + ceiling for
	// batches whose plan declares no max_concurrency. Nil limiter
	// / zero values preserve the pre-wiring behaviour. See
	// WithExecutorTuning.
	execLimiter             *channel.Limiter
	batchDefaultConcurrency int
	batchMaxConcurrency     int

	// executor timeout knobs (executor.connect_timeout /
	// executor.exec_timeout). Zero (the default) leaves the
	// dial and module-execution contexts unbounded by the
	// engine, matching the pre-wiring behaviour. See
	// WithExecutorTimeouts.
	execConnectTimeout time.Duration
	execExecTimeout    time.Duration

	// sem is the process-wide parallel-run semaphore (capacity =
	// maxParallelRuns). Acquire is non-blocking: beyond the cap a run
	// fast-fails instead of queueing. Initialised in NewEngine after
	// options so WithMaxParallelRuns is honoured.
	sem chan struct{}
}

// Option customises an Engine (see With* helpers).
type Option func(*Engine)

// WithChangeCalendar attaches the organisation change calendar so freeze
// periods refuse changes and overlapping windows get reported (see
// calendar_gate.go). Nil clears it, which makes the gate inert; `serve` and the
// local plan path both install a service built over the same database handle
// that holds the run records, because a freeze read from a different database
// than the one `levee calendar freeze` wrote to enforces nothing.
func WithChangeCalendar(svc *calendar.CalendarService) Option {
	return func(e *Engine) { e.calendar = svc }
}

// WithCredentialResolver attaches the credential resolver used to expand
// target credential references before dialling. Nil is valid (and the
// default): channels are then dialled unauthenticated.
func WithCredentialResolver(r CredentialResolver) Option {
	return func(e *Engine) { e.resolver = r }
}

// WithPluginActionPolicy installs the deployment's plugin action
// classification on the plan-time irreversibility gate
// (plan.NewGeneratorWithPluginPolicy). The caller builds it from the plugin
// registry at startup — never by executing a plugin, and identically on the
// CLI and serve plan paths, so the verdict and the plan hash that carries it
// do not depend on where the plan was produced. The zero policy (the default)
// leaves the built-in vocabulary (dsl.DefaultIrreversibleActions) as the whole
// list.
func WithPluginActionPolicy(policy dsl.PluginActionPolicy) Option {
	return func(e *Engine) { e.pluginActionPolicy = policy }
}

// WithInherentIrreversible is the destructive-only shorthand for
// WithPluginActionPolicy: it installs the deployment's plugin-declared
// inherently-irreversible "<module>.<action>" pairs. Callers that only know
// destructive declarations keep working; callers that have the installed
// plugins' reversible declarations or module names should use
// WithPluginActionPolicy so unclassified actions are judged fail-closed
// exactly as they are at compile time.
func WithInherentIrreversible(pairs []string) Option {
	return WithPluginActionPolicy(dsl.NewPluginActionPolicy(pairs, nil, nil))
}

// WithChannelRegistry overrides the channel registry (default:
// channel.DefaultRegistry(), which carries the ssh and winrm factories).
// Tests inject a loopback registry here.
func WithChannelRegistry(r *channel.ChannelRegistry) Option {
	return func(e *Engine) { e.registry = r }
}

// WithLockTTL overrides the per-run target-lock TTL.
func WithLockTTL(d time.Duration) Option {
	return func(e *Engine) { e.lockTTL = d }
}

// WithExecutorTuning wires the deployment's executor.* tuning
// knobs into batch execution: a three-tier new-connection limiter
// (global / per-channel / per-target) and the in-batch concurrency
// default + ceiling. The limiter and the two concurrency values are
// applied by the run path when it constructs the batch controller.
// A nil limiter (or zero concurrency values) leaves that tier
// disabled, matching the pre-wiring behaviour.
func WithExecutorTuning(limiter *channel.Limiter, defaultConcurrency, maxConcurrency int) Option {
	return func(e *Engine) {
		e.execLimiter = limiter
		e.batchDefaultConcurrency = defaultConcurrency
		e.batchMaxConcurrency = maxConcurrency
	}
}

// WithExecutorTimeouts wires the deployment's executor timeout
// knobs: execConnectTimeout bounds one channel dial (applied in
// runExec.channelFor) and execExecTimeout bounds one module
// execution (applied in runExec before executor.Execute).
// A zero duration leaves that context unbounded by the engine,
// matching the pre-wiring behaviour.
func WithExecutorTimeouts(connectTimeout, execTimeout time.Duration) Option {
	return func(e *Engine) {
		e.execConnectTimeout = connectTimeout
		e.execExecTimeout = execTimeout
	}
}

// WithMaxParallelRuns overrides the concurrent-run cap (fast-fail beyond
// the cap). Must be > 0.
func WithMaxParallelRuns(n int) Option {
	return func(e *Engine) { e.maxParallelRuns = n }
}

// WithGatePrometheusURL supplies the Prometheus HTTP base URL used by
// declared slo verification gates. Empty (the default) keeps the existing
// fail-closed semantics: an slo gate without a Prometheus runtime fails
// materialisation instead of silently passing — and now refuses the plan
// before any target is touched. See gateRuntime.
func WithGatePrometheusURL(url string) Option {
	return func(e *Engine) { e.gatePrometheusURL = url }
}

// WithGateApprover wires the transport behind workflow `human` gates. It is
// deliberately not installed by any serve path today: no approver transport
// (chat ops round-trip, ticket-system callback, terminal prompt) has been
// built, and the roadmap carries that as an open product decision rather than
// a hidden nil. Installing one here is all a deployment needs — the plan-time
// refusal and the phase-time materialisation both read gateRuntime, so there
// is no second switch to remember to flip.
func WithGateApprover(a verify.HumanApprover) Option {
	return func(e *Engine) { e.gateApprover = a }
}

// WithGatePluginResolver wires the plugin resolver behind workflow `plugin`
// gates: map a declared plugin name to its executable spec (binary path +
// stored config) via the deployment's plugin registry. Serve installs it from
// the registry; without a resolver a plan declaring plugin checks is refused
// at plan time naming the missing wiring.
func WithGatePluginResolver(r verify.PluginResolver) Option {
	return func(e *Engine) { e.gatePluginResolver = r }
}

// gateRuntime is the ONE view of what this process can execute for declared
// gates. Both the plan-time refusal (engine.PlanGateBlockers) and the phase-time
// registration (engine.WithGateRuntime) read it, so a deployment can never be
// told a plan is fine and then fail on the same declaration.
func (e *Engine) gateRuntime() engine.GateRuntime {
	return engine.GateRuntime{
		PrometheusURL: e.gatePrometheusURL,
		Approver:      e.gateApprover,
		Plugins:       e.gatePluginResolver,
	}
}

// WithSnapshotDir roots the pre-apply snapshot store (design §4.4.4.2).
// Empty (the default) keeps snapshot capture disabled — the pre-wiring
// no-op behaviour. The directory is created lazily on first capture.
func WithSnapshotDir(dir string) Option {
	return func(e *Engine) { e.snapshotDir = dir }
}

// WithNotificationManager attaches the transport that rollback grade actions
// deliver through. Nil (the default) means grades are classified and logged
// but not delivered — see newRunNotifySink for why that is a safe default
// rather than a silent gap.
func WithNotificationManager(m *notify.NotificationManager) Option {
	return func(e *Engine) { e.notifier = m }
}

// WithGateObserver attaches the reaction sink for verification-gate verdicts.
// The engine mints its own ephemeral run id, so the change identity — the one
// every reader asks by — is added per run here rather than by the caller
// (changeBoundGateObserver). Nil (the default) announces nothing, which is why
// installing it is gated on notify.chatops.enabled at the serve path instead
// of on a guess about which room a verdict belongs to.
func WithGateObserver(obs engine.GateObserver) Option {
	return func(e *Engine) { e.gateObserver = obs }
}

// WithPostVerifyTimeout bounds one post-rollback verification
// (rollback.WithVerifyTimeout). Non-positive values select
// rollback.DefaultVerifyTimeout.
//
// It exists because the verification deliberately runs DETACHED from the
// caller's cancellation: without a bound that would be an unbounded fan-out
// of gate commands at production targets. The default (2 min) suits most
// deployments, but a target with slow health endpoints or a phase with many
// gates needs to raise it — and a deployment that would rather fail fast can
// lower it. Leaving it unset keeps the default.
func WithPostVerifyTimeout(d time.Duration) Option {
	return func(e *Engine) { e.postVerifyTimeout = d }
}

// WithExecutionGuard attaches the cluster-mode execution lease guard
// (fencing). Once attached, every execution must claim a lease before it
// dispatches a single step; Begin failure refuses the run outright.
// The node ID identifies this executor in the run_execution rows.
//
// The guard is automatically wrapped by SentinelAdapter: lease-loss
// errors from ANY guard implementation surface with engine.ErrFencedOut
// in their chain, because the closure's skip-rollback branch matches
// that sentinel. Forgetting the adapter at a composition root would
// silently degrade fencing into plain step failures (with rollback!) —
// the worst possible failure mode — so the wiring layer refuses to
// depend on the caller remembering it.
func WithExecutionGuard(guard ExecutionGuard, nodeID string) Option {
	return func(e *Engine) {
		e.guard = SentinelAdapter(guard)
		e.execNodeID = nodeID
	}
}

// WithExecLeaseTTL overrides the execution-lease TTL (default 30s).
// Renewal runs at TTL/3; the TTL bounds post-crash detection latency,
// NOT execution duration — slow steps are covered by renewals.
func WithExecLeaseTTL(d time.Duration) Option {
	return func(e *Engine) { e.execLeaseTTL = d }
}

// SentinelAdapter wraps a cluster-layer ExecutionGuard so every lease
// error it produces carries the ENGINE fencing sentinel
// (engine.ErrFencedOut) in its chain. The closure's skip-rollback
// branch matches that sentinel, so the wiring layer must guarantee it
// appears regardless of which guard implementation sits underneath —
// the cluster package defines its own cluster.ErrFencedOut for its SQL
// layer and the engine package its engine.ErrFencedOut for closure
// semantics; this adapter is the only place the two vocabularies meet.
func SentinelAdapter(guard ExecutionGuard) ExecutionGuard {
	if guard == nil {
		return nil
	}
	return sentinelGuard{guard}
}

type sentinelGuard struct{ inner ExecutionGuard }

func (g sentinelGuard) Begin(ctx context.Context, runID string) (ExecutionLease, error) {
	lease, err := g.inner.Begin(ctx, runID)
	if err != nil {
		return nil, wrapFence(err)
	}
	if lease == nil {
		return nil, nil
	}
	return sentinelLease{lease}, nil
}

type sentinelLease struct{ inner ExecutionLease }

func (l sentinelLease) Owns(ctx context.Context) error {
	if err := l.inner.Owns(ctx); err != nil {
		return wrapFence(err)
	}
	return nil
}

func (l sentinelLease) Heartbeat(ctx context.Context) error { return l.inner.Heartbeat(ctx) }

func (l sentinelLease) End(ctx context.Context) error { return l.inner.End(ctx) }

// wrapFence attaches engine.ErrFencedOut to err when it smells like a
// lease loss. The wiring layer cannot import the cluster package (it
// sits BELOW the composition root), so the cluster guard's own
// ErrFencedOut sentinel is matched by its stable message fragment
// "fenced out" — every cluster guard error path embeds it. Non-fencing
// errors (infrastructure failures) pass through untouched: they are not
// ownership verdicts and must not masquerade as one.
func wrapFence(err error) error {
	if err == nil {
		return nil
	}
	if stderrors.Is(err, engine.ErrFencedOut) {
		return err
	}
	if strings.Contains(err.Error(), "fenced out") {
		return fmt.Errorf("%w: %v", engine.ErrFencedOut, err)
	}
	return err
}

// NewEngine returns an Engine with the given store and options applied.
// The store must be non-nil.
func NewEngine(store state.Store, opts ...Option) *Engine {
	e := &Engine{
		store:               store,
		registry:            channel.DefaultRegistry(),
		lockTTL:             DefaultLockTTL,
		maxParallelRuns:     DefaultMaxParallelRuns,
		rollbackConcurrency: DefaultRollbackConcurrency,
		execLeaseTTL:        DefaultExecLeaseTTL,
	}
	for _, opt := range opts {
		opt(e)
	}
	if e.maxParallelRuns < 1 {
		e.maxParallelRuns = DefaultMaxParallelRuns
	}
	if e.execLeaseTTL <= 0 {
		e.execLeaseTTL = DefaultExecLeaseTTL
	}
	e.sem = make(chan struct{}, e.maxParallelRuns)
	return e
}
