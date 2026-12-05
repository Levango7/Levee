package notify_test

// rollback_notifier_guard_test.go — RollbackNotifier's
// NotifyTriggered and NotifySucceeded are exported but
// have ZERO production callers. The production rollback
// notification path (internal/wiring/rollback_grade.go)
// calls only NotifyFailed and NotifyPartial.
//
// Why this guard exists: an exported notifier method that
// no production code calls reads as "rollback notifications
// cover trigger and success" to a reader. They do not —
// only failure and partial-failure are notified. A reader
// reaching for NotifyTriggered/NotifySucceeded would get a
// method that compiles and is tested but never runs in
// serve. This guard pins that state so it cannot silently
// revive: the moment a production caller appears, the
// guard goes red and the method is either real (keep,
// update this guard's claim) or removed.
//
// Wiring NotifyTriggered/NotifySucceeded into the rollback
// path is a product decision (it changes what operators are
// told) and is NOT done here.
//
// The scan is textual on purpose: it looks for the
// dot-prefixed call shape in every non-test Go source.
// The definitions (`func (rn *RollbackNotifier)
// NotifyTriggered(...)`) carry no leading dot, so they are
// not callers. Test files are excluded because a test
// caller is exactly what we expect.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadRollbackNotifierMethods are the exported, caller-less
// methods this guard polices.
var deadRollbackNotifierMethods = []string{
	".NotifyTriggered(", ".NotifySucceeded(",
}

// usedRollbackNotifierAnchor is a sibling method that IS
// called in production, so the scan is proven to be able to
// see a call when one exists.
const usedRollbackNotifierAnchor = ".NotifyFailed("

func notifyGoSources(t *testing.T) []string {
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

func TestRollbackNotifierTriggerAndSucceededHaveNoProductionCaller(t *testing.T) {
	files := notifyGoSources(t)
	contents := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		contents = append(contents, string(b))
	}
	joined := strings.Join(contents, "\n")

	// Non-vacuous: the anchor proves the scan sees a real
	// notifier call.
	assert.Contains(t, joined, usedRollbackNotifierAnchor,
		"the scan must be able to see a production call of the used "+
			"sibling NotifyFailed — a scan that matches nothing here "+
			"would pass vacuously")

	for _, method := range deadRollbackNotifierMethods {
		assert.NotContains(t, joined, method,
			"%s is exported but has no production caller — rollback "+
				"notifications cover failure/partial only. Wire it (a real "+
				"caller in the rollback path) or remove it; until then this "+
				"guard keeps the gap visible", method)
	}
}
