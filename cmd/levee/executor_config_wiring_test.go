package main

// executor_config_wiring_test.go — 执行器配置面的每个字段，要么
// 真的接进执行器，要么被显式登记为「已知未接线」并写明理由。
//
// Why this guard exists: the `executor.*` config section is
// validated at load time — a bad value fails the boot with a
// named message — which reads exactly like a setting that does
// something. It does not. Measured on 2026-12-05: none of the
// five top-level fields (nor the three nested rate_limit knobs)
// reaches the executor. The executor's concurrency / timeout /
// rate behaviour is governed by its own hardcoded defaults, not
// by these knobs.
//
// Note on false positives: `cfg.Executor` also appears in
// internal/diagnosis/health_probe.go, but that is the diagnosis
// package's own config struct (an Executor interface with an
// Execute method), NOT config.ExecutorConfig. The selectors below
// are the specific field names, so the diagnosis hits do not
// count as wiring.
//
// A knob that validates but does nothing is the worst shape a
// setting can have: the operator gets a boot-time error when they
// spell it wrong, and silence when they spell it right and expect
// it to work.
//
// This guard does not decide what the right semantics are (wiring
// these knobs into the executor is a product decision — it changes
// execution concurrency and timeouts). It makes the inventory
// machine-checkable so the gap cannot grow silently: a new field
// added to ExecutorConfig turns this test red until it is either
// wired or registered here with a reason.
//
// The wiring check is textual on purpose: it looks for the selector
// `Executor.<Field>` in production Go source outside
// internal/config. A field reached through a copied struct does not
// match — that is intentional. The inventory must name the
// configuration surface explicitly, because "somebody wired it
// somewhere" is not something this test can honestly assert.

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

// knownUnwiredExecutorConfig lists the executor-config fields that
// do NOT reach the executor today, each with the reason and what
// actually governs the behaviour instead. The reasons are
// load-bearing: a bare "not wired" would rot into "we forgot", and
// this file is the only place that says so.
//
// Keys are the selector the wiring check looks for, i.e.
// `Executor.<Field>` (and `Executor.RateLimit.<Field>` for the
// nested rate-limit knobs).
var knownUnwiredExecutorConfig = map[string]string{
	"Executor.DefaultConcurrency":   "the executor uses its own hardcoded default concurrency; executor.default_concurrency is never consulted",
	"Executor.MaxConcurrency":       "the executor caps concurrency with its own hardcoded maximum; executor.max_concurrency is never consulted",
	"Executor.ConnectTimeout":       "channel connection timeouts are governed elsewhere; executor.connect_timeout is never consulted",
	"Executor.ExecTimeout":          "per-step execution timeouts are governed elsewhere; executor.exec_timeout is never consulted",
	"Executor.RateLimit":            "the nested rate_limit knobs (per_target / per_channel / global) are all unconsumed; new-connection throttling is not driven by this section",
	"Executor.RateLimit.PerTarget":  "no per-target new-connection limiter reads executor.rate_limit.per_target",
	"Executor.RateLimit.PerChannel": "no per-channel new-connection limiter reads executor.rate_limit.per_channel",
	"Executor.RateLimit.Global":     "no global new-connection limiter reads executor.rate_limit.global",
}

// executorConfigSelectors enumerates every operator-facing field
// of ExecutorConfig by reflection, descending into the nested
// RateLimit struct, so a field added to the config struct shows up
// here without anyone remembering to update a list.
func executorConfigSelectors(t *testing.T) []string {
	t.Helper()
	cfgType := reflect.TypeOf(config.Config{})
	execField, ok := cfgType.FieldByName("Executor")
	require.True(t, ok, "config.Config has no Executor field")

	var selectors []string
	for i := 0; i < execField.Type.NumField(); i++ {
		f := execField.Type.Field(i)
		selectors = append(selectors, "Executor."+f.Name)
		// Descend into the nested rate-limit struct so its three
		// knobs are policed individually.
		if f.Name == "RateLimit" && f.Type.Kind() == reflect.Struct {
			for j := 0; j < f.Type.NumField(); j++ {
				selectors = append(selectors, "Executor.RateLimit."+f.Type.Field(j).Name)
			}
		}
	}
	sort.Strings(selectors)
	return selectors
}

func TestExecutorConfigFieldsAreWiredOrRegistered(t *testing.T) {
	files := productionGoSources(t)
	contents := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		contents = append(contents, string(b))
	}
	joined := strings.Join(contents, "\n")

	for _, selector := range executorConfigSelectors(t) {
		reason, registered := knownUnwiredExecutorConfig[selector]
		wired := strings.Contains(joined, selector)
		switch {
		case wired && registered:
			t.Errorf("%s is wired in production code AND listed as unwired — "+
				"the inventory is stale; drop it from knownUnwiredExecutorConfig", selector)
		case wired:
			// The good case: the operator's setting reaches the executor.
		case registered:
			assert.NotEmptyf(t, reason,
				"%s is registered as unwired but carries no reason — a bare "+
					"'not wired' rots into 'we forgot'", selector)
		default:
			t.Errorf("%s is neither wired into the executor nor registered in "+
				"knownUnwiredExecutorConfig: a config field that validates but does "+
				"nothing is the worst shape a setting can have. Wire it, or register "+
				"it with the reason and what actually governs the behaviour today", selector)
		}
	}
}

func TestKnownUnwiredExecutorConfigEntriesStillExist(t *testing.T) {
	existing := map[string]bool{}
	for _, s := range executorConfigSelectors(t) {
		existing[s] = true
	}
	for selector := range knownUnwiredExecutorConfig {
		assert.Truef(t, existing[selector],
			"knownUnwiredExecutorConfig names %q, which is no longer a field of "+
				"ExecutorConfig — a stale entry hides the fact that the field was "+
				"removed or renamed", selector)
	}
}

// TestExecutorConfigInventoryIsNotEmpty keeps the probe from passing
// vacuously: an empty selector list would make every assertion above
// trivially true.
func TestExecutorConfigInventoryIsNotEmpty(t *testing.T) {
	selectors := executorConfigSelectors(t)
	assert.GreaterOrEqual(t, len(selectors), 8,
		"the executor config inventory shrank — the probe no longer covers the "+
			"fields it is supposed to police")
}
