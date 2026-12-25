package link

import (
	"context"
	"errors"
	"log/slog"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
)

const (
	// reconcileTimeout bounds one attempt to reconcile, and noticeTimeout the
	// wait for the daemon to end one terminal.
	reconcileTimeout = 30 * time.Second
	noticeTimeout    = 30 * time.Second
	// The waits between failed attempts to reconcile grow between these.
	minReconcileWait = time.Second
	maxReconcileWait = time.Minute
)

// snapshotOf converts a Hello. A terminal ID that cannot be read may name a
// terminal of the Workspace, so it makes the snapshot incomplete.
func (c *serverConn) snapshotOf(hello *linkv1.Hello) connection.Snapshot {
	snapshot := connection.Snapshot{
		TenantID: c.tenantID, CredentialID: c.credentialID,
		StartSequence: c.assignment.StartSequence, Epoch: c.assignment.Epoch, Complete: hello.GetComplete(),
	}
	read := func(raw string, list *[]domain.TerminalID) {
		id, err := domain.ParseTerminalID(raw)
		if err != nil {
			snapshot.Complete = false
			return
		}
		*list = append(*list, id)
	}
	for _, raw := range hello.GetLiveTerminalIds() {
		read(raw, &snapshot.Live)
	}
	for _, event := range hello.GetPendingEvents() {
		read(event.GetTerminalId(), &snapshot.Undelivered)
	}
	for _, event := range hello.GetQuarantinedEvents() {
		read(event.GetTerminalId(), &snapshot.Undelivered)
	}
	return snapshot
}

// reconcile brings the stored terminals and the daemon in line after c became
// the route. It runs beside the goroutine that receives the daemon's replies
// and ends with the connection.
func (c *serverConn) reconcile(ctx context.Context, snapshot connection.Snapshot) {
	wait := minReconcileWait
	for {
		notices, err := c.tryReconcile(ctx, snapshot)
		if err == nil {
			c.sendNotices(ctx, notices)
			return
		}
		if ctx.Err() != nil || c.closed() {
			return
		}
		c.service.connections.Logger.ErrorContext(ctx, "daemon_reconcile_failed",
			slog.String("workspace_id", c.workspaceID.String()), slog.Any("error", err))
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, maxReconcileWait)
	}
}

func (c *serverConn) tryReconcile(ctx context.Context, snapshot connection.Snapshot) ([]domain.Terminal, error) {
	ctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()
	return c.service.connections.Reconcile(ctx, snapshot)
}

func (c *serverConn) sendNotices(ctx context.Context, notices []domain.Terminal) {
	for _, notice := range notices {
		killCtx, cancel := context.WithTimeout(ctx, noticeTimeout)
		err := c.kill(killCtx, notice.ID, notice.BootSequence)
		cancel()
		if ctx.Err() != nil || c.closed() {
			return
		}
		if err != nil {
			c.service.connections.Logger.WarnContext(ctx, "terminal_kill_not_confirmed",
				slog.String("terminal_id", notice.ID.String()), slog.Any("error", err))
		}
	}
}

// kill asks the daemon to end a terminal. If the command could not even be
// written in time, the connection is stuck; closing it makes the daemon
// connect again, and the next reconciliation repeats the request.
func (c *serverConn) kill(ctx context.Context, id domain.TerminalID, bootSequence uint64) error {
	reply, err := c.call(ctx, &linkv1.Command{
		Kind: linkv1.CommandKind_COMMAND_KIND_KILL, TerminalId: id.String(), StartSequence: bootSequence,
	})
	if errors.Is(err, errNotSent) && !errors.Is(err, process.ErrNotConnected) {
		c.close(linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	}
	if err != nil {
		return err
	}
	if reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		return errors.New("workspace link: kill reply " + reply.GetStatus().String())
	}
	return nil
}
