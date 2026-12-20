package audit

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/state"
)

// seedLegacyAuditChain writes n rows directly and seals them using the supplied
// digest formula, returning their ids in chain order and their stored hashes.
func seedLegacyAuditChain(t *testing.T, store state.Store, prefix string, n int, base time.Time, digest func(string) string) ([]string, map[string]string) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		require.NoError(t, store.CreateAudit(ctx, &state.Audit{
			ID:        prefix + "-" + string(rune('0'+i)),
			RunID:     "run-legacy",
			Action:    "apply",
			Actor:     "alice",
			Target:    "host-legacy",
			Result:    "success",
			Timestamp: base.Add(time.Duration(i) * time.Second),
		}))
	}
	rows, err := store.ListAuditChainPage(ctx, nil, 100, "")
	require.NoError(t, err)
	require.Len(t, rows, n)
	prev := ""
	hashes := make(map[string]string, n)
	ids := make([]string, 0, n)
	for _, a := range rows {
		h := digest(auditCanonical(a, prev))
		require.NoError(t, store.UpdateAuditChain(ctx, a.ID, prev, h))
		prev = h
		ids = append(ids, a.ID)
		hashes[a.ID] = h
	}
	return ids, hashes
}

func assertLegacyRowsPreserved(t *testing.T, store state.Store, ids []string, hashes map[string]string) {
	t.Helper()
	ctx := context.Background()
	for _, id := range ids {
		got, err := store.GetAudit(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, hashes[id], got.CurrHash, "historical row %s must not be rewritten", id)
		assert.False(t, isKeyedDigest(got.CurrHash), "historical row %s must keep its pre-epoch shape", id)
	}
}

func assertChainVerifies(t *testing.T, b *AuditChainBuilder, wantCount int) {
	t.Helper()
	result, err := b.Verify(context.Background())
	require.NoError(t, err)
	assert.True(t, result.Valid, "failures: %+v", result.Failures)
	assert.Equal(t, wantCount, result.Count)
	assert.Equal(t, 0, result.Unsealed)
}

// TestAuditChain_SealTailPreservesPreEpochKeyedRows is the upgrade regression:
// v1.26.1 wrote keyed audit digests as bare HMAC hex without the "k<fp>:"
// epoch tag. rc.1/rc.2's Seal/SealTail compared every stored row against the
// tagged formula, treated valid historical rows as tampered, and left every
// new audit row unsealed. Record (SealTail) must preserve old rows at their
// stored position and chain new rows onto their stored hashes.
func TestAuditChain_SealTailPreservesPreEpochKeyedRows(t *testing.T) {
	unsetHMACKey(t)
	setHMACKey(t, keyA)
	b, store := newAuditChainBuilder(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)

	ids, hashes := seedLegacyAuditChain(t, store, "pre", 2, base, legacyKeyedDigest)
	assertChainVerifies(t, b, 2)

	// Production write path: Record appends and seals through SealTail.
	require.NoError(t, Record(ctx, store, &state.Audit{
		ID:        "new-1",
		RunID:     "run-new",
		Action:    "rollback",
		Actor:     "bob",
		Target:    "host-legacy",
		Result:    "rolled_back",
		Timestamp: base.Add(4 * time.Second),
	}))

	assertLegacyRowsPreserved(t, store, ids, hashes)
	tail, err := store.GetAudit(ctx, "new-1")
	require.NoError(t, err)
	assert.True(t, isKeyedDigest(tail.CurrHash), "new tail must carry the current key epoch tag: %q", tail.CurrHash)
	assertChainVerifies(t, b, 3)

	sealed, err := b.SealTail(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, sealed, "a seal over a valid mixed legacy/tagged chain must write nothing")
}

// TestAuditChain_SealPreservesPreEpochKeyedRows exercises the full-chain Seal
// path on a legacy keyed chain with an unsealed tail.
func TestAuditChain_SealPreservesPreEpochKeyedRows(t *testing.T) {
	unsetHMACKey(t)
	setHMACKey(t, keyA)
	b, store := newAuditChainBuilder(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)

	ids, hashes := seedLegacyAuditChain(t, store, "full", 2, base, legacyKeyedDigest)
	// Append an unsealed row without going through Record/SealTail.
	require.NoError(t, store.CreateAudit(ctx, &state.Audit{
		ID:        "full-new",
		RunID:     "run-new",
		Action:    "rollback",
		Actor:     "bob",
		Target:    "host-legacy",
		Result:    "rolled_back",
		Timestamp: base.Add(4 * time.Second),
	}))

	sealed, err := b.Seal(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, sealed, "only the unsealed tail row is written")

	assertLegacyRowsPreserved(t, store, ids, hashes)
	tail, err := store.GetAudit(ctx, "full-new")
	require.NoError(t, err)
	assert.True(t, isKeyedDigest(tail.CurrHash), "new tail must carry the current key epoch tag")
	assertChainVerifies(t, b, 3)

	sealed, err = b.Seal(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, sealed, "a second Seal over the mixed chain must be a no-op")
}

// TestAuditChain_SealPathsStillRefuseTamperedLegacyRow proves the legacy
// fallback only accepts a row whose content still matches its stored hash, on
// both the full Seal path and SealTail's predecessor self-check.
func TestAuditChain_SealPathsStillRefuseTamperedLegacyRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		seal func(*AuditChainBuilder) error
	}{
		{name: "seal", seal: func(b *AuditChainBuilder) error { _, err := b.Seal(context.Background()); return err }},
		{name: "seal-tail", seal: func(b *AuditChainBuilder) error {
			_, err := b.SealTail(context.Background())
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unsetHMACKey(t)
			setHMACKey(t, keyA)
			b, store := newAuditChainBuilder(t)
			ctx := context.Background()
			base := time.Now().UTC().Add(-time.Hour)

			ids, hashes := seedLegacyAuditChain(t, store, "tamper-"+tc.name, 2, base, legacyKeyedDigest)
			dropWORMTriggers(t, store)
			// Alter the predecessor row's content; its stored hashes stay.
			_, err := store.DB().ExecContext(ctx, `UPDATE audit SET actor = 'mallory' WHERE id = ?`, ids[1])
			require.NoError(t, err)

			// A new unsealed row must not launder the altered legacy row.
			require.NoError(t, store.CreateAudit(ctx, &state.Audit{
				ID:        "new-after-tamper-" + tc.name,
				RunID:     "run-new",
				Action:    "apply",
				Actor:     "alice",
				Target:    "host-legacy",
				Result:    "success",
				Timestamp: base.Add(4 * time.Second),
			}))
			err = tc.seal(b)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrChainBroken)

			after, err := store.GetAudit(ctx, ids[1])
			require.NoError(t, err)
			assert.Equal(t, hashes[ids[1]], after.CurrHash, "seal must not rewrite the tampered row")
			assert.Equal(t, "mallory", after.Actor)
			newRow, err := store.GetAudit(ctx, "new-after-tamper-"+tc.name)
			require.NoError(t, err)
			assert.Empty(t, newRow.CurrHash, "seal must not extend the chain past the tampered predecessor")
		})
	}
}

func isKeyedDigest(h string) bool {
	return len(h) >= keyEpochTagLen && h[0] == 'k' && h[keyEpochTagLen-1] == ':'
}
