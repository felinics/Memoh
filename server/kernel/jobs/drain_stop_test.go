package jobs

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
)

func TestDrainStopIdempotentConcurrentAndDetached(t *testing.T) {
	t.Parallel()

	t.Run("nil_and_nil_client_are_safe_noops", func(t *testing.T) {
		t.Parallel()
		var nilDrainer *DrainStop
		nilDrainer.Start(t.Context())
		if err := nilDrainer.Wait(t.Context()); err != nil {
			t.Fatalf("nil DrainStop.Wait() = %v, want nil", err)
		}
		d := NewDrainStop(nil, slog.New(slog.DiscardHandler))
		d.Start(t.Context())
		if err := d.Wait(t.Context()); err != nil {
			t.Fatalf("nil-client DrainStop.Wait() = %v, want nil", err)
		}
	})

	t.Run("runs_once_detached_from_parent_cancel_and_logs", func(t *testing.T) {
		t.Parallel()

		parentCtx, cancel := context.WithCancel(t.Context())
		cancel() // already canceled before Start, simulating SIGTERM cancellation

		var (
			calls   atomic.Int32
			started = make(chan struct{})
			release = make(chan struct{})
			logBuf  bytes.Buffer
		)
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))

		d := NewDrainStopFunc(func(stopCtx context.Context) error {
			calls.Add(1)
			close(started)
			if stopCtx.Err() != nil {
				return errors.New("expected detached non-canceled stop context")
			}
			<-release
			return nil
		}, logger)

		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range 4 {
			wg.Go(func() {
				d.Start(parentCtx)
				errs[i] = d.Wait(parentCtx)
			})
		}

		<-started
		close(release)
		wg.Wait()

		if calls.Load() != 1 {
			t.Fatalf("stopFn calls = %d, want 1", calls.Load())
		}
		for i, err := range errs {
			if err != nil {
				t.Fatalf("waiter[%d] err = %v, want nil", i, err)
			}
		}
		logs := logBuf.String()
		if !strings.Contains(logs, "msg=worker_draining") || !strings.Contains(logs, "msg=worker_drained") {
			t.Fatalf("unexpected drain logs: %s", logs)
		}
	})

	t.Run("propagates_stop_error_to_all_waiters", func(t *testing.T) {
		t.Parallel()

		boom := errors.New("drain deadline exceeded")
		var logBuf bytes.Buffer
		d := NewDrainStopFunc(func(context.Context) error {
			return boom
		}, slog.New(slog.NewTextHandler(&logBuf, nil)))

		if err := d.Wait(t.Context()); !errors.Is(err, boom) {
			t.Fatalf("first Wait() = %v, want %v", err, boom)
		}
		if err := d.Wait(t.Context()); !errors.Is(err, boom) {
			t.Fatalf("second Wait() = %v, want %v", err, boom)
		}
		if !strings.Contains(logBuf.String(), "level=WARN") || !strings.Contains(logBuf.String(), "msg=worker_drained") {
			t.Fatalf("expected WARN worker_drained log, got: %s", logBuf.String())
		}
	})
}

func TestDrainStopDeadlineAndSharedTimeout(t *testing.T) {
	t.Parallel()

	t.Run("wait_respects_active_caller_deadline_and_propagates_it", func(t *testing.T) {
		t.Parallel()

		release := make(chan struct{})
		stopped := make(chan struct{})
		gotDeadline := make(chan bool, 1)

		d := NewDrainStopFunc(func(stopCtx context.Context) error {
			defer close(stopped)
			_, hasDeadline := stopCtx.Deadline()
			gotDeadline <- hasDeadline
			<-release
			return nil
		}, slog.New(slog.DiscardHandler))
		t.Cleanup(func() {
			close(release)
			<-stopped
		})

		waitCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancel()

		err := d.Wait(waitCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Wait(deadlineCtx) = %v, want context.DeadlineExceeded", err)
		}
		if hasDeadline := <-gotDeadline; !hasDeadline {
			t.Fatal("expected stopFn to receive active caller deadline")
		}
	})

	t.Run("wait_returns_stop_err_when_completed_before_deadline", func(t *testing.T) {
		t.Parallel()

		wantErr := errors.New("partial drain error")
		d := NewDrainStopFunc(func(context.Context) error {
			return wantErr
		}, slog.New(slog.DiscardHandler))

		waitCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		if err := d.Wait(waitCtx); !errors.Is(err, wantErr) {
			t.Fatalf("Wait(deadlineCtx) = %v, want %v", err, wantErr)
		}
	})

	t.Run("wait_returns_deadline_exceeded_when_caller_deadline_already_expired", func(t *testing.T) {
		t.Parallel()

		release := make(chan struct{})
		stopped := make(chan struct{})
		stopCtxErr := make(chan error, 1)
		d := NewDrainStopWithTimeout(func(stopCtx context.Context) error {
			defer close(stopped)
			stopCtxErr <- stopCtx.Err()
			<-release
			return stopCtx.Err()
		}, 15*time.Second, slog.New(slog.DiscardHandler))
		t.Cleanup(func() {
			close(release)
			<-stopped
		})

		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		if err := d.Wait(expiredCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Wait(expiredCtx) = %v, want context.DeadlineExceeded", err)
		}
		if err := <-stopCtxErr; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stopFn received stopCtx.Err() = %v, want context.DeadlineExceeded (must not refresh expired deadline)", err)
		}
	})

	t.Run("wait_stays_detached_when_deadline_ctx_was_explicitly_canceled", func(t *testing.T) {
		t.Parallel()

		canceledCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		wantDeadline, _ := canceledCtx.Deadline()
		cancel()

		var gotDeadline time.Time
		d := NewDrainStopFunc(func(stopCtx context.Context) error {
			if stopCtx.Err() != nil {
				return errors.New("expected detached stop context")
			}
			gotDeadline, _ = stopCtx.Deadline()
			return nil
		}, slog.New(slog.DiscardHandler))

		if err := d.Wait(canceledCtx); err != nil {
			t.Fatalf("Wait(canceledDeadlineCtx) = %v, want nil", err)
		}
		if gotDeadline.IsZero() || gotDeadline.After(wantDeadline) {
			t.Fatalf("stopCtx deadline = %v, want preserved future caller deadline <= %v", gotDeadline, wantDeadline)
		}
	})

	t.Run("shared_timeout_applies_on_sigterm_canceled_ctx", func(t *testing.T) {
		t.Parallel()

		sigCtx, cancel := context.WithCancel(t.Context())
		cancel()

		d := NewDrainStopWithTimeout(func(stopCtx context.Context) error {
			if stopCtx.Err() != nil {
				return errors.New("expected detached non-canceled stop context")
			}
			if _, ok := stopCtx.Deadline(); !ok {
				return errors.New("expected shared timeout deadline on stopCtx")
			}
			<-stopCtx.Done()
			return stopCtx.Err()
		}, 40*time.Millisecond, slog.New(slog.DiscardHandler))

		err := d.Wait(sigCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Wait(sigCtx) = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("tighter_deadline_wins_between_shared_timeout_and_caller_deadline", func(t *testing.T) {
		t.Parallel()

		var gotRemaining time.Duration
		d := NewDrainStopWithTimeout(func(stopCtx context.Context) error {
			deadline, ok := stopCtx.Deadline()
			if !ok {
				return errors.New("expected deadline")
			}
			gotRemaining = time.Until(deadline)
			return nil
		}, 100*time.Millisecond, slog.New(slog.DiscardHandler))

		callerCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		if err := d.Wait(callerCtx); err != nil {
			t.Fatalf("Wait = %v, want nil", err)
		}
		if gotRemaining > 200*time.Millisecond {
			t.Fatalf("expected shared timeout (~100ms) to beat caller deadline (5s), got remaining=%s", gotRemaining)
		}

		var gotCallerRemaining time.Duration
		d2 := NewDrainStopWithTimeout(func(stopCtx context.Context) error {
			deadline, ok := stopCtx.Deadline()
			if !ok {
				return errors.New("expected deadline")
			}
			gotCallerRemaining = time.Until(deadline)
			return nil
		}, 5*time.Second, slog.New(slog.DiscardHandler))

		tightCallerCtx, cancelTight := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancelTight()

		if err := d2.Wait(tightCallerCtx); err != nil {
			t.Fatalf("Wait(tight) = %v, want nil", err)
		}
		if gotCallerRemaining > 200*time.Millisecond {
			t.Fatalf("expected caller deadline (~100ms) to beat shared timeout (5s), got remaining=%s", gotCallerRemaining)
		}
	})
}
