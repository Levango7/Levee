package batch

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/plan"
)

// inflightExec returns an ExecuteFunc that records the peak number of
// concurrently running targets and sleeps for d per call so the peak is
// observable.
func inflightExec(peak *int32, d time.Duration) ExecuteFunc {
	var cur int32
	return func(_ context.Context, _ plan.Batch, _ string, _ plan.PlanStep) error {
		now := atomic.AddInt32(&cur, 1)
		for {
			old := atomic.LoadInt32(peak)
			if now <= old || atomic.CompareAndSwapInt32(peak, old, now) {
				break
			}
		}
		time.Sleep(d)
		atomic.AddInt32(&cur, -1)
		return nil
	}
}

func TestDefaultBatchConcurrencyFallback(t *testing.T) {
	// A batch that declares no max_concurrency falls back to the
	// deployment default.
	targets := []string{"h1", "h2", "h3", "h4"}
	p := makePlan(struct {
		Targets        []string
		MaxConcurrency int
	}{Targets: targets, MaxConcurrency: 0})

	var peak int32
	c := NewController(WithDefaultBatchConcurrency(2))
	results := c.Execute(context.Background(), p, inflightExec(&peak, 40*time.Millisecond))

	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
	assert.LessOrEqual(t, atomic.LoadInt32(&peak), int32(2),
		"undeclared batch must be capped by the deployment default, peak=%d", peak)
}

func TestMaxBatchConcurrencyClamp(t *testing.T) {
	// A declared max_concurrency above the deployment ceiling is clamped.
	targets := []string{"h1", "h2", "h3", "h4"}
	p := makePlan(struct {
		Targets        []string
		MaxConcurrency int
	}{Targets: targets, MaxConcurrency: 4})

	var peak int32
	c := NewController(WithMaxBatchConcurrency(2))
	results := c.Execute(context.Background(), p, inflightExec(&peak, 40*time.Millisecond))

	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
	assert.LessOrEqual(t, atomic.LoadInt32(&peak), int32(2),
		"declared batch concurrency must be clamped to the ceiling, peak=%d", peak)
}

func TestDeclaredConcurrencyWinsOverDefault(t *testing.T) {
	// A declared max_concurrency beats the deployment default.
	targets := []string{"h1", "h2", "h3", "h4"}
	p := makePlan(struct {
		Targets        []string
		MaxConcurrency int
	}{Targets: targets, MaxConcurrency: 3})

	var peak int32
	c := NewController(WithDefaultBatchConcurrency(1))
	results := c.Execute(context.Background(), p, inflightExec(&peak, 40*time.Millisecond))

	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
	assert.Equal(t, int32(3), atomic.LoadInt32(&peak),
		"declared max_concurrency must win over the deployment default, peak=%d", peak)
}

func TestMaxConcurrencyCeilingAboveDeclaredIsNotLowering(t *testing.T) {
	// A ceiling above the declared value must not raise it.
	targets := []string{"h1", "h2", "h3", "h4"}
	p := makePlan(struct {
		Targets        []string
		MaxConcurrency int
	}{Targets: targets, MaxConcurrency: 1})

	var peak int32
	c := NewController(WithMaxBatchConcurrency(4))
	results := c.Execute(context.Background(), p, inflightExec(&peak, 40*time.Millisecond))

	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
	assert.Equal(t, int32(1), atomic.LoadInt32(&peak),
		"a ceiling above the declaration must not raise concurrency, peak=%d", peak)
}

func TestUndeclaredBatchUnlimitedWithoutDefault(t *testing.T) {
	// No default and no ceiling: an undeclared batch runs all targets at
	// once (historical behaviour preserved).
	targets := []string{"h1", "h2", "h3", "h4"}
	p := makePlan(struct {
		Targets        []string
		MaxConcurrency int
	}{Targets: targets, MaxConcurrency: 0})

	var peak int32
	c := NewController()
	results := c.Execute(context.Background(), p, inflightExec(&peak, 40*time.Millisecond))

	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
	assert.Equal(t, int32(len(targets)), atomic.LoadInt32(&peak),
		"undeclared batch must stay unlimited without a default, peak=%d", peak)
}

func TestDefaultAndMaxConcurrencyCombined(t *testing.T) {
	// Default 4, ceiling 2: an undeclared batch resolves to 4 then is
	// clamped to 2.
	targets := []string{"h1", "h2", "h3", "h4"}
	p := makePlan(struct {
		Targets        []string
		MaxConcurrency int
	}{Targets: targets, MaxConcurrency: 0})

	var peak int32
	c := NewController(WithDefaultBatchConcurrency(4), WithMaxBatchConcurrency(2))
	results := c.Execute(context.Background(), p, inflightExec(&peak, 40*time.Millisecond))

	require.Len(t, results, 1)
	assert.NoError(t, results[0].Error)
	assert.LessOrEqual(t, atomic.LoadInt32(&peak), int32(2),
		"ceiling must clamp the resolved default, peak=%d", peak)
}

func TestControllerSafeForConcurrentPlans(t *testing.T) {
	// The controller is shared across sequentially driven plans; a nil
	// limiter/manager and zero defaults must not panic.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := NewController(WithDefaultBatchConcurrency(2), WithMaxBatchConcurrency(2))
			_ = c.Execute(context.Background(), makePlan(struct {
				Targets        []string
				MaxConcurrency int
			}{Targets: []string{"h1", "h2"}, MaxConcurrency: 0}), noopExec)
		}()
	}
	wg.Wait()
}
