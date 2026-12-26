package agentsession

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
)

func TestDrainWakeupLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("already_deadline_exceeded_triggers_nonblocking_hard_cancel", func(t *testing.T) {
		t.Parallel()

		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		var beginCalls, stopCalls, cancelCalls, drainCalls, turnCalls int
		var cancelCtxErr, turnCtxErr error
		err := drainWakeupLifecycle(expiredCtx, wakeupDrainHooks{
			drainTimeout:   15 * time.Second,
			handoffTimeout: 5 * time.Second,
			beginDrain: func(ctx context.Context) {
				beginCalls++
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Fatalf("beginDrain did not receive expired deadline: %v", ctx.Err())
				}
			},
			stopClient: func(context.Context) error { stopCalls++; return nil },
			stopAndCancel: func(forceCtx context.Context) error {
				cancelCalls++
				cancelCtxErr = forceCtx.Err()
				return forceCtx.Err()
			},
			drainTurns: func(context.Context) error { drainCalls++; return nil },
			stopTurns: func(turnCtx context.Context) error {
				turnCalls++
				turnCtxErr = turnCtx.Err()
				return turnCtx.Err()
			},
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("drainWakeupLifecycle(expiredCtx) = %v, want context.DeadlineExceeded", err)
		}
		if beginCalls != 1 || stopCalls != 0 || cancelCalls != 1 || drainCalls != 0 || turnCalls != 1 {
			t.Fatalf("expected non-blocking hard cancel without soft Stop/Drain, got begin=%d stop=%d cancel=%d drain=%d turns=%d", beginCalls, stopCalls, cancelCalls, drainCalls, turnCalls)
		}
		if !errors.Is(cancelCtxErr, context.DeadlineExceeded) || !errors.Is(turnCtxErr, context.DeadlineExceeded) {
			t.Fatalf("expected already-expired DeadlineExceeded contexts for hard cancel, got cancel=%v turns=%v", cancelCtxErr, turnCtxErr)
		}
	})

	t.Run("canceled_without_deadline_detaches_and_bounds_by_drain_timeout", func(t *testing.T) {
		t.Parallel()

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		const drainTimeout = 300 * time.Millisecond
		start := time.Now()
		var softErr, turnsErr error
		var softRemaining, turnsRemaining time.Duration
		var cancelCalls int

		err := drainWakeupLifecycle(canceledCtx, wakeupDrainHooks{
			drainTimeout:   drainTimeout,
			handoffTimeout: 5 * time.Second,
			stopClient: func(stopCtx context.Context) error {
				softErr = stopCtx.Err()
				dl, ok := stopCtx.Deadline()
				if !ok {
					t.Fatal("softCtx missing deadline")
				}
				softRemaining = dl.Sub(start)
				return nil
			},
			stopAndCancel: func(context.Context) error { cancelCalls++; return nil },
			stopTurns: func(turnCtx context.Context) error {
				turnsErr = turnCtx.Err()
				dl, ok := turnCtx.Deadline()
				if !ok {
					t.Fatal("totalCtx passed to stopTurns missing deadline")
				}
				turnsRemaining = dl.Sub(start)
				return nil
			},
		})
		if err != nil {
			t.Fatalf("drainWakeupLifecycle(canceledCtx) = %v, want nil", err)
		}
		if softErr != nil || turnsErr != nil {
			t.Fatalf("expected detached non-canceled contexts, got softErr=%v turnsErr=%v", softErr, turnsErr)
		}
		if cancelCalls != 0 {
			t.Fatalf("expected 0 StopAndCancel calls when Stop succeeds, got %d", cancelCalls)
		}
		if softRemaining <= 0 || softRemaining > drainTimeout/wakeupSoftDrainBudgetDivisor+75*time.Millisecond {
			t.Fatalf("softCtx deadline offset = %v, want bounded soft slice of %v", softRemaining, drainTimeout)
		}
		if turnsRemaining <= 0 || turnsRemaining > drainTimeout+75*time.Millisecond {
			t.Fatalf("turns totalCtx deadline offset = %v, want <= %v", turnsRemaining, drainTimeout)
		}
	})

	t.Run("wide_caller_deadline_tightened_to_drain_timeout", func(t *testing.T) {
		t.Parallel()

		wideCtx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		const drainTimeout = 250 * time.Millisecond
		start := time.Now()
		var turnsRemaining time.Duration

		err := drainWakeupLifecycle(wideCtx, wakeupDrainHooks{
			drainTimeout:   drainTimeout,
			handoffTimeout: 5 * time.Second,
			stopClient:     func(context.Context) error { return nil },
			stopAndCancel:  func(context.Context) error { return nil },
			stopTurns: func(turnCtx context.Context) error {
				dl, ok := turnCtx.Deadline()
				if !ok {
					t.Fatal("totalCtx passed to stopTurns missing deadline")
				}
				turnsRemaining = dl.Sub(start)
				return nil
			},
		})
		if err != nil {
			t.Fatalf("drainWakeupLifecycle(wideCtx) = %v, want nil", err)
		}
		if turnsRemaining <= 0 || turnsRemaining > drainTimeout+75*time.Millisecond {
			t.Fatalf("turns totalCtx deadline offset = %v, want tightened to drainTimeout %v (not caller 1m)", turnsRemaining, drainTimeout)
		}
	})

	t.Run("tight_caller_deadline_bounds_stop_force_and_turns", func(t *testing.T) {
		t.Parallel()

		const callerBudget = 180 * time.Millisecond
		tightCtx, cancel := context.WithTimeout(t.Context(), callerBudget)
		defer cancel()
		callerDeadline, _ := tightCtx.Deadline()

		softFailure := errors.New("soft stop timed out")
		var softDL, forceDL, turnsDL time.Time
		var forceCalls, turnCalls int

		err := drainWakeupLifecycle(tightCtx, wakeupDrainHooks{
			drainTimeout:   15 * time.Second,
			handoffTimeout: 5 * time.Second,
			stopClient: func(stopCtx context.Context) error {
				softDL, _ = stopCtx.Deadline()
				return softFailure
			},
			stopAndCancel: func(forceCtx context.Context) error {
				forceCalls++
				forceDL, _ = forceCtx.Deadline()
				return nil
			},
			stopTurns: func(turnCtx context.Context) error {
				turnCalls++
				turnsDL, _ = turnCtx.Deadline()
				return nil
			},
		})
		if !errors.Is(err, softFailure) {
			t.Fatalf("drainWakeupLifecycle(tightCtx) = %v, want wrapped %v", err, softFailure)
		}
		if forceCalls != 1 || turnCalls != 1 {
			t.Fatalf("expected 1 force-cancel and 1 stopTurns call, got force=%d turns=%d", forceCalls, turnCalls)
		}
		for name, dl := range map[string]time.Time{"softCtx": softDL, "forceCtx": forceDL, "turnsCtx": turnsDL} {
			if dl.IsZero() || dl.After(callerDeadline) {
				t.Fatalf("%s deadline %v exceeds caller deadline %v", name, dl, callerDeadline)
			}
		}
	})

	t.Run("canceled_with_future_deadline_detaches_cancel_and_preserves_min_deadline", func(t *testing.T) {
		t.Parallel()

		dlCtx, cancel := context.WithTimeout(t.Context(), 220*time.Millisecond)
		callerDeadline, _ := dlCtx.Deadline()
		cancel()

		var softErr, turnsErr error
		var turnsDL time.Time

		err := drainWakeupLifecycle(dlCtx, wakeupDrainHooks{
			drainTimeout:   15 * time.Second,
			handoffTimeout: 5 * time.Second,
			stopClient: func(stopCtx context.Context) error {
				softErr = stopCtx.Err()
				return nil
			},
			stopAndCancel: func(context.Context) error { return nil },
			stopTurns: func(turnCtx context.Context) error {
				turnsErr = turnCtx.Err()
				turnsDL, _ = turnCtx.Deadline()
				return nil
			},
		})
		if err != nil {
			t.Fatalf("drainWakeupLifecycle(canceled+deadline) = %v, want nil", err)
		}
		if softErr != nil || turnsErr != nil {
			t.Fatalf("expected cancel to be detached, got softErr=%v turnsErr=%v", softErr, turnsErr)
		}
		if turnsDL.IsZero() || turnsDL.After(callerDeadline) {
			t.Fatalf("turns deadline %v exceeds caller deadline %v", turnsDL, callerDeadline)
		}
	})

	t.Run("soft_stop_exhausting_total_budget_still_hard_cancels_client_and_turns", func(t *testing.T) {
		t.Parallel()

		tightCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()

		var forceCalls, turnCalls int
		var forceErr, turnsErr error

		err := drainWakeupLifecycle(tightCtx, wakeupDrainHooks{
			drainTimeout:   15 * time.Second,
			handoffTimeout: 5 * time.Second,
			stopClient: func(context.Context) error {
				<-tightCtx.Done()
				return context.DeadlineExceeded
			},
			stopAndCancel: func(forceCtx context.Context) error {
				forceCalls++
				forceErr = forceCtx.Err()
				return forceCtx.Err()
			},
			stopTurns: func(turnCtx context.Context) error {
				turnCalls++
				turnsErr = turnCtx.Err()
				return turnCtx.Err()
			},
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("drainWakeupLifecycle(exhausted soft stop) = %v, want context.DeadlineExceeded", err)
		}
		if forceCalls != 1 || turnCalls != 1 {
			t.Fatalf("expected hard cancel of both client and turns after budget exhaustion, got force=%d turns=%d", forceCalls, turnCalls)
		}
		if !errors.Is(forceErr, context.DeadlineExceeded) || !errors.Is(turnsErr, context.DeadlineExceeded) {
			t.Fatalf("expected already-expired DeadlineExceeded contexts after budget exhaustion, got force=%v turns=%v", forceErr, turnsErr)
		}
	})
}

func TestDrainWakeupLifecycleThreePhaseDeterministic(t *testing.T) {
	t.Parallel()

	t.Run("idle_soft_drain_returns_immediately_and_records_drained", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(t.Context()) }()
			rec := metrics.New(mp, nil)
			defer func() { _ = rec.Close() }()

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

			var order []string
			var stopCalls int
			var softBudgetGot time.Duration
			start := time.Now()
			err := drainWakeupLifecycle(t.Context(), wakeupDrainHooks{
				drainTimeout:   15 * time.Second,
				handoffTimeout: 5 * time.Second,
				beginDrain: func(ctx context.Context) {
					order = append(order, "begin_drain")
					if dl, ok := ctx.Deadline(); !ok || dl.Sub(start) != 15*time.Second {
						t.Fatalf("beginDrain deadline = %v, want full 15s budget", dl)
					}
				},
				activeTurns:   func() int { return 0 },
				stopClient:    func(context.Context) error { order = append(order, "stop_river"); return nil },
				stopAndCancel: func(context.Context) error { return nil },
				drainTurns: func(softCtx context.Context) error {
					order = append(order, "drain_turns")
					dl, _ := softCtx.Deadline()
					softBudgetGot = time.Until(dl)
					return nil
				},
				stopTurns: func(context.Context) error { stopCalls++; return nil },
				logger:    logger,
				metrics:   rec,
			})
			if err != nil {
				t.Fatalf("drainWakeupLifecycle(idle) = %v, want nil", err)
			}
			if time.Since(start) != 0 {
				t.Fatalf("idle drain elapsed = %v, want 0ms", time.Since(start))
			}
			if strings.Join(order, ",") != "begin_drain,stop_river,drain_turns" {
				t.Fatalf("phase order = %v, want [begin_drain stop_river drain_turns]", order)
			}
			if stopCalls != 0 {
				t.Fatalf("stopTurns calls = %d, want 0", stopCalls)
			}
			if softBudgetGot != 10*time.Second {
				t.Fatalf("soft drain budget = %v, want 10s", softBudgetGot)
			}

			assertDrainMetricOutcome(t, reader, metrics.DrainOutcomeDrained)
			logs := decodeDrainLogs(t, logBuf.String())
			assertDrainLogEntries(t, logs, "drained", 0, 0, 10000)
		})
	})

	t.Run("soft_drain_completes_in_flight_turns_without_hard_stop", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(t.Context()) }()
			rec := metrics.New(mp, nil)
			defer func() { _ = rec.Close() }()

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

			var active atomic.Int32
			active.Store(2)
			var stopCalls int
			start := time.Now()
			err := drainWakeupLifecycle(t.Context(), wakeupDrainHooks{
				drainTimeout:   15 * time.Second,
				handoffTimeout: 5 * time.Second,
				activeTurns:    func() int { return int(active.Load()) },
				stopClient:     func(context.Context) error { return nil },
				stopAndCancel:  func(context.Context) error { return nil },
				drainTurns: func(softCtx context.Context) error {
					select {
					case <-time.After(4 * time.Second):
						active.Store(0)
						return nil
					case <-softCtx.Done():
						return softCtx.Err()
					}
				},
				stopTurns: func(context.Context) error { stopCalls++; return nil },
				logger:    logger,
				metrics:   rec,
			})
			if err != nil {
				t.Fatalf("drainWakeupLifecycle(soft complete) = %v, want nil", err)
			}
			if elapsed := time.Since(start); elapsed != 4*time.Second {
				t.Fatalf("elapsed = %v, want 4s", elapsed)
			}
			if stopCalls != 0 {
				t.Fatalf("stopTurns calls = %d, want 0", stopCalls)
			}

			assertDrainMetricOutcome(t, reader, metrics.DrainOutcomeDrained)
			logs := decodeDrainLogs(t, logBuf.String())
			assertDrainLogEntries(t, logs, "drained", 2, 0, 10000)
		})
	})

	t.Run("soft_drain_timeout_falls_back_to_hard_handoff_and_exits_cleanly", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(t.Context()) }()
			rec := metrics.New(mp, nil)
			defer func() { _ = rec.Close() }()

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

			var active atomic.Int32
			active.Store(2)
			var hardBudget time.Duration
			start := time.Now()
			err := drainWakeupLifecycle(t.Context(), wakeupDrainHooks{
				drainTimeout:   8 * time.Second,
				handoffTimeout: 5 * time.Second,
				activeTurns:    func() int { return int(active.Load()) },
				handedOff:      func() bool { return true },
				stopClient:     func(context.Context) error { return nil },
				stopAndCancel:  func(context.Context) error { return nil },
				drainTurns: func(softCtx context.Context) error {
					// One turn finishes during soft drain; one stays stuck until softCtx expires at 3s.
					time.Sleep(time.Second)
					active.Store(1)
					<-softCtx.Done()
					return softCtx.Err()
				},
				stopTurns: func(hardCtx context.Context) error {
					dl, _ := hardCtx.Deadline()
					hardBudget = time.Until(dl)
					time.Sleep(250 * time.Millisecond)
					active.Store(0)
					return nil
				},
				logger:  logger,
				metrics: rec,
			})
			if err != nil {
				t.Fatalf("drainWakeupLifecycle(handed off) = %v, want nil clean exit", err)
			}
			if hardBudget != 5*time.Second {
				t.Fatalf("hard handoff budget = %v, want 5s", hardBudget)
			}
			if elapsed := time.Since(start); elapsed != 3250*time.Millisecond {
				t.Fatalf("elapsed = %v, want 3.25s", elapsed)
			}

			assertDrainMetricOutcome(t, reader, metrics.DrainOutcomeHandedOff)
			logs := decodeDrainLogs(t, logBuf.String())
			assertDrainLogEntries(t, logs, "handed_off", 2, 1, 3000)
		})
	})

	t.Run("hard_handoff_timeout_records_timeout_and_returns_error", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(t.Context()) }()
			rec := metrics.New(mp, nil)
			defer func() { _ = rec.Close() }()

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

			err := drainWakeupLifecycle(t.Context(), wakeupDrainHooks{
				drainTimeout:   8 * time.Second,
				handoffTimeout: 5 * time.Second,
				activeTurns:    func() int { return 1 },
				stopClient:     func(context.Context) error { return nil },
				stopAndCancel:  func(context.Context) error { return nil },
				drainTurns: func(softCtx context.Context) error {
					<-softCtx.Done()
					return softCtx.Err()
				},
				stopTurns: func(hardCtx context.Context) error {
					<-hardCtx.Done()
					return hardCtx.Err()
				},
				logger:  logger,
				metrics: rec,
			})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("drainWakeupLifecycle(timeout) = %v, want context.DeadlineExceeded", err)
			}
			assertDrainMetricOutcome(t, reader, metrics.DrainOutcomeTimeout)
			logs := decodeDrainLogs(t, logBuf.String())
			assertDrainLogEntries(t, logs, "timeout", 1, 1, 3000)
		})
	})

	t.Run("equal_drain_and_handoff_timeout_skips_soft_drain", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(t.Context()) }()
			rec := metrics.New(mp, nil)
			defer func() { _ = rec.Close() }()

			var drainCalls, stopCalls int
			var hardBudget time.Duration
			err := drainWakeupLifecycle(t.Context(), wakeupDrainHooks{
				drainTimeout:   5 * time.Second,
				handoffTimeout: 5 * time.Second,
				activeTurns:    func() int { return 1 },
				handedOff:      func() bool { return true },
				stopClient:     func(context.Context) error { return nil },
				stopAndCancel:  func(context.Context) error { return nil },
				drainTurns:     func(context.Context) error { drainCalls++; return nil },
				stopTurns: func(hardCtx context.Context) error {
					stopCalls++
					dl, _ := hardCtx.Deadline()
					hardBudget = time.Until(dl)
					return nil
				},
				metrics: rec,
			})
			if err != nil {
				t.Fatalf("drainWakeupLifecycle(equal budget) = %v, want nil", err)
			}
			if drainCalls != 0 || stopCalls != 1 {
				t.Fatalf("expected 0 soft Drain calls and 1 hard Stop call, got drain=%d stop=%d", drainCalls, stopCalls)
			}
			if hardBudget != 5*time.Second {
				t.Fatalf("hardBudget = %v, want 5s", hardBudget)
			}
			assertDrainMetricOutcome(t, reader, metrics.DrainOutcomeHandedOff)
		})
	})

	t.Run("equal_drain_and_handoff_timeout_idle_records_drained", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(t.Context()) }()
			rec := metrics.New(mp, nil)
			defer func() { _ = rec.Close() }()

			var drainCalls, stopCalls int
			err := drainWakeupLifecycle(t.Context(), wakeupDrainHooks{
				drainTimeout:   5 * time.Second,
				handoffTimeout: 5 * time.Second,
				activeTurns:    func() int { return 0 },
				stopClient:     func(context.Context) error { return nil },
				stopAndCancel:  func(context.Context) error { return nil },
				drainTurns:     func(context.Context) error { drainCalls++; return nil },
				stopTurns:      func(context.Context) error { stopCalls++; return nil },
				metrics:        rec,
			})
			if err != nil {
				t.Fatalf("drainWakeupLifecycle(equal budget idle) = %v, want nil", err)
			}
			if drainCalls != 0 || stopCalls != 1 {
				t.Fatalf("expected 0 soft Drain calls and 1 Stop call, got drain=%d stop=%d", drainCalls, stopCalls)
			}
			assertDrainMetricOutcome(t, reader, metrics.DrainOutcomeDrained)
		})
	})
}

func TestDrainWakeupLifecycleReportsFinalResult(t *testing.T) {
	t.Parallel()
	riverErr := errors.New("river stop failed")
	handoffErr := errors.New("handoff dispatch failed")
	for _, tc := range []struct {
		name      string
		river     error
		turns     error
		soft      bool
		active    int
		handedOff bool
		want      metrics.DrainOutcome
	}{
		{"river failed despite clean turns", riverErr, nil, true, 0, false, metrics.DrainOutcomeFailed},
		{"soft recovery failed", nil, handoffErr, true, 0, false, metrics.DrainOutcomeFailed},
		{"river and hard handoff failed", riverErr, handoffErr, false, 2, true, metrics.DrainOutcomeFailed},
		{"river deadline exceeded", context.DeadlineExceeded, nil, false, 1, true, metrics.DrainOutcomeTimeout},
		{"occupied slot without transfer", nil, nil, false, 1, false, metrics.DrainOutcomeDrained},
		{"transfer after slot released", nil, nil, false, 0, true, metrics.DrainOutcomeHandedOff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(t.Context()) }()
			rec := metrics.New(mp, nil)
			defer func() { _ = rec.Close() }()
			var logs bytes.Buffer
			h := wakeupDrainHooks{
				drainTimeout:   15 * time.Second,
				handoffTimeout: 5 * time.Second,
				stopClient:     func(context.Context) error { return tc.river },
				stopAndCancel:  func(context.Context) error { return nil },
				activeTurns:    func() int { return tc.active },
				handedOff:      func() bool { return tc.handedOff },
				stopTurns: func(context.Context) error {
					if tc.soft {
						t.Error("unexpected hard stop after completed soft wait")
					}
					return tc.turns
				},
				logger:  slog.New(slog.NewJSONHandler(&logs, nil)),
				metrics: rec,
			}
			if tc.soft {
				h.drainTurns = func(context.Context) error { return tc.turns }
			}
			err := drainWakeupLifecycle(t.Context(), h)
			if (err == nil) != (tc.river == nil && tc.turns == nil) ||
				(tc.river != nil && !errors.Is(err, tc.river)) || (tc.turns != nil && !errors.Is(err, tc.turns)) {
				t.Fatalf("drain = %v, want River %v and turns %v", err, tc.river, tc.turns)
			}
			assertDrainMetricOutcome(t, reader, tc.want)
			entry := decodeDrainLogs(t, logs.String())["agent_worker_drained"]
			if entry["outcome"] != string(tc.want) || (entry["level"] == "WARN") != (err != nil) {
				t.Fatalf("terminal log = %v, want outcome %q with error %v", entry, tc.want, err)
			}
		})
	}
}

func assertDrainMetricOutcome(t *testing.T, reader *sdkmetric.ManualReader, wantOutcome metrics.DrainOutcome) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		if sm.Scope.Name != metrics.MeterScope {
			continue
		}
		for _, m := range sm.Metrics {
			if m.Name != metrics.MetricWorkerDrainDuration {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("%s: expected histogram, got %T", m.Name, m.Data)
			}
			for _, dp := range hist.DataPoints {
				if v, exists := dp.Attributes.Value(attribute.Key("outcome")); exists && v.AsString() == string(wantOutcome) {
					if dp.Count != 1 {
						t.Fatalf("%s[outcome=%q] count = %d, want 1", m.Name, wantOutcome, dp.Count)
					}
					return
				}
			}
		}
	}
	t.Fatalf("missing %s observation for outcome=%q", metrics.MetricWorkerDrainDuration, wantOutcome)
}

func decodeDrainLogs(t *testing.T, raw string) map[string]map[string]any {
	t.Helper()
	out := make(map[string]map[string]any)
	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		if msg, ok := entry["msg"].(string); ok {
			out[msg] = entry
		}
	}
	return out
}

func logIntAttr(t *testing.T, entry map[string]any, key string) int {
	t.Helper()
	raw, ok := entry[key].(float64)
	if !ok {
		t.Fatalf("log entry missing numeric %q: %+v", key, entry)
	}
	return int(raw)
}

func assertDrainLogEntries(
	t *testing.T,
	logs map[string]map[string]any,
	wantOutcome string,
	wantStart int,
	wantRemaining int,
	wantSoftMS int,
) {
	t.Helper()
	draining, ok := logs["agent_worker_draining"]
	if !ok {
		t.Fatalf("missing agent_worker_draining log entry in %+v", logs)
	}
	if logIntAttr(t, draining, "active_turns") != wantStart ||
		logIntAttr(t, draining, "soft_drain_budget_ms") != wantSoftMS ||
		logIntAttr(t, draining, "handoff_budget_ms") != 5000 {
		t.Fatalf("unexpected agent_worker_draining attrs: %+v", draining)
	}
	drained, ok := logs["agent_worker_drained"]
	if !ok {
		t.Fatalf("missing agent_worker_drained log entry in %+v", logs)
	}
	if drained["outcome"] != wantOutcome ||
		logIntAttr(t, drained, "active_turns_at_start") != wantStart ||
		logIntAttr(t, drained, "remaining_turns_at_handoff") != wantRemaining {
		t.Fatalf("unexpected agent_worker_drained attrs: %+v", drained)
	}
	if _, hasDur := drained["duration_ms"].(float64); !hasDur {
		t.Fatalf("agent_worker_drained missing duration_ms: %+v", drained)
	}
}
