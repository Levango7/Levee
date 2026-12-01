package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/runstatus"
)

// TestLocateSpecRefusesForeignRoots is the substantive half of the G703
// suppression: the generator must not be able to write outside the repository
// even when handed a -root that points somewhere else entirely.
func TestLocateSpecRefusesForeignRoots(t *testing.T) {
	// A directory that exists but is not the repository.
	empty := t.TempDir()
	_, err := locateSpec(empty)
	require.Error(t, err, "a root without docs/leveelang-spec.md must be refused")
	assert.Contains(t, err.Error(), "leveelang-spec.md")

	// A file where a directory is expected.
	f := filepath.Join(t.TempDir(), "notadir")
	require.NoError(t, os.WriteFile(f, []byte("x"), 0o600))
	_, err = locateSpec(f)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a directory")

	// A non-existent root.
	_, err = locateSpec(filepath.Join(t.TempDir(), "does", "not", "exist"))
	require.Error(t, err)

	// A directory that HAS a docs/leveelang-spec.md but is not the LEVEE spec
	// (a decoy file must not be rewritten).
	decoyRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(decoyRoot, "docs"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(decoyRoot, "docs", "leveelang-spec.md"),
		[]byte("# some other spec\n"), 0o600))
	_, err = locateSpec(decoyRoot)
	require.Error(t, err, "a decoy markdown file must be rejected, not rewritten")
	assert.Contains(t, err.Error(), "does not look like the LEVEE spec")
}

// TestLocateSpecFindsTheRealRepositoryRoot: the happy path must still work, or
// the tests above would pass for the wrong reason.
func TestLocateSpecFindsTheRealRepositoryRoot(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	got, err := locateSpec(root)
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(got.path, filepath.Join("docs", "leveelang-spec.md")), got.path)
}

// TestLocateReadmeAndPositioningRefuseDecoys is the same G703 guard as
// TestLocateSpecRefusesForeignRoots, applied to the two targets that carry the
// proto census: a same-named file that is not the real document must be
// rejected, not rewritten.
func TestLocateReadmeAndPositioningRefuseDecoys(t *testing.T) {
	readmeDecoy := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(readmeDecoy, "README.md"), []byte("# not the project\n"), 0o600))
	_, err := locateReadme(readmeDecoy)
	require.Error(t, err, "a decoy README.md must be rejected")
	assert.Contains(t, err.Error(), "LEVEE README")

	positioningDecoy := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(positioningDecoy, "docs"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(positioningDecoy, "docs", "product-positioning.md"),
		[]byte("# not the positioning doc\n"), 0o600))
	_, err = locatePositioning(positioningDecoy)
	require.Error(t, err, "a decoy product-positioning.md must be rejected")
	assert.Contains(t, err.Error(), "LEVEE product positioning")

	// The happy path must still work, or the refusals above would pass for the
	// wrong reason.
	for _, locate := range []func(string) (genPath, error){locateReadme, locatePositioning} {
		_, err := locate(repoRootForTest(t))
		require.NoError(t, err)
	}
}

// TestProtoScaleCensusIsNotVacuous: an empty census means the descriptors were
// not linked in, and rendering zeros would let the docs claim the API has no
// RPCs while every gate stayed green.
func TestProtoScaleCensusIsNotVacuous(t *testing.T) {
	c := protoCensusFromDescriptors()
	assert.Greater(t, c.total(), 0)
	assert.Greater(t, c.changeRPCs, 0)
	assert.Greater(t, c.services, 0)
	assert.Equal(t, c.total(), c.leveeRPCs+c.extraRPCs)

	line := renderProtoScale(".")
	assert.Contains(t, line, fmt.Sprintf("%d 个 gRPC RPC", c.total()))
	assert.Contains(t, line, fmt.Sprintf("**%d 个**挂在 `ChangeService`", c.changeRPCs))
}

// TestCommittedProtoScaleBlocksMatchTheRenderer: the committed blocks must equal
// what the generator would write right now. The CI docs-regenerate job proves
// this too, but asserting it here names the offending file in the failure.
func TestCommittedProtoScaleBlocksMatchTheRenderer(t *testing.T) {
	b := block{"proto-scale", renderProtoScale}
	for _, locate := range []func(string) (genPath, error){locateReadme, locatePositioning} {
		p, err := locate(repoRootForTest(t))
		require.NoError(t, err)
		data, err := os.ReadFile(p.path)
		require.NoError(t, err)
		updated, err := replaceBlockMarked(string(data), b, beginFmt, endFmt, ".")
		require.NoError(t, err)
		assert.Equal(t, string(data), updated,
			"%s: committed proto-scale block is stale — run `go run ./internal/docgen`", p.path)
	}
}

// TestReplaceBlockIsIdempotent is the property the whole tool rests on: running
// the generator twice must produce the same bytes, or CI would flag a diff on
// every run and people would start ignoring the check.
func TestReplaceBlockIsIdempotent(t *testing.T) {
	const doc = "intro\n\n<!-- BEGIN GENERATED: x -->\nstale content\n<!-- END GENERATED: x -->\n\noutro\n"
	b := block{"x", func(string) string { return "fresh\n" }}

	once, err := replaceBlockMarked(doc, b, beginFmt, endFmt, ".")
	require.NoError(t, err)
	twice, err := replaceBlockMarked(once, b, beginFmt, endFmt, ".")
	require.NoError(t, err)

	assert.Equal(t, once, twice)
	assert.Contains(t, once, "fresh")
	assert.NotContains(t, once, "stale content")
	assert.Contains(t, once, "intro")
	assert.Contains(t, once, "outro", "text outside the markers must survive")
}

// TestReplaceBlockRejectsMissingMarkers: a generator that silently stops
// finding its anchor is the same failure it was built to prevent, wearing a
// disguise.
func TestReplaceBlockRejectsMissingMarkers(t *testing.T) {
	b := block{"x", func(string) string { return "fresh\n" }}

	_, err := replaceBlockMarked("no markers here\n", b, beginFmt, endFmt, ".")
	require.Error(t, err, "missing BEGIN must be an error")

	_, err = replaceBlockMarked("<!-- BEGIN GENERATED: x -->\nbody\n", b, beginFmt, endFmt, ".")
	require.Error(t, err, "missing END must be an error")

	// A block whose END precedes its BEGIN is malformed, not "empty".
	_, err = replaceBlockMarked("<!-- END GENERATED: x -->\n<!-- BEGIN GENERATED: x -->\n", b, beginFmt, endFmt, ".")
	require.Error(t, err)
}

// TestRunStatusTableCoversEveryStatus guards the gloss switch: a status added
// to runstatus without documentation renders the placeholder, and this test
// turns that into a failure instead of a quietly unhelpful table row.
func TestRunStatusTableCoversEveryStatus(t *testing.T) {
	table := renderRunStatus(".")
	for _, s := range runstatus.All {
		assert.Contains(t, table, "`"+s+"`", "status %q missing from the generated table", s)
		assert.NotContains(t, statusMeaning(s), "缺少说明",
			"status %q has no gloss in docgen.statusMeaning", s)
	}
	assert.NotContains(t, table, "缺少说明")
}

// TestRunStatusTableStatesTheDoubleUndoRule pins the two facts an operator
// most needs and that the hand-written table got wrong: only rolled_back means
// restored, and a clean rollback cannot be rolled back again.
func TestRunStatusTableStatesTheDoubleUndoRule(t *testing.T) {
	row := func(status string) string {
		for _, line := range strings.Split(renderRunStatus("."), "\n") {
			if strings.HasPrefix(line, "| `"+status+"`") {
				return line
			}
		}
		return ""
	}
	require.NotEmpty(t, row(runstatus.StatusRolledBack))
	assert.Contains(t, row(runstatus.StatusRolledBack), "状态已恢复")

	rb := row(runstatus.StatusRolledBack)
	assert.Contains(t, rb, "| 是 |", "a clean rollback IS terminal")
	assert.True(t, strings.HasSuffix(strings.TrimSpace(rb), "| 否 |"),
		"a clean rollback must NOT be re-drivable by RollbackChange, got: %s", rb)

	assert.True(t, strings.HasSuffix(strings.TrimSpace(row(runstatus.StatusRolledBackPartial)), "| 是 |"),
		"a partial rollback IS a rollback remedy entry point")
}

// TestBatchStrategyTableMatchesTheSingleList keeps the generated table and the
// parser/generator vocabulary mechanically identical.
func TestBatchStrategyTableMatchesTheSingleList(t *testing.T) {
	table := renderBatchStrategy(".")
	for _, s := range dsl.BatchStrategies {
		assert.Contains(t, table, "`"+s+"`")
		assert.NotContains(t, batchSemantics(s), "缺少说明",
			"batch strategy %q has no gloss in docgen.batchSemantics", s)
	}
	for _, retired := range []string{"count", "by-tag", "by-group"} {
		assert.NotContains(t, table, "`"+retired+"`", "retired strategy must not reappear")
	}
}

// TestApprovalTableReflectsTheCode pins the three columns that were wrong
// before generation: the emergency timeout, and the fact that standard does
// NOT reject on timeout.
func TestApprovalTableReflectsTheCode(t *testing.T) {
	table := renderApprovalLevels(".")
	mgr := approval.NewLevelManager()

	for _, level := range []string{approval.LevelStandard, approval.LevelHigh, approval.LevelEmergency} {
		cfg, err := mgr.Get(level)
		require.NoError(t, err)
		assert.Contains(t, table, "`"+level+"`")
		assert.Contains(t, table, humanDuration(cfg.Timeout))
		assert.Contains(t, table, escalationText(cfg.EscalationPolicy))
	}

	std, err := mgr.Get(approval.LevelStandard)
	require.NoError(t, err)
	high, err := mgr.Get(approval.LevelHigh)
	require.NoError(t, err)

	assert.Contains(t, escalationText(std.EscalationPolicy),
		"不会自动驳回", "standard must not claim it rejects on timeout")
	assert.Contains(t, escalationText(high.EscalationPolicy),
		approval.LevelEmergency, "high escalates to emergency")
}

// TestHumanDurationDoesNotHalveTheWindow is a regression test for a bug this
// generator itself shipped on its first run: dividing by 24h while printing an
// "h" suffix rendered the standard tier's 24-hour timeout as "1h".
func TestHumanDurationDoesNotHalveTheWindow(t *testing.T) {
	assert.Equal(t, "1d", humanDuration(24*time.Hour))
	assert.Equal(t, "4h", humanDuration(4*time.Hour))
	assert.Equal(t, "30m", humanDuration(30*time.Minute))
	assert.Equal(t, "15m", humanDuration(15*time.Minute))
	assert.Equal(t, "无超时", humanDuration(0))
	assert.Equal(t, "1m30s", humanDuration(90*time.Second)) // falls through to Duration.String()
}
