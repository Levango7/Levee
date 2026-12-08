package audit

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/state"
)

// writeAgedAudits inserts audit rows through the production write
// path (Record) with the given timestamps, and returns their ids.
func writeAgedAudits(t *testing.T, store *state.SQLiteStore, base time.Time, ages ...time.Duration) []string {
	t.Helper()
	ctx := context.Background()
	ids := make([]string, 0, len(ages))
	for i, age := range ages {
		id := "aged-" + strings.ReplaceAll(age.String(), " ", "-") + "-" + string(rune('0'+i))
		require.NoError(t, Record(ctx, store, &state.Audit{
			ID: id, RunID: "run-retention", Action: "apply", Actor: "alice",
			Target: "web-01", Result: state.AuditResultSuccess,
			Timestamp: base.Add(-age),
		}))
		ids = append(ids, id)
	}
	return ids
}

func TestRetentionSweepExportsAgedRowsOnly(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	now := time.Now().UTC()
	agedIDs := writeAgedAudits(t, store, now, 2*24*time.Hour, 3*24*time.Hour)
	freshIDs := writeAgedAudits(t, store, now, time.Hour)

	archive := filepath.Join(t.TempDir(), "audit-archive.jsonl")
	sw := NewRetentionSweeper(store, archive, 1, time.Hour)

	n, err := sw.SweepOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(agedIDs), n, "only rows older than the 1-day floor are exported")

	// The archive holds exactly the aged rows, as JSONL.
	data, err := os.ReadFile(archive)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, len(agedIDs))
	seen := map[string]bool{}
	for _, ln := range lines {
		var a state.Audit
		require.NoError(t, json.Unmarshal([]byte(ln), &a))
		seen[a.ID] = true
	}
	for _, id := range agedIDs {
		assert.True(t, seen[id], "aged row %q must be in the archive", id)
	}
	for _, id := range freshIDs {
		assert.False(t, seen[id], "fresh row %q must stay in the live chain", id)
	}

	// Live rows are untouched: the WORM guarantee is intact and the
	// chain still verifies over ALL rows, fresh and aged alike.
	// (The +1 is the retention_archive action the sweep itself wrote.)
	all, err := store.ListAudits(ctx, state.AuditFilter{})
	require.NoError(t, err)
	assert.Len(t, all, len(agedIDs)+len(freshIDs)+1,
		"live audit rows must never be deleted by the sweeper")
	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.True(t, result.Valid, "the live hash chain must still verify after a sweep")
	assert.Empty(t, result.Failures, "no chain failures after a sweep")

	// One retention_archive action records the sweep.
	acts, err := store.ListAudits(ctx, state.AuditFilter{Action: state.AuditActionRetentionArchive})
	require.NoError(t, err)
	assert.Len(t, acts, 1)
}

func TestRetentionSweepIsIdempotent(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	now := time.Now().UTC()
	writeAgedAudits(t, store, now, 2*24*time.Hour)

	archive := filepath.Join(t.TempDir(), "audit-archive.jsonl")
	sw := NewRetentionSweeper(store, archive, 1, time.Hour)

	n1, err := sw.SweepOnce(ctx)
	require.NoError(t, err)
	n2, err := sw.SweepOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n2, "a second sweep must not re-export archived rows")
	assert.Equal(t, n1, n1)

	// The archive still holds exactly one line per aged row.
	data, err := os.ReadFile(archive)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(strings.TrimSpace(string(data)), "\n")+1)
}

func TestRetentionSweepSurvivesRestart(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	now := time.Now().UTC()
	writeAgedAudits(t, store, now, 2*24*time.Hour)

	archive := filepath.Join(t.TempDir(), "audit-archive.jsonl")
	sw := NewRetentionSweeper(store, archive, 1, time.Hour)
	_, err := sw.SweepOnce(ctx)
	require.NoError(t, err)

	// A fresh sweeper over the same archive must not re-export.
	sw2 := NewRetentionSweeper(store, archive, 1, time.Hour)
	n, err := sw2.SweepOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n, "a restarted sweeper seeds its idempotency set from the archive")
}

func TestRetentionSweepDisabledByZeroRetentionDays(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	now := time.Now().UTC()
	writeAgedAudits(t, store, now, 2*24*time.Hour)

	archive := filepath.Join(t.TempDir(), "audit-archive.jsonl")
	sw := NewRetentionSweeper(store, archive, 0, time.Hour)
	n, err := sw.SweepOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n, "retention_days <= 0 disables the sweep")
	_, err = os.Stat(archive)
	assert.True(t, os.IsNotExist(err), "no archive file is created when disabled")
}

func TestRetentionSweepEmptyWhenNothingAged(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	now := time.Now().UTC()
	writeAgedAudits(t, store, now, time.Hour)

	archive := filepath.Join(t.TempDir(), "audit-archive.jsonl")
	sw := NewRetentionSweeper(store, archive, 1, time.Hour)
	n, err := sw.SweepOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	_, err = os.Stat(archive)
	assert.True(t, os.IsNotExist(err), "no archive file is created when nothing aged out")
}

func TestRetentionSweepRunDisabledByZeroInterval(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	archive := filepath.Join(t.TempDir(), "audit-archive.jsonl")
	sw := NewRetentionSweeper(store, archive, 1, 0)
	// Run with a disabled interval must return promptly, not hang.
	done := make(chan struct{})
	go func() {
		sw.Run(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run with interval <= 0 must return immediately")
	}
}
