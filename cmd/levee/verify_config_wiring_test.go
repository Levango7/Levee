package main

// verify_config_wiring_test.go — verify 配置面的每个字段，要么真的
// 接进门禁运行时，要么被显式登记为「已知未接线」并写明理由。
//
// Why this guard exists: the `verify.*` config section is parsed
// into the config struct and documented in config.example.yaml —
// which reads exactly like a setting that does something. It does
// not. Measured on 2026-12-05: Verify.PrometheusURL is parsed but
// has zero production readers. The SLO gate runtime is sourced from
// the --engine-gate-prometheus flag (cmd/levee/cmd_serve.go), not
// from this config key. Worse, the runtime error messages name
// verify.prometheus_url as the thing to set (internal/engine/
// step_gates.go, internal/grpc/rest_gate.go, internal/wiring/plan.go),
// so an operator who follows the error text sets a knob the platform
// silently ignores.
//
// This guard does not decide what the right semantics are (wiring
// verify.prometheus_url into the gate runtime, or fixing the error
// strings to name the flag, is a product decision). It makes the
// inventory machine-checkable so the gap cannot grow silently.
//
// The wiring check is textual on purpose: it looks for the selector
// `Verify.<Field>` in production Go source outside internal/config.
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

// knownUnwiredVerifyConfig lists the verify-config fields that do
// NOT reach the gate runtime today, each with the reason and what
// actually governs the behaviour instead. The reasons are
// load-bearing: a bare "not wired" would rot into "we forgot", and
// this file is the only place that says so.
//
// As of 2026-12-06 the registry is empty: Verify.PrometheusURL is
// wired (cmd/levee/cmd_serve.go resolveGatePrometheusURL feeds it
// into wiring.WithGatePrometheusURL and grpc.NewGateService as the
// fallback behind --engine-gate-prometheus). It stays so a future
// verify-config field that cannot be wired is registered here WITH
// a reason, or TestVerifyConfigFieldsAreWiredOrRegistered goes red.
//
// Keys are the selector the wiring check looks for, i.e.
// `Verify.<Field>`.
var knownUnwiredVerifyConfig = map[string]string{}

// verifyConfigSelectors enumerates every field of VerifyConfig by
// reflection, so a field added to the config struct shows up here
// without anyone remembering to update a list.
func verifyConfigSelectors(t *testing.T) []string {
	t.Helper()
	cfgType := reflect.TypeOf(config.Config{})
	verifyField, ok := cfgType.FieldByName("Verify")
	require.True(t, ok, "config.Config has no Verify field")

	var selectors []string
	for i := 0; i < verifyField.Type.NumField(); i++ {
		selectors = append(selectors, "Verify."+verifyField.Type.Field(i).Name)
	}
	sort.Strings(selectors)
	return selectors
}

func TestVerifyConfigFieldsAreWiredOrRegistered(t *testing.T) {
	files := productionGoSources(t)
	contents := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		contents = append(contents, string(b))
	}
	joined := strings.Join(contents, "\n")

	for _, selector := range verifyConfigSelectors(t) {
		reason, registered := knownUnwiredVerifyConfig[selector]
		wired := strings.Contains(joined, selector)
		switch {
		case wired && registered:
			t.Errorf("%s is wired in production code AND listed as unwired — "+
				"the inventory is stale; drop it from knownUnwiredVerifyConfig", selector)
		case wired:
			// The good case: the operator's setting reaches the gate runtime.
		case registered:
			assert.NotEmptyf(t, reason,
				"%s is registered as unwired but carries no reason — a bare "+
					"'not wired' rots into 'we forgot'", selector)
		default:
			t.Errorf("%s is neither wired into the gate runtime nor registered in "+
				"knownUnwiredVerifyConfig: a config field that is parsed and documented "+
				"but does nothing is the worst shape a setting can have. Wire it (the "+
				"seam is wiring.WithGatePrometheusURL in cmd_serve.go), or register it "+
				"with the reason and what actually governs the behaviour today", selector)
		}
	}
}

func TestKnownUnwiredVerifyConfigEntriesStillExist(t *testing.T) {
	existing := map[string]bool{}
	for _, s := range verifyConfigSelectors(t) {
		existing[s] = true
	}
	for selector := range knownUnwiredVerifyConfig {
		assert.Truef(t, existing[selector],
			"knownUnwiredVerifyConfig names %q, which is no longer a field of "+
				"VerifyConfig — a stale entry hides the fact that the field was "+
				"removed or renamed", selector)
	}
}

// TestVerifyConfigInventoryIsNotEmpty keeps the probe from passing
// vacuously: an empty selector list would make every assertion above
// trivially true.
func TestVerifyConfigInventoryIsNotEmpty(t *testing.T) {
	selectors := verifyConfigSelectors(t)
	assert.GreaterOrEqual(t, len(selectors), 1,
		"the verify config inventory shrank — the probe no longer covers the "+
			"fields it is supposed to police")
}

// TestResolveGatePrometheusURL pins the precedence the serve
// wiring relies on: the explicit --engine-gate-prometheus flag
// wins, verify.prometheus_url is the fallback, and both empty
// keeps slo gates fail-closed.
func TestResolveGatePrometheusURL(t *testing.T) {
	cases := []struct {
		name      string
		flagURL   string
		configURL string
		want      string
	}{
		{"flag wins", "http://flag:9090", "http://cfg:9090", "http://flag:9090"},
		{"config fallback", "", "http://cfg:9090", "http://cfg:9090"},
		{"both empty fails closed", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveGatePrometheusURL(tc.flagURL, tc.configURL))
		})
	}
}
