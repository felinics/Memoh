package memohcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/auth"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/workspace"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	// PromptLoginAndBind asks the user to sign in with a personal account and bind the local workspace.
	PromptLoginAndBind = "login_and_bind"
	// PromptBindExisting asks the user to bind the local workspace to the already signed-in owner session.
	PromptBindExisting = "bind_existing"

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

	// SetupOwnerReasonDeclined indicates the user explicitly declined the confirmation prompt.
	SetupOwnerReasonDeclined = "declined"
	// SetupOwnerReasonEOF indicates the confirmation terminal reached EOF before a decision.
	SetupOwnerReasonEOF = "eof"
	// SetupOwnerReasonInvalidInput indicates confirmation attempts were exhausted without a valid yes/no answer.
	SetupOwnerReasonInvalidInput = "invalid_input"
	// SetupOwnerReasonTTYError indicates the confirmation prompt failed to interact with a controlling terminal.
	SetupOwnerReasonTTYError = "tty_error"
	// SetupOwnerReasonCanceled indicates the operation was canceled or interrupted.
	SetupOwnerReasonCanceled = "canceled"
	// SetupOwnerReasonTimeout indicates device authorization or a daemon call timed out.
	SetupOwnerReasonTimeout = "timeout"
	// SetupOwnerReasonDenied indicates the user denied browser device authorization.
	SetupOwnerReasonDenied = "denied"
	// SetupOwnerReasonExpired indicates the device authorization code expired on the server.
	SetupOwnerReasonExpired = "expired"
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
	// SetupOwnerReasonStaticCredentialMissing indicates no active static mc_wk_* machine credential exists to replace.
	SetupOwnerReasonStaticCredentialMissing = "static_credential_missing" //nolint:gosec // G101: public reason code string, not a credential.
	// SetupOwnerReasonCASConflict indicates the server rejected binding due to a concurrent credential state change.
	SetupOwnerReasonCASConflict = "cas_conflict"
	// SetupOwnerReasonIPCUnconfirmed indicates local daemon confirmation failed after remote binding succeeded or became uncertain.
	SetupOwnerReasonIPCUnconfirmed = "ipc_unconfirmed"
	// SetupOwnerReasonTargetMismatch indicates the daemon's local workspace registration does not match the setup target.
	SetupOwnerReasonTargetMismatch = "target_mismatch"
	// SetupOwnerReasonDaemonUnavailable indicates the local owner daemon IPC endpoint could not be reached.
	SetupOwnerReasonDaemonUnavailable = "daemon_unavailable"
	// SetupOwnerReasonInvalidVerificationURL indicates the daemon returned unsafe or malformed browser verification URLs.
	SetupOwnerReasonInvalidVerificationURL = "invalid_verification_url"
	// SetupOwnerReasonRevisionMismatch indicates the owner daemon auth revision changed concurrently before binding.
	SetupOwnerReasonRevisionMismatch = "revision_mismatch"
	// SetupOwnerReasonBindFailed indicates workspace binding failed before reaching a confirmed state.
	SetupOwnerReasonBindFailed = "bind_failed"
	// SetupOwnerReasonLoginFailed indicates native owner login failed unexpectedly.
	SetupOwnerReasonLoginFailed = "login_failed"

	maxSetupClientNameLen   = 120
	maxSetupVerifyURLLen    = 2048
	maxSetupUserCodeLen     = 64
	maxSetupIdentifierLen   = 128
	verifyModeQueryParam    = "mode"
	verifyModeNativeValue   = "native"
	verifyUserCodeParam     = "user_code"
	defaultSetupHTTPTimeout = time.Minute
)

// ErrConfirmationInvalidInput indicates confirmation input failed validation
// or exhausted retry attempts without a valid yes/no response.
var ErrConfirmationInvalidInput = errors.New("confirmation input invalid")

// SetupOwnerTarget identifies the exact workspace and endpoints enrolled by setup.
type SetupOwnerTarget struct {
	Server      string
	Connector   string
	WorkspaceID string
	TenantID    string
}

// SetupOwnerPrompt describes the single-turn local confirmation shown before
// initiating personal sign-in or binding an existing owner session.
type SetupOwnerPrompt struct {
	Kind          string
	Server        string
	WorkspaceID   string
	TenantID      string
	CurrentUserID string
	CurrentTeamID string
}

// SetupOwnerOptions configures RunSetupOwnerGuidance.
type SetupOwnerOptions struct {
	Provider          runtime.OwnerProvider
	Target            SetupOwnerTarget
	Confirm           func(prompt SetupOwnerPrompt) (bool, error)
	HTTPClient        *http.Client
	Stdout            io.Writer
	Stderr            io.Writer
	AppName           string
	PollIntervalFloor time.Duration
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
	provider          runtime.OwnerProvider
	target            SetupOwnerTarget
	confirm           func(SetupOwnerPrompt) (bool, error)
	httpClient        *http.Client
	stdout            io.Writer
	stderr            io.Writer
	progress          io.Writer
	appName           string
	pollIntervalFloor time.Duration
}

type sessionIdentity struct {
	UserID    string
	TeamID    string
	SessionID string
	Server    string
	Connector string
}

// RunSetupOwnerGuidance guides optional post-setup personal sign-in and explicit
// workspace native-session binding against a pinned local owner daemon provider.
//
// It returns a populated SetupOwnerResult on every path. Expected non-error outcomes
// (bound, already_bound, explicit user decline, and non-destructive conflict/team_mismatch
// guards) return a nil error; terminal EOF, invalid confirmation input, confirmation
// terminal errors, operational failures, target mismatches, invalid URLs, bind failures,
// unconfirmed IPC states, and Ctrl+C interruptions return both the classified
// SetupOwnerResult and a secret-free error.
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
			OwnerStatus:     ownerStatusForMode(st.Mode),
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonTargetMismatch,
			UserID:          strings.TrimSpace(st.UserID),
			TeamID:          strings.TrimSpace(st.TeamID),
			SessionID:       strings.TrimSpace(st.SessionID),
			RecoveryCommand: statusCommandHint(cfg.appName),
		}, clikit.Configf("daemon local workspace does not match the setup target")
	}
	return dispatchSetupByMode(ctx, cfg, st)
}

func normalizeSetupOptions(opts SetupOwnerOptions) (normalizedSetupConfig, SetupOwnerResult, error) {
	appName := sanitizeAppName(opts.AppName)
	stdout := opts.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := opts.Stderr
	progress := stderr
	if progress == nil {
		progress = stdout
	}
	if stderr == nil {
		stderr = io.Discard
	}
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
		provider:          opts.Provider,
		target:            target,
		confirm:           opts.Confirm,
		httpClient:        opts.HTTPClient,
		stdout:            stdout,
		stderr:            stderr,
		progress:          progress,
		appName:           appName,
		pollIntervalFloor: opts.PollIntervalFloor,
	}, SetupOwnerResult{}, nil
}

func dispatchSetupByMode(
	ctx context.Context,
	cfg normalizedSetupConfig,
	st ownercontract.StatusResponse,
) (SetupOwnerResult, error) {
	switch st.Mode {
	case ownercontract.ModeSignedOut, ownercontract.ModeExpired, ownercontract.ModeRevoked:
		return runSetupLoginAndBind(ctx, cfg)
	case ownercontract.ModeActive:
		return runSetupForActiveSession(ctx, cfg, st)
	case ownercontract.ModeAuthorizing:
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusConflict,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonAuthorizing,
			RecoveryCommand: statusCommandHint(cfg.appName),
		}, nil
	case ownercontract.ModeRevoking:
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusConflict,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonRevoking,
			RecoveryCommand: statusCommandHint(cfg.appName),
		}, nil
	default:
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusUnavailable,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonDaemonUnavailable,
			RecoveryCommand: statusAndDaemonHint(cfg.appName),
		}, runtime.OwnerModeError(st.Mode, st.Revision)
	}
}

func runSetupLoginAndBind(ctx context.Context, cfg normalizedSetupConfig) (SetupOwnerResult, error) {
	confirmed, declineRes, confirmErr := runSetupConfirm(ctx, cfg, SetupOwnerPrompt{
		Kind:        PromptLoginAndBind,
		Server:      cfg.target.Server,
		WorkspaceID: cfg.target.WorkspaceID,
		TenantID:    cfg.target.TenantID,
	}, OwnerStatusNotSignedIn, sessionIdentity{}, loginAndBindHint(cfg.appName))
	if !confirmed {
		return declineRes, confirmErr
	}
	beginResp, err := cfg.provider.Login(ctx, ownercontract.LoginRequest{
		Action:     ownercontract.LoginActionBegin,
		Server:     cfg.target.Server,
		ClientName: formatSetupClientName(cfg.target.WorkspaceID, cfg.target.TenantID),
	})
	if err != nil {
		return classifyBeginLoginError(ctx, cfg.appName, err)
	}
	txID := strings.TrimSpace(beginResp.TransactionID)
	if txID == "" {
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusNotSignedIn,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonLoginFailed,
			RecoveryCommand: loginAndBindHint(cfg.appName),
		}, clikit.Configf("owner daemon returned an empty login transaction ID")
	}
	verifyURL, userCode, valid := resolveSafeVerificationTarget(beginResp, cfg.target.Server)
	if !valid {
		auth.CancelNativeLogin(ctx, cfg.provider, txID)
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusNotSignedIn,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonInvalidVerificationURL,
			RecoveryCommand: loginAndBindHint(cfg.appName),
		}, clikit.Configf("owner daemon returned an invalid browser verification URL")
	}
	writeSetupVerificationInstructions(cfg.progress, verifyURL, userCode)

	pollResp, pollErr := auth.PollNativeLogin(ctx, cfg.provider, beginResp, cfg.pollIntervalFloor)
	if pollErr != nil {
		return handleSetupPollError(ctx, cfg, txID, pollErr)
	}
	return finishSetupPostLogin(ctx, cfg, pollResp)
}

func finishSetupPostLogin(
	ctx context.Context,
	cfg normalizedSetupConfig,
	pollResp ownercontract.LoginResponse,
) (SetupOwnerResult, error) {
	ident, err := resolveApprovedIdentity(ctx, cfg.provider, pollResp)
	if err != nil {
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusSignedIn,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonLoginFailed,
			RecoveryCommand: statusCommandHint(cfg.appName),
		}, err
	}
	if !sessionMatchesTargetEndpoints(ident, cfg.target) {
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusConflict,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonOtherServer,
			UserID:          ident.UserID,
			TeamID:          ident.TeamID,
			SessionID:       ident.SessionID,
			RecoveryCommand: statusCommandHint(cfg.appName),
		}, clikit.Configf("signed-in session server does not match the setup target")
	}
	if ident.TeamID != cfg.target.TenantID {
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusSignedIn,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonTeamMismatch,
			UserID:          ident.UserID,
			TeamID:          ident.TeamID,
			SessionID:       ident.SessionID,
			RecoveryCommand: teamSwitchBindHint(cfg.appName, cfg.target.TenantID),
		}, nil
	}
	return runSetupWorkspaceBind(ctx, cfg, ident)
}

func runSetupForActiveSession(
	ctx context.Context,
	cfg normalizedSetupConfig,
	st ownercontract.StatusResponse,
) (SetupOwnerResult, error) {
	ident := identityFromStatus(st)
	if !sessionMatchesTargetEndpoints(ident, cfg.target) {
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusConflict,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonOtherServer,
			UserID:          ident.UserID,
			TeamID:          ident.TeamID,
			SessionID:       ident.SessionID,
			RecoveryCommand: statusCommandHint(cfg.appName),
		}, nil
	}
	if ident.TeamID != cfg.target.TenantID {
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusSignedIn,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonTeamMismatch,
			UserID:          ident.UserID,
			TeamID:          ident.TeamID,
			SessionID:       ident.SessionID,
			RecoveryCommand: teamSwitchBindHint(cfg.appName, cfg.target.TenantID),
		}, nil
	}
	if st.LocalWorkspace.Bound && strings.TrimSpace(st.LocalWorkspace.CredentialID) != "" {
		return SetupOwnerResult{
			OwnerStatus:   OwnerStatusSignedIn,
			BindingStatus: BindingStatusAlreadyBound,
			UserID:        ident.UserID,
			TeamID:        ident.TeamID,
			SessionID:     ident.SessionID,
			CredentialID:  strings.TrimSpace(st.LocalWorkspace.CredentialID),
		}, nil
	}
	if st.LinkBound && !st.LocalWorkspace.Bound {
		return SetupOwnerResult{
			OwnerStatus:     OwnerStatusConflict,
			BindingStatus:   BindingStatusNotBound,
			Reason:          SetupOwnerReasonOtherWorkspaceBound,
			UserID:          ident.UserID,
			TeamID:          ident.TeamID,
			SessionID:       ident.SessionID,
			RecoveryCommand: statusCommandHint(cfg.appName),
		}, nil
	}
	confirmed, declineRes, confirmErr := runSetupConfirm(ctx, cfg, SetupOwnerPrompt{
		Kind:          PromptBindExisting,
		Server:        cfg.target.Server,
		WorkspaceID:   cfg.target.WorkspaceID,
		TenantID:      cfg.target.TenantID,
		CurrentUserID: ident.UserID,
		CurrentTeamID: ident.TeamID,
	}, OwnerStatusSignedIn, ident, bindSessionHint(cfg.appName))
	if !confirmed {
		return declineRes, confirmErr
	}
	return runSetupWorkspaceBind(ctx, cfg, ident)
}

// runSetupWorkspaceBind always allocates a fresh Runtime and Invocation pinned to
// the caller's Provider and hardened HTTPClient so pre-login signed_out state is
// never cached and ambient CLI env variables cannot override the setup target.
func runSetupWorkspaceBind(
	ctx context.Context,
	cfg normalizedSetupConfig,
	ident sessionIdentity,
) (SetupOwnerResult, error) {
	freshRT := runtime.New(runtime.Config{
		OwnerProvider: cfg.provider,
		HTTPClient:    setupHTTPClient(cfg.target.Server, cfg.httpClient),
	})
	freshApp := clikit.NewApp(cfg.appName, "")
	freshApp.Stdout = cfg.stdout
	freshApp.Stderr = cfg.stderr
	freshApp.Getenv = func(string) string { return "" }
	freshInv := &clikit.Invocation{
		App:     freshApp,
		NoInput: true,
		Stdin:   strings.NewReader(""),
		Stdout:  cfg.stdout,
		Stderr:  cfg.stderr,
	}
	bindRes, err := workspace.BindLocalWorkspace(ctx, freshRT, freshInv, workspace.BindOptions{
		Yes:                     true,
		RequireStaticCredential: true,
		ExpectedWorkspaceID:     cfg.target.WorkspaceID,
		ExpectedTenantID:        cfg.target.TenantID,
		ExpectedServer:          cfg.target.Server,
		ExpectedConnector:       cfg.target.Connector,
	})
	if err != nil {
		return classifySetupBindError(ctx, cfg, ident, err)
	}
	status := BindingStatusBound
	if bindRes.AlreadyBound {
		status = BindingStatusAlreadyBound
	}
	sessionID := strings.TrimSpace(bindRes.SessionID)
	if sessionID == "" {
		sessionID = ident.SessionID
	}
	return SetupOwnerResult{
		OwnerStatus:   OwnerStatusSignedIn,
		BindingStatus: status,
		UserID:        ident.UserID,
		TeamID:        ident.TeamID,
		SessionID:     sessionID,
		CredentialID:  strings.TrimSpace(bindRes.CredentialID),
	}, nil
}

func runSetupConfirm(
	ctx context.Context,
	cfg normalizedSetupConfig,
	prompt SetupOwnerPrompt,
	ownerStatus string,
	ident sessionIdentity,
	recovery string,
) (bool, SetupOwnerResult, error) {
	base := SetupOwnerResult{
		OwnerStatus:     ownerStatus,
		BindingStatus:   BindingStatusNotBound,
		UserID:          ident.UserID,
		TeamID:          ident.TeamID,
		SessionID:       ident.SessionID,
		RecoveryCommand: recovery,
	}
	if cfg.confirm == nil {
		base.Reason = SetupOwnerReasonTTYError
		return false, base, clikit.Configf("interactive confirmation is unavailable")
	}
	ok, err := cfg.confirm(prompt)
	if err != nil {
		return classifySetupConfirmError(ctx, base, err)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		base.Reason = SetupOwnerReasonCanceled
		base.Interrupted = true
		return false, base, context.Canceled
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		base.Reason = SetupOwnerReasonTimeout
		return false, base, context.DeadlineExceeded
	}
	if !ok {
		base.Reason = SetupOwnerReasonDeclined
		return false, base, nil
	}
	return true, SetupOwnerResult{}, nil
}

func classifySetupConfirmError(ctx context.Context, base SetupOwnerResult, err error) (bool, SetupOwnerResult, error) {
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		base.Reason = SetupOwnerReasonCanceled
		base.Interrupted = true
		return false, base, context.Canceled
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		base.Reason = SetupOwnerReasonTimeout
		return false, base, context.DeadlineExceeded
	case errors.Is(err, io.EOF):
		base.Reason = SetupOwnerReasonEOF
		return false, base, io.EOF
	case errors.Is(err, ErrConfirmationInvalidInput):
		base.Reason = SetupOwnerReasonInvalidInput
		return false, base, ErrConfirmationInvalidInput
	default:
		base.Reason = SetupOwnerReasonTTYError
		return false, base, clikit.Configf("interactive confirmation terminal failed")
	}
}

func handleSetupPollError(
	ctx context.Context,
	cfg normalizedSetupConfig,
	txID string,
	pollErr error,
) (SetupOwnerResult, error) {
	res := SetupOwnerResult{
		OwnerStatus:     OwnerStatusNotSignedIn,
		BindingStatus:   BindingStatusNotBound,
		RecoveryCommand: loginAndBindHint(cfg.appName),
	}
	if errors.Is(pollErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		auth.CancelNativeLogin(ctx, cfg.provider, txID)
		res.Reason = SetupOwnerReasonCanceled
		res.Interrupted = true
		return res, context.Canceled
	}
	if errors.Is(pollErr, context.DeadlineExceeded) ||
		errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		errors.Is(pollErr, clikit.ErrDevicePollTimeout) {
		auth.CancelNativeLogin(ctx, cfg.provider, txID)
		res.Reason = SetupOwnerReasonTimeout
		return res, pollErr
	}
	return classifyTerminalPollError(cfg.appName, res, pollErr)
}

func classifyTerminalPollError(appName string, res SetupOwnerResult, pollErr error) (SetupOwnerResult, error) {
	switch {
	case errors.Is(pollErr, auth.ErrNativeLoginDenied):
		res.Reason = SetupOwnerReasonDenied
	case errors.Is(pollErr, auth.ErrNativeLoginExpired):
		res.Reason = SetupOwnerReasonExpired
	case errors.Is(pollErr, auth.ErrNativeLoginCanceled):
		res.Reason = SetupOwnerReasonCanceled
	case errors.Is(pollErr, ownercontract.ErrDaemonUnavailable):
		res.OwnerStatus = OwnerStatusUnavailable
		res.Reason = SetupOwnerReasonDaemonUnavailable
		res.RecoveryCommand = statusAndDaemonHint(appName)
	case errors.Is(pollErr, ownercontract.ErrConflict):
		res.OwnerStatus = OwnerStatusConflict
		res.Reason = SetupOwnerReasonLoginFailed
		res.RecoveryCommand = statusCommandHint(appName)
	default:
		res.Reason = SetupOwnerReasonLoginFailed
	}
	return res, pollErr
}

func classifyInitialStatusError(ctx context.Context, appName string, err error) (SetupOwnerResult, error) {
	res := SetupOwnerResult{
		OwnerStatus:     OwnerStatusUnavailable,
		BindingStatus:   BindingStatusNotBound,
		RecoveryCommand: statusAndDaemonHint(appName),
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

func classifyBeginLoginError(ctx context.Context, appName string, err error) (SetupOwnerResult, error) {
	res := SetupOwnerResult{
		OwnerStatus:     OwnerStatusNotSignedIn,
		BindingStatus:   BindingStatusNotBound,
		RecoveryCommand: loginAndBindHint(appName),
	}
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		res.Reason = SetupOwnerReasonCanceled
		res.Interrupted = true
		return res, context.Canceled
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		res.Reason = SetupOwnerReasonTimeout
		return res, err
	case errors.Is(err, ownercontract.ErrConflict):
		res.OwnerStatus = OwnerStatusConflict
		res.Reason = SetupOwnerReasonAuthorizing
		res.RecoveryCommand = statusCommandHint(appName)
		return res, runtime.MapOwnerError(err)
	case errors.Is(err, ownercontract.ErrDaemonUnavailable):
		res.OwnerStatus = OwnerStatusUnavailable
		res.Reason = SetupOwnerReasonDaemonUnavailable
		res.RecoveryCommand = statusAndDaemonHint(appName)
		return res, runtime.MapOwnerError(err)
	default:
		res.Reason = SetupOwnerReasonLoginFailed
		return res, runtime.MapOwnerError(err)
	}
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
		RecoveryCommand: bindSessionHint(cfg.appName),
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
			base.RecoveryCommand = bindSessionHint(appName)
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
	switch {
	case errors.Is(err, workspace.ErrStaticCredentialMissing):
		base.Reason = SetupOwnerReasonStaticCredentialMissing
		return base, workspace.ErrStaticCredentialMissing
	case errors.Is(err, workspace.ErrBindTargetMismatch):
		base.OwnerStatus = OwnerStatusConflict
		base.BindingStatus = BindingStatusNotBound
		base.Reason = SetupOwnerReasonTargetMismatch
		base.RecoveryCommand = statusCommandHint(cfg.appName)
		return base, err
	case errors.Is(err, workspace.ErrOtherWorkspaceBound):
		base.OwnerStatus = OwnerStatusConflict
		base.BindingStatus = BindingStatusNotBound
		base.Reason = SetupOwnerReasonOtherWorkspaceBound
		base.RecoveryCommand = statusCommandHint(cfg.appName)
		return base, err
	case errors.Is(err, workspace.ErrBindTeamMismatch):
		base.BindingStatus = BindingStatusNotBound
		base.Reason = SetupOwnerReasonTeamMismatch
		base.RecoveryCommand = teamSwitchBindHint(cfg.appName, cfg.target.TenantID)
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
	case errors.Is(err, ownercontract.ErrRevisionMismatch):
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
		base.RecoveryCommand = loginAndBindHint(appName)
		return base, clikit.Configf("owner session is no longer active")
	default:
		base.Reason = SetupOwnerReasonBindFailed
		return base, clikit.Configf("workspace native session binding failed")
	}
}

func resolveApprovedIdentity(
	ctx context.Context,
	provider runtime.OwnerProvider,
	pollResp ownercontract.LoginResponse,
) (sessionIdentity, error) {
	if pollResp.Context != nil {
		return sessionIdentity{
			UserID:    strings.TrimSpace(pollResp.Context.UserID),
			TeamID:    strings.TrimSpace(pollResp.Context.TeamID),
			SessionID: strings.TrimSpace(pollResp.Context.SessionID),
			Server:    strings.TrimSpace(pollResp.Context.Server),
			Connector: strings.TrimSpace(pollResp.Context.Connector),
		}, nil
	}
	st, err := provider.Status(ctx, ownercontract.StatusRequest{})
	if err != nil {
		return sessionIdentity{}, runtime.MapOwnerError(err)
	}
	if st.Mode != ownercontract.ModeActive {
		return sessionIdentity{}, runtime.OwnerModeError(st.Mode, st.Revision)
	}
	return identityFromStatus(st), nil
}

func identityFromStatus(st ownercontract.StatusResponse) sessionIdentity {
	return sessionIdentity{
		UserID:    strings.TrimSpace(st.UserID),
		TeamID:    strings.TrimSpace(st.TeamID),
		SessionID: strings.TrimSpace(st.SessionID),
		Server:    strings.TrimSpace(st.Server),
		Connector: strings.TrimSpace(st.Connector),
	}
}

func resolveSafeVerificationTarget(resp ownercontract.LoginResponse, targetServer string) (string, string, bool) {
	userCode := strings.TrimSpace(resp.UserCode)
	if !isSafeUserCode(userCode) {
		return "", "", false
	}
	allowLoopbackHTTP := isLoopbackPlainHTTP(targetServer)
	complete := strings.TrimSpace(resp.VerificationURIComplete)
	if validateVerificationURL(complete, userCode, true, allowLoopbackHTTP) {
		return complete, userCode, true
	}
	fallback := strings.TrimSpace(resp.VerificationURI)
	if validateVerificationURL(fallback, userCode, false, allowLoopbackHTTP) {
		return fallback, userCode, true
	}
	return "", "", false
}

func validateVerificationURL(raw, userCode string, requireUserCode, allowLoopbackHTTP bool) bool {
	if raw == "" || len(raw) > maxSetupVerifyURLLen || hasUnsafeURLChar(raw) || containsSecretMarker(raw) {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" || parsed.User != nil || parsed.Host == "" ||
		parsed.Fragment != "" || parsed.RawFragment != "" {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if !isAllowedVerifySchemeHost(scheme, parsed.Host, parsed.Hostname(), allowLoopbackHTTP) {
		return false
	}
	if hasUnsafeTerminalRune(parsed.Path) {
		return false
	}
	return validateVerificationQuery(parsed.RawQuery, userCode, requireUserCode)
}

func isAllowedVerifySchemeHost(scheme, host, hostname string, allowLoopbackHTTP bool) bool {
	switch scheme {
	case "https":
	case "http":
		if !allowLoopbackHTTP || !isLoopbackHost(hostname) {
			return false
		}
	default:
		return false
	}
	_, err := clikit.ParseWorkspaceOrigin(scheme + "://" + host)
	return err == nil
}

func validateVerificationQuery(rawQuery, userCode string, requireUserCode bool) bool {
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return false
	}
	for k, items := range vals {
		if hasUnsafeTerminalRune(k) || containsSecretMarker(k) {
			return false
		}
		for _, v := range items {
			if hasUnsafeTerminalRune(v) || containsSecretMarker(v) {
				return false
			}
		}
	}
	modes := vals[verifyModeQueryParam]
	if len(modes) != 1 || modes[0] != verifyModeNativeValue {
		return false
	}
	codes, hasCode := vals[verifyUserCodeParam]
	if requireUserCode {
		return hasCode && len(codes) == 1 && codes[0] == userCode
	}
	if hasCode {
		return len(codes) == 1 && codes[0] == userCode
	}
	return true
}

func writeSetupVerificationInstructions(w io.Writer, verifyURL, userCode string) {
	_, _ = fmt.Fprintf(w, "Verification code: %s\n", userCode)
	_, _ = fmt.Fprintf(w, "Open this URL in a browser to continue:\n\n  %s\n\n", verifyURL)
	_, _ = fmt.Fprintln(w, "Waiting for browser approval...")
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

func normalizeSetupTarget(raw SetupOwnerTarget) (SetupOwnerTarget, bool) {
	server, ok := runtime.NormalizeCanonicalServerURL(raw.Server)
	if !ok {
		return SetupOwnerTarget{}, false
	}
	connector, connOK := runtime.NormalizeCanonicalServerURL(raw.Connector)
	if !connOK {
		return SetupOwnerTarget{}, false
	}
	workspaceID := strings.TrimSpace(raw.WorkspaceID)
	tenantID := strings.TrimSpace(raw.TenantID)
	if !isSafeIdentifier(workspaceID) || !isSafeIdentifier(tenantID) {
		return SetupOwnerTarget{}, false
	}
	return SetupOwnerTarget{
		Server:      server,
		Connector:   connector,
		WorkspaceID: workspaceID,
		TenantID:    tenantID,
	}, true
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

func formatSetupClientName(workspaceID, tenantID string) string {
	name := fmt.Sprintf("Memoh setup: bind %s to %s", workspaceID, tenantID)
	if len(name) > maxSetupClientNameLen {
		return name[:maxSetupClientNameLen]
	}
	return name
}

func sanitizeAppName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasUnsafeTerminalRune(trimmed) || containsSecretMarker(trimmed) {
		return runtime.AppName
	}
	return trimmed
}

func isSafeUserCode(code string) bool {
	if code == "" || len(code) > maxSetupUserCodeLen || containsSecretMarker(code) {
		return false
	}
	for _, r := range code {
		if unicode.IsSpace(r) || isUnsafeTerminalRune(r) {
			return false
		}
	}
	return true
}

func isSafeIdentifier(id string) bool {
	if id == "" || len(id) > maxSetupIdentifierLen || containsSecretMarker(id) {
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

func isLoopbackPlainHTTP(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

func isLoopbackHost(hostname string) bool {
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostname), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == "" && addr.Unmap().IsLoopback()
}

func hasUnsafeURLChar(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || isUnsafeTerminalRune(r) {
			return true
		}
	}
	return false
}

func hasUnsafeTerminalRune(s string) bool {
	return strings.IndexFunc(s, isUnsafeTerminalRune) >= 0
}

func isUnsafeTerminalRune(r rune) bool {
	return !unicode.IsPrint(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

func containsSecretMarker(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "mc_wk_") ||
		strings.Contains(lower, "mc_enr_") ||
		strings.Contains(lower, "mc_pat_") ||
		strings.Contains(lower, "mc_tk_")
}

func loginAndBindHint(appName string) string {
	return appName + " config login --bind-workspace"
}

func bindSessionHint(appName string) string {
	return appName + " workspace bind-session"
}

func teamSwitchBindHint(appName, tenantID string) string {
	return fmt.Sprintf("%s team switch %s && %s workspace bind-session", appName, tenantID, appName)
}

func statusCommandHint(appName string) string {
	return appName + " config status"
}

func statusAndDaemonHint(appName string) string {
	return fmt.Sprintf("%s config status && %s daemon status", appName, appName)
}
