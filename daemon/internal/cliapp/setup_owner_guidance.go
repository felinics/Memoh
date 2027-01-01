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
)

type setupOwnerGuidanceDeps struct {
	ipcWaitTimeout    time.Duration
	ipcPollInterval   time.Duration
	nativeAckTimeout  time.Duration
	httpClientFactory func(string) *http.Client
	providerFactory   func(context.Context, setupMachineOutcome, time.Duration, time.Duration) (memohcliruntime.OwnerProvider, error)
}

func defaultSetupOwnerGuidanceDeps() setupOwnerGuidanceDeps {
	return setupOwnerGuidanceDeps{
		ipcWaitTimeout:    defaultOwnerIPCWaitTimeout,
		ipcPollInterval:   defaultOwnerIPCPollInterval,
		nativeAckTimeout:  defaultNativeLinkAckTimeout,
		httpClientFactory: newSetupOwnerHTTPClient,
		providerFactory:   waitForPinnedOwnerProvider,
	}
}

func (i *installation) confirmLegacyResume(ctx context.Context) error {
	staged, hasStaged, err := i.readReplacement()
	if err != nil {
		return err
	}
	pending, hasPending, err := i.readPendingEnrollment()
	if err != nil {
		return err
	}
	if !hasPending && !hasStaged {
		return nil
	}
	r := registration{Server: pending.ServerOrigin, Connector: pending.ConnectorOrigin, Workdir: pending.Workdir}
	if hasStaged {
		r = registration{Server: staged.RequestedServer, Connector: staged.RequestedConnector, Workdir: staged.RequestedWorkdir}
	}
	if err = checkEnrollmentEnvironment(r.Server, os.LookupEnv, hasControllingTerminal); err != nil {
		return err
	}
	snap, err := portalOwnerSnapshot(i.root.Name())
	if err != nil {
		return err
	}
	if err = checkOwnerCapability(ctx, i.root.Name(), snap); err != nil {
		return err
	}
	auth, err := authorizeSetup(ctx, false, snap, r, replacementSummary{NewServer: r.Server, NewConnector: r.Connector, NewWorkdir: r.Workdir}, false, promptControllingTerminalYesNo)
	if err != nil {
		return err
	}
	i.confirmedSession = auth.sessionID
	return nil
}

func hasConfirmedSetupTarget(outcome setupMachineOutcome) bool {
	return !outcome.portal && !outcome.wasForeground && strings.TrimSpace(outcome.serviceDir) != "" &&
		strings.TrimSpace(outcome.workspaceID) != "" && strings.TrimSpace(outcome.expectedSessionID) != "" &&
		strings.TrimSpace(outcome.tenantID) != "" &&
		(outcome.ownerScope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER ||
			outcome.ownerScope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT)
}

// The caller has already confirmed reuse on the controlling terminal before redemption.
func runPostSetupOwnerGuidance(ctx context.Context, outcome setupMachineOutcome, stdout, stderr io.Writer, deps setupOwnerGuidanceDeps) int {
	if !hasConfirmedSetupTarget(outcome) {
		return setupBindingFailure(ctx, stderr, nil, "missing confirmed session or registration")
	}
	provider, err := deps.providerFactory(ctx, outcome, deps.ipcWaitTimeout, deps.ipcPollInterval)
	if err != nil || provider == nil {
		return setupBindingFailure(ctx, stderr, err, "owner daemon unavailable")
	}
	res, err := memohcli.RunSetupOwnerGuidance(ctx, memohcli.SetupOwnerOptions{
		Provider:   provider,
		HTTPClient: deps.httpClientFactory(outcome.server),
		Target: memohcli.SetupOwnerTarget{
			Server: outcome.server, Connector: outcome.connector,
			WorkspaceID: outcome.workspaceID, TenantID: outcome.tenantID,
			OwnerScope: scopeString(outcome.ownerScope), ExpectedSessionID: outcome.expectedSessionID,
			ReplaceSessionWorkspaceID:  outcome.replaceSessionWorkspaceID,
			ReplaceSessionCredentialID: outcome.replaceSessionCredentialID,
		},
	})
	if res.Interrupted {
		err = context.Canceled
	}
	if res.BindingStatus == memohcli.BindingStatusUnconfirmed {
		return setupBindingFailure(ctx, stderr, err, "workspace binding unconfirmed. Do not repeat setup")
	}
	if err != nil || res.OwnerStatus != memohcli.OwnerStatusSignedIn || res.SessionID != outcome.expectedSessionID ||
		(res.BindingStatus != memohcli.BindingStatusBound && res.BindingStatus != memohcli.BindingStatusAlreadyBound) {
		return setupBindingFailure(ctx, stderr, err, "could not bind the confirmed session: "+strings.ReplaceAll(res.Reason, "_", " "))
	}
	if err = waitForNativeWorkspaceReady(ctx, outcome, provider, res.CredentialID, deps.nativeAckTimeout); err != nil {
		return setupBindingFailure(ctx, stderr, err, "the expected workspace link did not confirm its first heartbeat")
	}
	if stdout != nil {
		_, _ = fmt.Fprintln(stdout, "Machine: Online · Personal session: Signed in · Workspace: Bound")
	}
	return clikit.ExitOK
}

func setupBindingFailure(ctx context.Context, stderr io.Writer, err error, reason string) int {
	if stderr != nil {
		_, _ = fmt.Fprintln(stderr, "Setup incomplete:", reason)
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return exitCodeInterrupted
	}
	return clikit.ExitConfig
}

func waitForNativeWorkspaceReady(ctx context.Context, outcome setupMachineOutcome, provider memohcliruntime.OwnerProvider, credentialID string, timeout time.Duration) error {
	if strings.TrimSpace(credentialID) == "" || strings.TrimSpace(outcome.expectedSessionID) == "" || strings.TrimSpace(outcome.workspaceID) == "" {
		return errors.New("missing workspace link identity")
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(nativeAckPollInterval)
	defer tick.Stop()
	for {
		if err := waitCtx.Err(); err != nil {
			return err
		}
		ready, err := probeNativeWorkspaceReady(waitCtx, outcome, provider, credentialID)
		if err != nil {
			return err
		}
		if ready {
			return waitCtx.Err()
		}
		select {
		case <-waitCtx.Done():
			return waitCtx.Err()
		case <-tick.C:
		}
	}
}

func probeNativeWorkspaceReady(ctx context.Context, outcome setupMachineOutcome, provider memohcliruntime.OwnerProvider, credentialID string) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, defaultOwnerIPCProbeTimeout)
	defer cancel()
	st, err := provider.Status(probeCtx, owneripc.StatusRequest{})
	if err != nil {
		return false, nil
	}
	if st.Mode != owneripc.ModeActive || st.SessionID != outcome.expectedSessionID ||
		st.TeamID != outcome.tenantID || !localWorkspaceMatchesOutcome(st.LocalWorkspace, outcome) {
		return false, errors.New("confirmed session changed")
	}
	ws, err := provider.WorkspaceStatus(probeCtx)
	if err != nil {
		return false, nil
	}
	return st.LocalWorkspace.Bound && st.LocalWorkspace.CredentialID == credentialID &&
		ws.Bound && ws.SessionID == outcome.expectedSessionID && ws.WorkspaceID == outcome.workspaceID &&
		ws.CredentialID == credentialID && ws.Ready && ws.ConnectionGeneration > 0, nil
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
