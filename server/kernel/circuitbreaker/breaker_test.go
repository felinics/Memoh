package circuitbreaker_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/felinics/memoh/v2/server/kernel/circuitbreaker"
)

var (
	errUpstream503 = errors.New("upstream 503")
	errClient400   = errors.New("client 400")
)

func onlyUpstreamErr(err error) bool {
	return errors.Is(err, errUpstream503)
}

func TestBreakerConsecutiveFailuresCooldownAndHalfOpenRecovery(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var transitions []circuitbreaker.TransitionEvent
	reg := circuitbreaker.NewRegistry(circuitbreaker.WithClock(clock))
	t.Cleanup(func() { _ = reg.Close() })
	reg.SetOnStateChange(func(ev circuitbreaker.TransitionEvent) {
		transitions = append(transitions, ev)
	})

	policy := circuitbreaker.Policy{
		AutoEnabled:         true,
		ConsecutiveFailures: 3,
		FailureRateBasisPt:  0,
		MinRequests:         10,
		Window:              30 * time.Second,
		Cooldown:            20 * time.Second,
		HalfOpenMaxProbes:   2,
	}
	reg.MustRegister(circuitbreaker.Definition{
		Key:           "dep.upstream.primary",
		Description:   "Primary upstream",
		DefaultPolicy: policy,
		ShouldTrip:    onlyUpstreamErr,
	})

	b, ok := reg.Breaker("dep.upstream.primary")
	if !ok {
		t.Fatal("expected breaker to be registered")
	}
	ctx := t.Context()

	// 100 client 4xx errors and context.Canceled must NEVER trip the circuit.
	for range 100 {
		if err := b.Execute(ctx, func(context.Context) error { return errClient400 }); !errors.Is(err, errClient400) {
			t.Fatalf("expected errClient400, got %v", err)
		}
		if err := b.Execute(ctx, func(context.Context) error { return context.Canceled }); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	}
	if snap := b.Snapshot(); snap.State != circuitbreaker.StateClosed || snap.ConsecutiveFailures != 0 {
		t.Fatalf("client/canceled errors must not trip breaker: %+v", snap)
	}

	// 3 consecutive upstream 503 failures trip Open.
	for range 3 {
		if err := b.Execute(ctx, func(context.Context) error { return errUpstream503 }); !errors.Is(err, errUpstream503) {
			t.Fatalf("expected errUpstream503, got %v", err)
		}
	}
	if snap := b.Snapshot(); snap.State != circuitbreaker.StateOpen || snap.OpenUntil == nil {
		t.Fatalf("expected StateOpen after 3 consecutive failures, got %+v", snap)
	}

	// Calls during cooldown fail fast with ErrOpen without invoking fn.
	called := false
	if err := b.Execute(ctx, func(context.Context) error {
		called = true
		return nil
	}); !errors.Is(err, circuitbreaker.ErrOpen) || called {
		t.Fatalf("expected ErrOpen without invoking fn, got err=%v called=%v", err, called)
	}

	// Advance past cooldown -> HalfOpen probe failure immediately re-opens.
	advance(21 * time.Second)
	if err := b.Execute(ctx, func(context.Context) error { return errUpstream503 }); !errors.Is(err, errUpstream503) {
		t.Fatalf("expected half-open probe error, got %v", err)
	}
	if snap := b.Snapshot(); snap.State != circuitbreaker.StateOpen {
		t.Fatalf("expected immediate re-open on failed probe, got %+v", snap)
	}

	// Advance past second cooldown -> 2 successful probes close the circuit.
	advance(21 * time.Second)
	for range 2 {
		val, err := circuitbreaker.Do(ctx, b, func(context.Context) (string, error) { return "ok", nil })
		if err != nil || val != "ok" {
			t.Fatalf("expected half-open probe success, got (%q, %v)", val, err)
		}
	}
	if snap := b.Snapshot(); snap.State != circuitbreaker.StateClosed || snap.ConsecutiveFailures != 0 {
		t.Fatalf("expected StateClosed after 2 probe successes, got %+v", snap)
	}
	if len(transitions) < 4 {
		t.Fatalf("expected >= 4 transitions (closed->open->half_open->open->half_open->closed), got %+v", transitions)
	}
}

func TestBreakerSlidingWindowFailureRateAndMinRequests(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	reg := circuitbreaker.NewRegistry(circuitbreaker.WithClock(func() time.Time { return now }))
	t.Cleanup(func() { _ = reg.Close() })

	reg.MustRegister(circuitbreaker.Definition{
		Key: "dep.window.test",
		DefaultPolicy: circuitbreaker.Policy{
			AutoEnabled:         true,
			ConsecutiveFailures: 0,    // disabled; rely purely on sliding window rate
			FailureRateBasisPt:  5000, // 50%
			MinRequests:         10,
			Window:              30 * time.Second,
			Cooldown:            15 * time.Second,
			HalfOpenMaxProbes:   1,
		},
		ShouldTrip: onlyUpstreamErr,
	})

	ctx := t.Context()
	// 4 successes + 4 failures (8 < MinRequests=10) -> must stay Closed.
	for range 4 {
		_ = reg.Execute(ctx, "dep.window.test", func(context.Context) error { return nil })
		_ = reg.Execute(ctx, "dep.window.test", func(context.Context) error { return errUpstream503 })
	}
	b, _ := reg.Breaker("dep.window.test")
	if b.Snapshot().State != circuitbreaker.StateClosed {
		t.Fatalf("expected closed below min_requests, got %+v", b.Snapshot())
	}

	// Add 1 success + 1 failure -> 10 requests, 5 failures = 50% -> trips Open!
	_ = reg.Execute(ctx, "dep.window.test", func(context.Context) error { return nil })
	_ = reg.Execute(ctx, "dep.window.test", func(context.Context) error { return errUpstream503 })
	snap := b.Snapshot()
	if snap.State != circuitbreaker.StateOpen || snap.FailureRateBasisPt != 5000 {
		t.Fatalf("expected open at 50%% failure rate, got %+v", snap)
	}
}

func TestBreakerManualKillSwitchPrecedenceAndAutoDisabled(t *testing.T) {
	t.Parallel()

	var forced atomic.Bool
	reg := circuitbreaker.NewRegistry()
	t.Cleanup(func() { _ = reg.Close() })
	reg.BindKillSwitchChecker(func(_ context.Context, key string) bool {
		return key == "dep.primary.disabled" && forced.Load()
	})
	reg.MustRegister(circuitbreaker.Definition{
		Key:                 "dep.primary.breaker",
		DefaultPolicy:       circuitbreaker.DefaultPolicy(),
		LinkedKillSwitchKey: "dep.primary.disabled",
		ShouldTrip:          onlyUpstreamErr,
	})

	ctx := t.Context()
	forced.Store(true)
	called := false
	err := reg.Execute(ctx, "dep.primary.breaker", func(context.Context) error {
		called = true
		return nil
	})
	if !errors.Is(err, circuitbreaker.ErrForcedOpen) || called {
		t.Fatalf("expected ErrForcedOpen without calling fn, got err=%v called=%v", err, called)
	}
	b, _ := reg.Breaker("dep.primary.breaker")
	if snap := b.Snapshot(); snap.State != circuitbreaker.StateClosed || snap.WindowRequests != 0 {
		t.Fatalf("forced-open rejections must not pollute automatic window counts: %+v", snap)
	}

	// Release manual switch and disable auto-tripping via hot ApplyPolicies.
	forced.Store(false)
	disabledPolicy := circuitbreaker.DefaultPolicy()
	disabledPolicy.AutoEnabled = false
	reg.ApplyPolicies(map[string]circuitbreaker.Policy{"dep.primary.breaker": disabledPolicy})

	for range 10 {
		_ = b.Execute(ctx, func(context.Context) error { return errUpstream503 })
	}
	if b.Snapshot().State != circuitbreaker.StateClosed {
		t.Fatalf("auto_enabled=false must never trip circuit, got %+v", b.Snapshot())
	}

	// Reverting overrides restores DefaultPolicy.
	reg.ApplyPolicies(nil)
	if !b.Policy().AutoEnabled {
		t.Fatal("expected ApplyPolicies(nil) to revert breaker back to DefaultPolicy")
	}
}

func TestBreakerPolicyValidationAndMetrics(t *testing.T) {
	t.Parallel()

	invalid := circuitbreaker.DefaultPolicy()
	invalid.ConsecutiveFailures = 0
	invalid.FailureRateBasisPt = 0
	if err := invalid.Validate(); !errors.Is(err, circuitbreaker.ErrInvalidPolicy) {
		t.Fatalf("expected ErrInvalidPolicy when both triggers disabled, got %v", err)
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })

	reg := circuitbreaker.NewRegistry(circuitbreaker.WithMeterProvider(mp))
	t.Cleanup(func() { _ = reg.Close() })
	reg.MustRegister(circuitbreaker.Definition{
		Key:           "dep.metrics.test",
		DefaultPolicy: circuitbreaker.DefaultPolicy(),
		ShouldTrip:    onlyUpstreamErr,
	})
	_ = reg.Execute(t.Context(), "dep.metrics.test", func(context.Context) error { return nil })

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	foundState := false
	foundCalls := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case circuitbreaker.MetricState:
				foundState = true
			case circuitbreaker.MetricCalls:
				foundCalls = true
			}
		}
	}
	if !foundState || !foundCalls {
		t.Fatalf("expected %s and %s metrics, foundState=%v foundCalls=%v",
			circuitbreaker.MetricState, circuitbreaker.MetricCalls, foundState, foundCalls)
	}
}

func TestBreakerConcurrentRaceSafety(t *testing.T) {
	t.Parallel()

	reg := circuitbreaker.NewRegistry()
	t.Cleanup(func() { _ = reg.Close() })
	reg.MustRegister(circuitbreaker.Definition{
		Key:           "dep.concurrent",
		DefaultPolicy: circuitbreaker.DefaultPolicy(),
		ShouldTrip:    onlyUpstreamErr,
	})

	var wg sync.WaitGroup
	ctx := t.Context()
	for i := range 8 {
		wg.Go(func() {
			for j := range 50 {
				_ = reg.Execute(ctx, "dep.concurrent", func(context.Context) error {
					if (i+j)%3 == 0 {
						return errUpstream503
					}
					return nil
				})
				_ = reg.RuntimeSnapshots()
			}
		})
	}
	wg.Wait()
}

func TestBreakerHalfOpenPanicDoesNotWedge(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clk := func() time.Time { return now }
	reg := circuitbreaker.NewRegistry(circuitbreaker.WithClock(clk))
	t.Cleanup(func() { _ = reg.Close() })

	policy := circuitbreaker.DefaultPolicy()
	policy.ConsecutiveFailures = 2
	policy.FailureRateBasisPt = 0
	policy.Cooldown = 10 * time.Second
	policy.HalfOpenMaxProbes = 1
	reg.MustRegister(circuitbreaker.Definition{
		Key:           "dep.panic",
		DefaultPolicy: policy,
		ShouldTrip:    onlyUpstreamErr,
	})
	b, _ := reg.Breaker("dep.panic")
	ctx := t.Context()

	for range 2 {
		_ = b.Execute(ctx, func(context.Context) error { return errUpstream503 })
	}
	if got := b.Snapshot().State; got != circuitbreaker.StateOpen {
		t.Fatalf("expected Open, got %v", got)
	}

	now = now.Add(11 * time.Second)
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = b.Execute(ctx, func(context.Context) error { panic("boom in half-open probe") })
	}()
	if !panicked {
		t.Fatal("expected panic to propagate out of Execute")
	}
	if got := b.Snapshot().State; got != circuitbreaker.StateOpen {
		t.Fatalf("expected Open after half-open probe panic, got %v", got)
	}

	now = now.Add(11 * time.Second)
	if err := b.Execute(ctx, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("expected probe after panic cooldown to succeed, got %v", err)
	}
	if got := b.Snapshot().State; got != circuitbreaker.StateClosed {
		t.Fatalf("expected Closed after successful recovery probe, got %v", got)
	}
}

func TestBreakerUpdatePolicyClosesSatisfiedHalfOpenAndPreventsPostDisableTrip(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clk := func() time.Time { return now }
	reg := circuitbreaker.NewRegistry(circuitbreaker.WithClock(clk))
	t.Cleanup(func() { _ = reg.Close() })

	policy := circuitbreaker.DefaultPolicy()
	policy.ConsecutiveFailures = 2
	policy.FailureRateBasisPt = 0
	policy.Cooldown = 10 * time.Second
	policy.HalfOpenMaxProbes = 4
	reg.MustRegister(circuitbreaker.Definition{
		Key:           "dep.policy",
		DefaultPolicy: policy,
		ShouldTrip:    onlyUpstreamErr,
	})
	b, _ := reg.Breaker("dep.policy")
	ctx := t.Context()

	for range 2 {
		_ = b.Execute(ctx, func(context.Context) error { return errUpstream503 })
	}
	now = now.Add(11 * time.Second)
	for range 2 {
		if err := b.Execute(ctx, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("half-open probe failed: %v", err)
		}
	}
	if got := b.Snapshot().State; got != circuitbreaker.StateHalfOpen {
		t.Fatalf("expected HalfOpen after 2/4 probes, got %v", got)
	}

	// Lowering HalfOpenMaxProbes to 2 must immediately close instead of deadlocking.
	lowered := policy
	lowered.HalfOpenMaxProbes = 2
	if err := b.UpdatePolicy(lowered); err != nil {
		t.Fatalf("UpdatePolicy(lowered): %v", err)
	}
	if got := b.Snapshot().State; got != circuitbreaker.StateClosed {
		t.Fatalf("expected Closed when HalfOpenMaxProbes reduced to <= halfOpenSuccesses, got %v", got)
	}

	// Disabling AutoEnabled concurrently while an in-flight call fails must not trip the breaker to Open.
	_ = b.Execute(ctx, func(context.Context) error { return errUpstream503 })
	started := make(chan struct{})
	updated := make(chan error, 1)
	go func() {
		<-started
		disabled := lowered
		disabled.AutoEnabled = false
		updated <- b.UpdatePolicy(disabled)
	}()
	err := b.Execute(ctx, func(context.Context) error {
		close(started)
		if uErr := <-updated; uErr != nil {
			t.Errorf("UpdatePolicy(disabled): %v", uErr)
		}
		return errUpstream503
	})
	if !errors.Is(err, errUpstream503) {
		t.Fatalf("expected errUpstream503, got %v", err)
	}
	if got := b.Snapshot().State; got != circuitbreaker.StateClosed {
		t.Fatalf("expected Closed after disabling AutoEnabled mid-flight, got %v", got)
	}
}

func TestDoKeyAndExecuteWarnOnceOnUnregisteredKey(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	// Nil registry executes directly without error.
	if val, err := circuitbreaker.DoKey(ctx, nil, "dep.nil.registry", func(context.Context) (string, error) {
		return "ok", nil
	}); err != nil || val != "ok" {
		t.Fatalf("DoKey(nil) = (%q, %v), want (\"ok\", nil)", val, err)
	}
	var nilReg *circuitbreaker.Registry
	if err := nilReg.Execute(ctx, "dep.nil.registry", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("nil Execute failed: %v", err)
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	reg := circuitbreaker.NewRegistry(circuitbreaker.WithLogger(logger))
	t.Cleanup(func() { _ = reg.Close() })

	// Repeated calls for the same unregistered key execute fail-open and emit exactly one WARN log.
	for range 3 {
		val, err := circuitbreaker.DoKey(ctx, reg, "dep.missing.upstream", func(context.Context) (int, error) {
			return 42, nil
		})
		if err != nil || val != 42 {
			t.Fatalf("DoKey(unregistered) = (%d, %v), want (42, nil)", val, err)
		}
		if err := reg.Execute(ctx, "dep.missing.upstream", func(context.Context) error { return nil }); err != nil {
			t.Fatalf("Execute(unregistered) failed: %v", err)
		}
	}
	if got := strings.Count(buf.String(), "circuit_breaker_unregistered_key"); got != 1 {
		t.Fatalf("expected exactly 1 unregistered warning log, got %d in %q", got, buf.String())
	}
	if !strings.Contains(buf.String(), "breaker=dep.missing.upstream") {
		t.Fatalf("expected breaker attribute in warning log, got %q", buf.String())
	}

	// Registering the key afterward routes calls through the breaker instead of bypassing.
	reg.MustRegister(circuitbreaker.Definition{
		Key:           "dep.missing.upstream",
		DefaultPolicy: circuitbreaker.DefaultPolicy(),
		ShouldTrip:    onlyUpstreamErr,
	})
	if err := reg.Execute(ctx, "dep.missing.upstream", func(context.Context) error { return errUpstream503 }); !errors.Is(err, errUpstream503) {
		t.Fatalf("Execute(registered) = %v, want %v", err, errUpstream503)
	}
	b, ok := reg.Breaker("dep.missing.upstream")
	if !ok || b.Snapshot().ConsecutiveFailures != 1 {
		t.Fatalf("expected registered breaker to record failure, ok=%v snap=%+v", ok, b.Snapshot())
	}
}

func TestBreakerIsForcedOpenAndIsOpenOrForcedOpen(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	var nilBreaker *circuitbreaker.Breaker
	if nilBreaker.IsForcedOpen(ctx) || nilBreaker.IsOpenOrForcedOpen(ctx) {
		t.Fatal("nil breaker must report false for IsForcedOpen and IsOpenOrForcedOpen")
	}

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	clk := func() time.Time { return now }
	reg := circuitbreaker.NewRegistry(circuitbreaker.WithClock(clk))
	t.Cleanup(func() { _ = reg.Close() })

	var killActive atomic.Bool
	reg.BindKillSwitchChecker(func(_ context.Context, key string) bool {
		return key == "dep.forced.disabled" && killActive.Load()
	})

	policy := circuitbreaker.DefaultPolicy()
	policy.ConsecutiveFailures = 2
	policy.FailureRateBasisPt = 0
	policy.Cooldown = 10 * time.Second
	policy.HalfOpenMaxProbes = 1
	reg.MustRegister(circuitbreaker.Definition{
		Key:                 "dep.forced",
		DefaultPolicy:       policy,
		LinkedKillSwitchKey: "dep.forced.disabled",
		ShouldTrip:          onlyUpstreamErr,
	})
	b, _ := reg.Breaker("dep.forced")

	if b.IsForcedOpen(ctx) || b.IsOpenOrForcedOpen(ctx) {
		t.Fatal("closed breaker with inactive kill switch must report false")
	}

	killActive.Store(true)
	if !b.IsForcedOpen(ctx) || !b.IsOpenOrForcedOpen(ctx) {
		t.Fatal("active kill switch must set both IsForcedOpen and IsOpenOrForcedOpen to true")
	}
	if err := b.Execute(ctx, func(context.Context) error { return nil }); !errors.Is(err, circuitbreaker.ErrForcedOpen) {
		t.Fatalf("Execute under active kill switch = %v, want ErrForcedOpen", err)
	}

	killActive.Store(false)
	for range 2 {
		_ = b.Execute(ctx, func(context.Context) error { return errUpstream503 })
	}
	if b.IsForcedOpen(ctx) {
		t.Fatal("auto-opened breaker without kill switch must report IsForcedOpen=false")
	}
	if !b.IsOpenOrForcedOpen(ctx) {
		t.Fatal("auto-opened breaker must report IsOpenOrForcedOpen=true")
	}

	now = now.Add(11 * time.Second)
	if b.IsForcedOpen(ctx) || b.IsOpenOrForcedOpen(ctx) {
		t.Fatal("half-open breaker after cooldown must report false for IsForcedOpen and IsOpenOrForcedOpen")
	}
}
