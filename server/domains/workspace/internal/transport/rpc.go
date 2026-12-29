// Package transport implements customer ConnectRPC handlers.
package transport

import (
	"context"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	// ToolRunProcedure is the canonical ConnectRPC procedure path for restricted terminal tool execution.
	ToolRunProcedure    = workspacev1connect.ToolServiceRunProcedure
	maxToolRequestBytes = 256 << 10
)

var (
	_ workspacev1connect.WorkspaceServiceHandler         = (*Handler)(nil)
	_ workspacev1connect.MachineCredentialServiceHandler = (*Handler)(nil)
	_ workspacev1connect.ExecutionServiceHandler         = (*Handler)(nil)
	_ workspacev1connect.ProcessControlServiceHandler    = (*Handler)(nil)
	_ workspacev1connect.ToolServiceHandler              = (*Handler)(nil)
)

type (
	Service interface {
		registryService
		executionService
		credentialService
	}
	registryService interface {
		ChangeWorkspace(context.Context, public.WorkspaceID, domain.Change, string) (domain.WorkspaceInfo, error)
		TransferWorkspaceScope(context.Context, registry.TransferWorkspaceScopeInput) (domain.WorkspaceInfo, error)
		RegisterMachine(context.Context, registry.RegisterMachineInput) (domain.WorkspaceInfo, error)
		GetWorkspace(context.Context, registry.GetWorkspaceInput) (domain.WorkspaceInfo, error)
		ListWorkspaces(context.Context, int32, string) (pagination.PageResult[domain.WorkspaceInfo], error)
		ListWorkspaceScripts(context.Context, uuid.UUID, public.WorkspaceID) (registry.ScriptCatalog, error)
		UpsertWorkspaceScript(context.Context, registry.UpsertScriptInput) (domain.WorkspaceScript, error)
		DeleteWorkspaceScript(context.Context, uuid.UUID, public.WorkspaceID, string) error
		RefreshWorkspaceExecutors(context.Context, uuid.UUID, public.WorkspaceID) (registry.ScriptCatalog, error)
	}
	executionService interface {
		ListExecutions(context.Context, public.WorkspaceID, int32, string) (pagination.PageResult[domain.ExecutionSummary], error)
		GetExecution(context.Context, public.WorkspaceID, string) (domain.ExecutionSummary, error)
	}
	credentialService interface {
		IssueCredential(context.Context, credential.IssueCredentialInput) (domain.IssuedWorkspaceCredential, error)
		GetCredential(context.Context, credential.GetCredentialInput) (domain.WorkspaceCredential, error)
		RevokeCredential(context.Context, credential.RevokeCredentialInput) (domain.WorkspaceCredential, error)
	}
)

type Handler struct {
	svc       Service
	processes spi.Processes
	toolAuth  ToolAuthorizer
	toolFiles ToolFileReader
	asks      op.ManagedAsks
}

func NewHandler(svc Service, processes spi.Processes) *Handler {
	return &Handler{svc: svc, processes: processes}
}

// SetToolAuthorizer configures the authorization check used by ToolService.Run.
func (h *Handler) SetToolAuthorizer(auth ToolAuthorizer) {
	h.toolAuth = auth
}

// SetToolFileReader configures bounded workspace file reads for managed CLI commands.
func (h *Handler) SetToolFileReader(reader ToolFileReader) {
	h.toolFiles = reader
}

// SetManagedAsks installs the optional session capability during assembly.
func (h *Handler) SetManagedAsks(asks op.ManagedAsks) {
	h.asks = asks
}

// ManagedAsksEnabled reports whether this host serves the optional command.
func (h *Handler) ManagedAsksEnabled() bool {
	return h != nil && h.asks != nil
}

func (h *Handler) RegisterPublic(publicReg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	h.RegisterBusiness(publicReg, router)
	h.RegisterStreams(publicReg, router)
}

// RegisterBusiness mounts registrations, credentials and execution summaries.
func (h *Handler) RegisterBusiness(publicReg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if publicReg == nil {
		return
	}
	workspaces := workspacev1.File_memoh_workspace_v1_workspace_proto.Services()
	publicReg.MountRouter(router, workspaces.ByName("WorkspaceService"), func(srv *connect.Server) {
		workspacev1connect.RegisterWorkspaceServiceHandler(srv, h)
	})
	publicReg.MountRouter(router, workspaces.ByName("MachineCredentialService"), func(srv *connect.Server) {
		workspacev1connect.RegisterMachineCredentialServiceHandler(srv, h)
	})
	executions := workspacev1.File_memoh_workspace_v1_execution_proto.Services()
	publicReg.MountRouter(router, executions.ByName("ExecutionService"), func(srv *connect.Server) {
		workspacev1connect.RegisterExecutionServiceHandler(srv, h)
	})
}

// RegisterStreams mounts process control and ToolService on connection hosts.
func (h *Handler) RegisterStreams(publicReg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if publicReg == nil {
		return
	}
	processes := workspacev1.File_memoh_workspace_v1_process_proto.Services()
	publicReg.MountRouter(router, processes.ByName("ProcessControlService"), func(srv *connect.Server) {
		workspacev1connect.RegisterProcessControlServiceHandler(srv, h)
	})
	tools := workspacev1.File_memoh_workspace_v1_tool_proto.Services()
	publicReg.MountRouter(router, tools.ByName("ToolService"), func(srv *connect.Server) {
		workspacev1connect.RegisterToolServiceHandler(srv, h)
	}, connecthttp.WithReadMaxBytes(maxToolRequestBytes))
}

func toProtoWorkspace(workspace domain.WorkspaceInfo) *workspacev1.Workspace {
	env := workspace.Environment
	ownerUserID := ""
	if workspace.OwnerScope == domain.OwnerScopeUser && workspace.OwnerUserID != uuid.Nil() {
		ownerUserID = iampub.FormatUserID(workspace.OwnerUserID)
	}
	return &workspacev1.Workspace{
		Id: workspace.ID.String(), Name: workspace.Name, CreatedAt: timestamppb.New(workspace.CreatedAt),
		Lifecycle:   toProtoLifecycle(workspace.Lifecycle),
		OwnerScope:  toProtoOwnerScope(workspace.OwnerScope),
		OwnerUserId: ownerUserID,
		Environment: &workspacev1.Environment{
			Availability: toProtoAvailability(env.Availability), Os: env.OS, Arch: env.Arch,
			Files: env.Files, Process: env.Process, Pty: env.PTY,
			ProcessInspection: env.ProcessInspection, OutputHistory: env.OutputHistory,
			Interpreters: env.InterpreterList(),
		},
	}
}

func toProtoOwnerScope(scope domain.OwnerScope) workspacev1.WorkspaceOwnerScope {
	switch scope {
	case domain.OwnerScopeUser:
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	case domain.OwnerScopeTenant:
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	default:
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED
	}
}

func fromProtoOwnerScope(scope workspacev1.WorkspaceOwnerScope, allowDefault bool, field string) (domain.OwnerScope, error) {
	switch scope {
	case workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED:
		if allowDefault {
			return domain.OwnerScopeUser, nil
		}
	case workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER:
		return domain.OwnerScopeUser, nil
	case workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT:
		return domain.OwnerScopeTenant, nil
	}
	return "", apperr.FieldError(public.CodeInvalidInput, "invalid workspace owner scope", field, apperr.ViolationInvalidEnum, "must be user or tenant")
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

func toProtoProcess(info spi.ProcessInfo) *workspacev1.Process {
	out := &workspacev1.Process{
		ExecutionId: info.ExecutionID.String(), WorkspaceId: info.WorkspaceID.String(),
		CanInput: info.CanInput,
	}
	if !info.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(info.CreatedAt)
	}
	if info.AccessRevokedAt != nil {
		out.AccessRevokedAt = timestamppb.New(*info.AccessRevokedAt)
	}
	if result := info.Outcome; result != nil {
		out.Outcome = &workspacev1.ProcessOutcome{
			Kind: outcomeKind(result.Kind), ExitCode: result.ExitCode,
			Signal: result.Signal, FailureReason: result.FailureReason,
			StdoutOffset:          result.StdoutOffset,
			OutputMayBeIncomplete: result.OutputMayBeIncomplete,
		}
	}
	return out
}

func outcomeKind(kind spi.OutcomeKind) workspacev1.ProcessOutcomeKind {
	switch kind {
	case spi.Exited:
		return workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_EXITED
	case spi.StartFailed:
		return workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_START_FAILED
	case spi.Killed:
		return workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_KILLED
	case spi.Timeout:
		return workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_TIMEOUT
	case spi.Died:
		return workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_DIED
	case spi.Lost:
		return workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_LOST
	case spi.Canceled:
		return workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_CANCELED
	case spi.Signaled:
		return workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_SIGNALED
	default:
		return workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_UNSPECIFIED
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
