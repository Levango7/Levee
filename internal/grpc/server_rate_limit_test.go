// server_rate_limit_test.go pins the native gRPC port's rate
// limiting. The composition root installs one limiter shared with
// the REST gateway; a Server built with WithRateLimit gets its own
// bucket using the REST semantics (zero = defaults, negative =
// disabled). Unary and stream RPCs draw from the same bucket, and
// so do the auth-exempt health probes.
package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	ggrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/grpc/pb"
)

// healthCheck performs a unary health probe. The health service is
// auth-exempt (skipAuthMethods) but must still pass through the
// rate-limit interceptor.
func healthCheck(t *testing.T, conn *ggrpc.ClientConn) codes.Code {
	t.Helper()
	st := healthCheckStatus(t, conn)
	return st.Code()
}

// healthCheckStatus returns the full status of a unary health probe
// so tests can assert on the message as well as the code.
func healthCheckStatus(t *testing.T, conn *ggrpc.ClientConn) *status.Status {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err == nil {
		return status.New(codes.OK, "")
	}
	st, ok := status.FromError(err)
	require.True(t, ok, "health Check error should carry a gRPC status")
	return st
}

// watchChange performs a server-streaming WatchChange. The
// interceptor decision happens at stream establishment, so the
// outcome is read from the first Recv.
func watchChange(t *testing.T, conn *ggrpc.ClientConn) codes.Code {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := pb.NewChangeServiceClient(conn).WatchChange(ctx, &pb.WatchChangeRequest{})
	if err != nil {
		st, ok := status.FromError(err)
		require.True(t, ok, "WatchChange error should carry a gRPC status")
		return st.Code()
	}
	_, err = stream.Recv()
	if err == nil {
		return codes.OK
	}
	st, ok := status.FromError(err)
	require.True(t, ok, "WatchChange Recv error should carry a gRPC status")
	return st.Code()
}

func TestWithRateLimit_UnsetLeavesLimitingToCompositionRoot(t *testing.T) {
	srv := NewServer(newTestStore(t))
	assert.Nil(t, srv.sharedRateLimiter(),
		"a Server built without a limiter must not silently enable a private default bucket")
}

func TestWithRateLimit_ZeroSelectsDefaults(t *testing.T) {
	srv := NewServer(newTestStore(t), WithRateLimit(0, 0))
	lim := srv.sharedRateLimiter()
	require.NotNil(t, lim, "zero must select the defaults, not disable limiting")
	assert.Equal(t, rate.Limit(DefaultRatePerSec), lim.Limit())
	assert.Equal(t, DefaultRateBurst, lim.Burst())
}

func TestWithRateLimiter_InstallsExplicitBucket(t *testing.T) {
	lim := NewRateLimiter(3, 7)
	require.NotNil(t, lim)
	srv := NewServer(newTestStore(t), WithRateLimiter(lim))
	assert.Same(t, lim, srv.sharedRateLimiter())
}

func TestGatewayAndServerCanShareOneLimiter(t *testing.T) {
	lim := NewRateLimiter(1, 1)
	require.NotNil(t, lim)
	gw := NewGateway(ServeGatewayConfig{RateLimiter: lim})
	srv := NewServer(newTestStore(t), WithRateLimiter(lim))
	assert.Same(t, lim, gw.sharedRateLimiter())
	assert.Same(t, lim, srv.sharedRateLimiter())
}

func TestWithRateLimit_NegativeDisables(t *testing.T) {
	srv := NewServer(newTestStore(t), WithRateLimit(-1, 100))
	assert.Nil(t, srv.sharedRateLimiter(), "a negative perSec must disable limiting")

	// Behaviourally: a burst of probes on the disabled path never
	// trips ResourceExhausted.
	srv = startTestServer(t, WithRateLimit(-10, 100))
	conn := newInsecureClient(t, srv.Addr())
	for i := 0; i < 20; i++ {
		assert.Equal(t, codes.OK, healthCheck(t, conn), "probe %d must pass with limiting disabled", i)
	}
}

func TestUnaryRateLimit_BurstExhaustionAndRecovery(t *testing.T) {
	// perSec=1 means a full second between refills, so
	// back-to-back probes cannot race a refill into passing.
	srv := startTestServer(t, WithRateLimit(1, 2))
	conn := newInsecureClient(t, srv.Addr())

	// Burst of 2 is spent by the first two RPCs.
	assert.Equal(t, codes.OK, healthCheck(t, conn))
	assert.Equal(t, codes.OK, healthCheck(t, conn))

	st := healthCheckStatus(t, conn)
	require.Error(t, st.Err())
	assert.Equal(t, codes.ResourceExhausted, st.Code())
	assert.Equal(t, "rate limit exceeded", st.Message())

	// Recovery: the bucket refills, so the same RPC succeeds again.
	time.Sleep(1200 * time.Millisecond)
	assert.Equal(t, codes.OK, healthCheck(t, conn))
}

func TestStreamRateLimit_BurstExhaustionAndRecovery(t *testing.T) {
	srv := startTestServer(t, WithRateLimit(1, 1))
	conn := newInsecureClient(t, srv.Addr())

	// First stream spends the single burst token and reaches the
	// handler (which answers NotFound for the missing change id).
	assert.Equal(t, codes.NotFound, watchChange(t, conn))

	// Second stream establishment is refused by the interceptor.
	assert.Equal(t, codes.ResourceExhausted, watchChange(t, conn))

	// Recovery: after refill the stream is established again.
	time.Sleep(1200 * time.Millisecond)
	assert.Equal(t, codes.NotFound, watchChange(t, conn))
}

func TestRateLimit_SharedBucketAcrossUnaryAndStream(t *testing.T) {
	// One limiter serves both interceptor kinds, mirroring the REST
	// gateway's single shared bucket.
	srv := startTestServer(t, WithRateLimit(1, 2))
	conn := newInsecureClient(t, srv.Addr())

	assert.Equal(t, codes.OK, healthCheck(t, conn))
	assert.Equal(t, codes.NotFound, watchChange(t, conn))

	// Bucket exhausted by one unary and one stream RPC.
	assert.Equal(t, codes.ResourceExhausted, healthCheck(t, conn))
	assert.Equal(t, codes.ResourceExhausted, watchChange(t, conn))
}
