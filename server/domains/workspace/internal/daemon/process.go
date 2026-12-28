package daemon

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// DispatchSpawn chooses exactly one claim path using the pre-registration boot.
// Neither a new socket nor a failed claim can change that choice.
func (d *Client) DispatchSpawn(boot process.Boot, local func() error, forward func(process.ForwardSpawn) error) error {
	target := boot.Route()
	if !target.Valid() {
		return process.ErrNotSent
	}
	if target.Holder == uuid.Nil() {
		if d.registry == nil {
			return process.ErrNotSent
		}
		return local()
	}
	if d.remote == nil {
		return process.ErrNotSent
	}
	return forward(func(ctx context.Context, id public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
		return d.remote.ForwardSpawn(ctx, target, id, job)
	})
}

// Spawn sends a locally claimed command only on its original connection.
func (d *Client) Spawn(ctx context.Context, req process.SpawnRequest) error {
	target := shared.Route{Credential: req.CredentialID, Start: req.BootSequence, Epoch: req.Epoch}
	dest, err := d.bound(req.TenantID, req.WorkspaceID, target)
	if err != nil {
		return process.ErrNotSent
	}
	return dest.peer.Spawn(ctx, req)
}

// Kill attempts delivery of a stop request once without retrying.
func (d *Client) Kill(ctx context.Context, req process.KillRequest) error {
	if req.HasClientAccess() {
		_, ok := req.ClientAccess()
		if _, login := authctx.FromContext(ctx); login || !ok || ctx.Err() != nil {
			return shared.Forbidden()
		}
	}
	dest, err := d.liveRun(ctx, req.TenantID, req.WorkspaceID, req.CredentialID, req.BootSequence)
	if err != nil {
		return err
	}
	if dest.peer != nil {
		return dest.peer.Kill(ctx, req.ExecutionID, req.BootSequence)
	}
	return dest.remote.Kill(ctx, dest.route, req)
}

// WriteStdin makes one attempt to write input without retrying.
func (d *Client) WriteStdin(ctx context.Context, req process.WriteRequest) (domain.WriteOutcome, error) {
	dest, err := d.liveRun(ctx, req.TenantID, req.WorkspaceID, req.CredentialID, req.BootSequence)
	if err != nil {
		return "", err
	}
	if dest.peer != nil {
		return dest.peer.WriteStdin(ctx, req)
	}
	return dest.remote.WriteStdin(ctx, dest.route, req)
}

// ReadOutput fetches one slice directly from the active daemon boot's ring buffer.
func (d *Client) ReadOutput(ctx context.Context, req process.ReadOutputRequest) (domain.OutputChunk, error) {
	if req.HasClientAccess() {
		_, ok := req.ClientAccess()
		if _, login := authctx.FromContext(ctx); login || !ok || ctx.Err() != nil {
			return domain.OutputChunk{}, shared.Forbidden()
		}
	}
	dest, err := d.liveRun(ctx, req.TenantID, req.WorkspaceID, req.CredentialID, req.BootSequence)
	if err != nil {
		return domain.OutputChunk{}, err
	}
	if dest.peer != nil {
		return dest.peer.ReadOutput(ctx, req)
	}
	return dest.remote.ReadOutput(ctx, dest.route, req)
}

func (d *Client) liveRun(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID, credential domain.CredentialID, start uint64) (destination, error) {
	dest, err := d.resolve(ctx, tenant, id)
	if err != nil {
		return destination{}, err
	}
	if !dest.route.MatchesRun(credential, start) {
		return destination{}, process.ErrBootChanged
	}
	return dest, nil
}
