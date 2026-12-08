package permission_test

// no_production_caller_guard_test.go — the PermissionChecker
// convenience wrappers (CheckPlan / CheckApply / CheckApprove /
// CheckRollback / CheckPause / CheckResume / CheckPauseAll /
// CheckResumeAll) and the PermissionMatrix helpers AllowAny /
// AllowAll are exported but have ZERO production callers.
//
// Why this guard exists: an exported method that no production
// code calls is a trap for the next reader — it looks like the
// sanctioned authorisation path, so a caller reaches for it and
// silently bypasses whatever the real path (PermissionChecker.Check
// / PermissionMatrix.Allow) actually enforces. The wrappers are
// not wrong, they are just not wired. This guard pins that state
// so it cannot silently revive: the moment a production caller
// appears, the guard goes red and the wrappers are either real
// (keep, update this guard's claim) or removed.
//
// Wiring the wrappers into the real authorisation paths is a
// product decision and is NOT done here.
//
// The scan is textual on purpose: it looks for the dot-prefixed
// call shape `.Method(` in every non-test Go source under cmd/
// and internal/. The definitions themselves (`func (c
// *PermissionChecker) CheckApply(...)`) carry no leading dot, so
// they are not callers. Test files are excluded because a test
// caller is exactly what we expect.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadPermissionMethods are the exported, caller-less API surface
// this guard polices. The dot-prefixed call shape is what a real
// caller would look like.
var deadPermissionMethods = []string{
	".CheckPlan(", ".CheckApply(", ".CheckApprove(", ".CheckRollback(",
	".CheckPause(", ".CheckResume(", ".CheckPauseAll(", ".CheckResumeAll(",
	".AllowAny(", ".AllowAll(",
}

// usedPermissionAnchor is a sibling method that IS called in
// production, so the scan is proven to be able to see a call when
// one exists (a scan that matched nothing because it read no files
// would otherwise pass vacuously).
const usedPermissionAnchor = ".Check("

func permissionGoSources(t *testing.T) []string {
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

func TestPermissionConvenienceWrappersHaveNoProductionCaller(t *testing.T) {
	files := permissionGoSources(t)
	contents := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		contents = append(contents, string(b))
	}
	joined := strings.Join(contents, "\n")

	// Non-vacuous: the anchor proves the scan sees real calls.
	assert.Contains(t, joined, usedPermissionAnchor,
		"the scan must be able to see a production call of the underlying "+
			"PermissionChecker.Check / PermissionMatrix.Allow — a scan that "+
			"matches nothing here would pass vacuously")

	for _, method := range deadPermissionMethods {
		assert.NotContains(t, joined, method,
			"%s is exported but has no production caller — it reads as the "+
				"sanctioned authorisation path but is not wired. Wire it (a real "+
				"caller) or remove it; until then this guard keeps the gap "+
				"visible", method)
	}
}
