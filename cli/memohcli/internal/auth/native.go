package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/workspace"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	nativeCancelTimeout = 2 * time.Second

	nativePollStatusPending  = "pending"
	nativePollStatusSlowDown = "slow_down"
	nativePollStatusApproved = "approved"
	nativePollStatusDenied   = "denied"
	nativePollStatusExpired  = "expired"
	nativePollStatusCanceled = "canceled"
)

var (
	// ErrNativeLoginDenied reports that the user denied the device authorization request.
	ErrNativeLoginDenied = errors.New("device sign-in was denied")
	// ErrNativeLoginExpired reports that the device authorization code expired on the server.
	ErrNativeLoginExpired = errors.New("device sign-in code expired")
	// ErrNativeLoginCanceled reports that the login transaction was canceled.
	ErrNativeLoginCanceled = errors.New("device sign-in was canceled")
)

type nativeLoginStatusError struct {
	cfg      *clikit.ConfigError
	sentinel error
}

type nativeLoginResult struct {
	AuthSource        string `json:"auth_source"`
	Mode              string `json:"mode"`
	Server            string `json:"server"`
	Connector         string `json:"connector,omitempty"`
	UserID            string `json:"user_id,omitempty"`
	TeamID            string `json:"team_id,omitempty"`
	SessionID         string `json:"session_id,omitempty"`
	Revision          uint64 `json:"revision"`
	ContextGeneration uint64 `json:"context_generation,omitzero"`
	LinkBound         bool   `json:"link_bound,omitzero"`
	WorkspaceID       string `json:"workspace_id,omitempty"`
	CredentialID      string `json:"credential_id,omitempty"`
}

type ownerStatusResult struct {
	AuthSource        string    `json:"auth_source"`
	Mode              string    `json:"mode"`
	Authenticated     bool      `json:"authenticated"`
	Server            string    `json:"server,omitempty"`
	Connector         string    `json:"connector,omitempty"`
	UserID            string    `json:"user_id,omitempty"`
	TeamID            string    `json:"team_id,omitempty"`
	SessionID         string    `json:"session_id,omitempty"`
	Revision          uint64    `json:"revision"`
	ContextGeneration uint64    `json:"context_generation,omitzero"`
	ExpiresAt         time.Time `json:"expires_at,omitzero"`
	LinkBound         bool      `json:"link_bound"`
}

type nativeLogoutResult struct {
	AuthSource       string `json:"auth_source"`
	SignedOut        bool   `json:"signed_out"`
	LocalCleared     bool   `json:"local_cleared"`
	RemoteRevocation string `json:"remote_revocation"`
	LinkClosed       bool   `json:"link_closed"`
	SessionID        string `json:"session_id,omitempty"`
	Warning          string `json:"warning,omitempty"`
}

func (e *nativeLoginStatusError) Error() string { return e.cfg.Error() }

func (e *nativeLoginStatusError) Unwrap() []error { return []error{e.cfg, e.sentinel} }

// PollNativeLogin polls an in-flight native owner login transaction until it is
// approved, rejected, expired, canceled, or exceeds its expiration deadline.
func PollNativeLogin(
	ctx context.Context,
	provider runtime.OwnerProvider,
	beginResp ownercontract.LoginResponse,
	pollIntervalOverride time.Duration,
) (ownercontract.LoginResponse, error) {
	interval := time.Duration(max(beginResp.IntervalSeconds, defaultPollSec)) * time.Second
	fixedInterval := false
	if pollIntervalOverride > 0 {
		interval = pollIntervalOverride
		fixedInterval = true
	}
	expiresIn := time.Duration(defaultDeviceExpiresSec) * time.Second
	if beginResp.ExpiresAt != nil && !beginResp.ExpiresAt.IsZero() {
		rem := time.Until(*beginResp.ExpiresAt)
		if rem <= 0 {
			return ownercontract.LoginResponse{}, clikit.NewDevicePollTimeoutError("")
		}
		expiresIn = rem
	}
	return clikit.PollDeviceToken(ctx, clikit.DevicePollConfig{
		Interval:          interval,
		SlowDownIncrement: slowDownBump,
		FixedInterval:     fixedInterval,
		ExpiresIn:         expiresIn,
	}, func(pollCtx context.Context) (ownercontract.LoginResponse, string, error) {
		resp, err := provider.Login(pollCtx, ownercontract.LoginRequest{
			Action:        ownercontract.LoginActionPoll,
			TransactionID: beginResp.TransactionID,
		})
		if err != nil {
			return ownercontract.LoginResponse{}, "", runtime.MapOwnerError(err)
		}
		return classifyNativePollResponse(resp)
	})
}

// CancelNativeLogin best-effort cancels the caller's own in-flight native login
// transaction using a bounded detached context so Ctrl+C teardown can still complete.
func CancelNativeLogin(ctx context.Context, provider runtime.OwnerProvider, txID string) {
	txID = strings.TrimSpace(txID)
	if provider == nil || txID == "" {
		return
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nativeCancelTimeout)
	defer cancel()
	_, _ = provider.Login(cancelCtx, ownercontract.LoginRequest{
		Action:        ownercontract.LoginActionCancel,
		TransactionID: txID,
	})
}

func runLogin(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	if rt.ManagedMarker(inv) != "" {
		_, storeErr := rt.Store(inv)
		return storeErr
	}
	backendOverride, err := resolveLoginServerOverride(inv)
	if err != nil {
		return err
	}
	if tok, ok, tokErr := resolveLoginStaticToken(inv); tokErr != nil {
		return tokErr
	} else if ok {
		if inv.Bool(flagBindWorkspace) {
			return clikit.Usagef("--%s is only supported with native owner daemon login", flagBindWorkspace)
		}
		return bindStaticToken(ctx, rt, inv, tok, backendOverride)
	}
	scopes := clikit.SplitCSV(inv.String(flagScopes))
	clientName := inv.String(flagName)
	scopedTenantID := inv.String(flagScopedTenantID)
	if inv.Bool(flagPrompt) {
		if inv.Bool(flagBindWorkspace) {
			return clikit.Usagef("--%s is only supported with native owner daemon login", flagBindWorkspace)
		}
		return loginPrompt(ctx, rt, inv, backendOverride, inv.String(flagEmail), inv.Bool(flagOTP), clientName, scopes, scopedTenantID)
	}
	if useLegacyPATLogin(rt, inv) {
		if inv.Bool(flagBindWorkspace) {
			return clikit.Usagef("--%s is only supported with native owner daemon login", flagBindWorkspace)
		}
		return loginDevice(ctx, rt, inv, backendOverride, inv.Bool(flagNoBrowser), clientName, scopes, scopedTenantID)
	}
	return loginNativeOrLegacy(ctx, rt, inv, backendOverride, inv.Bool(flagNoBrowser), clientName, scopes, scopedTenantID)
}

func useLegacyPATLogin(rt *runtime.Runtime, inv *clikit.Invocation) bool {
	return inv.Bool(flagPAT) ||
		rt.ProfileName(inv) != "" ||
		inv.FlagSet(flagScopes) ||
		inv.FlagSet(flagScopedTenantID)
}

func loginNativeOrLegacy(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	backendOverride string,
	noBrowser bool,
	clientName string,
	scopes []string,
	scopedTenantID string,
) error {
	provider, hasState := rt.OwnerClient(inv)
	if provider == nil {
		return loginWithoutOwnerProvider(ctx, rt, inv, hasState, backendOverride, noBrowser, clientName, scopes, scopedTenantID)
	}
	serverArg := backendOverride
	if serverArg == "" {
		serverArg = rt.ExplicitServerURL(inv)
	}
	st, statusErr := provider.Status(ctx, ownercontract.StatusRequest{})
	if statusErr != nil {
		return handleNativeLoginStatusError(ctx, rt, inv, hasState, statusErr, backendOverride, noBrowser, clientName, scopes, scopedTenantID)
	}
	if st.Mode == ownercontract.ModeActive {
		return handleAlreadyActiveLogin(ctx, rt, inv, provider, st, serverArg)
	}
	if noBrowser {
		if chanErr := requireTrustedNoBrowserChannel(inv); chanErr != nil {
			return chanErr
		}
	}
	beginResp, err := provider.Login(ctx, ownercontract.LoginRequest{
		Action:     ownercontract.LoginActionBegin,
		Server:     serverArg,
		ClientName: clientName,
	})
	if err != nil {
		if errors.Is(err, ownercontract.ErrDaemonUnavailable) && !hasState && !rt.HasExplicitOwnerProvider() {
			if inv.Bool(flagBindWorkspace) {
				return runtime.MapOwnerError(err)
			}
			return loginDevice(ctx, rt, inv, backendOverride, noBrowser, clientName, scopes, scopedTenantID)
		}
		return mapNativeLoginBeginError(err)
	}
	return completeNativeLogin(ctx, rt, inv, provider, beginResp, noBrowser)
}

func loginWithoutOwnerProvider(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	hasState bool,
	backendOverride string,
	noBrowser bool,
	clientName string,
	scopes []string,
	scopedTenantID string,
) error {
	if hasState {
		return runtime.MapOwnerError(ownercontract.ErrDaemonUnavailable)
	}
	if inv.Bool(flagBindWorkspace) {
		return clikit.UsageWithHint(
			"--bind-workspace requires a running local owner daemon",
			fmt.Sprintf("start the local daemon with '%s daemon start' or omit --bind-workspace", runtime.AppName),
		)
	}
	if noBrowser {
		if chanErr := requireTrustedNoBrowserChannel(inv); chanErr != nil {
			return chanErr
		}
	}
	return loginDevice(ctx, rt, inv, backendOverride, noBrowser, clientName, scopes, scopedTenantID)
}

func handleNativeLoginStatusError(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	hasState bool,
	statusErr error,
	backendOverride string,
	noBrowser bool,
	clientName string,
	scopes []string,
	scopedTenantID string,
) error {
	if !errors.Is(statusErr, ownercontract.ErrDaemonUnavailable) || hasState || rt.HasExplicitOwnerProvider() {
		return runtime.MapOwnerError(statusErr)
	}
	if inv.Bool(flagBindWorkspace) {
		return runtime.MapOwnerError(statusErr)
	}
	if noBrowser {
		if chanErr := requireTrustedNoBrowserChannel(inv); chanErr != nil {
			return chanErr
		}
	}
	return loginDevice(ctx, rt, inv, backendOverride, noBrowser, clientName, scopes, scopedTenantID)
}

func handleAlreadyActiveLogin(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	provider runtime.OwnerProvider,
	st ownercontract.StatusResponse,
	serverArg string,
) error {
	if serverArg != "" {
		if err := runtime.CheckOwnerServerMatch(serverArg, st.Server); err != nil {
			return err
		}
	}
	hasUnboundLocal := st.LocalWorkspace != nil &&
		strings.TrimSpace(st.LocalWorkspace.WorkspaceID) != "" &&
		!st.LocalWorkspace.Bound &&
		runtime.CheckOwnerServerMatch(st.LocalWorkspace.APIBase, st.Server) == nil
	if !hasUnboundLocal {
		return mapNativeLoginBeginError(ownercontract.ErrConflict)
	}
	res := nativeLoginResult{
		AuthSource:        string(runtime.AuthSourceOwnerDaemon),
		Mode:              string(st.Mode),
		Server:            st.Server,
		Connector:         st.Connector,
		UserID:            st.UserID,
		TeamID:            st.TeamID,
		SessionID:         st.SessionID,
		Revision:          st.Revision,
		ContextGeneration: st.ContextGeneration,
	}
	var err error
	res, err = maybeBindWorkspaceAfterLogin(ctx, rt, inv, provider, res)
	if err != nil {
		return err
	}
	return inv.Print(clikit.Result{Data: res, View: nativeLoginFields(res)})
}

func requireTrustedNoBrowserChannel(inv *clikit.Invocation) error {
	if hasTrustedNoBrowserChannel(inv) {
		return nil
	}
	return clikit.ConfigWithHint(
		"refusing to print a browser verification URL or device code without a trusted terminal or private output channel",
		"run '"+runtime.AppName+" config login --no-browser' from an interactive SSH/local terminal outside CI (with MEMOH_NO_INPUT unset) or redirect stderr to a private 0600 file",
	)
}

func hasTrustedNoBrowserChannel(inv *clikit.Invocation) bool {
	if inv == nil || isEnvTruthy(inv.Getenv(runtime.EnvNoInput)) {
		return false
	}
	if inv.FlagSet("no-input") && inv.NoInput {
		return false
	}
	f, ok := inv.Stderr.(*os.File)
	if !ok || f == nil {
		return false
	}
	if term.IsTerminal(int(f.Fd())) {
		return !inv.NoInput && !isEnvTruthy(inv.Getenv("CI"))
	}
	return isPrivateRegularStderrFile(f)
}

func isEnvTruthy(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if b, err := strconv.ParseBool(trimmed); err == nil {
		return b
	}
	switch strings.ToLower(trimmed) {
	case "yes", "y", "on":
		return true
	default:
		return false
	}
}

func mapNativeLoginBeginError(err error) error {
	if errors.Is(err, ownercontract.ErrConflict) {
		return &clikit.ExitError{
			Code: clikit.ExitTempFail,
			Err:  fmt.Errorf("an owner session or login flow is already active: %w", err),
			Hint: fmt.Sprintf("run '%s config status' or '%s config logout' first", runtime.AppName, runtime.AppName),
		}
	}
	if errors.Is(err, ownercontract.ErrInvalidRequest) {
		return &clikit.ExitError{
			Code: clikit.ExitConfig,
			Err:  fmt.Errorf("owner daemon rejected login request: %w", err),
			Hint: "pass --server https://... or configure the daemon default server",
		}
	}
	return runtime.MapOwnerError(err)
}

func completeNativeLogin(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	provider runtime.OwnerProvider,
	beginResp ownercontract.LoginResponse,
	noBrowser bool,
) error {
	txID := strings.TrimSpace(beginResp.TransactionID)
	if txID == "" {
		return clikit.Configf("owner daemon returned an empty login transaction ID")
	}
	targetURL := strings.TrimSpace(beginResp.VerificationURIComplete)
	if targetURL == "" {
		targetURL = strings.TrimSpace(beginResp.VerificationURI)
	}
	if code := strings.TrimSpace(beginResp.UserCode); code != "" {
		inv.Infof("Verification code: %s", code)
	}
	if targetURL != "" {
		clikit.OpenOrPrint(ctx, inv.Stderr, rt.BrowserOpener(), !noBrowser, targetURL)
	}
	inv.Infof("Waiting for browser approval...")

	pollResp, err := pollNativeLogin(ctx, rt, provider, beginResp)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, clikit.ErrDevicePollTimeout) {
			CancelNativeLogin(ctx, provider, txID)
		}
		return err
	}
	res := buildNativeLoginResult(pollResp)
	res, err = maybeBindWorkspaceAfterLogin(ctx, rt, inv, provider, res)
	if err != nil {
		return err
	}
	return inv.Print(clikit.Result{Data: res, View: nativeLoginFields(res)})
}

func maybeBindWorkspaceAfterLogin(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	provider runtime.OwnerProvider,
	res nativeLoginResult,
) (nativeLoginResult, error) {
	bindFlag := inv.Bool(flagBindWorkspace)
	st, err := provider.Status(ctx, ownercontract.StatusRequest{})
	if err != nil {
		if bindFlag {
			return res, runtime.MapOwnerError(err)
		}
		return res, nil
	}
	if st.LocalWorkspace == nil {
		if bindFlag {
			return res, clikit.ConfigWithHint(
				"signed in, but no locally registered workspace was found on this daemon",
				fmt.Sprintf("run '%s setup' first to register a workspace on this machine", runtime.AppName),
			)
		}
		return res, nil
	}
	if st.LocalWorkspace.Bound && strings.TrimSpace(st.LocalWorkspace.CredentialID) != "" {
		res.LinkBound = true
		res.WorkspaceID = st.LocalWorkspace.WorkspaceID
		res.CredentialID = st.LocalWorkspace.CredentialID
		return res, nil
	}
	if bindFlag {
		return runPostLoginWorkspaceBind(ctx, rt, inv, provider, st, res)
	}
	sameOrigin := runtime.CheckOwnerServerMatch(st.LocalWorkspace.APIBase, st.Server) == nil
	if !sameOrigin {
		return res, nil
	}
	return promptOrHintWorkspaceBindAfterLogin(ctx, rt, inv, provider, st, res)
}

func promptOrHintWorkspaceBindAfterLogin(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	_ runtime.OwnerProvider,
	st ownercontract.StatusResponse,
	res nativeLoginResult,
) (nativeLoginResult, error) {
	if workspace.IsInteractiveInput(inv) && !inv.JSON() {
		rev := st.Revision
		ctxGen := st.ContextGeneration
		bindRes, bindErr := workspace.BindLocalWorkspace(ctx, rt, inv, workspace.BindOptions{
			Yes:                       false,
			ExpectedWorkspaceID:       st.LocalWorkspace.WorkspaceID,
			ExpectedServer:            st.Server,
			ExpectedUserID:            st.UserID,
			ExpectedSessionID:         st.SessionID,
			ExpectedRevision:          &rev,
			ExpectedContextGeneration: &ctxGen,
		})
		if bindErr != nil {
			if errors.Is(bindErr, workspace.ErrBindCanceled) {
				inv.Infof("Run '%s workspace bind-session' to bind this workspace later.", runtime.AppName)
				return res, nil
			}
			return res, bindErr
		}
		return applyBindResultToLogin(res, bindRes), nil
	}
	inv.Infof("Local workspace %s is not bound to this session. Run '%s workspace bind-session --yes' to bind it explicitly.", st.LocalWorkspace.WorkspaceID, runtime.AppName)
	return res, nil
}

func runPostLoginWorkspaceBind(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	provider runtime.OwnerProvider,
	st ownercontract.StatusResponse,
	res nativeLoginResult,
) (nativeLoginResult, error) {
	// When a pending workspace binding migration exists from an earlier setup
	// replacement, require interactive confirmation instead of silently migrating.
	useYes := true
	if wsSt, wsErr := provider.WorkspaceStatus(ctx); wsErr == nil &&
		strings.TrimSpace(wsSt.PendingReplaceWorkspaceID) != "" &&
		strings.TrimSpace(wsSt.PendingReplaceCredentialID) != "" {
		useYes = false
	}
	rev := st.Revision
	ctxGen := st.ContextGeneration
	bindRes, err := workspace.BindLocalWorkspace(ctx, rt, inv, workspace.BindOptions{
		Yes:                       useYes,
		ExpectedWorkspaceID:       st.LocalWorkspace.WorkspaceID,
		ExpectedServer:            st.Server,
		ExpectedUserID:            st.UserID,
		ExpectedSessionID:         st.SessionID,
		ExpectedRevision:          &rev,
		ExpectedContextGeneration: &ctxGen,
	})
	if err != nil {
		return res, err
	}
	return applyBindResultToLogin(res, bindRes), nil
}

func applyBindResultToLogin(res nativeLoginResult, bindRes workspace.BindSessionResult) nativeLoginResult {
	res.LinkBound = bindRes.Bound
	res.WorkspaceID = bindRes.WorkspaceID
	res.CredentialID = bindRes.CredentialID
	if bindRes.Revision > 0 {
		res.Revision = bindRes.Revision
	}
	return res
}

func pollNativeLogin(
	ctx context.Context,
	rt *runtime.Runtime,
	provider runtime.OwnerProvider,
	beginResp ownercontract.LoginResponse,
) (ownercontract.LoginResponse, error) {
	return PollNativeLogin(ctx, provider, beginResp, rt.PollInterval())
}

func classifyNativePollResponse(resp ownercontract.LoginResponse) (ownercontract.LoginResponse, string, error) {
	switch strings.ToLower(strings.TrimSpace(resp.Status)) {
	case nativePollStatusPending:
		return ownercontract.LoginResponse{}, clikit.DevicePollPending, nil
	case nativePollStatusSlowDown:
		return ownercontract.LoginResponse{}, clikit.DevicePollSlowDown, nil
	case nativePollStatusApproved:
		return resp, "", nil
	case nativePollStatusDenied:
		return ownercontract.LoginResponse{}, "", &nativeLoginStatusError{
			cfg: &clikit.ConfigError{
				Message: ErrNativeLoginDenied.Error(),
				Hint:    fmt.Sprintf("run '%s config login' to try again", runtime.AppName),
			},
			sentinel: ErrNativeLoginDenied,
		}
	case nativePollStatusExpired:
		return ownercontract.LoginResponse{}, "", &nativeLoginStatusError{
			cfg: &clikit.ConfigError{
				Message: ErrNativeLoginExpired.Error(),
				Hint:    fmt.Sprintf("run '%s config login' to obtain a new verification code", runtime.AppName),
			},
			sentinel: ErrNativeLoginExpired,
		}
	case nativePollStatusCanceled:
		return ownercontract.LoginResponse{}, "", &nativeLoginStatusError{
			cfg:      &clikit.ConfigError{Message: ErrNativeLoginCanceled.Error()},
			sentinel: ErrNativeLoginCanceled,
		}
	default:
		return ownercontract.LoginResponse{}, "", clikit.Configf("unexpected native login status %q", resp.Status)
	}
}

func buildNativeLoginResult(resp ownercontract.LoginResponse) nativeLoginResult {
	res := nativeLoginResult{
		AuthSource: string(runtime.AuthSourceOwnerDaemon),
		Mode:       string(ownercontract.ModeActive),
	}
	if resp.Context != nil {
		res.Server = resp.Context.Server
		res.Connector = resp.Context.Connector
		res.UserID = resp.Context.UserID
		res.TeamID = resp.Context.TeamID
		res.SessionID = resp.Context.SessionID
		res.Revision = resp.Context.Revision
		res.ContextGeneration = resp.Context.ContextGeneration
	}
	return res
}

func nativeLoginFields(res nativeLoginResult) clikit.Fields {
	fields := clikit.Fields{
		{Key: fieldAuthSource, Value: res.AuthSource},
		{Key: "mode", Value: res.Mode},
		{Key: fieldServer, Value: res.Server},
	}
	if res.Connector != "" {
		fields = append(fields, clikit.Field{Key: "connector", Value: res.Connector})
	}
	if res.UserID != "" {
		fields = append(fields, clikit.Field{Key: "user_id", Value: res.UserID})
	}
	if res.TeamID != "" {
		fields = append(fields, clikit.Field{Key: fieldTeamID, Value: res.TeamID})
	}
	if res.SessionID != "" {
		fields = append(fields, clikit.Field{Key: fieldSessionID, Value: res.SessionID})
	}
	fields = append(fields, clikit.Field{Key: "revision", Value: strconv.FormatUint(res.Revision, 10)})
	if res.WorkspaceID != "" {
		fields = append(fields, clikit.Field{Key: "workspace_id", Value: res.WorkspaceID})
	}
	if res.CredentialID != "" {
		fields = append(fields, clikit.Field{Key: "credential_id", Value: res.CredentialID})
	}
	if res.LinkBound {
		fields = append(fields, clikit.Field{Key: "link_bound", Value: "true"})
	}
	return fields
}

func runNativeStatus(inv *clikit.Invocation, rc *runtime.ResolvedContext) error {
	if rc.OwnerUnavailable || rc.OwnerErr != nil {
		return runtime.MapOwnerError(rc.OwnerErr)
	}
	if rc.OwnerMode == ownercontract.ModeActive {
		if err := runtime.CheckOwnerServerMatch(rc.ExplicitServer, rc.APIBase); err != nil {
			return err
		}
	}
	var expiresAt time.Time
	if rc.OwnerExpiresAt != nil {
		expiresAt = rc.OwnerExpiresAt.UTC()
	}
	res := ownerStatusResult{
		AuthSource:        string(runtime.AuthSourceOwnerDaemon),
		Mode:              string(rc.OwnerMode),
		Authenticated:     rc.OwnerMode == ownercontract.ModeActive,
		Server:            rc.APIBase,
		Connector:         rc.ConnectorBase,
		UserID:            rc.UserID,
		TeamID:            rc.TeamID,
		SessionID:         rc.SessionID,
		Revision:          rc.Revision,
		ContextGeneration: rc.ContextGeneration,
		ExpiresAt:         expiresAt,
		LinkBound:         rc.OwnerLinkBound,
	}
	return inv.Print(clikit.Result{Data: res, View: ownerStatusFields(res)})
}

func ownerStatusFields(res ownerStatusResult) clikit.Fields {
	expires := ""
	if !res.ExpiresAt.IsZero() {
		expires = res.ExpiresAt.UTC().Format(time.RFC3339)
	}
	fields := clikit.Fields{
		{Key: fieldAuthSource, Value: res.AuthSource},
		{Key: "mode", Value: res.Mode},
		{Key: "authenticated", Value: strconv.FormatBool(res.Authenticated)},
		{Key: fieldServer, Value: res.Server},
	}
	if res.Connector != "" {
		fields = append(fields, clikit.Field{Key: "connector", Value: res.Connector})
	}
	fields = append(fields,
		clikit.Field{Key: "user_id", Value: res.UserID},
		clikit.Field{Key: fieldTeamID, Value: res.TeamID},
		clikit.Field{Key: fieldSessionID, Value: res.SessionID},
		clikit.Field{Key: "revision", Value: strconv.FormatUint(res.Revision, 10)},
		clikit.Field{Key: fieldExpiresAt, Value: expires},
		clikit.Field{Key: "link_bound", Value: strconv.FormatBool(res.LinkBound)},
	)
	return fields
}

func runNativeLogout(ctx context.Context, inv *clikit.Invocation, rc *runtime.ResolvedContext) error {
	if rc.OwnerUnavailable || rc.OwnerErr != nil || rc.AccessProvider == nil {
		return runtime.MapOwnerError(rc.OwnerErr)
	}
	resp, err := rc.AccessProvider.Logout(ctx, ownercontract.LogoutRequest{
		ExpectedRevision: rc.Revision,
	})
	if err != nil {
		return runtime.MapOwnerError(err)
	}
	res := buildNativeLogoutResult(resp)
	return inv.Print(clikit.Result{Data: res, View: nativeLogoutFields(res)})
}

func buildNativeLogoutResult(resp ownercontract.LogoutResponse) nativeLogoutResult {
	res := nativeLogoutResult{
		AuthSource:       string(runtime.AuthSourceOwnerDaemon),
		SignedOut:        resp.LocalCleared,
		LocalCleared:     resp.LocalCleared,
		RemoteRevocation: string(resp.RemoteRevocation),
		LinkClosed:       resp.LinkClosed,
		SessionID:        strings.TrimSpace(resp.SessionID),
	}
	if resp.RemoteRevocation == ownercontract.RemoteRevocationUnconfirmed {
		if res.SessionID != "" {
			res.Warning = fmt.Sprintf(
				"local credentials were cleared, but remote session revocation is unconfirmed; verify or revoke session %s in account settings",
				res.SessionID,
			)
		} else {
			res.Warning = "local credentials were cleared, but remote session revocation is unconfirmed; verify active sessions in account settings"
		}
	}
	return res
}

func nativeLogoutFields(res nativeLogoutResult) clikit.Fields {
	fields := clikit.Fields{
		{Key: fieldAuthSource, Value: res.AuthSource},
		{Key: "local_cleared", Value: strconv.FormatBool(res.LocalCleared)},
		{Key: "remote_revocation", Value: res.RemoteRevocation},
		{Key: "link_closed", Value: strconv.FormatBool(res.LinkClosed)},
	}
	if res.SessionID != "" {
		fields = append(fields, clikit.Field{Key: fieldSessionID, Value: res.SessionID})
	}
	if res.Warning != "" {
		fields = append(fields, clikit.Field{Key: "warning", Value: res.Warning})
	}
	return fields
}
