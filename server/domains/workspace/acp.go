package workspace

import (
	"context"
	"errors"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	linktransport "github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

var (
	_ sessionpub.ACPBridge                     = (*Module)(nil)
	_ sessionpub.ACPEnvironmentDirectory       = (*Module)(nil)
	_ sessionpub.MemberACPEnvironmentDirectory = (*Module)(nil)
)

// ListACPEnvironments lists registered tenant workspaces visible to the authenticated caller
// along with their current online status and ACP support capability.
func (m *Module) ListACPEnvironments(ctx context.Context) ([]sessionpub.ACPEnvironmentSummary, error) {
	if m == nil || m.registry == nil {
		return []sessionpub.ACPEnvironmentSummary{}, nil
	}
	return m.collectACPEnvironments(ctx, func(pageCtx context.Context, token string) (pagination.PageResult[domain.WorkspaceInfo], error) {
		return m.registry.ListWorkspaces(pageCtx, pagination.MaxPageSize, token)
	})
}

// ListMemberACPEnvironments lists registered tenant workspaces visible to an explicit
// verified tenant member (used by managed tool commands whose ctx carries a machine execution credential).
func (m *Module) ListMemberACPEnvironments(ctx context.Context, tenantID, memberID uuid.UUID) ([]sessionpub.ACPEnvironmentSummary, error) {
	if m == nil || m.registry == nil {
		return []sessionpub.ACPEnvironmentSummary{}, nil
	}
	return m.collectACPEnvironments(ctx, func(pageCtx context.Context, token string) (pagination.PageResult[domain.WorkspaceInfo], error) {
		return m.registry.ListMemberWorkspaces(pageCtx, tenantID, memberID, pagination.MaxPageSize, token)
	})
}

func (m *Module) collectACPEnvironments(
	ctx context.Context,
	fetch func(context.Context, string) (pagination.PageResult[domain.WorkspaceInfo], error),
) ([]sessionpub.ACPEnvironmentSummary, error) {
	var out []sessionpub.ACPEnvironmentSummary
	token := ""
	for range 5 {
		page, err := fetch(ctx, token)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			if item.Lifecycle != domain.Registered {
				continue
			}
			online := item.Environment.Availability == public.Online
			supportsACP := online && item.SupportsACP
			if m.link != nil {
				_, targetErr := m.link.ActiveACPTarget(item.TenantID, item.ID)
				switch {
				case targetErr == nil:
					online = true
					supportsACP = true
				case errors.Is(targetErr, public.ErrUnsupported):
					supportsACP = false
				case errors.Is(targetErr, public.ErrWorkspaceOffline):
					// Keep discovery result when forwarded across connector nodes.
				}
			}
			out = append(out, sessionpub.ACPEnvironmentSummary{
				WorkspaceID: item.ID,
				Name:        item.Name,
				Online:      online,
				SupportsACP: supportsACP,
			})
		}
		if page.NextPageToken == "" {
			break
		}
		token = page.NextPageToken
	}
	return out, nil
}

// OpenACP verifies active tenant membership and workspace registration before opening an ACP stdio bridge on the connected daemon.
func (m *Module) OpenACP(ctx context.Context, req sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
	if !m.canOpenACP() {
		return nil, public.ErrWorkspaceOffline
	}
	if req.TenantID == uuid.Nil() || req.ActorID == uuid.Nil() || req.WorkspaceID.IsZero() {
		return nil, shared.Forbidden()
	}
	caller, err := stdioCaller(ctx, req)
	if err != nil {
		return nil, err
	}
	reg, err := m.processes.ActiveRegistration(ctx, req.TenantID, req.WorkspaceID, caller)
	if err != nil {
		return nil, err
	}
	access := shared.ForwardAccess{Tenant: req.TenantID, Principal: req.ActorID, Scope: caller, Revision: reg.AccessRevision}
	if m.link != nil {
		_, targetErr := m.link.ActiveACPTarget(req.TenantID, req.WorkspaceID)
		if !errors.Is(targetErr, public.ErrWorkspaceOffline) {
			// The workspace is attached locally (either ACP-ready or explicitly unsupported).
			// Never fall back to remote forwarding once local dispatch is chosen, because a
			// post-write disconnect could otherwise re-execute the ACP command on another holder.
			opts := m.mintACPToolOptions(ctx, req, reg.AccessRevision)
			opts.Access = access
			return m.link.OpenACPWithTool(ctx, req, opts)
		}
	}
	if !m.canForwardACP(req) {
		return nil, public.ErrWorkspaceOffline
	}
	return m.portalRoutes.OpenACP(ctx, req, access)
}

func (m *Module) canOpenACP() bool {
	if m == nil || m.processes == nil || m.processes.Base == nil {
		return false
	}
	return m.link != nil || (m.portalRoutes != nil && m.portalRoutes.Forwarding())
}

func (m *Module) canForwardACP(req sessionpub.ACPOpenRequest) bool {
	return req.SessionID.IsZero() && m.portalRoutes != nil && m.portalRoutes.Forwarding()
}

// A worker has no login. ToolService verifies the execution and supplies its
// original member; a direct customer must also hold the workspace grant.
func stdioCaller(ctx context.Context, req sessionpub.ACPOpenRequest) (domain.Caller, error) {
	ac, authenticated := authctx.FromContext(ctx)
	if !authenticated {
		return domain.Caller{MemberID: req.ActorID, Session: true}, nil
	}
	if ac.TenantID != req.TenantID || ac.TenantSuspended {
		return domain.Caller{}, shared.Forbidden()
	}
	if ac.Plane == authctx.PlaneMachine && ac.CredentialKind == authctx.CredentialMachine &&
		ac.ActorID != uuid.Nil() && ac.CredentialID == "tool:"+public.ExecutionIDFromUUID(ac.ActorID).String() &&
		len(ac.Permissions) == 1 && (ac.Permissions[0] == public.PermTool || ac.Permissions[0] == sessionpub.PermProvidersWrite) &&
		req.SessionID.IsZero() {
		return domain.Caller{MemberID: req.ActorID}, nil
	}
	if !ac.IsCustomerActor() || ac.ActorID != req.ActorID {
		return domain.Caller{}, shared.Forbidden()
	}
	if err := authctx.AuthorizeTenant(ctx, true, public.PermUse); err != nil {
		return domain.Caller{}, err
	}
	return domain.Caller{MemberID: ac.ActorID, Session: ac.Plane == authctx.PlaneCustomer}, nil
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
