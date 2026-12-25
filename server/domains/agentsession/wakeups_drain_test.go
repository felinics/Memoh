package agentsession

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDrainWakeupLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("already_deadline_exceeded_triggers_nonblocking_hard_cancel", func(t *testing.T) {
		t.Parallel()

		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		var stopCalls, cancelCalls, turnCalls int
		var cancelCtxErr, turnCtxErr error
		err := drainWakeupLifecycle(
			expiredCtx,
			15*time.Second,
			func(context.Context) error { stopCalls++; return nil },
			func(forceCtx context.Context) error {
				cancelCalls++
				cancelCtxErr = forceCtx.Err()
				return forceCtx.Err()
			},
			func(turnCtx context.Context) error {
				turnCalls++
				turnCtxErr = turnCtx.Err()
				return turnCtx.Err()
			},
		)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("drainWakeupLifecycle(expiredCtx) = %v, want context.DeadlineExceeded", err)
		}
		if stopCalls != 0 || cancelCalls != 1 || turnCalls != 1 {
			t.Fatalf("expected non-blocking hard cancel of client and turns without soft Stop, got stop=%d cancel=%d turns=%d", stopCalls, cancelCalls, turnCalls)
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

		err := drainWakeupLifecycle(
			canceledCtx,
			drainTimeout,
			func(stopCtx context.Context) error {
				softErr = stopCtx.Err()
				dl, ok := stopCtx.Deadline()
				if !ok {
					t.Fatal("softCtx missing deadline")
				}
				softRemaining = dl.Sub(start)
				return nil
			},
			func(context.Context) error { cancelCalls++; return nil },
			func(turnCtx context.Context) error {
				turnsErr = turnCtx.Err()
				dl, ok := turnCtx.Deadline()
				if !ok {
					t.Fatal("totalCtx passed to stopTurns missing deadline")
				}
				turnsRemaining = dl.Sub(start)
				return nil
			},
		)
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

		err := drainWakeupLifecycle(
			wideCtx,
			drainTimeout,
			func(context.Context) error { return nil },
			func(context.Context) error { return nil },
			func(turnCtx context.Context) error {
				dl, ok := turnCtx.Deadline()
				if !ok {
					t.Fatal("totalCtx passed to stopTurns missing deadline")
				}
				turnsRemaining = dl.Sub(start)
				return nil
			},
		)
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

		err := drainWakeupLifecycle(
			tightCtx,
			15*time.Second,
			func(stopCtx context.Context) error {
				softDL, _ = stopCtx.Deadline()
				return softFailure
			},
			func(forceCtx context.Context) error {
				forceCalls++
				forceDL, _ = forceCtx.Deadline()
				return nil
			},
			func(turnCtx context.Context) error {
				turnCalls++
				turnsDL, _ = turnCtx.Deadline()
				return nil
			},
		)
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

		err := drainWakeupLifecycle(
			dlCtx,
			15*time.Second,
			func(stopCtx context.Context) error {
				softErr = stopCtx.Err()
				return nil
			},
			func(context.Context) error { return nil },
			func(turnCtx context.Context) error {
				turnsErr = turnCtx.Err()
				turnsDL, _ = turnCtx.Deadline()
				return nil
			},
		)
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

		err := drainWakeupLifecycle(
			tightCtx,
			15*time.Second,
			func(context.Context) error {
				<-tightCtx.Done()
				return context.DeadlineExceeded
			},
			func(forceCtx context.Context) error {
				forceCalls++
				forceErr = forceCtx.Err()
				return forceCtx.Err()
			},
			func(turnCtx context.Context) error {
				turnCalls++
				turnsErr = turnCtx.Err()
				return turnCtx.Err()
			},
		)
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
