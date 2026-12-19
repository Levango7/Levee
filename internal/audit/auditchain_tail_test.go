package audit

// Tests for SealTail — the incremental seal Record now uses.
//
// What these pin down:
//   - the steady state costs no writes, and a write reads only the unsealed
//     suffix rather than the whole sealed prefix (the property that fixes the
//     O(N) write path);
//   - every legality case the full Seal handles still heals: a suffix appended
//     normally, a backdated row that sorts before the sealed tail, and a row
//     that lands in the middle of an already-sealed chain;
//   - tamper detection is unchanged at the two points SealTail still checks:
//     the immediate predecessor and everything in the suffix;
//   - the accepted trade-off is explicit: content altered in the sealed
//     prefix is reported by Verify, not by the next write.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/metrics"
	"github.com/nexus/levee/internal/state"
)

func TestAuditChain_SealTail_SteadyStateWritesNothing(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	writeAudits(t, store, "steady", 3, time.Now().UTC())

	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	n, err := b.SealTail(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n, "a fully sealed chain needs no writes")

	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.True(t, result.Valid, "failures: %+v", result.Failures)
	assert.Equal(t, 3, result.Count)
}

func TestAuditChain_SealTail_SealsUnsealedSuffix(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	base := time.Now().UTC()
	writeAudits(t, store, "pre", 2, base)
	insertAudits(t, store, "suf", 4, base.Add(time.Hour))

	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	n, err := b.SealTail(ctx)
	require.NoError(t, err)
	assert.Equal(t, 4, n, "only the four unsealed rows are written")

	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.True(t, result.Valid, "failures: %+v", result.Failures)
	assert.Equal(t, 6, result.Count)
	assert.Equal(t, 0, result.Unsealed)

	again, err := b.SealTail(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, again)
}

// TestAuditChain_SealTail_HealsMidChainGap simulates the row a concurrent
// writer can land BEHIND the cursor: it sorts between two rows that are already
// sealed. SealTail must start at that row and relink everything after it, not
// leave a permanent hole.
func TestAuditChain_SealTail_HealsMidChainGap(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	base := time.Now().UTC()
	writeAudits(t, store, "gap", 5, base) // gap-0 .. gap-4 at 1ms spacing

	require.NoError(t, store.CreateAudit(ctx, &state.Audit{
		ID: "gap-mid", RunID: "run-mid", Action: "login", Actor: "carol",
		Result: "success", Timestamp: base.Add(1500 * time.Microsecond),
	}))

	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	n, err := b.SealTail(ctx)
	require.NoError(t, err)
	assert.Equal(t, 4, n, "the newcomer plus the three sealed rows it displaces")

	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.True(t, result.Valid, "failures: %+v", result.Failures)
	assert.Equal(t, 6, result.Count)
}

func TestAuditChain_SealTail_RelinksBackdatedRow(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	base := time.Now().UTC()
	writeAudits(t, store, "late", 3, base.Add(time.Hour))
	require.NoError(t, store.CreateAudit(ctx, &state.Audit{
		ID: "late-early", RunID: "run-early", Action: "login", Actor: "zoe",
		Result: "success", Timestamp: base,
	}))

	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	n, err := b.SealTail(ctx)
	require.NoError(t, err)
	assert.Equal(t, 4, n, "the earlier-sorting newcomer plus the three it displaces")

	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.True(t, result.Valid, "failures: %+v", result.Failures)
	assert.Equal(t, 4, result.Count)
}

// TestAuditChain_SealTail_RefusesTamperedPredecessor is the write-time check
// that survives the move to incremental sealing: the row directly in front of
// the first unsealed one is re-hashed on every write.
func TestAuditChain_SealTail_RefusesTamperedPredecessor(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	base := time.Now().UTC()
	writeAudits(t, store, "pt", 3, base)

	dropWORMTriggers(t, store)
	_, err := store.DB().ExecContext(ctx,
		`UPDATE audit SET result = 'rolled_back', actor = 'mallory' WHERE id = 'pt-2'`)
	require.NoError(t, err)
	insertAudits(t, store, "after", 1, base.Add(time.Hour))

	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	_, err = b.SealTail(ctx)
	require.ErrorIs(t, err, ErrChainBroken)

	stored, err := store.GetAudit(ctx, "after-0")
	require.NoError(t, err)
	assert.Empty(t, stored.CurrHash, "a refused seal must leave the new row unsealed, not chain onto tampered evidence")

	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.False(t, result.Valid)
}

// TestAuditChain_SealTail_DetectsTamperInsideSuffix pins that the walk from the
// first unsealed row onward still uses Seal's self-inconsistency rule.
func TestAuditChain_SealTail_DetectsTamperInsideSuffix(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	base := time.Now().UTC()
	writeAudits(t, store, "sx", 3, base)

	dropWORMTriggers(t, store)
	_, err := store.DB().ExecContext(ctx,
		`UPDATE audit SET result = 'rolled_back' WHERE id = 'sx-2'`)
	require.NoError(t, err)

	// An unsealed earlier row forces the tail walk to start before sx-2.
	require.NoError(t, store.CreateAudit(ctx, &state.Audit{
		ID: "sx-gap", RunID: "run-gap", Action: "login", Actor: "carol",
		Result: "success", Timestamp: base.Add(1500 * time.Microsecond),
	}))

	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	_, err = b.SealTail(ctx)
	require.ErrorIs(t, err, ErrChainBroken)
}

// TestAuditChain_SealTail_DoesNotRecheckSealedPrefix documents the trade-off
// this change makes. Content altered in the sealed prefix is no longer detected
// by the next audit write — it is detected by Verify (and by the WORM triggers
// at the database). Keeping this test means a future change that silently turns
// SealTail back into a full walk, or claims re-verification it does not do,
// fails here first.
func TestAuditChain_SealTail_DoesNotRecheckSealedPrefix(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	base := time.Now().UTC()
	writeAudits(t, store, "pf", 4, base)

	dropWORMTriggers(t, store)
	_, err := store.DB().ExecContext(ctx,
		`UPDATE audit SET result = 'rolled_back', actor = 'mallory' WHERE id = 'pf-0'`)
	require.NoError(t, err)
	insertAudits(t, store, "newtail", 1, base.Add(time.Hour))

	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	_, err = b.SealTail(ctx)
	require.NoError(t, err, "the tampered row is in the sealed prefix, which SealTail does not re-read")

	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.False(t, result.Valid, "full Verify must still catch the tampered prefix")
	require.NotEmpty(t, result.Failures)
	assert.Equal(t, "pf-0", result.Failures[0].AuditID)

	_, err = b.Seal(ctx)
	require.ErrorIs(t, err, ErrChainBroken, "the full-chain Seal still refuses the tampered row")
}

func TestAuditChain_SealTail_ConcurrentSealsAreSafe(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()
	insertAudits(t, store, "cc", 25, time.Now().UTC())

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			b, err := NewAuditChainBuilder(store)
			if err != nil {
				errs[i] = err
				return
			}
			_, errs[i] = b.SealTail(ctx)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "goroutine %d", i)
	}

	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.True(t, result.Valid, "concurrent tail seals must not fork the chain: %+v", result.Failures)
	assert.Equal(t, 25, result.Count)
}

// TestAuditChain_ConcurrentRecordsRemainValid is the regression test for the
// race the soak driver (tests/soak) found: concurrent Record calls can seal a
// row from a prefix that is already stale, leaving two self-consistent rows
// linked to each other incorrectly. No row is left unsealed in that outcome,
// so every later SealTail sees "steady state" and the corruption is only
// visible to Verify. SealTail now serialises walkers (in-process mutex + a
// database lock row); this test must stay green under the race detector.
func TestAuditChain_ConcurrentRecordsRemainValid(t *testing.T) {
	b, store := newAuditChainBuilder(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if err := Record(ctx, store, &state.Audit{
					ID:        fmt.Sprintf("conc-%d-%03d", w, i),
					Action:    "audit.concurrent",
					Actor:     "test",
					Result:    state.AuditResultSuccess,
					Timestamp: time.Now().UTC(),
				}); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.True(t, result.Valid, "concurrent Records must not fork the chain: %+v", result.Failures)
	assert.Equal(t, 160, result.Count)
	assert.Zero(t, result.Unsealed)

	lock, err := store.GetLockByScope(ctx, sealLockScope)
	require.NoError(t, err)
	assert.Nil(t, lock, "the seal lock must be released after each Record")
}

// countingReadStore counts how many audit rows the chain read returns, so a
// test can assert that a write does not walk the sealed prefix.
type countingReadStore struct {
	state.Store
	auditChainRows int
}

func (s *countingReadStore) ListAuditChainPage(ctx context.Context, after *state.AuditCursor, limit int, tenantID string) ([]*state.Audit, error) {
	page, err := s.Store.ListAuditChainPage(ctx, after, limit, tenantID)
	s.auditChainRows += len(page)
	return page, err
}

// TestAuditChain_RecordReadsOnlyTheUnsealedSuffix is the property the change is
// for: with 50 sealed rows behind it, one Record call reads the one row it is
// sealing — not the 50-row prefix.
func TestAuditChain_RecordReadsOnlyTheUnsealedSuffix(t *testing.T) {
	_, sqlite := newAuditChainBuilder(t)
	ctx := context.Background()
	base := time.Now().UTC()
	writeAudits(t, sqlite, "inc", 50, base)

	counting := &countingReadStore{Store: sqlite}
	require.NoError(t, Record(ctx, counting, &state.Audit{
		ID: "inc-last", RunID: "run-last", Action: "apply", Actor: "alice",
		Result: "success", Timestamp: base.Add(time.Hour),
	}))
	assert.LessOrEqual(t, counting.auditChainRows, 2,
		"Record must not walk the sealed prefix: read %d rows for a 50-row chain", counting.auditChainRows)

	b, err := NewAuditChainBuilder(sqlite)
	require.NoError(t, err)
	result, err := b.Verify(ctx)
	require.NoError(t, err)
	assert.True(t, result.Valid, "failures: %+v", result.Failures)
	assert.Equal(t, 51, result.Count)
}

// TestAuditChain_RecordAndVerifyObserveDurationMetrics pins that the two
// histograms are actually fed by the production paths: one observation per
// Record seal and one per Verify.
func TestAuditChain_RecordAndVerifyObserveDurationMetrics(t *testing.T) {
	_, store := newAuditChainBuilder(t)
	ctx := context.Background()

	sealBefore := metrics.Default.AuditSealCount()
	writeAudits(t, store, "metric", 2, time.Now().UTC())
	assert.Equal(t, sealBefore+2, metrics.Default.AuditSealCount(), "Record observes one seal per audit write")

	verifyBefore := metrics.Default.AuditVerifyCount()
	b, err := NewAuditChainBuilder(store)
	require.NoError(t, err)
	_, err = b.Verify(ctx)
	require.NoError(t, err)
	assert.Equal(t, verifyBefore+1, metrics.Default.AuditVerifyCount(), "Verify observes one duration per call")
}
