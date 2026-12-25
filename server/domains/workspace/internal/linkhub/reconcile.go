package linkhub

import (
	"context"
	"log/slog"
	"time"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	// reconcileTimeout bounds one attempt to reconcile, and noticeTimeout bounds
	// the wait for the daemon to end one terminal.
	reconcileTimeout = 30 * time.Second
	noticeTimeout    = 30 * time.Second
	// Exponential backoff bounds between failed reconciliation attempts.
	minReconcileWait = time.Second
	maxReconcileWait = time.Minute
)

// RunReconcile aligns stored terminals with a newly adopted daemon connection
// and forwards pending kill notices until reconciled or the connection closes.
func RunReconcile(
	ctx context.Context,
	done <-chan struct{},
	connections *connection.Service,
	workspaceID public.WorkspaceID,
	snapshot connection.Snapshot,
	kill func(context.Context, domain.TerminalID, uint64) error,
) {
	wait := minReconcileWait
	for {
		notices, err := tryReconcile(ctx, connections, snapshot)
		if err == nil {
			sendNotices(ctx, done, connections.Logger, notices, kill)
			return
		}
		if ctx.Err() != nil || isDone(done) {
			return
		}
		connections.Logger.ErrorContext(ctx, "daemon_reconcile_failed",
			slog.String("workspace_id", workspaceID.String()), slog.Any("error", err))
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, maxReconcileWait)
	}
}

func tryReconcile(ctx context.Context, connections *connection.Service, snapshot connection.Snapshot) ([]domain.Terminal, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()
	return connections.Reconcile(attemptCtx, snapshot)
}

func sendNotices(
	ctx context.Context,
	done <-chan struct{},
	logger *slog.Logger,
	notices []domain.Terminal,
	kill func(context.Context, domain.TerminalID, uint64) error,
) {
	for _, notice := range notices {
		killCtx, cancel := context.WithTimeout(ctx, noticeTimeout)
		err := kill(killCtx, notice.ID, notice.BootSequence)
		cancel()
		if ctx.Err() != nil || isDone(done) {
			return
		}
		if err != nil {
			logger.WarnContext(ctx, "terminal_kill_not_confirmed",
				slog.String("terminal_id", notice.ID.String()), slog.Any("error", err))
		}
	}
}

func isDone(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}
