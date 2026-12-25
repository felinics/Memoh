package link

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var _ process.Daemon = (*Daemon)(nil)

// Daemon adapts the single-process route registry to the workspace domain's
// daemon port. Redis-backed and cross-instance routing replace this adapter in
// the multi-instance milestone without changing the terminal service.
type Daemon struct {
	registry *Registry
	output   OutputCache
}

// NewDaemon returns the single-process daemon port.
func NewDaemon(registry *Registry, output OutputCache) *Daemon {
	return &Daemon{registry: registry, output: output}
}

func (d *Daemon) Machine(tenant uuid.UUID, workspace public.WorkspaceID) (shared.Machine, error) {
	c, err := d.route(tenant, workspace)
	if err != nil {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	return shared.Machine{Environment: public.EnvironmentInfo{Availability: public.Online, Process: true, Files: c.supportsFiles, PTY: c.supportsPTY, OS: c.os, Arch: c.arch}, Tenant: tenant, Workspace: workspace, Credential: c.credentialID, Start: c.assignment.StartSequence, Epoch: c.assignment.Epoch}, nil
}

// CurrentBoot returns the boot of the route adopted after Hello.
func (d *Daemon) CurrentBoot(_ context.Context, tenantID uuid.UUID, workspaceID public.WorkspaceID) (process.Boot, error) {
	c, err := d.route(tenantID, workspaceID)
	if err != nil {
		return process.Boot{}, err
	}
	return process.Boot{Epoch: c.assignment.Epoch, SupportsPTY: c.supportsPTY, Sequence: c.assignment.StartSequence, CredentialID: c.credentialID}, nil
}

// Spawn dispatches a spawn command and waits for the daemon's reply.
func (d *Daemon) Spawn(ctx context.Context, req process.SpawnRequest) error {
	c, err := d.route(req.TenantID, req.WorkspaceID)
	if err != nil || c.assignment.StartSequence != req.BootSequence || c.assignment.Epoch != req.Epoch || c.credentialID != req.CredentialID {
		return process.ErrNotSent
	}
	return c.spawn(ctx, req)
}

func (c *serverConn) spawn(ctx context.Context, req process.SpawnRequest) error {
	cmd := &linkv1.Command{
		Kind: linkv1.CommandKind_COMMAND_KIND_SPAWN, TerminalId: req.TerminalID.String(),
		StartSequence: req.BootSequence, TimeoutNanos: req.TimeoutNanos, Argv: slices.Clone(req.Argv), Dir: req.Dir, Stdin: req.Stdin, Directories: slices.Clone(req.Directories),
	}
	for _, key := range slices.Sorted(maps.Keys(req.Env)) {
		cmd.Env = append(cmd.Env, key+"="+req.Env[key])
	}
	if req.PTY.Enabled() {
		if req.Stdin || !c.supportsPTY || !req.PTY.Valid() {
			return process.ErrNotConnected
		}
		cmd.Kind, cmd.PtySize = linkv1.CommandKind_COMMAND_KIND_SPAWN_PTY, linkSize(req.PTY)
	}
	reply, err := c.call(ctx, cmd)
	if errors.Is(err, errNotSent) {
		return process.ErrNotSent
	}
	if err != nil {
		return public.ErrOutcomeUnknown
	}
	switch reply.GetStatus() {
	case linkv1.ReplyStatus_REPLY_STATUS_START_FAILED:
		return public.ErrStartFailed
	case linkv1.ReplyStatus_REPLY_STATUS_OK, linkv1.ReplyStatus_REPLY_STATUS_FINAL:
		return nil
	case linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT:
		return process.ErrBootChanged
	default:
		// The daemon's message may repeat the command's arguments.
		return fmt.Errorf("workspace link: spawn reply %s", reply.GetStatus())
	}
}

// Kill asks the connected daemon to terminate a terminal and waits for its reply. The boot the terminal is bound to
// tells the daemon whether it can know that the terminal never started.
func (d *Daemon) Kill(ctx context.Context, req process.KillRequest) error {
	c, err := d.route(req.TenantID, req.WorkspaceID)
	if err != nil {
		return err
	}
	return c.kill(ctx, req.TerminalID, req.BootSequence)
}

// WriteStdin makes one attempt to write to a terminal's input.
func (d *Daemon) WriteStdin(ctx context.Context, req process.WriteRequest) (domain.WriteOutcome, error) {
	c, err := d.route(req.TenantID, req.WorkspaceID)
	if err != nil {
		return "", err
	}
	if c.assignment.StartSequence != req.BootSequence || c.credentialID != req.CredentialID {
		return "", process.ErrBootChanged
	}
	cmd := &linkv1.Command{TerminalId: req.TerminalID.String(), StartSequence: req.BootSequence}
	if req.Close {
		cmd.Kind = linkv1.CommandKind_COMMAND_KIND_CLOSE_STDIN
	} else {
		cmd.Kind = linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN
		cmd.WriteId, cmd.Data = req.WriteID.String(), slices.Clone(req.Data)
	}
	reply, err := c.call(ctx, cmd)
	if errors.Is(err, errNotSent) {
		return "", errors.Join(process.ErrNotConnected, err)
	}
	// Without a reply, the status is unspecified and the outcome unknown.
	switch reply.GetStatus() {
	case linkv1.ReplyStatus_REPLY_STATUS_OK:
		return domain.WriteOK, nil
	case linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED:
		return domain.WriteFailed, nil
	case linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND:
		return "", public.ErrNotFound()
	case linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT:
		return "", process.ErrBootChanged
	default:
		return domain.WriteUnknown, nil
	}
}

// ReadOutput reads output from the currently adopted daemon connection. The
// terminal's original boot binds spawn, not subsequent output reads.
func (d *Daemon) ReadOutput(ctx context.Context, req process.ReadOutputRequest) (domain.OutputChunk, error) {
	// Serve cached bytes even when the Workspace is offline. At the first
	// missing byte the caller resumes from the daemon's file.
	term := domain.Terminal{TenantID: req.TenantID, WorkspaceID: req.WorkspaceID, ID: req.TerminalID, CredentialID: req.CredentialID}
	if data := d.output.Read(ctx, term, req.Channel, req.Offset, int64(req.Limit)); data != nil {
		return domain.OutputChunk{Data: data, NextOffset: req.Offset + int64(len(data))}, nil
	}
	c, err := d.route(req.TenantID, req.WorkspaceID)
	if err != nil {
		return domain.OutputChunk{}, err
	}
	if c.credentialID != req.CredentialID {
		return domain.OutputChunk{}, process.ErrBootChanged
	}
	reply, err := c.call(ctx, &linkv1.Command{
		Kind: linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT, TerminalId: req.TerminalID.String(),
		StartSequence: c.assignment.StartSequence, Channel: channelToProto(req.Channel), Offset: req.Offset, Limit: req.Limit,
	})
	if err != nil {
		return domain.OutputChunk{}, err
	}
	if reply.GetStatus() == linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND {
		return domain.OutputChunk{}, public.ErrOutputLost
	}
	if reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		return domain.OutputChunk{}, fmt.Errorf("workspace link: read reply %s", reply.GetStatus())
	}
	data := reply.GetOutput()
	if int64(len(data)) > int64(req.Limit) || req.Offset > math.MaxInt64-int64(len(data)) {
		return domain.OutputChunk{}, errors.New("workspace link: invalid output reply length")
	}
	if len(data) > 0 {
		if err = c.checkOutputSource(ctx, term); err != nil {
			return domain.OutputChunk{}, err
		}
		// Cache failure does not invalidate already authorized bytes.
		_, _, _ = d.output.Append(ctx, term, req.Channel, req.Offset, data)
	}
	return domain.OutputChunk{Data: data, NextOffset: req.Offset + int64(len(data))}, nil
}

func (d *Daemon) route(tenantID uuid.UUID, workspaceID public.WorkspaceID) (*serverConn, error) {
	if d.registry == nil {
		return nil, process.ErrNotConnected
	}
	c, ok := d.registry.current(workspaceID)
	if !ok || c.tenantID != tenantID || c.closed() {
		return nil, process.ErrNotConnected
	}
	return c, nil
}

func channelToProto(channel domain.Channel) linkv1.Channel {
	if channel == domain.ChannelStderr {
		return linkv1.Channel_CHANNEL_STDERR
	}
	return linkv1.Channel_CHANNEL_STDOUT
}

func channelFromProto(channel linkv1.Channel) (domain.Channel, error) {
	switch channel {
	case linkv1.Channel_CHANNEL_STDOUT:
		return domain.ChannelStdout, nil
	case linkv1.Channel_CHANNEL_STDERR:
		return domain.ChannelStderr, nil
	default:
		return "", errors.New("workspace link: unknown output channel")
	}
}
