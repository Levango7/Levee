package approval

// setconfig_unwired_guard_test.go — LevelManager.SetConfig is a
// public API with NO production caller. internal/docgen's
// generated approval-level table states this ("SetConfig has no
// production caller, so the defaults are the behaviour"), and the
// docgen preamble repeats it — but nothing pinned the claim.
//
// Why it matters: the generated table tells an operator that the
// built-in defaults ARE the approval behaviour. If someone wires
// SetConfig into a production path, the table silently becomes a
// lie. This guard keeps the claim truthful: the moment a
// production caller appears, the guard goes red and the generated
// table must be regenerated to match.
//
// The scan is textual on purpose: it looks for `.SetConfig(` in
// every non-test Go source under the repository root. The
// definition itself (`func (m *LevelManager) SetConfig`) has no
// leading dot, so it is not a caller. Test files are excluded
// because a test caller is exactly what we expect.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetConfigHasNoProductionCaller(t *testing.T) {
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
			if strings.Contains(line, ".SetConfig(") {
				callers = append(callers, fmt.Sprintf("%s:%d: %s", path, i+1, strings.TrimSpace(line)))
			}
		}
		return nil
	})
	require.NoError(t, err, "the caller scan must be able to walk the repository")
	assert.Empty(t, callers,
		"LevelManager.SetConfig must have no production caller: the generated "+
			"approval-level table (internal/docgen) and docs/leveelang-spec.md claim "+
			"the built-in defaults are the real behaviour. If you wired SetConfig, "+
			"regenerate the approval table and update this guard's claim.")
}
