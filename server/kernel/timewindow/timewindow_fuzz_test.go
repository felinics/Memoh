package timewindow_test

import (
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/timewindow"
)

// FuzzResolveBounds checks that time buckets cover a custom range completely and without excess.
func FuzzResolveBounds(f *testing.F) {
	f.Add(int64(1_797_000_000), int64(3600), uint32(0), uint32(0), int32(480), int64(1_797_001_000))
	f.Add(int64(1_797_000_059), int64(7200), uint32(999_999_999), uint32(1), int32(-570), int64(0))
	f.Add(int64(1_797_000_000), int64(90*86400), uint32(0), uint32(0), int32(345), int64(1_797_500_000))
	f.Add(int64(1_797_000_000), int64(60), uint32(0), uint32(0), int32(0), int64(1_797_000_030))
	f.Add(int64(1_797_000_000), int64(60), uint32(1), uint32(0), int32(0), int64(1_797_000_030))
	const (
		maxUnix    = int64(1) << 34
		maxSeconds = int64(timewindow.MaxCustomDuration/time.Second) + 3600
	)
	f.Fuzz(func(t *testing.T, fromUnix, seconds int64, fromNsec, toNsec uint32, tz int32, nowUnix int64) {
		if fromUnix < 0 || fromUnix > maxUnix || nowUnix < 0 || nowUnix > maxUnix || seconds < 0 || seconds > maxSeconds {
			return
		}
		from := time.Unix(fromUnix, int64(fromNsec%1_000_000_000)).UTC()
		to := time.Unix(fromUnix+seconds, int64(toNsec%1_000_000_000)).UTC()
		r, err := timewindow.ResolveBounds("", &from, &to, tz, time.Unix(nowUnix, 0).UTC())
		if err != nil {
			return
		}
		starts := r.BucketStarts()
		if len(starts) == 0 || len(starts) != r.BucketCount || !starts[0].Equal(r.Start) {
			t.Fatalf("bucket starts mismatch for range %+v: len=%d", r, len(starts))
		}
		if r.Start.After(from) || !starts[0].After(from.Add(-r.Step)) || r.End.Before(to) || r.End.Sub(to) >= r.Step {
			t.Fatalf("range %+v does not tightly cover [%v, %v)", r, from, to)
		}
		if last := starts[len(starts)-1]; !last.Before(to) || !last.Add(r.Step).Equal(r.End) {
			t.Fatalf("last bucket %v does not match end %v", last, r.End)
		}
		if r.IncompleteAfter.Before(r.Start) || r.IncompleteAfter.After(r.End) {
			t.Fatalf("incomplete marker %v outside [%v, %v]", r.IncompleteAfter, r.Start, r.End)
		}
	})
}
