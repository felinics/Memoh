package circuitbreaker

import "time"

const windowBucketCount = 10

type windowBucket struct {
	slot     int64
	requests int64
	failures int64
}

type slidingWindow struct {
	bucketDur time.Duration
	buckets   [windowBucketCount]windowBucket
}

func newSlidingWindow(window time.Duration) slidingWindow {
	return slidingWindow{
		bucketDur: computeBucketDuration(window),
	}
}

func computeBucketDuration(window time.Duration) time.Duration {
	if window <= 0 {
		window = defaultWindow
	}
	d := window / windowBucketCount
	if d <= 0 {
		return time.Millisecond
	}
	return d
}

func (w *slidingWindow) reconfigure(window time.Duration) {
	newDur := computeBucketDuration(window)
	if w.bucketDur == newDur {
		return
	}
	w.bucketDur = newDur
	w.reset()
}

func (w *slidingWindow) reset() {
	w.buckets = [windowBucketCount]windowBucket{}
}

func (w *slidingWindow) record(now time.Time, failed bool) {
	slot := w.slotFor(now)
	idx := slot % windowBucketCount
	if idx < 0 {
		idx += windowBucketCount
	}
	b := &w.buckets[idx]
	if b.slot != slot {
		b.slot = slot
		b.requests = 0
		b.failures = 0
	}
	b.requests++
	if failed {
		b.failures++
	}
}

func (w *slidingWindow) totals(now time.Time) (int64, int64) {
	currentSlot := w.slotFor(now)
	minValidSlot := currentSlot - windowBucketCount + 1
	var totalReq, totalFail int64
	for i := range w.buckets {
		b := &w.buckets[i]
		if b.slot >= minValidSlot && b.slot <= currentSlot {
			totalReq += b.requests
			totalFail += b.failures
		}
	}
	return totalReq, totalFail
}

func (w *slidingWindow) slotFor(now time.Time) int64 {
	dur := w.bucketDur
	if dur <= 0 {
		dur = computeBucketDuration(defaultWindow)
	}
	return now.UTC().UnixNano() / dur.Nanoseconds()
}
