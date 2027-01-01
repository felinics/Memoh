package cliapp

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	memohcliruntime "github.com/felinics/memoh/v2/cli/memohcli/runtime"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

// Only status calls are permitted when the native binding already exists.
type guidanceStatusProvider struct {
	memohcliruntime.OwnerProvider
	status    owneripc.StatusResponse
	link      owneripc.WorkspaceStatusResponse
	probes    int
	afterBind func(*guidanceStatusProvider)
}

func (p *guidanceStatusProvider) Status(context.Context, owneripc.StatusRequest) (owneripc.StatusResponse, error) {
	p.probes++
	if p.probes == 2 && p.afterBind != nil {
		p.afterBind(p)
	}
	return p.status, nil
}

func (p *guidanceStatusProvider) WorkspaceStatus(context.Context) (owneripc.WorkspaceStatusResponse, error) {
	return p.link, nil
}

func TestSetupOwnerGuidanceRequiresExactHeartbeat(t *testing.T) {
	t.Parallel()
	const server = "https://api.example.test"
	const credential = "wcr_bound"
	outcome := setupMachineOutcome{
		server: server, connector: server, serviceDir: t.TempDir(),
		tenantID: "tnt_team", workspaceID: "wks_local", expectedSessionID: "ses_confirmed",
		ownerScope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
	}
	for _, tc := range []struct {
		name   string
		change func(*guidanceStatusProvider)
	}{
		{"ready", nil},
		{"session_changed", func(p *guidanceStatusProvider) { p.status.SessionID = "ses_other" }},
		{"signed_out", func(p *guidanceStatusProvider) { p.status.Mode = owneripc.ModeSignedOut }},
		{"different_link_session", func(p *guidanceStatusProvider) { p.link.SessionID = "ses_other" }},
		{"different_workspace", func(p *guidanceStatusProvider) { p.link.WorkspaceID = "wks_other" }},
		{"different_credential", func(p *guidanceStatusProvider) { p.link.CredentialID = "wcr_other" }},
		{"missing_credential", func(p *guidanceStatusProvider) { p.link.CredentialID = "" }},
		{"different_local_credential", func(p *guidanceStatusProvider) { p.status.LocalWorkspace.CredentialID = "wcr_other" }},
		{"unbound", func(p *guidanceStatusProvider) { p.link.Bound = false }},
		{"reconnecting", func(p *guidanceStatusProvider) { p.link.Ready = false }},
		{"no_generation", func(p *guidanceStatusProvider) { p.link.ConnectionGeneration = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &guidanceStatusProvider{
				afterBind: tc.change,
				status: owneripc.StatusResponse{
					Mode: owneripc.ModeActive, UserID: "usr_local", TeamID: outcome.tenantID,
					Server: server, Connector: server, SessionID: outcome.expectedSessionID,
					LinkBound: true,
					LocalWorkspace: &owneripc.LocalWorkspaceInfo{
						WorkspaceID: outcome.workspaceID, APIBase: server, ConnectorBase: server,
						Bound: true, CredentialID: credential,
					},
				},
				link: owneripc.WorkspaceStatusResponse{
					WorkspaceID: outcome.workspaceID, SessionID: outcome.expectedSessionID,
					Bound: true, Ready: true, ConnectionGeneration: 1, CredentialID: credential,
				},
			}
			deps := defaultSetupOwnerGuidanceDeps()
			deps.nativeAckTimeout = 100 * time.Millisecond
			deps.providerFactory = func(context.Context, setupMachineOutcome, time.Duration, time.Duration) (memohcliruntime.OwnerProvider, error) {
				return p, nil
			}
			var stdout, stderr bytes.Buffer
			code := runPostSetupOwnerGuidance(t.Context(), outcome, &stdout, &stderr, deps)
			if tc.change == nil {
				if code != clikit.ExitOK || strings.TrimSpace(stdout.String()) != "Machine: Online · Personal session: Signed in · Workspace: Bound" || stderr.Len() != 0 {
					t.Fatalf("setup exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
				}
			} else if code == clikit.ExitOK || stdout.Len() != 0 || !strings.Contains(stderr.String(), "heartbeat") {
				t.Fatalf("inexact heartbeat: exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestSetupOwnerGuidanceFailsWithoutConfirmedSessionOrIPC(t *testing.T) {
	t.Parallel()
	outcome := setupMachineOutcome{
		serviceDir: t.TempDir(), tenantID: "tnt_team", workspaceID: "wks_local",
		ownerScope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT,
	}
	deps := defaultSetupOwnerGuidanceDeps()
	calls := 0
	deps.providerFactory = func(context.Context, setupMachineOutcome, time.Duration, time.Duration) (memohcliruntime.OwnerProvider, error) {
		calls++
		return nil, owneripc.ErrDaemonUnavailable
	}
	var out, diag bytes.Buffer
	if code := runPostSetupOwnerGuidance(t.Context(), outcome, &out, &diag, deps); code == clikit.ExitOK || calls != 0 {
		t.Fatal("setup without a confirmed session reached IPC or succeeded")
	}
	outcome.expectedSessionID = "ses_confirmed"
	if code := runPostSetupOwnerGuidance(t.Context(), outcome, &out, &diag, deps); code == clikit.ExitOK || calls != 1 {
		t.Fatal("setup must fail when the owner daemon is unavailable")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if code := runPostSetupOwnerGuidance(ctx, outcome, &out, &diag, deps); code != exitCodeInterrupted {
		t.Fatalf("interrupted setup returned %d", code)
	}
	if out.Len() != 0 || diag.Len() == 0 || strings.Contains(diag.String(), "bind-session") || strings.Contains(diag.String(), "config login") {
		t.Fatalf("unexpected setup output: %q %q", out.String(), diag.String())
	}
}

func TestSetupPreflightEnvironment(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"CI", "MEMOH_NO_INPUT"} {
		for _, value := range []string{"true", "1", "yes", "on", "y", "false", "0", "no", "off", "n"} {
			got := isNonInteractiveSetupEnv(func(k string) (string, bool) { return value, k == name })
			want := value == "true" || value == "1" || value == "yes" || value == "on" || value == "y"
			if got != want {
				t.Fatalf("%s=%s: non-interactive=%t, want %t", name, value, got, want)
			}
		}
	}
	env := map[string]string{
		"MEMOH_TOKEN": "mc_penr_live_hidden", "MEMOH_PROFILE": "local",
		"MEMOH_TEAM": "tnt_team", "MEMOH_SERVER": "https://other.example.test",
	}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	const server = "https://api.example.test"
	if got := detectExplicitPersonalEnvOverrides(server, lookup); strings.Join(got, ",") != "MEMOH_TOKEN,MEMOH_PROFILE,MEMOH_TEAM,MEMOH_SERVER" {
		t.Fatal("expected override names only")
	}
	env = map[string]string{"MEMOH_SERVER": server + "/"}
	if got := detectExplicitPersonalEnvOverrides(server, lookup); len(got) != 0 {
		t.Fatal("canonical server must not trigger an override")
	}
}
