package link

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const credentialCheckTimeout = 3 * time.Second

// RevocationSource wakes a holder to check a credential, including on initial
// subscription and after reconnects. It does not decide whether to close it.
type RevocationSource interface {
	Revoke(context.Context, uuid.UUID, public.WorkspaceID, domain.CredentialID) error
	WatchRevocation(context.Context, uuid.UUID, public.WorkspaceID, domain.CredentialID, func(context.Context)) error
}

// RevocationChannel scopes a wake-up to a single credential. The payload is ignored.
func RevocationChannel(tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) string {
	return "workspace:revoked:" + tenant.String() + ":" + workspace.String() + ":" + id.String()
}

// PublishRevocation first fences registration and refresh, then wakes all
// subscribed holders. Even if fencing failed, a holder can still check the database.
func (d RedisRoutes) PublishRevocation(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) error {
	if d.Client == nil || tenant == uuid.Nil() || workspace.IsZero() || id.IsZero() {
		return errInvalidRoute
	}
	markerErr := d.Revoke(ctx, tenant, workspace, id)
	return errors.Join(markerErr, d.Client.Publish(ctx, RevocationChannel(tenant, workspace, id), ""))
}

// WatchRevocation uses the client's shared subscription bus. Every wake-up
// includes a full database check, so coalescing and reconnects are safe.
func (d RedisRoutes) WatchRevocation(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID, check func(context.Context)) error {
	return d.Client.PubSub().WatchSignal(ctx, RevocationChannel(tenant, workspace, id), func(signalCtx context.Context, _ redis.Signal) { check(signalCtx) }, nil)
}

func (c *serverConn) watchRevocation(ctx context.Context) {
	err := c.service.Revocations.WatchRevocation(ctx, c.tenantID, c.workspaceID, c.credentialID, c.checkRevocation)
	if err != nil && ctx.Err() == nil && !c.closed() {
		c.service.connections.Logger.WarnContext(ctx, "workspace_revocation_subscription_ended", slog.String("workspace_id", c.workspaceID.String()))
	}
}

// checkRevocation makes a single bounded read. A failed read leaves the
// connection open and the next credential check checks again, even without a hint.
func (c *serverConn) checkRevocation(ctx context.Context) {
	if c.closed() || ctx.Err() != nil {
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
	if !c.checkOnClose || c.service.Revocations == nil {
		return c.reason
	}
	c.service.registry.mu.RLock()
	assigned := c.assigned
	c.service.registry.mu.RUnlock()
	if assigned {
		readCtx, cancel := context.WithTimeout(ctx, closeTimeout/2)
		defer cancel()
		if c.confirmRevocation(readCtx) {
			return linkv1.CloseReason_CLOSE_REASON_REVOKED
		}
	}
	return c.reason
}

func (c *serverConn) confirmRevocation(ctx context.Context) bool {
	revoked, err := c.service.connections.CredentialRevoked(ctx, c.tenantID, c.workspaceID, c.credentialID)
	if err != nil || !revoked {
		return false
	}
	c.service.registry.CloseCredential(c.credentialID)
	if c.service.Revocations != nil {
		go c.repairRevokedRoute(ctx)
	}
	return true
}

// Repair a fence missed by the publisher without delaying the close frame.
func (c *serverConn) repairRevokedRoute(ctx context.Context) {
	repairCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stop()
	if err := c.service.Revocations.Revoke(repairCtx, c.tenantID, c.workspaceID, c.credentialID); err != nil {
		c.service.connections.Logger.WarnContext(repairCtx, "workspace_revoked_route_not_removed", slog.String("workspace_id", c.workspaceID.String()))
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
