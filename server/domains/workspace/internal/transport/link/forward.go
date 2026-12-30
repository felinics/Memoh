package link

import (
	"context"
	"errors"
	"time"
	"uuid"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// HolderReceiver is the local end of a forwarded delivery. Holder identifies
// this process independently of the routing hint supplied by the sender.
type HolderReceiver struct {
	Keyring    *crypto.Keyring
	Holder     uuid.UUID
	Daemon     *daemon.Client
	Executions *process.Service
}

// ForwardSpawn claims one execution in Redis before sending on the selected socket.
func (r HolderReceiver) ForwardSpawn(ctx context.Context, target shared.Route, workspaceID public.WorkspaceID, wire *forwardingv1.ForwardSpawnRequest) error {
	job, err := openSpawn(r.Keyring, target, workspaceID, wire)
	if err != nil {
		return err
	}
	defer clear(job.Command.ToolProof)
	c, err := r.connection(target, job.TenantID, workspaceID)
	if err != nil {
		return err
	}
	expires := time.UnixMilli(job.ExpiresAt)
	remaining := expires.Sub(clockNow(r.Executions.Base))
	if remaining <= 0 {
		return process.ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	req, err := r.Executions.PrepareForwardedSpawn(ctx, job, workspaceID, target, process.Boot{SupportsExec: c.caps.SupportsExec, SupportsPTY: c.caps.SupportsPTY})
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return process.ErrNotSent
	}
	req.ClientStart = job.ClientStart
	err = c.spawn(ctx, req, spawnCaller(req, target))
	if err != nil && !errors.Is(err, public.ErrStartFailed) {
		return err
	}
	current, checkErr := r.connection(target, req.TenantID, workspaceID)
	if checkErr != nil || current != c || ctx.Err() != nil || !clockNow(r.Executions.Base).Before(expires) {
		return public.ErrOutcomeUnknown
	}
	if err == nil {
		r.Executions.ConfirmStarted(ctx, process.TerminalRecord{
			State: process.TerminalDispatched,
			ID:    req.ExecutionID, TenantID: req.TenantID, WorkspaceID: workspaceID, CredentialID: target.Credential, BootSequence: target.Start, SpawnMayHaveBeenSent: true,
		}, target)
	}
	return err
}

func (c *serverConn) forwardRoute(node uuid.UUID) shared.Route {
	r := c.entry.Route()
	r.Holder = node
	return r
}

func (r HolderReceiver) connection(target shared.Route, tenant uuid.UUID, workspaceID public.WorkspaceID) (*serverConn, error) {
	if r.Holder == uuid.Nil() || r.Daemon == nil || r.Executions == nil {
		return nil, errNotConfigured
	}
	if target.Holder != r.Holder || !target.ValidForward() {
		return nil, process.ErrNotConnected
	}
	peer, err := r.Daemon.LocalPeer(tenant, workspaceID)
	c, ok := peer.(*serverConn)
	if err != nil || !ok || target != c.forwardRoute(r.Holder) || c.service.connections.Base != r.Executions.Base {
		return nil, process.ErrNotConnected
	}
	return c, nil
}
