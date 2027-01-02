package link

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const routeTimeout = 3 * time.Second

// RouteTable tracks one exact assignment from an accepted Hello to disconnect.
type RouteTable interface {
	Publish(context.Context, uuid.UUID, public.WorkspaceID, shared.Route) (bool, error)
	Advertise(context.Context, shared.Machine) error
	Lookup(context.Context, uuid.UUID, public.WorkspaceID) (shared.Route, bool, error)
	Maintain(context.Context, uuid.UUID, public.WorkspaceID, shared.Route, func(repaired bool)) error
	Remove(context.Context, uuid.UUID, public.WorkspaceID, shared.Route) error
}

func (c *serverConn) checkSharedRoute(ctx context.Context) error {
	table := c.service.Routes
	if table == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, routeTimeout)
	defer cancel()
	current, found, err := table.Lookup(ctx, c.entry.TenantID, c.entry.WorkspaceID)
	bound := c.forwardRoute(c.service.Holder)
	if err != nil || ctx.Err() != nil || !found || current.Start < bound.Start ||
		(current.Start == bound.Start && current.Epoch < bound.Epoch) {
		return process.ErrNotConnected
	}
	if current != bound {
		return shared.Forbidden()
	}
	return nil
}

func (c *serverConn) adoptRoute(ctx context.Context) bool {
	if c.service.Routes == nil {
		return c.service.registry.Adopt(c.entry)
	}
	route := c.forwardRoute(c.service.Holder)
	if !route.ValidForward() {
		return false
	}
	if !c.registerRoute(ctx, route) {
		c.closeAndCheckRevocation()
		go c.removeRoute(ctx, route)
		return false
	}
	go c.maintainRoute(ctx, route)
	return true
}

func (c *serverConn) registerRoute(ctx context.Context, route shared.Route) bool {
	if c.Closed() || ctx.Err() != nil {
		return false
	}
	writeCtx, cancel := context.WithTimeout(ctx, routeTimeout)
	defer cancel()
	ok, err := c.service.Routes.Publish(writeCtx, c.entry.TenantID, c.entry.WorkspaceID, route)
	if err != nil || !ok {
		return false
	}
	current, found, err := c.service.Routes.Lookup(writeCtx, c.entry.TenantID, c.entry.WorkspaceID)
	if err != nil || !found || current != route {
		return false
	}
	adopted, err := c.service.connections.AdoptCurrent(writeCtx, c.entry.Assignment, c.entry.CredentialID, func() bool {
		return writeCtx.Err() == nil && c.service.registry.Adopt(c.entry)
	})
	return err == nil && adopted
}

func (c *serverConn) maintainRoute(ctx context.Context, route shared.Route) {
	defer c.removeRoute(ctx, route)
	caps := c.Capabilities()
	machine := route.Snapshot(c.entry.TenantID, c.entry.WorkspaceID, caps.Environment())
	machine.CLI = caps.SupportsCLI
	machine.ACP = caps.SupportsACP
	advertise := func() bool {
		writeCtx, cancel := context.WithTimeout(ctx, routeTimeout)
		defer cancel()
		return c.service.Routes.Advertise(writeCtx, machine) == nil
	}
	advertised := advertise()
	err := c.service.Routes.Maintain(ctx, c.entry.TenantID, c.entry.WorkspaceID, route, func(repaired bool) {
		if repaired || !advertised {
			advertised = advertise()
		}
	})
	if ctx.Err() != nil || c.Closed() {
		return
	}
	c.closeAndCheckRevocation()
	if err != nil {
		c.service.connections.Logger.WarnContext(ctx, "workspace_route_maintenance_stopped", slog.String("workspace_id", c.entry.WorkspaceID.String()))
	}
}

func (c *serverConn) removeRoute(ctx context.Context, route shared.Route) {
	removeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), routeTimeout)
	defer cancel()
	if err := c.service.Routes.Remove(removeCtx, c.entry.TenantID, c.entry.WorkspaceID, route); err != nil {
		c.service.connections.Logger.WarnContext(removeCtx, "workspace_route_not_removed", slog.String("workspace_id", c.entry.WorkspaceID.String()))
	}
}
