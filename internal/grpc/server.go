// Package grpc implements LEVEE's gRPC server infrastructure. It exposes
// the five protobuf-defined services (ChangeService, TemplateService,
// TargetService, AuditService, SystemService) over a single gRPC server
// with pluggable interceptors for auth, logging and recovery.
//
// The Server type is the top-level entry point: construct it with
// NewServer, configure via Option values, then call Start to listen and
// serve. Stop performs a graceful shutdown, releasing the listener and
// draining in-flight RPCs.
//
// TLS is optional: when no TLS config is supplied the server listens in
// plaintext, which is appropriate for local development or when TLS is
// terminated by a sidecar (e.g. Envoy). Supply a *tls.Config via the
// WithTLS option to enable TLS directly.
package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/auth"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/pause"
	"github.com/nexus/levee/internal/state"

	"golang.org/x/time/rate"
	ggrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// DefaultListenAddr is the default address the gRPC server binds to when
// no explicit address is supplied to Start. It uses port 9090, the
// conventional LEVEE gRPC port.
const DefaultListenAddr = ":9090"

// Server is the LEVEE gRPC server. It owns the underlying *grpc.Server,
// the listener and the registered service implementations. A Server is
// safe to construct but must not be copied after Start.
type Server struct {
	grpcServer *ggrpc.Server
	listener   net.Listener
	store      state.Store

	// Service implementations. They are fields rather than local
	// variables so tests can swap them via Option functions.
	changeService   *ChangeService
	templateService pb.TemplateServiceServer
	targetService   pb.TargetServiceServer
	auditService    pb.AuditServiceServer
	systemService   pb.SystemServiceServer

	// healthServer implements the standard grpc.health.v1 service so
	// load balancers and orchestrators can probe the server.
	healthServer *health.Server

	// Configuration captured at NewServer time.
	tlsConfig    *tls.Config
	authToken    string
	authTokens   []TokenIdentity
	authVerifier *auth.Verifier
	tenantGuard  *TenantGuard
	listenAddr   string

	// rateLimiter is the native gRPC port's token bucket. It is
	// supplied by the composition root so the REST gateway and
	// the direct gRPC port can share ONE bucket; a Server built
	// without WithRateLimiter/WithRateLimit has its own default
	// bucket. nil means limiting is disabled.
	rateLimiter *rate.Limiter

	// started guards against double Start; closed when Stop completes.
	mu      sync.Mutex
	started bool

	// stopGraceful reports that the underlying grpc.Server's one-shot stop
	// has been initiated via GracefulStop. Once it fires, grpc's Stop()
	// must never be called concurrently: grpc documents the two as
	// mutually exclusive, and in current grpc versions a concurrent Stop
	// deadlocks against the graceful drain (which holds the grpc server
	// mutex while waiting for handlers). A hard stop over a live graceful
	// drain therefore force-closes the accepted connections instead.
	// Guarded by mu; stays true for the server's remaining lifetime
	// (grpc's stop trigger cannot be rewound).
	stopGraceful bool

	// conns tracks every connection accepted by the listener so the
	// forced-stop path above can tear the transports down. Published by
	// Start under mu.
	conns *connTracker
}

// connTracker wraps a net.Listener so every accepted connection is known
// to the Server and can be force-closed during a hard stop that runs
// while a grpc graceful drain is still in flight (see Server.GracefulStop).
// Closing a connection kills its HTTP/2 transport, which cancels the
// contexts of the RPCs it carries — ctx-respecting handlers unwind on it.
type connTracker struct {
	net.Listener
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func newConnTracker(l net.Listener) *connTracker {
	return &connTracker{Listener: l, conns: make(map[net.Conn]struct{})}
}

func (t *connTracker) Accept() (net.Conn, error) {
	c, err := t.Listener.Accept()
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.conns[c] = struct{}{}
	t.mu.Unlock()
	return &trackedConn{Conn: c, tracker: t}, nil
}

// closeAll force-closes every tracked connection. Closing an already-closed
// connection is a no-op error we discard, and self-removal happens in
// trackedConn.Close.
func (t *connTracker) closeAll() {
	t.mu.Lock()
	conns := make([]net.Conn, 0, len(t.conns))
	for c := range t.conns {
		conns = append(conns, c)
	}
	t.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// trackedConn removes itself from its tracker when closed, keeping the
// tracked set bounded by the live connection count.
type trackedConn struct {
	net.Conn
	tracker *connTracker
	once    sync.Once
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		c.tracker.mu.Lock()
		delete(c.tracker.conns, c.Conn)
		c.tracker.mu.Unlock()
	})
	return err
}

// Option configures a Server at construction time. Options are applied
// in order; later options win.
type Option func(*Server)

// WithTLS enables TLS using the supplied *tls.Config. Pass nil to
// disable TLS (plaintext mode, suitable for local development).
func WithTLS(cfg *tls.Config) Option {
	return func(s *Server) {
		s.tlsConfig = cfg
	}
}

// WithAuthToken configures Bearer-token authentication. When token is
// empty, authentication is disabled (development mode). When non-empty,
// every RPC must carry an "authorization: Bearer <token>" metadata
// header; mismatched or missing tokens are rejected with
// codes.Unauthenticated.
func WithAuthToken(token string) Option {
	return func(s *Server) {
		s.authToken = token
	}
}

// WithAuthTokens configures additional named bearer tokens, each mapped to
// the subject it authenticates as. Named tokens complement (not replace) the
// single token set via WithAuthToken; together they form the accepted set.
// Requests authenticated via a named token carry that token's subject for
// audit attribution instead of the client-asserted actor.
func WithAuthTokens(tokens []TokenIdentity) Option {
	return func(s *Server) {
		s.authTokens = tokens
	}
}

// WithAuthVerifier configures OIDC JWT verification as an additional
// credential source. When verifier is nil or disabled, only static bearer
// tokens are accepted (unchanged behaviour). Verified subjects and roles
// are injected into the request context for audit attribution.
func WithAuthVerifier(verifier *auth.Verifier) Option {
	return func(s *Server) {
		s.authVerifier = verifier
	}
}

func WithTenantGuard(guard *TenantGuard) Option {
	return func(s *Server) {
		s.tenantGuard = guard
	}
}

// WithListenAddr overrides the default listen address (:9090).
func WithListenAddr(addr string) Option {
	return func(s *Server) {
		s.listenAddr = addr
	}
}

// WithRateLimit configures the native gRPC port's token bucket with
// the exact semantics of the REST gateway's shared limiter: perSec
// zero selects DefaultRatePerSec, burst zero selects DefaultRateBurst,
// and a negative perSec disables rate limiting entirely (burst is
// then ignored). The bucket is global to this Server — one limiter
// shared by every RPC, including the auth-exempt health probes.
func WithRateLimit(perSec float64, burst int) Option {
	return func(s *Server) {
		s.rateLimiter = NewRateLimiter(perSec, burst)
	}
}

// WithRateLimiter installs an explicit limiter. The composition root
// uses this to make the REST gateway and the native gRPC port share
// one token bucket; nil disables limiting.
func WithRateLimiter(limiter *rate.Limiter) Option {
	return func(s *Server) {
		s.rateLimiter = limiter
	}
}

// WithChangeService replaces the default ChangeService implementation.
// This is primarily intended for tests that want to inject a stub.
func WithChangeService(svc *ChangeService) Option {
	return func(s *Server) {
		s.changeService = svc
	}
}

// WithTemplateService replaces the default TemplateService implementation.
// When not supplied, NewServer uses the generated Unimplemented stub.
func WithTemplateService(svc pb.TemplateServiceServer) Option {
	return func(s *Server) {
		s.templateService = svc
	}
}

// WithTargetService replaces the default TargetService implementation.
// When not supplied, NewServer uses the generated Unimplemented stub.
func WithTargetService(svc pb.TargetServiceServer) Option {
	return func(s *Server) {
		s.targetService = svc
	}
}

// WithAuditService replaces the default AuditService implementation.
// When not supplied, NewServer uses the generated Unimplemented stub.
func WithAuditService(svc pb.AuditServiceServer) Option {
	return func(s *Server) {
		s.auditService = svc
	}
}

// WithSystemService replaces the default SystemService implementation.
// When not supplied, NewServer uses the generated Unimplemented stub.
func WithSystemService(svc pb.SystemServiceServer) Option {
	return func(s *Server) {
		s.systemService = svc
	}
}

// sharedRateLimiter returns the Server-wide token bucket. The
// composition root normally installs it with WithRateLimiter so
// this bucket is the SAME one the REST gateway draws from; a
// Server built only with WithRateLimit gets its own bucket.
// nil means limiting is disabled.
func (s *Server) sharedRateLimiter() *rate.Limiter {
	return s.rateLimiter
}

// rateLimitUnaryInterceptor enforces the Server-wide token bucket
// on unary RPCs. It sits after the tenant guard in the interceptor
// chain so unauthenticated probes never consume tokens, and it
// applies to every method — including the auth-exempt health
// check. An exhausted bucket yields codes.ResourceExhausted, the
// same refusal the REST gateway answers with (HTTP 429).
func (s *Server) rateLimitUnaryInterceptor(
	ctx context.Context,
	req interface{},
	info *ggrpc.UnaryServerInfo,
	handler ggrpc.UnaryHandler,
) (interface{}, error) {
	if lim := s.sharedRateLimiter(); lim != nil && !lim.Allow() {
		return nil, status.Error(codes.ResourceExhausted, "rate limit exceeded")
	}
	return handler(ctx, req)
}

// rateLimitStreamInterceptor is the streaming-RPC analogue of
// rateLimitUnaryInterceptor: the bucket is checked once when the
// stream is established; subsequent messages on the same stream
// are not re-checked (same posture as the auth stream interceptor).
func (s *Server) rateLimitStreamInterceptor(
	srv interface{},
	ss ggrpc.ServerStream,
	info *ggrpc.StreamServerInfo,
	handler ggrpc.StreamHandler,
) error {
	if lim := s.sharedRateLimiter(); lim != nil && !lim.Allow() {
		return status.Error(codes.ResourceExhausted, "rate limit exceeded")
	}
	return handler(srv, ss)
}

// NewServer constructs a Server backed by the given Store. The Store
// must be non-nil; passing nil returns an error from Start. Options are
// applied in order; later options override earlier ones.
//
// NewServer does not open any sockets or background goroutines — call
// Start to begin serving.
func NewServer(store state.Store, opts ...Option) *Server {
	s := &Server{
		store:      store,
		listenAddr: DefaultListenAddr,
	}
	for _, opt := range opts {
		opt(s)
	}

	// Build the grpc.Server with interceptors and optional TLS.
	// Assemble the accepted credential set (legacy single token plus any
	// named identities plus the optional OIDC verifier) and install the
	// multi-source auth interceptors.
	tokens := AuthTokens{Legacy: s.authToken, Named: s.authTokens, OIDC: s.authVerifier}
	serverOpts := []ggrpc.ServerOption{
		ggrpc.ChainUnaryInterceptor(
			recoveryUnaryInterceptor,
			loggingUnaryInterceptor,
			AuthInterceptorFor(tokens),
			s.tenantGuard.UnaryServerInterceptor(),
			// Rate limiting sits after the tenant guard so a
			// request that already failed authentication never
			// consumes a token. The health probes are exempt
			// from auth (skipAuthMethods) but still pass
			// through here and stay limited.
			s.rateLimitUnaryInterceptor,
		),
		ggrpc.ChainStreamInterceptor(
			recoveryStreamInterceptor,
			loggingStreamInterceptor,
			AuthStreamInterceptorFor(tokens),
			s.tenantGuard.StreamServerInterceptor(),
			s.rateLimitStreamInterceptor,
		),
	}
	if s.tlsConfig != nil {
		serverOpts = append(serverOpts, ggrpc.Creds(credentials.NewTLS(s.tlsConfig)))
	}
	s.grpcServer = ggrpc.NewServer(serverOpts...)

	// Construct the default ChangeService if the caller did not supply
	// one. We pass nil for the engine/approval dependencies; the
	// ChangeService methods degrade gracefully (returning
	// codes.Unimplemented) when their engine dependency is nil, which
	// keeps the server usable in reduced modes (e.g. CLI-only or
	// query-only deployments).
	if s.changeService == nil {
		s.changeService = NewChangeService(store, nil, nil, nil)
	}

	// Register all five services. The four non-Change services use the
	// generated Unimplemented*Server stubs for now; they will be
	// replaced with real implementations in subsequent tasks.
	pb.RegisterChangeServiceServer(s.grpcServer, s.changeService)
	if s.templateService == nil {
		s.templateService = &pb.UnimplementedTemplateServiceServer{}
	}
	if s.targetService == nil {
		s.targetService = &pb.UnimplementedTargetServiceServer{}
	}
	if s.auditService == nil {
		s.auditService = &pb.UnimplementedAuditServiceServer{}
	}
	if s.systemService == nil {
		s.systemService = &pb.UnimplementedSystemServiceServer{}
	}
	pb.RegisterTemplateServiceServer(s.grpcServer, s.templateService)
	pb.RegisterTargetServiceServer(s.grpcServer, s.targetService)
	pb.RegisterAuditServiceServer(s.grpcServer, s.auditService)
	pb.RegisterSystemServiceServer(s.grpcServer, s.systemService)

	// Register the standard health check service. The overall server
	// status is flipped to SERVING in Start and NOT_SERVING in Stop.
	// This entry is exempt from auth (see skipAuthMethods in auth.go)
	// because load balancers and orchestrators probe it without
	// credentials.
	s.healthServer = health.NewServer()
	healthpb.RegisterHealthServer(s.grpcServer, s.healthServer)

	return s
}

// Start binds the listener and begins serving RPCs. It returns an error
// if the server is already started, if the Store is nil, or if the
// listener cannot be bound. Start blocks until Stop or GracefulStop is
// called; callers that want non-blocking behaviour should invoke it in
// a goroutine.
//
// If addr is empty, the Server's configured listen address (set via
// WithListenAddr or defaulting to :9090) is used.
func (s *Server) Start(addr string) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("grpc: server already started")
	}
	s.mu.Unlock()

	if s.store == nil {
		return errors.New("grpc: store is nil")
	}

	if addr == "" {
		addr = s.listenAddr
	}

	// Normalize the address: a bare port ":N" is fine for net.Listen,
	// but a missing leading colon (e.g. "9090") is a common mistake we
	// fix up rather than fail on.
	if addr != "" && !strings.HasPrefix(addr, ":") && !strings.Contains(addr, ":") {
		addr = ":" + addr
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("grpc: listen on %s: %w", addr, err)
	}

	// Track accepted connections so a hard stop that arrives during a
	// graceful drain can force-close their transports (see GracefulStop).
	trackLn := newConnTracker(ln)

	// Publish the listener and the started flag together under s.mu: Addr()
	// is polled concurrently from test/health goroutines while Start runs.
	s.mu.Lock()
	s.listener = ln
	s.conns = trackLn
	s.started = true
	s.mu.Unlock()

	if s.healthServer != nil {
		s.healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	}

	log.Info("grpc server listening", "addr", ln.Addr().String(), "tls", s.tlsConfig != nil)
	if err := s.grpcServer.Serve(trackLn); err != nil {
		// Serve returns the listener error when the listener is closed
		// under it (Stop). Distinguish that benign case from a real
		// serve error by checking whether the server was stopped.
		s.mu.Lock()
		stopped := !s.started
		s.mu.Unlock()
		if stopped {
			return nil
		}
		return fmt.Errorf("grpc: serve: %w", err)
	}
	return nil
}

// Stop immediately closes the listener and stops the gRPC server. All
// in-flight RPCs are cancelled. Stop is idempotent and safe to call
// multiple times.
//
// If a graceful drain is still running, grpc's Stop() must not be invoked
// concurrently with it (it would deadlock), so Stop force-closes the
// listener and every tracked connection instead: transports die, clients
// see connection errors, and the cancelled stream contexts let
// ctx-respecting handlers unwind. Handlers that ignore their context leak
// until they return — the same behaviour grpc's own Stop() exhibits.
func (s *Server) Stop() error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	s.started = false
	ln := s.listener
	tr := s.conns
	gracefulInFlight := s.stopGraceful
	s.mu.Unlock()

	// Flip the health status first so probes stop routing traffic
	// before the listener goes away.
	if s.healthServer != nil {
		s.healthServer.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	}

	if gracefulInFlight {
		if ln != nil {
			_ = ln.Close()
		}
		if tr != nil {
			tr.closeAll()
		}
		log.Info("grpc server stopped (forced during graceful drain)")
		return nil
	}

	if s.grpcServer != nil {
		s.grpcServer.Stop()
	}
	if ln != nil {
		_ = ln.Close()
	}
	log.Info("grpc server stopped")
	return nil
}

// GracefulStop waits for all in-flight RPCs to complete, then stops the
// server. It is the preferred shutdown path for production deployments
// because it avoids cancelling in-progress changes. The optional ctx
// imposes a deadline: when the context expires before all RPCs drain,
// GracefulStop falls back to a hard Stop. The fallback never races the
// in-progress grpc drain — Stop routes through the connection-tracking
// force-close path while the drain is alive.
func (s *Server) GracefulStop(ctx context.Context) error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	s.stopGraceful = true
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		if s.grpcServer != nil {
			s.grpcServer.GracefulStop()
		}
		close(done)
	}()

	select {
	case <-done:
		// The gRPC drain only waits for RPC handlers; StartChange returns as
		// soon as the run is claimed and executes in a background goroutine.
		// Wait for those accepted executions to settle within the shutdown
		// deadline too, so shutdown does not orphan a run in `running`.
		if s.changeService != nil {
			if werr := s.changeService.WaitAsyncApply(ctx); werr != nil {
				log.Warn("grpc server graceful stop: accepted executions still running at deadline",
					"error", werr)
			}
		}
		s.mu.Lock()
		ln := s.listener
		s.started = false
		s.mu.Unlock()
		if ln != nil {
			_ = ln.Close()
		}
		log.Info("grpc server graceful stop completed")
		return nil
	case <-ctx.Done():
		log.Warn("grpc server graceful stop timed out, forcing stop")
		return s.Stop()
	}
}

// Addr returns the address the server is listening on, or an empty
// string if the server has not been started. Takes s.mu because Start()
// publishes the listener concurrently.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// GrpcServer returns the underlying *grpc.Server. This is intended for
// advanced use cases (e.g. registering services that live outside this
// package) and for tests that need to inspect the registered services.
func (s *Server) GrpcServer() *ggrpc.Server {
	return s.grpcServer
}

// ServiceDeps bundles the optional internal dependencies that the
// ChangeService can use to drive complex operations. When a field is
// nil, the corresponding RPC falls back to a store-only code path or
// returns codes.Unimplemented. This keeps the server usable in
// reduced-functionality deployments (e.g. query-only).
type ServiceDeps struct {
	Engine   *EngineAdapter
	Approval *approval.Service
	Pause    *pause.PauseManager
}

// EngineAdapter is a seam for the engine.ClosureRunner. The real
// engine has a concrete *ClosureRunner type; we expose only the methods
// the gRPC layer needs so the gRPC package does not import the engine
// package directly (which would create an import cycle in some test
// configurations). Production code constructs an EngineAdapter that
// delegates to a real ClosureRunner; tests use a stub.
type EngineAdapter struct {
	// Run executes a plan and returns a run ID, a success flag and the
	// engine's terminal phase. The phase mirrors engine.ClosurePhase
	// ("completed" / "rolled_back" / "failed"); it is empty when the
	// engine could not determine one. ApplyChange maps phase
	// "rolled_back" to the run status "rolled_back" so a successful
	// rollback is distinguishable from a hard failure. The
	// implementation must be safe for concurrent use.
	Run func(ctx context.Context, changeID string, autoApprove bool, maxConcurrency int32) (runID string, success bool, phase string, err error)

	// Plan generates a plan for a change without applying it. Returns the
	// plan as a *pb.Plan ready for the client, plus the canonical
	// StoredPlan artifact for PlanChange to persist on the run (nil or
	// empty when nothing should be persisted, e.g. dry runs). ApplyChange
	// refuses to execute a run whose persisted plan is missing or no
	// longer matches its plan hash.
	Plan func(ctx context.Context, changeID string, targetHosts []string) (*pb.Plan, *StoredPlan, error)

	// Rollback rolls back a change. With dryRun set it answers the
	// operator's question — "what would this rollback do to my hosts?" —
	// WITHOUT touching a target, a run record or the audit chain; the
	// outcome then names the hosts that would be compensated and the
	// hosts that would be skipped.
	//
	// The preview and the commit are the same closure with one flag, not
	// two code paths: a preview that could disagree with the commit is
	// worse than no preview at all. The flag exists because the console's
	// remediation wizard asks for evidence BEFORE the operator confirms —
	// an endpoint that answered that question by executing would turn a
	// preview into the very action it was supposed to precede.
	Rollback func(ctx context.Context, changeID, runID string, autoApprove, dryRun bool) (out RollbackOutcome, err error)

	// Retry re-runs failed hosts for a change.
	Retry func(ctx context.Context, changeID string, replan bool, targetHosts []string) error
}

// RollbackOutcome is what one rollback produced — or, in dry-run mode, what
// it WOULD produce.
//
// The two modes share the shape on purpose: the console shows the preview's
// lists and then commits through the same endpoint, so an operator can
// compare "what was promised" with "what happened" field by field.
type RollbackOutcome struct {
	// RunID identifies the rollback run. It is empty in a preview: a
	// preview creates no run and persists nothing.
	RunID string

	// RolledBackHosts are the hosts whose compensation ran — or, in a
	// preview, would run.
	RolledBackHosts []string

	// SkippedHosts are the hosts the rollback deliberately left alone:
	// their forward step never ran, or an earlier rollback already
	// compensated them. A skipped host is not a gap — it needs nothing.
	SkippedHosts []string

	// Gaps are the hosts the rollback would NOT change even though their
	// forward step ran: no compensation declared, a policy refusal, or an
	// undo that cannot be ordered safely against a prior one. They are
	// neither compensated nor skipped — they need a human — so they are
	// reported apart from the two lists above instead of being folded
	// into one of them.
	Gaps []string
}

// ErrReplanNeedsApproval is what EngineAdapter.Retry returns when replan=true
// minted a NEW plan version that no approved approval attests to. The engine
// has already persisted the regenerated plan and put the run back into the
// approval flow (draft/pending, pending approval rows superseded); nothing
// was executed. RetryChange maps it to FailedPrecondition rather than
// Internal: this is the operator being told to approve the new plan, not an
// engine fault. The alternative — executing the fresh plan under the approval
// that covered the PREVIOUS version — is exactly the "approve v1, execute v2"
// drift the apply gate refuses.
var ErrReplanNeedsApproval = errors.New("re-plan requires a fresh approval before execution")

// StoredPlan is the canonical plan artifact EngineAdapter.Plan hands back
// for persistence on the run (A1). JSON is the encoding/json encoding of
// the engine's plan.Plan; Hash is plan.ComputeHash of that same plan.
// PlanChange stores both on run.plan_json / run.plan_hash (unless the
// request is a dry run); ApplyChange re-verifies the hash against the
// stored JSON before executing it, so a change can never execute a plan
// other than the one it was approved against.
type StoredPlan struct {
	JSON string
	Hash string
}
