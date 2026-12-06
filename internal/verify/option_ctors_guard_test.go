package verify_test

// option_ctors_guard_test.go — eighteen exported option
// constructors for the SLO / pre-apply / grace-period /
// command gates have ZERO production callers:
//
//   - SLO:       WithSLOHTTPClient, WithSLORetries, WithSLORetryDelay
//   - pre-apply: WithPreApplyTimeout, WithPreApplyRetries,
//     WithPreApplyRetryDelay, WithPreApplySource, WithPreApplyHTTPClient,
//     WithPreApplyOnFailure, WithPreApplyBaselineWindow
//   - grace:     WithGracePeriodTimeout, WithGracePeriodRetries,
//     WithGracePeriodRetryDelay, WithGracePeriodSource,
//     WithGracePeriodHTTPClient, WithGracePeriodOnFailure
//   - command:   WithCommandRetries, WithCommandRetryDelay
//
// The used siblings are WithSLOTimeout / WithSLOSource (and the
// command gate's Source/Timeout variants) — those are consumed by
// internal/engine/step_gates.go and internal/grpc/rest_gate.go.
//
// Why this guard exists: an exported option constructor that no
// production code calls reads as "this gate is tunable" to a
// reader. It is not — the tuning knob exists, is documented, and
// is never wired, so the gate always runs on its defaults. This
// guard pins that state so it cannot silently revive: the moment
// a production caller appears, the guard goes red and the option
// is either real (keep, update this guard's claim) or removed.
//
// Wiring the options into serve is a product decision and is NOT
// done here.
//
// The scan is textual on purpose: it looks for the constructor
// call shape `WithX(` in every non-test Go source OUTSIDE
// internal/verify (the definitions live there). A production
// caller would be in cmd/ or another internal/ package.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadVerifyOptionCtors are the exported, caller-less option
// constructors this guard polices.
var deadVerifyOptionCtors = []string{
	"WithSLOHTTPClient(", "WithSLORetries(", "WithSLORetryDelay(",
	"WithPreApplyTimeout(", "WithPreApplyRetries(", "WithPreApplyRetryDelay(",
	"WithPreApplySource(", "WithPreApplyHTTPClient(", "WithPreApplyOnFailure(",
	"WithPreApplyBaselineWindow(",
	"WithGracePeriodTimeout(", "WithGracePeriodRetries(", "WithGracePeriodRetryDelay(",
	"WithGracePeriodSource(", "WithGracePeriodHTTPClient(", "WithGracePeriodOnFailure(",
	"WithCommandRetries(", "WithCommandRetryDelay(",
}

// usedVerifyOptionAnchor is a sibling constructor that IS
// called in production, so the scan is proven to be able to
// see a call when one exists.
const usedVerifyOptionAnchor = "WithSLOSource("

func verifyCallerGoSources(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []string
	for _, dir := range []string{"cmd", "internal"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			// Skip the verify package itself: its definitions
			// would match every constructor name.
			if filepath.Base(filepath.Dir(path)) == "verify" &&
				filepath.Base(filepath.Dir(filepath.Dir(path))) == "internal" {
				return filepath.SkipDir
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			files = append(files, path)
			return nil
		}))
	}
	require.NotEmpty(t, files, "the scan found no production Go source — the probe would prove nothing")
	return files
}

func TestVerifyOptionConstructorsHaveNoProductionCaller(t *testing.T) {
	files := verifyCallerGoSources(t)
	contents := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		contents = append(contents, string(b))
	}
	joined := strings.Join(contents, "\n")

	// Non-vacuous: the anchor proves the scan sees a real
	// option-constructor call.
	assert.Contains(t, joined, usedVerifyOptionAnchor,
		"the scan must be able to see a production call of the used "+
			"sibling WithSLOSource — a scan that matches nothing here "+
			"would pass vacuously")

	for _, ctor := range deadVerifyOptionCtors {
		assert.NotContains(t, joined, ctor,
			"%s is exported but has no production caller — the gate "+
				"always runs on its defaults. Wire it (a real caller in "+
				"serve) or remove it; until then this guard keeps the gap "+
				"visible", ctor)
	}
}
