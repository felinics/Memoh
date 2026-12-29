// Package jobs runs the bounded Redis terminal watchdog on connector and combined hosts.
package jobs

import (
	"context"
	"log/slog"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
)

const (
	// DefaultWatchdogInterval matches the five-second Redis expiry sweep cadence.
	DefaultWatchdogInterval   = 5 * time.Second
	defaultSweepTimeout       = 10 * time.Second
	defaultSweepLimit         = 64
	defaultPublishBudget      = 10 * time.Second
	defaultPublishConcurrency = 4
)

// WatchdogSweeper sweeps one fixed Redis hash-tag bucket and returns newly lost
// and ready pending notifications awaiting PostgreSQL publication.
type WatchdogSweeper interface {
	Enabled() bool
	BucketCount() int
	Sweep(ctx context.Context, bucket, limit int) (lost, pending []process.TerminalNotification, err error)
}

// NotificationPublisher delivers one notification through PG PublishTx and acks Redis on commit.
type NotificationPublisher interface {
	PublishAndAck(ctx context.Context, notif process.TerminalNotification) error
}

// RunWatchdog runs the bounded terminal liveness and notification retry loop
// independently of AgentSession until ctx is canceled.
func RunWatchdog(ctx context.Context, sweeper WatchdogSweeper, publisher NotificationPublisher, logger *slog.Logger, interval time.Duration) error {
	if sweeper == nil || publisher == nil || !sweeper.Enabled() {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if interval <= 0 {
		interval = DefaultWatchdogInterval
	}
	sweepOnce(ctx, sweeper, publisher, logger)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			sweepOnce(ctx, sweeper, publisher, logger)
		}
	}
}

func sweepOnce(ctx context.Context, sweeper WatchdogSweeper, publisher NotificationPublisher, logger *slog.Logger) {
	batch := collectNotifications(ctx, sweeper, logger)
	if len(batch) == 0 || ctx.Err() != nil {
		return
	}
	publishNotifications(ctx, publisher, batch)
}

// Sweep every bucket before publishing so slow PostgreSQL delivery in an early
// bucket never delays loss detection in later buckets.
func collectNotifications(ctx context.Context, sweeper WatchdogSweeper, logger *slog.Logger) []process.TerminalNotification {
	buckets := sweeper.BucketCount()
	var batch []process.TerminalNotification
	seen := make(map[uuid.UUID]struct{})
	for bucket := range buckets {
		if ctx.Err() != nil {
			return batch
		}
		sweepCtx, cancel := context.WithTimeout(ctx, defaultSweepTimeout)
		lost, pending, err := sweeper.Sweep(sweepCtx, bucket, defaultSweepLimit)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				logger.WarnContext(ctx, "workspace_terminal_watchdog_sweep_failed",
					slog.Int("bucket", bucket), slog.Any("error", err))
			}
			continue
		}
		batch = appendUnique(batch, seen, lost)
		batch = appendUnique(batch, seen, pending)
	}
	return batch
}

func appendUnique(dst []process.TerminalNotification, seen map[uuid.UUID]struct{}, items []process.TerminalNotification) []process.TerminalNotification {
	for _, n := range items {
		if n.EventID != uuid.Nil() {
			if _, dup := seen[n.EventID]; dup {
				continue
			}
			seen[n.EventID] = struct{}{}
		}
		dst = append(dst, n)
	}
	return dst
}

// Publish under a fixed time budget and small worker pool; unacknowledged items
// remain in Redis for the next sweep tick.
func publishNotifications(ctx context.Context, publisher NotificationPublisher, batch []process.TerminalNotification) {
	pubCtx, cancel := context.WithTimeout(ctx, defaultPublishBudget)
	defer cancel()
	workers := min(defaultPublishConcurrency, len(batch))
	ch := make(chan process.TerminalNotification, len(batch))
	for _, notif := range batch {
		ch <- notif
	}
	close(ch)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for notif := range ch {
				if pubCtx.Err() != nil {
					return
				}
				_ = publisher.PublishAndAck(pubCtx, notif)
			}
		})
	}
	wg.Wait()
}
