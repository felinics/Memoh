package workspace

import (
	"context"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var _ sessionpub.ACPBridge = (*Module)(nil)

// OpenACP verifies active tenant membership and workspace registration before opening an ACP stdio bridge on the connected daemon.
func (m *Module) OpenACP(ctx context.Context, req sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
	if m == nil || m.link == nil || m.processes == nil || m.processes.Base == nil {
		return nil, public.ErrWorkspaceOffline
	}
	if req.TenantID == uuid.Nil() || req.ActorID == uuid.Nil() || req.WorkspaceID.IsZero() {
		return nil, shared.Forbidden()
	}
	base := m.processes.Base
	if err := base.Enabled(ctx, req.TenantID); err != nil {
		return nil, err
	}
	access := shared.ForwardAccess{Tenant: req.TenantID, Principal: req.ActorID}
	if err := base.AccessTx(ctx, req.TenantID, func(txCtx context.Context, tx db.Tx) error {
		_, err := base.ClientWorkspaceAccess(txCtx, tx, req.WorkspaceID, &access)
		return err
	}); err != nil {
		return nil, err
	}
	return m.link.OpenACP(ctx, req)
}
