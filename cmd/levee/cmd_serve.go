// cmd_serve.go implements the `levee serve` sub-command, which runs the
// LEVEE gRPC server in the current process. It is the deployment entry point
// for the cluster形态: a long-lived daemon that exposes all five protobuf
// services (Change, Template, Target, Audit, System) over a single gRPC
// listener.
//
// Usage:
//
//	levee serve [--addr :9090] [--tls-cert cert.pem --tls-key key.pem] [--token <bearer>]
//	           [--cluster --pg-dsn <postgres-dsn> --node-id <id> --node-addr <addr>]
//
// The server reuses the in-process service implementations from internal/grpc,
// backed by the same SQLite store the CLI uses in local mode. This keeps the
// daemon and the CLI a single binary: `levee serve` is just `levee` with the
// gRPC listener attached.
//
// In cluster mode (--cluster --pg-dsn ...) the store is backed by PostgreSQL
// (state.PGStore) and a ClusterManager coordinates node membership, heartbeats
// and distributed locks across the cluster. Without --cluster the server
// stays in single-node SQLite mode (the original behaviour).
//
// Shutdown is graceful: on SIGINT / SIGTERM the server waits for in-flight
// RPCs to complete (up to a 30s deadline) before stopping, so that long-running
// ApplyChange calls are not cancelled mid-flight.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/auth"
	sshchannel "github.com/nexus/levee/internal/channel/ssh"
	winrmchannel "github.com/nexus/levee/internal/channel/winrm"
	"github.com/nexus/levee/internal/cluster"
	"github.com/nexus/levee/internal/config"
	"github.com/nexus/levee/internal/dispatch"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/metrics"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/takeover"
	"github.com/nexus/levee/internal/tenant"
	"github.com/nexus/levee/internal/wiring"

	"github.com/spf13/cobra"
)

// serveOptAddr / serveOptTLSCert / serveOptTLSKey hold the values of the
// `levee serve` flags. They are package-level so tests can reset them.
var (
	serveOptAddr    string
	serveOptTLSCert string
	serveOptTLSKey  string
	serveOptToken   string
	// serveOptTLSReloadInterval polls --tls-cert/--tls-key and swaps the served
	// identity without closing listeners. <=0 disables the loop (restart-only).
	serveOptTLSReloadInterval time.Duration
	// serveOptHTTPClientCA enables HTTPS on the REST gateway with optional
	// verified client certificates. Empty keeps the gateway plaintext.
	serveOptHTTPClientCA string
	// serveOptHTTPClientTrustDomain is the SPIFFE trust domain a certificate
	// claim must name. Required whenever --http-client-ca is set.
	serveOptHTTPClientTrustDomain string
	// serveOptHTTPAddr is the REST gateway listen address, separate from
	// the gRPC --addr so both listeners can run side by side.
	serveOptHTTPAddr string
	// serveOptInsecure is the explicit opt-out for the startup safety
	// checks: empty --token and wildcard CORS. Development convenience
	// only; production deployments must not set it.
	serveOptInsecure bool
	// serveOptCORSOrigins lists allowed CORS origins for the REST gateway.
	// Empty means no cross-origin access unless --insecure is set.
	serveOptCORSOrigins []string
	// serveOptRateLimit / serveOptRateBurst configure the global
	// token bucket shared by the REST gateway and the native gRPC
	// port. A negative --rate-limit disables limiting.
	serveOptRateLimit float64
	serveOptRateBurst int

	// Cluster-mode flags. When serveOptCluster is false the server runs in
	// single-node SQLite mode (the default). When true the server requires a
	// PostgreSQL DSN and joins the cluster as the node identified by
	// serveOptNodeID at serveOptNodeAddr.
	serveOptCluster  bool
	serveOptPGDSN    string
	serveOptNodeID   string
	serveOptNodeAddr string
	serveOptNodeRole string
	// serveOptNodeCapabilities is what this node declares it can execute
	// (module names: shell, file, pkg...). It lands in cluster_nodes.capabilities
	// and is what `?capability=` on /system/cluster-status filters on. Declaring
	// nothing is the default, and dispatch does not route module names either way.
	serveOptNodeCapabilities []string
	// serveOptNodeRegions names the data centres whose targets this node can
	// reach. It is stored as reserved `region=` tokens inside the same
	// capabilities column, and — unlike module names — dispatch DOES honour it:
	// a run whose targets are labelled with a region is only assigned to a node
	// that declares every region in that run. See internal/dispatch/placement.go.
	serveOptNodeRegions []string
	// serveOptClusterTakeoverInterval is the failover-takeover sweep
	// period (cluster mode). <= 0 disables the LOOP only — execution
	// fencing (leases) stays active whenever the engine is enabled.
	serveOptClusterTakeoverInterval time.Duration
	// serveOptClusterExecLeaseTTL bounds an execution lease. Renewals run
	// at TTL/3; the TTL bounds post-crash detection latency, not
	// execution duration.
	serveOptClusterExecLeaseTTL time.Duration
	// serveOptClusterDispatchInterval is the cross-node dispatch sweep period
	// (cluster mode). <= 0 disables the dispatch loop; takeover and fencing
	// are unaffected.
	serveOptClusterDispatchInterval time.Duration
	// serveOptResolutionOutboxInterval is the ChangeResolution outbox replay
	// sweep period (LEV-RES-P0-01). <= 0 disables the replay loop;
	// undelivered rows stay pending and are delivered on a later boot with
	// it enabled.
	serveOptResolutionOutboxInterval time.Duration
	// serveOptClusterDispatchWorkerCapacity bounds how many runs a single
	// worker executes concurrently before the dispatcher treats it saturated.
	serveOptClusterDispatchWorkerCapacity int
	// serveOptClusterDispatchClaimTimeout bounds how long a pending
	// assignment may sit unclaimed before the leader reclaims it (re-points
	// it at a live worker with a bumped epoch, fencing the stale owner out).
	serveOptClusterDispatchClaimTimeout time.Duration

	// serveOptAuthTokens holds repeatable --auth-token name=secret pairs that
	// map each named bearer token to the subject it authenticates as.
	serveOptAuthTokens []string
	// serveOptMetricsPublic opts out of authenticating the /metrics route.
	serveOptMetricsPublic bool
	// serveOptEngineEnabled wires the execution engine (plan generation +
	// apply execution) into the ChangeService. Off by default: a deployment
	// stays status-only unless the operator explicitly opts in.
	serveOptEngineEnabled bool
	// serveOptEngineMaxParallel caps concurrently executing runs inside
	// this process; applies beyond the cap fast-fail.
	serveOptEngineMaxParallel int
	// serveOptEngineGatePrometheus is the Prometheus HTTP base URL consumed
	// by declared slo verification gates (empty = slo gates fail closed).
	serveOptEngineGatePrometheus string
	// serveOptEngineSnapshotDir roots the pre-apply snapshot store for
	// strategy-"snapshot" rollback. Empty keeps capture disabled; plans
	// declaring snapshot strategy are then rejected before apply.
	serveOptEngineSnapshotDir string
)

// serveGracefulShutdownTimeout is the deadline the server waits for in-flight
// RPCs to drain before forcing a hard stop.
const serveGracefulShutdownTimeout = 30 * time.Second

func init() {
	RegisterCommand(newServeCmd())
}

// newServeCmd builds the `levee serve` sub-command.
func newServeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the LEVEE gRPC server",
		Long: "Run the LEVEE gRPC server in the current process. Exposes all " +
			"five services (Change, Template, Target, Audit, System) over a " +
			"single gRPC listener. Use --tls-cert / --tls-key to enable TLS; " +
			"omit them for plaintext (development or sidecar TLS). Use " +
			"--token to require Bearer authentication.\n\n" +
			"Pass --cluster --pg-dsn <dsn> to enable cluster mode: the store " +
			"moves to PostgreSQL and a ClusterManager coordinates node " +
			"membership, heartbeats and distributed locks. Without --cluster " +
			"the server runs single-node against the database the configuration " +
			"names (database.driver = sqlite or postgres).\n\n" +
			"For a freeze period written with `levee calendar freeze` to be " +
			"visible to this process, the two must name the same database: give " +
			"the CLI the same configs file, or set database.driver = postgres " +
			"and database.dsn equal to the --pg-dsn below.",
		Args: cobra.NoArgs,
		RunE: runServe,
	}
	cmd.Flags().StringVar(&serveOptAddr, "addr", grpc.DefaultListenAddr, "Listen address")
	cmd.Flags().StringVar(&serveOptHTTPAddr, "http-addr", ":8080", "REST gateway listen address")
	cmd.Flags().StringVar(&serveOptTLSCert, "tls-cert", "", "TLS certificate path (optional)")
	cmd.Flags().StringVar(&serveOptTLSKey, "tls-key", "", "TLS key path (optional)")
	cmd.Flags().DurationVar(&serveOptTLSReloadInterval, "tls-reload-interval", 0, "Poll interval for reloading --tls-cert/--tls-key without closing listeners; <=0 disables (restart-only rotation)")
	cmd.Flags().StringVar(&serveOptHTTPClientCA, "http-client-ca", "", "CA bundle for REST gateway client certificates (optional; enables HTTPS on --http-addr using --tls-cert/--tls-key and verifies client certs when presented; a bearer token is still required for non-intake APIs unless --insecure)")
	cmd.Flags().StringVar(&serveOptHTTPClientTrustDomain, "http-client-trust-domain", "levee", "SPIFFE trust domain required in a client certificate URI SAN (used with --http-client-ca)")
	cmd.Flags().StringVar(&serveOptToken, "token", "", "Bearer token required from clients (empty = no auth)")
	cmd.Flags().BoolVar(&serveOptInsecure, "insecure", false, "Allow running without --token and with wildcard CORS (development only)")
	cmd.Flags().StringSliceVar(&serveOptCORSOrigins, "cors-origin", nil, "Allowed CORS origins for the REST gateway (repeatable)")
	cmd.Flags().Float64Var(&serveOptRateLimit, "rate-limit", grpc.DefaultRatePerSec, "Global rate limit (req/s) for the REST gateway and the native gRPC port (token bucket); negative disables")
	cmd.Flags().IntVar(&serveOptRateBurst, "rate-burst", grpc.DefaultRateBurst, "Token bucket burst size (REST gateway and native gRPC port)")
	cmd.Flags().BoolVar(&serveOptCluster, "cluster", false, "Enable cluster mode (PostgreSQL store + cluster coordination)")
	cmd.Flags().StringVar(&serveOptPGDSN, "pg-dsn", "", "PostgreSQL DSN (required with --cluster; must equal database.dsn when that is set; refused without --cluster)")
	cmd.Flags().StringVar(&serveOptNodeID, "node-id", "", "Cluster node ID (required with --cluster)")
	cmd.Flags().StringVar(&serveOptNodeAddr, "node-addr", "", "Cluster node address (required with --cluster)")
	cmd.Flags().StringVar(&serveOptNodeRole, "node-role", "worker", "Cluster node role: master|worker")
	cmd.Flags().StringSliceVar(&serveOptNodeCapabilities, "node-capabilities", nil,
		"Module names this node declares it can execute (comma-separated or repeatable, e.g. shell,pkg); "+
			"stored in cluster_nodes.capabilities and filterable via GET /system/cluster-status?capability=<name>. "+
			"Module names do not route work; use --node-regions for placement")
	cmd.Flags().StringSliceVar(&serveOptNodeRegions, "node-regions", nil,
		"Data centres whose targets this node can reach (comma-separated, e.g. dc-north,dc-south); "+
			"stored as reserved region= tokens in cluster_nodes.capabilities. A run whose targets carry a "+
			"region label is only dispatched to a node declaring every region in that run — one run executes "+
			"on one node, so a run spanning two data centres needs a node declaring both")
	cmd.Flags().DurationVar(&serveOptClusterTakeoverInterval, "cluster-takeover-interval", takeover.DefaultInterval, "Failover takeover sweep period; <=0 disables the takeover loop (fencing stays active) (cluster mode)")
	cmd.Flags().DurationVar(&serveOptClusterExecLeaseTTL, "cluster-exec-lease-ttl", cluster.DefaultExecLeaseTTL, "Execution-lease TTL: bounds post-crash takeover detection latency; renewals run at TTL/3 (cluster mode)")
	cmd.Flags().DurationVar(&serveOptClusterDispatchInterval, "cluster-dispatch-interval", dispatch.DefaultInterval, "Cross-node dispatch sweep period; <=0 disables the dispatch loop (cluster mode)")
	cmd.Flags().IntVar(&serveOptClusterDispatchWorkerCapacity, "cluster-dispatch-capacity", dispatch.DefaultWorkerCapacity, "Max concurrent runs per worker node; the dispatcher treats a node at capacity as saturated (cluster mode)")
	cmd.Flags().DurationVar(&serveOptClusterDispatchClaimTimeout, "cluster-dispatch-claim-timeout", dispatch.DefaultClaimTimeout, "How long a pending assignment may wait unclaimed before the leader reclaims it (re-points it at a live worker with a bumped epoch, fencing the stale owner out) (cluster mode)")
	cmd.Flags().DurationVar(&serveOptResolutionOutboxInterval, "resolution-outbox-interval", 30*time.Second, "ChangeResolution outbox replay sweep period; <=0 disables the replay loop (undelivered rows stay pending until a later boot enables it)")
	cmd.Flags().StringArrayVar(&serveOptAuthTokens, "auth-token", nil, "Named bearer token name=secret (repeatable); the name becomes the authenticated actor")
	cmd.Flags().BoolVar(&serveOptMetricsPublic, "metrics-public", false, "Expose /metrics without authentication (default: requires a token when auth is enabled)")
	cmd.Flags().BoolVar(&serveOptEngineEnabled, "engine-enabled", false, "Wire the execution engine: PlanChange generates and persists real plans and ApplyChange executes approved changes (targets must be registered in the inventory; set LEVEE_MASTER_PASSWORD for credentialed channels)")
	cmd.Flags().IntVar(&serveOptEngineMaxParallel, "engine-max-parallel-runs", wiring.DefaultMaxParallelRuns, "Concurrently executing runs allowed by the engine; additional applies fast-fail (requires --engine-enabled)")
	cmd.Flags().StringVar(&serveOptEngineGatePrometheus, "engine-gate-prometheus", "", "Prometheus HTTP base URL used by slo verification gates; empty means slo gates fail closed (requires --engine-enabled)")
	cmd.Flags().StringVar(&serveOptEngineSnapshotDir, "engine-snapshot-dir", "", "Root directory for pre-apply rollback snapshots (design 4.4.4.2); workflow steps declaring strategy \"snapshot\" capture their target files here before apply and restore them on rollback (empty = snapshot capture disabled; requires --engine-enabled)")
	return cmd
}

// wireServeTenancy binds request isolation, quota enforcement and lifecycle
// checks to one manager so a registry reload updates every serving boundary.
func wireServeTenancy(store state.Store, cfg *config.Config,
	named []grpc.TokenIdentity, verifier *auth.Verifier, manager *tenant.TenantManager, registryPath string,
) (state.Store, *grpc.TenantGuard, error) {
	if !cfg.Tenant.Enabled {
		return store, nil, nil
	}
	if manager == nil {
		return nil, nil, errors.New("multi-tenancy enabled without a tenant manager")
	}
	if err := validateTenantCredentials(named, verifier); err != nil {
		return nil, nil, err
	}
	reloader := newServeTenantReloader(manager, registryPath)
	guard := grpc.NewTenantGuard(manager, reloader.Reload)
	log.Info("multi-tenancy enabled: every request is resolved to the tenant bound to its credential")
	return tenant.NewTenantStore(store, tenant.NewResolver(true), manager.QuotaManager()), guard, nil
}

// runServe executes the `levee serve` command. The assembly is split into
// focused helpers (setupServeTracing, openServeStore, buildServeServices,
// buildServeServerOpts); this function keeps the sequential wiring and owns
// every resource's defer-based cleanup.
func runServe(cmd *cobra.Command, args []string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The bearer token comes from --token or the LEVEE_TOKEN environment
	// variable (12-factor style; keeps container images startable without
	// baking secrets into CMD). Named identities come from repeatable
	// --auth-token name=secret flags.
	token := resolveServeToken()
	namedTokens, err := parseNamedTokens(serveOptAuthTokens)
	if err != nil {
		return err
	}

	// 0. Load configuration first: the safety gate below needs to know
	//    whether auth.oidc provides an additional credential source.
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	applySecurityConfig(cfg)
	// Digest mode must be fixed before any audit digest is produced. Config is
	// validated to sha256|sm3; SetDigestMode resolves once, like the HMAC key.
	audit.SetDigestMode(cfg.Audit.DigestMode)

	// 0b. Credential sources and the safety gate. Extracted because runServe
	//     sits at the cyclomatic-complexity budget: every branch added here
	//     (the ChatOps ingress mounting below, for one) comes out of the
	//     main flow, and "resolve every credential source, then decide
	//     whether an unauthenticated start is allowed" is one question.
	auth0, err := resolveServeAuth(ctx, cfg, token, namedTokens)
	if err != nil {
		return err
	}
	oidcVerifier, githubAuth, sessionMgr := auth0.oidc, auth0.github, auth0.sessions

	// 1b. Tracing: construct the process-wide tracer from the tracing
	//     config section (disabled by default).
	shutdownTracing := setupServeTracing(cfg)
	defer shutdownTracing()

	// 2. Open the store. In cluster mode we use PostgreSQL; otherwise we
	//    fall back to the single-node SQLite store.
	store, clusterMgr, err := openServeStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	// 启动即校验审计哈希链: CLI 的 levee audit verify 靠人手动触发, 链被
	// 篡改时没有人跑命令就永远不会被发现。异步执行不挡启动; 只报不拦,
	// 与 audit.Record 的非致命语义一致(见 audit_chain_check.go)。
	go func() {
		sum, cerr := verifyAllAuditChains(ctx, store)
		switch {
		case cerr != nil:
			log.Error("audit chain startup check failed", "error", cerr)
		case len(sum.Broken) > 0 || len(sum.VerifyErr) > 0:
			log.Error("audit hash chain TAMPERED or unreadable",
				"runs", sum.TotalRuns, "verified", sum.Verified,
				"broken_runs", sum.Broken, "verify_errors", sum.VerifyErr)
		default:
			log.Info("audit hash chain intact",
				"runs", sum.TotalRuns, "verified", sum.Verified,
				"runs_without_traces", sum.NoTraces)
		}
	}()
	if clusterMgr != nil {
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := clusterMgr.Stop(stopCtx); err != nil {
				log.Warn("cluster manager stop failed", "error", err)
			}
		}()
	}

	// In-cluster coordination handles (created lazily; may be nil in
	// single-node mode). Both loops are cluster-only.
	var dispatchLoop *dispatch.Loop
	var dispatchWorkerLoop *dispatch.WorkerLoop
	var execGuard *cluster.ExecutionGuard
	var takeoverLoop *takeover.Loop

	// Run lifecycle funnel BEFORE the background loops. The funnel is not
	// isolation — it is observation: the one seam the chatops bridge and
	// the webhook mirror read transitions from (runeventstore.go lists
	// take/dispatch's write sites as the reason it exists). The loops
	// kept the raw store under the tenancy rationale below, which quietly
	// moved the takeover loop OUTSIDE the funnel: settleOne's
	// running → interrupted CAS never emitted, so those consumers had
	// zero producers again — the exact regression the funnel was built
	// to end. The loops therefore keep the raw store for isolation and
	// take the funnel for observation: two decorators answering two
	// different questions, both needed at this seam.
	runEvents := wiring.NewRunEventStore(store)

	if clusterMgr != nil {
		if err := startTakeoverAndFencing(&takeoverLoop, &execGuard, clusterMgr, runEvents,
			serveOptNodeID, serveOptEngineEnabled, serveOptClusterTakeoverInterval, ctx); err != nil {
			return err
		}
	}

	// 3. Build the service implementations. We reuse the in-process
	//    implementations so the daemon and CLI share one code path.
	//
	//    Multi-tenancy wraps the store HERE, between opening it and handing it
	//    to the request-serving services. That position is deliberate: the
	//    services are exactly the code that untrusted requests reach, so this
	//    is where isolation has to be enforced. It wraps the funnel (built
	//    above), so a tenant-scoped write still crosses the event seam. The
	//    internal background loops (takeover, dispatch, fencing) take the
	//    funnel but NOT the tenancy wrapper — they are trusted in-process
	//    code operating on specific run ids, and they carry no request
	//    context, so wrapping them would only make them fail closed against
	//    themselves.
	var tenantMgr *tenant.TenantManager
	var tenantRegPath string
	var tenantGuard *grpc.TenantGuard
	if cfg.Tenant.Enabled {
		tenantMgr, tenantRegPath, err = loadTenantManager()
		if err != nil {
			return fmt.Errorf("load tenant registry: %w", err)
		}
	}
	svcStore, tenantGuard, err := wireServeTenancy(runEvents, cfg, namedTokens, oidcVerifier, tenantMgr, tenantRegPath)
	if err != nil {
		return err
	}
	svcs, err := buildServeServices(ctx, svcStore, runEvents, cfg, execGuard)
	if err != nil {
		return err
	}
	// The ChatOps bots were started during wiring (their event channels
	// drop events while unstarted). Stop them when the server exits so the
	// bot goroutines are released.
	defer stopServeChatOps(svcs.chatOpsMgr)
	changeSvc, templateSvc, targetSvc := svcs.changeSvc, svcs.templateSvc, svcs.targetSvc
	auditSvc, systemSvc, alertSvc := svcs.auditSvc, svcs.systemSvc, svcs.alertSvc
	diagSvc, convSvc, mobileSvc := svcs.diagSvc, svcs.convSvc, svcs.mobileSvc

	reconcileCredentialsWithRegistry(svcs.authzSvc, namedTokens)

	// 3a. Resident drift scheduler (drift.schedule.enabled, default off):
	//     the job files the CLI manages (<dataDir>/drift/jobs) run in the
	//     background of THIS serve process. Without it, a serve deployment
	//     only ever detects drift when a human runs the CLI — the schedule
	//     half existed but nobody was home to fire it. Jobs stay in files
	//     (not this config section) on purpose: one job store shared with
	//     the CLI, so `drift schedule add` and serve cannot disagree.
	//     Detector alerts route through the same notification manager the
	//     engine's grader uses (hand-back in serveServices) — when no
	//     channel is enabled the reports still land on disk where the CLI
	//     reads them, and the boot says the limit.
	stopDrift, err := startServeDriftScheduler(ctx, cfg, driftNotifier(svcs.notifyMgr))
	if err != nil {
		return err
	}
	if stopDrift != nil {
		defer stopDrift()
	}

	// 3b. Cross-node dispatch (design-cluster-dispatch.md). In cluster mode
	// the leader periodically assigns approved runs to idle workers and
	// every node (including the leader) runs a worker loop that executes
	// the runs assigned to it. Independent of the takeover loop: both run
	// concurrently in cluster mode. Funnel-wrapped like the takeover loop
	// (observation seam in, tenancy wrapper out).
	if err := startDispatchAndWorkerLoops(&dispatchLoop, &dispatchWorkerLoop, clusterMgr, runEvents,
		changeSvc, serveOptNodeID, serveOptEngineEnabled, serveOptClusterDispatchInterval,
		serveOptClusterDispatchWorkerCapacity, serveOptClusterDispatchClaimTimeout, ctx); err != nil {
		return err
	}

	startResolutionOutboxLoop(ctx, changeSvc, serveOptResolutionOutboxInterval, cfg.OpsMesh.Enabled)

	// 3c. Build server options. One token bucket is shared by the
	// REST gateway and the native gRPC port, so --rate-limit is a
	// process-wide capacity rather than two independent budgets.
	rateLimiter := grpc.NewRateLimiter(serveOptRateLimit, serveOptRateBurst)
	serverOpts, tlsCfg, err := buildServeServerOpts(svcs, token, namedTokens, oidcVerifier, rateLimiter)
	if err != nil {
		return err
	}
	gwTLSCfg, err := buildServeGatewayTLS(tlsCfg, serveOptHTTPClientCA, serveOptHTTPClientTrustDomain, serveOptInsecure)
	if err != nil {
		return err
	}

	serverOpts = append(serverOpts, grpc.WithTenantGuard(tenantGuard))

	// 4. Construct and start the server. It receives the tenant-scoped store:
	// it retains it and would otherwise build its own ChangeService from it if
	// the caller supplied none.
	srv := grpc.NewServer(svcStore, serverOpts...)

	// 5. Register extra services (Alert, Diagnosis, Conversation, Agent) on the
	//    gRPC server and construct the REST gateway that shares the same
	//    in-process service instances.
	//
	// The agent registry comes out of buildServeServices like the rest of the
	// served surface, so "every service carries the policy" stays one
	// function's and one test's property. Why it reads the UNDERLYING store is
	// documented there.
	grpc.RegisterExtraServices(srv.GrpcServer(), grpc.ExtraServicesConfig{
		Alert:        alertSvc,
		Diagnosis:    diagSvc,
		Conversation: convSvc,
		Agent:        svcs.agentSvc,
	})

	// 5b. Inventory service: persistent target groups/import/status/history.
	// It comes from buildServeServices, which gave it svcStore — not the raw
	// store — because inventory reads and writes are request-driven and
	// tenant-owned, so an unscoped store would leave /targets readable across
	// tenants. It carries the same policy authorizer as the other services:
	// tenancy says WHICH ORGANISATION a host belongs to, the matrix says WHICH
	// TEAM inside it may touch it, and neither replaces the other.
	pb.RegisterInventoryServiceServer(srv.GrpcServer(), svcs.inventorySvc)

	// 5c. Apply the loaded SSH channel configuration to the channel factory
	// defaults. This is the D-9 wiring seam. Credential-specific values still
	// win: key_path is only a fallback when a credential carries no key, and
	// pool_size only fills an unset PoolConfig.MaxPerTarget. The production
	// serve path does not build an SSH pool, so pool_size affects direct
	// ssh.NewPool callers only.
	sshchannel.SetDefaultConfig(
		cfg.Channel.SSH.StrictHostCheck,
		cfg.Channel.SSH.KnownHosts,
		cfg.Channel.SSH.BecomeMethod,
		cfg.Channel.SSH.BecomeUser,
		cfg.Channel.SSH.AuthMethod,
		cfg.Channel.SSH.Port,
		cfg.Channel.SSH.ConnectTimeout,
	)
	sshchannel.SetDefaultKeyPath(cfg.Channel.SSH.KeyPath)
	sshchannel.SetDefaultPoolSize(cfg.Channel.SSH.PoolSize)

	// 5c-2. WinRM channel defaults (D-9): forward cfg.Channel.WinRM to the
	// channel package. 0/"" values mean "unset" and keep the channel's
	// historical defaults; explicit values reach every channel built through
	// the default registry (the registered factory reads these at Create time).
	// pool_size is included here but note the production path does not build a
	// WinRM pool — it only affects direct winrm.NewPool callers.
	winrmchannel.SetDefaultConfig(
		cfg.Channel.WinRM.Port,
		cfg.Channel.WinRM.Transport,
		cfg.Channel.WinRM.ConnectTimeout,
		cfg.Channel.WinRM.PoolSize,
	)

	// 5d. Reachability patrol: periodically probe every active inventory
	// target so `reachable` reflects current reality. Disabled by default;
	// enable with inventory.patrol_interval_seconds > 0.
	if interval := cfg.Inventory.PatrolIntervalSeconds; interval > 0 {
		go runReachabilityPatrol(ctx, store, time.Duration(interval)*time.Second)
		log.Info("reachability patrol enabled", "interval_seconds", interval)
	}

	// With tenancy disabled the run/store uses the default tenant; a
	// certificate naming any other tenant would key a proposal acceptance the
	// run does not share. Restrict the claim to the default tenant in that mode.
	mtlsAllowedTenant := serveMTLSAllowedTenant(gwTLSCfg, cfg.Tenant.Enabled)
	gw := newServeGateway(grpc.ServeGatewayConfig{
		Addr:              serveOptHTTPAddr,
		CORSOrigins:       serveOptCORSOrigins,
		AuthToken:         token,
		AuthTokens:        namedTokens,
		OIDC:              oidcVerifier,
		GitHub:            githubAuth,
		Sessions:          sessionMgr,
		TenantGuard:       tenantGuard,
		MetricsPublic:     serveOptMetricsPublic,
		RateLimiter:       rateLimiter,
		TLSConfig:         gwTLSCfg,
		MTLSTrustDomain:   serveOptHTTPClientTrustDomain,
		MTLSAllowedTenant: mtlsAllowedTenant,
	}, svcStore, svcs.gateSvc, clusterMgr)
	// The REST-only endpoints (/system/batch-status, /system/change-trend, ...)
	// are dispatched by the gateway itself, not by a service, so the policy
	// authorizer has to be installed on the gateway too — without this line a
	// gated REST endpoint would judge against nil and admit everyone.
	gw.WithAuthorizer(svcs.authzSvc)
	gw.SetServices(changeSvc, templateSvc, targetSvc, auditSvc, systemSvc, alertSvc, diagSvc, convSvc)
	gw.SetInventory(svcs.inventorySvc)
	gw.SetAgents(svcs.agentSvc)
	gw.SetMobileApproval(mobileSvc)
	gw.SetConversationEngine(svcs.convEngine)
	gw.SetFeedbackLearner(svcs.feedbackLearner)

	// 5e. Self-observability: expose the process-wide metrics collector as
	//     Prometheus text format on the gateway mux. The route is gated
	//     behind the same bearer auth as the API whenever any token is
	//     configured; pass --metrics-public to allow unauthenticated scraping.
	gw.SetExtraRoute("/metrics", metrics.Default.Handler())

	// 5f. ChatOps inbound path: register the approve / reject / status verbs
	//     behind the chat cards, and mount each signed bot's webhook ingress.
	//     The routes are PUBLIC (bearer-exempt) because the platform signs
	//     what it sends and cannot carry a LEVEE credential — the MAC check
	//     inside the handler is the authentication. This is what turns the
	//     approval cards from a mirror into a place decisions can be made.
	if err := wireServeChatOpsInbound(gw, svcs.chatOpsMgr, cfg.Notify.ChatOps,
		svcs.approvalSvc, changeSvc); err != nil {
		return err
	}

	// 6. Start the REST gateway on THIS instance. Start binds the port
	//    synchronously so a bind failure fails the command instead of
	//    leaving a half-alive daemon; serving continues in the background.
	if err := gw.Start(ctx); err != nil {
		return fmt.Errorf("start gateway: %w", err)
	}
	gwScheme := "http"
	if gwTLSCfg != nil {
		gwScheme = "https"
	}
	log.Info("REST gateway listening", "addr", serveOptHTTPAddr, "scheme", gwScheme)

	// 6. Use the configured address (fall back to listen addr option).
	addr := serveOptAddr
	if addr == "" {
		addr = grpc.DefaultListenAddr
	}

	// 7. Wire signal handling for graceful shutdown. Cancelling ctx stops
	//    the REST gateway's serve loop; GracefulStop drains the gRPC server.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		log.Info("received signal, shutting down", "signal", sig.String())
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), serveGracefulShutdownTimeout)
		defer shutdownCancel()
		_ = srv.GracefulStop(shutdownCtx)
		_ = gw.Stop(shutdownCtx)
	}()

	// 8. Block until the server stops.
	if tlsCfg == nil && !serveOptInsecure {
		log.Warn("serving without TLS: traffic (including bearer tokens) is plaintext. " +
			"Pass --tls-cert/--tls-key for direct TLS, or terminate TLS at a sidecar/load balancer, " +
			"or pass --insecure to silence this warning for local development")
	}
	log.Info("starting levee gRPC server", "addr", addr, "tls", tlsCfg != nil,
		"auth", token != "" || len(namedTokens) > 0, "named_tokens", len(namedTokens))
	if err := srv.Start(addr); err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}
