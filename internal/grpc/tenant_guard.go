package grpc

import (
	"context"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/tenant"
)

type TenantGuard struct {
	manager *tenant.TenantManager
	reload  func(context.Context) error
}

func NewTenantGuard(manager *tenant.TenantManager, reload func(context.Context) error) *TenantGuard {
	return &TenantGuard{manager: manager, reload: reload}
}

// Check applies the lifecycle gate to an already tenant-bound context.
func (g *TenantGuard) Check(ctx context.Context) error {
	return g.check(ctx)
}

func (g *TenantGuard) check(ctx context.Context) error {
	if g == nil || g.manager == nil {
		return nil
	}
	if g.reload != nil {
		if err := g.reload(ctx); err != nil {
			return status.Error(codes.Internal, "tenant state unavailable")
		}
	}
	tenantID, err := tenant.TenantFromContext(ctx)
	if err != nil {
		return status.Error(codes.PermissionDenied, "tenant is not operational")
	}
	if err := g.manager.RequireOperational(ctx, tenantID); err != nil {
		return status.Error(codes.PermissionDenied, "tenant is not operational")
	}
	return nil
}

func (g *TenantGuard) UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if info == nil || !skipAuthMethods[info.FullMethod] {
			if err := g.check(ctx); err != nil {
				return nil, err
			}
		}
		return handler(ctx, req)
	}
}

func (g *TenantGuard) StreamServerInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if info == nil || !skipAuthMethods[info.FullMethod] {
			if err := g.check(stream.Context()); err != nil {
				return err
			}
		}
		return handler(srv, stream)
	}
}

func (g *TenantGuard) checkHTTP(w http.ResponseWriter, r *http.Request) bool {
	if err := g.check(r.Context()); err != nil {
		code := http.StatusForbidden
		if status.Code(err) == codes.Internal {
			code = http.StatusServiceUnavailable
		}
		writeJSONError(w, code, "tenant is not operational")
		return false
	}
	return true
}
