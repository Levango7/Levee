package grpc

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/grpc/pb"
)

const testMaxAuditIDLength = 128

func TestAuditQueriesRejectMalformedChangeIDs(t *testing.T) {
	svc, _ := newTestAuditService(t)
	invalid := []string{
		"' OR 1=1 --",
		"../../etc/passwd",
		"run\x00hidden",
		"run id",
		strings.Repeat("a", testMaxAuditIDLength+1),
	}

	for _, id := range invalid {
		t.Run(fmt.Sprintf("log/%q", id), func(t *testing.T) {
			_, err := svc.GetAuditLog(context.Background(), &pb.GetAuditLogRequest{ChangeId: id})
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
		})
		t.Run(fmt.Sprintf("traces/%q", id), func(t *testing.T) {
			_, err := svc.ListAuditTraces(context.Background(), &pb.ListAuditTracesRequest{ChangeId: id})
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

func TestOtherAuditQueriesRejectMalformedIDs(t *testing.T) {
	svc, _ := newTestAuditService(t)
	ctx := context.Background()
	_, err := svc.GetAuditLog(ctx, &pb.GetAuditLogRequest{RunId: "' OR 1=1 --"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = svc.VerifyHashChain(ctx, &pb.VerifyHashChainRequest{ChangeId: "../bad"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = svc.VerifyHashChain(ctx, &pb.VerifyHashChainRequest{RunId: "bad\x00id"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = svc.GetRunReport(ctx, &pb.GetRunReportRequest{ChangeId: "../bad"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = svc.GetRunReport(ctx, &pb.GetRunReportRequest{RunId: "bad id"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = svc.ListAuditTraces(ctx, &pb.ListAuditTracesRequest{RunIds: []string{"run-1", "../bad"}})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestAuditQueriesAcceptWellFormedMissingIDs(t *testing.T) {
	svc, _ := newTestAuditService(t)
	for _, id := range []string{"run-0123456789abcdef", "run-1", "missing"} {
		t.Run(id, func(t *testing.T) {
			log, err := svc.GetAuditLog(context.Background(), &pb.GetAuditLogRequest{ChangeId: id})
			require.NoError(t, err)
			assert.Zero(t, log.GetTotalSize())

			traces, err := svc.ListAuditTraces(context.Background(), &pb.ListAuditTracesRequest{ChangeId: id})
			require.NoError(t, err)
			assert.Zero(t, traces.GetTotalSize())

			verified, err := svc.VerifyHashChain(context.Background(), &pb.VerifyHashChainRequest{ChangeId: id})
			require.NoError(t, err)
			assert.True(t, verified.GetValid())

			_, err = svc.GetRunReport(context.Background(), &pb.GetRunReportRequest{ChangeId: id})
			assert.Equal(t, codes.NotFound, status.Code(err), "a well-formed missing run is not a malformed ID")
		})
	}
}

func TestRESTAuditQueriesRejectMalformedChangeIDs(t *testing.T) {
	_, srv, _ := startTestGatewayFull(t, ServeGatewayConfig{})
	for _, path := range []string{"/audit/log", "/audit/traces", "/audit/verify"} {
		for _, id := range []string{"' OR 1=1 --", "../../etc/passwd", "run\x00hidden", strings.Repeat("a", testMaxAuditIDLength+1)} {
			t.Run(path+"/"+url.QueryEscape(id), func(t *testing.T) {
				resp := doReq(t, http.MethodGet, srv.URL+path+"?changeId="+url.QueryEscape(id), "")
				defer readAndClose(resp)
				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			})
		}
	}

	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodPost, path: "/api/v1/AuditService/GetAuditLog", body: `{"changeId":"' OR 1=1 --"}`},
		{method: http.MethodPost, path: "/api/v1/AuditService/ListAuditTraces", body: `{"changeId":"../../etc/passwd"}`},
		{method: http.MethodPost, path: "/api/v1/AuditService/VerifyHashChain", body: `{"runId":"run id"}`},
		{method: http.MethodPost, path: "/api/v1/AuditService/GetRunReport", body: `{"runId":"bad\x00id"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			resp := doReq(t, tc.method, srv.URL+tc.path, tc.body)
			defer readAndClose(resp)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}
