package jobs

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// DrainStop coordinates idempotent asynchronous worker draining during shutdown.
// Calling Start initiates a single stopFn call detached from parent cancellation so SIGTERM
// does not abort graceful draining; Wait triggers Start if needed, respects any caller context
// with a deadline (unless already canceled), and returns the stopFn error once draining finishes.
type DrainStop struct {
	stopFn  func(context.Context) error
	timeout time.Duration
	logger  *slog.Logger

	once sync.Once
	done chan struct{}
	err  error
}

// NewDrainStop constructs a DrainStop coordinator for workerClient with structured drain lifecycle logging.
func NewDrainStop(workerClient *Client, logger *slog.Logger) *DrainStop {
	var stopFn func(context.Context) error
	if workerClient != nil {
		stopFn = workerClient.Stop
	}
	return NewDrainStopFunc(stopFn, logger)
}

// NewDrainStopFunc coordinates a composite shutdown using the same single-call
// and detached-from-cancel semantics as NewDrainStop.
func NewDrainStopFunc(stopFn func(context.Context) error, logger *slog.Logger) *DrainStop {
	return NewDrainStopWithTimeout(stopFn, 0, logger)
}

// NewDrainStopWithTimeout coordinates a composite shutdown with a single shared timeout budget
// across all steps in stopFn while preserving detached-from-cancel semantics for SIGTERM shutdowns.
// When an active caller context carries an earlier deadline, the earlier deadline wins;
// when timeout <= 0, no additional timeout is added beyond any active caller deadline.
func NewDrainStopWithTimeout(stopFn func(context.Context) error, timeout time.Duration, logger *slog.Logger) *DrainStop {
	return &DrainStop{
		stopFn:  stopFn,
		timeout: timeout,
		logger:  logger,
		done:    make(chan struct{}),
	}
}

// Start begins draining asynchronously once using a context detached from parent cancellation.
// When ctx is active and carries a deadline, or when a timeout was configured via
// NewDrainStopWithTimeout, stopFn receives the tighter bounded deadline.
// Safe to call concurrently and repeatedly.
func (d *DrainStop) Start(ctx context.Context) {
	if d == nil {
		return
	}
	d.once.Do(func() {
		if d.stopFn == nil {
			close(d.done)
			return
		}
		logCtx := context.WithoutCancel(ctx)
		stopCtx, cancel := d.stopContext(ctx)
		if d.logger != nil {
			d.logger.InfoContext(logCtx, "worker_draining")
		}
		go func() {
			defer close(d.done)
			defer cancel()
			started := time.Now()
			d.err = d.stopFn(stopCtx)
			durMS := time.Since(started).Milliseconds()
			if d.logger == nil {
				return
			}
			if d.err != nil {
				d.logger.WarnContext(logCtx, "worker_drained",
					slog.Int64("duration_ms", durMS),
					slog.String("error", d.err.Error()),
				)
				return
			}
			d.logger.InfoContext(logCtx, "worker_drained", slog.Int64("duration_ms", durMS))
		}()
	})
}

// Wait ensures draining has started, blocks until completion, and returns the stop error.
// If ctx carries a deadline and has not been explicitly canceled (active or deadline-exceeded),
// Wait returns ctx.Err() if draining does not finish before ctx expires.
// Safe to call concurrently and repeatedly.
func (d *DrainStop) Wait(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.Start(ctx)
	if hasActiveOrExpiredDeadline(ctx) {
		select {
		case <-d.done:
			return d.err
		default:
		}
		select {
		case <-d.done:
			return d.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	<-d.done
	return d.err
}

func (d *DrainStop) stopContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ctx, func() {}
	}
	base := context.WithoutCancel(ctx)
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		now := time.Now()
		if !deadline.After(now) {
			return context.WithDeadline(base, deadline)
		}
		if d.timeout > 0 {
			if bounded := now.Add(d.timeout); bounded.Before(deadline) {
				return context.WithDeadline(base, bounded)
			}
		}
		return context.WithDeadline(base, deadline)
	}
	if d.timeout > 0 {
		return context.WithTimeout(base, d.timeout)
	}
	return base, func() {}
}

func hasActiveOrExpiredDeadline(ctx context.Context) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	_, hasDeadline := ctx.Deadline()
	return hasDeadline && ctx.Err() == nil
}
