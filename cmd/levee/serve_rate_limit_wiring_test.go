// serve_rate_limit_wiring_test.go guards the production wiring of
// native gRPC port rate limiting. The rate-limit option assembled
// by buildServeServerOpts (the same options runServe passes to
// grpc.NewServer) must actually limit a live server, so a client
// dialing :9090 directly cannot bypass the bucket the REST
// gateway enforces.
package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ggrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/state"
)

// TestBuildServeServerOpts_WiresRateLimit applies the options
// runServe builds for the gRPC server to a real loopback server
// and asserts the shared token bucket is live on the native port.
func TestBuildServeServerOpts_WiresRateLimit(t *testing.T) {
	defer resetServeFlags()
	t.Cleanup(resetServeFlags)

	// Pin the flag values the guard exercises and restore them.
	prevRate, prevBurst := serveOptRateLimit, serveOptRateBurst
	t.Cleanup(func() {
		serveOptRateLimit, serveOptRateBurst = prevRate, prevBurst
	})
	serveOptRateLimit = 50
	serveOptRateBurst = 2

	ctx := context.Background()
	store, err := state.NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "serve-rate-limit-wiring.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	serverOpts, _, err := buildServeServerOpts(serveServices{
		// Real services, mirroring production: passing typed
		// nil pointers would let NewServer register a
		// non-nil interface wrapping nil.
		changeSvc:   grpc.NewChangeService(store, nil, nil, nil),
		templateSvc: grpc.NewTemplateService(store, nil),
		targetSvc:   grpc.NewTargetService(store, nil),
		auditSvc:    grpc.NewAuditService(store),
		systemSvc:   grpc.NewSystemService(store, nil, "", "", "", "", "", time.Time{}),
	}, "", nil, nil, grpc.NewRateLimiter(serveOptRateLimit, serveOptRateBurst))
	require.NoError(t, err)
	require.NotEmpty(t, serverOpts)

	srv := grpc.NewServer(store, serverOpts...)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start("127.0.0.1:0") }()
	require.Eventually(t, func() bool { return srv.Addr() != "" },
		5*time.Second, 5*time.Millisecond, "server did not bind within 5s")
	t.Cleanup(func() {
		_ = srv.Stop()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Errorf("server Stop did not return within 5s")
		}
	})

	conn, err := ggrpc.NewClient(srv.Addr(), ggrpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	client := grpc_health_v1.NewHealthClient(conn)
	for i := 0; i < 2; i++ {
		_, err := client.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
		require.NoError(t, err, "probe %d must pass inside the burst", i)
	}
	_, err = client.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	require.Error(t, err)
	st, ok := status.FromError(err)
	require.True(t, ok)
	assert.Equal(t, codes.ResourceExhausted, st.Code())
	assert.Equal(t, "rate limit exceeded", st.Message())
}

// TestServeCmdRateLimitFlags pins the operator-facing contract:
// --rate-limit governs the REST gateway and the native gRPC port
// alike, so the help text must not claim REST-only scope.
func TestServeCmdRateLimitFlags(t *testing.T) {
	defer resetRootFlags()
	cmd := findSub("serve")
	require.NotNil(t, cmd)

	rateFlag := cmd.Flags().Lookup("rate-limit")
	require.NotNil(t, rateFlag, "serve should have a --rate-limit flag")
	assert.Contains(t, rateFlag.Usage, "REST gateway")
	assert.Contains(t, rateFlag.Usage, "gRPC")

	burstFlag := cmd.Flags().Lookup("rate-burst")
	require.NotNil(t, burstFlag, "serve should have a --rate-burst flag")
	assert.Contains(t, burstFlag.Usage, "gRPC")
}
