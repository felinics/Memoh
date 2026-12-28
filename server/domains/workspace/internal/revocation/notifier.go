// Package revocation wakes connection holders to recheck committed credential changes.
package revocation

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

// Notifier uses the same Redis client for fencing routes and waking holders.
type Notifier struct {
	Routes routing.Table
}

// Channel scopes a wake-up to a single credential. The payload is ignored.
func Channel(tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) string {
	return "workspace:revoked:" + tenant.String() + ":" + workspace.String() + ":" + id.String()
}

// PublishRevocation first fences registration and refresh, then wakes all
// subscribed holders. Even if fencing failed, a holder can still check the database.
func (n Notifier) PublishRevocation(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) error {
	if n.Routes.Client == nil || tenant == uuid.Nil() || workspace.IsZero() || id.IsZero() {
		return errors.New("workspace: invalid revocation target")
	}
	markerErr := n.Routes.Revoke(ctx, tenant, workspace, id)
	return errors.Join(markerErr, n.Routes.Client.Publish(ctx, Channel(tenant, workspace, id), ""))
}

// WatchRevocation uses the client's shared subscription bus. Every wake-up
// includes a full database check, so coalescing and reconnects are safe.
func (n Notifier) WatchRevocation(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID, check func(context.Context)) error {
	return n.Routes.Client.PubSub().WatchSignal(ctx, Channel(tenant, workspace, id), func(signalCtx context.Context, _ redis.Signal) { check(signalCtx) }, nil)
}
