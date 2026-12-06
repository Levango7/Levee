package lock

// production_callers_guard_test.go — LockManager.CheckAndAcquire
// and LockManager.CleanExpired are public APIs with NO production
// caller. The package doc (lock.go:15/:26) advertises a pre-acquire
// busy check and an expiry sweep, but production never runs either:
// the executor acquires locks through the acquire path, and expiry
// is enforced by the lock TTL on read, not by a sweep.
//
// Why it matters: a reader of the package doc concludes the
// platform refuses to start a step on a busy target and reaps
// expired locks. Neither happens today. This guard pins that
// honesty gap: the moment a production caller appears, the guard
// goes red and the package doc must be regenerated to match (or
// the API is genuinely wired and this guard's claim is retired).
//
// The scan is textual on purpose: it looks for `.CheckAndAcquire(`
// and `.CleanExpired(` in every non-test Go source under the
// repository root. The definitions themselves have no leading dot,
// so they are not callers. Test files are excluded because a test
// caller is exactly what we expect.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckAndAcquireAndCleanExpiredHaveNoProductionCaller(t *testing.T) {
	root := filepath.Join("..", "..")
	var callers []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "dist", "web":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		require.NoErrorf(t, rerr, "read %s", path)
		for i, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, ".CheckAndAcquire(") ||
				strings.Contains(line, ".CleanExpired(") {
				callers = append(callers, fmt.Sprintf("%s:%d: %s", path, i+1, strings.TrimSpace(line)))
			}
		}
		return nil
	})
	require.NoError(t, err, "the caller scan must be able to walk the repository")
	assert.Empty(t, callers,
		"LockManager.CheckAndAcquire and LockManager.CleanExpired must have no "+
			"production caller: the package doc advertises a pre-acquire busy check "+
			"and an expiry sweep that production never runs. If you wired either, "+
			"regenerate the package doc and update this guard's claim.")
}
