package transport

import (
	"context"
	"errors"
	"io/fs"

	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func (h *Handler) RegisterMachine(ctx context.Context, req *workspacev1.RegisterMachineRequest) (*workspacev1.RegisterMachineResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	ownerScope, err := fromProtoOwnerScope(req.GetOwnerScope(), true, "owner_scope")
	if err != nil {
		return nil, err
	}
	workspace, err := h.svc.RegisterMachine(ctx, registry.RegisterMachineInput{
		TenantID:   ac.TenantID,
		Name:       req.GetName(),
		OwnerScope: ownerScope,
	})
	if err != nil {
		return nil, err
	}
	return &workspacev1.RegisterMachineResponse{Workspace: toProtoWorkspace(workspace)}, nil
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

func invalidID(field string) error {
	return apperr.FieldError(public.CodeInvalidInput, "invalid typed ID", field, apperr.ViolationInvalidSyntax, "must be a valid typed ID")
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

func (h *Handler) TransferWorkspaceScope(ctx context.Context, req *workspacev1.TransferWorkspaceScopeRequest) (*workspacev1.TransferWorkspaceScopeResponse, error) {
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	targetScope, err := fromProtoOwnerScope(req.GetTargetScope(), false, "target_scope")
	if err != nil {
		return nil, err
	}
	item, err := h.svc.TransferWorkspaceScope(ctx, registry.TransferWorkspaceScopeInput{
		WorkspaceID: id,
		TargetScope: targetScope,
	})
	if err != nil {
		return nil, err
	}
	return &workspacev1.TransferWorkspaceScopeResponse{Workspace: toProtoWorkspace(item)}, nil
}

// BrowseDirectory lists subdirectories on an online workspace with file access.
func (h *Handler) BrowseDirectory(ctx context.Context, req *workspacev1.BrowseDirectoryRequest) (*workspacev1.BrowseDirectoryResponse, error) {
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	browser, ok := h.processes.(spi.DirectoryBrowser)
	if !ok {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeProtocolUnsupported, "directory browsing is unavailable")
	}
	listing, err := browser.BrowseDirectory(ctx, id, req.GetPath())
	if err != nil {
		return nil, browseError(err)
	}
	entries := make([]*workspacev1.DirectoryEntry, len(listing.Entries))
	for i, entry := range listing.Entries {
		entries[i] = &workspacev1.DirectoryEntry{
			Name:  entry.Name,
			Path:  entry.Path,
			IsDir: entry.IsDir,
		}
	}
	return &workspacev1.BrowseDirectoryResponse{
		ResolvedPath: listing.ResolvedPath,
		ParentPath:   listing.ParentPath,
		Entries:      entries,
		Truncated:    listing.Truncated,
	}, nil
}

func browseError(err error) error {
	switch {
	case errors.Is(err, fs.ErrInvalid):
		return apperr.FieldError(public.CodeInvalidInput, "invalid directory path", "path", apperr.ViolationInvalidFormat, "path must be valid UTF-8 without NUL")
	case errors.Is(err, fs.ErrNotExist):
		return apperr.New(apperr.KindNotFound, public.CodeNotFound, "directory not found")
	case errors.Is(err, fs.ErrPermission):
		return apperr.New(apperr.KindPermissionDenied, public.CodeAccessRevoked, "directory access denied")
	default:
		return rpcError(err)
	}
}

// ListWorkspaceScripts returns detected builtin executors and registered custom scripts.
func (h *Handler) ListWorkspaceScripts(ctx context.Context, req *workspacev1.ListWorkspaceScriptsRequest) (*workspacev1.ListWorkspaceScriptsResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	cat, err := h.svc.ListWorkspaceScripts(ctx, ac.TenantID, id)
	if err != nil {
		return nil, err
	}
	return &workspacev1.ListWorkspaceScriptsResponse{
		BuiltinExecutors: cat.BuiltinExecutors,
		Items:            toProtoWorkspaceScripts(cat.CustomScripts),
	}, nil
}

// UpsertWorkspaceScript registers or updates a derived custom script for a workspace.
func (h *Handler) UpsertWorkspaceScript(ctx context.Context, req *workspacev1.UpsertWorkspaceScriptRequest) (*workspacev1.UpsertWorkspaceScriptResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	saved, err := h.svc.UpsertWorkspaceScript(ctx, registry.UpsertScriptInput{
		TenantID:     ac.TenantID,
		WorkspaceID:  id,
		Name:         req.GetName(),
		BaseExecutor: req.GetBaseExecutor(),
		Script:       req.GetScript(),
		Description:  req.GetDescription(),
		CreateOnly:   req.GetCreateOnly(),
		UpdateOnly:   req.GetUpdateOnly(),
	})
	if err != nil {
		return nil, err
	}
	return &workspacev1.UpsertWorkspaceScriptResponse{
		Script: toProtoWorkspaceScript(saved),
	}, nil
}

// DeleteWorkspaceScript removes a derived custom script from a workspace.
func (h *Handler) DeleteWorkspaceScript(ctx context.Context, req *workspacev1.DeleteWorkspaceScriptRequest) (*workspacev1.DeleteWorkspaceScriptResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	if err := h.svc.DeleteWorkspaceScript(ctx, ac.TenantID, id, req.GetName()); err != nil {
		return nil, err
	}
	return &workspacev1.DeleteWorkspaceScriptResponse{}, nil
}

// RefreshWorkspaceExecutors asks an online workspace daemon to re-probe builtin executors.
func (h *Handler) RefreshWorkspaceExecutors(ctx context.Context, req *workspacev1.RefreshWorkspaceExecutorsRequest) (*workspacev1.RefreshWorkspaceExecutorsResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	cat, err := h.svc.RefreshWorkspaceExecutors(ctx, ac.TenantID, id)
	if err != nil {
		return nil, err
	}
	return &workspacev1.RefreshWorkspaceExecutorsResponse{
		BuiltinExecutors: cat.BuiltinExecutors,
		Items:            toProtoWorkspaceScripts(cat.CustomScripts),
	}, nil
}

func toProtoWorkspaceScript(s domain.WorkspaceScript) *workspacev1.WorkspaceScript {
	return &workspacev1.WorkspaceScript{
		Name:         s.Name,
		BaseExecutor: s.BaseExecutor,
		Script:       s.Script,
		Description:  s.Description,
		CreatedAt:    timestamppb.New(s.CreatedAt),
		UpdatedAt:    timestamppb.New(s.UpdatedAt),
	}
}

func toProtoWorkspaceScripts(list []domain.WorkspaceScript) []*workspacev1.WorkspaceScript {
	if len(list) == 0 {
		return nil
	}
	out := make([]*workspacev1.WorkspaceScript, len(list))
	for i, s := range list {
		out[i] = toProtoWorkspaceScript(s)
	}
	return out
}
