package workspace

import (
	"context"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	linktransport "github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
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
	var reg domain.Registration
	if err := base.AccessTx(ctx, req.TenantID, func(txCtx context.Context, tx db.Tx) error {
		var accessErr error
		reg, accessErr = base.ClientWorkspaceAccess(txCtx, tx, req.WorkspaceID, &access)
		return accessErr
	}); err != nil {
		return nil, err
	}
	return m.link.OpenACPWithTool(ctx, req, m.mintACPToolOptions(ctx, req, reg.AccessRevision))
}

func (m *Module) mintACPToolOptions(ctx context.Context, req sessionpub.ACPOpenRequest, accessRevision int64) linktransport.ACPToolOptions {
	if req.SessionID.IsZero() || !m.processes.ToolsEnabled() {
		return linktransport.ACPToolOptions{}
	}
	target, err := m.link.ActiveACPTarget(req.TenantID, req.WorkspaceID)
	if err != nil || !target.SupportsCLI {
		return linktransport.ACPToolOptions{}
	}
	grant, err := m.processes.OpenACPToolGrant(ctx, process.ACPToolGrantInput{
		TenantID:        req.TenantID,
		ActorID:         req.ActorID,
		WorkspaceID:     req.WorkspaceID,
		SessionID:       req.SessionID,
		WorkingDir:      req.Directory,
		CredentialID:    target.CredentialID,
		BootSequence:    target.BootSequence,
		ConnectionEpoch: target.ConnectionEpoch,
		AccessRevision:  accessRevision,
	})
	if err != nil || len(grant.Proof) == 0 {
		return linktransport.ACPToolOptions{}
	}
	return linktransport.ACPToolOptions{
		ExecutionID:    grant.ExecutionID.String(),
		ToolCredential: grant.Proof,
		OnClose:        grant.Release,
	}
}
