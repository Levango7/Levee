package metrics

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// DefaultDurationBuckets are the upper bounds (seconds) used by LEVEE's
// duration histograms. They span the range this system actually produces:
// sub-millisecond audit seals, millisecond-scale database work, and a few
// seconds for a full audit-chain Verify or a long rollback step.
var DefaultDurationBuckets = []float64{
	0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

// Histogram is a lock-free Prometheus histogram. Every bucket is cumulative
// (le="bound" counts all observations <= bound), matching the text
// exposition format's requirement; only _sum and _count are stored as
// running totals and +Inf is derived from count.
//
// It deliberately has no label set: the two families that use it (audit
// seal-tail and audit Verify duration) would otherwise invite per-tenant or
// per-outcome labels whose cardinality nobody asked to operate.
type Histogram struct {
	bounds   []float64
	buckets  []atomic.Int64
	sumNanos atomic.Int64
	count    atomic.Int64
}

// NewHistogram creates a histogram over the given upper bounds (seconds,
// strictly ascending). The slice is copied; calling code may keep using it.
func NewHistogram(bounds []float64) *Histogram {
	h := &Histogram{
		bounds:  append([]float64(nil), bounds...),
		buckets: make([]atomic.Int64, len(bounds)),
	}
	return h
}

// Observe records one duration. Lock-free: each bucket whose bound is >= v is
// incremented, so the buckets are cumulative by construction.
func (h *Histogram) Observe(d time.Duration) {
	if h == nil {
		return
	}
	secs := d.Seconds()
	for i, bound := range h.bounds {
		if secs <= bound {
			h.buckets[i].Add(1)
		}
	}
	h.sumNanos.Add(int64(d))
	h.count.Add(1)
}

// TotalCount returns the number of observations.
func (h *Histogram) TotalCount() int64 { return h.count.Load() }

// SumSeconds returns the sum of observed durations in seconds.
func (h *Histogram) SumSeconds() float64 { return float64(h.sumNanos.Load()) / float64(time.Second) }

// Bounds returns a copy of the upper bounds.
func (h *Histogram) Bounds() []float64 { return append([]float64(nil), h.bounds...) }

// BucketCounts returns the cumulative observation counts at each bound.
func (h *Histogram) BucketCounts() []int64 {
	out := make([]int64, len(h.buckets))
	for i := range h.buckets {
		out[i] = h.buckets[i].Load()
	}
	return out
}

// writeHistogramFamily renders a Prometheus histogram family in the text
// exposition format (version 0.0.4): cumulative _bucket series with le
// labels, the +Inf bucket, _sum and _count.
func writeHistogramFamily(b *strings.Builder, name, help string, h *Histogram) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s histogram\n", name)
	if h != nil {
		for i, bound := range h.bounds {
			fmt.Fprintf(b, "%s_bucket{le=%q} %d\n", name, formatFloat(bound), h.buckets[i].Load())
		}
		fmt.Fprintf(b, "%s_bucket{le=\"+Inf\"} %d\n", name, h.count.Load())
		fmt.Fprintf(b, "%s_sum %s\n", name, formatFloat(h.SumSeconds()))
		fmt.Fprintf(b, "%s_count %d\n", name, h.count.Load())
		return
	}
	// A nil histogram still renders a valid empty family rather than
	// vanishing from /metrics.
	fmt.Fprintf(b, "%s_bucket{le=\"+Inf\"} 0\n", name)
	fmt.Fprintf(b, "%s_sum 0\n", name)
	fmt.Fprintf(b, "%s_count 0\n", name)
}
