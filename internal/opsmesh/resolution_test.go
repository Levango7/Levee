package opsmesh

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
)

func officialClientResolution(t *testing.T) *aichange.ChangeResolution {
	t.Helper()
	raw, err := os.ReadFile("../../contracts/ai-change/v1/examples/change-resolution.json")
	require.NoError(t, err)
	r, err := aichange.ParseChangeResolution(raw)
	require.NoError(t, err)
	return r
}

func TestReportResolutionSendsValidV1AndAccepts204(t *testing.T) {
	resolution := officialClientResolution(t)
	var gotBody []byte
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody = readAndClose(r)
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	require.NoError(t, c.ReportResolution(context.Background(), resolution.AlertID, resolution))
	assert.Equal(t, "/api/v1/alerts/"+resolution.AlertID+"/resolution", gotPath)
	wire, err := aichange.ParseChangeResolution(gotBody)
	require.NoError(t, err)
	assert.Equal(t, resolution.ResolutionID, wire.ResolutionID)
	assert.Equal(t, resolution.ContentDigest, wire.ContentDigest)
	assert.True(t, wire.LearningEligible)
}

func TestReportResolutionReceiptVerifiesAcknowledgedDigest(t *testing.T) {
	resolution := officialClientResolution(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, resolution.TenantID, r.Header.Get("X-Tenant-ID"))
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(ResolutionReportResponse{Resolution: resolution, Accepted: true}))
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	receipt, err := c.ReportResolutionReceipt(context.Background(), resolution.AlertID, resolution)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	assert.True(t, receipt.Accepted)
	assert.Equal(t, resolution.ResolutionID, receipt.Resolution.ResolutionID)
}

func TestReportResolutionDoesNotMisclassifyAlert404(t *testing.T) {
	resolution := officialClientResolution(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	err := c.ReportResolution(context.Background(), resolution.AlertID, resolution)
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrResolutionUnsupported), "v1 404 can be a missing alert, got %v", err)
}

func TestReportResolutionRejectsDigestDriftBeforeNetwork(t *testing.T) {
	resolution := officialClientResolution(t)
	resolution.Summary = "changed without a new digest"
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	err := c.ReportResolution(context.Background(), resolution.AlertID, resolution)
	assert.ErrorIs(t, err, aichange.ErrResolutionDigest)
	assert.False(t, called)
}

func TestReportResultLegacyStillAccepts204(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	require.NoError(t, c.ReportResult(context.Background(), "alert-1", &FixResult{AlertID: "alert-1"}))
}
