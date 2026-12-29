package watchdog

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestDiscoveryReadDeadlines(t *testing.T) {
	t.Parallel()
	for _, seek := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var reads []context.Context
			idx := &recoveryIndex{entries: makeEntries(1, false)}
			idx.read = func(ctx context.Context, next bool) error {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) != time.Second {
					t.Fatalf("seek=%t: missing independent probe deadline: %v", next, deadline)
				}
				reads = append(reads, ctx)
				if next == seek {
					<-ctx.Done()
					return ctx.Err()
				}
				time.Sleep(time.Second / 2)
				return nil
			}
			w := New(idx, parked, enqueue, Config{ProbeTimeout: time.Second, PerBucketLimit: 1})
			_, err := w.Sweep(t.Context())
			if !errors.Is(err, context.DeadlineExceeded) || seek != (len(reads) == 2) {
				t.Fatalf("seek=%t: reads=%d err=%v", seek, len(reads), err)
			}
			if seek && !errors.Is(reads[0].Err(), context.Canceled) {
				t.Fatalf("first read was not released immediately: %v", reads[0].Err())
			}
		})
	}
}

func TestWatchdogStalledDiscoveryLosesReadiness(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		idx := &recoveryIndex{}
		gate := make(chan struct{})
		idx.read = func(context.Context, bool) error {
			if idx.scans == 2 {
				<-gate
			}
			return nil
		}
		w := New(idx, parked, enqueue, Config{Interval: time.Second, ProbeTimeout: time.Second})
		if err := w.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !w.Ready() {
			t.Error("first discovery should establish readiness")
		}
		time.Sleep(3*time.Second + time.Millisecond)
		synctest.Wait()
		if w.Ready() || idx.scans != 2 {
			t.Errorf("stalled discovery remained ready: scans=%d", idx.scans)
		}
		if _, err := w.Sweep(t.Context()); err != nil || w.Ready() {
			t.Errorf("manual sweep masked stalled discovery: ready=%t err=%v", w.Ready(), err)
		}
		close(gate)
		synctest.Wait()
		if !w.Ready() {
			t.Error("discovery did not restore readiness")
		}
		if err := w.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRedisBacklogKeepsWatchdogReadyWithoutOverlappingSweeps(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		idx := &recoveryIndex{entries: makeEntries(9, true)}
		tail := idx.entries[8].Key
		start := time.Now()
		var starts []time.Duration
		idx.read = func(_ context.Context, next bool) error {
			if !next {
				starts = append(starts, time.Since(start))
			}
			return nil
		}
		idx.claim = func(key store.TurnKey) (store.RecoveryClaimResult, error) {
			time.Sleep(500 * time.Millisecond)
			if key != tail {
				return store.RecoveryClaimResult{}, errors.New("broken entry")
			}
			return store.RecoveryClaimResult{Claim: &store.RecoveryClaim{TurnKey: key}}, nil
		}
		meters := telemetrytest.NewProviders(t)
		w := New(idx, parked, enqueue, Config{Interval: time.Second, ProbeTimeout: time.Second, PerBucketLimit: 4, MeterProvider: meters.MeterProvider})
		if err := w.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if got := meters.CounterInt64(t, "agentsession.watchdog.entries", attribute.String("outcome", "probe_error")); !w.Ready() || got != 8 {
			t.Errorf("mid-sweep: ready=%t probe errors=%d", w.Ready(), got)
		}
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		if err := w.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Nine half-second probes, followed by the full one-second interval.
		if !slices.Equal(starts, []time.Duration{0, 5500 * time.Millisecond}) || !slices.Equal(idx.removed, []store.TurnKey{tail}) {
			t.Errorf("sweep starts=%v, removed=%v", starts, idx.removed)
		}
	})
}

func TestDiscoveryReportsEachIndexErrorAndRecovers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		idx := &recoveryIndex{}
		first, second := errors.New("first scan failed"), errors.New("second scan failed")
		idx.read = func(context.Context, bool) error {
			switch idx.scans {
			case 1:
				return first
			case 2:
				return second
			default:
				return nil
			}
		}
		var logs bytes.Buffer
		w := New(idx, parked, enqueue, Config{Interval: time.Second, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		if err := w.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			synctest.Wait()
			if w.Ready() {
				t.Error("failed index read marked ready")
			}
			time.Sleep(time.Second)
		}
		synctest.Wait()
		ready := w.Ready()
		if err := w.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !ready || idx.scans != 3 {
			t.Errorf("readiness after recovery: ready=%t scans=%d", ready, idx.scans)
		}
		for _, failure := range []error{first, second} {
			if !bytes.Contains(logs.Bytes(), []byte(failure.Error())) {
				t.Errorf("missing discovery failure %v in %s", failure, logs.String())
			}
		}
	})
}

func TestBackgroundSweepRecoversAfterPanic(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		var interrupted <-chan struct{}
		var starts []time.Duration
		start := time.Now()
		const private = "sensitive recovery payload"
		idx := &recoveryIndex{}
		idx.read = func(ctx context.Context, next bool) error {
			if next {
				interrupted = ctx.Done()
				time.Sleep(2 * time.Second)
				panic(private)
			}
			starts = append(starts, time.Since(start))
			if idx.scans == 2 {
				idx.entries = makeEntries(1, false)
			}
			return nil
		}
		meters := telemetrytest.NewProviders(t)
		count := func(outcome string) int64 {
			return meters.CounterInt64(t, "agentsession.watchdog.sweeps", attribute.String("outcome", outcome))
		}
		w := New(idx, parked, enqueue, Config{
			Interval: time.Second, PerBucketLimit: 1, MeterProvider: meters.MeterProvider,
			Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		})
		if err := w.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !w.Ready() || count("ok") != 1 {
			t.Error("first discovery should establish readiness")
		}
		// The next read panics after a successful first page and two intervals of work.
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if w.Ready() || count("error") != 1 || count("ok") != 1 {
			t.Errorf("panic: ready=%t errors=%d successes=%d", w.Ready(), count("error"), count("ok"))
		}
		select {
		case <-interrupted:
		default:
			t.Error("panic left a read deadline active")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !w.Ready() || count("ok") != 2 {
			t.Errorf("retry: ready=%t successes=%d", w.Ready(), count("ok"))
		}
		if err := w.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(starts, []time.Duration{0, time.Second, 4 * time.Second}) {
			t.Errorf("expected sequential sweeps with a full interval after panic, got %v", starts)
		}
		if log := logs.String(); !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "ScanBucketDueRecoveryAfter") ||
			strings.Contains(log, private) || strings.Contains(log, ".go:") || strings.Count(log, "\n") != 1 {
			t.Errorf("expected one sanitized error with a stack, got %s", log)
		}
	})
}

func TestBackgroundSweepStopsWhileWaitingAfterPanic(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		idx := &recoveryIndex{read: func(context.Context, bool) error { panic("read") }}
		w := New(idx, parked, enqueue, Config{Interval: time.Second})
		if err := w.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		start := time.Now()
		if err := w.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) != 0 || w.Ready() || idx.scans != 1 {
			t.Errorf("stop: delay=%s ready=%t scans=%d", time.Since(start), w.Ready(), idx.scans)
		}
		// The background guard must not consume a manual caller's panic.
		defer func() {
			if got := recover(); got != "read" {
				t.Errorf("manual sweep panic = %v", got)
			}
		}()
		_, _ = w.Sweep(t.Context())
	})
}
