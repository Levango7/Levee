package main

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/config"
)

// TestApprovalExpiryResolverMapsTiers pins the tier→timeout mapping the
// kickoff records carry: the three documented timeouts (standard 4h / high
// 8h / emergency 24h) become the record's ExpiresAt through this resolver,
// and the expiry sweeper enforces them. Before this resolver the kickoff
// hardcoded 24h for every tier, so the config was decoration.
func TestApprovalExpiryResolverMapsTiers(t *testing.T) {
	cfg := &config.Config{}
	cfg.Approval.StandardTimeout = 4 * time.Hour
	cfg.Approval.HighTimeout = 8 * time.Hour
	cfg.Approval.EmergencySupplement = 24 * time.Hour

	resolve := approvalExpiryResolverFromConfig(cfg)
	now := time.Now().UTC()

	std := resolve(approval.LevelStandard)
	require.False(t, std.IsZero())
	assert.WithinDuration(t, now.Add(4*time.Hour), std, 5*time.Second)

	high := resolve(approval.LevelHigh)
	require.False(t, high.IsZero())
	assert.WithinDuration(t, now.Add(8*time.Hour), high, 5*time.Second)

	emerg := resolve(approval.LevelEmergency)
	require.False(t, emerg.IsZero())
	assert.WithinDuration(t, now.Add(24*time.Hour), emerg, 5*time.Second)
}

// TestApprovalExpiryResolverZeroMeansNoTimeout pins the opt-out: a tier with
// a non-positive timeout (and unknown levels) yields the zero time, which
// approval.CheckExpiry treats as "no timeout configured" — the documented
// skip, not a silent 24h.
func TestApprovalExpiryResolverZeroMeansNoTimeout(t *testing.T) {
	cfg := &config.Config{}
	cfg.Approval.StandardTimeout = 4 * time.Hour
	// High timeout deliberately left zero.

	resolve := approvalExpiryResolverFromConfig(cfg)

	assert.True(t, resolve(approval.LevelHigh).IsZero(),
		"a zero timeout tier must opt out of expiry, not fall back to a default")
	assert.True(t, resolve("not-a-level").IsZero(),
		"an unknown level must not guess a timeout")
}

// TestExpirySweeperNotifiesBothMirrors pins the wiring the two mirrors need put
// back in step: the expiry callback must tell BOTH the ChatOps bridge and the
// Jira bridge, or the un-notified one keeps showing an approval as open after
// it timed out. runServe is a long boot sequence a unit test cannot drive, so
// (like the other serve wiring guards) this reads cmd_serve.go and asserts both
// calls sit inside the sweeper's announcement callback.
func TestExpirySweeperNotifiesBothMirrors(t *testing.T) {
	src := serveAssemblySource(t)
	text := src

	// Anchor on the announcer the sweeper callback delegates to; if that moves,
	// this guard must be re-pointed rather than pass vacuously. The body is
	// bounded to that one function so a mirror call appearing elsewhere in the
	// file cannot satisfy it.
	start := strings.Index(text, "func announceApprovalExpiry(")
	require.Greater(t, start, -1,
		"the expiry announcer moved; this wiring guard can no longer see it")
	rest := text[start:]
	end := len(rest)
	if next := strings.Index(rest[1:], "\nfunc "); next >= 0 {
		end = next + 1
	}
	body := rest[:end]

	require.Greater(t, strings.Index(body, "chatOps.OnApprovalExpired(a)"), -1,
		"the expiry announcer must notify the ChatOps mirror")
	require.Greater(t, strings.Index(body, "itsm.OnApprovalExpired(a)"), -1,
		"the expiry announcer must notify the Jira mirror (parity with the room)")

	// And the sweeper must actually go through the announcer: both calls above
	// are worthless if the callback stops calling it. The sweeper is a trusted
	// cross-tenant background loop, so it runs over runEvents (the funnel, NOT
	// the tenant-wrapped serving store) — over the tenant wrapper every tick
	// would fail closed with ErrTenantNotFound when tenant.enabled is on.
	require.Greater(t,
		strings.Index(text, "announceApprovalExpiry(ctx, runEvents, chatOpsBridge, jiraBridge, &a)"), -1,
		"the expiry sweeper callback must call the announcer with the non-tenant store")
	require.Greater(t,
		strings.Index(text, "sweepApprovalSvc := approval.NewService(newApprovalStoreAdapter(runEvents))"), -1,
		"the expiry sweeper must judge over the non-tenant store, not the tenant wrapper")
	require.Greater(t,
		strings.Index(text, "approval.NewExpirySweeper(sweepApprovalSvc,"), -1,
		"the expiry sweeper must use the non-tenant approval service")
}

// TestApprovalExpirySweeperIntervalDefault pins the config default: the
// sweep runs every minute unless a deployment opts out with <= 0. Without
// the default the sweeper would silently disable itself on every deployment
// that did not spell the key out.
func TestApprovalExpirySweeperIntervalDefault(t *testing.T) {
	loaded, err := config.Load("")
	require.NoError(t, err)
	assert.Equal(t, time.Minute, loaded.Approval.ExpirySweepInterval)
}
