package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newProposalAcceptanceTestStore(t *testing.T) (*SQLiteStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proposal-acceptance.db")
	store, err := NewSQLiteStore(context.Background(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func proposalAcceptanceRecord(proposalID, key string) *ProposalAcceptanceRecord {
	now := time.Now().UTC()
	return &ProposalAcceptanceRecord{
		TenantID: "tenant-a", ProposalID: proposalID, Revision: 1,
		IdempotencyKey: key, ProposalDigest: "digest-" + key,
		ProposalPayload: `{"proposal_id":"` + proposalID + `"}`,
		ChangeID:        "run-" + proposalID, State: "received", ApprovalState: "not_compiled",
		ErrorsJSON: "[]", ReceivedAt: now, UpdatedAt: now,
	}
}

func TestProposalAcceptanceReserveIsConcurrentOnceAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	store, path := newProposalAcceptanceTestStore(t)

	const callers = 24
	var createdCount, existingCount atomic.Int32
	ids := make(chan string, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			rec, created, err := store.ReserveProposalAcceptance(ctx, proposalAcceptanceRecord("proposal-1", "key-1"))
			require.NoError(t, err)
			require.NotNil(t, rec)
			ids <- rec.ChangeID
			if created {
				createdCount.Add(1)
			} else {
				existingCount.Add(1)
			}
		}()
	}
	wg.Wait()
	close(ids)
	assert.Equal(t, int32(1), createdCount.Load(), "exactly one submission may reserve the revision")
	assert.Equal(t, int32(callers-1), existingCount.Load())
	wantID := ""
	for id := range ids {
		if wantID == "" {
			wantID = id
		}
		assert.Equal(t, wantID, id, "every replay must see the one reserved Change")
	}

	var rows int
	require.NoError(t, store.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ai_proposal_acceptances WHERE tenant_id=? AND proposal_id=? AND revision=?`,
		"tenant-a", "proposal-1", 1).Scan(&rows))
	assert.Equal(t, 1, rows)
	require.NoError(t, store.Close())

	reopened, err := NewSQLiteStore(ctx, path)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	rec, err := reopened.GetProposalAcceptance(ctx, "tenant-a", "proposal-1", 1)
	require.NoError(t, err)
	require.NotNil(t, rec, "a restart must not lose the accepted revision")
	assert.Equal(t, wantID, rec.ChangeID)
	assert.Equal(t, "key-1", rec.IdempotencyKey)
	assert.Equal(t, `{"proposal_id":"proposal-1"}`, rec.ProposalPayload,
		"the accepted proposal snapshot must survive restart")
}

func TestProposalAcceptanceIdempotencyKeyConflictReturnsOwner(t *testing.T) {
	ctx := context.Background()
	store, _ := newProposalAcceptanceTestStore(t)

	first := proposalAcceptanceRecord("proposal-1", "shared-key")
	_, created, err := store.ReserveProposalAcceptance(ctx, first)
	require.NoError(t, err)
	require.True(t, created)

	second := proposalAcceptanceRecord("proposal-2", "shared-key")
	existing, created, err := store.ReserveProposalAcceptance(ctx, second)
	require.NoError(t, err)
	assert.False(t, created)
	require.NotNil(t, existing, "the unique-key loser must be told which accepted revision owns the key")
	assert.Equal(t, "proposal-1", existing.ProposalID)
	assert.Equal(t, first.ChangeID, existing.ChangeID)
}

func TestProposalAcceptanceLeaseAndOwnerBoundUpdate(t *testing.T) {
	ctx := context.Background()
	store, _ := newProposalAcceptanceTestStore(t)
	rec, created, err := store.ReserveProposalAcceptance(ctx, proposalAcceptanceRecord("proposal-lease", "lease-key"))
	require.NoError(t, err)
	require.True(t, created)
	now := time.Now().UTC()

	claimed, err := store.ClaimProposalCompilation(ctx, "tenant-a", rec.ProposalID, 1, "owner-1", now, now.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	claimed, err = store.ClaimProposalCompilation(ctx, "tenant-a", rec.ProposalID, 1, "owner-2", now, now.Add(time.Minute))
	require.NoError(t, err)
	assert.False(t, claimed, "a live lease must have exactly one compiler")

	rec.State = "draft_created"
	rec.ApprovalState = "not_compiled"
	rec.PlanHash = "plan-hash"
	rec.UpdatedAt = now.Add(time.Second)
	updated, err := store.UpdateProposalAcceptance(ctx, rec, "owner-2")
	require.NoError(t, err)
	assert.False(t, updated, "a non-owner must not publish compilation output")

	rec.State = "needs_repair"
	rec.ErrorsJSON = `[{"code":"plan_failed","message":"engine failed","retryable":true}]`
	updated, err = store.UpdateProposalAcceptance(ctx, rec, "owner-1")
	require.NoError(t, err)
	require.True(t, updated)
	got, err := store.GetProposalAcceptance(ctx, "tenant-a", rec.ProposalID, 1)
	require.NoError(t, err)
	assert.Equal(t, "needs_repair", got.State)
	assert.Contains(t, got.ErrorsJSON, "plan_failed")

	// An expired lease can be reclaimed so a crashed compiler cannot strand
	// the revision forever.
	later := now.Add(2 * time.Minute)
	claimed, err = store.ClaimProposalCompilation(ctx, "tenant-a", rec.ProposalID, 1, "owner-3", later, later.Add(time.Minute))
	require.NoError(t, err)
	assert.True(t, claimed)
}

func TestProposalAcceptancePostgresReserveAndLease(t *testing.T) {
	if os.Getenv("LEVEE_PG_TEST_DSN") == "" {
		t.Skip("LEVEE_PG_TEST_DSN not set; skipping PostgreSQL proposal acceptance test")
	}
	store, cleanup := newPGTestStore(t)
	defer cleanup()
	ctx := context.Background()

	const callers = 12
	var createdCount atomic.Int32
	errs := make(chan error, callers)
	ids := make(chan string, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			rec, created, err := store.ReserveProposalAcceptance(ctx, proposalAcceptanceRecord("pg-proposal", "pg-key"))
			if err != nil {
				errs <- err
				return
			}
			if rec == nil {
				errs <- errors.New("nil proposal acceptance")
				return
			}
			if created {
				createdCount.Add(1)
			}
			ids <- rec.ChangeID
		}()
	}
	wg.Wait()
	close(errs)
	close(ids)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), createdCount.Load(), "PostgreSQL must reserve a revision exactly once")
	want := ""
	for id := range ids {
		if want == "" {
			want = id
		}
		assert.Equal(t, want, id)
	}

	now := time.Now().UTC()
	claimed, err := store.ClaimProposalCompilation(ctx, "tenant-a", "pg-proposal", 1, "pg-owner", now, now.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	rec, err := store.GetProposalAcceptance(ctx, "tenant-a", "pg-proposal", 1)
	require.NoError(t, err)
	require.NotNil(t, rec)
	rec.State = "draft_created"
	rec.UpdatedAt = now
	ok, err := store.UpdateProposalAcceptance(ctx, rec, "pg-owner")
	require.NoError(t, err)
	require.True(t, ok)
}

func TestProposalAcceptanceTenantScopedLookup(t *testing.T) {
	ctx := context.Background()
	store, _ := newProposalAcceptanceTestStore(t)
	_, created, err := store.ReserveProposalAcceptance(ctx, proposalAcceptanceRecord("proposal-tenant", "tenant-key"))
	require.NoError(t, err)
	require.True(t, created)

	other, err := store.GetProposalAcceptance(ctx, "tenant-b", "proposal-tenant", 1)
	require.NoError(t, err)
	assert.Nil(t, other)
	other, err = store.GetProposalAcceptanceByKey(ctx, "tenant-b", "tenant-key")
	require.NoError(t, err)
	assert.Nil(t, other)
}
