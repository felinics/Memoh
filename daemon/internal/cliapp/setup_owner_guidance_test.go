package cliapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"uuid"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	memohcliruntime "github.com/felinics/memoh/v2/cli/memohcli/runtime"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type failBindLinkProvider struct {
	memohcliruntime.OwnerProvider
	err error
}

type guidanceHarness struct {
	stack      *syntheticNativeStack
	baseTmp    string
	projectDir string
	serviceDir string
	launcher   string
	outcome    setupMachineOutcome
	reg        registration
	wsID       wspub.WorkspaceID
	cancel     context.CancelFunc
	doneCh     <-chan error
	stopped    bool
}

func (p failBindLinkProvider) BindLink(context.Context, ownercontract.LinkBindingRequest) (ownercontract.LinkBindingResponse, error) {
	return ownercontract.LinkBindingResponse{}, p.err
}

func newGuidanceHarness(t *testing.T, scopeFlag string, extraStackCfg func(*syntheticNativeStack), preSetup func(serviceDir string)) *guidanceHarness {
	t.Helper()
	t.Setenv("CI", "")
	t.Setenv("MEMOH_NO_INPUT", "")
	t.Setenv("MEMOH_TOKEN", "")
	t.Setenv("MEMOH_PROFILE", "")
	t.Setenv("MEMOH_TEAM", "")
	t.Setenv("MEMOH_SERVER", "")

	baseTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir symlinks: %v", err)
	}
	if runtime.GOOS != windowsOS {
		if chmodErr := os.Chmod(baseTmp, 0o700); chmodErr != nil { //nolint:gosec // G302: private temp directory requires owner execute bit 0700.
			t.Fatalf("chmod baseTmp: %v", chmodErr)
		}
	}
	t.Setenv("HOME", baseTmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(baseTmp, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(baseTmp, ".local", "state"))
	if runtime.GOOS == windowsOS {
		t.Setenv("AppData", filepath.Join(baseTmp, "AppData"))
	}

	projectDir := filepath.Join(baseTmp, "project")
	binDir := filepath.Join(baseTmp, "bin")
	for _, d := range []string{projectDir, binDir} {
		if mkErr := os.MkdirAll(d, 0o700); mkErr != nil {
			t.Fatalf("mkdir %s: %v", d, mkErr)
		}
	}
	launcher := filepath.Join(binDir, "memoh"+exeSuffix)
	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatalf("defaultServiceDir: %v", err)
	}
	if err = ensurePrivateBaseDir(serviceDir); err != nil {
		t.Fatalf("ensurePrivateBaseDir: %v", err)
	}
	if preSetup != nil {
		preSetup(serviceDir)
	}

	stack := newSyntheticNativeStack(t)
	stack.enforceCAS = true
	stack.autoApproveFor = uuid.UUID{}
	if extraStackCfg != nil {
		extraStackCfg(stack)
	}
	enrollCode := stack.issueEnrollCode(stack.teamA)

	args := []string{"--server", stack.url, "--name", "Guidance Test Host", "--workdir", projectDir}
	if scopeFlag != "" {
		args = append(args, "--scope", scopeFlag)
	}
	p, err := parsePairing(setupCommand, args)
	if err != nil {
		t.Fatalf("parsePairing: %v", err)
	}

	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		t.Fatalf("openInstallation: %v", err)
	}
	local.hosting.nonSystemd = false
	local.inspectService = func(context.Context, string) (service.Snapshot, error) {
		return service.Snapshot{State: service.SnapshotAbsent}, nil
	}

	h := &guidanceHarness{
		stack:      stack,
		baseTmp:    baseTmp,
		projectDir: projectDir,
		serviceDir: serviceDir,
		launcher:   launcher,
	}
	local.manage = func(cmd service.Command, ctx context.Context, _ string, _ io.Writer) error {
		if server, id, _ := cmd.Pairing(); server != "" && id != "" {
			h.startBackgroundDaemon(ctx, t)
		}
		return nil
	}

	var setupOut, setupDiag bytes.Buffer
	outcome, setupErr := local.setupMachine(t.Context(), p, credentialPipe(t, enrollCode+"\n"), &setupOut, &setupDiag)
	// Release lock G strictly after machine phase, mirroring production pairing.run.
	local.close()
	if setupErr != nil {
		t.Fatalf("setupMachine failed: %v\nstdout:\n%s\nstderr:\n%s", setupErr, setupOut.String(), setupDiag.String())
	}
	assertNoSetupSecretLeak(t, "setupMachine output", setupOut.String()+setupDiag.String())
	if stack.redeemCalls.Load() != 1 {
		t.Fatalf("RedeemConnectToken calls = %d, want 1", stack.redeemCalls.Load())
	}
	reg, ok, err := readSavedRegistration(serviceDir)
	if err != nil || !ok || reg.Workspace == "" {
		t.Fatalf("readSavedRegistration = (%+v, %t, %v)", reg, ok, err)
	}
	wsID, err := wspub.ParseWorkspaceID(reg.Workspace)
	if err != nil {
		t.Fatalf("ParseWorkspaceID(%q): %v", reg.Workspace, err)
	}
	t.Cleanup(func() {
		h.stopDaemon(t)
		if target, tErr := vault.NewTarget(reg.Connector, reg.Workspace); tErr == nil {
			_ = target.Remove(context.WithoutCancel(t.Context()))
		}
	})
	h.outcome = outcome
	h.reg = reg
	h.wsID = wsID
	return h
}

func (h *guidanceHarness) startBackgroundDaemon(ctx context.Context, t *testing.T) {
	t.Helper()
	reg, ok, err := readSavedRegistration(h.serviceDir)
	if err != nil || !ok {
		t.Fatalf("readSavedRegistration before daemon start = (%+v, %t, %v)", reg, ok, err)
	}
	cfg, err := buildRegisteredConfig(ctx, h.launcher, reg)
	if err != nil {
		t.Fatalf("buildRegisteredConfig: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- serveWithHooks(
			runCtx,
			h.launcher,
			cfg,
			slog.New(slog.DiscardHandler),
			nil,
			os.LookupEnv,
			serveHooks{},
		)
	}()
	h.cancel = cancel
	h.doneCh = doneCh
}

func (h *guidanceHarness) stopDaemon(t *testing.T) {
	t.Helper()
	if h.stopped || h.cancel == nil {
		return
	}
	h.stopped = true
	h.cancel()
	select {
	case runErr := <-h.doneCh:
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Errorf("background daemon exit error: %v", runErr)
		}
	case <-time.After(10 * time.Second):
		t.Error("timed out stopping background daemon")
	}
}

func waitForPendingUserCode(t *testing.T, stack *syntheticNativeStack) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		stack.mu.Lock()
		for _, c := range stack.pendingLogins {
			if !c.redeemed && !c.denied && !c.expired && !c.approved {
				code := c.userCode
				stack.mu.Unlock()
				return code
			}
		}
		stack.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for pending native login ceremony")
	return ""
}

func assertNoSetupSecretLeak(t *testing.T, label, text string) {
	t.Helper()
	lower := strings.ToLower(text)
	for _, marker := range []string{"mc_enr_", "mc_wk_", "mc_ng_", "mc_nta_", "mc_ntc_", "mc_ntl_"} {
		if strings.Contains(lower, marker) {
			t.Fatalf("%s leaked secret marker %q:\n%s", label, marker, text)
		}
	}
}

func TestSetupOwnerGuidanceReleasesLockGBeforeConfirmAndHandlesBrowserOutcomes(t *testing.T) {
	t.Run("lock_G_released_before_confirm_and_browser_deny", func(t *testing.T) {
		h := newGuidanceHarness(t, "", nil, nil)
		browserCli, withAuth := h.stack.newBrowserClient(h.stack.issueBrowserToken(h.stack.userID))

		var lockGVerified bool
		go func() {
			userCode := waitForPendingUserCode(t, h.stack)
			if _, err := browserCli.DenyNativeLogin(withAuth(t.Context()), &iamv1.DenyNativeLoginRequest{
				UserCode: userCode,
			}); err != nil {
				t.Errorf("DenyNativeLogin: %v", err)
			}
		}()

		var out, diag bytes.Buffer
		code := runPostSetupOwnerGuidance(t.Context(), h.outcome, &out, &diag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY: func(_ context.Context, cp confirmationPrompt) (bool, error) {
				if !cp.DefaultYes || cp.questionLine() != "Sign in and bind this workspace now? [Y/n]: " {
					t.Errorf("unexpected login prompt default: %+v", cp)
				}
				root, err := os.OpenRoot(h.serviceDir)
				if err != nil {
					return false, err
				}
				defer func() { _ = root.Close() }()
				gLock, lockErr := statelock.AcquireAt(root)
				if lockErr != nil {
					t.Errorf("lock G was still held during personal guidance confirm: %v", lockErr)
					return false, lockErr
				}
				_ = gLock.Release()
				lockGVerified = true
				return true, nil
			},
			pollIntervalFloor: 20 * time.Millisecond,
		})
		if code != clikit.ExitOK || !lockGVerified {
			t.Fatalf("deny path code=%d lockGVerified=%t\nstdout:\n%s\nstderr:\n%s", code, lockGVerified, out.String(), diag.String())
		}
		if !strings.Contains(out.String(), "Machine: Online · Personal session: Not signed in (denied)") ||
			!strings.Contains(out.String(), "Next: memoh config login --bind-workspace") {
			t.Fatalf("unexpected deny summary:\n%s", out.String())
		}
		if h.stack.redeemCalls.Load() != 1 || h.stack.bindCalls.Load() != 0 || h.stack.isStaticRevoked(h.wsID) {
			t.Fatalf("deny path unexpectedly mutated credentials: redeem=%d bind=%d revoked=%t",
				h.stack.redeemCalls.Load(), h.stack.bindCalls.Load(), h.stack.isStaticRevoked(h.wsID))
		}
		assertNoSetupSecretLeak(t, "deny output", out.String()+diag.String())
	})

	t.Run("browser_approval_timeout", func(t *testing.T) {
		h := newGuidanceHarness(t, "", nil, nil)
		ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
		defer cancel()
		var out, diag bytes.Buffer
		code := runPostSetupOwnerGuidance(ctx, h.outcome, &out, &diag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY:        func(context.Context, confirmationPrompt) (bool, error) { return true, nil },
			pollIntervalFloor: 20 * time.Millisecond,
		})
		if code != clikit.ExitOK {
			t.Fatalf("timeout path exit=%d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), diag.String())
		}
		if !strings.Contains(out.String(), "Machine: Online · Personal session: Not signed in (timed out)") ||
			!strings.Contains(out.String(), "Next: memoh config login --bind-workspace") {
			t.Fatalf("unexpected timeout summary:\n%s", out.String())
		}
		if h.stack.redeemCalls.Load() != 1 || h.stack.bindCalls.Load() != 0 {
			t.Fatalf("unexpected RPC counts on timeout: redeem=%d bind=%d", h.stack.redeemCalls.Load(), h.stack.bindCalls.Load())
		}
		assertNoSetupSecretLeak(t, "timeout output", out.String()+diag.String())
	})

	t.Run("browser_wrong_team_mismatch", func(t *testing.T) {
		h := newGuidanceHarness(t, "", nil, nil)
		browserCli, withAuth := h.stack.newBrowserClient(h.stack.issueBrowserToken(h.stack.userID))
		wrongTeamID := iampub.FormatTenantID(h.stack.teamB)
		targetTeamID := iampub.FormatTenantID(h.stack.teamA)

		go func() {
			userCode := waitForPendingUserCode(t, h.stack)
			if _, err := browserCli.ApproveNativeLogin(withAuth(t.Context()), &iamv1.ApproveNativeLoginRequest{
				UserCode: userCode,
				TenantId: wrongTeamID,
			}); err != nil {
				t.Errorf("ApproveNativeLogin(teamB): %v", err)
			}
		}()

		var out, diag bytes.Buffer
		code := runPostSetupOwnerGuidance(t.Context(), h.outcome, &out, &diag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY:        func(context.Context, confirmationPrompt) (bool, error) { return true, nil },
			pollIntervalFloor: 20 * time.Millisecond,
		})
		if code != clikit.ExitOK {
			t.Fatalf("team_mismatch exit=%d, want 0", code)
		}
		got := out.String()
		for _, want := range []string{
			"Machine: Online · Personal session: Signed in",
			wrongTeamID,
			targetTeamID,
			"Workspace: Not bound",
			"memoh team switch " + targetTeamID + " && memoh workspace bind-session",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("team_mismatch output missing %q:\n%s", want, got)
			}
		}
		if h.stack.redeemCalls.Load() != 1 || h.stack.bindCalls.Load() != 0 {
			t.Fatalf("team_mismatch unexpected RPC counts: redeem=%d bind=%d", h.stack.redeemCalls.Load(), h.stack.bindCalls.Load())
		}
		assertNoSetupSecretLeak(t, "team_mismatch output", got+diag.String())
	})

	t.Run("browser_unauthorized_account_permission_denied", func(t *testing.T) {
		h := newGuidanceHarness(t, "", nil, nil)
		browserCli, withAuth := h.stack.newBrowserClient(h.stack.issueBrowserToken(h.stack.otherUserID))
		targetTeamID := iampub.FormatTenantID(h.stack.teamA)

		go func() {
			userCode := waitForPendingUserCode(t, h.stack)
			if _, err := browserCli.ApproveNativeLogin(withAuth(t.Context()), &iamv1.ApproveNativeLoginRequest{
				UserCode: userCode,
				TenantId: targetTeamID,
			}); err != nil {
				t.Errorf("ApproveNativeLogin(otherUser): %v", err)
			}
		}()

		var out, diag bytes.Buffer
		code := runPostSetupOwnerGuidance(t.Context(), h.outcome, &out, &diag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY:        func(context.Context, confirmationPrompt) (bool, error) { return true, nil },
			pollIntervalFloor: 20 * time.Millisecond,
		})
		if code != clikit.ExitOK {
			t.Fatalf("permission_denied exit=%d, want 0", code)
		}
		if !strings.Contains(out.String(), "Signed in, but this workspace could not be bound. Check your account, team and permissions.") {
			t.Fatalf("permission_denied output missing expected message:\n%s", out.String())
		}
		if h.stack.redeemCalls.Load() != 1 || h.stack.bindCalls.Load() != 0 {
			t.Fatalf("permission_denied unexpected RPC counts: redeem=%d bind=%d", h.stack.redeemCalls.Load(), h.stack.bindCalls.Load())
		}
		assertNoSetupSecretLeak(t, "permission_denied output", out.String()+diag.String())
	})
}

func TestSetupOwnerGuidanceExistingSessionsUnconfirmedAndReconnecting(t *testing.T) {
	t.Run("existing_other_server_session_conflict", func(t *testing.T) {
		otherStack := newSyntheticNativeStack(t)
		otherStack.autoApproveFor = otherStack.teamA
		h := newGuidanceHarness(t, "", nil, func(serviceDir string) {
			host, err := acquireOwnerRuntime(ownerRuntimeConfig{
				serviceDir:    serviceDir,
				defaultServer: otherStack.url,
				remote:        newNativeSessionRemoteClient(),
			})
			if err != nil {
				t.Fatalf("acquireOwnerRuntime(other): %v", err)
			}
			beg, err := host.Service().Login(t.Context(), owneripc.LoginRequest{
				Action: owneripc.LoginActionBegin,
				Server: otherStack.url,
			})
			if err != nil {
				t.Fatalf("other Login(begin): %v", err)
			}
			if _, err = host.Service().Login(t.Context(), owneripc.LoginRequest{
				Action:        owneripc.LoginActionPoll,
				TransactionID: beg.TransactionID,
			}); err != nil {
				t.Fatalf("other Login(poll): %v", err)
			}
			if err = host.Close(t.Context()); err != nil {
				t.Fatalf("close other host: %v", err)
			}
		})

		confirmCalled := false
		var out, diag bytes.Buffer
		code := runPostSetupOwnerGuidance(t.Context(), h.outcome, &out, &diag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY: func(context.Context, confirmationPrompt) (bool, error) {
				confirmCalled = true
				return true, nil
			},
		})
		if code != clikit.ExitOK || confirmCalled {
			t.Fatalf("other_server code=%d confirmCalled=%t\nstdout:\n%s", code, confirmCalled, out.String())
		}
		if !strings.Contains(out.String(), "Conflict (signed in to another server)") ||
			!strings.Contains(out.String(), "Next: memoh config status") {
			t.Fatalf("unexpected other_server summary:\n%s", out.String())
		}
		if h.stack.bindCalls.Load() != 0 {
			t.Fatalf("other_server unexpectedly called bind (%d)", h.stack.bindCalls.Load())
		}
	})

	t.Run("existing_same_server_session_decline_then_accept_without_relogin", func(t *testing.T) {
		h := newGuidanceHarness(t, "", nil, nil)
		provider, err := waitForPinnedOwnerProvider(t.Context(), h.outcome, 5*time.Second, 25*time.Millisecond)
		if err != nil {
			t.Fatalf("waitForPinnedOwnerProvider: %v", err)
		}
		browserCli, withAuth := h.stack.newBrowserClient(h.stack.issueBrowserToken(h.stack.userID))
		beg, err := provider.Login(t.Context(), owneripc.LoginRequest{
			Action: owneripc.LoginActionBegin,
			Server: h.stack.url,
		})
		if err != nil {
			t.Fatalf("pre-login begin: %v", err)
		}
		if _, err = browserCli.ApproveNativeLogin(withAuth(t.Context()), &iamv1.ApproveNativeLoginRequest{
			UserCode: beg.UserCode,
			TenantId: iampub.FormatTenantID(h.stack.teamA),
		}); err != nil {
			t.Fatalf("pre-login approve: %v", err)
		}
		if polled, pollErr := provider.Login(t.Context(), owneripc.LoginRequest{
			Action:        owneripc.LoginActionPoll,
			TransactionID: beg.TransactionID,
		}); pollErr != nil || polled.Status != "approved" {
			t.Fatalf("pre-login poll = (%+v, %v)", polled, pollErr)
		}

		// Decline existing-session binding prompt.
		var declOut, declDiag bytes.Buffer
		code := runPostSetupOwnerGuidance(t.Context(), h.outcome, &declOut, &declDiag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY: func(_ context.Context, cp confirmationPrompt) (bool, error) {
				if cp.DefaultYes || !strings.Contains(cp.fullText(), "Bind this workspace to the current personal session? [y/N]: ") {
					t.Errorf("unexpected existing-session prompt: %+v\n%s", cp, cp.fullText())
				}
				return false, nil
			},
		})
		if code != clikit.ExitOK ||
			!strings.Contains(declOut.String(), "Personal session: Signed in · Workspace: Not bound (declined)") ||
			!strings.Contains(declOut.String(), "Next: memoh workspace bind-session") ||
			h.stack.bindCalls.Load() != 0 {
			t.Fatalf("existing-session decline failed: code=%d binds=%d\n%s", code, h.stack.bindCalls.Load(), declOut.String())
		}

		// Accept existing-session binding prompt: must bind directly and confirm native ACK.
		var accOut, accDiag bytes.Buffer
		code = runPostSetupOwnerGuidance(t.Context(), h.outcome, &accOut, &accDiag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY:        func(context.Context, confirmationPrompt) (bool, error) { return true, nil },
		})
		if code != clikit.ExitOK ||
			!strings.Contains(accOut.String(), "Machine: Online · Personal session: Signed in · Workspace: Bound") ||
			h.stack.bindCalls.Load() != 1 || h.stack.redeemCalls.Load() != 1 {
			t.Fatalf("existing-session accept failed: code=%d binds=%d\n%s\n%s", code, h.stack.bindCalls.Load(), accOut.String(), accDiag.String())
		}
		assertNoSetupSecretLeak(t, "existing-session accept", accOut.String()+accDiag.String())
	})

	t.Run("remote_bind_ipc_lost_unconfirmed", func(t *testing.T) {
		h := newGuidanceHarness(t, "", nil, nil)
		browserCli, withAuth := h.stack.newBrowserClient(h.stack.issueBrowserToken(h.stack.userID))
		go func() {
			userCode := waitForPendingUserCode(t, h.stack)
			if _, err := browserCli.ApproveNativeLogin(withAuth(t.Context()), &iamv1.ApproveNativeLoginRequest{
				UserCode: userCode,
				TenantId: iampub.FormatTenantID(h.stack.teamA),
			}); err != nil {
				t.Errorf("ApproveNativeLogin: %v", err)
			}
		}()

		var out, diag bytes.Buffer
		code := runPostSetupOwnerGuidance(t.Context(), h.outcome, &out, &diag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY:        func(context.Context, confirmationPrompt) (bool, error) { return true, nil },
			pollIntervalFloor: 20 * time.Millisecond,
			providerFactory: func(ctx context.Context, outcome setupMachineOutcome, waitTimeout, pollInterval time.Duration) (memohcliruntime.OwnerProvider, error) {
				realProvider, err := waitForPinnedOwnerProvider(ctx, outcome, waitTimeout, pollInterval)
				if err != nil {
					return nil, err
				}
				return failBindLinkProvider{OwnerProvider: realProvider, err: owneripc.ErrDaemonUnavailable}, nil
			},
		})
		if code != clikit.ExitOK {
			t.Fatalf("ipc_unconfirmed exit=%d, want 0", code)
		}
		got := out.String()
		if strings.Contains(got, "Machine: Online") {
			t.Fatalf("ipc_unconfirmed must not claim Machine: Online:\n%s", got)
		}
		if !strings.Contains(got, "Workspace binding outcome unconfirmed") ||
			!strings.Contains(got, "memoh config status && memoh daemon status") {
			t.Fatalf("unexpected ipc_unconfirmed output:\n%s", got)
		}
		if h.stack.bindCalls.Load() != 1 || h.stack.redeemCalls.Load() != 1 {
			t.Fatalf("unexpected RPC counts for ipc_unconfirmed: redeem=%d bind=%d", h.stack.redeemCalls.Load(), h.stack.bindCalls.Load())
		}
		assertNoSetupSecretLeak(t, "ipc_unconfirmed output", got+diag.String())
	})

	t.Run("native_link_ack_timeout_reconnecting", func(t *testing.T) {
		h := newGuidanceHarness(t, "", func(s *syntheticNativeStack) {
			s.suppressNativeHeartbeats.Store(true)
		}, nil)
		browserCli, withAuth := h.stack.newBrowserClient(h.stack.issueBrowserToken(h.stack.userID))
		go func() {
			userCode := waitForPendingUserCode(t, h.stack)
			if _, err := browserCli.ApproveNativeLogin(withAuth(t.Context()), &iamv1.ApproveNativeLoginRequest{
				UserCode: userCode,
				TenantId: iampub.FormatTenantID(h.stack.teamA),
			}); err != nil {
				t.Errorf("ApproveNativeLogin: %v", err)
			}
		}()

		var out, diag bytes.Buffer
		code := runPostSetupOwnerGuidance(t.Context(), h.outcome, &out, &diag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY:        func(context.Context, confirmationPrompt) (bool, error) { return true, nil },
			nativeAckTimeout:  300 * time.Millisecond,
			pollIntervalFloor: 20 * time.Millisecond,
		})
		if code != clikit.ExitOK {
			t.Fatalf("reconnecting exit=%d, want 0", code)
		}
		got := out.String()
		if strings.Contains(got, "Machine: Online") {
			t.Fatalf("reconnecting must not falsely claim Machine: Online:\n%s", got)
		}
		if !strings.Contains(got, "Personal session: Signed in · Workspace: Bound (reconnecting)") ||
			!strings.Contains(got, "Next: memoh daemon status") {
			t.Fatalf("unexpected reconnecting output:\n%s", got)
		}
		if h.stack.bindCalls.Load() != 1 || h.stack.redeemCalls.Load() != 1 {
			t.Fatalf("reconnecting must not replay bind or redeem: redeem=%d bind=%d",
				h.stack.redeemCalls.Load(), h.stack.bindCalls.Load())
		}
		assertNoSetupSecretLeak(t, "reconnecting output", got+diag.String())
	})
}

func TestSetupOwnerGuidanceTriggerMatrixAndEnvGuardrails(t *testing.T) {
	baseOutcome := setupMachineOutcome{
		server:                "https://api.example.com",
		connector:             "https://api.example.com",
		workspaceID:           wspub.NewWorkspaceID().String(),
		tenantID:              iampub.FormatTenantID(uuid.NewV7()),
		ownerScope:            workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		machineOnline:         true,
		stagedCleanupComplete: true,
		serviceDir:            t.TempDir(),
	}

	t.Run("tenant_scope_and_legacy_receipts_never_trigger", func(t *testing.T) {
		hTenant := newGuidanceHarness(t, "tenant", nil, nil)
		var out bytes.Buffer
		called := false
		code := runPostSetupOwnerGuidance(t.Context(), hTenant.outcome, &out, &out, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			confirmTTY: func(context.Context, confirmationPrompt) (bool, error) {
				called = true
				return true, nil
			},
		})
		if code != clikit.ExitOK || called || out.Len() != 0 || hTenant.stack.bindCalls.Load() != 0 {
			t.Fatalf("tenant scope must skip silently: code=%d called=%t out=%q", code, called, out.String())
		}

		for _, tc := range []struct {
			name string
			cfg  func(*syntheticNativeStack)
		}{
			{"missing_scope", func(s *syntheticNativeStack) { s.omitScope = true }},
			{"missing_tenant", func(s *syntheticNativeStack) { s.omitTenant = true }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hLegacy := newGuidanceHarness(t, "", tc.cfg, nil)
				var legacyOut bytes.Buffer
				legacyCalled := false
				c := runPostSetupOwnerGuidance(t.Context(), hLegacy.outcome, &legacyOut, &legacyOut, setupOwnerGuidanceDeps{
					lookupEnv:         func(string) (string, bool) { return "", false },
					hasControllingTTY: func() bool { return true },
					confirmTTY: func(context.Context, confirmationPrompt) (bool, error) {
						legacyCalled = true
						return true, nil
					},
				})
				if c != clikit.ExitOK || legacyCalled || legacyOut.Len() != 0 {
					t.Fatalf("legacy receipt %s must skip silently: code=%d called=%t out=%q", tc.name, c, legacyCalled, legacyOut.String())
				}
			})
		}
	})

	t.Run("ci_and_no_input_truthiness", func(t *testing.T) {
		for _, tc := range []struct {
			envKey string
			envVal string
			skip   bool
		}{
			{"CI", "true", true},
			{"CI", "1", true},
			{"CI", "yes", true},
			{"CI", "on", true},
			{"CI", "y", true},
			{"MEMOH_NO_INPUT", "1", true},
			{"MEMOH_NO_INPUT", "true", true},
			{"CI", "false", false},
			{"CI", "0", false},
			{"CI", "no", false},
			{"MEMOH_NO_INPUT", "false", false},
			{"MEMOH_NO_INPUT", "0", false},
			{"MEMOH_NO_INPUT", "off", false},
			{"MEMOH_NO_INPUT", "n", false},
		} {
			t.Run(tc.envKey+"="+tc.envVal, func(t *testing.T) {
				lookup := func(k string) (string, bool) {
					if k == tc.envKey {
						return tc.envVal, true
					}
					return "", false
				}
				decision, eligible := evaluateSetupOwnerEligibility(baseOutcome, lookup, func() bool { return true })
				if tc.skip {
					if eligible || decision.silent || decision.reason != "non-interactive" {
						t.Fatalf("expected non-interactive skip for %s=%s, got eligible=%t decision=%+v", tc.envKey, tc.envVal, eligible, decision)
					}
				} else if !eligible {
					t.Fatalf("expected eligible for %s=%s, got decision=%+v", tc.envKey, tc.envVal, decision)
				}
			})
		}
	})

	t.Run("explicit_personal_env_overrides", func(t *testing.T) {
		secretPAT := "mc_pat_live_do_not_echo_this_secret"
		for _, tc := range []struct {
			name        string
			env         map[string]string
			expectSkip  bool
			wantVarName string
		}{
			{"token", map[string]string{"MEMOH_TOKEN": secretPAT}, true, "MEMOH_TOKEN"},
			{"profile", map[string]string{"MEMOH_PROFILE": "work"}, true, "MEMOH_PROFILE"},
			{"team", map[string]string{"MEMOH_TEAM": "tnt_other"}, true, "MEMOH_TEAM"},
			{"other_server", map[string]string{"MEMOH_SERVER": "https://other.example.com"}, true, "MEMOH_SERVER"},
			{"same_server", map[string]string{"MEMOH_SERVER": "https://api.example.com:443/"}, false, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				lookup := func(k string) (string, bool) {
					v, ok := tc.env[k]
					return v, ok
				}
				var out bytes.Buffer
				decision, eligible := evaluateSetupOwnerEligibility(baseOutcome, lookup, func() bool { return true })
				if tc.expectSkip {
					if eligible || decision.silent {
						t.Fatalf("expected override skip for %s, got eligible=%t decision=%+v", tc.name, eligible, decision)
					}
					writeNotSignedInSummary(&out, true, decision.reason, decision.recovery)
					if !strings.Contains(out.String(), tc.wantVarName) ||
						!strings.Contains(out.String(), "unset") ||
						!strings.Contains(out.String(), "memoh config login --bind-workspace") ||
						strings.Contains(out.String(), secretPAT) {
						t.Fatalf("unexpected override output for %s:\n%s", tc.name, out.String())
					}
				} else if !eligible {
					t.Fatalf("expected eligible for %s, got decision=%+v", tc.name, decision)
				}
			})
		}
	})

	t.Run("resume_replacement_and_uncleaned_staged_skip_without_deleting_cred", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*setupMachineOutcome)
		}{
			{"resume_replacement", func(o *setupMachineOutcome) { o.wasResumeReplacement = true }},
			{"staged_incomplete", func(o *setupMachineOutcome) { o.stagedCleanupComplete = false }},
			{"foreground", func(o *setupMachineOutcome) { o.wasForeground = true }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				o := baseOutcome
				tc.mutate(&o)
				decision, eligible := evaluateSetupOwnerEligibility(o, func(string) (string, bool) { return "", false }, func() bool { return true })
				if eligible || !decision.silent {
					t.Fatalf("%s must silently skip personal guidance, got eligible=%t decision=%+v", tc.name, eligible, decision)
				}
			})
		}

		// Verify installation.stagedCleanupComplete() returns false even when OldCleanupPending is true.
		serviceDir := makePrivateTempServiceDir(t)
		binDir := filepath.Join(connectTestRoot(t), "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatalf("mkdir binDir: %v", err)
		}
		local, err := openInstallation(filepath.Join(binDir, "memoh"+exeSuffix), serviceDir)
		if err != nil {
			t.Fatalf("openInstallation: %v", err)
		}
		defer local.close()
		if !local.stagedCleanupComplete() {
			t.Fatal("expected stagedCleanupComplete=true when no staged record exists")
		}
		rec := setupReplacementRecord{
			Schema:             setupReplacementSchema,
			Previous:           &replacementPreviousRecord{Server: "https://api.example.com", Connector: "https://api.example.com", Workspace: wspub.NewWorkspaceID().String(), Workdir: connectTestRoot(t), HasCredential: true},
			RequestedServer:    "https://api.example.com",
			RequestedConnector: "https://api.example.com",
			RequestedWorkdir:   connectTestRoot(t),
			RequestedScope:     scopeUserValue,
			RequestedHosting:   platformDefaultHostingMode(),
			NewWorkspaceID:     wspub.NewWorkspaceID().String(),
			CredentialSaved:    true,
			OldCleanupPending:  true,
		}
		if writeErr := local.writeReplacement(rec); writeErr != nil {
			t.Fatalf("writeReplacement: %v", writeErr)
		}
		if hasActiveReplacementInDir(local.root) {
			t.Fatal("sanity check: hasActiveReplacementInDir excludes OldCleanupPending")
		}
		if local.stagedCleanupComplete() {
			t.Fatal("stagedCleanupComplete MUST return false when OldCleanupPending is true")
		}
	})

	t.Run("ipc_unavailable_reports_recovery_without_blocking", func(t *testing.T) {
		var out, diag bytes.Buffer
		code := runPostSetupOwnerGuidance(t.Context(), baseOutcome, &out, &diag, setupOwnerGuidanceDeps{
			lookupEnv:         func(string) (string, bool) { return "", false },
			hasControllingTTY: func() bool { return true },
			ipcWaitTimeout:    120 * time.Millisecond,
			ipcPollInterval:   20 * time.Millisecond,
		})
		if code != clikit.ExitOK ||
			!strings.Contains(out.String(), "Machine: Online · Personal session: Not signed in (owner daemon IPC unavailable)") ||
			!strings.Contains(out.String(), "Next: memoh config login --bind-workspace") {
			t.Fatalf("unexpected IPC unavailable result: code=%d\n%s", code, out.String())
		}
	})

	t.Run("foreground_notice_personal_vs_tenant", func(t *testing.T) {
		var personalOut, teamOut bytes.Buffer
		setupCard{name: "devbox", dir: "/tmp/proj", team: false}.printForegroundNotice(&personalOut)
		setupCard{name: "teambox", dir: "/tmp/proj", team: true}.printForegroundNotice(&teamOut)
		if !strings.Contains(personalOut.String(), "memoh config login --bind-workspace") {
			t.Fatalf("personal foreground notice missing personal login hint:\n%s", personalOut.String())
		}
		if strings.Contains(teamOut.String(), "memoh config login") {
			t.Fatalf("team foreground notice must not suggest personal login:\n%s", teamOut.String())
		}
	})
}

func TestSetupOwnerGuidanceWithHistoricalLinkMigratedTombstone(t *testing.T) {
	// Seed a real historical signed_out + link_migrated=true tombstone via real login + logout.
	seedTombstone := func(t *testing.T, serviceDir string) {
		t.Helper()
		oldStack := newSyntheticNativeStack(t)
		oldStack.autoApproveFor = oldStack.teamA
		host, err := acquireOwnerRuntime(ownerRuntimeConfig{
			serviceDir:    serviceDir,
			defaultServer: oldStack.url,
			remote:        newNativeSessionRemoteClient(),
		})
		if err != nil {
			t.Fatalf("acquireOwnerRuntime(tombstone): %v", err)
		}
		beg, err := host.Service().Login(t.Context(), owneripc.LoginRequest{
			Action: owneripc.LoginActionBegin,
			Server: oldStack.url,
		})
		if err != nil {
			t.Fatalf("tombstone Login(begin): %v", err)
		}
		if _, err = host.Service().Login(t.Context(), owneripc.LoginRequest{
			Action:        owneripc.LoginActionPoll,
			TransactionID: beg.TransactionID,
		}); err != nil {
			t.Fatalf("tombstone Login(poll): %v", err)
		}
		if bindErr := host.Service().SetLinkBinding(ownerauth.LinkBinding{
			WorkspaceID:   oldStack.workspaceA.String(),
			CredentialID:  "wcr_" + uuid.NewV7().String(),
			APIBase:       oldStack.url,
			ConnectorBase: oldStack.url,
		}); bindErr != nil {
			t.Fatalf("tombstone SetLinkBinding: %v", bindErr)
		}
		st, err := host.Service().Status(t.Context(), owneripc.StatusRequest{})
		if err != nil {
			t.Fatalf("tombstone Status: %v", err)
		}
		if _, err = host.Service().Logout(t.Context(), owneripc.LogoutRequest{ExpectedRevision: st.Revision}); err != nil {
			t.Fatalf("tombstone Logout: %v", err)
		}
		if err = host.Close(t.Context()); err != nil {
			t.Fatalf("close tombstone host: %v", err)
		}
		sum, found, err := ownerauth.ReadStateSummary(serviceDir)
		if err != nil || !found || sum.Mode != owneripc.ModeSignedOut || !sum.LinkMigrated {
			t.Fatalf("expected link_migrated tombstone, got (%+v, %t, %v)", sum, found, err)
		}
	}

	h := newGuidanceHarness(t, "", nil, func(serviceDir string) {
		seedTombstone(t, serviceDir)
	})
	// Because link_migrated=true, the daemon MUST NOT revive/dial static Link; machineOnline is false (Connecting).
	if h.outcome.machineOnline {
		t.Fatal("expected machineOnline=false under historical link_migrated tombstone")
	}
	if h.stack.staticLinkConnects.Load() != 0 {
		t.Fatalf("historical link_migrated tombstone must not dial static Link (staticLinkConnects=%d)", h.stack.staticLinkConnects.Load())
	}

	// 1. Declining guidance honestly reports Machine: Connecting (not Online) and keeps tombstone intact.
	var declOut, declDiag bytes.Buffer
	code := runPostSetupOwnerGuidance(t.Context(), h.outcome, &declOut, &declDiag, setupOwnerGuidanceDeps{
		lookupEnv:         func(string) (string, bool) { return "", false },
		hasControllingTTY: func() bool { return true },
		confirmTTY:        func(context.Context, confirmationPrompt) (bool, error) { return false, nil },
	})
	if code != clikit.ExitOK ||
		!strings.Contains(declOut.String(), "Machine: Connecting · Personal session: Not signed in (declined)") {
		t.Fatalf("unexpected tombstone decline output (code=%d):\n%s", code, declOut.String())
	}
	if h.stack.staticLinkConnects.Load() != 0 {
		t.Fatalf("declined tombstone flow must not dial static Link (got %d)", h.stack.staticLinkConnects.Load())
	}

	// 2. Explicit confirmation + browser approval succeeds via native LINK ticket without reviving static Link.
	browserCli, withAuth := h.stack.newBrowserClient(h.stack.issueBrowserToken(h.stack.userID))
	go func() {
		userCode := waitForPendingUserCode(t, h.stack)
		if _, err := browserCli.ApproveNativeLogin(withAuth(t.Context()), &iamv1.ApproveNativeLoginRequest{
			UserCode: userCode,
			TenantId: iampub.FormatTenantID(h.stack.teamA),
		}); err != nil {
			t.Errorf("ApproveNativeLogin: %v", err)
		}
	}()

	var accOut, accDiag bytes.Buffer
	code = runPostSetupOwnerGuidance(t.Context(), h.outcome, &accOut, &accDiag, setupOwnerGuidanceDeps{
		lookupEnv:         func(string) (string, bool) { return "", false },
		hasControllingTTY: func() bool { return true },
		confirmTTY:        func(context.Context, confirmationPrompt) (bool, error) { return true, nil },
		pollIntervalFloor: 20 * time.Millisecond,
	})
	if code != clikit.ExitOK ||
		!strings.Contains(accOut.String(), "Machine: Online · Personal session: Signed in · Workspace: Bound") {
		t.Fatalf("tombstone authorized flow failed (code=%d):\nstdout:\n%s\nstderr:\n%s", code, accOut.String(), accDiag.String())
	}
	if h.stack.staticLinkConnects.Load() != 0 || h.stack.nativeLinkConnects.Load() < 1 || h.stack.redeemCalls.Load() != 1 || h.stack.bindCalls.Load() != 1 {
		t.Fatalf("unexpected tombstone counters: static=%d native=%d redeem=%d bind=%d",
			h.stack.staticLinkConnects.Load(), h.stack.nativeLinkConnects.Load(), h.stack.redeemCalls.Load(), h.stack.bindCalls.Load())
	}
	assertNoSetupSecretLeak(t, "tombstone output", accOut.String()+accDiag.String())
}

func TestSetupOwnerGuidancePromptDefaultsAndConfirmErrorSummaries(t *testing.T) {
	t.Run("buildSetupOwnerPrompt_default_boundaries_and_unknown_kind_fail_closed", func(t *testing.T) {
		loginPrompt, err := buildSetupOwnerPrompt(memohcli.SetupOwnerPrompt{
			Kind:        memohcli.PromptLoginAndBind,
			Server:      "https://api.example.com",
			WorkspaceID: "wks_123",
			TenantID:    "tnt_456",
		})
		if err != nil || !loginPrompt.DefaultYes || loginPrompt.questionLine() != "Sign in and bind this workspace now? [Y/n]: " {
			t.Fatalf("PromptLoginAndBind = (%+v, %v), want DefaultYes=true [Y/n]", loginPrompt, err)
		}

		bindPrompt, err := buildSetupOwnerPrompt(memohcli.SetupOwnerPrompt{
			Kind:          memohcli.PromptBindExisting,
			Server:        "https://api.example.com",
			WorkspaceID:   "wks_123",
			TenantID:      "tnt_456",
			CurrentUserID: "usr_123",
			CurrentTeamID: "tnt_456",
		})
		if err != nil || bindPrompt.DefaultYes || bindPrompt.questionLine() != "Bind this workspace to the current personal session? [y/N]: " {
			t.Fatalf("PromptBindExisting = (%+v, %v), want DefaultYes=false [y/N]", bindPrompt, err)
		}

		if _, err := buildSetupOwnerPrompt(memohcli.SetupOwnerPrompt{Kind: "unknown_kind"}); err == nil {
			t.Fatal("expected error for unknown SetupOwnerPrompt kind")
		}
	})

	t.Run("confirm_errors_preserve_signed_out_and_signed_in_identities", func(t *testing.T) {
		h := newGuidanceHarness(t, "", nil, nil)
		postReplaceOutcome := h.outcome
		postReplaceOutcome.wasReplacement = true

		for _, tc := range []struct {
			name      string
			confirmFn func(context.Context, confirmationPrompt) (bool, error)
			wantLabel string
			wantExit  int
		}{
			{
				name:      "eof",
				confirmFn: func(context.Context, confirmationPrompt) (bool, error) { return false, io.EOF },
				wantLabel: "input closed",
				wantExit:  clikit.ExitOK,
			},
			{
				name: "invalid_input",
				confirmFn: func(context.Context, confirmationPrompt) (bool, error) {
					return false, memohcli.ErrConfirmationInvalidInput
				},
				wantLabel: "invalid input",
				wantExit:  clikit.ExitOK,
			},
			{
				name:      "no_controlling_tty",
				confirmFn: func(context.Context, confirmationPrompt) (bool, error) { return false, errNoControllingTerminal },
				wantLabel: "terminal error",
				wantExit:  clikit.ExitOK,
			},
			{
				name:      "tty_io",
				confirmFn: func(context.Context, confirmationPrompt) (bool, error) { return false, errTTYIO },
				wantLabel: "terminal error",
				wantExit:  clikit.ExitOK,
			},
			{
				name:      "canceled",
				confirmFn: func(context.Context, confirmationPrompt) (bool, error) { return false, context.Canceled },
				wantLabel: "canceled",
				wantExit:  exitCodeInterrupted,
			},
		} {
			t.Run("not_signed_in_post_replace_"+tc.name, func(t *testing.T) {
				var out, diag bytes.Buffer
				var gotPrompt confirmationPrompt
				code := runPostSetupOwnerGuidance(t.Context(), postReplaceOutcome, &out, &diag, setupOwnerGuidanceDeps{
					lookupEnv:         func(string) (string, bool) { return "", false },
					hasControllingTTY: func() bool { return true },
					confirmTTY: func(ctx context.Context, cp confirmationPrompt) (bool, error) {
						gotPrompt = cp
						return tc.confirmFn(ctx, cp)
					},
				})
				if !gotPrompt.DefaultYes || gotPrompt.questionLine() != "Sign in and bind this workspace now? [Y/n]: " {
					t.Fatalf("post-replacement login prompt must also default yes [Y/n], got %+v", gotPrompt)
				}
				if code != tc.wantExit ||
					!strings.Contains(out.String(), "Personal session: Not signed in ("+tc.wantLabel+")") ||
					!strings.Contains(out.String(), "Next: memoh config login --bind-workspace") {
					t.Fatalf("unexpected signed-out %s summary (code=%d):\n%s", tc.name, code, out.String())
				}
			})
		}

		// Sign in owner session (unbound) and verify errNoControllingTerminal / io.EOF / invalid_input
		// NEVER downgrade OwnerStatusSignedIn to "Not signed in" and preserve memoh workspace bind-session.
		provider, err := waitForPinnedOwnerProvider(t.Context(), h.outcome, 5*time.Second, 25*time.Millisecond)
		if err != nil {
			t.Fatalf("waitForPinnedOwnerProvider: %v", err)
		}
		browserCli, withAuth := h.stack.newBrowserClient(h.stack.issueBrowserToken(h.stack.userID))
		beg, err := provider.Login(t.Context(), owneripc.LoginRequest{
			Action: owneripc.LoginActionBegin,
			Server: h.stack.url,
		})
		if err != nil {
			t.Fatalf("pre-login begin: %v", err)
		}
		if _, err = browserCli.ApproveNativeLogin(withAuth(t.Context()), &iamv1.ApproveNativeLoginRequest{
			UserCode: beg.UserCode,
			TenantId: iampub.FormatTenantID(h.stack.teamA),
		}); err != nil {
			t.Fatalf("pre-login approve: %v", err)
		}
		if polled, pollErr := provider.Login(t.Context(), owneripc.LoginRequest{
			Action:        owneripc.LoginActionPoll,
			TransactionID: beg.TransactionID,
		}); pollErr != nil || polled.Status != "approved" {
			t.Fatalf("pre-login poll = (%+v, %v)", polled, pollErr)
		}

		for _, tc := range []struct {
			name      string
			err       error
			wantLabel string
		}{
			{"eof", io.EOF, "input closed"},
			{"invalid_input", memohcli.ErrConfirmationInvalidInput, "invalid input"},
			{"no_controlling_tty", errNoControllingTerminal, "terminal error"},
			{"tty_io", errTTYIO, "terminal error"},
		} {
			t.Run("signed_in_unbound_"+tc.name, func(t *testing.T) {
				var out, diag bytes.Buffer
				var gotPrompt confirmationPrompt
				code := runPostSetupOwnerGuidance(t.Context(), h.outcome, &out, &diag, setupOwnerGuidanceDeps{
					lookupEnv:         func(string) (string, bool) { return "", false },
					hasControllingTTY: func() bool { return true },
					confirmTTY: func(_ context.Context, cp confirmationPrompt) (bool, error) {
						gotPrompt = cp
						return false, tc.err
					},
				})
				if gotPrompt.DefaultYes || gotPrompt.questionLine() != "Bind this workspace to the current personal session? [y/N]: " {
					t.Fatalf("PromptBindExisting must stay [y/N], got %+v", gotPrompt)
				}
				if code != clikit.ExitOK ||
					strings.Contains(out.String(), "Not signed in") ||
					!strings.Contains(out.String(), "Personal session: Signed in · Workspace: Not bound ("+tc.wantLabel+")") ||
					!strings.Contains(out.String(), "Next: memoh workspace bind-session") {
					t.Fatalf("signed-in unbound %s downgraded or lost recovery (code=%d):\n%s", tc.name, code, out.String())
				}
			})
		}
	})
}
