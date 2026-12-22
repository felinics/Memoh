package timewindow_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/timewindow"
)

func TestResolveBoundariesAndDSTSafety(t *testing.T) {
	t.Parallel()

	// US DST spring-forward date (2026-03-08): fixed offsets must produce uniform 24h/1h steps with zero DST drift.
	now := time.Date(2026, 3, 8, 10, 35, 12, 0, time.UTC)

	tests := []struct {
		name           string
		window         timewindow.Window
		tzOffsetMin    int32
		wantUnit       string
		wantCount      int
		wantStep       time.Duration
		wantStart      time.Time
		wantIncomplete time.Time
		wantEnd        time.Time
	}{
		{
			name:           "1h UTC",
			window:         timewindow.Last1h,
			tzOffsetMin:    0,
			wantUnit:       timewindow.UnitMinute,
			wantCount:      60,
			wantStep:       time.Minute,
			wantStart:      time.Date(2026, 3, 8, 9, 36, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 8, 10, 35, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 8, 10, 36, 0, 0, time.UTC),
		},
		{
			name:           "1h IST half-hour offset",
			window:         timewindow.Last1h,
			tzOffsetMin:    330,
			wantUnit:       timewindow.UnitMinute,
			wantCount:      60,
			wantStep:       time.Minute,
			wantStart:      time.Date(2026, 3, 8, 9, 36, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 8, 10, 35, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 8, 10, 36, 0, 0, time.UTC),
		},
		{
			name:           "24h UTC",
			window:         timewindow.Last24h,
			tzOffsetMin:    0,
			wantUnit:       timewindow.UnitHour,
			wantCount:      24,
			wantStep:       time.Hour,
			wantStart:      time.Date(2026, 3, 7, 11, 0, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 8, 10, 0, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 8, 11, 0, 0, 0, time.UTC),
		},
		{
			name:           "24h IST half-hour offset",
			window:         timewindow.Last24h,
			tzOffsetMin:    330,
			wantUnit:       timewindow.UnitHour,
			wantCount:      24,
			wantStep:       time.Hour,
			wantStart:      time.Date(2026, 3, 7, 11, 30, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 8, 10, 30, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 8, 11, 30, 0, 0, time.UTC),
		},
		{
			name:           "7d UTC+8 midnight aligned",
			window:         timewindow.Last7d,
			tzOffsetMin:    480,
			wantUnit:       timewindow.UnitDay,
			wantCount:      7,
			wantStep:       24 * time.Hour,
			wantStart:      time.Date(2026, 3, 1, 16, 0, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 7, 16, 0, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 8, 16, 0, 0, 0, time.UTC),
		},
		{
			name:           "30d min boundary UTC-12",
			window:         timewindow.Last30d,
			tzOffsetMin:    timewindow.MinTZOffsetMin,
			wantUnit:       timewindow.UnitDay,
			wantCount:      30,
			wantStep:       24 * time.Hour,
			wantStart:      time.Date(2026, 2, 6, 12, 0, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC),
		},
		{
			name:           "7d max boundary UTC+14",
			window:         timewindow.Last7d,
			tzOffsetMin:    timewindow.MaxTZOffsetMin,
			wantUnit:       timewindow.UnitDay,
			wantCount:      7,
			wantStep:       24 * time.Hour,
			wantStart:      time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 8, 10, 0, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 9, 10, 0, 0, 0, time.UTC),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rng, err := timewindow.Resolve(tc.window, tc.tzOffsetMin, now)
			if err != nil {
				t.Fatalf("Resolve() error = %v", err)
			}
			if rng.Unit != tc.wantUnit || rng.BucketCount != tc.wantCount || rng.Step != tc.wantStep {
				t.Fatalf("geometry = (%q,%d,%v), want (%q,%d,%v)", rng.Unit, rng.BucketCount, rng.Step, tc.wantUnit, tc.wantCount, tc.wantStep)
			}
			if !rng.Start.Equal(tc.wantStart) || !rng.IncompleteAfter.Equal(tc.wantIncomplete) || !rng.End.Equal(tc.wantEnd) {
				t.Fatalf("bounds = [%v, %v, %v], want [%v, %v, %v]", rng.Start, rng.IncompleteAfter, rng.End, tc.wantStart, tc.wantIncomplete, tc.wantEnd)
			}
			starts := rng.BucketStarts()
			if len(starts) != tc.wantCount {
				t.Fatalf("len(BucketStarts) = %d, want %d", len(starts), tc.wantCount)
			}
			if !starts[0].Equal(tc.wantStart) || !starts[len(starts)-1].Equal(tc.wantIncomplete) {
				t.Fatalf("BucketStarts endpoints = [%v .. %v], want [%v .. %v]", starts[0], starts[len(starts)-1], tc.wantStart, tc.wantIncomplete)
			}
			for i := 1; i < len(starts); i++ {
				if diff := starts[i].Sub(starts[i-1]); diff != tc.wantStep {
					t.Fatalf("bucket step[%d] = %v, want %v", i, diff, tc.wantStep)
				}
			}
		})
	}
}

func TestResolveValidationFieldViolations(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		window         timewindow.Window
		tzOffsetMin    int32
		wantViolations map[string]string
	}{
		{
			name:           "empty window required",
			window:         "",
			tzOffsetMin:    0,
			wantViolations: map[string]string{"window": apperr.ViolationRequired},
		},
		{
			name:           "unknown window invalid enum",
			window:         "90d",
			tzOffsetMin:    0,
			wantViolations: map[string]string{"window": apperr.ViolationInvalidEnum},
		},
		{
			name:           "tz offset below min",
			window:         timewindow.Last7d,
			tzOffsetMin:    -721,
			wantViolations: map[string]string{"tz_offset_min": apperr.ViolationOutOfRange},
		},
		{
			name:           "tz offset above max",
			window:         timewindow.Last30d,
			tzOffsetMin:    841,
			wantViolations: map[string]string{"tz_offset_min": apperr.ViolationOutOfRange},
		},
		{
			name:        "both invalid reports both violations",
			window:      "bad",
			tzOffsetMin: 999,
			wantViolations: map[string]string{
				"window":        apperr.ViolationInvalidEnum,
				"tz_offset_min": apperr.ViolationOutOfRange,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := timewindow.Resolve(tc.window, tc.tzOffsetMin, now)
			appErr, ok := errors.AsType[*apperr.Error](err)
			if !ok {
				t.Fatalf("expected *apperr.Error, got %T (%v)", err, err)
			}
			if appErr.Kind != apperr.KindInvalidInput {
				t.Fatalf("Kind = %v, want KindInvalidInput", appErr.Kind)
			}
			if appErr.Code != timewindow.CodeInvalidInput {
				t.Fatalf("Code = %q, want %q", appErr.Code, timewindow.CodeInvalidInput)
			}
			got := make(map[string]string, len(appErr.Violations))
			for _, v := range appErr.Violations {
				got[v.Field] = v.Code
			}
			if len(got) != len(tc.wantViolations) {
				t.Fatalf("violations = %+v, want %+v", appErr.Violations, tc.wantViolations)
			}
			for field, wantCode := range tc.wantViolations {
				if got[field] != wantCode {
					t.Fatalf("violation[%s] = %q, want %q", field, got[field], wantCode)
				}
			}
		})
	}
}

func TestFillBucketsZeroFillsAndIgnoresOutOfRange(t *testing.T) {
	t.Parallel()

	type point struct {
		At    time.Time
		Count int64
	}
	now := time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC)
	rng, err := timewindow.Resolve(timewindow.Last7d, 480, now)
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	starts := rng.BucketStarts()

	rows := []point{
		{At: starts[5], Count: 11},
		{At: starts[1], Count: 4},
		{At: starts[0].Add(-24 * time.Hour), Count: 999}, // out of range, must be ignored
	}
	filled := timewindow.FillBuckets(
		rng,
		rows,
		func(p point) time.Time { return p.At },
		func(ts time.Time) point { return point{At: ts} },
	)
	if len(filled) != 7 {
		t.Fatalf("len(filled) = %d, want 7", len(filled))
	}
	for i, pt := range filled {
		if !pt.At.Equal(starts[i]) {
			t.Fatalf("filled[%d].At = %v, want %v", i, pt.At, starts[i])
		}
		var want int64
		switch i {
		case 1:
			want = 4
		case 5:
			want = 11
		}
		if pt.Count != want {
			t.Fatalf("filled[%d].Count = %d, want %d", i, pt.Count, want)
		}
	}
}

func TestCacheSingleflightExpiryEvictionAndClone(t *testing.T) {
	t.Parallel()

	var (
		mu  sync.Mutex
		now = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	type key struct {
		W  timewindow.Window
		TZ int32
	}
	cache := timewindow.NewCache[key, []int](timewindow.CacheOptions[[]int]{
		TTL:        60 * time.Second,
		MaxEntries: 2,
		Now:        getNow,
		Clone:      slices.Clone[[]int],
	})

	// 1. Concurrent misses coalesce into a single loader invocation.
	var calls atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{})
	var startOnce sync.Once

	const workers = 6
	var wg sync.WaitGroup
	results := make([][]int, workers)
	errs := make([]error, workers)
	k1 := key{W: timewindow.Last7d, TZ: 480}

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = cache.GetOrLoad(t.Context(), k1, func(context.Context) ([]int, error) {
				calls.Add(1)
				startOnce.Do(func() { close(started) })
				<-gate
				return []int{1, 2, 3}, nil
			})
		}(i)
	}
	<-started
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("concurrent loader calls = %d, want 1", calls.Load())
	}
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker[%d] err = %v", i, errs[i])
		}
		if !slices.Equal(results[i], []int{1, 2, 3}) {
			t.Fatalf("worker[%d] res = %v, want [1 2 3]", i, results[i])
		}
	}

	// Mutating caller slice must not corrupt cached copy.
	results[0][0] = 99
	cached, err := cache.GetOrLoad(t.Context(), k1, func(context.Context) ([]int, error) {
		calls.Add(1)
		return []int{9}, nil
	})
	if err != nil || !slices.Equal(cached, []int{1, 2, 3}) {
		t.Fatalf("cached after mutation = (%v, %v), want ([1 2 3], nil)", cached, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected cache hit without loader call, got %d calls", calls.Load())
	}

	// 2. Expiry triggers a fresh load; loader errors are never cached.
	advance(61 * time.Second)
	sentinel := errors.New("temporary db timeout")
	if _, loadErr := cache.GetOrLoad(t.Context(), k1, func(context.Context) ([]int, error) {
		calls.Add(1)
		return nil, sentinel
	}); !errors.Is(loadErr, sentinel) {
		t.Fatalf("err = %v, want sentinel", loadErr)
	}
	refreshed, err := cache.GetOrLoad(t.Context(), k1, func(context.Context) ([]int, error) {
		calls.Add(1)
		return []int{4, 5}, nil
	})
	if err != nil || !slices.Equal(refreshed, []int{4, 5}) {
		t.Fatalf("refreshed = (%v, %v), want ([4 5], nil)", refreshed, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}

	// 3. MaxEntries cap evicts oldest entry when full.
	advance(time.Second)
	k2 := key{W: timewindow.Last24h, TZ: 0}
	if _, loadErr := cache.GetOrLoad(t.Context(), k2, func(context.Context) ([]int, error) { return []int{2}, nil }); loadErr != nil {
		t.Fatalf("load k2: %v", loadErr)
	}
	advance(time.Second)
	k3 := key{W: timewindow.Last30d, TZ: 0}
	if _, loadErr := cache.GetOrLoad(t.Context(), k3, func(context.Context) ([]int, error) { return []int{3}, nil }); loadErr != nil {
		t.Fatalf("load k3: %v", loadErr)
	}
	if cache.Len() != 2 {
		t.Fatalf("cache.Len() = %d, want 2", cache.Len())
	}
}

func TestCacheCancellationDoesNotAbortPeerWaiters(t *testing.T) {
	t.Parallel()

	cache := timewindow.NewCache[struct{}, []int](timewindow.CacheOptions[[]int]{
		TTL:   time.Minute,
		Clone: slices.Clone[[]int],
	})

	// Pre-canceled context returns immediately without invoking loader.
	canceledCtx, cancelImmediate := context.WithCancel(t.Context())
	cancelImmediate()
	if _, err := cache.GetOrLoad(canceledCtx, struct{}{}, func(context.Context) ([]int, error) {
		t.Fatal("loader must not run for pre-canceled context")
		return nil, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled err = %v, want context.Canceled", err)
	}

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()

	err1Ch := make(chan error, 1)
	go func() {
		_, err := cache.GetOrLoad(ctx1, struct{}{}, func(loadCtx context.Context) ([]int, error) {
			calls.Add(1)
			close(started)
			<-release
			if err := loadCtx.Err(); err != nil {
				return nil, err
			}
			return []int{7, 8}, nil
		})
		err1Ch <- err
	}()

	<-started

	// Peer caller 2 joins while flight is active; then caller 1 cancels.
	type peerRes struct {
		val []int
		err error
	}
	res2Ch := make(chan peerRes, 1)
	go func() {
		v, err := cache.GetOrLoad(t.Context(), struct{}{}, func(context.Context) ([]int, error) {
			calls.Add(1)
			return []int{99}, nil
		})
		res2Ch <- peerRes{val: v, err: err}
	}()

	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}

	// Caller 3 joins AFTER caller 1 canceled while the loader is still running; it must still coalesce.
	res3Ch := make(chan peerRes, 1)
	go func() {
		v, err := cache.GetOrLoad(t.Context(), struct{}{}, func(context.Context) ([]int, error) {
			calls.Add(1)
			return []int{100}, nil
		})
		res3Ch <- peerRes{val: v, err: err}
	}()

	close(release)

	r2 := <-res2Ch
	r3 := <-res3Ch
	if r2.err != nil || !slices.Equal(r2.val, []int{7, 8}) {
		t.Fatalf("peer 2 = (%v, %v), want ([7 8], nil)", r2.val, r2.err)
	}
	if r3.err != nil || !slices.Equal(r3.val, []int{7, 8}) {
		t.Fatalf("peer 3 = (%v, %v), want ([7 8], nil)", r3.val, r3.err)
	}
	if calls.Load() != 1 {
		t.Fatalf("loader calls = %d, want 1", calls.Load())
	}

	// Mutating peer 2's slice must not affect peer 3's slice or cached entry.
	r2.val[0] = -1
	if r3.val[0] != 7 {
		t.Fatalf("peer 3 slice mutated via peer 2: %v", r3.val)
	}
	cached, err := cache.GetOrLoad(t.Context(), struct{}{}, func(context.Context) ([]int, error) {
		calls.Add(1)
		return nil, errors.New("unexpected reload")
	})
	if err != nil || !slices.Equal(cached, []int{7, 8}) {
		t.Fatalf("cached = (%v, %v), want ([7 8], nil)", cached, err)
	}
}

func TestCachePanicRecoveryPropagatesErrorAndAllowsRetry(t *testing.T) {
	t.Parallel()

	cache := timewindow.NewCache[string, int](timewindow.CacheOptions[int]{TTL: time.Minute})

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	const workers = 4
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = cache.GetOrLoad(t.Context(), "panic-key", func(context.Context) (int, error) {
				startOnce.Do(func() { close(started) })
				<-release
				panic("loader boom")
			})
		}(i)
	}
	<-started
	close(release)
	wg.Wait()

	for i, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "loader boom") {
			t.Fatalf("worker[%d] err = %v, want panic error containing 'loader boom'", i, err)
		}
	}
	if cache.Len() != 0 {
		t.Fatalf("cache.Len() after panic = %d, want 0", cache.Len())
	}

	// Subsequent call after panic must recover cleanly and load a fresh value.
	got, err := cache.GetOrLoad(t.Context(), "panic-key", func(context.Context) (int, error) {
		return 42, nil
	})
	if err != nil || got != 42 {
		t.Fatalf("retry after panic = (%d, %v), want (42, nil)", got, err)
	}
}

func TestCacheDistinctComparableKeysNeverCollide(t *testing.T) {
	t.Parallel()

	type trickyKey struct {
		A string
		B string
	}
	cache := timewindow.NewCache[trickyKey, string](timewindow.CacheOptions[string]{TTL: time.Minute})

	// Distinct keys that naive delimiter concatenation (e.g. A + ":" + B) would collide.
	k1 := trickyKey{A: "a:b", B: "c"}
	k2 := trickyKey{A: "a", B: "b:c"}

	// Both keys must be able to execute concurrently without blocking each other.
	entered := make(chan trickyKey, 2)
	release := make(chan struct{})

	var wg sync.WaitGroup
	var v1, v2 string
	var err1, err2 error

	wg.Add(2)
	go func() {
		defer wg.Done()
		v1, err1 = cache.GetOrLoad(t.Context(), k1, func(context.Context) (string, error) {
			entered <- k1
			<-release
			return "v1", nil
		})
	}()
	go func() {
		defer wg.Done()
		v2, err2 = cache.GetOrLoad(t.Context(), k2, func(context.Context) (string, error) {
			entered <- k2
			<-release
			return "v2", nil
		})
	}()

	// Both loaders must enter before either is released (proving zero singleflight collision).
	<-entered
	<-entered
	close(release)
	wg.Wait()

	if err1 != nil || v1 != "v1" || err2 != nil || v2 != "v2" {
		t.Fatalf("got (%q, %v) and (%q, %v), want (v1, nil) and (v2, nil)", v1, err1, v2, err2)
	}
	if cache.Len() != 2 {
		t.Fatalf("cache.Len() = %d, want 2", cache.Len())
	}
}

func TestResolveBoundsDelegationAndGranularity(t *testing.T) {
	t.Parallel()

	// US DST spring-forward date (2026-03-08): fixed offsets must produce uniform bucket steps with zero DST drift.
	now := time.Date(2026, 3, 8, 10, 35, 12, 0, time.UTC)

	delegated, err := timewindow.ResolveBounds(timewindow.Last24h, nil, nil, 480, now)
	if err != nil {
		t.Fatalf("ResolveBounds(preset) error = %v", err)
	}
	preset, err := timewindow.Resolve(timewindow.Last24h, 480, now)
	if err != nil {
		t.Fatalf("Resolve(preset) error = %v", err)
	}
	if delegated != preset || delegated.IsCustom() {
		t.Fatalf("delegated = %+v, want %+v (IsCustom=false)", delegated, preset)
	}

	tests := []struct {
		name           string
		from           time.Time
		to             time.Time
		tzOffsetMin    int32
		wantUnit       string
		wantCount      int
		wantStep       time.Duration
		wantStart      time.Time
		wantEnd        time.Time
		wantIncomplete time.Time
	}{
		{
			name:           "1m boundary past range",
			from:           time.Date(2026, 3, 8, 9, 0, 0, 0, time.UTC),
			to:             time.Date(2026, 3, 8, 9, 1, 0, 0, time.UTC),
			tzOffsetMin:    0,
			wantUnit:       timewindow.UnitMinute,
			wantCount:      1,
			wantStep:       time.Minute,
			wantStart:      time.Date(2026, 3, 8, 9, 0, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 8, 9, 1, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 8, 9, 1, 0, 0, time.UTC),
		},
		{
			name:           "2h boundary live straddling now",
			from:           time.Date(2026, 3, 8, 9, 0, 0, 0, time.UTC),
			to:             time.Date(2026, 3, 8, 11, 0, 0, 0, time.UTC),
			tzOffsetMin:    330,
			wantUnit:       timewindow.UnitMinute,
			wantCount:      120,
			wantStep:       time.Minute,
			wantStart:      time.Date(2026, 3, 8, 9, 0, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 8, 11, 0, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 8, 10, 35, 0, 0, time.UTC),
		},
		{
			name:           "just over 2h selects hourly with IST offset",
			from:           time.Date(2026, 3, 8, 8, 30, 0, 0, time.UTC),
			to:             time.Date(2026, 3, 8, 10, 30, 1, 0, time.UTC),
			tzOffsetMin:    330,
			wantUnit:       timewindow.UnitHour,
			wantCount:      3,
			wantStep:       time.Hour,
			wantStart:      time.Date(2026, 3, 8, 8, 30, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 8, 11, 30, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 8, 10, 30, 0, 0, time.UTC),
		},
		{
			name:           "72h boundary stays hourly",
			from:           time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC),
			to:             time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC),
			tzOffsetMin:    0,
			wantUnit:       timewindow.UnitHour,
			wantCount:      72,
			wantStep:       time.Hour,
			wantStart:      time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 8, 10, 0, 0, 0, time.UTC),
		},
		{
			name:           "over 72h selects UTC+8 calendar day",
			from:           time.Date(2026, 3, 5, 16, 0, 0, 0, time.UTC),
			to:             time.Date(2026, 3, 8, 16, 0, 1, 0, time.UTC),
			tzOffsetMin:    480,
			wantUnit:       timewindow.UnitDay,
			wantCount:      4,
			wantStep:       24 * time.Hour,
			wantStart:      time.Date(2026, 3, 5, 16, 0, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 3, 9, 16, 0, 0, 0, time.UTC),
			wantIncomplete: time.Date(2026, 3, 7, 16, 0, 0, 0, time.UTC),
		},
		{
			name:           "90d max boundary future range",
			from:           time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
			to:             time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC).Add(timewindow.MaxCustomDuration),
			tzOffsetMin:    timewindow.MinTZOffsetMin,
			wantUnit:       timewindow.UnitDay,
			wantCount:      90,
			wantStep:       24 * time.Hour,
			wantStart:      time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
			wantEnd:        time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC).Add(timewindow.MaxCustomDuration),
			wantIncomplete: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rng, resolveErr := timewindow.ResolveBounds("", &tc.from, &tc.to, tc.tzOffsetMin, now)
			if resolveErr != nil {
				t.Fatalf("ResolveBounds() error = %v", resolveErr)
			}
			if !rng.IsCustom() || rng.Window != "" {
				t.Fatalf("expected custom range with empty Window, got %+v", rng)
			}
			if rng.Unit != tc.wantUnit || rng.BucketCount != tc.wantCount || rng.Step != tc.wantStep {
				t.Fatalf("geometry = (%q,%d,%v), want (%q,%d,%v)", rng.Unit, rng.BucketCount, rng.Step, tc.wantUnit, tc.wantCount, tc.wantStep)
			}
			if !rng.Start.Equal(tc.wantStart) || !rng.End.Equal(tc.wantEnd) || !rng.IncompleteAfter.Equal(tc.wantIncomplete) {
				t.Fatalf("bounds = [%v, %v, %v], want [%v, %v, %v]", rng.Start, rng.End, rng.IncompleteAfter, tc.wantStart, tc.wantEnd, tc.wantIncomplete)
			}
			starts := rng.BucketStarts()
			if len(starts) != tc.wantCount {
				t.Fatalf("len(BucketStarts) = %d, want %d", len(starts), tc.wantCount)
			}
			for i := 1; i < len(starts); i++ {
				if diff := starts[i].Sub(starts[i-1]); diff != tc.wantStep {
					t.Fatalf("step[%d] = %v, want %v", i, diff, tc.wantStep)
				}
			}
		})
	}
}

func TestResolveBoundsValidationErrors(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	zero := time.Time{}

	tests := []struct {
		name           string
		from           *time.Time
		to             *time.Time
		tzOffsetMin    int32
		wantViolations map[string]string
	}{
		{
			name:           "only from provided",
			from:           new(base),
			tzOffsetMin:    0,
			wantViolations: map[string]string{"to": apperr.ViolationRequired},
		},
		{
			name:           "only to provided",
			to:             new(base),
			tzOffsetMin:    0,
			wantViolations: map[string]string{"from": apperr.ViolationRequired},
		},
		{
			name:           "zero from timestamp",
			from:           &zero,
			to:             new(base),
			tzOffsetMin:    0,
			wantViolations: map[string]string{"from": apperr.ViolationRequired},
		},
		{
			name:           "from equals to",
			from:           new(base),
			to:             new(base),
			tzOffsetMin:    0,
			wantViolations: map[string]string{"to": apperr.ViolationOutOfRange},
		},
		{
			name:           "from after to",
			from:           new(base.Add(time.Hour)),
			to:             new(base),
			tzOffsetMin:    0,
			wantViolations: map[string]string{"to": apperr.ViolationOutOfRange},
		},
		{
			name:           "duration below 1 minute",
			from:           new(base),
			to:             new(base.Add(59 * time.Second)),
			tzOffsetMin:    0,
			wantViolations: map[string]string{"to": apperr.ViolationOutOfRange},
		},
		{
			name:           "duration above 90 days",
			from:           new(base),
			to:             new(base.Add(timewindow.MaxCustomDuration + time.Second)),
			tzOffsetMin:    0,
			wantViolations: map[string]string{"to": apperr.ViolationOutOfRange},
		},
		{
			name:        "invalid tz offset combined with missing to",
			from:        new(base),
			tzOffsetMin: timewindow.MaxTZOffsetMin + 1,
			wantViolations: map[string]string{
				"tz_offset_min": apperr.ViolationOutOfRange,
				"to":            apperr.ViolationRequired,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := timewindow.ResolveBounds(timewindow.Last7d, tc.from, tc.to, tc.tzOffsetMin, base)
			appErr, ok := errors.AsType[*apperr.Error](err)
			if !ok {
				t.Fatalf("expected *apperr.Error, got %T (%v)", err, err)
			}
			if appErr.Kind != apperr.KindInvalidInput || appErr.Code != timewindow.CodeInvalidInput {
				t.Fatalf("err = (%v, %q), want (KindInvalidInput, %q)", appErr.Kind, appErr.Code, timewindow.CodeInvalidInput)
			}
			got := make(map[string]string, len(appErr.Violations))
			for _, v := range appErr.Violations {
				got[v.Field] = v.Code
			}
			if len(got) != len(tc.wantViolations) {
				t.Fatalf("violations = %+v, want %+v", appErr.Violations, tc.wantViolations)
			}
			for field, wantCode := range tc.wantViolations {
				if got[field] != wantCode {
					t.Fatalf("violation[%s] = %q, want %q", field, got[field], wantCode)
				}
			}
		})
	}
}

func TestResolveBoundsFillBucketsIntegration(t *testing.T) {
	t.Parallel()

	type point struct {
		At    time.Time
		Count int64
	}
	from := time.Date(2026, 6, 15, 10, 0, 15, 0, time.UTC)
	to := time.Date(2026, 6, 15, 10, 3, 45, 0, time.UTC)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	rng, err := timewindow.ResolveBounds("", &from, &to, 0, now)
	if err != nil {
		t.Fatalf("ResolveBounds() error = %v", err)
	}
	if rng.Unit != timewindow.UnitMinute || rng.BucketCount != 4 {
		t.Fatalf("geometry = (%q, %d), want (minute, 4)", rng.Unit, rng.BucketCount)
	}
	filled := timewindow.FillBuckets(
		rng,
		[]point{{At: time.Date(2026, 6, 15, 10, 2, 0, 0, time.UTC), Count: 9}},
		func(p point) time.Time { return p.At },
		func(ts time.Time) point { return point{At: ts} },
	)
	if len(filled) != 4 || filled[2].Count != 9 || filled[0].Count != 0 || filled[3].Count != 0 {
		t.Fatalf("unexpected filled buckets: %+v", filled)
	}
}

func TestCacheLoadTimeoutBoundsDetachedLoader(t *testing.T) {
	t.Parallel()

	// Default LoadTimeout applies a bounded deadline even when caller ctx has none.
	defaultCache := timewindow.NewCache[string, int](timewindow.CacheOptions[int]{TTL: time.Minute})
	var sawDeadline bool
	got, err := defaultCache.GetOrLoad(t.Context(), "default", func(loadCtx context.Context) (int, error) {
		dl, ok := loadCtx.Deadline()
		sawDeadline = ok && time.Until(dl) > 0 && time.Until(dl) <= timewindow.DefaultCacheLoadTimeout+time.Second
		return 1, nil
	})
	if err != nil || got != 1 || !sawDeadline {
		t.Fatalf("default LoadTimeout load = (%d, %v, deadline=%v), want (1, nil, true)", got, err, sawDeadline)
	}

	// Explicit short LoadTimeout cancels a stalled loader and does not cache the timeout error.
	shortCache := timewindow.NewCache[string, int](timewindow.CacheOptions[int]{
		TTL:         time.Minute,
		LoadTimeout: 30 * time.Millisecond,
	})
	_, err = shortCache.GetOrLoad(t.Context(), "slow", func(loadCtx context.Context) (int, error) {
		<-loadCtx.Done()
		return 0, loadCtx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow loader err = %v, want context.DeadlineExceeded", err)
	}
	if shortCache.Len() != 0 {
		t.Fatalf("cache.Len() after timeout = %d, want 0", shortCache.Len())
	}

	retryVal, err := shortCache.GetOrLoad(t.Context(), "slow", func(context.Context) (int, error) {
		return 7, nil
	})
	if err != nil || retryVal != 7 {
		t.Fatalf("retry after timeout = (%d, %v), want (7, nil)", retryVal, err)
	}
}
