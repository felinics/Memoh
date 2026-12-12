// Package benchlib provides an open-loop, Coordinated-Omission-free benchmark harness,
// pure-Go logarithmic HdrHistogram, deterministic Zipfian traffic generator, PostgreSQL 18
// and River telemetry collection, P1 stability assertions, and JSON/benchstat reporting.
package benchlib

import (
	"math"
	"math/bits"
	"sync"
	"time"
)

const (
	// DefaultMinTrackableNS is the minimum tracked latency unit (1 microsecond in nanoseconds).
	DefaultMinTrackableNS = int64(time.Microsecond)
	// DefaultMaxTrackableNS is the maximum tracked latency value (60 seconds in nanoseconds).
	DefaultMaxTrackableNS = int64(60 * time.Second)

	subBucketHalfCountMagnitude = 10
	subBucketHalfCount          = 1 << subBucketHalfCountMagnitude
	subBucketCount              = subBucketHalfCount * 2
	maxSignificantBucketShift   = 36 // covers up to 2^36 ns (~68.7s) at 1ns unit granularity
	totalHistogramSlots         = (maxSignificantBucketShift - subBucketHalfCountMagnitude + 1) * subBucketHalfCount
)

// LatencySummary reports nanosecond and millisecond latency statistics captured from an HdrHistogram.
type LatencySummary struct {
	// Count is the total number of recorded observations.
	Count int64 `json:"count"`
	// MinNS is the minimum observed latency in nanoseconds.
	MinNS int64 `json:"min_ns"`
	// MeanNS is the arithmetic mean latency in nanoseconds.
	MeanNS float64 `json:"mean_ns"`
	// P50NS is the 50th percentile latency in nanoseconds.
	P50NS int64 `json:"p50_ns"`
	// P95NS is the 95th percentile latency in nanoseconds.
	P95NS int64 `json:"p95_ns"`
	// P99NS is the 99th percentile latency in nanoseconds.
	P99NS int64 `json:"p99_ns"`
	// P999NS is the 99.9th percentile latency in nanoseconds.
	P999NS int64 `json:"p999_ns"`
	// MaxNS is the maximum observed latency in nanoseconds.
	MaxNS int64 `json:"max_ns"`
	// P50MS is the 50th percentile latency in milliseconds.
	P50MS float64 `json:"p50_ms"`
	// P95MS is the 95th percentile latency in milliseconds.
	P95MS float64 `json:"p95_ms"`
	// P99MS is the 99th percentile latency in milliseconds.
	P99MS float64 `json:"p99_ms"`
	// P999MS is the 99.9th percentile latency in milliseconds.
	P999MS float64 `json:"p999_ms"`
}

// HdrHistogram is a pure-Go 3-significant-digit logarithmic HDR histogram covering
// nanosecond observations from 1us (down to 1ns resolution) through 60s without external dependencies.
// It is lock-free for single-worker recording and safely mergeable across workers.
type HdrHistogram struct {
	counts       []int64
	maxTrackable int64
	count        int64
	minVal       int64
	maxVal       int64
	sumVal       float64
}

// SyncHdrHistogram wraps HdrHistogram with a mutex for safe concurrent recording from multiple goroutines.
type SyncHdrHistogram struct {
	mu   sync.Mutex
	hist *HdrHistogram
}

// NewHdrHistogram allocates a 3-significant-digit HdrHistogram spanning [1ns, 60s].
func NewHdrHistogram() *HdrHistogram {
	return &HdrHistogram{
		counts:       make([]int64, totalHistogramSlots),
		maxTrackable: DefaultMaxTrackableNS,
		minVal:       math.MaxInt64,
	}
}

// NewSyncHdrHistogram constructs a mutex-protected SyncHdrHistogram spanning [1ns, 60s].
func NewSyncHdrHistogram() *SyncHdrHistogram {
	return &SyncHdrHistogram{hist: NewHdrHistogram()}
}

// Record records a time.Duration observation into h.
func (h *HdrHistogram) Record(d time.Duration) {
	h.RecordValue(d.Nanoseconds())
}

// RecordValue records a single latency observation in nanoseconds into h.
// Negative values are clamped to 0; values exceeding 60s are clamped into the highest bucket
// while preserving the exact observed Max and Mean.
func (h *HdrHistogram) RecordValue(ns int64) {
	if ns < 0 {
		ns = 0
	}
	h.count++
	if ns < h.minVal {
		h.minVal = ns
	}
	if ns > h.maxVal {
		h.maxVal = ns
	}
	h.sumVal += float64(ns)

	tracked := min(ns, h.maxTrackable)
	idx := hdrIndexForValue(tracked)
	h.counts[idx]++
}

// Merge adds all observations from other into h without mutating other.
func (h *HdrHistogram) Merge(other *HdrHistogram) {
	if other == nil || other.count == 0 {
		return
	}
	h.count += other.count
	if other.minVal < h.minVal {
		h.minVal = other.minVal
	}
	if other.maxVal > h.maxVal {
		h.maxVal = other.maxVal
	}
	h.sumVal += other.sumVal
	for i, c := range other.counts {
		if c != 0 {
			h.counts[i] += c
		}
	}
}

// Count returns the total number of recorded observations.
func (h *HdrHistogram) Count() int64 {
	return h.count
}

// Min returns the minimum observed value in nanoseconds, or 0 when empty.
func (h *HdrHistogram) Min() int64 {
	if h.count == 0 {
		return 0
	}
	return h.minVal
}

// Max returns the maximum observed value in nanoseconds, or 0 when empty.
func (h *HdrHistogram) Max() int64 {
	if h.count == 0 {
		return 0
	}
	return h.maxVal
}

// Mean returns the arithmetic mean of all recorded observations in nanoseconds.
func (h *HdrHistogram) Mean() float64 {
	if h.count == 0 {
		return 0
	}
	return h.sumVal / float64(h.count)
}

// Percentile returns the value at percentile p in [0, 100] in nanoseconds.
func (h *HdrHistogram) Percentile(p float64) int64 {
	if h.count == 0 {
		return 0
	}
	clamped := math.Min(math.Max(p, 0), 100)
	if clamped == 0 {
		return h.minVal
	}
	if clamped == 100 {
		return h.maxVal
	}
	target := max(int64(math.Ceil((clamped/100.0)*float64(h.count))), 1)
	var seen int64
	for idx, c := range h.counts {
		if c == 0 {
			continue
		}
		seen += c
		if seen >= target {
			return clampInt64(hdrValueFromIndex(idx), h.minVal, h.maxVal)
		}
	}
	return h.maxVal
}

// Summary computes the full LatencySummary snapshot (Count, Min, Mean, P50, P95, P99, P999, Max).
func (h *HdrHistogram) Summary() LatencySummary {
	if h.count == 0 {
		return LatencySummary{}
	}
	p50 := h.Percentile(50)
	p95 := h.Percentile(95)
	p99 := h.Percentile(99)
	p999 := h.Percentile(99.9)
	return LatencySummary{
		Count:  h.count,
		MinNS:  h.minVal,
		MeanNS: round2(h.Mean()),
		P50NS:  p50,
		P95NS:  p95,
		P99NS:  p99,
		P999NS: p999,
		MaxNS:  h.maxVal,
		P50MS:  nsToMS(p50),
		P95MS:  nsToMS(p95),
		P99MS:  nsToMS(p99),
		P999MS: nsToMS(p999),
	}
}

// Record safely records duration d into the concurrent histogram.
func (s *SyncHdrHistogram) Record(d time.Duration) {
	s.mu.Lock()
	s.hist.Record(d)
	s.mu.Unlock()
}

// Summary returns a thread-safe LatencySummary snapshot of s.
func (s *SyncHdrHistogram) Summary() LatencySummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hist.Summary()
}

func hdrIndexForValue(v int64) int {
	if v < subBucketCount {
		return int(v)
	}
	pow2Ceiling := 64 - bits.LeadingZeros64(uint64(v))
	bucket := pow2Ceiling - (subBucketHalfCountMagnitude + 1)
	subBucket := int(v >> bucket)
	idx := bucket*subBucketHalfCount + subBucket
	if idx >= totalHistogramSlots {
		return totalHistogramSlots - 1
	}
	return idx
}

func hdrValueFromIndex(idx int) int64 {
	if idx < subBucketCount {
		return int64(idx)
	}
	bucket := (idx / subBucketHalfCount) - 1
	subBucket := (idx % subBucketHalfCount) + subBucketHalfCount
	low := int64(subBucket) << bucket
	step := int64(1) << bucket
	return low + step/2
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func nsToMS(ns int64) float64 {
	return round3(float64(ns) / float64(time.Millisecond))
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}
