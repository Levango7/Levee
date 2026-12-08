package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/config"
)

// TestAuditRetentionSweeperIntervalDefault pins the config defaults:
// the retention floor is 180 days (tender M-02 requires >= 6 months)
// and the sweeper runs hourly unless a deployment opts out with <= 0.
// Before this the retention_days knob was a declaration only.
func TestAuditRetentionSweeperIntervalDefault(t *testing.T) {
	loaded, err := config.Load("")
	require.NoError(t, err)
	assert.Equal(t, 180, loaded.Audit.RetentionDays,
		"the retention floor must meet the 6-month tender minimum")
	assert.Equal(t, time.Hour, loaded.Audit.RetentionSweepInterval,
		"the sweeper must run by default, not silently disable itself")
}

// TestServeStartsRetentionSweeper pins the serve wiring the same way
// the expiry sweeper is pinned: runServe is a long boot sequence a
// unit test cannot drive, so this reads cmd_serve.go and asserts the
// sweeper is constructed from the config and started.
func TestServeStartsRetentionSweeper(t *testing.T) {
	src, err := os.ReadFile("cmd_serve.go")
	require.NoError(t, err)
	text := string(src)

	require.Greater(t, strings.Index(text, "audit.NewRetentionSweeper(store,"), -1,
		"serve must construct the audit retention sweeper")
	require.Greater(t, strings.Index(text, "cfg.Audit.RetentionDays"), -1,
		"serve must feed audit.retention_days into the sweeper")
	require.Greater(t, strings.Index(text, "cfg.Audit.RetentionSweepInterval"), -1,
		"serve must feed audit.retention_sweep_interval into the sweeper")
	require.Greater(t, strings.Index(text, "go retentionSweeper.Run(ctx)"), -1,
		"serve must start the retention sweeper")
}
