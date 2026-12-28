package agentsession

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

type (
	noopTenantTx          struct{}
	noopWakeupEnqueuer    struct{}
	blockingRecoveryStore struct {
		started        chan struct{}
		unblock        chan struct{}
		ctxCanceled    chan struct{}
		respectCtxDone bool
		cleanupDelay   time.Duration
		probeExited    atomic.Bool
	}
)

func TestModuleCloseSharesWakeupDrain(t *testing.T) {
	t.Parallel()
	t.Run("expired drain is not restarted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls int
			m := &Module{runner: &runner.Runner{}}
			m.wakeupDrain = kerneljobs.NewDrainStopWithTimeout(func(ctx context.Context) error {
				calls++
				<-ctx.Done()
				return ctx.Err()
			}, time.Second, nil)
			if err := m.wakeupDrain.Wait(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("drain: %v", err)
			}
			for range 2 {
				if err := m.Close(); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("lost drain result: %v", err)
				}
			}
			if calls != 1 || m.runner.Draining() {
				t.Fatalf("drain calls=%d, fallback stop=%t", calls, m.runner.Draining())
			}
		})
	})
	for _, name := range []string{"not started", "start failed"} {
		t.Run(name, func(t *testing.T) {
			m := &Module{runner: &runner.Runner{}}
			if name == "start failed" {
				if _, err := m.StartWakeupWorker(t.Context(), kerneljobs.DefaultWorkerConfig()); err == nil {
					t.Fatal("worker without a pool started")
				}
			}
			if err := m.Close(); err != nil || !m.runner.Draining() {
				t.Fatalf("fallback stop=%t, err=%v", m.runner.Draining(), err)
			}
		})
	}
}

func (*blockingRecoveryStore) ScanBucketDueRecoveryAfter(context.Context, uint8, time.Time, *store.RecoveryCursor, int) ([]store.RecoveryDueEntry, error) {
	return nil, nil
}

func (b *blockingRecoveryStore) ScanDueRecovery(ctx context.Context, _ time.Time, _ int) ([]store.RecoveryDueEntry, error) {
	defer b.probeExited.Store(true)
	select {
	case b.started <- struct{}{}:
	default:
	}
	if b.respectCtxDone {
		<-ctx.Done()
		if b.cleanupDelay > 0 {
			time.Sleep(b.cleanupDelay)
		}
		return nil, ctx.Err()
	}
	select {
	case <-b.unblock:
		return nil, nil
	case <-ctx.Done():
		if b.ctxCanceled != nil {
			select {
			case b.ctxCanceled <- struct{}{}:
			default:
			}
		}
		<-b.unblock
		return nil, ctx.Err()
	}
}

func (*blockingRecoveryStore) ClaimDueRecovery(context.Context, store.TurnKey, store.RecoveryClaimOptions) (store.RecoveryClaimResult, error) {
	return store.RecoveryClaimResult{}, nil
}

func (*blockingRecoveryStore) ApplyRecoveryClaim(context.Context, store.RecoveryClaim, store.RecoveryDecision) (store.RecoveryApplyResult, error) {
	return store.RecoveryApplyResult{}, nil
}

func (*blockingRecoveryStore) RemoveRecoveryMember(context.Context, uint8, string) error {
	return nil
}

func (noopTenantTx) WithinTenantTx(context.Context, uuid.UUID, *db.TxOptions, func(context.Context, db.Tx) error) error {
	return nil
}

func (noopTenantTx) WithinTenantRead(context.Context, uuid.UUID, func(context.Context, db.Reader) error) error {
	return nil
}

func (noopWakeupEnqueuer) Insert(context.Context, kerneljobs.JobArgs, *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, nil
}

func (noopWakeupEnqueuer) InsertTx(context.Context, db.WriteTx, kerneljobs.JobArgs, *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, nil
}

func (noopWakeupEnqueuer) InsertMany(context.Context, []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	return kerneljobs.BatchResult{}, nil
}

func (noopWakeupEnqueuer) InsertManyTx(context.Context, db.WriteTx, []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	return kerneljobs.BatchResult{}, nil
}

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
		if softRemaining <= 0 || softRemaining > drainTimeout/wakeupPhaseBudgetDivisor+75*time.Millisecond {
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

	t.Run("watchdog_drain_respects_tight_caller_deadline", func(t *testing.T) {
		t.Parallel()

		tightCtx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()
		callerDeadline, _ := tightCtx.Deadline()

		var stopDL time.Time
		var stopCalls int
		drainer := NewOrderedAgentDrainStop(func(stopCtx context.Context) error {
			stopCalls++
			stopDL, _ = stopCtx.Deadline()
			return nil
		}, func(ctx context.Context) error { return ctx.Err() }, 15*time.Second, nil)
		drainer.Start(tightCtx)
		if err := drainer.Wait(t.Context()); err != nil {
			t.Fatalf("ordered drain with tight deadline = %v, want nil", err)
		}
		if stopCalls != 1 || stopDL.IsZero() || stopDL.After(callerDeadline) {
			t.Fatalf("expected 1 stop call bounded by caller deadline %v, got calls=%d dl=%v", callerDeadline, stopCalls, stopDL)
		}
	})

	t.Run("watchdog_drain_expired_ctx_passes_expired_context", func(t *testing.T) {
		t.Parallel()

		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		var stopCalls int
		var stopCtxErr error
		drainer := NewOrderedAgentDrainStop(func(c context.Context) error {
			stopCalls++
			stopCtxErr = c.Err()
			return c.Err()
		}, func(ctx context.Context) error { return ctx.Err() }, 5*time.Second, nil)
		drainer.Start(expiredCtx)
		if err := drainer.Wait(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if stopCalls != 1 || !errors.Is(stopCtxErr, context.DeadlineExceeded) {
			t.Fatalf("expected 1 stop call with expired context, got calls=%d err=%v", stopCalls, stopCtxErr)
		}
	})
}

func TestWatchdogConfigValidationAndModuleDecoupling(t *testing.T) {
	t.Parallel()

	def := DefaultWatchdogConfig()
	if err := def.Validate(); err != nil {
		t.Fatalf("DefaultWatchdogConfig().Validate() = %v, want nil", err)
	}
	if public.DefaultWakeupRiverSchema != "agentcore_jobs" {
		t.Fatalf("unexpected wakeup schema %q", public.DefaultWakeupRiverSchema)
	}
	if def.BaseBackoff != 15*time.Second {
		t.Fatalf("default BaseBackoff = %v, want 15s", def.BaseBackoff)
	}

	if _, ok := reflect.TypeFor[WatchdogConfig]().FieldByName("WakeupRiverSchema"); ok {
		t.Fatal("WatchdogConfig must not permit a wakeup schema override")
	}

	badBackoff := def
	badBackoff.BaseBackoff = 10 * time.Second
	badBackoff.MaxBackoff = 5 * time.Second
	if err := badBackoff.Validate(); err == nil {
		t.Fatal("expected max_backoff < base_backoff to fail WatchdogConfig.Validate")
	}

	boundary := def
	boundary.WakeupMaxAttempts = maxWakeupAttempts
	boundary.MaxBackoff = store.SessionSafetyTTL/2 - boundary.Interval - boundary.ProbeTimeout
	boundary.ClaimTTL = boundary.ProbeTimeout + time.Millisecond
	if err := boundary.Validate(); err != nil {
		t.Fatalf("exact safety window and one extra claim millisecond must be valid: %v", err)
	}

	for name, mutate := range map[string]func(*WatchdogConfig){
		"zero_wakeup_attempts":           func(c *WatchdogConfig) { c.WakeupMaxAttempts = 0 },
		"too_many_wakeup_attempts":       func(c *WatchdogConfig) { c.WakeupMaxAttempts = maxWakeupAttempts + 1 },
		"max_backoff_exceeds_safety_ttl": func(c *WatchdogConfig) { c.MaxBackoff = 3 * time.Hour },
		"interval_exceeds_safety_ttl":    func(c *WatchdogConfig) { c.Interval = 2 * time.Hour },
		"base_backoff_exceeds_window":    func(c *WatchdogConfig) { c.BaseBackoff = 2 * time.Hour; c.MaxBackoff = 2 * time.Hour },
		"probe_timeout_exceeds_window":   func(c *WatchdogConfig) { c.ProbeTimeout = 2 * time.Hour },
		"claim_ttl_exceeds_window":       func(c *WatchdogConfig) { c.ClaimTTL = 3 * time.Hour },
		"zero_claim_ttl":                 func(c *WatchdogConfig) { c.ClaimTTL = 0 },
		"claim_expires_before_probe":     func(c *WatchdogConfig) { c.ClaimTTL = c.ProbeTimeout - time.Second },
		"claim_expires_with_probe":       func(c *WatchdogConfig) { c.ClaimTTL = c.ProbeTimeout },
		"claim_truncated_to_probe":       func(c *WatchdogConfig) { c.ClaimTTL = c.ProbeTimeout + time.Nanosecond },
		"combined_window_exceeds_1h":     func(c *WatchdogConfig) { c.MaxBackoff = boundary.MaxBackoff + time.Nanosecond },
		"duration_overflow":              func(c *WatchdogConfig) { c.MaxBackoff = time.Duration(1<<63 - 1) },
	} {
		t.Run("rejects_"+name, func(t *testing.T) {
			t.Parallel()
			cfg := def
			mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected %s to fail WatchdogConfig.Validate", name)
			}
			if _, err := NewWatchdog(cfg, nil, WatchdogDependencies{}); err == nil {
				t.Fatalf("NewWatchdog accepted %s", name)
			}
		})
	}

	// No caller may inject a public, mismatched or unverifiable queue.
	for f := range reflect.TypeFor[WatchdogDependencies]().Fields() {
		if f.Type.Implements(reflect.TypeFor[kerneljobs.Enqueuer]()) || f.Name == "WakeupEnqueuer" {
			t.Fatalf("WatchdogDependencies must not accept an external enqueuer: %s", f.Name)
		}
	}

	// Offline wiring succeeds without LLM keys, wire clients, or live pools,
	// and Start fails closed when live dependencies are omitted.
	offlineMod, err := NewWatchdog(DefaultWatchdogConfig(), nil, WatchdogDependencies{})
	if err != nil {
		t.Fatalf("NewWatchdog offline: %v", err)
	}
	if offlineMod.Configured() {
		t.Fatal("expected offline WatchdogModule.Configured() = false")
	}
	if offlineMod.Ready() {
		t.Fatal("offline watchdog must not be ready")
	}
	if _, startErr := offlineMod.Start(t.Context(), time.Second); startErr == nil {
		t.Fatal("expected offline WatchdogModule.Start to fail when dependencies are absent")
	}
	if closeErr := offlineMod.Close(); closeErr != nil {
		t.Fatalf("offline WatchdogModule.Close: %v", closeErr)
	}

	// Structural proof: agentsession.Module must have zero Watchdog fields.
	modType := reflect.TypeFor[Module]()
	for f := range modType.Fields() {
		if strings.Contains(strings.ToLower(f.Name), "watchdog") || strings.Contains(strings.ToLower(f.Type.String()), "watchdog") {
			t.Fatalf("agentsession.Module must not embed Watchdog, found field %s (%s)", f.Name, f.Type)
		}
	}

	// Worker module only exposes runner/River worker plumbing, never Watchdog.
	workerMod := New(DefaultConfig(), Dependencies{
		Worker:         true,
		TenantTx:       noopTenantTx{},
		WakeupEnqueuer: noopWakeupEnqueuer{},
	})
	t.Cleanup(func() { _ = workerMod.Close() })
	if workerMod.Operator() != nil {
		t.Fatal("expected worker module to have nil Operator")
	}
	goroutinesBefore := runtime.NumGoroutine()
	if err := workerMod.Close(); err != nil {
		t.Fatalf("workerMod.Close: %v", err)
	}
	if runtime.NumGoroutine() > goroutinesBefore+2 {
		t.Fatalf("unexpected goroutine growth after worker module close: before=%d after=%d", goroutinesBefore, runtime.NumGoroutine())
	}
}

func newTestWatchdogModule(blk *blockingRecoveryStore) *WatchdogModule {
	wd := watchdog.New(
		blk,
		func(context.Context, store.RecoveryClaim) (watchdog.RecoverySnapshot, error) {
			return watchdog.RecoverySnapshot{}, nil
		},
		func(context.Context, domain.WakeupRequest) error { return nil },
		watchdog.Config{Interval: time.Minute},
	)
	return &WatchdogModule{watchdog: wd}
}

func TestWatchdogModuleReadinessFollowsDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blk := &blockingRecoveryStore{started: make(chan struct{}, 1), unblock: make(chan struct{})}
		mod := newTestWatchdogModule(blk)
		if !mod.Configured() || mod.Ready() {
			t.Fatal("configured watchdog must wait for the first successful sweep")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if err := mod.StartRunner(ctx); err != nil {
			t.Fatal(err)
		}
		<-blk.started
		if mod.Ready() {
			t.Fatal("blocked first sweep reported ready")
		}
		close(blk.unblock)
		synctest.Wait()
		if !mod.Ready() {
			t.Fatal("successful discovery did not make the loop ready")
		}
		if err := mod.StartRunner(ctx); err == nil {
			t.Fatal("duplicate start succeeded")
		}
		cancel()
		synctest.Wait()
		if !mod.Ready() {
			t.Fatal("signal cancellation bypassed the ordered drain")
		}
		if err := mod.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if mod.Ready() {
			t.Fatal("stopped watchdog reported ready")
		}
	})
}

func TestWatchdogModuleCloseDoesNotExtendBudgetAfterStop(t *testing.T) {
	blk := &blockingRecoveryStore{started: make(chan struct{}, 1), unblock: make(chan struct{})}
	mod := newTestWatchdogModule(blk)
	t.Cleanup(func() {
		close(blk.unblock)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Second)
		defer cancel()
		if err := mod.Stop(ctx); err != nil {
			t.Fatalf("Stop after release: %v", err)
		}
	})
	drainer, err := mod.Start(t.Context(), 40*time.Millisecond)
	if err != nil {
		t.Fatalf("WatchdogModule.Start: %v", err)
	}
	select {
	case <-blk.started:
	case <-time.After(time.Second):
		t.Fatal("blocked sweep did not start within 1s")
	}

	// Explicit drain hits the short 40ms drainTimeout cleanly.
	stopStart := time.Now()
	if stopErr := drainer.Wait(t.Context()); !errors.Is(stopErr, context.DeadlineExceeded) {
		t.Fatalf("drainer.Wait = %v, want DeadlineExceeded", stopErr)
	}
	if elapsed := time.Since(stopStart); elapsed > 500*time.Millisecond {
		t.Fatalf("short drain took %v, want ~40ms", elapsed)
	}
	// An earlier timeout must not make later Stop calls report a false success.
	retryCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := mod.Stop(retryCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Stop while sweep is blocked = %v, want DeadlineExceeded", err)
	}

	// Deferred Close after explicit Stop must return immediately without a fresh 5s wait.
	closeStart := time.Now()
	if closeErr := mod.Close(); closeErr != nil {
		t.Fatalf("mod.Close after explicit Stop = %v, want nil", closeErr)
	}
	if closeElapsed := time.Since(closeStart); closeElapsed > 100*time.Millisecond {
		t.Fatalf("mod.Close blocked for %v after explicit Stop; expected immediate no-op", closeElapsed)
	}

	// Close() before Start() must transition to stopped and reject any subsequent Start() without spawning goroutines.
	modClosedFirst := newTestWatchdogModule(blk)
	beforeG := runtime.NumGoroutine()
	if err := modClosedFirst.Close(); err != nil {
		t.Fatalf("modClosedFirst.Close: %v", err)
	}
	if _, err := modClosedFirst.Start(t.Context(), time.Second); !errors.Is(err, ErrWatchdogStopped) {
		t.Fatalf("Start after Close = %v, want ErrWatchdogStopped", err)
	}
	if err := modClosedFirst.StartRunner(t.Context()); !errors.Is(err, ErrWatchdogStopped) {
		t.Fatalf("StartRunner after Close = %v, want ErrWatchdogStopped", err)
	}
	runtime.Gosched()
	if afterG := runtime.NumGoroutine(); afterG > beforeG+2 {
		t.Fatalf("unexpected goroutine growth after Close -> Start rejection: before=%d after=%d", beforeG, afterG)
	}
}

func TestWorkerSourceFilesNeverImportOrInvokeWatchdog(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	for _, filename := range []string{"config.go", "module.go", "wakeup_config.go", "wakeups.go"} {
		file, err := parser.ParseFile(fset, filepath.Clean(filename), nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", filename, err)
		}
		for _, imp := range file.Imports {
			pathVal, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				t.Fatalf("unquote import in %s: %v", filename, unqErr)
			}
			if strings.Contains(pathVal, "/watchdog") {
				t.Fatalf("%s must not import watchdog package %q", filename, pathVal)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && strings.Contains(strings.ToLower(id.Name), "watchdog") {
				pos := fset.Position(id.Pos())
				t.Fatalf("%s:%d must not reference watchdog identifier %q", filename, pos.Line, id.Name)
			}
			return true
		})
	}
}

func TestNewOrderedAgentDrainStopWithRealWatchdogLifecycle(t *testing.T) {
	t.Run("responsive_probe_exits_completely_before_agent_stop", func(t *testing.T) {
		blk := &blockingRecoveryStore{
			started:        make(chan struct{}, 1),
			unblock:        make(chan struct{}),
			respectCtxDone: true,
			cleanupDelay:   15 * time.Millisecond,
		}
		mod := newTestWatchdogModule(blk)

		beforeG := runtime.NumGoroutine()
		if err := mod.StartRunner(t.Context()); err != nil {
			t.Fatalf("WatchdogModule.StartRunner: %v", err)
		}
		select {
		case <-blk.started:
		case <-time.After(time.Second):
			t.Fatal("real Watchdog sweep did not start")
		}

		var agentStarted atomic.Bool
		var probeExitedBeforeAgent atomic.Bool
		var loopDoneBeforeAgent atomic.Bool
		agentStop := func(stopCtx context.Context) error {
			agentStarted.Store(true)
			probeExitedBeforeAgent.Store(blk.probeExited.Load())
			select {
			case <-mod.Done():
				loopDoneBeforeAgent.Store(true)
			default:
			}
			return stopCtx.Err()
		}

		sigCtx, cancelSig := context.WithCancel(t.Context())
		cancelSig()
		ordered := NewOrderedAgentDrainStop(mod.Stop, agentStop, 250*time.Millisecond, nil)
		if drainErr := ordered.Wait(sigCtx); drainErr != nil {
			t.Fatalf("ordered.Wait(responsive probe) = %v, want nil", drainErr)
		}
		if !agentStarted.Load() || !probeExitedBeforeAgent.Load() || !loopDoneBeforeAgent.Load() {
			t.Fatalf("expected Watchdog sweep goroutine to exit before agentStop: agentStarted=%t probeExited=%t loopDone=%t",
				agentStarted.Load(), probeExitedBeforeAgent.Load(), loopDoneBeforeAgent.Load())
		}
		select {
		case <-mod.Done():
		default:
			t.Fatal("WatchdogModule.Done() must be closed once responsive ordered drain returns")
		}
		assertNoWatchdogGoroutineLeak(t, beforeG)
	})

	t.Run("unresponsive_probe_exhausts_budget_cancels_watchdog_triggers_agent_stop_and_reports_timeout", func(t *testing.T) {
		blk := &blockingRecoveryStore{
			started:     make(chan struct{}, 1),
			unblock:     make(chan struct{}),
			ctxCanceled: make(chan struct{}, 1),
		}
		mod := newTestWatchdogModule(blk)

		beforeG := runtime.NumGoroutine()
		if err := mod.StartRunner(t.Context()); err != nil {
			t.Fatalf("WatchdogModule.StartRunner: %v", err)
		}
		select {
		case <-blk.started:
		case <-time.After(time.Second):
			t.Fatal("real Watchdog sweep did not start")
		}

		var agentTriggered atomic.Bool
		var agentSawExpired atomic.Bool
		agentStop := func(stopCtx context.Context) error {
			agentTriggered.Store(true)
			agentSawExpired.Store(errors.Is(stopCtx.Err(), context.DeadlineExceeded))
			return nil
		}

		sigCtx, cancelSig := context.WithCancel(t.Context())
		cancelSig()
		ordered := NewOrderedAgentDrainStop(mod.Stop, agentStop, 40*time.Millisecond, nil)
		drainErr := ordered.Wait(sigCtx)
		if !errors.Is(drainErr, context.DeadlineExceeded) {
			t.Fatalf("ordered.Wait(unresponsive probe) = %v, want DeadlineExceeded", drainErr)
		}
		select {
		case <-blk.ctxCanceled:
		case <-time.After(time.Second):
			t.Fatal("expected Watchdog loop context to be canceled when budget expired")
		}
		if !agentTriggered.Load() || !agentSawExpired.Load() {
			t.Fatalf("expected agentStop fallback after budget exhaustion: triggered=%t sawExpired=%t",
				agentTriggered.Load(), agentSawExpired.Load())
		}
		select {
		case <-mod.Done():
			t.Fatal("WatchdogModule.Done() should remain open while probe is still blocked")
		default:
		}

		// Release the stuck probe, explicitly synchronize on WatchdogModule.Done(), and verify
		// zero residual Watchdog/drain goroutines with exact goroutine count parity.
		close(blk.unblock)
		select {
		case <-mod.Done():
		case <-time.After(time.Second):
			t.Fatal("WatchdogModule.Done() did not close after unblocking stuck probe")
		}
		if !blk.probeExited.Load() {
			t.Fatal("unblocked probe goroutine did not exit before Done() closed")
		}
		assertNoWatchdogGoroutineLeak(t, beforeG)
	})
}

func assertNoWatchdogGoroutineLeak(t *testing.T, beforeG int) {
	t.Helper()
	markers := []string{
		"service/harness/watchdog.(*Watchdog).",
		".(*WatchdogModule).Stop(",
		".NewOrderedAgentDrainStop.func",
		"(*DrainStop).Start.func",
	}
	deadline := time.Now().Add(time.Second)
	for {
		stacks := allGoroutineStacks()
		leakedMarker := ""
		for _, marker := range markers {
			if strings.Contains(stacks, marker) {
				leakedMarker = marker
				break
			}
		}
		curG := runtime.NumGoroutine()
		if leakedMarker == "" && curG <= beforeG {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("goroutine leak detected: count=%d before=%d leakedMarker=%q\nstacks:\n%s",
				curG, beforeG, leakedMarker, stacks)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func allGoroutineStacks() string {
	buf := make([]byte, 64*1024)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, len(buf)*2)
	}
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

func TestDrainWakeupShutdown(t *testing.T) {
	t.Parallel()

	t.Run("already_deadline_exceeded_hard_cancels_and_skips_relay", func(t *testing.T) {
		t.Parallel()

		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		var stopCalls, cancelCalls, turnCalls, loopCalls, relayCalls int
		var cancelErr, turnErr, loopErr error
		err := drainWakeupLifecycle(expiredCtx, wakeupDrainHooks{
			drainTimeout:  15 * time.Second,
			stopClient:    func(context.Context) error { stopCalls++; return nil },
			stopAndCancel: func(c context.Context) error { cancelCalls++; cancelErr = c.Err(); return c.Err() },
			stopTurns:     func(c context.Context) error { turnCalls++; turnErr = c.Err(); return c.Err() },
			stopLoops:     func(c context.Context) error { loopCalls++; loopErr = c.Err(); return c.Err() },
			flushRelay:    func(context.Context) error { relayCalls++; return nil },
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want context.DeadlineExceeded", err)
		}
		if stopCalls != 0 || cancelCalls != 1 || turnCalls != 1 || loopCalls != 1 || relayCalls != 0 {
			t.Fatalf("calls stop=%d cancel=%d turns=%d loops=%d relay=%d", stopCalls, cancelCalls, turnCalls, loopCalls, relayCalls)
		}
		if !errors.Is(cancelErr, context.DeadlineExceeded) || !errors.Is(turnErr, context.DeadlineExceeded) || !errors.Is(loopErr, context.DeadlineExceeded) {
			t.Fatalf("expected expired DeadlineExceeded contexts, got cancel=%v turns=%v loops=%v", cancelErr, turnErr, loopErr)
		}
	})

	t.Run("canceled_without_deadline_detaches_and_bounds_by_drain_timeout", func(t *testing.T) {
		t.Parallel()

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		const drainTimeout = 300 * time.Millisecond
		start := time.Now()
		var softRem, turnsRem time.Duration
		var cancelCalls int

		err := drainWakeupLifecycle(canceledCtx, wakeupDrainHooks{
			drainTimeout: drainTimeout,
			stopClient: func(c context.Context) error {
				if c.Err() != nil {
					t.Fatalf("softCtx canceled: %v", c.Err())
				}
				dl, ok := c.Deadline()
				if !ok {
					t.Fatal("softCtx missing deadline")
				}
				softRem = dl.Sub(start)
				return nil
			},
			stopAndCancel: func(context.Context) error { cancelCalls++; return nil },
			stopTurns: func(c context.Context) error {
				if c.Err() != nil {
					t.Fatalf("turnsCtx canceled: %v", c.Err())
				}
				dl, ok := c.Deadline()
				if !ok {
					t.Fatal("turnsCtx missing deadline")
				}
				turnsRem = dl.Sub(start)
				return nil
			},
		})
		if err != nil || cancelCalls != 0 {
			t.Fatalf("err=%v cancelCalls=%d, want nil/0", err, cancelCalls)
		}
		if softRem <= 0 || softRem > drainTimeout/wakeupPhaseBudgetDivisor+75*time.Millisecond {
			t.Fatalf("softCtx deadline offset = %v, want bounded slice of %v", softRem, drainTimeout)
		}
		if turnsRem <= 0 || turnsRem > drainTimeout+75*time.Millisecond {
			t.Fatalf("turnsCtx deadline offset = %v, want <= %v", turnsRem, drainTimeout)
		}
	})

	t.Run("wide_caller_deadline_tightened_to_drain_timeout", func(t *testing.T) {
		t.Parallel()

		wideCtx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		const drainTimeout = 250 * time.Millisecond
		start := time.Now()
		var turnsRem time.Duration

		err := drainWakeupLifecycle(wideCtx, wakeupDrainHooks{
			drainTimeout: drainTimeout,
			stopClient:   func(context.Context) error { return nil },
			stopTurns: func(c context.Context) error {
				dl, _ := c.Deadline()
				turnsRem = dl.Sub(start)
				return nil
			},
		})
		if err != nil || turnsRem <= 0 || turnsRem > drainTimeout+75*time.Millisecond {
			t.Fatalf("err=%v turnsRem=%v, want nil and <= %v", err, turnsRem, drainTimeout)
		}
	})

	t.Run("tight_canceled_future_deadline_bounds_soft_force_and_turns", func(t *testing.T) {
		t.Parallel()

		tightCtx, cancel := context.WithTimeout(t.Context(), 180*time.Millisecond)
		callerDL, _ := tightCtx.Deadline()
		cancel()

		softFail := errors.New("soft stop timed out")
		var softDL, forceDL, turnsDL time.Time
		var forceCalls, turnCalls int

		err := drainWakeupLifecycle(tightCtx, wakeupDrainHooks{
			drainTimeout: 15 * time.Second,
			stopClient: func(c context.Context) error {
				if c.Err() != nil {
					t.Fatalf("softCtx must detach cancel: %v", c.Err())
				}
				softDL, _ = c.Deadline()
				return softFail
			},
			stopAndCancel: func(c context.Context) error { forceCalls++; forceDL, _ = c.Deadline(); return nil },
			stopTurns: func(c context.Context) error {
				if c.Err() != nil {
					t.Fatalf("turnsCtx must detach cancel: %v", c.Err())
				}
				turnCalls++
				turnsDL, _ = c.Deadline()
				return nil
			},
		})
		if !errors.Is(err, softFail) || forceCalls != 1 || turnCalls != 1 {
			t.Fatalf("err=%v force=%d turns=%d", err, forceCalls, turnCalls)
		}
		for name, dl := range map[string]time.Time{"softCtx": softDL, "forceCtx": forceDL, "turnsCtx": turnsDL} {
			if dl.IsZero() || dl.After(callerDL) {
				t.Fatalf("%s deadline %v exceeds caller deadline %v", name, dl, callerDL)
			}
		}
	})

	t.Run("exhausted_soft_stop_hard_cancels_client_turns_and_loops", func(t *testing.T) {
		t.Parallel()

		tightCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()

		var forceCalls, turnCalls, loopCalls int
		var forceErr, turnsErr, loopsErr error
		err := drainWakeupLifecycle(tightCtx, wakeupDrainHooks{
			drainTimeout:  15 * time.Second,
			stopClient:    func(context.Context) error { <-tightCtx.Done(); return context.DeadlineExceeded },
			stopAndCancel: func(c context.Context) error { forceCalls++; forceErr = c.Err(); return c.Err() },
			stopTurns:     func(c context.Context) error { turnCalls++; turnsErr = c.Err(); return c.Err() },
			stopLoops:     func(c context.Context) error { loopCalls++; loopsErr = c.Err(); return c.Err() },
		})
		if !errors.Is(err, context.DeadlineExceeded) || forceCalls != 1 || turnCalls != 1 || loopCalls != 1 {
			t.Fatalf("err=%v force=%d turns=%d loops=%d", err, forceCalls, turnCalls, loopCalls)
		}
		if !errors.Is(forceErr, context.DeadlineExceeded) || !errors.Is(turnsErr, context.DeadlineExceeded) || !errors.Is(loopsErr, context.DeadlineExceeded) {
			t.Fatalf("expected expired DeadlineExceeded contexts, got force=%v turns=%v loops=%v", forceErr, turnsErr, loopsErr)
		}
	})

	t.Run("shutdown_order_stop_river_turns_loops_flush_relay", func(t *testing.T) {
		t.Parallel()

		var order []string
		step := func(name string) func(context.Context) error {
			return func(c context.Context) error {
				if c.Err() != nil {
					t.Fatalf("%s ctx already canceled: %v", name, c.Err())
				}
				order = append(order, name)
				return nil
			}
		}
		err := drainWakeupLifecycle(t.Context(), wakeupDrainHooks{
			drainTimeout:  2 * time.Second,
			stopClient:    step("stop_client"),
			stopAndCancel: step("force_client"),
			stopTurns:     step("stop_turns"),
			stopLoops:     step("stop_loops"),
			flushRelay:    step("flush_relay"),
		})
		want := []string{"stop_client", "stop_turns", "stop_loops", "flush_relay"}
		if err != nil || !slices.Equal(order, want) {
			t.Fatalf("err=%v order=%v want=%v", err, order, want)
		}
	})

	t.Run("slow_turns_or_loops_reserve_final_relay_budget_within_hard_deadline", func(t *testing.T) {
		t.Parallel()

		for _, slowPhase := range []string{"turns", "loops"} {
			t.Run(slowPhase, func(t *testing.T) {
				t.Parallel()

				const totalBudget = 240 * time.Millisecond
				start := time.Now()
				var loopsCalled, relayCalled bool
				var loopsErr error
				var relayRem time.Duration

				err := drainWakeupLifecycle(t.Context(), wakeupDrainHooks{
					drainTimeout: totalBudget,
					stopClient:   func(context.Context) error { return nil },
					stopTurns: func(c context.Context) error {
						if slowPhase == "turns" {
							<-c.Done()
							return c.Err()
						}
						return nil
					},
					stopLoops: func(c context.Context) error {
						loopsCalled = true
						loopsErr = c.Err()
						if slowPhase == "loops" {
							<-c.Done()
						}
						return c.Err()
					},
					flushRelay: func(c context.Context) error {
						relayCalled = true
						dl, _ := c.Deadline()
						relayRem = time.Until(dl)
						return nil
					},
				})
				if !errors.Is(err, context.DeadlineExceeded) || !loopsCalled || !relayCalled || relayRem <= 0 {
					t.Fatalf("err=%v loops=%t relay=%t rem=%v", err, loopsCalled, relayCalled, relayRem)
				}
				if slowPhase == "turns" && !errors.Is(loopsErr, context.DeadlineExceeded) {
					t.Fatalf("expected expired ctx for stopLoops after slow turns, got %v", loopsErr)
				}
				if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
					t.Fatalf("exceeded hard %v budget (elapsed %v)", totalBudget, elapsed)
				}
			})
		}
	})

	t.Run("stop_loops_and_flush_relay_are_reentrant", func(t *testing.T) {
		t.Parallel()

		var loopCalls, relayCalls int
		steps := wakeupDrainHooks{
			drainTimeout: time.Second,
			stopClient:   func(context.Context) error { return nil },
			stopTurns:    func(context.Context) error { return nil },
			stopLoops:    func(context.Context) error { loopCalls++; return nil },
			flushRelay:   func(context.Context) error { relayCalls++; return nil },
		}
		for range 2 {
			if err := drainWakeupLifecycle(t.Context(), steps); err != nil {
				t.Fatalf("reentrant drainWakeupLifecycle failed: %v", err)
			}
		}
		if loopCalls != 2 || relayCalls != 2 {
			t.Fatalf("loopCalls=%d relayCalls=%d, want 2/2", loopCalls, relayCalls)
		}

		for _, mod := range []*Module{nil, {}} {
			for range 2 {
				if err := mod.stopBackgroundLoops(t.Context()); err != nil {
					t.Fatalf("stopBackgroundLoops: %v", err)
				}
				if err := mod.drainCompletionIntentsFinal(t.Context()); err != nil {
					t.Fatalf("drainCompletionIntentsFinal: %v", err)
				}
			}
		}
	})
}
