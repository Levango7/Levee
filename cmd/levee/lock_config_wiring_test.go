package main

// lock_config_wiring_test.go — 锁配置面的每个字段，要么真的接进
// 锁管理器，要么被显式登记为「已知未接线」并写明理由。
//
// Why this guard exists: the `lock.*` config section is validated at
// load time — a bad value fails the boot with a named message —
// which reads exactly like a setting that does something. It does
// not. Measured on 2026-12-05: of the three fields, none reaches
// the lock manager. internal/lock hardcodes DefaultTTL = 1h
// (lock.go:49) and NewLockManager builds its manager from that
// constant (lock.go:415-419); SetTTL exists (lock.go:427) but has
// no production caller.
//
// A knob that validates but does nothing is the worst shape a
// setting can have: the operator gets a boot-time error when they
// spell it wrong, and silence when they spell it right and expect
// it to work.
//
// This guard does not decide what the right semantics are (wiring
// lock.ttl / retry_interval / max_retry into the manager is a
// product decision — it changes lock acquisition behaviour). It
// makes the inventory machine-checkable so the gap cannot grow
// silently: a new field added to LockConfig turns this test red
// until it is either wired or registered here with a reason.
//
// The wiring check is textual on purpose: it looks for the selector
// `Lock.<Field>` in production Go source outside internal/config.
// A field reached through a copied struct does not match — that is
// intentional. The inventory must name the configuration surface
// explicitly, because "somebody wired it somewhere" is not something
// this test can honestly assert.

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/config"
)

// knownUnwiredLockConfig lists the lock-config fields that do NOT
// reach the lock manager today, each with the reason and what
// actually governs the behaviour instead. The reasons are
// load-bearing: a bare "not wired" would rot into "we forgot", and
// this file is the only place that says so.
//
// Keys are the selector the wiring check looks for, i.e.
// `Lock.<Field>`.
var knownUnwiredLockConfig = map[string]string{
	"Lock.TTL":           "internal/lock hardcodes DefaultTTL = 1h (lock.go:49) and NewLockManager builds from that constant; lock.ttl is never consulted",
	"Lock.RetryInterval": "no retry loop reads it; the lock manager's acquisition path does not consult lock.retry_interval",
	"Lock.MaxRetry":      "no retry loop reads it; the lock manager's acquisition path does not consult lock.max_retry",
}

// lockConfigSelectors enumerates every field of LockConfig by
// reflection, so a field added to the config struct shows up here
// without anyone remembering to update a list.
func lockConfigSelectors(t *testing.T) []string {
	t.Helper()
	cfgType := reflect.TypeOf(config.Config{})
	lockField, ok := cfgType.FieldByName("Lock")
	require.True(t, ok, "config.Config has no Lock field")

	var selectors []string
	for i := 0; i < lockField.Type.NumField(); i++ {
		selectors = append(selectors, "Lock."+lockField.Type.Field(i).Name)
	}
	sort.Strings(selectors)
	return selectors
}

func TestLockConfigFieldsAreWiredOrRegistered(t *testing.T) {
	files := productionGoSources(t)
	contents := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		contents = append(contents, string(b))
	}
	joined := strings.Join(contents, "\n")

	for _, selector := range lockConfigSelectors(t) {
		reason, registered := knownUnwiredLockConfig[selector]
		wired := strings.Contains(joined, selector)
		switch {
		case wired && registered:
			t.Errorf("%s is wired in production code AND listed as unwired — "+
				"the inventory is stale; drop it from knownUnwiredLockConfig", selector)
		case wired:
			// The good case: the operator's setting reaches the lock manager.
		case registered:
			assert.NotEmptyf(t, reason,
				"%s is registered as unwired but carries no reason — a bare "+
					"'not wired' rots into 'we forgot'", selector)
		default:
			t.Errorf("%s is neither wired into the lock manager nor registered in "+
				"knownUnwiredLockConfig: a config field that validates but does "+
				"nothing is the worst shape a setting can have. Wire it (the seam "+
				"is internal/lock.NewLockManager), or register it with the reason "+
				"and what actually governs the behaviour today", selector)
		}
	}
}

func TestKnownUnwiredLockConfigEntriesStillExist(t *testing.T) {
	existing := map[string]bool{}
	for _, s := range lockConfigSelectors(t) {
		existing[s] = true
	}
	for selector := range knownUnwiredLockConfig {
		assert.Truef(t, existing[selector],
			"knownUnwiredLockConfig names %q, which is no longer a field of "+
				"LockConfig — a stale entry hides the fact that the field was "+
				"removed or renamed", selector)
	}
}

// TestLockConfigInventoryIsNotEmpty keeps the probe from passing
// vacuously: an empty selector list would make every assertion above
// trivially true.
func TestLockConfigInventoryIsNotEmpty(t *testing.T) {
	selectors := lockConfigSelectors(t)
	assert.GreaterOrEqual(t, len(selectors), 3,
		"the lock config inventory shrank — the probe no longer covers the "+
			"fields it is supposed to police")
}
