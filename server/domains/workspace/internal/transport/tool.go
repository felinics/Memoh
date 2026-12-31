package transport

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"
	"uuid"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/toolcli"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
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

// ToolFileReader reads one bounded file from the calling terminal's bound workspace and directory.
type ToolFileReader interface {
	ReadToolFile(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, filePath string) ([]byte, error)
}

type chatAuthorizer interface {
	CheckToolChat(context.Context, toolcli.Caller) error
}

type commandAuthorizer interface {
	chatAuthorizer
	AgentProviderPermissions(context.Context, uuid.UUID, uuid.UUID) (bool, bool, error)
}

type toolAccess struct {
	caller      toolcli.Caller
	bound       op.ManagedAskCaller
	bindingErr  error
	canAsk      bool
	commands    op.ManagedCommands
	toolFiles   ToolFileReader
	grants      agentcli.Access
	providerErr error
}

// ManagedCommandsEnabled reflects only the ports installed on this ToolService.
func (h *Handler) ManagedCommandsEnabled() bool {
	if h == nil {
		return false
	}
	commands, auth := h.commandPorts()
	return commands != nil && auth != nil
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
	timeout := toolipc.Timeout
	if toolcli.IsAskWait(req.GetArgs()) {
		timeout = toolipc.AskWaitTimeout
	} else if toolcli.IsMCPNetwork(req.GetArgs()) {
		timeout = toolipc.MCPTimeout
	}
	if !toolcli.IsEventAwait(req.GetArgs()) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	access, err := h.toolAccess(ctx, tenantID, wsID, execID)
	if err != nil {
		return nil, mapToolAuthError(err)
	}
	// Neither authorization transaction spans the operation. Delivery checks
	// never repeat the command, even when the original result is uncertain.
	res := h.runTool(ctx, access, req)
	current, err := h.toolAccess(ctx, tenantID, wsID, execID)
	if err != nil {
		return nil, mapToolAuthError(err)
	}
	if current.caller != access.caller {
		return nil, toolDeniedError()
	}
	return toRunResponse(access.delivery(current, res)), nil
}

// A recovered permission cannot upgrade an earlier result. A revoked grant
// must not disclose a command, its help, or a result obtained before revocation.
func (a toolAccess) delivery(current toolAccess, res toolcli.Result) toolcli.Result {
	if a.bound != (op.ManagedAskCaller{}) && a.bound != current.bound ||
		a.canAsk && !current.canAsk || a.grants.Session && !current.grants.Session {
		return toolRefusal(current.bindingErr)
	}
	if a.grants.ProvidersRead && !current.grants.ProvidersRead || a.grants.ProvidersWrite && !current.grants.ProvidersWrite {
		return toolRefusal(current.providerErr)
	}
	return res
}

func (h *Handler) commandPorts() (op.ManagedCommands, commandAuthorizer) {
	commands, _ := h.asks.(op.ManagedCommands)
	auth, _ := h.toolAuth.(commandAuthorizer)
	return commands, auth
}

// Headers describe the client's command set, not the execution's authority.
func supportsCLI(ctx context.Context, header string) bool {
	info, ok := connect.CallInfoForServerContext(ctx)
	return ok && slices.Equal(info.RequestHeader().Values(header), []string{"1"})
}

func (h *Handler) toolAccess(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (toolAccess, error) {
	var access toolAccess
	if err := ctx.Err(); err != nil {
		return access, err
	}
	caller, err := h.toolAuth.AuthorizeToolRun(ctx, tenant, ws, id)
	if err != nil {
		return access, err
	}
	if caller.TenantID != tenant || caller.WorkspaceID != ws.UUID() || caller.ExecutionID != id.UUID() {
		return access, toolDeniedError()
	}
	access.caller = caller
	if !h.checkManagedAccess(ctx, &access) {
		return access, ctx.Err()
	}
	// A credential, member, route or terminal can change during any
	// lookup. Even a failed lookup must not authorize a stale basic reply.
	current, err := h.toolAuth.AuthorizeToolRun(ctx, tenant, ws, id)
	if err != nil {
		return access, err
	}
	if current != caller {
		return access, toolDeniedError()
	}
	return access, ctx.Err()
}

// Report whether a lookup took place so the execution is rechecked even on failure.
func (h *Handler) checkManagedAccess(ctx context.Context, access *toolAccess) bool {
	auth, ok := h.toolAuth.(chatAuthorizer)
	if !ok || h.asks == nil || access.caller.Origin != "agent" {
		return false
	}
	ask := supportsCLI(ctx, toolipc.AskCapabilityHeader)
	commands, grants := h.commandPorts()
	agent := commands != nil && grants != nil && supportsCLI(ctx, toolipc.AgentCapabilityHeader)
	if !ask && !agent {
		return false
	}
	access.bound, access.bindingErr = h.checkBinding(ctx, auth, access.caller)
	if access.bindingErr != nil {
		return true
	}
	access.canAsk = ask
	if agent {
		access.commands = commands
		access.grants.Session = true
		read, write, err := grants.AgentProviderPermissions(ctx, access.bound.TenantID, access.bound.ActorID)
		access.providerErr = err
		if err == nil {
			access.grants.ProvidersRead, access.grants.ProvidersWrite = read, write
		}
	}
	return true
}

func (h *Handler) checkBinding(ctx context.Context, auth chatAuthorizer, caller toolcli.Caller) (op.ManagedAskCaller, error) {
	var denied op.ManagedAskCaller
	session, err := sessionpub.ParseSessionID(caller.AgentSessionID)
	if err != nil || session.String() != caller.AgentSessionID || caller.MemberID == uuid.Nil() || caller.MemberID != caller.PrincipalID {
		return denied, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "invalid agent caller")
	}
	if err = auth.CheckToolChat(ctx, caller); err != nil {
		return denied, err
	}
	bound := op.ManagedAskCaller{
		TenantID: caller.TenantID, ActorID: caller.MemberID, SessionID: session.String(),
		WorkspaceID: public.WorkspaceIDFromUUID(caller.WorkspaceID).String(),
		ExecutionID: public.ExecutionIDFromUUID(caller.ExecutionID).String(),
	}
	if err = h.asks.CheckManagedAsk(ctx, bound); err != nil {
		return denied, err
	}
	return bound, nil
}

func (h *Handler) runTool(ctx context.Context, access toolAccess, req *workspacev1.RunRequest) toolcli.Result {
	var ask toolcli.AskFunc
	if access.canAsk {
		ask = func(ctx context.Context, request op.ManagedAskRequest) (op.ManagedAskResult, error) {
			return h.asks.ManagedAsk(ctx, access.bound, request)
		}
	}
	var invoke func(context.Context, op.ManagedRequest) ([]byte, error)
	var mcpServers []string
	if access.commands != nil {
		access.toolFiles = h.toolFiles
		invoke = access.invoke
		if dir, ok := h.asks.(op.ManagedMCPDirectory); ok && access.grants.Session && isDiscoveryRequest(req.GetArgs(), req.GetStdin()) {
			names, err := dir.ListManagedMCPNames(ctx, access.bound)
			if err != nil {
				return toolRefusal(err)
			}
			mcpServers = names
		}
	}
	result := toolcli.RunManagedWithMCP(ctx, access.caller, req.GetArgs(), req.GetStdin(), ask, access.grants, mcpServers, invoke)
	if result.ExitCode == toolcli.Denied().ExitCode {
		if access.bindingErr != nil {
			return toolRefusal(access.bindingErr)
		}
		if args := req.GetArgs(); len(args) != 0 && (args[0] == "provider" || args[0] == "acp") && access.providerErr != nil {
			return toolRefusal(access.providerErr)
		}
	}
	return result
}

func isDiscoveryRequest(args []string, stdin []byte) bool {
	if len(args) == 0 {
		return false
	}
	if slices.Equal(args, []string{"help", "--stdin"}) {
		return true
	}
	if len(stdin) != 0 {
		return false
	}
	switch args[0] {
	case "list":
		return len(args) == 1 || len(args) == 2 && args[1] == "--json"
	case "--help":
		return len(args) == 1
	case "help":
		return len(args) == 1 || args[1] != "--stdin"
	default:
		return false
	}
}

func (a toolAccess) invoke(ctx context.Context, req op.ManagedRequest) ([]byte, error) {
	if !agentcli.Allowed(req.Path, a.grants) {
		return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "command access denied")
	}
	if agentcli.IsSubmit(req.Path) && req.File != "" {
		if a.toolFiles == nil {
			return nil, apperr.FieldError("workspace.invalid_file", "workspace file reader unavailable", "file", apperr.ViolationNotAllowed, "workspace file reader is unavailable")
		}
		data, err := a.toolFiles.ReadToolFile(
			ctx,
			a.caller.TenantID,
			public.WorkspaceIDFromUUID(a.caller.WorkspaceID),
			domain.ExecutionIDFromUUID(a.caller.ExecutionID),
			req.File,
		)
		if err != nil {
			return nil, mapToolFileError(err)
		}
		req.FileData = data
		req.FileName = path.Base(strings.ReplaceAll(req.File, "\\", "/"))
	}
	// Keep the authenticated execution as principal. Only the provider call
	// receives a single member grant, never a login or the tool's full scope.
	if strings.HasPrefix(req.Path, "provider ") || strings.HasPrefix(req.Path, "acp ") {
		ac, ok := authctx.FromContext(ctx)
		if !validToolAuthContext(ac, ok) || ac.ActorID != a.caller.ExecutionID ||
			ac.TenantID != a.caller.TenantID || ac.CredentialID != ToolCredentialIDPrefix+a.bound.ExecutionID {
			return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "invalid tool credential")
		}
		permission := sessionpub.PermProvidersRead
		switch req.Path {
		case "provider test", "acp client add", "acp client probe", "acp client delete", "acp client transfer-scope":
			permission = sessionpub.PermProvidersWrite
		}
		ac.Permissions = []authctx.Permission{permission}
		ctx = authctx.WithContext(ctx, ac)
	}
	if agentcli.IsMCPPath(req.Path) {
		req.CanWriteTenant = a.grants.ProvidersWrite
	}
	return a.commands.ManagedCommand(ctx, a.bound, req)
}

func mapToolFileError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission), errors.Is(err, fs.ErrInvalid), errors.Is(err, public.ErrFileLimit):
		return apperr.WrapFieldError(err, "workspace.invalid_file", "invalid workspace file", "file", apperr.ViolationInvalidReference, "workspace file could not be read")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, public.ErrWorkspaceOffline), errors.Is(err, public.ErrOutcomeUnknown):
		return apperr.New(apperr.KindDependency, public.CodeDaemonFailed, "workspace file unavailable").WithRetryable(true)
	default:
		return apperr.WrapFieldError(err, "workspace.invalid_file", "failed to read workspace file", "file", apperr.ViolationInvalidFormat, "failed to read workspace file")
	}
}

func toolRefusal(err error) toolcli.Result {
	if err == nil {
		return toolcli.Denied()
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok && !ae.Retryable {
		if ae.Kind == apperr.KindPermissionDenied || ae.Kind == apperr.KindUnauthenticated || ae.Kind == apperr.KindNotFound {
			return toolcli.Denied()
		}
	}
	return toolcli.Unavailable()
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
