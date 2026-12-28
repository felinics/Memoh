package clientops

import (
	"context"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// WorkspaceCapabilities observes a binding, not a pending action. No dispatch
// is claimed and none of the returned hints authorize a later operation.
func (h *Handler) WorkspaceCapabilities(ctx context.Context, req sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
	var empty sessionpub.WorkspaceCapabilities
	ctx, cancel, err := h.begin(ctx, req.Valid())
	if err != nil {
		return empty, err
	}
	defer cancel()
	actor, check, err := h.authority.ResolveBinding(ctx, req)
	verify, err := h.guard(actor, check, err)
	if err != nil {
		return empty, err
	}
	access := shared.ForwardAccess{Tenant: req.TenantID, Principal: actor}
	if err = h.authorize(ctx, req.WorkspaceID, &access); err != nil {
		return empty, err
	}
	if err = verify(ctx); err != nil {
		return empty, err
	}
	target, err := h.files.ClientMachine(ctx, req.WorkspaceID, access)
	if err != nil {
		return empty, err
	}
	if target.Workspace != req.WorkspaceID || target.Tenant != req.TenantID || target.Environment.Availability != public.Online {
		return empty, public.ErrWorkspaceOffline
	}
	if err = h.checkTarget(ctx, target, access); err != nil {
		return empty, err
	}
	if err = verify(ctx); err != nil {
		return empty, err
	}
	return capabilities(target.Environment), nil
}

// Check membership and registration before probing any connection.
func (h *Handler) authorize(ctx context.Context, workspace public.WorkspaceID, access *shared.ForwardAccess) error {
	if h.files == nil || h.base == nil {
		return public.ErrUnsupported
	}
	base := h.base
	if err := base.Enabled(ctx, access.Tenant); err != nil {
		return err
	}
	err := base.AccessTx(ctx, access.Tenant, func(c context.Context, tx db.Tx) error {
		_, err := base.ClientWorkspaceAccess(c, tx, workspace, access)
		return err
	})
	if err != nil {
		return err
	}
	return base.Enabled(ctx, access.Tenant)
}

// The probe may have waited on another holder. Verify the original member,
// registration and connection again before returning any capabilities.
func (h *Handler) checkTarget(ctx context.Context, target shared.Machine, access shared.ForwardAccess) error {
	base := h.base
	err := base.WithLockedActiveWorkspace(ctx, access.Tenant, target.Workspace, access.Scope, func(c context.Context, tx db.Tx, record domain.Registration) error {
		active, err := base.LockMachineTarget(c, tx, record, target, access)
		if err != nil {
			return err
		}
		if !active {
			return public.ErrWorkspaceOffline
		}
		return nil
	})
	if err != nil {
		return err
	}
	return base.Enabled(ctx, access.Tenant)
}

func capabilities(env public.EnvironmentInfo) sessionpub.WorkspaceCapabilities {
	canExec := process.SupportsAgentShell(env)
	return sessionpub.WorkspaceCapabilities{
		CanStart:      canExec,
		CanInspect:    env.Process && env.ProcessInspection,
		CanReadOutput: env.Process && env.OutputHistory,
		CanStop:       env.Process,
		CanWriteStdin: canExec,
		CanPatch:      env.Files,
	}
}
