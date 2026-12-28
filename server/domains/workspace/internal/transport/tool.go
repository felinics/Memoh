package transport

import (
	"context"
	"errors"
	"slices"
	"strings"
	"uuid"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/toolcli"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// ToolCredentialIDPrefix scopes restricted tool AuthContexts to a single execution ID.
const ToolCredentialIDPrefix = "tool:"

// ToolAuthorizer validates a restricted terminal tool call against live Redis,
// route, PostgreSQL, and IAM state.
type ToolAuthorizer interface {
	AuthorizeToolRun(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (toolcli.Caller, error)
}

func (h *Handler) Run(ctx context.Context, req *workspacev1.RunRequest) (*workspacev1.RunResponse, error) {
	if h.toolAuth == nil {
		return nil, connect.NewError(connect.CodeUnavailable, "tool service unavailable")
	}
	if req == nil {
		return nil, toolDeniedError()
	}
	if len(req.ProtoReflect().GetUnknown()) != 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "unknown fields are not allowed")
	}
	tenantID, wsID, execID, ok := authorizeToolScope(ctx, req)
	if !ok {
		return nil, toolDeniedError()
	}
	if !toolipc.ValidArgs(req.GetArgs()) {
		return toRunResponse(toolcli.UsageError()), nil
	}
	if len(req.GetStdin()) > toolipc.MaxStream {
		return toRunResponse(toolcli.InputTooLarge()), nil
	}
	caller, err := h.toolAuth.AuthorizeToolRun(ctx, tenantID, wsID, execID)
	if err != nil {
		return nil, mapToolAuthError(err)
	}
	res := toolcli.Run(ctx, caller, req.GetArgs(), req.GetStdin())
	current, err := h.toolAuth.AuthorizeToolRun(ctx, tenantID, wsID, execID)
	if err != nil {
		return nil, mapToolAuthError(err)
	}
	if current != caller {
		return nil, toolDeniedError()
	}
	return toRunResponse(res), nil
}

func authorizeToolScope(ctx context.Context, req *workspacev1.RunRequest) (uuid.UUID, public.WorkspaceID, domain.ExecutionID, bool) {
	ac, ok := authctx.FromContext(ctx)
	if !validToolAuthContext(ac, ok) {
		return uuid.Nil(), public.WorkspaceID{}, domain.ExecutionID{}, false
	}
	boundExecID, ok := parseBoundToolExecutionID(ac)
	if !ok {
		return uuid.Nil(), public.WorkspaceID{}, domain.ExecutionID{}, false
	}
	reqTenant, err := iampub.ParseTenantID(req.GetTenantId())
	if err != nil || reqTenant.UUID() != ac.TenantID {
		return uuid.Nil(), public.WorkspaceID{}, domain.ExecutionID{}, false
	}
	wsID, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil || wsID.IsZero() {
		return uuid.Nil(), public.WorkspaceID{}, domain.ExecutionID{}, false
	}
	execID, err := public.ParseExecutionID(req.GetExecutionId())
	if err != nil || execID != boundExecID {
		return uuid.Nil(), public.WorkspaceID{}, domain.ExecutionID{}, false
	}
	return ac.TenantID, wsID, execID, true
}

func validToolAuthContext(ac authctx.AuthContext, ok bool) bool {
	if !ok || ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialMachine {
		return false
	}
	if ac.TenantSuspended || ac.TenantID == uuid.Nil() || ac.ActorID == uuid.Nil() {
		return false
	}
	if ac.TenantStatus != "" && ac.TenantStatus != string(iampub.TenantActive) {
		return false
	}
	return slices.Equal(ac.Permissions, []authctx.Permission{public.PermTool})
}

func parseBoundToolExecutionID(ac authctx.AuthContext) (domain.ExecutionID, bool) {
	rawExecID, hasPrefix := strings.CutPrefix(ac.CredentialID, ToolCredentialIDPrefix)
	if !hasPrefix {
		return domain.ExecutionID{}, false
	}
	boundExecID, err := public.ParseExecutionID(rawExecID)
	if err != nil || boundExecID.UUID() != ac.ActorID {
		return domain.ExecutionID{}, false
	}
	return boundExecID, true
}

func toRunResponse(res toolcli.Result) *workspacev1.RunResponse {
	exitCode := res.ExitCode
	if exitCode < 0 || exitCode > 255 {
		exitCode = 69
	}
	return &workspacev1.RunResponse{
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
		ExitCode: int32(uint8(exitCode)),
	}
}

func toolDeniedError() error {
	return connect.NewError(connect.CodePermissionDenied, "tool access denied")
}

func mapToolAuthError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return connect.NewError(connect.CodeUnavailable, "tool unavailable")
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		switch ae.Kind {
		case apperr.KindDependency, apperr.KindInternal:
			return connect.NewError(connect.CodeUnavailable, "tool unavailable")
		default:
			return toolDeniedError()
		}
	}
	return toolDeniedError()
}
