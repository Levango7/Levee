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
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nexus/levee/internal/alert"
	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/auth"
	"github.com/nexus/levee/internal/authz"
	"github.com/nexus/levee/internal/calendar"
	"github.com/nexus/levee/internal/capability"
	"github.com/nexus/levee/internal/channel"
	sshchannel "github.com/nexus/levee/internal/channel/ssh"
	winrmchannel "github.com/nexus/levee/internal/channel/winrm"
	"github.com/nexus/levee/internal/chatops"
	"github.com/nexus/levee/internal/cluster"
	"github.com/nexus/levee/internal/config"
	"github.com/nexus/levee/internal/conversation"
	"github.com/nexus/levee/internal/credential"
	"github.com/nexus/levee/internal/diagnosis"
	"github.com/nexus/levee/internal/diagnosis/llm_diag"
	"github.com/nexus/levee/internal/diagnosis/topology"
	"github.com/nexus/levee/internal/dispatch"
	"github.com/nexus/levee/internal/drift"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/inventory"
	"github.com/nexus/levee/internal/itsm/jira"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/metrics"
	"github.com/nexus/levee/internal/notify"
	"github.com/nexus/levee/internal/notify/chatopsbridge"
	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/partition"
	"github.com/nexus/levee/internal/pause"
	"github.com/nexus/levee/internal/push"
	"github.com/nexus/levee/internal/recommend"
	"github.com/nexus/levee/internal/recommend/feedback"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/takeover"
	"github.com/nexus/levee/internal/template"
	"github.com/nexus/levee/internal/tenant"
	"github.com/nexus/levee/internal/tracing"
	"github.com/nexus/levee/internal/wiring"

	"golang.org/x/time/rate"

	"github.com/spf13/cobra"
)

// serveOptAddr / serveOptTLSCert / serveOptTLSKey hold the values of the
// `levee serve` flags. They are package-level so tests can reset them.
var (
	serveOptAddr    string
	serveOptTLSCert string
	serveOptTLSKey  string
	serveOptToken   string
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

// resolveServeToken returns the bearer token from --token or the
// LEVEE_TOKEN environment variable (flag wins).
func resolveServeToken() string {
	if serveOptToken != "" {
		return serveOptToken
	}
	return os.Getenv("LEVEE_TOKEN")
}

// serveAuth bundles the credential sources resolved before the daemon
// starts. Bundling them (rather than leaving six locals in runServe) is
// what let the safety gate move out of a function that was already at its
// complexity budget — one call, one error, no branches left behind.
type serveAuth struct {
	oidc     *auth.Verifier
	github   *auth.GitHubAuthorizer
	sessions *auth.SessionManager
}

// resolveServeAuth builds every credential source and applies the safety
// gate: a start with no credential at all is refused unless the caller
// explicitly opted in via --insecure, so an unauthenticated daemon cannot
// reach production by accident.
//
// OIDC discovery is fetched eagerly with a short timeout so a misconfigured
// issuer fails the start (fail-fast) instead of leaving a daemon that
// accepts no JWTs and cannot explain why. A GitHub session manager with an
// empty session_secret keys tokens per-process — fine for a single node,
// not for a cluster, and said out loud when it happens.
func resolveServeAuth(ctx context.Context, cfg *config.Config, token string, namedTokens []grpc.TokenIdentity) (*serveAuth, error) {
	oidcVerifier, err := buildOIDCVerifier(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("oidc: %w", err)
	}
	if oidcVerifier.Enabled() {
		log.Info("oidc authentication enabled", "issuer", cfg.Auth.OIDC.IssuerURL)
	}

	githubAuth, sessionMgr, err := buildGitHubAuth(cfg)
	if err != nil {
		return nil, fmt.Errorf("github auth: %w", err)
	}
	if githubAuth.Enabled() {
		if sessionMgr != nil && sessionMgr.Ephemeral() {
			log.Warn("github sso enabled with an ephemeral session key: sessions die on restart and do not work across nodes; set auth.github.session_secret for multi-node deployments")
		}
		log.Info("github authentication enabled", "org", cfg.Auth.GitHub.Org)
	}

	// Safety gate: refuse to start with authentication disabled unless the
	// caller explicitly opted in via --insecure. This prevents an
	// unauthenticated daemon from reaching production by accident.
	if token == "" && len(namedTokens) == 0 && !oidcVerifier.Enabled() &&
		!githubAuth.Enabled() && !serveOptInsecure {
		return nil, errors.New("refusing to start without --token (or LEVEE_TOKEN / --auth-token / auth.oidc.enabled / auth.github.enabled): all API requests would be unauthenticated. " +
			"Pass --token <secret> for production, or --insecure to accept the risk for local development")
	}
	return &serveAuth{oidc: oidcVerifier, github: githubAuth, sessions: sessionMgr}, nil
}

// newServeGateway builds the REST gateway and attaches the in-process
// services plus the tenant-scoped store.
//
// The store passed here MUST be the same tenant-wrapped store the services
// were built with. The gateway performs its own store reads (ad-hoc gate
// verification, system views); handing it the raw store would leave those
// paths unisolated while the service methods beside them were isolated, which
// is the kind of half-covered boundary that is impossible to spot in review.
//
// clusterMgr is taken as an argument rather than read off the config by the
// caller because the gateway's announcement of coordination has to be derived
// from the same value that drives the takeover and dispatch loops below. As a
// config field set at the call site it was a literal somebody could leave at
// its zero value while the loops ran; nil-ness of the manager is the one
// statement both halves agree on, so it is computed here and checked by
// TestNewServeGatewayAnnouncesCoordinationFromTheManager.
func newServeGateway(gwCfg grpc.ServeGatewayConfig, svcStore state.Store, gateSvc *grpc.GateService,
	clusterMgr *cluster.ClusterManager) *grpc.Gateway {
	gwCfg.ClusterEnabled = clusterMgr != nil
	gw := grpc.NewGateway(gwCfg)
	// SetServices/SetMobileApproval/SetConversationEngine are attached by the
	// caller immediately after this returns, because they need locals that
	// are assembled step by step; the store is attached here so it cannot be
	// forgotten.
	gw.SetStore(svcStore)
	// Ad-hoc gate verification (POST /gates/verify). Only wired when the
	// execution engine is present: without it there is no honest way to dial
	// targets, and the endpoint answers 404 instead of failing closed.
	if gateSvc != nil {
		gw.SetGateService(gateSvc)
		log.Info("ad-hoc gate verification enabled (POST /gates/verify)")
	}
	return gw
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

// validateTenantCredentials refuses to start a deployment that enabled
// multi-tenancy but bound no tenant to any credential.
//
// The failure this prevents is specific and bad: with isolation ON and every
// credential unbound, the resolver rejects every request (it fails closed, so
// nothing leaks) — but an operator who "turned on tenants" and then quietly
// changed nothing else gets a server that serves nobody, with the cause buried
// in per-request logs. Failing at startup with a precise message turns that
// into an obvious misconfiguration.
//
// It also names the two things that must be set, because the tenant has to
// come from the credential and there is no safe default to fall back to.
func validateTenantCredentials(named []grpc.TokenIdentity, verifier *auth.Verifier) error {
	for _, t := range named {
		if t.Tenant != "" {
			return nil
		}
	}
	if verifier != nil && verifier.Enabled() {
		log.Warn("OIDC is enabled and multi-tenancy is on; set auth.oidc.tenant_claim " +
			"so the tenant is read from the verified token")
		return nil
	}
	return errors.New(
		"tenant.enabled is true but no credential is bound to a tenant: " +
			"give at least one --auth-token name=secret,tenant, " +
			"or set auth.oidc.tenant_claim when OIDC is the identity source. " +
			"Refusing to start: with isolation on and no tenant bound, every request would be rejected")
}

// parseNamedTokens converts --auth-token name=secret pairs into
// grpc.TokenIdentity values. Malformed entries (missing '=' or an empty
// name/secret) are rejected so a typo cannot silently drop an identity.
//
// The optional third field binds the token to a tenant:
//
//	--auth-token alice=s3cret,acme
//
// The tenant is part of the CREDENTIAL, not a request field, so a holder of
// this token cannot act for any other tenant by changing what it sends. It
// may be omitted for a single-tenant deployment; when multi-tenancy is on, a
// token without a tenant is refused at request time rather than defaulted.
func parseNamedTokens(pairs []string) ([]grpc.TokenIdentity, error) {
	out := make([]grpc.TokenIdentity, 0, len(pairs))
	for _, p := range pairs {
		parts := strings.Split(p, ",")
		name, secret, ok := strings.Cut(strings.TrimSpace(parts[0]), "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" || secret == "" {
			return nil, fmt.Errorf("--auth-token expects name=secret[,tenant], got %q", p)
		}
		id := grpc.TokenIdentity{Token: secret, Subject: name}
		if len(parts) > 1 {
			id.Tenant = strings.TrimSpace(parts[1])
		}
		if len(parts) > 2 {
			return nil, fmt.Errorf("--auth-token %q has more than the optional tenant field", name)
		}
		out = append(out, id)
	}
	return out, nil
}

// buildOIDCVerifier converts the auth.oidc config section into an
// auth.Verifier, performing IdP discovery. It returns (nil, nil) when OIDC
// is disabled. Discovery runs under a 10s timeout so a hanging IdP cannot
// stall startup indefinitely.
func buildOIDCVerifier(ctx context.Context, cfg *config.Config) (*auth.Verifier, error) {
	oc := cfg.Auth.OIDC
	if !oc.Enabled {
		return nil, nil
	}
	acfg := auth.OIDCConfig{
		Enabled:       true,
		IssuerURL:     oc.IssuerURL,
		ClientID:      oc.ClientID,
		Audience:      oc.Audience,
		UsernameClaim: oc.UsernameClaim,
		RoleClaim:     oc.RoleClaim,
		TenantClaim:   oc.TenantClaim,
		RoleMap:       oc.RoleMap,
	}
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return auth.NewVerifier(vctx, acfg)
}

// buildGitHubAuth converts the auth.github config section into the OAuth
// authorizer plus the session manager for SSO-minted tokens. Both are nil
// when GitHub login is disabled. The session manager is shared by both SSO
// providers (only GitHub exists today) so all browser logins verify under
// one key.
func buildGitHubAuth(cfg *config.Config) (*auth.GitHubAuthorizer, *auth.SessionManager, error) {
	if !cfg.Auth.GitHub.Enabled {
		return nil, nil, nil
	}
	gh, err := auth.NewGitHubAuthorizer(auth.GitHubConfig{
		Enabled:      true,
		ClientID:     cfg.Auth.GitHub.ClientID,
		ClientSecret: cfg.Auth.GitHub.ClientSecret,
		Org:          cfg.Auth.GitHub.Org,
		TeamRoleMap:  cfg.Auth.GitHub.TeamRoleMap,
	})
	if err != nil {
		return nil, nil, err
	}
	// The session manager keys browser session tokens. When GitHub is the
	// only SSO provider it is only needed once it is enabled; a configured
	// secret is validated eagerly so a too-short value fails startup.
	sessions, err := auth.NewSessionManager(cfg.Auth.GitHub.SessionSecret)
	if err != nil {
		return nil, nil, err
	}
	return gh, sessions, nil
}

// newServeDiagEngine builds the diagnosis engine for serve mode with the log
// pipeline, the health prober and (when diagnosis.topology.* is configured)
// the APM topology impact-radius stage, using the in-process local executor —
// the same self-diagnosis capability `levee diagnose` provides.
func newServeDiagEngine(cfgIn *config.Config) (*diagnosis.DiagEngine, error) {
	cfg := diagnosis.DiagEngineConfig{
		LogWindow: 15 * time.Minute,
		Timeout:   60 * time.Second,
		Topology:  buildServeTopologySource(cfgIn),
	}
	executor := newLocalExecutor()
	collector, err := diagnosis.NewLogCollector(executor)
	if err != nil {
		return nil, fmt.Errorf("build log collector: %w", err)
	}
	cfg.Collector = collector
	cfg.Analyzer = diagnosis.NewDefaultLogAnalyzer()
	cfg.Prober = diagnosis.NewHealthProber(diagnosis.HealthProberConfig{Executor: executor})
	return diagnosis.NewDiagEngine(cfg), nil
}

// buildServeTopologySource constructs the configured APM topology collector
// (diagnosis.topology.*) for the diagnosis impact-radius stage. Empty
// provider (the default) disables the stage. A configured provider without
// an endpoint, or an unknown provider, degrades with a warning — an optional
// evidence source must not keep the daemon from starting (the
// setupServeTracing contract).
func buildServeTopologySource(cfg *config.Config) diagnosis.TopologySource {
	if cfg == nil {
		return nil
	}
	p := cfg.Diagnosis.Topology
	if p.Provider == "" {
		return nil
	}
	if p.Provider == "opsmesh" {
		// The OpsMesh provider pulls the platform's catalog graph instead of
		// an APM API; it rides the opsmesh.* connection settings.
		if !cfg.OpsMesh.Enabled || cfg.OpsMesh.BaseURL == "" {
			log.Warn("diagnosis.topology.provider=opsmesh requires opsmesh.enabled=true and base_url; topology stage disabled")
			return nil
		}
		client := opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{
			BaseURL: cfg.OpsMesh.BaseURL,
			APIKey:  cfg.OpsMesh.APIKey,
		})
		log.Info("diagnosis topology stage enabled (opsmesh catalog)", "tenant", p.TenantID)
		return opsmesh.NewTopologySource(client, p.TenantID)
	}
	if p.Endpoint == "" {
		log.Warn("diagnosis.topology.provider set without endpoint; topology stage disabled",
			"provider", p.Provider)
		return nil
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	var collector topology.Collector
	switch p.Provider {
	case "skywalking":
		collector = topology.NewSkyWalkingCollector(p.Endpoint, client)
	case "pinpoint":
		collector = topology.NewPinpointCollector(p.Endpoint, client)
	default:
		log.Warn("diagnosis.topology: unknown provider; topology stage disabled",
			"provider", p.Provider, "supported", "skywalking, pinpoint, opsmesh")
		return nil
	}
	log.Info("diagnosis topology stage enabled", "provider", p.Provider, "endpoint", p.Endpoint)
	return diagnosis.NewTopologyCollectorSource(collector)
}

// newServeConvEngine builds the conversation engine for the serve command.
// changeSvc is wired as the recommendation→change bridge, so a confirmed
// recommendation in the REST / IM / web conversation becomes a draft change in
// the standard governance chain instead of a dead end. A nil changeSvc
// (tests) degrades to the honest "nothing submitted" reply. The ai.llm
// config section turns on the recommend engine's hybrid LLM mode; disabled
// (default) the engine runs pure knowledge-base mode, and a construction
// error degrades the same way with a loud warning (the same contract as
// setupServeTracing).
func newServeConvEngine(cfg *config.Config, changeSvc *grpc.ChangeService, kb *recommend.KnowledgeBase, diagEngine *diagnosis.DiagEngine, alertSvc *grpc.AlertService, diagSvc *grpc.DiagnosisService) (*conversation.ConversationEngine, error) {
	recEngine := recommend.NewRecommendEngine(recommend.RecommendEngineConfig{
		LLMClient:     buildServeLLMClient(cfg),
		KnowledgeBase: kb,
		Timeout:       30 * time.Second,
	})
	// The conversation bridge's draft-promotion gate runs the same V14 check
	// `levee compile` runs, so it must judge a plugin's action the same way. A
	// present-but-unreadable registry refuses the boot rather than letting the
	// bridge judge with a narrower classification than the plan path.
	pluginPolicy, policyErr := declaredPluginActionPolicy(context.Background(), cfg)
	if policyErr != nil {
		return nil, policyErr
	}
	engineCfg := conversation.ConversationEngineConfig{
		Recommend:          recEngine,
		ChangeCreator:      grpc.NewConversationChangeCreator(changeSvc),
		Timeout:            60 * time.Second,
		PluginActionPolicy: pluginPolicy,
	}
	// E-6: alert → session → diagnosis → recommendation. The alert lookup
	// supplies labels (diagnosis.TargetFromAlert extracts the target) and the
	// gate is the Diagnose RPC's target→environment check, so a conversation
	// cannot bypass the authorization the Diagnose RPC enforces.
	if diagEngine != nil {
		engineCfg.Diagnose = diagEngine
		if alertSvc != nil {
			engineCfg.AlertLookup = alertSvc
		}
		if diagSvc != nil {
			engineCfg.DiagnoseGate = diagSvc.GateConversationDiagnose
		}
	}
	return conversation.NewConversationEngine(engineCfg), nil
}

// stopServeChatOps stops the started ChatOps bots on server exit; nil-safe
// (no bots configured) and logged rather than propagated — a failed stop at
// shutdown must not mask the shutdown itself.
func stopServeChatOps(mgr *chatops.BotManager) {
	if mgr == nil {
		return
	}
	if err := mgr.StopAll(); err != nil {
		log.Warn("chatops: stop bots failed", "error", err)
	}
}

// buildServeKnowledgeBase constructs the shared knowledge base and attaches
// the effect-learning learner over it. The recommend engine and the learner
// must operate on the SAME catalogue: Learn used to add patterns to a KB the
// engine never saw (serve passed no KnowledgeBase, the engine built a
// private one), so the learning loop was silently open. The learner persists
// under the data dir so learned patterns survive a restart.
func buildServeKnowledgeBase(cfg *config.Config, store state.Store, changeSvc *grpc.ChangeService) (*recommend.KnowledgeBase, *feedback.FeedbackLearner) {
	kb := recommend.NewKnowledgeBaseWithDefaults()
	persistPath := ""
	if cfg != nil {
		persistPath = filepath.Join(cfg.Server.DataDir, "feedback.json")
	}
	// AuditStore is the same WORM store the rest of serve writes to, so a
	// curation decision lands on the same hash chain a run's audit rows do.
	// The snapshot still answers "what was decided"; the chain answers
	// "who decided it, provably" — the half the roadmap left open.
	learner := feedback.NewFeedbackLearner(feedback.FeedbackLearnerConfig{
		KnowledgeBase: kb,
		PersistPath:   persistPath,
		AuditStore:    store,
	})
	if changeSvc != nil {
		changeSvc.SetFeedbackLearner(learner)
	}
	return kb, learner
}

// buildServeLLMClient constructs the LLM client from the ai.llm config
// section, or nil when disabled (the default). A construction error is
// logged and degrades to nil — the callers' AI paths fall back to their
// knowledge-base / rule-based modes, the same contract as
// setupServeTracing. One construction point for every AI consumer (recommend
// hybrid mode, diagnosis reasoning) so they cannot drift apart.
func buildServeLLMClient(cfg *config.Config) recommend.LLMClient {
	if cfg == nil || !cfg.AI.LLM.Enabled {
		return nil
	}
	client, err := recommend.NewLLMClient(recommend.LLMConfig{
		Provider:    cfg.AI.LLM.Provider,
		APIKey:      cfg.AI.LLM.APIKey,
		Model:       cfg.AI.LLM.Model,
		BaseURL:     cfg.AI.LLM.BaseURL,
		MaxTokens:   cfg.AI.LLM.MaxTokens,
		Temperature: cfg.AI.LLM.Temperature,
		Timeout:     cfg.AI.LLM.Timeout,
	})
	if err != nil {
		log.Warn("ai.llm client unavailable; AI paths stay in knowledge-base/rule-based mode", "error", err)
		return nil
	}
	return client
}

// buildServeDriftScheduler builds the resident drift scheduler when
// drift.schedule.enabled is set, or returns (nil, nil) for the historical
// posture (drift checked only when a human runs the CLI). Jobs and
// baselines are read from the same disk layout the CLI commands use
// (<dataDir>/drift/{jobs,baselines}), so the two cannot drift apart; a
// scheduler with zero loaded jobs is returned as-is and the caller decides
// (and says) whether an empty schedule is worth a goroutine — it is not.
// notif, when non-nil, becomes the detector's drift-alert notifier (the
// job-level AlertOnDrift switch decides per job whether alerts fire).
func buildServeDriftScheduler(cfg *config.Config, notif notify.Notifier) (*drift.DriftScheduler, error) {
	if !cfg.Drift.Schedule.Enabled {
		return nil, nil
	}
	bm, err := loadBaselinesFromDisk()
	if err != nil {
		return nil, fmt.Errorf("drift scheduler: load baselines: %w", err)
	}
	detector := drift.NewDetector(newLocalFileProber())
	if notif != nil {
		detector.SetNotifier(notif)
	}
	s := drift.NewScheduler(detector, bm)
	if err := loadJobsFromDisk(s); err != nil {
		return nil, fmt.Errorf("drift scheduler: load jobs: %w", err)
	}
	return s, nil
}

// startServeDriftScheduler starts the resident drift scheduler when the config
// enables it and jobs exist, and returns a stop function for the caller to
// defer. A nil stop function means there is nothing to stop. The empty-job
// warning belongs here: an enabled schedule with zero jobs is a property of the
// scheduler's disk state, not a step of the serve flow.
func startServeDriftScheduler(ctx context.Context, cfg *config.Config, notifier notify.Notifier) (func(), error) {
	driftSched, err := buildServeDriftScheduler(cfg, notifier)
	if err != nil {
		return nil, err
	}
	if driftSched == nil {
		return nil, nil
	}
	jobs := driftSched.ListJobs()
	if len(jobs) == 0 {
		log.Warn("drift.schedule is enabled but no job files exist under <dataDir>/drift/jobs; scheduler stays stopped (create jobs with `levee drift schedule add`)")
		return nil, nil
	}
	if err := driftSched.Start(ctx); err != nil {
		return nil, fmt.Errorf("drift scheduler: start: %w", err)
	}
	// Stop reports whether the loop was still running; a shutdown race here
	// would be logged by the scheduler itself, and there is no recovery a
	// failed boot could attempt — the error is deliberately dropped, not
	// swallowed blindly (errcheck-clean).
	log.Info("drift scheduler enabled", "jobs", len(jobs), "notifier", notifier != nil)
	return func() { _ = driftSched.Stop() }, nil
}

// driftNotifier adapts the serving NotificationManager to the single-channel
// notify.Notifier the drift detector expects: every drift alert fans out to
// whatever channels notify.webhook (or future sections) registered, async so
// a slow receiver cannot stall a scheduled run. Nil in, nil out — a
// deployment without notification channels keeps the reports-on-disk-only
// posture, which the boot log states.
func driftNotifier(mgr *notify.NotificationManager) notify.Notifier {
	if mgr == nil {
		return nil
	}
	return &driftAlertSink{mgr: mgr}
}

// driftAlertSink is the adapter half of driftNotifier.
type driftAlertSink struct {
	mgr *notify.NotificationManager
}

func (s *driftAlertSink) Name() string { return "drift-scheduler" }

func (s *driftAlertSink) Send(ctx context.Context, msg notify.Message) error {
	s.mgr.NotifyAsync(ctx, msg)
	return nil
}

// setupServeTracing builds the process-wide tracer from the tracing config
// section. Any construction error (e.g. an unsupported exporter) degrades
// to the noop tracer with a warning instead of keeping the daemon from
// starting. It returns a shutdown function for the caller to defer.
func setupServeTracing(cfg *config.Config) func() {
	tracer, tracingShutdown, err := tracing.New(tracing.Config{
		Enabled:     cfg.Tracing.Enabled,
		Exporter:    cfg.Tracing.Exporter,
		Endpoint:    cfg.Tracing.Endpoint,
		ServiceName: "levee",
	})
	if err != nil {
		log.Warn("tracing construction failed, falling back to noop tracer", "error", err)
		tracer, tracingShutdown, _ = tracing.New(tracing.Config{Enabled: false})
	}
	tracing.SetDefault(tracer)
	if cfg.Tracing.Enabled {
		log.Info("tracing enabled", "exporter", cfg.Tracing.Exporter)
	} else {
		log.Info("tracing disabled (configure tracing.enabled to enable)")
	}
	return func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := tracingShutdown(stopCtx); err != nil {
			log.Warn("tracing shutdown failed", "error", err)
		}
		tracing.SetDefault(nil)
	}
}

// startResolutionOutboxLoop starts the ChangeResolution outbox replay loop
// (LEV-RES-P0-01) when both the interval and the OpsMesh integration allow
// it. The replay loop is the crash-recovery half of the outbox contract:
// rows enqueued by an earlier process are delivered here with backoff, and
// a run's terminal verdict is never rewritten by a delivery outcome.
func startResolutionOutboxLoop(ctx context.Context, changeSvc *grpc.ChangeService, interval time.Duration, opsMeshEnabled bool) {
	if interval <= 0 || !opsMeshEnabled {
		log.Info("resolution outbox sweep loop disabled (--resolution-outbox-interval<=0 or opsmesh.enabled=false)")
		return
	}
	go changeSvc.RunResolutionOutboxLoop(ctx, interval)
	log.Info("resolution outbox sweep loop enabled", "interval", interval)
}

// startTakeoverAndFencing sets up the execution-fencing guard and the
// failover-takeover loop (design-cluster-failover.md) in cluster mode.
// Both are nil in single-node mode. Returns a started takeover loop (or nil
// when the interval disables it) and the execGuard the engine assembly needs.
func startTakeoverAndFencing(takeoverLoop **takeover.Loop, execGuard **cluster.ExecutionGuard,
	clusterMgr *cluster.ClusterManager, store state.Store, nodeID string,
	engineEnabled bool, interval time.Duration, ctx context.Context) error {

	*execGuard = cluster.NewExecutionGuard(pgStoreDB(store))
	if engineEnabled {
		log.Info("execution fencing enabled", "lease_ttl", serveOptClusterExecLeaseTTL)
	}
	if interval > 0 {
		*takeoverLoop = takeover.NewLoop(clusterMgr, *execGuard, store, nodeID, interval)
		if err := (*takeoverLoop).Start(ctx); err != nil {
			return fmt.Errorf("start takeover loop: %w", err)
		}
		log.Info("failover takeover loop enabled (leader-only)",
			"interval", interval, "lease_ttl", serveOptClusterExecLeaseTTL)
	} else {
		log.Info("failover takeover loop disabled (--cluster-takeover-interval<=0); execution fencing remains active")
	}
	return nil
}

// startDispatchAndWorkerLoops wires up the two cluster-dispatch loops
// (design-cluster-dispatch.md): the leader-only dispatch loop that assigns
// approved runs to idle workers, and the per-node worker loop that executes
// the runs assigned to this node. Both require cluster mode and the
// execution engine; when either is disabled the loops are simply not started
// and the single-node apply path is untouched.
func startDispatchAndWorkerLoops(dispatchLoop **dispatch.Loop, workerLoop **dispatch.WorkerLoop,
	clusterMgr *cluster.ClusterManager, store state.Store, changeSvc interface {
		ApplyChange(ctx context.Context, req *pb.ApplyChangeRequest) (*pb.ApplyResponse, error)
		RetryChange(ctx context.Context, req *pb.RetryRequest) (*pb.Change, error)
	}, nodeID string, engineEnabled bool, interval time.Duration, capacity int, claimTimeout time.Duration, ctx context.Context) error {

	if !engineEnabled {
		return nil
	}
	// The sweep is leader-only and dereferences clusterMgr; in single-node mode
	// it is nil, so starting the loop here nil-panics on the first tick.
	if clusterMgr == nil {
		log.Info("cross-node dispatch loops not started: single-node mode (run with --cluster to enable)")
		return nil
	}
	if interval > 0 {
		*dispatchLoop = dispatch.NewLoop(clusterMgr, store, nodeID, interval, capacity, claimTimeout)
		if err := (*dispatchLoop).Start(ctx); err != nil {
			return fmt.Errorf("start dispatch loop: %w", err)
		}
		log.Info("cross-node dispatch loop enabled (leader-only)",
			"interval", interval, "worker_capacity", capacity, "claim_timeout", claimTimeout)
	} else {
		log.Info("cross-node dispatch loop disabled (--cluster-dispatch-interval<=0)")
	}

	*workerLoop = dispatch.NewWorkerLoop(store, &grpcChangeExecutor{svc: changeSvc, store: store}, nodeID, 2*time.Second)
	if err := (*workerLoop).Start(ctx); err != nil {
		return fmt.Errorf("start dispatch worker loop: %w", err)
	}
	log.Info("dispatch worker loop enabled", "node_id", nodeID, "interval", 2*time.Second)
	return nil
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

// buildServeChatOpsBots constructs and starts the configured webhook bots.
// Validation is fail-closed and names the offending bot: a bot silently
// skipped at boot would look like a working mirror that never delivers.
// Returns a manager with at least one registered, started bot.
func buildServeChatOpsBots(cfg config.ChatOpsConfig) (*chatops.BotManager, error) {
	if len(cfg.Bots) == 0 {
		return nil, fmt.Errorf("notify.chatops.enabled=true requires at least one bot (platform + name + webhook_url)")
	}
	mgr := chatops.NewBotManager()
	for i, b := range cfg.Bots {
		label := b.Name
		if label == "" {
			label = fmt.Sprintf("bots[%d]", i)
		}
		if b.Name == "" || b.WebhookURL == "" {
			return nil, fmt.Errorf("notify.chatops bot %q: name and webhook_url are required", label)
		}
		var (
			bot chatops.Bot
			err error
		)
		// One vocabulary for the platform field: the CLI's --platform and the
		// config path both go through chatops.ParsePlatform, so "lark",
		// "dingding", "dd", "Feishu" and " feishu " mean the same thing on
		// both paths. Before this, the config path switched on the raw
		// string and accepted only three exact spellings — the aliases the
		// CLI had always accepted were unreachable from a config file, and
		// the refusal message listed a hand-written platform list that
		// nothing compared against the adapters.
		platform, perr := chatops.ParsePlatform(b.Platform)
		if perr != nil {
			return nil, fmt.Errorf("notify.chatops bot %q: unknown platform %q (supported: %s)",
				label, b.Platform, strings.Join(chatops.PlatformSpellings(), ", "))
		}
		switch platform {
		case chatops.PlatformSlack:
			bot, err = chatops.NewSlackBot(chatops.SlackConfig{
				Name: b.Name, WebhookURL: b.WebhookURL, Secret: b.Secret, Timeout: b.Timeout,
			}, mgr.Router())
		case chatops.PlatformDingtalk:
			bot, err = chatops.NewDingtalkBot(chatops.DingtalkConfig{
				Name: b.Name, WebhookURL: b.WebhookURL, Secret: b.Secret, Timeout: b.Timeout,
			}, mgr.Router())
		case chatops.PlatformFeishu:
			bot, err = chatops.NewFeishuBot(chatops.FeishuConfig{
				Name: b.Name, WebhookURL: b.WebhookURL, Secret: b.Secret, Timeout: b.Timeout,
			}, mgr.Router())
		default:
			// Unreachable while chatops.SupportedPlatforms() and this switch
			// agree; the guard in cmd/levee/cmd_serve_chatops_test.go walks
			// every supported platform through this function, so adding a
			// platform without a branch here turns that guard red.
			return nil, fmt.Errorf("notify.chatops bot %q: platform %q has no adapter", label, platform)
		}
		if err != nil {
			return nil, fmt.Errorf("notify.chatops bot %q: %w", label, err)
		}
		if err := mgr.Register(bot); err != nil {
			return nil, fmt.Errorf("notify.chatops bot %q: %w", label, err)
		}
	}
	if err := mgr.StartAll(context.Background()); err != nil {
		return nil, fmt.Errorf("notify.chatops: start bots: %w", err)
	}
	return mgr, nil
}

// serveServices bundles the in-process service implementations the daemon
// (gRPC server + REST gateway) shares.
type serveServices struct {
	changeSvc   *grpc.ChangeService
	templateSvc *grpc.TemplateService
	targetSvc   *grpc.TargetService
	auditSvc    *grpc.AuditService
	systemSvc   *grpc.SystemService
	// inventorySvc is built here rather than at its registration site so that
	// "every service the process serves carries the policy" is a property of
	// this one function — and of one test.
	inventorySvc *grpc.InventoryService
	// agentSvc is the agent-registry RPC (see internal/grpc/agent_service.go).
	// It is built here for the same reason as inventorySvc: the policy wiring of
	// every served service is one function's job. Nil means the served store
	// cannot persist agents, and RegisterExtraServices then installs the
	// Unimplemented stub rather than a registry that looks empty.
	agentSvc   pb.AgentServiceServer
	alertSvc   *grpc.AlertService
	diagSvc    *grpc.DiagnosisService
	convSvc    *grpc.ConversationService
	convEngine *conversation.ConversationEngine
	mobileSvc  *approval.MobileApprovalService
	// feedbackLearner owns candidate knowledge; handed back so the REST
	// gateway can expose human curation without constructing a second
	// learner over the same feedback.json.
	feedbackLearner *feedback.FeedbackLearner
	// gateSvc is the ad-hoc gate verification service (POST
	// /gates/verify); nil when the execution engine is not wired.
	gateSvc *grpc.GateService
	// approvalSvc is THE approval service the change service decides over.
	// It is handed back so the ChatOps inbound path records decisions
	// through the same instance — and therefore through the same
	// DecisionObserver fan-out (the room sees "1/2 approved") — instead of
	// a second service over the same store, which would decide without
	// anyone being told.
	approvalSvc *approval.Service
	// authzSvc is the loaded policy authorizer, handed back so runServe can
	// reconcile configured credentials against the registry (it is the only
	// place that sees both).
	authzSvc *authz.Authorizer
	// notifyMgr is the serving notification manager, handed back for the
	// same reason as authzSvc: runServe needs it where buildServeServices
	// cannot reach — the drift scheduler's detector alert sink. Nil unless
	// a notify channel is enabled.
	notifyMgr *notify.NotificationManager
	// chatOpsMgr carries the started ChatOps bots (nil unless
	// notify.chatops.enabled) so runServe's shutdown path can stop them.
	chatOpsMgr *chatops.BotManager
}

// buildEngineServeOptions assembles the wiring.Option set for the execution
// engine. Split out of buildServeServices, whose cyclomatic complexity had
// outgrown the lint budget: the behaviour here is the same code, but an
// enabled-but-unusable notify.webhook channel now comes back as an error so the
// caller can refuse the boot instead of installing a channel that never delivers.
// resolveGatePrometheusURL resolves the Prometheus HTTP base URL
// the slo verification gates query. The explicit CLI flag
// --engine-gate-prometheus wins; when it is empty the
// verify.prometheus_url config key is the fallback. Both empty
// yields the empty string, which keeps slo gates fail-closed.
func resolveGatePrometheusURL(flagURL, configURL string) string {
	if flagURL != "" {
		return flagURL
	}
	return configURL
}

func buildEngineServeOptions(cfg *config.Config, store state.Store,
	credResolver *serveCredentialResolver, execGuard *cluster.ExecutionGuard,
	approvalSvc *approval.Service, notifyMgr *notify.NotificationManager) ([]wiring.Option, error) {
	var opts []wiring.Option
	if credResolver != nil {
		opts = append(opts, wiring.WithCredentialResolver(credResolver))
		log.Info("execution engine enabled with credential resolution for target channels")
	} else {
		log.Warn("execution engine enabled WITHOUT LEVEE_MASTER_PASSWORD: channels will dial targets without credentials")
	}
	if serveOptEngineMaxParallel > 0 {
		opts = append(opts, wiring.WithMaxParallelRuns(serveOptEngineMaxParallel))
	}
	// lock.ttl bounds a held target lock; the per-run runner renews the
	// lease at TTL/3, so the TTL is the crash-safety bound, not the hold
	// duration. The config default (5m) matches the engine's previous
	// hardcoded DefaultLockTTL, so wiring it changes no default behaviour.
	opts = append(opts, wiring.WithLockTTL(cfg.Lock.TTL))
	gatePrometheusURL := resolveGatePrometheusURL(serveOptEngineGatePrometheus, cfg.Verify.PrometheusURL)
	if gatePrometheusURL != "" {
		opts = append(opts, wiring.WithGatePrometheusURL(gatePrometheusURL))
		log.Info("execution engine slo gates will query Prometheus", "url", gatePrometheusURL)
	} else {
		log.Info("execution engine slo gates have no Prometheus URL: declared slo gates fail closed")
	}
	// Plugin gates (second execution surface): resolve declared plugin names
	// against the deployment's registry. A missing registry file means no
	// plugin checks can run; declared plugin gates fail closed at plan time
	// with the resolver present but empty (the resolver itself returns the
	// named reason at check time).
	opts = append(opts, wiring.WithGatePluginResolver(pluginGateResolverFromRegistry(cfg)))
	registryExists, registryErr := pluginRegistryExists(cfg)
	if registryErr != nil {
		return nil, fmt.Errorf("serve: plugin gate registry: %w", registryErr)
	}
	if !registryExists {
		log.Warn("execution engine plugin gates have no registry: declared plugin gates will fail at check time with the registry reason", "registry", pluginRegistryPath(cfg))
	} else {
		log.Info("execution engine plugin gates will resolve plugin names against the registry", "registry", pluginRegistryPath(cfg))
	}
	if serveOptEngineSnapshotDir != "" {
		opts = append(opts, wiring.WithSnapshotDir(serveOptEngineSnapshotDir))
		log.Info("execution engine snapshot capture enabled; strategy-snapshot steps capture target files pre-apply and restore on rollback", "dir", serveOptEngineSnapshotDir)
	} else {
		log.Warn("execution engine snapshot dir not set; plans declaring strategy-snapshot will be rejected before apply")
	}
	// Outbound notification transport for rollback grading (notify.webhook).
	// The manager is built by buildServeServices to keep one object shared
	// with the run lifecycle mirror; with no channel configured it is nil and
	// newRunNotifySink stays nil — the honest no-transport path.
	if notifyMgr != nil {
		opts = append(opts, wiring.WithNotificationManager(notifyMgr))
	}
	// The change calendar rides on the same database handle as the run
	// records: `levee calendar freeze` writes to the database its own
	// configuration names, and the gates in internal/wiring read the handle
	// opened here. Failing to open it is logged as the hole it leaves,
	// because a server that plans happily while its operator believes
	// freezes are enforced is worse than one that says it cannot check.
	// buildServeServices has no request context, so this uses a background
	// one: two reads at process start, nothing to cancel.
	calCtx := context.Background()
	if cal, calErr := calendarFor(calCtx, store); calErr != nil {
		log.Warn("serve: change calendar UNAVAILABLE — freeze periods will not block plan or apply",
			"error", calErr)
	} else {
		opts = append(opts, wiring.WithChangeCalendar(cal))
		log.Info("serve: change calendar wired — freeze periods refuse plan and apply for covered targets",
			"driver", state.StoreDriver(store), "location", cfg.Database.StoreLocation())
		// An empty table is not evidence that nobody declared a freeze: the
		// CLI writes to whatever database *its* --config names, so a
		// mismatched config leaves this server enforcing nothing while an
		// operator holds a list of freeze periods. Say so at startup instead
		// of letting the gate look enforced.
		if windows, lerr := cal.ListWindows(calCtx, calendar.WindowFilter{}); lerr == nil && len(windows) == 0 {
			log.Warn("serve: change calendar has no windows in this database — a freeze created by `levee calendar freeze` "+
				"under a different --config lands in another database and will not be enforced here",
				"location", cfg.Database.StoreLocation())
		}
	}
	if execGuard != nil {
		// Cluster mode: executions are fenced by run_execution leases.
		// Begin failure refuses the run outright (no invisible
		// takeover candidates) and losing the lease mid-flight stops
		// the executor without rolling back.
		opts = append(opts,
			wiring.WithExecutionGuard(clusterExecGuardAdapter{g: execGuard}, serveOptNodeID),
			wiring.WithExecLeaseTTL(serveOptClusterExecLeaseTTL))
	}
	// Human gates get a transport. Without one the engine refuses to plan or run
	// any workflow declaring `human` (fail-closed), so installing it here is what
	// makes such workflows usable at all. The decision surface is `levee gate
	// approve|reject <run> <gate>`, whose record is isolated from the change
	// approval chain (see approval.GateApprover).
	if approvalSvc != nil {
		opts = append(opts, wiring.WithGateApprover(approval.NewGateApprover(approvalSvc)))
	}
	// Installed module plugins' action classification joins the plan-time
	// irreversibility gate: a declared destructive action is refused unless the
	// workflow lists the pair in allow_irreversible, and an unclassified action
	// is judged irreversible — the same judgement a built-in `pkg.remove` gets.
	// Read from the registry (a stable install-time fact), never by executing a
	// plugin; a present-but-unreadable registry refuses the boot rather than
	// quietly judging plugin steps reversible.
	pluginPolicy, policyErr := declaredPluginActionPolicy(context.Background(), cfg)
	if policyErr != nil {
		return nil, policyErr
	}
	if !pluginPolicy.IsEmpty() {
		opts = append(opts, wiring.WithPluginActionPolicy(pluginPolicy))
		log.Info("serve: plugin action classification wired into the plan-time irreversibility gate",
			"destructive", len(pluginPolicy.Destructive()),
			"reversible", len(pluginPolicy.Reversible()),
			"modules", len(pluginPolicy.Modules()))
	}
	// executor.* knobs: three-tier new-connection throttling plus the
	// in-batch concurrency default/ceiling. The limiter's acquire wait
	// is unbounded (timeout 0) so back-pressure, not rejection, is the
	// failure mode; the caller's ctx still bounds the wait.
	opts = append(opts, wiring.WithExecutorTuning(
		channel.NewLimiter(
			cfg.Executor.RateLimit.Global,
			cfg.Executor.RateLimit.PerChannel,
			cfg.Executor.RateLimit.PerTarget,
			0,
		),
		cfg.Executor.DefaultConcurrency,
		cfg.Executor.MaxConcurrency))
	// executor.connect_timeout / executor.exec_timeout bound one
	// dial and one module execution respectively. Zero leaves
	// that context unbounded (the pre-wiring behaviour).
	opts = append(opts, wiring.WithExecutorTimeouts(
		cfg.Executor.ConnectTimeout,
		cfg.Executor.ExecTimeout))
	return opts, nil
}

// loadAlertSources reads alert-sources.yaml and announces whether ingress
// identity is configured. A missing file is the normal unconfigured state (no
// error); a malformed one is a startup error. Kept out of buildServeServices,
// whose cyclomatic complexity is already at the lint budget.
func loadAlertSources(dataDir string) (*alert.SourceRegistry, error) {
	sources, err := alert.LoadSources(dataDir)
	if err != nil {
		return nil, fmt.Errorf("load alert sources: %w", err)
	}
	if sources.Configured() {
		log.Info("alert ingress identity enabled: ReceiveAlert requires a registered per-source credential",
			"sources", len(sources.Names()))
	}
	return sources, nil
}

// installRunEventSinks wires the run lifecycle funnel's consumers: the chat
// room projection and the full webhook mirror. Either may be nil, and
// CombineRunEventSinks returns nil when both are, which leaves the decorator
// inert (the pre-funnel behaviour). Kept out of buildServeServices, whose
// cyclomatic complexity is already at the lint budget.
func installRunEventSinks(runEvents *wiring.RunEventStore, chatOpsBridge *chatopsbridge.ApprovalBridge, notifyMgr *notify.NotificationManager) {
	var sinks []wiring.RunEventSink
	if chatOpsBridge != nil {
		sinks = append(sinks, chatOpsBridge.OnRunTransition)
	}
	if notifyMgr != nil {
		sinks = append(sinks, notify.NewRunLifecycleMirror(notifyMgr, webhookChannelName).OnTransition)
		log.Info("webhook run lifecycle mirror enabled", "channel", webhookChannelName)
	}
	runEvents.SetSink(wiring.CombineRunEventSinks(sinks...))
}

// announceApprovalExpiry fans one settled approval expiry out to every mirror
// and leaves the trace row on the run timeline. The nil checks live here rather
// than inline in buildServeServices: that function sits on its cyclomatic
// budget (gocyclo fails above 30) and each mirror costs a branch.
func announceApprovalExpiry(ctx context.Context, store state.Store, chatOps *chatopsbridge.ApprovalBridge, itsm *jira.ApprovalBridge, a *approval.Approval) {
	if chatOps != nil {
		chatOps.OnApprovalExpired(a)
	}
	// The Jira mirror gets the same moment: an ITSM record that still shows an
	// open approval issue after the timeout has passed is a lie the room does
	// not tell.
	if itsm != nil {
		itsm.OnApprovalExpired(a)
	}
	if err := store.CreateTrace(ctx, &state.Trace{
		ID:        newID("trc-"),
		RunID:     a.RunID,
		Event:     "approval_expired",
		Actor:     "approval-sweeper",
		Timestamp: time.Now().UTC(),
	}); err != nil {
		log.Warn("approval expiry: trace write failed", "approval_id", a.ID, "error", err)
	}
}

// buildServeServices constructs the in-process service implementations,
// mirroring the CLI code paths. Split out of runServe; behaviour unchanged.
// execGuard is non-nil only in cluster mode: it attaches the execution
// fencing to the engine so cluster-mode executions register leases and
// every write is epoch-checked.
// ctx drives the background loops this function starts (the approval expiry
// sweeper); it is serve's lifecycle context so a shutdown also stops them.
// buildServeCredentialResolver wires the encrypted credential store behind
// LEVEE_MASTER_PASSWORD, extracted from buildServeServices for the gocyclo gate
// (same extraction round as loadTargetOwnershipRegistry). Its three-branch
// shape (no password / store failed / ok) is one concern with three log
// outcomes, and each outcome is an operator-facing sentence rather than a
// decision the caller acts on: nil simply means "probe unauthenticated", which
// is the documented serve-mode limitation.
func buildServeCredentialResolver(store state.Store, encryption string) *serveCredentialResolver {
	mp := os.Getenv("LEVEE_MASTER_PASSWORD")
	if mp == "" {
		log.Info("LEVEE_MASTER_PASSWORD not set; target checks will probe without credentials " +
			"(no resolver configured)")
		return nil
	}
	credStore, err := credential.NewCredentialStoreWithAlgorithm(store, mp, encryption)
	if err != nil {
		log.Warn("credential store unavailable; target checks will probe without credentials",
			"error", err)
		return nil
	}
	log.Info("target checks will resolve stored credentials for probes")
	return &serveCredentialResolver{store: credStore}
}

// loadTargetOwnershipRegistry reads the platform-side host-ownership facts
// (target-ownership.yaml), extracted from buildServeServices for the same
// reason #190 pulled buildServeServices' complexity back under the gocyclo
// gate: the loading-and-log block is one concern with its own error shape, and
// inlining it here put the function back over 30.
//
// Missing file is normal (labels-only behaviour); a broken one refuses startup,
// like the matrix and policies. A configured registry is announced with its
// size so an operator can see the fact source took effect.
func loadTargetOwnershipRegistry(cfg *config.Config, store state.Store) (*inventory.OwnershipRegistry, error) {
	reg, err := inventory.LoadOwnership(cfg.Server.DataDir)
	if err != nil {
		return nil, fmt.Errorf("load target ownership: %w", err)
	}
	if reg.Configured() {
		log.Info("target ownership registry loaded", "hosts", len(reg.Hostnames()))
		// The audit keeps the registry from drifting away from the rows it
		// governs: policy resolves the REGISTRY, but the console's target
		// table still SHOWS labels — a row saying "dev" under a registry fact
		// of "prod" is a lie the operator can see. One WARN per conflict, or
		// one aggregate line when there are many.
		if rows, lerr := store.ListTargets(context.Background(), state.TargetFilter{}); lerr == nil {
			conflicts := inventory.LabelConflicts(reg, rows)
			switch len(conflicts) {
			case 0:
				log.Info("target ownership registry consistent with inventory labels")
			case 1:
				c := conflicts[0]
				log.Warn("target ownership registry conflicts with inventory label (policy uses the registry; relabel the row or fix the file)",
					"host", c.Hostname, "registry_env", c.RegistryEnv, "label_env", c.LabelEnv)
			default:
				hosts := make([]string, 0, len(conflicts))
				for _, c := range conflicts {
					hosts = append(hosts, c.Hostname+"("+c.LabelEnv+"->"+c.RegistryEnv+")")
				}
				log.Warn("target ownership registry conflicts with inventory labels (policy uses the registry; relabel the rows or fix the file)",
					"count", len(conflicts), "hosts", hosts)
			}
		}
	}
	return reg, nil
}

// armSystemPartition wires the disconnect-policy probe into the status surface
// (disconnect policy Q3). It is a function of its own so buildServeServices
// does not grow another branch — that function already sits at the
// cyclomatic-complexity ceiling, and the guard that keeps it there is a
// signal, not an obstacle to route around silently.
func armSystemPartition(systemSvc *grpc.SystemService, checker *partition.Checker) {
	if checker == nil {
		return
	}
	systemSvc.WithPartitionChecker(checker)
}

func buildServeServices(ctx context.Context, store state.Store, runEvents *wiring.RunEventStore,
	cfg *config.Config, execGuard *cluster.ExecutionGuard) (serveServices, error) {
	// The run lifecycle funnel arrives pre-built (runServe constructs it
	// before the background loops so the takeover loop crosses the same
	// seam; see the rationale there). Every service below receives the
	// store the caller passed, which is already funnel-wrapped, so
	// whatever writes a run status (apply, retry, takeover, pause, CLI) —
	// the transition crosses one seam. The sink is installed later, once
	// the ChatOps bridge exists (a nil sink drops events: the decorator is
	// inert until then, and in deployments without chatops entirely).
	// Credential store first: the engine (when enabled) and target probing
	// share the encrypted store backed by LEVEE_MASTER_PASSWORD. Without it
	// the resolver stays nil (disabled): CheckTarget probes unauthenticated
	// and engine channels dial targets without credentials. Documented
	// limitation: serve mode has no other master-password source today —
	// there is no --master-password flag or keyfile mechanism to wire instead.
	credResolver := buildServeCredentialResolver(store, cfg.Credential.Encryption)

	// Approval service over the same store: PlanChange kicks off the
	// approval chain (R4 risk-tiered routing; see ChangeService.
	// kickoffApproval) and ApproveChange/RejectChange then find real
	// pending records. Before this wiring those RPCs only ever saw
	// manually seeded rows. Built before the engine because the engine's
	// human-gate transport reads the same service. Its DecisionGuard is
	// installed further down, where the policy authorizer is loaded —
	// until then votes are roster-judged only (the historical posture).
	approvalSvc := approval.NewService(newApprovalStoreAdapter(store))

	// ChatOps bots (notify.chatops.*, disabled by default) are built BEFORE the
	// engine because the gate-verdict broadcast is an engine construction
	// option, not a post-hoc setter: a verdict only ever arrives during a run,
	// and "which sink is installed" is fixed when the runner is constructed per
	// change. Building here also keeps one object for both mirrors — the same
	// bridge projects approval lifecycle events (installed below, once
	// changeSvc exists) and gate verdicts (passed into the engine opts).
	//
	// Disabled installs nothing and leaves both nil, which every consumer below
	// treats as "announce nothing" — see chatopsbridge.OnGateVerdict's guards.
	var chatOpsMgr *chatops.BotManager
	var chatOpsBridge *chatopsbridge.ApprovalBridge
	if cfg.Notify.ChatOps.Enabled {
		mgr, cerr := buildServeChatOpsBots(cfg.Notify.ChatOps)
		if cerr != nil {
			return serveServices{}, cerr
		}
		chatOpsMgr, chatOpsBridge = mgr, chatopsbridge.NewApprovalBridge(mgr)
	}

	// Outbound notification transport (notify.webhook) is built here rather
	// than inside the engine options: two consumers need the same manager —
	// the engine's rollback grader and the run lifecycle mirror below. An
	// enabled-but-unusable webhook refuses the boot (same rule as
	// notify.chatops.*); disabled leaves it nil.
	notifyMgr, notifyErr := buildServeNotifyManager(cfg.Notify)
	if notifyErr != nil {
		return serveServices{}, notifyErr
	}

	// Notifier plugins (the plugin system's first engine consumption
	// point): every ENABLED plugin of type "notify" in the registry joins
	// the same manager, so run lifecycle, drift alerts and rollback grades
	// reach operator-installed channels exactly as they reach the webhook.
	// The registry file being absent is the unconfigured state; a present
	// but unusable channel refuses the boot, same as the webhook.
	// Plugin execution surfaces active at boot: enabled notifier plugins join
	// the notification manager (run lifecycle, drift alerts and rollback
	// grades reach operator-installed channels exactly as they reach the
	// webhook), and enabled module plugins join the process-wide executor, so
	// a step whose `module:` names the plugin dispatches to it. One call
	// because this function's cyclomatic budget is already spent. Absent
	// registry = unconfigured; a present-but-unusable plugin refuses the boot.
	notifyMgr, pnErr := installPluginExecutionSurfaces(ctx, cfg, notifyMgr)
	if pnErr != nil {
		return serveServices{}, pnErr
	}

	// Execution engine (--engine-enabled, off by default). When wired, the
	// ChangeService gains real plan generation (persisted plan artifacts)
	// and apply execution via internal/wiring; when nil, ApplyChange keeps
	// refusing with FailedPrecondition ("status-only mode") instead of
	// pretending to execute.
	var engine *grpc.EngineAdapter
	var eng *wiring.Engine
	if serveOptEngineEnabled {
		opts, optsErr := buildEngineServeOptions(cfg, store, credResolver, execGuard, approvalSvc, notifyMgr)
		if optsErr != nil {
			return serveServices{}, optsErr
		}
		if chatOpsBridge != nil {
			opts = append(opts, wiring.WithGateObserver(chatOpsBridge.OnGateVerdict))
		}
		eng = wiring.NewEngine(store, opts...)
		engine = eng.Adapter()
		log.Info("serve: execution engine wired (--engine-enabled); PlanChange generates persisted plans and ApplyChange executes approved changes")
	} else {
		// The wording matters: "Plan/approve remain fully functional"
		// described a deployment where plan returns an EMPTY plan and
		// approve answers 412, so the console's plan button looks broken
		// rather than disabled. Say what works and what does not.
		log.Info("serve: execution engine NOT wired (--engine-enabled=false): read paths (changes, details, audit log, ticket, inventory) work; " +
			"plan has no engine to generate an execution plan and approve therefore cannot start — start with --engine-enabled for the full plan→approve→apply path")
		warnNotifyTransportWithoutEngine(cfg)
	}

	// Outbound ITSM Jira mirror (notify.jira.*): decision comments and
	// kickoff issues keep the org's change record where ITSM lives.
	// Disabled (the default) keeps everything a no-op; enabled requires
	// url/project/token, else wiring fails loudly.
	jiraBridge := jira.NewApprovalBridge(cfg.Notify.Jira)
	if cfg.Notify.Jira.Enabled {
		if cfg.Notify.Jira.URL == "" || cfg.Notify.Jira.ProjectKey == "" || cfg.Notify.Jira.APIToken == "" {
			return serveServices{}, fmt.Errorf("notify.jira.enabled=true requires url, project_key and api_token (or LEVEE_NOTIFY_JIRA_API_TOKEN)")
		}
		approvalSvc.WithDecisionObserver(jiraBridge.OnDecision)
		log.Info("jira approval mirror enabled",
			"url", cfg.Notify.Jira.URL, "project", cfg.Notify.Jira.ProjectKey)
	}

	changeSvc := grpc.NewChangeService(store, engine, approvalSvc, nil)
	// Disconnect policy (docs/design-disconnect-policy.md): Q1 = A 全拒 for new
	// apply/approval, Q3 = the read-only whitelist carries a partition marker.
	// Both are wired only for the driver the policy is about: a partitioned node
	// is a node that lost the shared database, which is the PostgreSQL cluster
	// store. Single-node SQLite has no database to lose — its store is a local
	// file — so it gains no checker and behaves exactly as before.
	//
	// Underlying() unwraps the multi-tenant decorator: the Pinger lives on the
	// concrete store, and a tenant wrapper must not hide it (the same reason
	// StoreDriver unwraps before naming the driver).
	var partitionChecker *partition.Checker
	if state.StoreDriver(store) == state.DriverPostgres {
		if p, ok := state.Underlying(store).(partition.Pinger); ok {
			partitionChecker = partition.NewChecker(p, partition.DefaultTimeout)
			changeSvc.WithPartitionChecker(partitionChecker)
			log.Info("disconnect policy armed: new apply/approval fail closed while the database is unreachable")
		} else {
			log.Warn("cluster store does not answer a liveness probe; disconnect policy NOT armed")
		}
	}
	if jiraBridge != nil {
		changeSvc.WithApprovalCreateObserver(jiraBridge.OnApprovalCreated)
	}

	// ChatOps approval mirror: approval lifecycle events are projected onto
	// Slack / DingTalk / Feishu webhook bots, so approvers see the ask where
	// they already work. The bots themselves were built above (the engine
	// needed one of their hooks at construction time); this is where the two
	// service-side observers attach, because changeSvc did not exist yet.
	// Disabled (the default) installs nothing. The observer slots are fan-out,
	// so this composes with the Jira mirror instead of displacing it. Bots are
	// started by buildServeChatOpsBots (their event channels drop events while
	// unstarted) and stopped by runServe's shutdown path via the manager carried
	// back in serveServices.
	if chatOpsBridge != nil {
		approvalSvc.WithDecisionObserver(chatOpsBridge.OnDecision)
		changeSvc.WithApprovalCreateObserver(chatOpsBridge.OnApprovalCreated)
		log.Info("chatops approval mirror enabled", "bots", chatOpsMgr.Names())
	}

	// Run lifecycle fan-out: the chat room gets the three named moments
	// (chatOpsBridge), the webhook mirror gets the full stream including the
	// intermediate hops the room stays silent on.
	installRunEventSinks(runEvents, chatOpsBridge, notifyMgr)

	// Approval expiry sweep: the driver CheckExpiry never had (see
	// internal/approval/expiry.go). Every sweep settles timed-out pending
	// approvals durably, then announces them (chat card + a trace row on
	// the run timeline, so the console shows WHY a change stopped moving).
	// Runs regardless of chatops: expiry is governance, the card is a
	// courtesy. The interval comes from approval.expiry_sweep_interval
	// (<= 0 disables the sweep entirely, documented in the config).
	expirySweeper := approval.NewExpirySweeper(approvalSvc, cfg.Approval.ExpirySweepInterval,
		func(ctx context.Context, expired []approval.Approval) {
			for _, a := range expired {
				announceApprovalExpiry(ctx, store, chatOpsBridge, jiraBridge, &a)
			}
		})
	go expirySweeper.Run(ctx)

	// Audit retention sweep: audit.retention_days was a declared
	// but unconsumed knob (d11). The sweeper exports audit rows
	// older than the floor to an append-only JSONL archive under
	// <dataDir>/audit-archive/ and records a retention_archive
	// action. It never deletes live rows: the audit table is WORM
	// and hash-chained, and the tender's M-02 requirement is a
	// retention FLOOR (>= 6 months) that retaining every row
	// satisfies. The interval comes from audit.retention_sweep_interval
	// (<= 0 disables the sweep entirely).
	retentionSweeper := audit.NewRetentionSweeper(store,
		filepath.Join(cfg.Server.DataDir, "audit-archive", "audit-archive.jsonl"),
		cfg.Audit.RetentionDays, cfg.Audit.RetentionSweepInterval)
	go retentionSweeper.Run(ctx)

	// The three-tier approval timeouts become the kickoff record's real
	// expiry: standard → standard_timeout, high → high_timeout, emergency →
	// emergency_supplement (the config comments' documented semantics, now
	// enforceable through the sweeper above). Without this resolver the
	// kickoff keeps its legacy hardcoded 24h (see ChangeService).
	changeSvc.WithApprovalExpiryResolver(approvalExpiryResolverFromConfig(cfg))

	// OpsMesh platform integration (opsmesh.*): the outcome of ALERT-DRIVEN
	// fixes is reported back so the platform can close its alert and train
	// its recommendation engine (docs/opsmesh-integration-design.md §6.2).
	// Disabled (the default) installs nothing; enabled requires base_url,
	// else the boot fails loudly.
	if cfg.OpsMesh.Enabled {
		if cfg.OpsMesh.BaseURL == "" {
			return serveServices{}, fmt.Errorf("opsmesh.enabled=true requires base_url")
		}
		var httpClient *http.Client
		if cfg.OpsMesh.Timeout > 0 {
			httpClient = &http.Client{Timeout: cfg.OpsMesh.Timeout}
		}
		changeSvc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{
			BaseURL:    cfg.OpsMesh.BaseURL,
			APIKey:     cfg.OpsMesh.APIKey,
			HTTPClient: httpClient,
		}))
		log.Info("opsmesh result reporting enabled", "base_url", cfg.OpsMesh.BaseURL)
	}

	// Bulk pause/resume authorization. The API used to bypass whatever
	// grant list `levee pause all` honours, so configuring permissions
	// changed nothing over the wire. With no grants configured the actions
	// stay open on purpose — bulk pause is an incident mitigation, and
	// losing it to a config key nobody ever wrote would trade a governance
	// gap for an outage — but the posture is announced, because a silent
	// gap is exactly what made this a finding.
	if len(cfg.Permission.BulkGrants) > 0 {
		bulkAuth := pause.NewSimplePermissionChecker(cfg.Permission.BulkGrants)
		bulkAuth.SetDenyRecorder(pause.NewDenialAuditRecorder(store))
		changeSvc.WithBulkPauseAuthorizer(bulkAuth)
		log.Info("bulk pause/resume authorization enabled",
			"granted_actors", len(cfg.Permission.BulkGrants))
	} else {
		log.Warn("bulk pause/resume authorization is NOT configured: every authenticated caller may pause or resume ALL changes; set permission.bulk_grants to restrict",
			"permissions", pause.PermissionPauseAll+"/"+pause.PermissionResumeAll)
	}
	// Change-scoped policy authorisation (plan / apply / rollback / approve /
	// reject) plus the fleet surfaces (inventory, template library, audit
	// trail, system) — see internal/grpc/resource_authz.go for the posture each
	// RPC gets. Different posture from the bulk grant list above: a policy that
	// exists but cannot be parsed stops startup, because silently degrading to
	// "not enforced" would leave an operator believing a policy is active. An
	// absent policy is not an error — it is announced instead.
	authzSvc, err := authz.Load(cfg.Server.DataDir, cfg.Permission.DefaultEnv)
	if err != nil {
		return serveServices{}, fmt.Errorf("load authorization policy: %w", err)
	}
	// SA-007: a refusal is persisted, not only returned. Without this the
	// authorizer still refuses correctly — and the refusal exists nowhere but
	// in the client's error message, which the client may simply drop. Same
	// recorder the bulk pause checker above installs, so both paths write the
	// same audit row; installed here because this is the one place the serving
	// process builds the authorizer (cmd/levee/serve_authz_recorder_test.go
	// pins that this line stays next to the Load call).
	authzSvc = authzSvc.WithDenialRecorder(audit.NewDenialRecorder(store))
	changeSvc.WithAuthorizer(authzSvc)
	// Same registry, same recorder, now on the votes themselves: every
	// approval cast directly against approvalSvc (mobile deep links, and
	// the gRPC path whose own RPC-level check this duplicates as defence in
	// depth) is judged in the change's environment. Unenforced (no matrix)
	// changes nothing: the guard's Decide reports Enforced=false and the
	// vote proceeds.
	approvalSvc.WithDecisionGuard(&grpc.ApprovalDecisionGuard{
		Auth:  authzSvc,
		Store: store,
	})
	if authzSvc.Enforced() {
		log.Info("authorization enabled: change and fleet RPCs enforce the permission matrix",
			"registered_subjects", len(authzSvc.Registered()),
			"default_env", cfg.Permission.DefaultEnv)
	} else {
		log.Warn("authorization is NOT configured: every authenticated caller may apply changes, rewrite inventory and read the audit trail; write permissions.yaml (see `levee team add`) to enforce policy")
	}

	// Ingress identity for alerts (alert-sources.yaml): which monitor may speak,
	// and which environment its alerts belong to. A missing file is the normal
	// unconfigured state — ReceiveAlert keeps its historical
	// authentication-only posture — while a malformed one stops startup rather
	// than silently dropping the credential requirement (same rule as the matrix
	// and policies above).
	alertSources, err := loadAlertSources(cfg.Server.DataDir)
	if err != nil {
		return serveServices{}, err
	}

	// The template service serves the FILE library the CLI writes to. It used
	// to be built with a nil library, which left it with an empty in-memory
	// registry filled only by CreateTemplate RPCs: `levee template create` (the
	// command people actually use) writes files, so a remote list would have
	// answered "no templates" to an operator who had several. Opening the same
	// directory the CLI opens is what makes the remote answer mean the same
	// thing as the local one.
	tmplLib, err := template.NewTemplateLibrary(templateDir(cfg))
	if err != nil {
		return serveServices{}, fmt.Errorf("open template library: %w", err)
	}
	templateSvc := grpc.NewTemplateService(store, tmplLib).WithAuthorizer(authzSvc)
	changeSvc.WithTemplateService(templateSvc)
	targetSvc := grpc.NewTargetService(store, nil).WithAuthorizer(authzSvc)
	if credResolver != nil {
		// Credential-aware probing: CheckTarget probes targets with their
		// stored credentials instead of unauthenticated.
		targetSvc.WithCredentialResolver(credResolver)
	}
	auditSvc := grpc.NewAuditService(store).WithAuthorizer(authzSvc)
	inventorySvc := grpc.NewInventoryService(store).WithAuthorizer(authzSvc)
	systemSvc := grpc.NewSystemService(
		store, cfg, optConfigPath,
		version, commitHash, buildTime, goVersion, time.Now(),
	).WithAuthorizer(authzSvc)
	// Q3: the status surface answers during a partition, but it must carry the
	// marker — a health check that reports zero active runs while the platform
	// cannot see its own runs is a false all-clear.
	armSystemPartition(systemSvc, partitionChecker)
	// The agent registry is the one served store that is deliberately NOT
	// tenant-scoped: an agent record describes a process, not a customer's
	// change, and `agents` has no tenant column. Reading it through the tenant
	// wrapper would make `levee agent list --remote` answer differently
	// depending on whether tenancy happens to be enabled — the way the calendar
	// gate once silently stopped working.
	agentSvc := serveAgentRegistry(slog.Default(), state.Underlying(store), authzSvc)
	// Alert ingestion stays stand-alone here (the AlertService keeps its own
	// bounded ring); run `levee alert serve` for the full gateway with
	// Prometheus/custom adapters. Diagnosis and conversation get real engines
	// so the corresponding RPCs are functional in serve mode instead of
	// returning Unimplemented.
	alertSvc := grpc.NewAlertService(nil, slog.Default()).
		WithAuthorizer(authzSvc).
		WithAlertSources(alertSources)
	diagEngine, diagErr := newServeDiagEngine(cfg)
	if diagErr != nil {
		log.Warn("diagnosis engine unavailable; Diagnose RPC will report Unimplemented", "error", diagErr)
	}
	// The resolver deliberately reads the TENANT-WRAPPED store, unlike
	// agentSvc above: a host outside this caller's tenant resolves to
	// "not known" and Diagnose is refused, which is the safe answer. Handing it
	// `state.Underlying(store)` would resolve the real environment instead — and
	// a caller holding `apply` in dev could then diagnose another tenant's host,
	// because the matrix knows nothing about tenancy and nothing downstream
	// re-checks it. The cost is a refusal message that says the inventory does
	// not know the host when the narrower truth is that it is not yours.
	ownershipReg, oerr := loadTargetOwnershipRegistry(cfg, store)
	if oerr != nil {
		return serveServices{}, oerr
	}
	diagSvc := grpc.NewDiagnosisService(diagEngine, slog.Default()).
		WithAuthorizer(authzSvc).
		WithTargetEnvResolver(grpc.TargetEnvResolver(store, ownershipReg))
	// The WRITE side of the same facts. Reading policy already prefers the
	// registry (the resolver above); without this, a write could still assert an
	// environment the platform says is false, and the gate would judge the
	// claim instead of the machine. Wired here rather than at the construction
	// sites above so the load has exactly one value handed to every consumer —
	// cmd/levee/cmd_serve_ownership_test.go pins that the resolver gets the
	// loader's value, and the same variable feeds these two calls.
	targetSvc.WithOwnershipRegistry(ownershipReg)
	inventorySvc.WithOwnershipRegistry(ownershipReg)
	// Multi-turn LLM reasoning on top of the rule-based diagnosis, when the
	// ai.llm section is enabled. Split out of this function (whose cyclomatic
	// complexity sits at the lint budget) — see installServeDiagnosisReasoner.
	installServeDiagnosisReasoner(diagSvc, cfg)
	kb, feedbackLearner := buildServeKnowledgeBase(cfg, store, changeSvc)
	convEngine, convErr := newServeConvEngine(cfg, changeSvc, kb, diagEngine, alertSvc, diagSvc)
	if convErr != nil {
		return serveServices{}, convErr
	}
	convSvc := grpc.NewConversationService(convEngine, slog.Default()).WithAuthorizer(authzSvc)

	// Mobile approval: wire the deeplink approve/reject endpoints so the
	// REST gateway's /changes/deeplink/* routes work out of the box. The
	// service reuses approvalSvc, so deep-link votes pass the same
	// DecisionGuard (policy matrix) as every other vote when one is loaded.
	mobileSvc, servePushMgr := installServeMobileApproval(approvalSvc, cfg.Server.DataDir)
	wireServeMobileApprovalPush(ctx, changeSvc, mobileSvc, servePushMgr)

	// Ad-hoc gate verification (POST /gates/verify): only meaningful
	// with a live engine (channel dialing + Prometheus URL). Without
	// the engine the gateway leaves the route unmounted (404) — cmd
	// checks against remote targets would have no honest transport.
	var gateSvc *grpc.GateService
	if eng != nil {
		// A cmd check executes a command on a remote host with the
		// platform's stored credentials: it carries the apply
		// permission on the target's environment, like the engine's
		// own dial. Without an authorizer the endpoint keeps the
		// deployment-wide no-policy default every other service uses.
		gateSvc = grpc.NewGateService(store, eng.Dial, resolveGatePrometheusURL(serveOptEngineGatePrometheus, cfg.Verify.PrometheusURL)).
			WithAuthorizer(authzSvc)
	}
	return serveServices{
		changeSvc: changeSvc, templateSvc: templateSvc, targetSvc: targetSvc,
		auditSvc: auditSvc, systemSvc: systemSvc, alertSvc: alertSvc,
		inventorySvc: inventorySvc, agentSvc: agentSvc,
		diagSvc: diagSvc, convSvc: convSvc, convEngine: convEngine, mobileSvc: mobileSvc,
		feedbackLearner: feedbackLearner,
		gateSvc:         gateSvc, authzSvc: authzSvc, chatOpsMgr: chatOpsMgr,
		approvalSvc: approvalSvc, notifyMgr: notifyMgr,
	}, nil
}

// wireServeMobileApprovalPush attaches the "an approval chain was just
// created — tell the approvers" fan-out to the change service. It lives here
// rather than inside installServeMobileApproval because the moment belongs to
// ChangeService.kickoffApproval, not to the service that merely holds the
// push manager: wiring the manager and never calling it was A-3's gap.
//
// No-op when push is not configured. The mobile service would otherwise log
// "push disabled" on every approval instead of once at startup, and a
// deployment without credentials has nothing to notify with.
//
// Extracted from buildServeServices, which sits on its gocyclo budget.
func wireServeMobileApprovalPush(ctx context.Context, changeSvc *grpc.ChangeService, mobileSvc *approval.MobileApprovalService, pushMgr *push.PushManager) {
	if pushMgr == nil {
		return
	}
	changeSvc.WithApprovalCreateObserver(func(a *approval.Approval) {
		_ = mobileSvc.NotifyApprovalRequest(ctx, a)
	})
	log.Info("serve: mobile approval push wired (approval kickoff → approvers' registered devices)")
}

// installServeDiagnosisReasoner wires the LLM reasoning engine onto the
// diagnosis service when ai.llm is configured. A CONVERGED (corroborated)
// reasoning result refines the report; anything else keeps the rule-based
// answer. Extracted from buildServeServices — that function's cyclomatic
// complexity sits at the lint budget, and this block contributes two decision
// points to it.
func installServeDiagnosisReasoner(diagSvc *grpc.DiagnosisService, cfg *config.Config) {
	llmClient := buildServeLLMClient(cfg)
	if llmClient == nil {
		return
	}
	reasoner, err := llm_diag.NewReasoningEngine(llm_diag.ReasoningEngineConfig{LLM: llmClient})
	if err != nil {
		log.Warn("llm_diag engine unavailable; diagnosis stays rule-based", "error", err)
		return
	}
	diagSvc.WithReasoner(reasoner)
	log.Info("diagnosis llm reasoning enabled")
}

// reconcileCredentialsWithRegistry reports configured credentials whose subject
// the registry does not know. Split out of runServe (which sits at the gocyclo
// threshold) and kept next to the other composition-root helpers.
//
// The check exists because such a caller is silently unusable once a matrix is
// configured: every governance action it attempts will be denied, and finding
// that out from the first ticket is too late. The reverse direction — a
// registered subject no credential can authenticate — is not checkable at
// startup, because SSO identities are not enumerable there.
func reconcileCredentialsWithRegistry(a *authz.Authorizer, namedTokens []grpc.TokenIdentity) {
	if a == nil || !a.Enforced() {
		return
	}
	for _, ti := range namedTokens {
		if !a.Knows(ti.Subject) {
			log.Warn("named token authenticates a subject the registry does not know: governance actions by this caller will be denied until `levee user add` registers it",
				"subject", ti.Subject)
		}
	}
}

// buildServeServerOpts assembles the gRPC server options (services, auth,
// TLS) and returns the TLS config alongside them — runServe inspects it for
// the plaintext-traffic warning. Split out of runServe; behaviour unchanged.
func buildServeServerOpts(svcs serveServices, token string, namedTokens []grpc.TokenIdentity, oidcVerifier *auth.Verifier, rateLimiter *rate.Limiter) ([]grpc.Option, *tls.Config, error) {
	serverOpts := []grpc.Option{
		grpc.WithListenAddr(serveOptAddr),
		grpc.WithChangeService(svcs.changeSvc),
		grpc.WithTemplateService(svcs.templateSvc),
		grpc.WithTargetService(svcs.targetSvc),
		grpc.WithAuditService(svcs.auditSvc),
		grpc.WithSystemService(svcs.systemSvc),
	}
	if token != "" {
		serverOpts = append(serverOpts, grpc.WithAuthToken(token))
	}
	if len(namedTokens) > 0 {
		serverOpts = append(serverOpts, grpc.WithAuthTokens(namedTokens))
	}
	// Nil/disabled verifier is a no-op option: AuthTokens.OIDC stays
	// disabled and only static tokens are accepted.
	serverOpts = append(serverOpts, grpc.WithAuthVerifier(oidcVerifier))
	tlsCfg, err := loadTLSConfig(serveOptTLSCert, serveOptTLSKey)
	if err != nil {
		return nil, nil, fmt.Errorf("load tls: %w", err)
	}
	if tlsCfg != nil {
		serverOpts = append(serverOpts, grpc.WithTLS(tlsCfg))
	}
	// Native gRPC port rate limiting, wired after the options
	// above: the composition root passes the SAME token bucket
	// the REST gateway draws from, so --rate-limit is one
	// process-wide budget (0 = defaults, negative = disabled).
	// This closes the bypass where a direct :9090 client
	// skipped the gateway's rate limit.
	serverOpts = append(serverOpts, grpc.WithRateLimiter(rateLimiter))
	return serverOpts, tlsCfg, nil
}

// clusterExecGuardAdapter bridges the cluster package's concrete
// ExecutionGuard to the wiring layer's interface. The wiring layer
// cannot import internal/cluster (it sits below the composition root),
// so the bridge lives here where both sides are already imported. The
// lease it returns re-exposes Owns/Heartbeat/End; the wiring layer's
// SentinelAdapter (applied inside WithExecutionGuard) maps the cluster
// fence errors onto the engine sentinel chain.
type clusterExecGuardAdapter struct{ g *cluster.ExecutionGuard }

func (a clusterExecGuardAdapter) Begin(ctx context.Context, runID string) (wiring.ExecutionLease, error) {
	lease, err := a.g.Register(ctx, runID, serveOptNodeID, serveOptClusterExecLeaseTTL)
	if err != nil {
		return nil, err
	}
	return a.g.LeaseGuard(lease, serveOptClusterExecLeaseTTL), nil
}

// pgStoreDB extracts the *sql.DB from the cluster-mode store. Returns
// nil for the single-node SQLite store (fencing is cluster-only).
func pgStoreDB(store state.Store) *sql.DB {
	// serve 把漏斗装饰器（RunEventStore）传给 startTakeoverAndFencing，
	// 直接断言 *state.PGStore 会落空——围栏与接管循环拿到 nil db，
	// 每次 sweep 都报 "cluster: expired executions: nil db"。沿 Unwrapper
	// 缝走到最内层才是真后端（与 StoreDriver/calendarFor 同一走法）。
	if pg, ok := state.Underlying(store).(*state.PGStore); ok {
		return pg.DB()
	}
	return nil
}

// openServeStore opens the backend store for serve mode. In cluster mode it
// requires --pg-dsn/--node-id/--node-addr, opens PostgreSQL, joins and
// starts the cluster manager; otherwise it opens the store the configuration
// names (SQLite by default, PostgreSQL under database.driver = postgres).
// The caller owns both returned resources (store.Close, clusterMgr.Stop).
//
// Non-cluster mode refuses an explicit --pg-dsn rather than ignoring it. The
// flag is how a cluster node points at shared storage; a server started with
// it but without --cluster would run un-coordinated against that same database
// — no leases, no fencing, two nodes able to execute one run — which is a worse
// outcome than a startup error that names the missing flag.
func openServeStore(ctx context.Context, cfg *config.Config) (state.Store, *cluster.ClusterManager, error) {
	if !serveOptCluster {
		if serveOptPGDSN != "" {
			return nil, nil, errors.New("--pg-dsn was given without --cluster: cluster storage needs " +
				"cluster coordination. Add --cluster (with --node-id and --node-addr), or point the " +
				"configuration at PostgreSQL with database.driver = postgres and database.dsn for a " +
				"deliberate single-node PostgreSQL deployment")
		}
		// Same shape as the --pg-dsn refusal above: a capability declaration is a
		// fact about cluster membership, and there is no cluster_nodes row for a
		// single-node server to put it in. Silently dropping the flag would leave
		// an operator believing the node had declared something.
		if len(serveOptNodeCapabilities) > 0 {
			return nil, nil, fmt.Errorf("--node-capabilities was given without --cluster: %v. "+
				"Capabilities are declared into the cluster registry; add --cluster, or drop the flag",
				serveOptNodeCapabilities)
		}
		if len(serveOptNodeRegions) > 0 {
			return nil, nil, fmt.Errorf("--node-regions was given without --cluster: %v. "+
				"Regions constrain cross-node dispatch, which only exists in cluster mode; add --cluster, or drop the flag",
				serveOptNodeRegions)
		}
		store, err := openStoreFromConfig(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		log.Info("single-node mode", "driver", state.StoreDriver(store),
			"location", cfg.Database.StoreLocation())
		return store, nil, nil
	}
	if serveOptPGDSN == "" {
		return nil, nil, errors.New("--cluster requires --pg-dsn")
	}
	if cfg.Database.DSN != "" && serveOptPGDSN != cfg.Database.DSN {
		return nil, nil, fmt.Errorf("--cluster: --pg-dsn and database.dsn name two different PostgreSQL servers (%s vs %s); the change calendar and the plan/apply path must read one database, so set them equal or drop database.dsn",
			state.RedactDSN(serveOptPGDSN), cfg.Database.StoreLocation())
	}
	if serveOptNodeID == "" || serveOptNodeAddr == "" {
		return nil, nil, errors.New("--cluster requires --node-id and --node-addr")
	}
	// Built before the database is opened: a declaration this package cannot
	// store must fail the start without having connected anywhere.
	self, err := clusterNodeForServe()
	if err != nil {
		return nil, nil, err
	}
	pgStore, err := state.NewPGStore(ctx, serveOptPGDSN, state.PGPoolConfig{
		MaxOpenConns:    cfg.Database.MaxOpenConns,
		MaxIdleConns:    cfg.Database.MaxIdleConns,
		ConnMaxLifetime: cfg.Database.ConnMaxLifetime,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("open postgres store: %w", err)
	}
	store := state.Store(pgStore)
	clusterMgr := cluster.NewClusterManager(pgStore.DB(), cluster.ManagerConfig{
		SelfID: serveOptNodeID,
	})
	if err := clusterMgr.Join(self); err != nil {
		_ = store.Close()
		return nil, nil, fmt.Errorf("join cluster: %w", err)
	}
	if err := clusterMgr.Start(ctx); err != nil {
		_ = store.Close()
		return nil, nil, fmt.Errorf("start cluster manager: %w", err)
	}
	// The declaration is printed at startup because it is the only place an
	// operator learns what the registry recorded: a flag that reached no row, or
	// reached it in a different shape than typed, is otherwise invisible until
	// somebody filters on it and gets nothing.
	log.Info("cluster mode enabled", "node_id", serveOptNodeID, "node_addr", serveOptNodeAddr,
		"role", serveOptNodeRole, "capabilities", self.Capabilities)
	log.Info("cluster coordination: shared storage, membership, locking; in-flight changes are fenced (run_execution leases) and the takeover loop settles crashed executors' runs to interrupted")
	return store, clusterMgr, nil
}

// clusterNodeForServe builds the registry record this process joins with, from
// the cluster flags.
//
// It is a function rather than an inline literal for two reasons. The first is
// that the capability list has to be normalised before it reaches the column,
// and an invalid name must refuse the start instead of writing a row no reader
// can parse (the registry rejects such a value too; doing it here means the
// operator hears from the command that named the flag). The second is that the
// mapping from flags to record then has one addressable place, so the wiring
// tests in serve_cluster_node_test.go can assert what a given set of flags
// declares without needing a PostgreSQL to join against.
func clusterNodeForServe() (cluster.Node, error) {
	// Regions are validated separately so a malformed region names the flag the
	// operator actually typed: they share one column, but they are two flags.
	tokens := make([]string, 0, len(serveOptNodeCapabilities)+len(serveOptNodeRegions))
	tokens = append(tokens, serveOptNodeCapabilities...)
	for _, r := range serveOptNodeRegions {
		if _, err := capability.Normalize([]string{capability.RegionPrefix + r}); err != nil {
			return cluster.Node{}, fmt.Errorf("--node-regions: %w", err)
		}
		tokens = append(tokens, capability.RegionPrefix+r)
	}
	caps, err := capability.Normalize(tokens)
	if err != nil {
		return cluster.Node{}, fmt.Errorf("--node-capabilities: %w", err)
	}
	return cluster.Node{
		ID:           serveOptNodeID,
		Address:      serveOptNodeAddr,
		Status:       cluster.StatusActive,
		Role:         cluster.NodeRole(serveOptNodeRole),
		Capabilities: caps,
	}, nil
}

// serveCredentialResolver adapts the encrypted credential store to the
// grpc.CredentialResolver interface used by TargetService.CheckTarget. It
// expands a stored credential reference (the credential NAME, e.g. the value
// passed as target credential_ref) into transport credentials for probing.
//
// Stored plaintexts follow one of two conventions:
//  1. a JSON object mirroring channel.CredentialRef (username / password /
//     key_path / key_passphrase) — the structured form;
//  2. any other plaintext is treated as a bare password or API token.
//
// Plaintext bytes are zeroed after decoding; the returned CredentialRef is a
// private copy.
type serveCredentialResolver struct {
	store *credential.CredentialStore
}

// ResolveTargetCredential implements grpc.CredentialResolver.
func (r *serveCredentialResolver) ResolveTargetCredential(ctx context.Context, ref string) (*channel.CredentialRef, error) {
	// The callback form owns the plaintext's lifetime (SA-011): the buffer is
	// wiped when this closure returns, by RetrieveInto itself, instead of by a
	// defer in this function that a later edit could drop or reorder.
	var out *channel.CredentialRef
	err := r.store.RetrieveInto(ctx, ref, func(plaintext []byte) error {
		var cred channel.CredentialRef
		if err := json.Unmarshal(plaintext, &cred); err == nil && (cred.Username != "" || cred.Password != "" || cred.KeyPath != "" || cred.KeyPassphrase != "") {
			out = &cred
			return nil
		}
		// SA-011 known residue: channel.CredentialRef.Password is a string, and
		// Go strings cannot be zeroed, so this conversion leaves one copy of the
		// secret behind for the bare-password convention. Erasing it requires
		// changing CredentialRef to []byte across ssh/winrm/grpc, which was
		// scoped out of the hardening round by design; tracked as a known
		// residual in the SA-011 ledger row, not as a fixed issue.
		out = &channel.CredentialRef{Password: string(plaintext)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// loadTLSConfig reads the cert/key pair and returns a *tls.Config suitable for
// grpc.WithTLS. When both paths are empty it returns (nil, nil) to keep the
// server in plaintext mode. Supplying only one of the two is an error.
func loadTLSConfig(certPath, keyPath string) (*tls.Config, error) {
	if certPath == "" && keyPath == "" {
		return nil, nil
	}
	if certPath == "" || keyPath == "" {
		return nil, errors.New("tls-cert and tls-key must both be supplied together")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load x509 key pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parse server certificate: %w", err)
	}
	cert.Leaf = leaf
	now := time.Now().UTC()
	if !leaf.NotAfter.After(now) {
		return nil, fmt.Errorf("server TLS certificate expired at %s", leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if leaf.NotAfter.Before(now.Add(30 * 24 * time.Hour)) {
		log.Warn("server TLS certificate expires within 30 days",
			"not_after", leaf.NotAfter.UTC().Format(time.RFC3339),
			"days_left", int(leaf.NotAfter.Sub(now).Hours()/24))
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}}, nil
}

// gatewayTLSConfig enables HTTPS on the REST gateway when --http-client-ca is
// set. The gateway uses the same server certificate as the gRPC listener but
// requests (and verifies, when presented) a client certificate against the
// supplied CA. VerifyClientCertIfGiven is deliberate: the browser UI has no
// client certificate and must keep working, while the AI-proposal intake can
// present one and be authenticated by its claim.
func gatewayTLSConfig(base *tls.Config, clientCAFile string) (*tls.Config, error) {
	if strings.TrimSpace(clientCAFile) == "" {
		return nil, nil
	}
	if base == nil {
		return nil, errors.New("--http-client-ca requires --tls-cert and --tls-key")
	}
	pemBytes, err := os.ReadFile(clientCAFile)
	if err != nil {
		return nil, fmt.Errorf("read http client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("http client CA %q contains no certificates", clientCAFile)
	}
	cfg := base.Clone()
	cfg.ClientCAs = pool
	cfg.ClientAuth = tls.VerifyClientCertIfGiven
	cfg.MinVersion = tls.VersionTLS12
	return cfg, nil
}

// buildServeGatewayTLS derives the REST gateway TLS config from the server
// certificate and optional client CA, and enforces the mTLS option invariants.
// A nil config means the gateway stays plaintext (and says why when the server
// certificate exists but no client CA does).
func buildServeGatewayTLS(base *tls.Config, clientCAFile, trustDomain string, insecure bool) (*tls.Config, error) {
	gwTLSCfg, err := gatewayTLSConfig(base, clientCAFile)
	if err != nil {
		return nil, err
	}
	if clientCAFile != "" && strings.TrimSpace(trustDomain) == "" {
		return nil, errors.New("--http-client-ca requires a non-empty --http-client-trust-domain")
	}
	if base != nil && gwTLSCfg == nil {
		log.Warn("REST gateway is plaintext although --tls-cert/--tls-key are set; pass --http-client-ca to serve HTTPS on --http-addr, or terminate TLS at a sidecar")
	}
	if gwTLSCfg != nil && insecure {
		log.Warn("mTLS certificate-only lab: --insecure leaves every non-intake REST endpoint unauthenticated; use it only on an isolated host")
	}
	return gwTLSCfg, nil
}

// serveMTLSAllowedTenant narrows certificate claims to the default tenant when
// tenancy is disabled: the rest of the process keys everything to that tenant,
// so a certificate naming another tenant would address state no request shares.
func serveMTLSAllowedTenant(gwTLSCfg *tls.Config, tenancyEnabled bool) string {
	if gwTLSCfg != nil && !tenancyEnabled {
		return state.DefaultTenantID
	}
	return ""
}

// compile-time guard: ensure the pb package is referenced so that future
// service additions surface as a build error here rather than silently
// producing a server that only serves a subset of the API.
var _ pb.ChangeServiceServer = (*grpc.ChangeService)(nil)

// runReachabilityPatrol probes every active inventory target on the given
// interval until ctx is cancelled, stamping reachability back into the
// store. Probing is a plain TCP dial to hostname:port — sufficient to
// detect host/SSH-stack liveness without holding channel credentials.
func runReachabilityPatrol(ctx context.Context, store state.Store, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	probeAll := func() {
		targets, err := store.ListTargets(ctx, state.TargetFilter{Status: state.StatusActive})
		if err != nil {
			log.Warn("patrol: list targets failed", "err", err)
			return
		}
		now := time.Now().UTC()
		for _, t := range targets {
			if ctx.Err() != nil {
				return
			}
			addr := net.JoinHostPort(t.Hostname, strconv.Itoa(t.Port))
			conn, dialErr := net.DialTimeout("tcp", addr, 5*time.Second)
			if dialErr == nil {
				_ = conn.Close()
			}
			if err := store.SetTargetReachability(ctx, t.ID, dialErr == nil, now); err != nil {
				log.Warn("patrol: set reachability failed", "target", t.ID, "err", err)
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probeAll()
		}
	}
}
