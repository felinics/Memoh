// Package transport implements customer ConnectRPC handlers.
package transport

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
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
		SetWorkspaceAccess(context.Context, registry.AccessInput) error
		ChangeWorkspace(context.Context, public.WorkspaceID, domain.Change, string) (domain.WorkspaceInfo, error)
		CreateWorkspace(context.Context, registry.CreateWorkspaceInput) (domain.WorkspaceInfo, error)
		GetWorkspace(context.Context, registry.GetWorkspaceInput) (domain.WorkspaceInfo, error)
		ListWorkspaces(context.Context, int32, string) (pagination.PageResult[domain.WorkspaceInfo], error)
		IssueCredential(context.Context, credential.IssueCredentialInput) (domain.IssuedWorkspaceCredential, error)
		GetCredential(context.Context, credential.GetCredentialInput) (domain.WorkspaceCredential, error)
		RevokeCredential(context.Context, credential.RevokeCredentialInput) (domain.WorkspaceCredential, error)
	}
	processService interface {
		SpawnProcess(context.Context, public.WorkspaceID, public.CommandSpec) (domain.Terminal, error)
		LookupProcess(context.Context, public.WorkspaceID, public.ProcessRef) (domain.Terminal, error)
		KillProcess(context.Context, domain.Terminal) (domain.Terminal, error)
		ReadProcessOutput(context.Context, domain.Terminal, public.Stream, int64, int64) (public.Output, error)
		ProcessInput(context.Context, domain.Terminal, []byte, bool) (domain.WriteOutcome, error)
	}
	viewerService interface {
		UpdateProcessViewer(context.Context, domain.Terminal, process.UpdateViewerInput) error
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
		Kind: toProtoKind(workspace.Provider), Ownership: toProtoOwnership(workspace.Ownership()), Lifecycle: toProtoLifecycle(workspace.Lifecycle),
		Environment: &workspacev1.Environment{
			Availability: toProtoAvailability(env.Availability), Os: env.OS, Arch: env.Arch,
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
		result := toProtoProcessResult(terminal.Result.Result)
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

func toProtoCredential(cred domain.WorkspaceCredential) *workspacev1.WorkspaceCredential {
	out := &workspacev1.WorkspaceCredential{
		Id: cred.ID.String(), WorkspaceId: cred.WorkspaceID.String(),
		TokenPrefix: cred.TokenPrefix, CreatedAt: timestamppb.New(cred.CreatedAt),
	}
	if cred.RevokedAt != nil {
		out.RevokedAt = timestamppb.New(*cred.RevokedAt)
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

func toProtoKind(provider domain.Provider) workspacev1.WorkspaceKind {
	switch provider {
	case domain.UserMachine:
		return workspacev1.WorkspaceKind_WORKSPACE_KIND_USER_MACHINE
	case domain.Managed:
		return workspacev1.WorkspaceKind_WORKSPACE_KIND_MANAGED
	default:
		return workspacev1.WorkspaceKind_WORKSPACE_KIND_UNSPECIFIED
	}
}

func toProtoOwnership(ownership string) workspacev1.WorkspaceOwnership {
	switch ownership {
	case domain.Personal:
		return workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_PERSONAL
	case domain.Team:
		return workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT
	default:
		return workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_UNSPECIFIED
	}
}

func fromProtoOwnership(ownership workspacev1.WorkspaceOwnership) (string, error) {
	switch ownership {
	case workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_UNSPECIFIED:
		return "", nil
	case workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_PERSONAL:
		return domain.Personal, nil
	case workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT:
		return domain.Team, nil
	default:
		return "", apperr.FieldError(public.CodeInvalidInput, "invalid ownership", "ownership", apperr.ViolationInvalidEnum, "expected personal or tenant")
	}
}

func toProtoLifecycle(lifecycle domain.Lifecycle) workspacev1.WorkspaceLifecycle {
	switch lifecycle {
	case domain.Registered:
		return workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED
	case domain.Disabled:
		return workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_DISABLED
	case domain.Deleted:
		return workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_DELETED
	default:
		return workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_UNSPECIFIED
	}
}

func toProtoAvailability(avail public.Availability) workspacev1.EnvironmentAvailability {
	switch avail {
	case public.Online:
		return workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE
	case public.Offline:
		return workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE
	case public.UnknownAvailability:
		return workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_UNKNOWN
	default:
		return workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_UNSPECIFIED
	}
}

func fromProtoAccessLevel(level workspacev1.WorkspaceAccessLevel) (string, error) {
	switch level {
	case workspacev1.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ:
		return domain.ReadAccess, nil
	case workspacev1.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE:
		return domain.WriteAccess, nil
	case workspacev1.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_EXECUTE:
		return domain.ExecuteAccess, nil
	case workspacev1.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE_EXECUTE:
		return domain.WriteExecuteAccess, nil
	case workspacev1.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_NONE:
		return domain.NoAccess, nil
	case workspacev1.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_INHERIT:
		return domain.InheritAccess, nil
	default:
		return "", apperr.FieldError(public.CodeInvalidInput, "invalid access", "access", apperr.ViolationInvalidEnum, "expected none, inherit, read, write, execute or write_execute")
	}
}

func toProtoProcessResult(result domain.Result) workspacev1.ProcessResult {
	switch result {
	case domain.ResultExit:
		return workspacev1.ProcessResult_PROCESS_RESULT_EXIT
	case domain.ResultStartFailed:
		return workspacev1.ProcessResult_PROCESS_RESULT_START_FAILED
	case domain.ResultKill:
		return workspacev1.ProcessResult_PROCESS_RESULT_KILL
	case domain.ResultTimeout:
		return workspacev1.ProcessResult_PROCESS_RESULT_TIMEOUT
	case domain.ResultDied:
		return workspacev1.ProcessResult_PROCESS_RESULT_DIED
	case domain.ResultLost:
		return workspacev1.ProcessResult_PROCESS_RESULT_LOST
	case domain.ResultCanceled:
		return workspacev1.ProcessResult_PROCESS_RESULT_CANCELED
	default:
		return workspacev1.ProcessResult_PROCESS_RESULT_UNSPECIFIED
	}
}

func toProtoInputOutcome(outcome domain.WriteOutcome) workspacev1.InputOutcome {
	switch outcome {
	case domain.WriteOK:
		return workspacev1.InputOutcome_INPUT_OUTCOME_OK
	case domain.WriteFailed:
		return workspacev1.InputOutcome_INPUT_OUTCOME_FAILED
	case domain.WriteUnknown:
		return workspacev1.InputOutcome_INPUT_OUTCOME_UNKNOWN
	default:
		return workspacev1.InputOutcome_INPUT_OUTCOME_UNSPECIFIED
	}
}

func fromProtoOutputChannel(channel workspacev1.OutputChannel) (public.Stream, error) {
	switch channel {
	case workspacev1.OutputChannel_OUTPUT_CHANNEL_STDOUT:
		return public.StreamStdout, nil
	case workspacev1.OutputChannel_OUTPUT_CHANNEL_STDERR:
		return public.StreamStderr, nil
	default:
		return "", apperr.FieldError(public.CodeInvalidInput, "invalid output stream", "channel", apperr.ViolationInvalidEnum, "expected stdout or stderr")
	}
}
