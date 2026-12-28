package link

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// RevocationSource wakes a holder to check a credential, including on initial
// subscription and after reconnects. It does not decide whether to close it.
type RevocationSource interface {
	WatchRevocation(context.Context, uuid.UUID, public.WorkspaceID, domain.CredentialID, func(context.Context)) error
}

func (c *serverConn) watchRevocation(ctx context.Context) {
	err := c.service.Revocations.WatchRevocation(ctx, c.entry.TenantID, c.entry.WorkspaceID, c.entry.CredentialID, c.checkRevocation)
	if err != nil && ctx.Err() == nil && !c.Closed() {
		c.service.connections.Logger.WarnContext(ctx, "workspace_revocation_subscription_ended", slog.String("workspace_id", c.entry.WorkspaceID.String()))
	}
}

// checkRevocation makes a single bounded read. A failed read leaves the
// connection open and the next credential check checks again, even without a hint.
func (c *serverConn) checkRevocation(ctx context.Context) {
	if c.Closed() || ctx.Err() != nil {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, credentialCheckTimeout)
	defer cancel()
	c.confirmRevocation(readCtx)
}

// Stop routing and receiving before checking whether a timeout or route
// rejection was caused by revocation. Only the database can tell us this.
func (c *serverConn) closeAndCheckRevocation() {
	c.once.Do(func() {
		c.checkOnClose = true
		close(c.done)
	})
}

// finalReason reserves half the existing close budget for a last read.
func (c *serverConn) finalReason(ctx context.Context) linkv1.CloseReason {
	if c.entry.CredentialID.IsZero() || !c.checkOnClose || c.service.connections == nil || !c.service.registry.IsAssigned(c.entry) {
		return c.closeReason()
	}
	readCtx, cancel := context.WithTimeout(ctx, closeTimeout/2)
	defer cancel()
	if c.confirmRevocation(readCtx) {
		return linkv1.CloseReason_CLOSE_REASON_REVOKED
	}
	return c.closeReason()
}

func (c *serverConn) confirmRevocation(ctx context.Context) bool {
	if c.entry.CredentialID.IsZero() {
		return false
	}
	revoked, err := c.service.connections.CredentialRevoked(ctx, c.entry.TenantID, c.entry.WorkspaceID, c.entry.CredentialID)
	if err != nil || !revoked {
		return false
	}
	c.service.registry.CloseCredential(c.entry.CredentialID)
	if c.service.RevokeRoute != nil {
		go c.repairRevokedRoute(ctx)
	}
	return true
}

// Repair a fence missed by the publisher without delaying the close frame.
func (c *serverConn) repairRevokedRoute(ctx context.Context) {
	repairCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stop()
	if err := c.service.RevokeRoute(repairCtx, c.entry.TenantID, c.entry.WorkspaceID, c.entry.CredentialID); err != nil {
		c.service.connections.Logger.WarnContext(repairCtx, "workspace_revoked_route_not_removed", slog.String("workspace_id", c.entry.WorkspaceID.String()))
	}
}

// A publisher can disappear after the transaction commits. This check runs
// even for idle machines. A timeout never establishes revocation.
func (c *serverConn) checkMissedRevocations(ctx context.Context) {
	ticker := time.NewTicker(c.service.timing.RevocationInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case <-ticker.C:
			c.checkRevocation(ctx)
		}
	}
}
