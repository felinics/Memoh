package connection

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// MachineRouteCurrent requires both an active credential for this Workspace
// and the latest accepted Hello. Redis may have lost both route keys.
func (s *Service) MachineRouteCurrent(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r shared.Route) (bool, error) {
	assignment := Assignment{
		Identity:      Identity{TenantID: tenant, WorkspaceID: workspace},
		StartSequence: r.Start,
		Epoch:         r.Epoch,
	}
	err := s.CheckMachineInput(ctx, assignment, r.Credential)
	if errors.Is(err, public.ErrWorkspaceOffline) {
		return false, nil
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		switch ae.Code {
		case public.CodeCredentialRevoked, public.CodeWorkspaceMismatch, public.CodeNotFound, public.CodeSuperseded:
			return false, nil
		}
	}
	return err == nil, err
}
