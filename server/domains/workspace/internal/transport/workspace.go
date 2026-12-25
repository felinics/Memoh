package transport

import (
	"context"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func (h *Handler) CreateWorkspace(ctx context.Context, req *workspacev1.CreateWorkspaceRequest) (*workspacev1.CreateWorkspaceResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	ownership, err := fromProtoOwnership(req.GetOwnership())
	if err != nil {
		return nil, err
	}
	workspace, err := h.svc.CreateWorkspace(ctx, registry.CreateWorkspaceInput{TenantID: ac.TenantID, Name: req.GetName(), Ownership: ownership})
	if err != nil {
		return nil, err
	}
	return &workspacev1.CreateWorkspaceResponse{Workspace: toProtoWorkspace(workspace)}, nil
}

func (h *Handler) ListWorkspaces(ctx context.Context, req *workspacev1.ListWorkspacesRequest) (*workspacev1.ListWorkspacesResponse, error) {
	page, err := h.svc.ListWorkspaces(ctx, req.GetPageSize(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	items := make([]*workspacev1.Workspace, len(page.Items))
	for i, item := range page.Items {
		items[i] = toProtoWorkspace(item)
	}
	return &workspacev1.ListWorkspacesResponse{Items: items, NextPageToken: page.NextPageToken, PrevPageToken: page.PrevPageToken}, nil
}

func (h *Handler) GetWorkspace(ctx context.Context, req *workspacev1.GetWorkspaceRequest) (*workspacev1.GetWorkspaceResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	workspaceID, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	workspace, err := h.svc.GetWorkspace(ctx, registry.GetWorkspaceInput{TenantID: ac.TenantID, WorkspaceID: workspaceID})
	if err != nil {
		return nil, err
	}
	return &workspacev1.GetWorkspaceResponse{Workspace: toProtoWorkspace(workspace)}, nil
}

func (h *Handler) IssueWorkspaceCredential(ctx context.Context, req *workspacev1.IssueWorkspaceCredentialRequest) (*workspacev1.IssueWorkspaceCredentialResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	workspaceID, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	issued, err := h.svc.IssueCredential(ctx, credential.IssueCredentialInput{TenantID: ac.TenantID, WorkspaceID: workspaceID})
	if err != nil {
		return nil, err
	}
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		info.ResponseHeader().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	}
	return &workspacev1.IssueWorkspaceCredentialResponse{Credential: toProtoCredential(issued.Credential), Token: issued.Token}, nil
}

func (h *Handler) GetWorkspaceCredential(ctx context.Context, req *workspacev1.GetWorkspaceCredentialRequest) (*workspacev1.GetWorkspaceCredentialResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	workspaceID, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	cred, err := h.svc.GetCredential(ctx, credential.GetCredentialInput{TenantID: ac.TenantID, WorkspaceID: workspaceID})
	if err != nil {
		return nil, err
	}
	return &workspacev1.GetWorkspaceCredentialResponse{Credential: toProtoCredential(cred)}, nil
}

func (h *Handler) RevokeWorkspaceCredential(ctx context.Context, req *workspacev1.RevokeWorkspaceCredentialRequest) (*workspacev1.RevokeWorkspaceCredentialResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	credentialID, err := domain.ParseCredentialID(req.GetCredentialId())
	if err != nil {
		return nil, invalidID("credential_id")
	}
	cred, err := h.svc.RevokeCredential(ctx, credential.RevokeCredentialInput{TenantID: ac.TenantID, CredentialID: credentialID})
	if err != nil {
		return nil, err
	}
	return &workspacev1.RevokeWorkspaceCredentialResponse{Credential: toProtoCredential(cred)}, nil
}

func invalidID(field string) error {
	return apperr.FieldError(public.CodeInvalidInput, "invalid typed ID", field, apperr.ViolationInvalidSyntax, "must be a valid typed ID")
}

func (h *Handler) SetWorkspaceAccess(ctx context.Context, req *workspacev1.SetWorkspaceAccessRequest) (*workspacev1.SetWorkspaceAccessResponse, error) {
	if _, err := authctx.RequireTenant(ctx); err != nil {
		return nil, err
	}
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	user, err := iampub.ParseUserID(req.GetUserId())
	if err != nil {
		return nil, invalidID("user_id")
	}
	access, err := fromProtoAccessLevel(req.GetAccess())
	if err != nil {
		return nil, err
	}
	if err = h.svc.SetWorkspaceAccess(ctx, registry.AccessInput{WorkspaceID: id, User: user.UUID(), Access: access}); err != nil {
		return nil, err
	}
	return &workspacev1.SetWorkspaceAccessResponse{}, nil
}

func (h *Handler) changeWorkspace(ctx context.Context, raw string, change domain.Change, name string) (domain.WorkspaceInfo, error) {
	id, err := public.ParseWorkspaceID(raw)
	if err != nil {
		return domain.WorkspaceInfo{}, invalidID("workspace_id")
	}
	return h.svc.ChangeWorkspace(ctx, id, change, name)
}

func (h *Handler) RenameWorkspace(ctx context.Context, req *workspacev1.RenameWorkspaceRequest) (*workspacev1.RenameWorkspaceResponse, error) {
	item, err := h.changeWorkspace(ctx, req.GetWorkspaceId(), domain.Rename, req.GetName())
	if err != nil {
		return nil, err
	}
	return &workspacev1.RenameWorkspaceResponse{Workspace: toProtoWorkspace(item)}, nil
}

func (h *Handler) DisableWorkspace(ctx context.Context, req *workspacev1.DisableWorkspaceRequest) (*workspacev1.DisableWorkspaceResponse, error) {
	item, err := h.changeWorkspace(ctx, req.GetWorkspaceId(), domain.Disable, "")
	if err != nil {
		return nil, err
	}
	return &workspacev1.DisableWorkspaceResponse{Workspace: toProtoWorkspace(item)}, nil
}

func (h *Handler) EnableWorkspace(ctx context.Context, req *workspacev1.EnableWorkspaceRequest) (*workspacev1.EnableWorkspaceResponse, error) {
	item, err := h.changeWorkspace(ctx, req.GetWorkspaceId(), domain.Enable, "")
	if err != nil {
		return nil, err
	}
	return &workspacev1.EnableWorkspaceResponse{Workspace: toProtoWorkspace(item)}, nil
}

func (h *Handler) DeleteWorkspace(ctx context.Context, req *workspacev1.DeleteWorkspaceRequest) (*workspacev1.DeleteWorkspaceResponse, error) {
	_, err := h.changeWorkspace(ctx, req.GetWorkspaceId(), domain.Delete, "")
	if err != nil {
		return nil, err
	}
	return &workspacev1.DeleteWorkspaceResponse{}, nil
}
