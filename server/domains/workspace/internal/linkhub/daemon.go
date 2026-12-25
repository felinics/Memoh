package linkhub

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var (
	_ process.Daemon       = (*Daemon)(nil)
	_ process.ViewerLink   = (*Daemon)(nil)
	_ files.Link           = (*Daemon)(nil)
	_ shared.MachineReader = (*Daemon)(nil)
)

// Daemon adapts the single-process route registry and output prefix cache to the
// workspace domain's outbound process, viewer, and filesystem ports.
type Daemon struct {
	registry *Registry
	output   OutputCache
}

// NewDaemon returns the single-process daemon port.
func NewDaemon(registry *Registry, output OutputCache) *Daemon {
	return &Daemon{registry: registry, output: output}
}

// Machine returns the currently connected machine snapshot for workspace.
func (d *Daemon) Machine(tenant uuid.UUID, workspace public.WorkspaceID) (shared.Machine, error) {
	e, err := d.route(tenant, workspace)
	if err != nil {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	caps := e.Peer.Capabilities()
	return shared.Machine{
		Environment: public.EnvironmentInfo{
			Availability: public.Online,
			Process:      true,
			Files:        caps.SupportsFiles,
			PTY:          caps.SupportsPTY,
			OS:           caps.OS,
			Arch:         caps.Arch,
		},
		Tenant:     tenant,
		Workspace:  workspace,
		Credential: e.CredentialID,
		Start:      e.Assignment.StartSequence,
		Epoch:      e.Assignment.Epoch,
	}, nil
}

// CurrentBoot returns the boot of the route adopted after Hello.
func (d *Daemon) CurrentBoot(_ context.Context, tenantID uuid.UUID, workspaceID public.WorkspaceID) (process.Boot, error) {
	e, err := d.route(tenantID, workspaceID)
	if err != nil {
		return process.Boot{}, err
	}
	caps := e.Peer.Capabilities()
	return process.Boot{
		Epoch:        e.Assignment.Epoch,
		SupportsPTY:  caps.SupportsPTY,
		Sequence:     e.Assignment.StartSequence,
		CredentialID: e.CredentialID,
	}, nil
}

// Spawn dispatches a spawn command to the exact bound route and waits for the daemon reply.
func (d *Daemon) Spawn(ctx context.Context, req process.SpawnRequest) error {
	e, err := d.route(req.TenantID, req.WorkspaceID)
	if err != nil || e.Assignment.StartSequence != req.BootSequence || e.Assignment.Epoch != req.Epoch || e.CredentialID != req.CredentialID {
		return process.ErrNotSent
	}
	return e.Peer.Spawn(ctx, req)
}

// Kill asks the connected daemon to terminate a terminal and waits for its reply.
func (d *Daemon) Kill(ctx context.Context, req process.KillRequest) error {
	e, err := d.route(req.TenantID, req.WorkspaceID)
	if err != nil {
		return err
	}
	return e.Peer.Kill(ctx, req.TerminalID, req.BootSequence)
}

// WriteStdin makes one attempt to write to or close a terminal's input.
func (d *Daemon) WriteStdin(ctx context.Context, req process.WriteRequest) (domain.WriteOutcome, error) {
	e, err := d.route(req.TenantID, req.WorkspaceID)
	if err != nil {
		return "", err
	}
	if e.Assignment.StartSequence != req.BootSequence || e.CredentialID != req.CredentialID {
		return "", process.ErrBootChanged
	}
	return e.Peer.WriteStdin(ctx, req)
}

// ReadOutput reads output from the cache or the currently adopted daemon connection.
func (d *Daemon) ReadOutput(ctx context.Context, req process.ReadOutputRequest) (domain.OutputChunk, error) {
	// Serve cached bytes even when the Workspace is offline. At the first
	// missing byte the caller resumes from the daemon's file.
	term := domain.Terminal{TenantID: req.TenantID, WorkspaceID: req.WorkspaceID, ID: req.TerminalID, CredentialID: req.CredentialID}
	if d.output != nil {
		if data := d.output.Read(ctx, term, req.Channel, req.Offset, int64(req.Limit)); data != nil {
			return domain.OutputChunk{Data: data, NextOffset: req.Offset + int64(len(data))}, nil
		}
	}
	e, err := d.route(req.TenantID, req.WorkspaceID)
	if err != nil {
		return domain.OutputChunk{}, err
	}
	if e.CredentialID != req.CredentialID {
		return domain.OutputChunk{}, process.ErrBootChanged
	}
	chunk, err := e.Peer.ReadOutput(ctx, req)
	if err != nil {
		return domain.OutputChunk{}, err
	}
	if len(chunk.Data) > 0 {
		if err = e.Peer.CheckOutputSource(ctx, term); err != nil {
			return domain.OutputChunk{}, err
		}
		if d.output != nil {
			// Cache failure does not invalidate already authorized bytes.
			_, _, _ = d.output.Append(ctx, term, req.Channel, req.Offset, chunk.Data)
		}
	}
	return chunk, nil
}

// FileCall dispatches one filesystem operation strictly on the bound route.
func (d *Daemon) FileCall(ctx context.Context, target shared.Machine, req files.Request) (files.Result, error) {
	e, err := d.route(target.Tenant, target.Workspace)
	if err != nil {
		return files.Result{}, public.ErrWorkspaceOffline
	}
	if !e.Peer.Capabilities().SupportsFiles || e.Assignment.StartSequence != target.Start || e.Assignment.Epoch != target.Epoch || e.CredentialID != target.Credential {
		return files.Result{}, public.ErrWorkspaceRestarted
	}
	return e.Peer.FileCall(ctx, target, req)
}

// UpdateViewer updates viewer state on the bound interactive terminal route.
func (d *Daemon) UpdateViewer(ctx context.Context, t domain.Terminal, in process.UpdateViewerInput) error {
	e, err := d.viewerRoute(t)
	if err != nil {
		return err
	}
	return e.Peer.UpdateViewer(ctx, t, in)
}

// ReadViewer reads the next PTY viewer frame on the bound interactive terminal route.
func (d *Daemon) ReadViewer(ctx context.Context, t domain.Terminal, after uint64) (domain.ViewerFrame, error) {
	e, err := d.viewerRoute(t)
	if err != nil {
		return domain.ViewerFrame{}, err
	}
	return e.Peer.ReadViewer(ctx, t, after)
}

func (d *Daemon) viewerRoute(t domain.Terminal) (*Entry, error) {
	e, err := d.route(t.TenantID, t.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if e.Assignment.StartSequence != t.BootSequence || e.CredentialID != t.CredentialID || !e.Peer.Capabilities().SupportsPTY {
		return nil, process.ErrBootChanged
	}
	return e, nil
}

func (d *Daemon) route(tenantID uuid.UUID, workspaceID public.WorkspaceID) (*Entry, error) {
	if d.registry == nil {
		return nil, process.ErrNotConnected
	}
	e, ok := d.registry.Current(workspaceID)
	if !ok || e.TenantID != tenantID || e.Peer.Closed() {
		return nil, process.ErrNotConnected
	}
	return e, nil
}
