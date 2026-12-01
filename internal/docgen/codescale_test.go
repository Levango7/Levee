package main

// codescale_test.go guards the code-size census the way docgen_test.go guards
// the proto census: the committed blocks must equal what the generator writes
// right now, and the measurement must not be vacuous.
//
// The census exists because the hand-written figure it replaced had drifted
// twice — README said 15.8% while the positioning document said "about three
// times that", on the same tree, in the two documents that are supposed to
// be the single reference for the product's shape. A generated block cannot
// drift; these tests are what keeps it from being generated wrong.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCodeScaleCensusIsNotVacuous: a zero census means the walk found
// nothing, and rendering zeros would let the docs claim the tree is empty
// while every gate stayed green.
func TestCodeScaleCensusIsNotVacuous(t *testing.T) {
	scale, err := measureCodeScale(repoRoot(t))
	require.NoError(t, err)

	assert.Greater(t, scale.Internal, 0, "the census must find internal/ at all")
	assert.Greater(t, scale.Orchestration, 0,
		"the orchestration packages must contribute lines")
	assert.Greater(t, scale.Packages, len(orchestrationPackages),
		"internal/ holds more packages than the orchestration set")
	assert.Less(t, scale.Orchestration, scale.Internal,
		"the orchestration share must be a proper fraction, not the whole tree")

	share := scale.share()
	assert.Greater(t, share, 0.0)
	assert.Less(t, share, 100.0)
}

// TestCodeScaleCountsSubPackages: several packages hold real sub-packages
// (channel/ssh, channel/winrm, diagnosis/topology, executor/sqlguard,
// grpc/pb, itsm/jira, notify/chatopsbridge, recommend/feedback). A count
// that skipped them would understate the tree by roughly a fifth, and the
// skipped code is exactly the code that makes "the orchestration layer is a
// minority of this system" a claim about the whole system.
func TestCodeScaleCountsSubPackages(t *testing.T) {
	root := repoRoot(t)

	for _, pkg := range []string{"channel", "diagnosis", "executor"} {
		own, err := countGoLinesOnlyInDir(root + "/internal/" + pkg)
		require.NoError(t, err)
		all, err := countGoLines(root + "/internal/" + pkg)
		require.NoError(t, err)

		assert.Greater(t, all, own,
			"%s holds sub-packages, so the recursive count must exceed the "+
				"count of its own files", pkg)
	}
}

// TestCodeScaleCountsPhysicalLines: the census counts physical lines, blank
// ones included, because that is the metric the figure it replaced used.
// Switching to non-blank lines would move every number without changing a
// line of code, and would make the new numbers incomparable with the old
// ones.
func TestCodeScaleCountsPhysicalLines(t *testing.T) {
	root := repoRoot(t)
	path := root + "/internal/state/store.go"

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	physical := strings.Count(string(data), "\n")
	if !strings.HasSuffix(string(data), "\n") {
		physical++ // a file with no trailing newline still has that last line
	}

	got, err := countLines(path)
	require.NoError(t, err)
	assert.Equal(t, physical, got,
		"countLines must count physical lines, blank ones included")
}

// TestCommittedCodeScaleBlocksMatchTheRenderer: the committed blocks must
// equal what the generator would write right now. The CI docs-regenerate job
// proves this too, but asserting it here names the offending file.
func TestCommittedCodeScaleBlocksMatchTheRenderer(t *testing.T) {
	b := block{"code-scale", renderCodeScale}
	root := repoRoot(t)
	for _, locate := range []func(string) (genPath, error){locateReadme, locatePositioning} {
		p, err := locate(root)
		require.NoError(t, err)
		data, err := os.ReadFile(p.path)
		require.NoError(t, err)
		updated, err := replaceBlock(string(data), b, root)
		require.NoError(t, err)
		assert.Equal(t, string(data), updated,
			"%s: committed code-scale block is stale — run `go run ./internal/docgen`", p.path)
	}
}

// TestCodeScaleRendersTheShareAndItsSources: the rendered block must state
// the share AND the two numbers it came from, because a bare percentage is
// not checkable by a reader.
func TestCodeScaleRendersTheShareAndItsSources(t *testing.T) {
	root := repoRoot(t)
	scale, err := measureCodeScale(root)
	require.NoError(t, err)

	line := renderCodeScale(root)
	assert.Contains(t, line, fmt.Sprintf("**%d** 行非测试代码", scale.Orchestration),
		"the block must state the orchestration line count")
	assert.Contains(t, line, fmt.Sprintf("**%d** 行", scale.Internal),
		"the block must state the internal/ line count")
	assert.Contains(t, line, fmt.Sprintf("**%.1f%%**", scale.share()),
		"the block must state the share")
	assert.Contains(t, line, "batch / cluster / dispatch / dsl / engine / executor / plan / wiring",
		"the block must name the packages it counted")
}

// repoRoot returns the absolute path of the repository root, the way the
// other tests in this package locate it.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	return root
}

// countGoLinesOnlyInDir counts the non-test Go lines of the .go files that
// sit DIRECTLY in dir, ignoring its subdirectories. It exists so the test
// can assert that the recursive count really is larger.
func countGoLinesOnlyInDir(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		n, err := countLines(dir + "/" + name)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}
