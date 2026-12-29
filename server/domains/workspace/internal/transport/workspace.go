package transport

import (
	"context"
	"errors"
	"io/fs"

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
	workspace, err := h.svc.RegisterMachine(ctx, registry.RegisterMachineInput{TenantID: ac.TenantID, Name: req.GetName()})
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
