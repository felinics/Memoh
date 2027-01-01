package bootstrap

import (
	"context"
	"log/slog"
	"time"
)

// The API owns both cleanup passes. A worker has neither the required table
// privileges nor the session revocation hooks.
type portalReaper struct {
	sessions, approvals func(context.Context, int) error
	logger              *slog.Logger
}

func (r portalReaper) RunBackground(ctx context.Context) error {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.sweep(ctx, "pending sessions", r.sessions)
			r.sweep(ctx, "portal approvals", r.approvals)
		}
	}
}

func (r portalReaper) sweep(ctx context.Context, name string, reap func(context.Context, int) error) {
	if ctx.Err() != nil || reap == nil {
		return
	}
	defer func() {
		if recover() != nil && r.logger != nil {
			r.logger.ErrorContext(ctx, "portal cleanup panicked", slog.String("pass", name))
		}
	}()
	if err := reap(ctx, 50); err != nil && ctx.Err() == nil && r.logger != nil {
		r.logger.WarnContext(ctx, "portal cleanup failed", slog.String("pass", name), slog.Any("error", err))
	}
}
