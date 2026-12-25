// Package transport implements customer ConnectRPC handlers.
package transport

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var (
	_ workspacev1connect.WorkspaceServiceHandler = (*Handler)(nil)
	_ workspacev1connect.ProcessServiceHandler   = (*Handler)(nil)
)

type (
	Service interface {
		registryService
		processService
		viewerService
	}
	registryService interface {
		SetWorkspaceAccess(context.Context, domain.AccessInput) error
		ChangeWorkspace(context.Context, public.WorkspaceID, domain.Change, string) (domain.WorkspaceInfo, error)
		CreateWorkspace(context.Context, domain.CreateWorkspaceInput) (domain.WorkspaceInfo, error)
		GetWorkspace(context.Context, domain.GetWorkspaceInput) (domain.WorkspaceInfo, error)
		ListWorkspaces(context.Context, int32, string) (pagination.PageResult[domain.WorkspaceInfo], error)
		IssueCredential(context.Context, domain.IssueCredentialInput) (domain.IssuedWorkspaceCredential, error)
		GetCredential(context.Context, domain.GetCredentialInput) (domain.WorkspaceCredential, error)
		RevokeCredential(context.Context, domain.RevokeCredentialInput) (domain.WorkspaceCredential, error)
	}
	processService interface {
		SpawnProcess(context.Context, public.WorkspaceID, public.CommandSpec) (domain.Terminal, error)
		LookupProcess(context.Context, public.WorkspaceID, public.ProcessRef) (domain.Terminal, error)
		KillProcess(context.Context, domain.Terminal) (domain.Terminal, error)
		ReadProcessOutput(context.Context, domain.Terminal, public.Stream, int64, int64) (public.Output, error)
		ProcessInput(context.Context, domain.Terminal, []byte, bool) (domain.WriteOutcome, error)
	}
	viewerService interface {
		UpdateProcessViewer(context.Context, domain.Terminal, domain.UpdateViewerInput) error
		ReadProcessViewer(context.Context, domain.Terminal, uint64) (domain.ViewerFrame, error)
	}
	Handler struct{ svc Service }
)

func NewHandler(svc Service) *Handler { return &Handler{svc: svc} }

func (h *Handler) RegisterPublic(publicReg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if publicReg == nil {
		return
	}
	ws := workspacev1.File_memoh_workspace_v1_workspace_proto.Services().ByName("WorkspaceService")
	publicReg.MountRouter(router, ws, func(srv *connect.Server) { workspacev1connect.RegisterWorkspaceServiceHandler(srv, h) })
	ps := workspacev1.File_memoh_workspace_v1_process_proto.Services().ByName("ProcessService")
	publicReg.MountRouter(router, ps, func(srv *connect.Server) { workspacev1connect.RegisterProcessServiceHandler(srv, h) })
}

func toProtoWorkspace(workspace domain.WorkspaceInfo) *workspacev1.Workspace {
	env := workspace.Environment
	return &workspacev1.Workspace{
		Id: workspace.ID.String(), Name: workspace.Name, CreatedAt: timestamppb.New(workspace.CreatedAt),
		Kind: string(workspace.Provider), Ownership: workspace.Ownership(), Lifecycle: string(workspace.Lifecycle),
		Environment: &workspacev1.Environment{
			Availability: string(env.Availability), Os: env.OS, Arch: env.Arch,
			Files: env.Files, Process: env.Process, Pty: env.PTY,
		},
	}
}

func toProtoProcess(terminal domain.Terminal) *workspacev1.Process {
	out := &workspacev1.Process{Ref: string(terminal.Ref), WorkspaceId: terminal.WorkspaceID.String(), KillRequested: terminal.KillRequested, CreatedAt: timestamppb.New(terminal.CreatedAt), PtySize: toSize(terminal.PTY)}
	if terminal.AccessRevokedAt != nil {
		out.AccessRevokedAt = timestamppb.New(*terminal.AccessRevokedAt)
	}
	if terminal.Result != nil {
		result := string(terminal.Result.Result)
		out.Result = &result
		out.ExitCode = terminal.Result.ExitCode
		out.Signal = terminal.Result.Signal
		out.FailureReason = terminal.Result.FailureReason
		out.StdoutOffset = terminal.Result.StdoutOffset
		out.StderrOffset = terminal.Result.StderrOffset
		out.OutputMayBeIncomplete = terminal.Result.OutputMayBeIncomplete
	}
	return out
}

func toProtoCredential(credential domain.WorkspaceCredential) *workspacev1.WorkspaceCredential {
	out := &workspacev1.WorkspaceCredential{
		Id: credential.ID.String(), WorkspaceId: credential.WorkspaceID.String(),
		TokenPrefix: credential.TokenPrefix, CreatedAt: timestamppb.New(credential.CreatedAt),
	}
	if credential.RevokedAt != nil {
		out.RevokedAt = timestamppb.New(*credential.RevokedAt)
	}
	return out
}

func fromSize(size *workspacev1.TerminalSize) domain.PTYSize {
	return domain.PTYSize{Rows: size.GetRows(), Cols: size.GetCols()}
}

func toSize(size domain.PTYSize) *workspacev1.TerminalSize {
	if !size.Valid() {
		return nil
	}
	return &workspacev1.TerminalSize{Rows: size.Rows, Cols: size.Cols}
}
