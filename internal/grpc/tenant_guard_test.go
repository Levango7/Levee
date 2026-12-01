package grpc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/tenant"
)

func TestTenantGuardUnaryRejectsNonOperationalTenants(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *tenant.TenantManager, string)
	}{
		{name: "active"},
		{name: "suspended", change: func(t *testing.T, tm *tenant.TenantManager, id string) {
			require.NoError(t, tm.Suspend(context.Background(), id, "test"))
		}},
		{name: "deleted", change: func(t *testing.T, tm *tenant.TenantManager, id string) {
			require.NoError(t, tm.Delete(context.Background(), id))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm := tenant.NewTenantManager()
			tenantRecord, err := tm.Create(context.Background(), tc.name, tc.name, tenant.Quota{})
			require.NoError(t, err)
			if tc.change != nil {
				tc.change(t, tm, tenantRecord.ID)
			}
			guard := NewTenantGuard(tm, nil)
			guardInterceptor := guard.UnaryServerInterceptor()
			authInterceptor := AuthInterceptorFor(AuthTokens{Named: []TokenIdentity{{Token: "token", Tenant: tenantRecord.ID}}})
			called := false
			handler := func(ctx context.Context, _ any) (any, error) {
				called = true
				return "ok", nil
			}
			info := &grpc.UnaryServerInfo{FullMethod: "/levee.ChangeService/GetChange"}
			invoke := func(ctx context.Context, req any) (any, error) {
				return authInterceptor(ctx, req, info, func(ctx context.Context, req any) (any, error) {
					return guardInterceptor(ctx, req, info, handler)
				})
			}
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer token"))
			_, err = invoke(ctx, nil)
			if tc.name == "active" {
				require.NoError(t, err)
				assert.True(t, called)
				return
			}
			assert.Equal(t, codes.PermissionDenied, status.Code(err))
			assert.False(t, called)
		})
	}
}

func TestTenantGuardRequiresVerifiedTenantBinding(t *testing.T) {
	tm := tenant.NewTenantManager()
	guard := NewTenantGuard(tm, nil)
	interceptor := guard.UnaryServerInterceptor()
	handler := func(context.Context, any) (any, error) {
		t.Fatal("handler must not run without a tenant binding")
		return nil, nil
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer legacy"))
	_, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{}, handler)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
}

func TestTenantGuardStreamRejectsSuspendedTenant(t *testing.T) {
	tm := tenant.NewTenantManager()
	tenantRecord, err := tm.Create(context.Background(), "stream", "stream", tenant.Quota{})
	require.NoError(t, err)
	require.NoError(t, tm.Suspend(context.Background(), tenantRecord.ID, "test"))
	guard := NewTenantGuard(tm, nil)
	interceptor := guard.StreamServerInterceptor()
	called := false
	handler := func(_ any, _ grpc.ServerStream) error {
		called = true
		return nil
	}
	stream := &guardTestStream{ctx: tenant.ContextWithTenant(context.Background(), tenantRecord.ID)}
	err = interceptor(nil, stream, &grpc.StreamServerInfo{}, handler)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.False(t, called)
}

type guardTestStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *guardTestStream) Context() context.Context { return s.ctx }

func TestTenantGuardRESTUsesTenantOnlyCredential(t *testing.T) {
	for _, state := range []string{"active", "suspended", "deleted", "unknown"} {
		t.Run(state, func(t *testing.T) {
			tm := tenant.NewTenantManager()
			credentialTenant := "bound-tenant"
			if state != "unknown" {
				tenantRecord, err := tm.Create(context.Background(), state, state, tenant.Quota{})
				require.NoError(t, err)
				credentialTenant = tenantRecord.ID
				switch state {
				case "suspended":
					require.NoError(t, tm.Suspend(context.Background(), credentialTenant, "test"))
				case "deleted":
					require.NoError(t, tm.Delete(context.Background(), credentialTenant))
				}
			}
			gw := NewGateway(ServeGatewayConfig{
				AuthTokens:  []TokenIdentity{{Token: "secret", Tenant: credentialTenant}},
				TenantGuard: NewTenantGuard(tm, nil),
			})
			called := false
			h := gw.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				id, err := tenant.TenantFromContext(r.Context())
				require.NoError(t, err)
				assert.Equal(t, credentialTenant, id)
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodGet, "/system/status", nil)
			req.Header.Set("Authorization", "Bearer secret")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if state == "active" {
				assert.Equal(t, http.StatusNoContent, rec.Code)
				assert.True(t, called)
				return
			}
			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.False(t, called)
		})
	}
}

func TestTenantGuardReloadFailureFailsClosed(t *testing.T) {
	tm := tenant.NewTenantManager()
	guard := NewTenantGuard(tm, func(context.Context) error { return assert.AnError })
	interceptor := guard.UnaryServerInterceptor()
	handler := func(context.Context, any) (any, error) {
		t.Fatal("handler must not run when tenant state cannot be refreshed")
		return nil, nil
	}
	ctx := tenant.ContextWithTenant(context.Background(), "tenant")
	_, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{}, handler)
	assert.Equal(t, codes.Internal, status.Code(err))
}
