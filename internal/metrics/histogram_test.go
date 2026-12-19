package metrics

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHistogramBucketsAreCumulative(t *testing.T) {
	h := NewHistogram([]float64{0.001, 0.01, 0.1})
	h.Observe(500 * time.Microsecond) // <= 0.001
	h.Observe(5 * time.Millisecond)   // <= 0.01, not <= 0.001
	h.Observe(200 * time.Millisecond) // beyond every finite bound

	assert.Equal(t, int64(3), h.TotalCount())
	assert.Equal(t, []int64{1, 2, 2}, h.BucketCounts(), "each bucket counts every observation at or below its bound; 200ms exceeds every finite bound")
	assert.InDelta(t, 0.2055, h.SumSeconds(), 1e-9)
}

func TestHistogramRendersPrometheusText(t *testing.T) {
	h := NewHistogram([]float64{0.001, 0.1})
	h.Observe(300 * time.Microsecond)
	h.Observe(50 * time.Millisecond)

	var b strings.Builder
	writeHistogramFamily(&b, "levee_thing_duration_seconds", "unit test", h)
	out := b.String()
	assert.Contains(t, out, "# TYPE levee_thing_duration_seconds histogram")
	assert.Contains(t, out, `levee_thing_duration_seconds_bucket{le="0.001"} 1`)
	assert.Contains(t, out, `levee_thing_duration_seconds_bucket{le="0.1"} 2`)
	assert.Contains(t, out, `levee_thing_duration_seconds_bucket{le="+Inf"} 2`)
	assert.Contains(t, out, "levee_thing_duration_seconds_sum 0.0503")
	assert.Contains(t, out, "levee_thing_duration_seconds_count 2")
}

func TestMetricsAuditHistogramsRender(t *testing.T) {
	m := New()
	m.ObserveAuditSeal(300 * time.Microsecond)
	m.ObserveAuditSeal(50 * time.Millisecond)
	m.ObserveAuditVerify(400 * time.Millisecond)
	m.IncAuditSealFailure()
	m.IncAuditSealFailure()

	var b strings.Builder
	require.NoError(t, m.Render(&b))
	out := b.String()
	assert.Contains(t, out, "# TYPE levee_audit_seal_duration_seconds histogram")
	assert.Contains(t, out, "# TYPE levee_audit_verify_duration_seconds histogram")
	assert.Contains(t, out, `levee_audit_seal_duration_seconds_bucket{le="0.0005"} 1`)
	assert.Contains(t, out, `levee_audit_seal_duration_seconds_bucket{le="0.05"} 2`)
	assert.Contains(t, out, "levee_audit_seal_duration_seconds_count 2")
	assert.Contains(t, out, "levee_audit_verify_duration_seconds_count 1")
	assert.Contains(t, out, `levee_audit_verify_duration_seconds_bucket{le="0.5"} 1`)
	assert.Contains(t, out, "# TYPE levee_audit_seal_failures_total counter")
	assert.Contains(t, out, "levee_audit_seal_failures_total 2")

	assert.Equal(t, int64(2), m.AuditSealCount())
	assert.InDelta(t, 0.0503, m.AuditSealSumSeconds(), 1e-9)
	assert.Equal(t, int64(1), m.AuditVerifyCount())
	assert.InDelta(t, 0.4, m.AuditVerifySumSeconds(), 1e-9)
	assert.Equal(t, int64(2), m.AuditSealFailures())
}

func TestHistogramConcurrentObserve(t *testing.T) {
	h := NewHistogram(DefaultDurationBuckets)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				h.Observe(time.Millisecond)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int64(800), h.TotalCount())
	// 1ms is <= the 0.001 bound exactly, so every observation is in the first bucket.
	assert.Equal(t, int64(800), h.BucketCounts()[1])
}
