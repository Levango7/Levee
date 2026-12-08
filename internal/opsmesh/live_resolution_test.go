package opsmesh

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLiveOpsMeshResolution is an opt-in cross-process check. Start OpsMesh in
// demo mode and set OPSMESH_LIVE_URL; no external service is contacted by the
// default test suite.
func TestLiveOpsMeshResolution(t *testing.T) {
	baseURL := os.Getenv("OPSMESH_LIVE_URL")
	if baseURL == "" {
		t.Skip("OPSMESH_LIVE_URL not set")
	}
	alertID := os.Getenv("OPSMESH_LIVE_ALERT_ID")
	if alertID == "" {
		alertID = "alert-demo-1"
	}
	apiKey := os.Getenv("OPSMESH_LIVE_API_KEY")
	client := NewOpsMeshClient(OpsMeshClientConfig{BaseURL: baseURL, APIKey: apiKey})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	suffix := time.Now().UnixNano()
	legacy := &FixResult{AlertID: alertID, Success: true, Summary: "legacy live receipt", WorkflowID: fmt.Sprintf("legacy-live-%d", suffix),
		Duration: time.Second, StepsTotal: 1, Timestamp: time.Now().UTC()}
	require.NoError(t, client.ReportResult(ctx, alertID, legacy))

	newer := officialClientResolution(t)
	newer.TenantID = "default"
	newer.AlertID = alertID
	newer.ChangeID = fmt.Sprintf("live-change-%d", suffix)
	newer.ProposalID = fmt.Sprintf("live-proposal-%d", suffix)
	newer.Sequence = 2
	newer.ResolutionID = fmt.Sprintf("live-resolution-%d-2", suffix)
	newer.IdempotencyKey = newer.ResolutionID
	require.NoError(t, newer.Finalize())
	receipt, err := client.ReportResolutionReceipt(ctx, alertID, newer)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	assert.True(t, receipt.Accepted)
	assert.False(t, receipt.Stale)
	assert.False(t, receipt.Duplicate)

	older := officialClientResolution(t)
	older.TenantID = newer.TenantID
	older.AlertID = alertID
	older.ChangeID = newer.ChangeID
	older.ProposalID = newer.ProposalID
	older.Sequence = 1
	older.ResolutionID = fmt.Sprintf("live-resolution-%d-1", suffix)
	older.IdempotencyKey = older.ResolutionID
	require.NoError(t, older.Finalize())
	stale, err := client.ReportResolutionReceipt(ctx, alertID, older)
	require.NoError(t, err)
	require.NotNil(t, stale)
	assert.False(t, stale.Accepted)
	assert.True(t, stale.Stale)
	require.NotNil(t, stale.Current)
	assert.Equal(t, int64(2), stale.Current.Sequence)

	replay, err := client.ReportResolutionReceipt(ctx, alertID, newer)
	require.NoError(t, err)
	require.NotNil(t, replay)
	assert.True(t, replay.Accepted)
	assert.False(t, replay.Stale)
	assert.True(t, replay.Duplicate)
	require.NotNil(t, replay.Current)
	assert.Equal(t, int64(2), replay.Current.Sequence)
}
