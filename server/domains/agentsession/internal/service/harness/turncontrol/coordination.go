package turncontrol

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const wakeTimeout = 5 * time.Second

// Wake dispatches work already admitted in Redis, even after caller cancellation.
// It always detaches caller cancellation while clamping the dispatch deadline to
// the earlier of ctx's existing deadline and now+wakeTimeout.
func Wake(ctx context.Context, enqueue domain.WakeupHandler, key store.TurnKey, reason domain.WakeupReason) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	req := domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: reason}
	now := time.Now()
	target := now.Add(wakeTimeout)
	if deadline, ok := ctx.Deadline(); ok {
		if !deadline.After(now) {
			return context.DeadlineExceeded
		}
		if deadline.Before(target) {
			target = deadline
		}
	}
	dispatch, cancel := context.WithDeadline(context.WithoutCancel(ctx), target)
	defer cancel()
	return enqueue(dispatch, req)
}

func CloseSubscription(ctx context.Context, logger *slog.Logger, sub *redis.SignalSubscription) {
	if err := sub.Close(); err != nil {
		logger.WarnContext(ctx, "failed to close turn subscription", slog.Any("error", err))
	}
}
