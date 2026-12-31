package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	memohcliruntime "github.com/felinics/memoh/v2/cli/memohcli/runtime"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	exitCodeInterrupted = 130

	defaultOwnerIPCWaitTimeout  = 10 * time.Second
	defaultOwnerIPCPollInterval = 50 * time.Millisecond
	defaultOwnerIPCProbeTimeout = 2 * time.Second
	defaultNativeLinkAckTimeout = 5 * time.Second

	envCI = "CI"

	setupLoginBindHint    = "memoh config login --bind-workspace"
	setupBindSessionHint  = "memoh workspace bind-session"
	setupConfigStatusHint = "memoh config status"
	setupDaemonStatusHint = "memoh daemon status"
	setupBothStatusHint   = "memoh config status && memoh daemon status"
)

const (
	nativeAckNotApplicable uint8 = iota
	nativeAckConfirmed
	nativeAckReconnecting
	nativeAckSessionChanged
)

type setupOwnerSkipDecision struct {
	silent   bool
	reason   string
	recovery string
}

type setupOwnerGuidanceDeps struct {
	lookupEnv         func(string) (string, bool)
	hasControllingTTY func() bool
	confirmTTY        func(context.Context, confirmationPrompt) (bool, error)
	ipcWaitTimeout    time.Duration
	ipcPollInterval   time.Duration
	nativeAckTimeout  time.Duration
	pollIntervalFloor time.Duration
	httpClientFactory func(string) *http.Client
	providerFactory   func(context.Context, setupMachineOutcome, time.Duration, time.Duration) (memohcliruntime.OwnerProvider, error)
}

func defaultSetupOwnerGuidanceDeps() setupOwnerGuidanceDeps {
	return setupOwnerGuidanceDeps{
		lookupEnv:         os.LookupEnv,
		hasControllingTTY: hasControllingTerminal,
		confirmTTY:        promptControllingTerminalYesNo,
		ipcWaitTimeout:    defaultOwnerIPCWaitTimeout,
		ipcPollInterval:   defaultOwnerIPCPollInterval,
		nativeAckTimeout:  defaultNativeLinkAckTimeout,
		httpClientFactory: newSetupOwnerHTTPClient,
		providerFactory:   waitForPinnedOwnerProvider,
	}
}

func runPostSetupOwnerGuidance(
	ctx context.Context,
	outcome setupMachineOutcome,
	stdout, stderr io.Writer,
	deps setupOwnerGuidanceDeps,
) int {
	deps = normalizeSetupOwnerGuidanceDeps(deps)
	skip, eligible := evaluateSetupOwnerEligibility(outcome, deps.lookupEnv, deps.hasControllingTTY)
	if !eligible {
		if !skip.silent {
			writeStandbyAwaitingBindSummary(stdout, outcome, skip.reason, skip.recovery)
		}
		return clikit.ExitOK
	}

	provider, err := deps.providerFactory(ctx, outcome, deps.ipcWaitTimeout, deps.ipcPollInterval)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			writeStandbyAwaitingBindSummary(stdout, outcome, memohcli.SetupOwnerReasonCanceled, setupLoginBindHint)
			return exitCodeInterrupted
		}
		writeStandbyAwaitingBindSummary(stdout, outcome, "owner daemon IPC unavailable", setupLoginBindHint)
		return clikit.ExitOK
	}

	return executePinnedSetupOwnerGuidance(ctx, outcome, provider, stdout, stderr, deps)
}

func executePinnedSetupOwnerGuidance(
	ctx context.Context,
	outcome setupMachineOutcome,
	provider memohcliruntime.OwnerProvider,
	stdout, stderr io.Writer,
	deps setupOwnerGuidanceDeps,
) int {
	confirmFn := func(prompt memohcli.SetupOwnerPrompt) (bool, error) {
		cp, err := buildSetupOwnerPrompt(prompt)
		if err != nil {
			return false, err
		}
		return deps.confirmTTY(ctx, cp)
	}

	res, guideErr := memohcli.RunSetupOwnerGuidance(ctx, memohcli.SetupOwnerOptions{
		Provider: provider,
		Target: memohcli.SetupOwnerTarget{
			Server:                     outcome.server,
			Connector:                  outcome.connector,
			WorkspaceID:                outcome.workspaceID,
			TenantID:                   outcome.tenantID,
			OwnerScope:                 scopeString(outcome.ownerScope),
			ReplaceSessionWorkspaceID:  outcome.replaceSessionWorkspaceID,
			ReplaceSessionCredentialID: outcome.replaceSessionCredentialID,
		},
		Confirm:           confirmFn,
		HTTPClient:        deps.httpClientFactory(outcome.server),
		Stdout:            stdout,
		Stderr:            stderr,
		AppName:           memohcliruntime.AppName,
		PollIntervalFloor: deps.pollIntervalFloor,
	})

	ackState, interrupted := finalizeNativeLinkConfirmation(ctx, outcome, provider, res, deps.nativeAckTimeout)
	writeSetupOwnerSummary(stdout, outcome, res, ackState)
	if interrupted || res.Interrupted || errors.Is(guideErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return exitCodeInterrupted
	}
	return clikit.ExitOK
}

func finalizeNativeLinkConfirmation(
	ctx context.Context,
	outcome setupMachineOutcome,
	provider memohcliruntime.OwnerProvider,
	res memohcli.SetupOwnerResult,
	ackTimeout time.Duration,
) (uint8, bool) {
	switch res.BindingStatus {
	case memohcli.BindingStatusBound, memohcli.BindingStatusAlreadyBound:
		state, interrupted := waitForNativeWorkspaceReady(ctx, outcome, provider, res.CredentialID, ackTimeout)
		return state, interrupted
	default:
		return nativeAckNotApplicable, false
	}
}

func waitForNativeWorkspaceReady(
	ctx context.Context,
	outcome setupMachineOutcome,
	provider memohcliruntime.OwnerProvider,
	credentialID string,
	ackTimeout time.Duration,
) (uint8, bool) {
	if state, done := probeNativeWorkspaceReady(ctx, outcome, provider, credentialID); done {
		return state, false
	}
	if ackTimeout <= 0 {
		return nativeAckReconnecting, false
	}
	waitCtx, cancel := context.WithTimeout(ctx, ackTimeout)
	defer cancel()
	tick := time.NewTicker(nativeAckPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nativeAckReconnecting, true
		case <-waitCtx.Done():
			state, _ := probeNativeWorkspaceReady(ctx, outcome, provider, credentialID)
			return state, false
		case <-tick.C:
			if state, done := probeNativeWorkspaceReady(ctx, outcome, provider, credentialID); done {
				return state, false
			}
		}
	}
}

func probeNativeWorkspaceReady(
	ctx context.Context,
	outcome setupMachineOutcome,
	provider memohcliruntime.OwnerProvider,
	credentialID string,
) (uint8, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, defaultOwnerIPCProbeTimeout)
	defer cancel()
	st, err := provider.Status(probeCtx, owneripc.StatusRequest{})
	if err != nil {
		return nativeAckReconnecting, false
	}
	if st.Mode != owneripc.ModeActive {
		return nativeAckSessionChanged, true
	}
	ws, wsErr := provider.WorkspaceStatus(probeCtx)
	if wsErr != nil || !ws.Bound || strings.TrimSpace(ws.WorkspaceID) != strings.TrimSpace(outcome.workspaceID) {
		return nativeAckReconnecting, false
	}
	if strings.TrimSpace(credentialID) != "" && strings.TrimSpace(ws.CredentialID) != strings.TrimSpace(credentialID) {
		return nativeAckReconnecting, false
	}
	if ws.Ready && ws.ConnectionGeneration > 0 {
		return nativeAckConfirmed, true
	}
	return nativeAckReconnecting, false
}

func normalizeSetupOwnerGuidanceDeps(deps setupOwnerGuidanceDeps) setupOwnerGuidanceDeps {
	defaults := defaultSetupOwnerGuidanceDeps()
	if deps.lookupEnv == nil {
		deps.lookupEnv = defaults.lookupEnv
	}
	if deps.hasControllingTTY == nil {
		deps.hasControllingTTY = defaults.hasControllingTTY
	}
	if deps.confirmTTY == nil {
		deps.confirmTTY = defaults.confirmTTY
	}
	if deps.ipcWaitTimeout <= 0 {
		deps.ipcWaitTimeout = defaults.ipcWaitTimeout
	}
	if deps.ipcPollInterval <= 0 {
		deps.ipcPollInterval = defaults.ipcPollInterval
	}
	if deps.nativeAckTimeout <= 0 {
		deps.nativeAckTimeout = defaults.nativeAckTimeout
	}
	if deps.httpClientFactory == nil {
		deps.httpClientFactory = defaults.httpClientFactory
	}
	if deps.providerFactory == nil {
		deps.providerFactory = defaults.providerFactory
	}
	return deps
}

func evaluateSetupOwnerEligibility(
	outcome setupMachineOutcome,
	lookupEnv func(string) (string, bool),
	hasTTY func() bool,
) (setupOwnerSkipDecision, bool) {
	if outcome.wasForeground ||
		(outcome.ownerScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER &&
			outcome.ownerScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT) ||
		strings.TrimSpace(outcome.tenantID) == "" ||
		strings.TrimSpace(outcome.serviceDir) == "" {
		return setupOwnerSkipDecision{silent: true}, false
	}
	if isNonInteractiveSetupEnv(lookupEnv) {
		return setupOwnerSkipDecision{
			reason:   "non-interactive",
			recovery: setupLoginBindHint,
		}, false
	}
	if overrides := detectExplicitPersonalEnvOverrides(outcome.server, lookupEnv); len(overrides) > 0 {
		return setupOwnerSkipDecision{
			reason:   "environment override: " + strings.Join(overrides, ", "),
			recovery: fmt.Sprintf("unset %s and run '%s'", strings.Join(overrides, " "), setupLoginBindHint),
		}, false
	}
	if !hasTTY() {
		return setupOwnerSkipDecision{
			reason:   "no interactive terminal",
			recovery: setupLoginBindHint,
		}, false
	}
	return setupOwnerSkipDecision{}, true
}

func isNonInteractiveSetupEnv(lookupEnv func(string) (string, bool)) bool {
	if clientcmd.InTerminal(lookupEnv) {
		return true
	}
	if v, ok := lookupEnv(noProfileEnv); ok && strings.TrimSpace(v) == "1" {
		return true
	}
	if v, ok := lookupEnv(envCI); ok && isSetupEnvTruthy(v) {
		return true
	}
	if v, ok := lookupEnv(memohcliruntime.EnvNoInput); ok && isSetupEnvTruthy(v) {
		return true
	}
	return false
}

func isSetupEnvTruthy(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if v, err := strconv.ParseBool(trimmed); err == nil {
		return v
	}
	switch strings.ToLower(trimmed) {
	case "yes", "y", "on":
		return true
	default:
		return false
	}
}

func detectExplicitPersonalEnvOverrides(serverOrigin string, lookupEnv func(string) (string, bool)) []string {
	var overrides []string
	for _, name := range []string{memohcliruntime.EnvToken, memohcliruntime.EnvProfile, memohcliruntime.EnvTeam} {
		if val, ok := lookupEnv(name); ok && strings.TrimSpace(val) != "" {
			overrides = append(overrides, name)
		}
	}
	if rawServer, ok := lookupEnv(memohcliruntime.EnvServer); ok && strings.TrimSpace(rawServer) != "" {
		if !sameCanonicalServerURL(rawServer, serverOrigin) {
			overrides = append(overrides, memohcliruntime.EnvServer)
		}
	}
	return overrides
}

func sameCanonicalServerURL(a, b string) bool {
	normA, okA := memohcliruntime.NormalizeCanonicalServerURL(a)
	normB, okB := memohcliruntime.NormalizeCanonicalServerURL(b)
	return okA && okB && normA == normB
}

func waitForPinnedOwnerProvider(
	ctx context.Context,
	outcome setupMachineOutcome,
	waitTimeout, pollInterval time.Duration,
) (memohcliruntime.OwnerProvider, error) {
	if provider, ok := probePinnedOwnerProvider(ctx, outcome); ok {
		return provider, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	waitCtx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-waitCtx.Done():
			if provider, ok := probePinnedOwnerProvider(ctx, outcome); ok {
				return provider, nil
			}
			return nil, owneripc.ErrDaemonUnavailable
		case <-ticker.C:
			if provider, ok := probePinnedOwnerProvider(ctx, outcome); ok {
				return provider, nil
			}
		}
	}
}

func probePinnedOwnerProvider(ctx context.Context, outcome setupMachineOutcome) (memohcliruntime.OwnerProvider, bool) {
	rec, err := owneripc.ReadEndpointRecord(outcome.serviceDir)
	if err != nil {
		return nil, false
	}
	probeClient, err := owneripc.NewClientForRecord(rec, owneripc.ClientConfig{
		ServiceDir:     outcome.serviceDir,
		RequestTimeout: defaultOwnerIPCProbeTimeout,
	})
	if err != nil {
		return nil, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, defaultOwnerIPCProbeTimeout)
	defer cancel()
	st, err := probeClient.Status(probeCtx, owneripc.StatusRequest{})
	if err != nil || !localWorkspaceMatchesOutcome(st.LocalWorkspace, outcome) {
		return nil, false
	}
	pinned, err := owneripc.NewClientForRecord(rec, owneripc.ClientConfig{
		ServiceDir: outcome.serviceDir,
	})
	if err != nil {
		return nil, false
	}
	return pinned, true
}

func localWorkspaceMatchesOutcome(local *owneripc.LocalWorkspaceInfo, outcome setupMachineOutcome) bool {
	if local == nil || strings.TrimSpace(local.WorkspaceID) != strings.TrimSpace(outcome.workspaceID) {
		return false
	}
	return sameCanonicalServerURL(local.APIBase, outcome.server) &&
		sameCanonicalServerURL(local.ConnectorBase, outcome.connector)
}

func newSetupOwnerHTTPClient(serverOrigin string) *http.Client {
	origin := strings.TrimRight(strings.TrimSpace(serverOrigin), "/")
	return &http.Client{
		Timeout:   requestTimeout,
		Transport: hardenOwnerRemoteTransport(origin, newTransport(origin)),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func buildSetupOwnerPrompt(p memohcli.SetupOwnerPrompt) (confirmationPrompt, error) {
	server := sanitizeConfirmationField(p.Server, confirmationUnknown)
	workspaceID := sanitizeConfirmationField(p.WorkspaceID, confirmationUnknown)
	tenantID := sanitizeConfirmationField(p.TenantID, confirmationUnknown)
	isTeam := strings.EqualFold(strings.TrimSpace(p.OwnerScope), scopeTenantValue)
	switch p.Kind {
	case memohcli.PromptBindExisting:
		return buildBindExistingPrompt(p, server, workspaceID, tenantID, isTeam), nil
	case memohcli.PromptLoginAndBind:
		return buildLoginAndBindPrompt(server, workspaceID, tenantID, isTeam), nil
	default:
		return confirmationPrompt{}, errors.New("unsupported setup owner confirmation prompt kind")
	}
}

func buildBindExistingPrompt(p memohcli.SetupOwnerPrompt, server, workspaceID, tenantID string, isTeam bool) confirmationPrompt {
	var b strings.Builder
	userID := sanitizeConfirmationField(p.CurrentUserID, confirmationUnknown)
	teamID := sanitizeConfirmationField(p.CurrentTeamID, tenantID)
	b.WriteString("\nAn active personal session is already signed in on this machine:\n")
	fmt.Fprintf(&b, "  Account:      %s\n", userID)
	fmt.Fprintf(&b, "  Team:         %s\n", teamID)
	fmt.Fprintf(&b, "  Server:       %s\n", server)
	fmt.Fprintf(&b, "  Workspace:    %s\n", workspaceID)
	if isTeam {
		fmt.Fprintf(&b, "  Scope:        team (shared with active members of team %s; requires workspace:manage)\n", tenantID)
	}
	if strings.TrimSpace(p.ReplaceSessionWorkspaceID) != "" {
		fmt.Fprintf(&b, "  Replaces:     active session binding on %s\n", sanitizeConfirmationField(p.ReplaceSessionWorkspaceID, confirmationUnknown))
	}
	b.WriteString("Note: Signing out of this device will disconnect this workspace.\n")
	return confirmationPrompt{
		Body:       b.String(),
		Question:   "Bind this workspace to the current personal session?",
		DefaultYes: false,
	}
}

func buildLoginAndBindPrompt(server, workspaceID, tenantID string, isTeam bool) confirmationPrompt {
	var b strings.Builder
	b.WriteString("\nSign in with your personal account and bind this workspace?\n")
	fmt.Fprintf(&b, "  Server:       %s\n", server)
	fmt.Fprintf(&b, "  Workspace:    %s\n", workspaceID)
	fmt.Fprintf(&b, "  Team:         %s\n", tenantID)
	if isTeam {
		fmt.Fprintf(&b, "  Scope:        team (shared with active members of team %s; requires workspace:manage)\n", tenantID)
	}
	b.WriteString("Note: Signing out of this device will disconnect this workspace.\n")
	return confirmationPrompt{
		Body:       b.String(),
		Question:   "Sign in and bind this workspace now?",
		DefaultYes: true,
	}
}

func writeSetupOwnerSummary(
	out io.Writer,
	outcome setupMachineOutcome,
	res memohcli.SetupOwnerResult,
	ackState uint8,
) {
	if out == nil {
		return
	}
	if writeAckSetupSummary(out, ackState) {
		return
	}
	if res.BindingStatus == memohcli.BindingStatusUnconfirmed {
		writeUnconfirmedBindSummary(out, res.RecoveryCommand)
		return
	}
	switch res.OwnerStatus {
	case memohcli.OwnerStatusSignedIn:
		writeSignedInUnboundSummary(out, outcome, res)
	case memohcli.OwnerStatusConflict:
		writeConflictSummary(out, res)
	case memohcli.OwnerStatusUnavailable:
		reason := "owner daemon IPC unavailable"
		if res.Reason == memohcli.SetupOwnerReasonDaemonUpgradeRequired {
			reason = "daemon upgrade or restart required"
		}
		writeStandbyAwaitingBindSummary(out, outcome, reason, pickRecovery(res.RecoveryCommand, setupBothStatusHint))
	default:
		writeStandbyAwaitingBindSummary(out, outcome, notSignedInReasonLabel(res.Reason), pickRecovery(res.RecoveryCommand, setupLoginBindHint))
	}
}

func writeAckSetupSummary(out io.Writer, ackState uint8) bool {
	switch ackState {
	case nativeAckConfirmed:
		_, _ = fmt.Fprintln(out, "\nMachine: Online · Personal session: Signed in · Workspace: Bound")
		_, _ = fmt.Fprintln(out, "You can now run 'memoh --help' in any terminal. Signing out of this device will disconnect this workspace.")
		return true
	case nativeAckReconnecting:
		_, _ = fmt.Fprintln(out, "\nMachine: Connecting · Personal session: Signed in · Workspace: Bound (reconnecting)")
		_, _ = fmt.Fprintf(out, "Next: %s\n", setupDaemonStatusHint)
		return true
	case nativeAckSessionChanged:
		_, _ = fmt.Fprintln(out, "\nMachine: Connecting · Personal session: Not signed in (session changed) · Workspace: Not bound")
		_, _ = fmt.Fprintf(out, "Next: %s\n", setupBothStatusHint)
		return true
	default:
		return false
	}
}

func writeStandbyAwaitingBindSummary(out io.Writer, outcome setupMachineOutcome, reason, recovery string) {
	if out == nil {
		return
	}
	_, _ = fmt.Fprintf(out, "\nMachine: Standby (awaiting bind) · Personal session: Not signed in (%s)\n",
		sanitizeSummaryText(reason, "skipped"))
	_, _ = fmt.Fprintf(out, "Workspace: %s · Team: %s · Scope: %s\n",
		sanitizeSummaryText(outcome.workspaceID, confirmationUnknown),
		sanitizeSummaryText(outcome.tenantID, confirmationUnknown),
		scopeString(outcome.ownerScope))
	_, _ = fmt.Fprintf(out, "Next: %s\n", pickRecovery(recovery, setupLoginBindHint))
}

func writeUnconfirmedBindSummary(out io.Writer, recovery string) {
	_, _ = fmt.Fprintln(out, "\nMachine: Unknown · Personal session: Signed in · Workspace: Binding unconfirmed")
	_, _ = fmt.Fprintln(out, "Workspace binding outcome unconfirmed. Do not repeat setup.")
	_, _ = fmt.Fprintf(out, "Next: %s\n", pickRecovery(recovery, setupBothStatusHint))
}

func writeSignedInUnboundSummary(out io.Writer, outcome setupMachineOutcome, res memohcli.SetupOwnerResult) {
	const machine = "Standby"
	switch res.Reason {
	case memohcli.SetupOwnerReasonTeamMismatch:
		actualTeam := sanitizeSummaryText(res.TeamID, confirmationUnknown)
		targetTeam := sanitizeSummaryText(outcome.tenantID, confirmationUnknown)
		_, _ = fmt.Fprintf(out, "\nMachine: %s · Personal session: Signed in (team %s, target %s) · Workspace: Not bound\n",
			machine, actualTeam, targetTeam)
		_, _ = fmt.Fprintf(out, "Next: %s\n", pickRecovery(res.RecoveryCommand, fmt.Sprintf("memoh team switch %s && %s", targetTeam, setupBindSessionHint)))
	case memohcli.SetupOwnerReasonPermissionDenied:
		_, _ = fmt.Fprintf(out, "\nMachine: %s · Personal session: Signed in · Workspace: Not bound (permission denied)\n", machine)
		_, _ = fmt.Fprintln(out, "Signed in, but this workspace could not be bound. Check your account, team and permissions.")
		_, _ = fmt.Fprintf(out, "Next: %s\n", pickRecovery(res.RecoveryCommand, setupConfigStatusHint))
	default:
		_, _ = fmt.Fprintf(out, "\nMachine: %s · Personal session: Signed in · Workspace: Not bound (%s)\n",
			machine, signedInUnboundReasonLabel(res.Reason))
		_, _ = fmt.Fprintf(out, "Next: %s\n", pickRecovery(res.RecoveryCommand, setupBindSessionHint))
	}
}

func writeConflictSummary(out io.Writer, res memohcli.SetupOwnerResult) {
	_, _ = fmt.Fprintf(out, "\nMachine: %s · Personal session: Conflict (%s) · Workspace: Not bound\n",
		"Standby", conflictReasonLabel(res.Reason))
	_, _ = fmt.Fprintf(out, "Next: %s\n", pickRecovery(res.RecoveryCommand, setupConfigStatusHint))
}

func notSignedInReasonLabel(reason string) string {
	switch reason {
	case memohcli.SetupOwnerReasonDeclined,
		memohcli.SetupOwnerReasonCanceled,
		memohcli.SetupOwnerReasonDenied,
		memohcli.SetupOwnerReasonExpired:
		return reason
	case memohcli.SetupOwnerReasonEOF:
		return "input closed"
	case memohcli.SetupOwnerReasonInvalidInput:
		return "invalid input"
	case memohcli.SetupOwnerReasonTTYError:
		return "terminal error"
	case memohcli.SetupOwnerReasonTimeout:
		return "timed out"
	case memohcli.SetupOwnerReasonInvalidVerificationURL:
		return "invalid verification URL"
	case memohcli.SetupOwnerReasonLoginFailed:
		return "login failed"
	default:
		return "skipped"
	}
}

func signedInUnboundReasonLabel(reason string) string {
	switch reason {
	case memohcli.SetupOwnerReasonDeclined, memohcli.SetupOwnerReasonCanceled:
		return reason
	case memohcli.SetupOwnerReasonTimeout:
		return "timed out"
	case memohcli.SetupOwnerReasonEOF:
		return "input closed"
	case memohcli.SetupOwnerReasonInvalidInput:
		return "invalid input"
	case memohcli.SetupOwnerReasonTTYError:
		return "terminal error"
	case memohcli.SetupOwnerReasonActiveBindingConflict:
		return "workspace already bound to another session"
	case memohcli.SetupOwnerReasonDaemonUpgradeRequired:
		return "daemon upgrade or restart required"
	case memohcli.SetupOwnerReasonCASConflict:
		return "credential changed concurrently"
	case memohcli.SetupOwnerReasonRevisionMismatch:
		return "session changed concurrently"
	case memohcli.SetupOwnerReasonLoginFailed:
		return "session check failed"
	default:
		return "bind failed"
	}
}

func conflictReasonLabel(reason string) string {
	switch reason {
	case memohcli.SetupOwnerReasonOtherServer:
		return "signed in to another server"
	case memohcli.SetupOwnerReasonOtherWorkspaceBound:
		return "another workspace is already bound"
	case memohcli.SetupOwnerReasonAuthorizing:
		return "another login is in progress"
	case memohcli.SetupOwnerReasonRevoking:
		return "sign-out in progress"
	case memohcli.SetupOwnerReasonTargetMismatch:
		return "target mismatch"
	default:
		return "conflict"
	}
}

func pickRecovery(raw, fallback string) string {
	clean := sanitizeSummaryText(raw, "")
	if clean == "" {
		return fallback
	}
	return clean
}

func sanitizeSummaryText(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback
	}
	if containsConfirmationSecret(trimmed) || displayValue(trimmed) != trimmed ||
		strings.IndexFunc(trimmed, isUnsafeTerminalRune) >= 0 {
		return fallback
	}
	return trimmed
}
