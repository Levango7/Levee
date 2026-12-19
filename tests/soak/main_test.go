package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
