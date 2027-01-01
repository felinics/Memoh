package memohcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/workspace"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	// OwnerStatusSignedIn reports an active personal owner session on the local daemon.
	OwnerStatusSignedIn = "signed_in"
	// OwnerStatusNotSignedIn reports no active personal owner session on the local daemon.
	OwnerStatusNotSignedIn = "not_signed_in"
	// OwnerStatusConflict reports an existing session or in-flight transition that cannot be safely reused.
	OwnerStatusConflict = "conflict"
	// OwnerStatusUnavailable reports that the local owner daemon could not be reached or queried.
	OwnerStatusUnavailable = "unavailable"

	// BindingStatusBound reports that the workspace was newly bound to the active native session.
	BindingStatusBound = "bound"
	// BindingStatusAlreadyBound reports that the workspace was already bound to the matching native session.
	BindingStatusAlreadyBound = "already_bound"
	// BindingStatusNotBound reports that the workspace was not bound and remains unchanged.
	BindingStatusNotBound = "not_bound"
	// BindingStatusUnconfirmed reports that remote binding may have occurred while local confirmation failed.
	BindingStatusUnconfirmed = "unconfirmed"
	// BindingStatusFailed reports that binding failed before remote binding could complete.
	BindingStatusFailed = "failed"

	// SetupOwnerReasonCanceled indicates the operation was canceled or interrupted.
	SetupOwnerReasonCanceled = "canceled"
	// SetupOwnerReasonTimeout indicates that a daemon call timed out.
	SetupOwnerReasonTimeout = "timeout"
	// SetupOwnerReasonInactive indicates there is no active session to reuse.
	SetupOwnerReasonInactive = "inactive"
	// SetupOwnerReasonTeamMismatch indicates the signed-in session's active team differs from the target workspace tenant.
	SetupOwnerReasonTeamMismatch = "team_mismatch"
	// SetupOwnerReasonPermissionDenied indicates the signed-in account lacks permission to bind the target workspace.
	SetupOwnerReasonPermissionDenied = "permission_denied"
	// SetupOwnerReasonOtherServer indicates the active owner session targets a different server or connector origin.
	SetupOwnerReasonOtherServer = "other_server"
	// SetupOwnerReasonOtherWorkspaceBound indicates another workspace on this host is already bound to the owner session.
	SetupOwnerReasonOtherWorkspaceBound = "other_workspace_bound"
	// SetupOwnerReasonAuthorizing indicates another interactive owner login transaction is already in progress.
	SetupOwnerReasonAuthorizing = "authorizing"
	// SetupOwnerReasonRevoking indicates an owner logout or revocation transition is in progress.
	SetupOwnerReasonRevoking = "revoking"
	// SetupOwnerReasonActiveBindingConflict indicates the target workspace is already bound to another active native session.
	SetupOwnerReasonActiveBindingConflict = "active_binding_conflict"
	// SetupOwnerReasonDaemonUpgradeRequired indicates the local daemon does not support the current owner IPC schema.
	SetupOwnerReasonDaemonUpgradeRequired = "daemon_upgrade_required"
	// SetupOwnerReasonCASConflict indicates the server rejected binding due to a concurrent credential state change.
	SetupOwnerReasonCASConflict = "cas_conflict"
	// SetupOwnerReasonIPCUnconfirmed indicates local daemon confirmation failed after remote binding succeeded or became uncertain.
	SetupOwnerReasonIPCUnconfirmed = "ipc_unconfirmed"
	// SetupOwnerReasonTargetMismatch indicates the daemon's local workspace registration does not match the setup target.
	SetupOwnerReasonTargetMismatch = "target_mismatch"
	// SetupOwnerReasonDaemonUnavailable indicates the local owner daemon IPC endpoint could not be reached.
	SetupOwnerReasonDaemonUnavailable = "daemon_unavailable"
	// SetupOwnerReasonRevisionMismatch indicates the owner daemon auth revision changed concurrently before binding.
	SetupOwnerReasonRevisionMismatch = "revision_mismatch"
	// SetupOwnerReasonBindFailed indicates workspace binding failed before reaching a confirmed state.
	SetupOwnerReasonBindFailed = "bind_failed"

	maxSetupIdentifierLen   = 128
	defaultSetupHTTPTimeout = time.Minute
)

// ErrConfirmationInvalidInput indicates confirmation input failed validation
// or exhausted retry attempts without a valid yes/no response.
var ErrConfirmationInvalidInput = errors.New("confirmation input invalid")

// SetupOwnerTarget identifies the exact workspace and endpoints enrolled by setup.
type SetupOwnerTarget struct {
	ExpectedSessionID          string
	Server                     string
	Connector                  string
	WorkspaceID                string
	TenantID                   string
	OwnerScope                 string
	ReplaceSessionWorkspaceID  string
	ReplaceSessionCredentialID string
}

// SetupOwnerOptions configures binding to the session confirmed before redemption.
type SetupOwnerOptions struct {
	Provider   runtime.OwnerProvider
	Target     SetupOwnerTarget
	HTTPClient *http.Client
	AppName    string
}

// SetupOwnerResult reports the separated owner-session and workspace-binding outcomes
// along with secret-free recovery guidance for the caller.
type SetupOwnerResult struct {
	OwnerStatus     string
	BindingStatus   string
	Reason          string
	UserID          string
	TeamID          string
	SessionID       string
	CredentialID    string
	RecoveryCommand string
	Interrupted     bool
}

type normalizedSetupConfig struct {
	provider   runtime.OwnerProvider
	target     SetupOwnerTarget
	httpClient *http.Client
	appName    string
}

type sessionIdentity struct {
	UserID            string
	TeamID            string
	SessionID         string
	Server            string
	Connector         string
	Revision          uint64
	ContextGeneration uint64
}

// EnrollmentReceiptOptions configures FetchEnrollmentReceipt for recovering an
// unconfirmed enrollment attempt after personal authentication.
type EnrollmentReceiptOptions struct {
	Provider   runtime.OwnerProvider
	Server     string
	AttemptID  string
	HTTPClient *http.Client
	AppName    string
}

// EnrollmentReceiptResult holds the verified non-secret enrollment receipt
// returned by GetWorkspaceEnrollmentReceipt.
type EnrollmentReceiptResult struct {
	WorkspaceID    string
	WorkspaceName  string
	TenantID       string
	OwnerScope     workspacev1.WorkspaceOwnerScope
	AttemptID      string
	AccessRevision int64
}

// RevokeBindingOptions configures RevokeWorkspaceBinding for explicit CAS
// revocation of one workspace native session binding.
type RevokeBindingOptions struct {
	Provider             runtime.OwnerProvider
	Server               string
	WorkspaceID          string
	ExpectedCredentialID string
	HTTPClient           *http.Client
	AppName              string
}

// FetchEnrollmentReceipt queries GetWorkspaceEnrollmentReceipt using the active
// local owner daemon session without replaying a one-time enrollment token.
func FetchEnrollmentReceipt(ctx context.Context, opts EnrollmentReceiptOptions) (EnrollmentReceiptResult, error) {
	attemptID := strings.TrimSpace(opts.AttemptID)
	if attemptID == "" {
		return EnrollmentReceiptResult{}, clikit.Configf("missing enrollment attempt ID")
	}
	rpc, err := openPinnedOwnerRPC(ctx, opts.Provider, opts.Server, opts.HTTPClient, opts.AppName)
	if err != nil {
		return EnrollmentReceiptResult{}, err
	}
	resp, err := workspace.GetEnrollmentReceipt(ctx, rpc, attemptID)
	if err != nil {
		return EnrollmentReceiptResult{}, err
	}
	return EnrollmentReceiptResult{
		WorkspaceID:    strings.TrimSpace(resp.GetWorkspaceId()),
		WorkspaceName:  strings.TrimSpace(resp.GetWorkspaceName()),
		TenantID:       strings.TrimSpace(resp.GetTenantId()),
		OwnerScope:     resp.GetOwnerScope(),
		AttemptID:      strings.TrimSpace(resp.GetAttemptId()),
		AccessRevision: resp.GetAccessRevision(),
	}, nil
}

// RevokeWorkspaceBinding revokes one confirmed native binding on the server
// without signing out or revoking the user's parent native session.
func RevokeWorkspaceBinding(ctx context.Context, opts RevokeBindingOptions) (bool, error) {
	rpc, err := openPinnedOwnerRPC(ctx, opts.Provider, opts.Server, opts.HTTPClient, opts.AppName)
	if err != nil {
		return false, err
	}
	return workspace.RevokeNativeBinding(ctx, rpc, opts.WorkspaceID, opts.ExpectedCredentialID)
}

func openPinnedOwnerRPC(
	ctx context.Context,
	provider runtime.OwnerProvider,
	rawServer string,
	httpClient *http.Client,
	rawAppName string,
) (*clikit.RPC, error) {
	if provider == nil {
		return nil, runtime.MapOwnerError(ownercontract.ErrDaemonUnavailable)
	}
	server, ok := runtime.NormalizeCanonicalServerURL(rawServer)
	if !ok {
		return nil, clikit.Configf("invalid server URL")
	}
	freshRT := runtime.New(runtime.Config{
		OwnerProvider: provider,
		HTTPClient:    setupHTTPClient(server, httpClient),
	})
	freshApp := clikit.NewApp(sanitizeAppName(rawAppName), "")
	freshApp.Getenv = func(string) string { return "" }
	freshInv := &clikit.Invocation{
		App:     freshApp,
		NoInput: true,
		Stdin:   strings.NewReader(""),
		Stdout:  io.Discard,
		Stderr:  io.Discard,
	}
	rc, err := freshRT.Resolve(ctx, freshInv)
	if err != nil {
		return nil, err
	}
	if rc.Source != runtime.AuthSourceOwnerDaemon || rc.OwnerUnavailable || rc.OwnerErr != nil {
		if rc.OwnerErr != nil {
			return nil, runtime.MapOwnerError(rc.OwnerErr)
		}
		return nil, runtime.MapOwnerError(ownercontract.ErrDaemonUnavailable)
	}
	if rc.OwnerMode != ownercontract.ModeActive {
		return nil, runtime.OwnerModeError(rc.OwnerMode, rc.Revision)
	}
	if matchErr := runtime.CheckOwnerServerMatch(server, rc.APIBase); matchErr != nil {
		return nil, matchErr
	}
	return freshRT.RPC(ctx, freshInv, true)
}

// RunSetupOwnerGuidance binds the registered workspace to the active native
// session approved before redemption. It never initiates authentication.
func RunSetupOwnerGuidance(ctx context.Context, opts SetupOwnerOptions) (SetupOwnerResult, error) {
	cfg, failRes, err := normalizeSetupOptions(opts)
	if err != nil {
		return failRes, err
	}
	st, statusErr := cfg.provider.Status(ctx, ownercontract.StatusRequest{})
	if statusErr != nil {
		return classifyInitialStatusError(ctx, cfg.appName, statusErr)
	}
	if !localWorkspaceMatchesTarget(st.LocalWorkspace, cfg.target) {
		return SetupOwnerResult{
			OwnerStatus: ownerStatusForMode(st.Mode), BindingStatus: BindingStatusNotBound,
			Reason: SetupOwnerReasonTargetMismatch,
		}, clikit.Configf("daemon local workspace does not match the setup target")
	}
	if st.Mode != ownercontract.ModeActive {
		return SetupOwnerResult{
			OwnerStatus: ownerStatusForMode(st.Mode), BindingStatus: BindingStatusNotBound, Reason: inactiveSetupReason(st.Mode),
			RecoveryCommand: statusCommandHint(cfg.appName),
		}, clikit.Configf("the confirmed native session is not active")
	}
	if st.SessionID != cfg.target.ExpectedSessionID || !isSafeIdentifier(st.UserID) || !isSafeIdentifier(st.TeamID) {
		return setupSessionChanged()
	}
	ws, err := cfg.provider.WorkspaceStatus(ctx)
	if err != nil {
		return classifyInitialStatusError(ctx, cfg.appName, err)
	}
	if ws.SessionID != st.SessionID || ws.WorkspaceID != cfg.target.WorkspaceID ||
		(ws.TenantID != "" && ws.TenantID != cfg.target.TenantID) {
		return setupSessionChanged()
	}
	return runSetupForActiveSession(ctx, cfg, st, ws)
}

func inactiveSetupReason(mode ownercontract.Mode) string {
	switch mode {
	case ownercontract.ModeAuthorizing:
		return SetupOwnerReasonAuthorizing
	case ownercontract.ModeRevoking:
		return SetupOwnerReasonRevoking
	default:
		return SetupOwnerReasonInactive
	}
}

func setupSessionChanged() (SetupOwnerResult, error) {
	return SetupOwnerResult{
		OwnerStatus: OwnerStatusConflict, BindingStatus: BindingStatusNotBound,
		Reason: SetupOwnerReasonRevisionMismatch,
	}, clikit.Configf("the confirmed native session or workspace changed")
}

func normalizeSetupOptions(opts SetupOwnerOptions) (normalizedSetupConfig, SetupOwnerResult, error) {
	appName := sanitizeAppName(opts.AppName)
	if opts.Provider == nil {
		return normalizedSetupConfig{}, SetupOwnerResult{
			OwnerStatus:     OwnerStatusUnavailable,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonDaemonUnavailable,
			RecoveryCommand: statusAndDaemonHint(appName),
		}, runtime.MapOwnerError(ownercontract.ErrDaemonUnavailable)
	}
	target, ok := normalizeSetupTarget(opts.Target)
	if !ok {
		return normalizedSetupConfig{}, SetupOwnerResult{
			OwnerStatus:     OwnerStatusUnavailable,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonTargetMismatch,
			RecoveryCommand: statusCommandHint(appName),
		}, clikit.Configf("invalid setup target")
	}
	return normalizedSetupConfig{
		provider:   opts.Provider,
		target:     target,
		httpClient: opts.HTTPClient,
		appName:    appName,
	}, SetupOwnerResult{}, nil
}

func runSetupForActiveSession(
	ctx context.Context,
	cfg normalizedSetupConfig,
	st ownercontract.StatusResponse,
	wsStatus ownercontract.WorkspaceStatusResponse,
) (SetupOwnerResult, error) {
	ident := identityFromStatus(st)
	if early, done := precheckActiveSessionForSetup(cfg, st, wsStatus, ident); done {
		if early.BindingStatus == BindingStatusAlreadyBound {
			return early, nil
		}
		return early, clikit.Configf("the active session does not match the setup target")
	}
	// Pin the remote binding before submission to reject concurrent changes.
	rpc, rpcErr := openPinnedOwnerRPC(ctx, cfg.provider, cfg.target.Server, cfg.httpClient, cfg.appName)
	if rpcErr != nil {
		return classifySetupBindError(ctx, cfg, ident, &workspace.BindError{Stage: workspace.BindStageAccess, Err: rpcErr})
	}
	preSnap, snapErr := workspace.InspectRemoteBindTarget(ctx, rpc, cfg.target.WorkspaceID, parseSetupOwnerScope(cfg.target.OwnerScope))
	if snapErr != nil {
		return classifySetupBindError(ctx, cfg, ident, &workspace.BindError{Stage: workspace.BindStageLookup, Err: snapErr})
	}
	if preSnap.Bound && !preSnap.BoundToCallerSession {
		return classifySetupBindError(ctx, cfg, ident, &workspace.BindError{Stage: workspace.BindStageLookup, Err: workspace.ErrActiveBindingConflict})
	}
	return runSetupWorkspaceBind(ctx, cfg, ident, &preSnap)
}

func precheckActiveSessionForSetup(
	cfg normalizedSetupConfig,
	st ownercontract.StatusResponse,
	wsStatus ownercontract.WorkspaceStatusResponse,
	ident sessionIdentity,
) (SetupOwnerResult, bool) {
	if !sessionMatchesTargetEndpoints(ident, cfg.target) {
		return SetupOwnerResult{
			OwnerStatus: OwnerStatusConflict, BindingStatus: BindingStatusNotBound, Reason: SetupOwnerReasonOtherServer,
			UserID: ident.UserID, TeamID: ident.TeamID, SessionID: ident.SessionID, RecoveryCommand: statusCommandHint(cfg.appName),
		}, true
	}
	if ident.TeamID != cfg.target.TenantID {
		return SetupOwnerResult{
			OwnerStatus: OwnerStatusSignedIn, BindingStatus: BindingStatusNotBound, Reason: SetupOwnerReasonTeamMismatch,
			UserID: ident.UserID, TeamID: ident.TeamID, SessionID: ident.SessionID, RecoveryCommand: statusCommandHint(cfg.appName),
		}, true
	}
	if st.LocalWorkspace.Bound && wsStatus.Bound && wsStatus.Ready && wsStatus.ConnectionGeneration > 0 &&
		isSafeIdentifier(wsStatus.CredentialID) && st.LocalWorkspace.CredentialID == wsStatus.CredentialID {
		return SetupOwnerResult{
			OwnerStatus: OwnerStatusSignedIn, BindingStatus: BindingStatusAlreadyBound,
			UserID: ident.UserID, TeamID: ident.TeamID, SessionID: ident.SessionID, CredentialID: wsStatus.CredentialID,
		}, true
	}
	if st.LinkBound && !st.LocalWorkspace.Bound &&
		(cfg.target.ReplaceSessionWorkspaceID == "" || cfg.target.ReplaceSessionCredentialID == "") {
		return SetupOwnerResult{
			OwnerStatus: OwnerStatusConflict, BindingStatus: BindingStatusNotBound, Reason: SetupOwnerReasonOtherWorkspaceBound,
			UserID: ident.UserID, TeamID: ident.TeamID, SessionID: ident.SessionID, RecoveryCommand: statusCommandHint(cfg.appName),
		}, true
	}
	return SetupOwnerResult{}, false
}

func runSetupWorkspaceBind(
	ctx context.Context,
	cfg normalizedSetupConfig,
	ident sessionIdentity,
	preSnap *workspace.RemoteBindSnapshot,
) (SetupOwnerResult, error) {
	freshRT := runtime.New(runtime.Config{
		OwnerProvider: cfg.provider,
		HTTPClient:    setupHTTPClient(cfg.target.Server, cfg.httpClient),
	})
	freshApp := clikit.NewApp(cfg.appName, "")
	freshApp.Stdout = io.Discard
	freshApp.Stderr = io.Discard
	freshApp.Getenv = func(string) string { return "" }
	freshInv := &clikit.Invocation{
		App:     freshApp,
		NoInput: true,
		Stdin:   strings.NewReader(""),
		Stdout:  io.Discard,
		Stderr:  io.Discard,
	}
	bindRes, err := workspace.BindLocalWorkspace(ctx, freshRT, freshInv, buildSetupBindOptions(cfg, ident, preSnap))
	if err != nil {
		return classifySetupBindError(ctx, cfg, ident, err)
	}
	return finishSetupBindResult(ctx, cfg, ident, bindRes)
}

func buildSetupBindOptions(
	cfg normalizedSetupConfig,
	ident sessionIdentity,
	preSnap *workspace.RemoteBindSnapshot,
) workspace.BindOptions {
	opts := workspace.BindOptions{
		Yes:                        true,
		ExpectedWorkspaceID:        cfg.target.WorkspaceID,
		ExpectedTenantID:           cfg.target.TenantID,
		ExpectedServer:             cfg.target.Server,
		ExpectedConnector:          cfg.target.Connector,
		ExpectedOwnerScope:         preSnap.OwnerScope,
		ExpectedUserID:             ident.UserID,
		ExpectedSessionID:          ident.SessionID,
		ReplaceSessionWorkspaceID:  cfg.target.ReplaceSessionWorkspaceID,
		ReplaceSessionCredentialID: cfg.target.ReplaceSessionCredentialID,
	}
	opts.ExpectedRevision = &ident.Revision
	opts.ExpectedContextGeneration = &ident.ContextGeneration
	opts.ExpectedAccessRevision = &preSnap.AccessRevision
	opts.ExpectedCurrentCredential = &preSnap.CredentialID
	return opts
}

func finishSetupBindResult(
	ctx context.Context,
	cfg normalizedSetupConfig,
	ident sessionIdentity,
	bindRes workspace.BindSessionResult,
) (SetupOwnerResult, error) {
	status := BindingStatusBound
	if bindRes.AlreadyBound {
		status = BindingStatusAlreadyBound
	}
	if !bindRes.Bound || bindRes.WorkspaceID != cfg.target.WorkspaceID ||
		bindRes.SessionID != cfg.target.ExpectedSessionID || !isSafeIdentifier(bindRes.CredentialID) {
		return classifySetupBindError(ctx, cfg, ident, &workspace.BindError{
			Stage: workspace.BindStageLocalBindLink, Err: workspace.ErrBindSnapshotDrift,
		})
	}
	return SetupOwnerResult{
		OwnerStatus:   OwnerStatusSignedIn,
		BindingStatus: status,
		UserID:        ident.UserID,
		TeamID:        ident.TeamID,
		SessionID:     bindRes.SessionID,
		CredentialID:  strings.TrimSpace(bindRes.CredentialID),
	}, nil
}

func classifyInitialStatusError(ctx context.Context, appName string, err error) (SetupOwnerResult, error) {
	res := SetupOwnerResult{
		OwnerStatus:     OwnerStatusUnavailable,
		BindingStatus:   BindingStatusNotBound,
		RecoveryCommand: statusAndDaemonHint(appName),
	}
	if errors.Is(err, ownercontract.ErrDaemonUpgradeRequired) {
		res.Reason = SetupOwnerReasonDaemonUpgradeRequired
		res.RecoveryCommand = appName + " daemon restart"
		return res, runtime.MapOwnerError(err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		res.Reason = SetupOwnerReasonCanceled
		res.Interrupted = true
		res.RecoveryCommand = statusCommandHint(appName)
		return res, context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.Reason = SetupOwnerReasonTimeout
		res.RecoveryCommand = statusCommandHint(appName)
		return res, err
	}
	res.Reason = SetupOwnerReasonDaemonUnavailable
	return res, runtime.MapOwnerError(err)
}

func classifySetupBindError(
	ctx context.Context,
	cfg normalizedSetupConfig,
	ident sessionIdentity,
	err error,
) (SetupOwnerResult, error) {
	base := SetupOwnerResult{
		OwnerStatus:     OwnerStatusSignedIn,
		BindingStatus:   BindingStatusFailed,
		UserID:          ident.UserID,
		TeamID:          ident.TeamID,
		SessionID:       ident.SessionID,
		RecoveryCommand: statusCommandHint(cfg.appName),
	}
	bindErr, hasStage := errors.AsType[*workspace.BindError](err)
	if !hasStage {
		return classifyPreWriteBindError(ctx, cfg, base, err)
	}
	switch bindErr.Stage {
	case workspace.BindStageLocalBindLink, workspace.BindStageRemoteConfirm:
		return unconfirmedBindResult(ctx, cfg.appName, base, err)
	case workspace.BindStageRemoteBind:
		return classifyRemoteBindError(ctx, cfg.appName, base, err)
	default:
		return classifyPreWriteBindError(ctx, cfg, base, err)
	}
}

func classifyRemoteBindError(
	ctx context.Context,
	appName string,
	base SetupOwnerResult,
	err error,
) (SetupOwnerResult, error) {
	if ce, isConnect := errors.AsType[*connect.Error](err); isConnect {
		switch ce.Code() {
		case connect.CodePermissionDenied, connect.CodeNotFound, connect.CodeUnauthenticated:
			base.Reason = SetupOwnerReasonPermissionDenied
			base.RecoveryCommand = statusCommandHint(appName)
			return base, clikit.Configf("workspace binding rejected by server permissions")
		case connect.CodeAlreadyExists, connect.CodeFailedPrecondition, connect.CodeAborted:
			base.Reason = SetupOwnerReasonCASConflict
			base.RecoveryCommand = statusCommandHint(appName)
			return base, clikit.Configf("workspace credential changed concurrently before binding")
		case connect.CodeInvalidArgument:
			base.Reason = SetupOwnerReasonBindFailed
			base.RecoveryCommand = statusCommandHint(appName)
			return base, clikit.Configf("server rejected workspace binding request")
		default:
			return unconfirmedBindResult(ctx, appName, base, err)
		}
	}
	return unconfirmedBindResult(ctx, appName, base, err)
}

func unconfirmedBindResult(
	ctx context.Context,
	appName string,
	base SetupOwnerResult,
	err error,
) (SetupOwnerResult, error) {
	base.BindingStatus = BindingStatusUnconfirmed
	base.Reason = SetupOwnerReasonIPCUnconfirmed
	base.RecoveryCommand = statusAndDaemonHint(appName)
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		base.Interrupted = true
	}
	return base, clikit.ConfigWithHint(
		"workspace binding outcome could not be confirmed locally",
		"do not replay binding automatically; inspect status with '"+statusAndDaemonHint(appName)+"'",
	)
}

func classifyPreWriteBindError(
	ctx context.Context,
	cfg normalizedSetupConfig,
	base SetupOwnerResult,
	err error,
) (SetupOwnerResult, error) {
	if res, matched := classifyPreWriteConflictError(cfg, base, err); matched {
		return res, err
	}
	switch {
	case errors.Is(err, ownercontract.ErrDaemonUpgradeRequired):
		base.OwnerStatus = OwnerStatusUnavailable
		base.BindingStatus = BindingStatusNotBound
		base.Reason = SetupOwnerReasonDaemonUpgradeRequired
		base.RecoveryCommand = cfg.appName + " daemon restart"
		return base, runtime.MapOwnerError(err)
	case errors.Is(err, workspace.ErrBindTeamMismatch):
		base.BindingStatus = BindingStatusNotBound
		base.Reason = SetupOwnerReasonTeamMismatch
		base.RecoveryCommand = statusCommandHint(cfg.appName)
		return base, err
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		base.BindingStatus = BindingStatusNotBound
		base.Reason = SetupOwnerReasonCanceled
		base.Interrupted = true
		return base, context.Canceled
	default:
		return classifyPreWriteRemoteOrOwnerError(cfg.appName, base, err)
	}
}

func classifyPreWriteConflictError(
	cfg normalizedSetupConfig,
	base SetupOwnerResult,
	err error,
) (SetupOwnerResult, bool) {
	var reason string
	switch {
	case errors.Is(err, workspace.ErrActiveBindingConflict):
		reason = SetupOwnerReasonActiveBindingConflict
	case errors.Is(err, workspace.ErrBindTargetMismatch):
		reason = SetupOwnerReasonTargetMismatch
	case errors.Is(err, workspace.ErrOtherWorkspaceBound):
		reason = SetupOwnerReasonOtherWorkspaceBound
	default:
		return SetupOwnerResult{}, false
	}
	base.OwnerStatus = OwnerStatusConflict
	base.BindingStatus = BindingStatusNotBound
	base.Reason = reason
	base.RecoveryCommand = statusCommandHint(cfg.appName)
	return base, true
}

func classifyPreWriteRemoteOrOwnerError(
	appName string,
	base SetupOwnerResult,
	err error,
) (SetupOwnerResult, error) {
	if ce, isConnect := errors.AsType[*connect.Error](err); isConnect && ce.Code() == connect.CodePermissionDenied {
		base.Reason = SetupOwnerReasonPermissionDenied
		base.RecoveryCommand = statusCommandHint(appName)
		return base, clikit.Configf("workspace credential lookup rejected by server permissions")
	}
	switch {
	case errors.Is(err, ownercontract.ErrRevisionMismatch), errors.Is(err, workspace.ErrBindSnapshotDrift):
		base.Reason = SetupOwnerReasonRevisionMismatch
		base.RecoveryCommand = statusCommandHint(appName)
		return base, runtime.MapOwnerError(ownercontract.ErrRevisionMismatch)
	case errors.Is(err, ownercontract.ErrTeamForbidden):
		base.Reason = SetupOwnerReasonPermissionDenied
		base.RecoveryCommand = statusCommandHint(appName)
		return base, runtime.MapOwnerError(ownercontract.ErrTeamForbidden)
	case errors.Is(err, ownercontract.ErrDaemonUnavailable):
		base.OwnerStatus = OwnerStatusUnavailable
		base.Reason = SetupOwnerReasonDaemonUnavailable
		base.RecoveryCommand = statusAndDaemonHint(appName)
		return base, runtime.MapOwnerError(ownercontract.ErrDaemonUnavailable)
	case errors.Is(err, ownercontract.ErrSignedOut),
		errors.Is(err, ownercontract.ErrExpired),
		errors.Is(err, ownercontract.ErrRevoked):
		base.OwnerStatus = OwnerStatusNotSignedIn
		base.Reason = SetupOwnerReasonBindFailed
		base.RecoveryCommand = statusCommandHint(appName)
		return base, clikit.Configf("owner session is no longer active")
	default:
		base.Reason = SetupOwnerReasonBindFailed
		return base, clikit.Configf("workspace native session binding failed")
	}
}

func identityFromStatus(st ownercontract.StatusResponse) sessionIdentity {
	return sessionIdentity{
		UserID:            strings.TrimSpace(st.UserID),
		TeamID:            strings.TrimSpace(st.TeamID),
		SessionID:         strings.TrimSpace(st.SessionID),
		Server:            strings.TrimSpace(st.Server),
		Connector:         strings.TrimSpace(st.Connector),
		Revision:          st.Revision,
		ContextGeneration: st.ContextGeneration,
	}
}

func setupHTTPClient(baseURL string, custom *http.Client) *http.Client {
	if custom != nil {
		cp := *custom
		if cp.CheckRedirect == nil {
			cp.CheckRedirect = rejectSetupRedirects
		}
		return &cp
	}
	tr := clikit.NewTransport(baseURL)
	if httpTr, ok := tr.(*http.Transport); ok && httpTr != nil {
		cloned := httpTr.Clone()
		cloned.DisableKeepAlives = true
		tr = cloned
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       defaultSetupHTTPTimeout,
		CheckRedirect: rejectSetupRedirects,
	}
}

func rejectSetupRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func normalizeSetupOrigin(raw string) (string, bool) {
	origin, ok := runtime.NormalizeCanonicalServerURL(raw)
	return origin, ok && !workspace.ContainsSecretMarker(origin)
}

func normalizeSetupTarget(raw SetupOwnerTarget) (SetupOwnerTarget, bool) {
	server, ok := normalizeSetupOrigin(raw.Server)
	if !ok {
		return SetupOwnerTarget{}, false
	}
	connector, connOK := normalizeSetupOrigin(raw.Connector)
	if !connOK {
		return SetupOwnerTarget{}, false
	}
	workspaceID := strings.TrimSpace(raw.WorkspaceID)
	tenantID := strings.TrimSpace(raw.TenantID)
	if !isSafeIdentifier(raw.ExpectedSessionID) || !isSafeIdentifier(workspaceID) || !isSafeIdentifier(tenantID) {
		return SetupOwnerTarget{}, false
	}
	scope := strings.ToLower(strings.TrimSpace(raw.OwnerScope))
	if scope != "" && scope != "user" && scope != "tenant" {
		return SetupOwnerTarget{}, false
	}
	replaceWS := strings.TrimSpace(raw.ReplaceSessionWorkspaceID)
	replaceCred := strings.TrimSpace(raw.ReplaceSessionCredentialID)
	if (replaceWS != "" && !isSafeIdentifier(replaceWS)) || (replaceCred != "" && !isSafeIdentifier(replaceCred)) {
		return SetupOwnerTarget{}, false
	}
	if (replaceWS == "") != (replaceCred == "") {
		return SetupOwnerTarget{}, false
	}
	return SetupOwnerTarget{
		ExpectedSessionID:          raw.ExpectedSessionID,
		Server:                     server,
		Connector:                  connector,
		WorkspaceID:                workspaceID,
		TenantID:                   tenantID,
		OwnerScope:                 scope,
		ReplaceSessionWorkspaceID:  replaceWS,
		ReplaceSessionCredentialID: replaceCred,
	}, true
}

func parseSetupOwnerScope(raw string) workspacev1.WorkspaceOwnerScope {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "user":
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	case "tenant":
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	default:
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED
	}
}

func localWorkspaceMatchesTarget(local *ownercontract.LocalWorkspaceInfo, target SetupOwnerTarget) bool {
	if local == nil || strings.TrimSpace(local.WorkspaceID) != target.WorkspaceID {
		return false
	}
	apiBase, apiOK := runtime.NormalizeCanonicalServerURL(local.APIBase)
	connBase, connOK := runtime.NormalizeCanonicalServerURL(local.ConnectorBase)
	return apiOK && connOK && apiBase == target.Server && connBase == target.Connector
}

func sessionMatchesTargetEndpoints(ident sessionIdentity, target SetupOwnerTarget) bool {
	sessionServer, ok := runtime.NormalizeCanonicalServerURL(ident.Server)
	if !ok || sessionServer != target.Server {
		return false
	}
	if ident.Connector != "" {
		sessionConn, connOK := runtime.NormalizeCanonicalServerURL(ident.Connector)
		if !connOK || sessionConn != target.Connector {
			return false
		}
	}
	return true
}

func ownerStatusForMode(mode ownercontract.Mode) string {
	switch mode {
	case ownercontract.ModeActive:
		return OwnerStatusSignedIn
	case ownercontract.ModeSignedOut, ownercontract.ModeExpired, ownercontract.ModeRevoked:
		return OwnerStatusNotSignedIn
	case ownercontract.ModeAuthorizing, ownercontract.ModeRevoking:
		return OwnerStatusConflict
	default:
		return OwnerStatusUnavailable
	}
}

func sanitizeAppName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasUnsafeTerminalRune(trimmed) || workspace.ContainsSecretMarker(trimmed) {
		return runtime.AppName
	}
	return trimmed
}

func isSafeIdentifier(id string) bool {
	if id == "" || len(id) > maxSetupIdentifierLen || workspace.ContainsSecretMarker(id) {
		return false
	}
	for i := range len(id) {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func hasUnsafeTerminalRune(s string) bool {
	return strings.IndexFunc(s, isUnsafeTerminalRune) >= 0
}

func isUnsafeTerminalRune(r rune) bool {
	return !unicode.IsPrint(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

func statusCommandHint(appName string) string {
	return appName + " config status"
}

func statusAndDaemonHint(appName string) string {
	return fmt.Sprintf("%s config status && %s daemon status", appName, appName)
}
