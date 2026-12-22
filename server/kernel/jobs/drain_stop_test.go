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

		d := newDrainStop(func(stopCtx context.Context) error {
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
		d := newDrainStop(func(context.Context) error {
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
