package transport

import (
	"context"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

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
