package link

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const routeTimeout = 3 * time.Second

// RouteDirectory tracks one exact assignment from an accepted Hello to disconnect.
type RouteDirectory interface {
	Publish(context.Context, uuid.UUID, public.WorkspaceID, Route) (bool, error)
	Lookup(context.Context, uuid.UUID, public.WorkspaceID) (Route, bool, error)
	Maintain(context.Context, uuid.UUID, public.WorkspaceID, Route, func()) error
	Remove(context.Context, uuid.UUID, public.WorkspaceID, Route) error
}

func (c *serverConn) adoptRoute(ctx context.Context, snapshot connection.Snapshot) bool {
	if c.service.Routes == nil {
		if !c.service.registry.adopt(c) {
			return false
		}
		go c.reconcile(ctx, snapshot)
		return true
	}
	route := Route{Holder: c.service.Holder, Credential: c.credentialID, Start: c.assignment.StartSequence, Epoch: c.assignment.Epoch}
	if !c.registerRoute(ctx, route) {
		// The write can have succeeded even when its response was lost.
		c.closeAndCheckRevocation()
		go c.removeRoute(ctx, route)
		return false
	}
	go c.maintainRoute(ctx, route, snapshot)
	return true
}

func (c *serverConn) registerRoute(ctx context.Context, route Route) bool {
	if c.closed() || ctx.Err() != nil {
		return false
	}
	writeCtx, cancel := context.WithTimeout(ctx, routeTimeout)
	defer cancel()
	ok, err := c.service.Routes.Publish(writeCtx, c.tenantID, c.workspaceID, route)
	if err != nil || !ok {
		return false
	}
	// A revocation or replacement may have overtaken the publish reply.
	current, found, err := c.service.Routes.Lookup(writeCtx, c.tenantID, c.workspaceID)
	if err != nil || !found || current != route {
		return false
	}
	// Even a successful lookup reply can be stale. Only local memory
	// is changed while the credential and generation are locked.
	adopted, err := c.service.connections.AdoptCurrent(writeCtx, c.assignment, c.credentialID, func() bool {
		return writeCtx.Err() == nil && c.service.registry.adopt(c)
	})
	return err == nil && adopted
}

func (c *serverConn) maintainRoute(ctx context.Context, route Route, snapshot connection.Snapshot) {
	defer c.removeRoute(ctx, route)
	repaired := make(chan struct{}, 1)
	go c.reconcileRepairs(ctx, snapshot, repaired)
	err := c.service.Routes.Maintain(ctx, c.tenantID, c.workspaceID, route, func() {
		select {
		case repaired <- struct{}{}:
		default:
		}
	})
	if ctx.Err() != nil || c.closed() {
		return
	}
	// Directory failure is not evidence of a newer daemon or of process exit.
	c.closeAndCheckRevocation()
	if err != nil {
		c.service.connections.Logger.WarnContext(ctx, "workspace_route_maintenance_stopped", slog.String("workspace_id", c.workspaceID.String()))
	}
}

// Keep Redis refresh independent of database and daemon latency. The Hello
// snapshot may establish loss only on initial adoption, never on repair.
func (c *serverConn) reconcileRepairs(ctx context.Context, snapshot connection.Snapshot, repaired <-chan struct{}) {
	c.reconcile(ctx, snapshot)
	snapshot.Complete = false
	snapshot.Undelivered = nil
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case <-repaired:
			c.reconcile(ctx, snapshot)
		}
	}
}

func (c *serverConn) removeRoute(ctx context.Context, route Route) {
	removeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), routeTimeout)
	defer cancel()
	if err := c.service.Routes.Remove(removeCtx, c.tenantID, c.workspaceID, route); err != nil {
		c.service.connections.Logger.WarnContext(removeCtx, "workspace_route_not_removed", slog.String("workspace_id", c.workspaceID.String()))
	}
}
