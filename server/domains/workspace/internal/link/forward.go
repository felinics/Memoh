package link

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// SpawnReceiver is the local end of a forwarded delivery. Holder identifies
// this process independently of the routing hint supplied by the sender.
type SpawnReceiver struct {
	Holder    uuid.UUID
	Daemon    *Daemon
	Terminals *process.Service
}

// ForwardSpawn requires a trusted caller and the original sealed command. It is
// not an RPC handler. A route identifies a connection, not an authority to run
// commands. Never resolve it again to a different connection on a retry.
func (r SpawnReceiver) ForwardSpawn(ctx context.Context, target Route, workspaceID public.WorkspaceID, job shared.ForwardedSpawn) error {
	if r.Holder == uuid.Nil() || r.Daemon == nil || r.Terminals == nil {
		return errNotConfigured
	}
	if target.Holder != r.Holder {
		return process.ErrNotConnected
	}
	c, err := r.Daemon.route(job.TenantID, workspaceID)
	if err != nil {
		return err
	}
	if target.Credential != c.credentialID || target.Start != c.assignment.StartSequence || target.Epoch != c.assignment.Epoch {
		return process.ErrNotConnected
	}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(job.ExpiresAt))
	defer cancel()
	req, err := r.Terminals.PrepareForwardedSpawn(ctx, job, workspaceID, target, c.supportsPTY)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return process.ErrNotSent
	}
	return c.spawn(ctx, req)
}
