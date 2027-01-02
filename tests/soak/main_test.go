package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPercentileNearestRank(t *testing.T) {
	xs := []time.Duration{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	assert.Equal(t, time.Duration(1), percentile(xs, 0))
	assert.Equal(t, time.Duration(5), percentile(xs, 50))
	assert.Equal(t, time.Duration(10), percentile(xs, 95))
	assert.Equal(t, time.Duration(10), percentile(xs, 99))
	assert.Equal(t, time.Duration(10), percentile(xs, 100))
	assert.Equal(t, time.Duration(0), percentile(nil, 50))
}

func TestStatsOfEmptyAndMean(t *testing.T) {
	assert.Equal(t, writeStats{}, statsOf(nil))

	d := []time.Duration{2 * time.Millisecond, 4 * time.Millisecond, 6 * time.Millisecond}
	ws := statsOf(d)
	assert.Equal(t, 4.0, ws.MeanMs)
	assert.Equal(t, 6.0, ws.MaxMs)
	assert.Equal(t, 4.0, ws.P50Ms)
}

func TestRemainingWindow(t *testing.T) {
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := started.Add(10 * time.Hour)

	_, ok := remainingWindow(0, started, now)
	assert.False(t, ok, "budget 0 must report ok=false")
	_, ok = remainingWindow(-time.Hour, started, now)
	assert.False(t, ok, "negative budget must report ok=false")

	rem, ok := remainingWindow(72*time.Hour, started, now)
	assert.True(t, ok)
	assert.Equal(t, 62*time.Hour, rem)

	// Past the budget the remaining window is clamped to zero (never negative).
	rem, ok = remainingWindow(72*time.Hour, started, started.Add(80*time.Hour))
	assert.True(t, ok)
	assert.Equal(t, time.Duration(0), rem)
}

func TestLoadStartedAt(t *testing.T) {
	dir := t.TempDir()

	// Missing state is a fresh run, not an error.
	started, st, err := loadStartedAt(filepath.Join(dir, "missing.json"))
	require.NoError(t, err)
	assert.True(t, started.IsZero())
	assert.Equal(t, soakState{}, st)

	started, _, err = loadStartedAt("")
	require.NoError(t, err)
	assert.True(t, started.IsZero())

	wantStarted := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	want := soakState{Schema: stateSchema, StartedAt: wantStarted, VerifyChecks: 7, VerifiedCount: 42}
	require.NoError(t, writeJSONAtomic(filepath.Join(dir, "state.json"), want))
	gotStarted, got, err := loadStartedAt(filepath.Join(dir, "state.json"))
	require.NoError(t, err)
	assert.True(t, gotStarted.Equal(wantStarted))
	assert.Equal(t, 7, got.VerifyChecks)
	assert.Equal(t, 42, got.VerifiedCount)

	// Corrupt state must fail closed: guessing a new started_at would silently
	// reset a budget that is supposed to span restarts.
	corrupt := filepath.Join(dir, "corrupt.json")
	require.NoError(t, os.WriteFile(corrupt, []byte("{not json"), 0o600))
	_, _, err = loadStartedAt(corrupt)
	assert.Error(t, err)

	missingStart := filepath.Join(dir, "nostart.json")
	require.NoError(t, os.WriteFile(missingStart, []byte(`{"schema":"levee-soak-state/v1"}`), 0o600))
	_, _, err = loadStartedAt(missingStart)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "started_at"), "error should name the missing field: %v", err)
}

func TestWriteJSONAtomicLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	require.NoError(t, writeJSONAtomic(path, soakState{Schema: stateSchema, StartedAt: time.Now().UTC()}))
	_, err := os.Stat(path + ".tmp")
	assert.True(t, os.IsNotExist(err), "temp file left behind: %v", err)
	// Overwriting an existing state must work (os.Rename replaces the target).
	require.NoError(t, writeJSONAtomic(path, soakState{Schema: stateSchema, StartedAt: time.Now().UTC(), Done: true}))
}

func TestSoakIDUniqueAcrossResumedRuns(t *testing.T) {
	run1 := soakID(1000, 0, 1)
	run2 := soakID(2000, 0, 1)
	assert.NotEqual(t, run1, run2,
		"resumed run reused id %q: seq restarts at 0 every process, the run tag must differ", run1)
	assert.NotEqual(t, soakID(1000, 0, 1), soakID(1000, 1, 1), "writer index must be part of the id")
	assert.NotEqual(t, soakID(1000, 0, 1), soakID(1000, 0, 2), "seq must be part of the id")
}

func TestRateInterval(t *testing.T) {
	assert.Equal(t, time.Duration(0), rateInterval(0), "rate 0 must disable limiting")
	assert.Equal(t, time.Duration(0), rateInterval(-1), "negative rate must disable limiting")
	assert.Equal(t, 100*time.Millisecond, rateInterval(10))
	assert.Equal(t, 500*time.Millisecond, rateInterval(2))
	assert.GreaterOrEqual(t, rateInterval(1e12), time.Nanosecond, "extreme rate must clamp to >= 1ns")
}

func TestPreloadRows(t *testing.T) {
	cases := []struct {
		name     string
		resume   bool
		dbExists bool
		preload  int
		want     int
	}{
		{"fresh run seeds", false, false, 5000, 5000},
		{"fresh run over existing file still seeds (explicit)", false, true, 5000, 5000},
		{"resume existing db skips seeding", true, true, 5000, 0},
		{"resume without db behaves fresh", true, false, 5000, 5000},
		{"zero preload stays zero", false, false, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, preloadRows(tc.resume, tc.dbExists, tc.preload))
		})
	}
}

func TestResumeAlreadyDone(t *testing.T) {
	assert.False(t, resumeAlreadyDone(false, soakState{Done: true}), "a fresh run must not inherit done")
	assert.False(t, resumeAlreadyDone(true, soakState{Done: false}), "an unfinished run must resume")
	assert.True(t, resumeAlreadyDone(true, soakState{Done: true}), "a finished durable run must not start again")
}

func TestRunRefusesToOverwriteFinishedSummary(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	outPath := filepath.Join(dir, "summary.json")
	dbPath := filepath.Join(dir, "soak.db")
	require.NoError(t, writeJSONAtomic(statePath, soakState{
		Schema: stateSchema, StartedAt: time.Now().UTC(), Done: true,
		VerifyChecks: 288, VerifiedCount: 2578394,
	}))
	original := []byte("ARCHIVED 72H SUMMARY\n")
	require.NoError(t, os.WriteFile(outPath, original, 0o600))

	cfg := config{
		duration: time.Second, writers: 1, preload: 0, verifyEvery: 0,
		dbPath: dbPath, outPath: outPath, budget: 72 * time.Hour,
		resume: true, statePath: statePath, progressEvery: 0,
	}
	require.NoError(t, run(cfg))

	got, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Equal(t, original, got, "a completed run must not overwrite its archived summary")
	_, st, err := loadStartedAt(statePath)
	require.NoError(t, err)
	assert.True(t, st.Done)
	assert.Equal(t, 288, st.VerifyChecks)
	assert.Equal(t, 2578394, st.VerifiedCount)
	_, err = os.Stat(dbPath)
	assert.True(t, os.IsNotExist(err), "guard should return before opening/creating the database: %v", err)
}
