package jobs

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// DrainStop coordinates idempotent asynchronous worker client draining during shutdown.
// Calling Start initiates a single Stop call on a detached context; Wait triggers Start if
// needed and blocks until draining finishes, returning the Stop error.
type DrainStop struct {
	stopFn func(context.Context) error
	logger *slog.Logger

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
	return newDrainStop(stopFn, logger)
}

func newDrainStop(stopFn func(context.Context) error, logger *slog.Logger) *DrainStop {
	return &DrainStop{
		stopFn: stopFn,
		logger: logger,
		done:   make(chan struct{}),
	}
}

// Start begins draining the worker client asynchronously once using a detached copy of ctx.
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
		if d.logger != nil {
			d.logger.InfoContext(logCtx, "worker_draining")
		}
		go func() {
			defer close(d.done)
			started := time.Now()
			d.err = d.stopFn(logCtx)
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

// Wait ensures draining has started, blocks until completion, and returns the worker Stop error.
// Safe to call concurrently and repeatedly.
func (d *DrainStop) Wait(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.Start(ctx)
	<-d.done
	return d.err
}
