package state

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/runstatus"
)

func TestSQLiteRunQuotaIsAtomicAndUsesPersistedRunningRows(t *testing.T) {
	assertRunQuotaIsAtomicAndUsesPersistedRunningRows(t, newTestStore(t))
}

func TestPostgresRunQuotaIsAtomicAndUsesPersistedRunningRows(t *testing.T) {
	store, cleanup := newPGTestStore(t)
	defer cleanup()
	assertRunQuotaIsAtomicAndUsesPersistedRunningRows(t, store)
}

type quotaTestStore interface {
	Store
	ChangeIdempotencyStore
	RunQuotaStore
}

func assertRunQuotaIsAtomicAndUsesPersistedRunningRows(t *testing.T, store quotaTestStore) {
	t.Helper()
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		require.NoError(t, store.CreateRun(ctx, &Run{ID: id, TenantID: "tenant-a", Status: runstatus.StatusApproved}))
	}
	require.NoError(t, store.CreateRun(ctx, &Run{ID: "foreign", TenantID: "tenant-b", Status: runstatus.StatusApproved}))
	quota := store
	now := time.Now().UTC()

	ok, err := quota.UpdateRunStatusIfQuota(ctx, "a", runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-a", 1)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = quota.UpdateRunStatusIfQuota(ctx, "foreign", runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-b", 1)
	require.NoError(t, err)
	require.True(t, ok, "one tenant's slot must not consume another's")

	ok, err = quota.UpdateRunStatusIfQuota(ctx, "b", runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-a", 1)
	assert.ErrorIs(t, err, ErrConcurrentChangeQuota)
	assert.False(t, ok)
	got, err := store.GetRun(ctx, "b")
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusApproved, got.Status)

	ok, err = quota.UpdateRunStatusIfQuota(ctx, "a", runstatus.StatusRunning, runstatus.StatusCompleted, now, "tenant-a", 1)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = quota.UpdateRunStatusIfQuota(ctx, "b", runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-a", 1)
	require.NoError(t, err, "a persisted terminal transition must free exactly one slot")
	assert.True(t, ok)
}

func assertRunQuotaConcurrentAdmissionNeverExceedsLimit(t *testing.T, store quotaTestStore) {
	t.Helper()
	ctx := context.Background()
	const count = 12
	for i := 0; i < count; i++ {
		require.NoError(t, store.CreateRun(ctx, &Run{
			ID: string(rune('a' + i)), TenantID: "tenant-a", Status: runstatus.StatusApproved,
		}))
	}
	quota := store
	var wg sync.WaitGroup
	results := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := quota.UpdateRunStatusIfQuota(ctx, string(rune('a'+i)), runstatus.StatusApproved, runstatus.StatusRunning, time.Now().UTC(), "tenant-a", 3)
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	var admitted, rejected int
	for err := range results {
		switch {
		case err == nil:
			admitted++
		case errors.Is(err, ErrConcurrentChangeQuota):
			rejected++
		default:
			t.Fatalf("unexpected admission error: %v", err)
		}
	}
	assert.Equal(t, 3, admitted)
	assert.Equal(t, count-3, rejected)
	runs, err := store.ListRuns(ctx, RunFilter{TenantID: "tenant-a", Status: runstatus.StatusRunning})
	require.NoError(t, err)
	assert.Len(t, runs, 3)
}

func TestSQLiteRunQuotaConcurrentAdmissionNeverExceedsLimit(t *testing.T) {
	assertRunQuotaConcurrentAdmissionNeverExceedsLimit(t, newTestStore(t))
}

func TestPostgresRunQuotaConcurrentAdmissionNeverExceedsLimit(t *testing.T) {
	store, cleanup := newPGTestStore(t)
	defer cleanup()
	assertRunQuotaConcurrentAdmissionNeverExceedsLimit(t, store)
}

func assertClaimQuotaRollsBackIdempotencyKeyOnRejection(t *testing.T, store quotaTestStore) {
	t.Helper()
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		require.NoError(t, store.CreateRun(ctx, &Run{ID: id, TenantID: "tenant-a", Status: runstatus.StatusApproved}))
	}
	quota := store
	now := time.Now().UTC()
	already, transitioned, err := quota.ClaimChangeExecutionQuota(ctx, &ChangeIdempotency{ChangeID: "a", IdempotencyKey: "a-key"}, runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-a", 1)
	require.NoError(t, err)
	assert.False(t, already)
	assert.True(t, transitioned)

	already, transitioned, err = quota.ClaimChangeExecutionQuota(ctx, &ChangeIdempotency{ChangeID: "b", IdempotencyKey: "b-key"}, runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-a", 1)
	assert.ErrorIs(t, err, ErrConcurrentChangeQuota)
	assert.False(t, already)
	assert.False(t, transitioned)
	record, err := store.GetChangeIdempotency(ctx, "b", "b-key")
	require.NoError(t, err)
	assert.Nil(t, record, "a quota rejection must not poison the next retry")

	already, transitioned, err = quota.ClaimChangeExecutionQuota(ctx, &ChangeIdempotency{ChangeID: "a", IdempotencyKey: "a-key"}, runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-a", 1)
	require.NoError(t, err)
	assert.True(t, already, "an accepted replay is not a new quota admission")
	assert.False(t, transitioned)
}

func TestSQLiteClaimQuotaRollsBackIdempotencyKeyOnRejection(t *testing.T) {
	assertClaimQuotaRollsBackIdempotencyKeyOnRejection(t, newTestStore(t))
}

func TestPostgresClaimQuotaRollsBackIdempotencyKeyOnRejection(t *testing.T) {
	store, cleanup := newPGTestStore(t)
	defer cleanup()
	assertClaimQuotaRollsBackIdempotencyKeyOnRejection(t, store)
}

func assertClaimQuotaRollsBackKeyWhenStatusCASLoses(t *testing.T, store quotaTestStore) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.CreateRun(ctx, &Run{ID: "a", TenantID: "tenant-a", Status: runstatus.StatusApproved}))
	now := time.Now().UTC()
	record := &ChangeIdempotency{ChangeID: "a", IdempotencyKey: "retryable-key"}

	already, transitioned, err := store.ClaimChangeExecutionQuota(ctx, record, runstatus.StatusPaused, runstatus.StatusRunning, now, "tenant-a", 1)
	require.NoError(t, err)
	assert.False(t, already)
	assert.False(t, transitioned)
	got, err := store.GetChangeIdempotency(ctx, "a", "retryable-key")
	require.NoError(t, err)
	assert.Nil(t, got, "a lost status CAS must roll back the newly inserted claim")

	already, transitioned, err = store.ClaimChangeExecutionQuota(ctx, record, runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-a", 1)
	require.NoError(t, err, "the same key must remain usable after the lost CAS")
	assert.False(t, already)
	assert.True(t, transitioned)
}

func TestSQLiteClaimQuotaRollsBackKeyWhenStatusCASLoses(t *testing.T) {
	assertClaimQuotaRollsBackKeyWhenStatusCASLoses(t, newTestStore(t))
}

func TestPostgresClaimQuotaRollsBackKeyWhenStatusCASLoses(t *testing.T) {
	store, cleanup := newPGTestStore(t)
	defer cleanup()
	assertClaimQuotaRollsBackKeyWhenStatusCASLoses(t, store)
}

func assertRunQuotaCannotMutateReusedForeignRun(t *testing.T, store quotaTestStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	require.NoError(t, store.CreateRun(ctx, &Run{ID: "reused", TenantID: "tenant-b", Status: runstatus.StatusApproved}))

	err := store.UpdateRunIfQuota(ctx, &Run{ID: "reused", TenantID: "tenant-a", Status: runstatus.StatusRunning}, runstatus.StatusApproved, "tenant-a", 1)
	assert.Error(t, err)
	foreign, err := store.GetRun(ctx, "reused")
	require.NoError(t, err)
	assert.Equal(t, "tenant-b", foreign.TenantID)
	assert.Equal(t, runstatus.StatusApproved, foreign.Status)

	ok, err := store.UpdateRunStatusIfQuota(ctx, "reused", runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-a", 1)
	require.NoError(t, err)
	assert.False(t, ok)
	foreign, err = store.GetRun(ctx, "reused")
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusApproved, foreign.Status)

	ok, err = store.UpdateRunApprovalStatusIfQuota(ctx, "reused", runstatus.StatusApproved, runstatus.StatusRunning, runstatus.StatusApproved, now, "tenant-a", 1)
	require.NoError(t, err)
	assert.False(t, ok)
	foreign, err = store.GetRun(ctx, "reused")
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusApproved, foreign.Status)

	already, transitioned, err := store.ClaimChangeExecutionQuota(ctx, &ChangeIdempotency{ChangeID: "reused", IdempotencyKey: "foreign-key"}, runstatus.StatusApproved, runstatus.StatusRunning, now, "tenant-a", 1)
	require.NoError(t, err)
	assert.False(t, already)
	assert.False(t, transitioned)
	foreign, err = store.GetRun(ctx, "reused")
	require.NoError(t, err)
	assert.Equal(t, "tenant-b", foreign.TenantID)
	assert.Equal(t, runstatus.StatusApproved, foreign.Status)
	record, err := store.GetChangeIdempotency(ctx, "reused", "foreign-key")
	require.NoError(t, err)
	assert.Nil(t, record)
}

func TestSQLiteRunQuotaCannotMutateReusedForeignRun(t *testing.T) {
	assertRunQuotaCannotMutateReusedForeignRun(t, newTestStore(t))
}

func TestPostgresRunQuotaCannotMutateReusedForeignRun(t *testing.T) {
	store, cleanup := newPGTestStore(t)
	defer cleanup()
	assertRunQuotaCannotMutateReusedForeignRun(t, store)
}
