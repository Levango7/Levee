package wiring

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/state"
)

func TestWithExecutorTuningStoresLimiterAndConcurrency(t *testing.T) {
	store, err := state.NewSQLiteStore(t.Context(), ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	limiter := channel.NewLimiter(10, 20, 30, 0)
	e := NewEngine(store, WithExecutorTuning(limiter, 7, 9))
	assert.Same(t, limiter, e.execLimiter,
		"WithExecutorTuning must attach the limiter the run path turns into a ConcurrencyManager")
	assert.Equal(t, 7, e.batchDefaultConcurrency)
	assert.Equal(t, 9, e.batchMaxConcurrency)
}

func TestEngineWithoutExecutorTuningKeepsDefaults(t *testing.T) {
	store, err := state.NewSQLiteStore(t.Context(), ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	e := NewEngine(store)
	assert.Nil(t, e.execLimiter, "no limiter by default (unlimited back-pressure tier disabled)")
	assert.Zero(t, e.batchDefaultConcurrency, "no default concurrency by default (undeclared batches stay unlimited)")
	assert.Zero(t, e.batchMaxConcurrency, "no concurrency ceiling by default")
}
