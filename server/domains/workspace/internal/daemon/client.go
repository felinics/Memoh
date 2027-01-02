// Package daemon selects a local connection or a forwarding holder once per operation.
package daemon

import (
	"context"
	"errors"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

var (
	_ process.Daemon = (*Client)(nil)
	_ files.Link     = (*Client)(nil)
)

// Routes supplies a location hint, never authority to use a connection.
type Routes interface {
	Lookup(context.Context, uuid.UUID, public.WorkspaceID) (shared.Route, bool, error)
}

type pageRoutes interface {
	LookupPage(context.Context, uuid.UUID, []public.WorkspaceID) map[public.WorkspaceID]shared.Machine
}

// Forwarder sends only to the supplied holder and connection.
type Forwarder interface {
	HasPeer(uuid.UUID) bool
	Machine(context.Context, shared.Route, uuid.UUID, public.WorkspaceID) (shared.Machine, error)
	ClientMachine(context.Context, shared.Route, public.WorkspaceID, shared.ForwardAccess) (shared.Machine, error)
	FileCall(context.Context, shared.Machine, files.Request) (files.Result, error)
	ForwardSpawn(context.Context, shared.Route, public.WorkspaceID, shared.ForwardedSpawn) (bool, error)
	Kill(context.Context, shared.Route, process.KillRequest) error
	WriteStdin(context.Context, shared.Route, process.WriteRequest) (domain.WriteOutcome, error)
	ReadOutput(context.Context, shared.Route, process.ReadOutputRequest) (domain.OutputChunk, error)
}

// Client selects the connection for each new operation.
type Client struct {
	registry *connections.Registry
	routes   Routes
	remote   Forwarder
}

type executorRefreshForwarder interface {
	RefreshExecutors(context.Context, shared.Route, uuid.UUID, public.WorkspaceID) (shared.Machine, error)
}

type acpForwarder interface {
	OpenACP(context.Context, shared.Route, public.WorkspaceID, shared.ForwardAccess, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error)
}

type destination struct {
	route  shared.Route
	peer   connections.Peer
	remote Forwarder
}

// NewClient returns a port with no forwarding hop. A nil registry disables
// local delivery for hosts that only call remote holders.
func NewClient(registry *connections.Registry) *Client {
	return &Client{registry: registry}
}

// WithForwarder returns a separate caller port. The holder keeps the local port.
func (d *Client) WithForwarder(routes Routes, remote Forwarder) *Client {
	return &Client{registry: d.registry, routes: routes, remote: remote}
}

// Forwarding reports the node's configuration, not the location of a workspace.
func (d *Client) Forwarding() bool { return d.remote != nil }

// WatchRoute returns a channel closed when a new local connection generation is
// adopted for id, or nil when this client has no local connection registry.
func (d *Client) WatchRoute(id public.WorkspaceID) <-chan struct{} {
	if d.registry == nil {
		return nil
	}
	return d.registry.Changed(id)
}

// LocalPeer never makes another forwarding hop.
func (d *Client) LocalPeer(tenant uuid.UUID, id public.WorkspaceID) (connections.Peer, error) {
	e, err := d.local(tenant, id)
	if err != nil {
		return nil, err
	}
	return e.Peer, nil
}

// LookupRoute returns the local connection route if adopted, otherwise the shared routing hint.
func (d *Client) LookupRoute(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID) (shared.Route, bool, error) {
	if e, err := d.local(tenant, id); err == nil {
		return e.Route(), true, nil
	}
	if d.routes == nil {
		return shared.Route{}, false, nil
	}
	return d.routes.Lookup(ctx, tenant, id)
}

// OpenACP opens a sessionless ACP bridge on the remote holding node selected from the route table.
func (d *Client) OpenACP(ctx context.Context, req sessionpub.ACPOpenRequest, access shared.ForwardAccess) (sessionpub.ACPSession, error) {
	if d == nil || d.routes == nil || d.remote == nil {
		return nil, public.ErrWorkspaceOffline
	}
	fwd, ok := d.remote.(acpForwarder)
	if !ok {
		return nil, public.ErrWorkspaceOffline
	}
	route, found, err := d.routes.Lookup(ctx, req.TenantID, req.WorkspaceID)
	if err != nil || !found || !route.ValidForward() || !d.remote.HasPeer(route.Holder) {
		return nil, public.ErrWorkspaceOffline
	}
	return fwd.OpenACP(ctx, route, req.WorkspaceID, access, req)
}

// CurrentBoot pins the launch to the connection that reported its capabilities.
func (d *Client) CurrentBoot(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID) (process.Boot, error) {
	dest, err := d.resolve(ctx, tenant, id)
	if err != nil {
		return process.Boot{}, err
	}
	m, err := dest.machine(ctx, tenant, id, nil)
	if errors.Is(err, public.ErrWorkspaceOffline) {
		return process.Boot{}, process.ErrNotConnected
	}
	if err != nil {
		return process.Boot{}, err
	}
	return process.Boot{
		Holder: m.Holder, CredentialID: m.Credential, Sequence: m.Start, Epoch: m.Epoch,
		SupportsExec: m.Environment.Process, SupportsPTY: m.Environment.PTY, SupportsCLI: m.CLI,
		Interpreters: m.Environment.Interpreters,
	}, nil
}

// RefreshExecutors asks the connected daemon (local or forwarded) to re-probe
// its builtin script executors and returns the updated machine snapshot.
func (d *Client) RefreshExecutors(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID) (shared.Machine, error) {
	dest, err := d.lookup(ctx, tenant, id)
	if err != nil {
		if errors.Is(err, process.ErrNotConnected) {
			return shared.Machine{}, public.ErrWorkspaceOffline
		}
		return shared.Machine{}, err
	}
	if dest.peer != nil {
		if prober, ok := dest.peer.(connections.ExecutorProber); ok {
			if _, probeErr := prober.ProbeExecutors(ctx); probeErr != nil {
				return shared.Machine{}, probeErr
			}
		}
		caps := dest.peer.Capabilities()
		m := dest.route.Snapshot(tenant, id, caps.Environment())
		m.CLI = caps.SupportsCLI
		m.ACP = caps.SupportsACP
		return m, nil
	}
	if refresher, ok := dest.remote.(executorRefreshForwarder); ok {
		return refresher.RefreshExecutors(ctx, dest.route, tenant, id)
	}
	return dest.machine(ctx, tenant, id, nil)
}

// FileCall uses only the target checked by the file service.
func (d *Client) FileCall(ctx context.Context, target shared.Machine, req files.Request) (files.Result, error) {
	if target.Environment.Availability != public.Online {
		return files.Result{}, public.ErrWorkspaceOffline
	}
	dest, err := d.bound(target.Tenant, target.Workspace, target.Route())
	if err != nil {
		return files.Result{}, err
	}
	if dest.remote != nil {
		return dest.remote.FileCall(ctx, target, req)
	}
	if !dest.peer.Capabilities().SupportsFiles {
		return files.Result{}, public.ErrWorkspaceRestarted
	}
	return dest.peer.FileCall(ctx, req)
}

// Machines observes a visible page without probing holders. Local connections
// take precedence. A failed lookup leaves the corresponding entries unknown.
func (d *Client) Machines(ctx context.Context, tenant uuid.UUID, ids []public.WorkspaceID) map[public.WorkspaceID]shared.Machine {
	var local map[public.WorkspaceID]*connections.Entry
	if d.registry != nil {
		local = d.registry.CurrentPage(tenant, ids)
	}
	machines := make(map[public.WorkspaceID]shared.Machine, len(ids))
	var missing []public.WorkspaceID
	for _, id := range ids {
		if e := local[id]; e != nil && !e.Peer.Closed() {
			caps := e.Peer.Capabilities()
			m := e.Route().Snapshot(tenant, id, caps.Environment())
			m.CLI = caps.SupportsCLI
			m.ACP = caps.SupportsACP
			machines[id] = m
		} else if d.routes == nil || d.remote == nil {
			machines[id] = shared.Machine{Tenant: tenant, Workspace: id, Environment: public.EnvironmentInfo{Availability: public.Offline}}
		} else {
			missing = append(missing, id)
		}
	}
	if routes, ok := d.routes.(pageRoutes); ok && len(missing) != 0 {
		remote := routes.LookupPage(ctx, tenant, missing)
		for _, id := range missing {
			if m := remote[id]; d.visiblePeer(m, tenant, id) {
				machines[id] = m
			}
		}
	}
	return machines
}

// Machine returns the negotiated environment on the selected connection.
// A failed route read leaves a read-only observation without a usable target.
func (d *Client) Machine(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID) (shared.Machine, error) {
	dest, err := d.lookup(ctx, tenant, id)
	switch {
	case err == nil:
		return dest.machine(ctx, tenant, id, nil)
	case errors.Is(err, process.ErrNotConnected):
		return shared.Machine{}, public.ErrWorkspaceOffline
	case ctx.Err() != nil:
		return shared.Machine{}, ctx.Err()
	default:
		return shared.Machine{Tenant: tenant, Workspace: id, Environment: public.EnvironmentInfo{Availability: public.UnknownAvailability}}, nil
	}
}

// ClientMachine probes as the bound member, without a login or a dispatch.
func (d *Client) ClientMachine(ctx context.Context, id public.WorkspaceID, access shared.ForwardAccess) (shared.Machine, error) {
	if _, login := authctx.FromContext(ctx); login || id.IsZero() || !access.ValidClientScope() || ctx.Err() != nil {
		return shared.Machine{}, shared.Forbidden()
	}
	dest, err := d.resolve(ctx, access.Tenant, id)
	if err != nil {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	return dest.machine(ctx, access.Tenant, id, &access)
}

func (d *Client) visiblePeer(m shared.Machine, tenant uuid.UUID, id public.WorkspaceID) bool {
	if m.Tenant != tenant || m.Workspace != id {
		return false
	}
	return m.Environment.Availability == public.Offline || m.Route().ValidForward() && d.remote.HasPeer(m.Holder)
}

func (d *Client) local(tenant uuid.UUID, id public.WorkspaceID) (*connections.Entry, error) {
	if d.registry == nil {
		return nil, process.ErrNotConnected
	}
	e, ok := d.registry.Current(id)
	if !ok || e.TenantID != tenant || e.Peer.Closed() {
		return nil, process.ErrNotConnected
	}
	return e, nil
}

func (d *Client) lookup(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID) (destination, error) {
	e, err := d.local(tenant, id)
	if err == nil {
		return destination{route: e.Route(), peer: e.Peer}, nil
	}
	if d.routes == nil || d.remote == nil {
		return destination{}, err
	}
	route, found, err := d.routes.Lookup(ctx, tenant, id)
	if err != nil {
		return destination{}, err
	}
	if !found || !route.ValidForward() || !d.remote.HasPeer(route.Holder) {
		return destination{}, process.ErrNotConnected
	}
	return destination{route: route, remote: d.remote}, nil
}

func (d *Client) resolve(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID) (destination, error) {
	dest, err := d.lookup(ctx, tenant, id)
	if err != nil {
		return destination{}, process.ErrNotConnected
	}
	return dest, nil
}

func (d *Client) bound(tenant uuid.UUID, id public.WorkspaceID, route shared.Route) (destination, error) {
	if !route.Valid() || tenant == uuid.Nil() || id.IsZero() {
		return destination{}, public.ErrWorkspaceOffline
	}
	if route.Holder != uuid.Nil() {
		if d.remote == nil {
			return destination{}, public.ErrWorkspaceOffline
		}
		return destination{route: route, remote: d.remote}, nil
	}
	e, err := d.local(tenant, id)
	if err != nil {
		return destination{}, public.ErrWorkspaceOffline
	}
	if e.Route() != route {
		return destination{}, public.ErrWorkspaceRestarted
	}
	return destination{route: route, peer: e.Peer}, nil
}

func (dest destination) machine(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID, client *shared.ForwardAccess) (shared.Machine, error) {
	if dest.peer != nil {
		caps := dest.peer.Capabilities()
		m := dest.route.Snapshot(tenant, id, caps.Environment())
		m.CLI = caps.SupportsCLI
		m.ACP = caps.SupportsACP
		return m, nil
	}
	var m shared.Machine
	var err error
	if client != nil {
		m, err = dest.remote.ClientMachine(ctx, dest.route, id, *client)
	} else {
		m, err = dest.remote.Machine(ctx, dest.route, tenant, id)
	}
	if err != nil {
		return shared.Machine{}, err
	}
	if m.Tenant != tenant || m.Workspace != id || m.Route() != dest.route || m.Environment.Availability != public.Online {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	return m, nil
}
