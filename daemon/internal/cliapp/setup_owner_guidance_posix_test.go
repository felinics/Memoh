//go:build linux || darwin

package cliapp_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	"github.com/felinics/memoh/v2/daemon/internal/cliapp"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var setupUserCodeRe = regexp.MustCompile(`user_code=(MEM-[A-Z0-9]+)`)

type lockedOutputBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

type webOneLinerScenarioSpec struct {
	confirmWithEmptyEnter      bool
	runPostBindLifecycle       bool
	verifySecondReplaceDecline bool
}

type webOneLinerHarness struct {
	baseTmp        string
	projectDir     string
	tmpSubDir      string
	serviceDir     string
	childEnv       []string
	shPath         string
	stack          *cliapp.ExternalSyntheticStack
	releaseVersion string
	releaseBaseURL string
	instSHA        string
}

type ptyShellRun struct {
	cmd      *exec.Cmd
	ptmx     *os.File
	ptyOut   *lockedOutputBuffer
	readDone <-chan struct{}
	waitDone <-chan error
}

func TestMain(m *testing.M) {
	if code, handled := cliapp.RunLinuxDetachedE2EMain(); handled {
		os.Exit(code)
	}
	if os.Getenv(cliapp.ExternalHelperEnv) == "1" {
		if exe, err := os.Executable(); err == nil && filepath.Base(exe) == "memoh" {
			cliapp.ConfigureExternalSetupGuidanceHelper()
			args := os.Args[1:]
			if len(args) > 0 && args[0] == cliapp.ExternalHelperServeCmd {
				os.Exit(cliapp.RunExternalHelperDaemon())
			}
			os.Exit(cliapp.Run(args, os.Stdout, os.Stderr))
		}
	}
	os.Exit(m.Run())
}

func (b *lockedOutputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedOutputBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWebOneLinerPTYSetupOwnerLoginBindCLILogoutRestart(t *testing.T) {
	t.Run("default_enter_full_lifecycle", func(t *testing.T) {
		runWebOneLinerPTYSetupScenario(t, webOneLinerScenarioSpec{
			confirmWithEmptyEnter: true,
			runPostBindLifecycle:  true,
		})
	})

	t.Run("explicit_y_echo_and_second_oneliner_replace_declined_n", func(t *testing.T) {
		runWebOneLinerPTYSetupScenario(t, webOneLinerScenarioSpec{
			confirmWithEmptyEnter:      false,
			verifySecondReplaceDecline: true,
		})
	})

	t.Run("replace_default_enter_then_post_replace_login_default_yes_isolated", func(t *testing.T) {
		runWebOneLinerPTYReplaceThenLoginScenario(t)
	})
}

func newWebOneLinerHarness(t *testing.T) *webOneLinerHarness {
	t.Helper()
	t.Setenv("CI", "")
	t.Setenv("MEMOH_NO_INPUT", "")
	baseTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir symlinks: %v", err)
	}
	if chmodErr := os.Chmod(baseTmp, 0o700); chmodErr != nil { //nolint:gosec // G302: private temp directory requires owner execute bit 0700.
		t.Fatalf("chmod baseTmp: %v", chmodErr)
	}
	t.Setenv("HOME", baseTmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(baseTmp, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(baseTmp, ".local", "state"))

	projectDir := filepath.Join(baseTmp, "project")
	tmpSubDir := filepath.Join(baseTmp, "tmp")
	for _, d := range []string{projectDir, tmpSubDir} {
		if mkErr := os.MkdirAll(d, 0o700); mkErr != nil {
			t.Fatalf("mkdir %s: %v", d, mkErr)
		}
	}
	serviceDir, err := cliapp.ExternalDefaultServiceDir()
	if err != nil {
		t.Fatalf("defaultServiceDir: %v", err)
	}
	t.Cleanup(func() { stopHelperDaemonIfRunning(serviceDir) })

	stack := cliapp.NewExternalSyntheticStack(t)

	const releaseVersion = "2.3.4"
	platformKey := runtime.GOOS + "-" + runtime.GOARCH
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	binBytes, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatalf("read test binary: %v", err)
	}
	binSum := sha256.Sum256(binBytes)
	binSHA := hex.EncodeToString(binSum[:])

	var installerBytes []byte
	releaseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cli/install-" + releaseVersion + ".sh":
			w.Header().Set("Content-Type", "text/x-shellscript")
			_, _ = w.Write(installerBytes)
		case "/cli/memoh-" + releaseVersion + "-" + platformKey:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(binBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(releaseSrv.Close)

	releaseBaseURL := releaseSrv.URL + "/cli"
	installerBytes = renderRealPosixInstallerFromPack(t, releaseVersion, releaseBaseURL, platformKey, binSHA)
	instSum := sha256.Sum256(installerBytes)
	instSHA := hex.EncodeToString(instSum[:])

	return &webOneLinerHarness{
		baseTmp:        baseTmp,
		projectDir:     projectDir,
		tmpSubDir:      tmpSubDir,
		serviceDir:     serviceDir,
		childEnv:       buildIsolatedSSHEnv(baseTmp, tmpSubDir),
		shPath:         pickPosixShell(t),
		stack:          stack,
		releaseVersion: releaseVersion,
		releaseBaseURL: releaseBaseURL,
		instSHA:        instSHA,
	}
}

func (h *webOneLinerHarness) formatOneLiner(t *testing.T, enrollCode string) string {
	t.Helper()
	canonicalCmd, err := connectcommand.FormatPOSIX(clientdist.InstallTarget{
		BaseURL:          h.releaseBaseURL,
		Version:          h.releaseVersion,
		POSIXScriptSHA:   h.instSHA,
		WindowsScriptSHA: strings.Repeat("b", 64),
	}, h.stack.URL(), h.projectDir, false)
	if err != nil {
		t.Fatalf("connectcommand.FormatPOSIX: %v", err)
	}
	return buildByteIsomorphicWebPrivateSetupCommand(t, canonicalCmd, enrollCode)
}

func (h *webOneLinerHarness) startOneLinerPTY(t *testing.T, oneLiner string) *ptyShellRun {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = tty.Close()
		_ = ptmx.Close()
	})

	cmdPipeR, cmdPipeW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = cmdPipeR.Close()
		_ = cmdPipeW.Close()
	})

	cmd := exec.CommandContext(t.Context(), h.shPath) //nolint:gosec // G204: invokes verified local POSIX shell in isolated PTY test.
	cmd.Env = h.childEnv
	cmd.Dir = h.projectDir
	cmd.Stdin = cmdPipeR
	cmd.Stdout = tty
	cmd.Stderr = tty
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    1,
	}
	if startErr := cmd.Start(); startErr != nil {
		t.Fatalf("start shell on controlling PTY: %v", startErr)
	}
	_ = tty.Close()
	_ = cmdPipeR.Close()

	if _, writeErr := io.WriteString(cmdPipeW, oneLiner+"\nexit $?\n"); writeErr != nil {
		t.Fatalf("write one-liner to shell pipe: %v", writeErr)
	}
	_ = cmdPipeW.Close()

	var ptyOut lockedOutputBuffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&ptyOut, ptmx)
	}()
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	return &ptyShellRun{
		cmd:      cmd,
		ptmx:     ptmx,
		ptyOut:   &ptyOut,
		readDone: readDone,
		waitDone: waitDone,
	}
}

func (r *ptyShellRun) waitForOutput(t *testing.T, serviceDir, desc string, pred func(string) bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if pred(r.ptyOut.String()) {
			return
		}
		select {
		case runErr := <-r.waitDone:
			<-r.readDone
			t.Fatalf("shell exited early while waiting for %s (err=%v):\n%s\ndaemon log:\n%s",
				desc, runErr, r.ptyOut.String(), readHelperDaemonLog(serviceDir))
		default:
		}
		if time.Now().After(deadline) {
			_ = r.cmd.Process.Kill()
			t.Fatalf("timed out waiting for %s:\n%s\ndaemon log:\n%s",
				desc, r.ptyOut.String(), readHelperDaemonLog(serviceDir))
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (r *ptyShellRun) waitExit(t *testing.T, serviceDir string) (string, error) {
	t.Helper()
	var runErr error
	select {
	case runErr = <-r.waitDone:
	case <-time.After(20 * time.Second):
		_ = r.cmd.Process.Kill()
		t.Fatalf("timed out waiting for setup completion:\n%s\ndaemon log:\n%s",
			r.ptyOut.String(), readHelperDaemonLog(serviceDir))
	}
	_ = r.ptmx.Close()
	<-r.readDone
	return r.ptyOut.String(), runErr
}

func runWebOneLinerPTYSetupScenario(t *testing.T, spec webOneLinerScenarioSpec) {
	t.Helper()
	h := newWebOneLinerHarness(t)
	enrollCode := h.stack.IssueEnrollCode(h.stack.TeamA())
	browserTok := h.stack.IssueBrowserToken(h.stack.UserID())
	browserCli, withBrowserAuth := h.stack.NewBrowserClient(browserTok)

	run := h.startOneLinerPTY(t, h.formatOneLiner(t, enrollCode))
	const loginPrompt = "Sign in and bind this workspace now? [Y/n]: "

	// 1. Wait for machine setup card Standby + controlling-PTY [Y/n] confirmation prompt.
	run.waitForOutput(t, h.serviceDir, "machine standby and [Y/n] confirmation prompt", func(out string) bool {
		return strings.Contains(out, "◌ Standby (awaiting bind)") && strings.Contains(out, loginPrompt)
	})
	if h.stack.RedeemCalls() != 1 {
		t.Fatalf("RedeemConnectToken calls before confirmation = %d, want 1", h.stack.RedeemCalls())
	}
	if h.stack.BindCalls() != 0 {
		t.Fatalf("bindCalls before confirmation = %d, want 0", h.stack.BindCalls())
	}

	// 2. Confirm on the controlling PTY even though setup's stdin came from the printf pipe.
	if spec.confirmWithEmptyEnter {
		if _, writeErr := run.ptmx.WriteString("\r"); writeErr != nil {
			t.Fatalf("write CR to PTY master: %v", writeErr)
		}
	} else {
		if _, writeErr := run.ptmx.WriteString("y"); writeErr != nil {
			t.Fatalf("write y to PTY master: %v", writeErr)
		}
		run.waitForOutput(t, h.serviceDir, "visible y echo after [Y/n] prompt", func(out string) bool {
			_, after, ok := strings.Cut(out, loginPrompt)
			return ok && strings.HasPrefix(after, "y")
		})
		if _, writeErr := run.ptmx.WriteString("\r"); writeErr != nil {
			t.Fatalf("write CR after y to PTY master: %v", writeErr)
		}
	}

	// 3. Wait for verification URL with mode=native & user_code, verify bindCalls == 0 before approval.
	var userCode string
	run.waitForOutput(t, h.serviceDir, "browser verification URL with mode=native and user_code", func(out string) bool {
		if !strings.Contains(out, "mode=native") {
			return false
		}
		match := setupUserCodeRe.FindStringSubmatch(out)
		if len(match) != 2 {
			return false
		}
		userCode = match[1]
		return true
	})
	if h.stack.BindCalls() != 0 {
		t.Fatalf("bindCalls before browser approval = %d, want 0", h.stack.BindCalls())
	}

	regWorkspace, regConnector, ok, err := cliapp.ExternalReadSavedRegistration(h.serviceDir)
	if err != nil || !ok || regWorkspace == "" {
		t.Fatalf("ExternalReadSavedRegistration = (%q, %q, %t, %v)", regWorkspace, regConnector, ok, err)
	}
	wsID, err := wspub.ParseWorkspaceID(regWorkspace)
	if err != nil {
		t.Fatalf("ParseWorkspaceID(%q): %v", regWorkspace, err)
	}
	wantTenantID := iampub.FormatTenantID(h.stack.TeamA())

	// 4. Simulate browser InspectNativeLogin + ApproveNativeLogin over real ConnectRPC.
	inspectResp, err := browserCli.InspectNativeLogin(withBrowserAuth(t.Context()), &iamv1.InspectNativeLoginRequest{
		UserCode: userCode,
	})
	if err != nil {
		t.Fatalf("InspectNativeLogin(%q): %v", userCode, err)
	}
	if !strings.Contains(inspectResp.GetClientName(), regWorkspace) ||
		!strings.Contains(inspectResp.GetClientName(), wantTenantID) {
		t.Fatalf("InspectNativeLogin ClientName = %q, want workspace %s and tenant %s",
			inspectResp.GetClientName(), regWorkspace, wantTenantID)
	}
	if _, err = browserCli.ApproveNativeLogin(withBrowserAuth(t.Context()), &iamv1.ApproveNativeLoginRequest{
		UserCode: userCode,
		TenantId: wantTenantID,
	}); err != nil {
		t.Fatalf("ApproveNativeLogin(%q): %v", userCode, err)
	}

	// 5. Same setup process completes GetWorkspaceCredential -> CAS BindWorkspaceNativeSession ->
	//    POST /v1/link-binding -> static cred revocation + vault cleanup -> native LINK heartbeat ACK
	//    -> prints layered online+signed-in+bound summary and exits 0.
	finalOut, runErr := run.waitExit(t, h.serviceDir)
	if runErr != nil {
		t.Fatalf("web one-liner shell failed: %v\npty output:\n%s\ndaemon log:\n%s",
			runErr, finalOut, readHelperDaemonLog(h.serviceDir))
	}
	if !strings.Contains(finalOut, "Machine: Online · Personal session: Signed in · Workspace: Bound") {
		t.Fatalf("missing final layered success line:\n%s", finalOut)
	}
	if !strings.Contains(finalOut, "You can now run 'memoh --help' in any terminal. Signing out of this device will disconnect this workspace.") {
		t.Fatalf("missing final guidance line:\n%s", finalOut)
	}
	if h.stack.RedeemCalls() != 1 || h.stack.GetCredCalls() != 1 || h.stack.BindCalls() != 1 {
		t.Fatalf("unexpected RPC counts: redeem=%d getCred=%d bind=%d",
			h.stack.RedeemCalls(), h.stack.GetCredCalls(), h.stack.BindCalls())
	}
	waitUntilCond(t, "single active native Link stream", func() bool {
		return h.stack.NativeLinkConnects() >= 1 && h.stack.ActiveLinkStreams() == 1
	})
	// Session-only setup must never write any legacy static credential file.
	if credDir, dirErr := vault.FileDirectory(); dirErr == nil && credDir != "" {
		if entries, readErr := os.ReadDir(credDir); readErr == nil && len(entries) != 0 {
			t.Fatalf("unexpected static credential files in %s: %v", credDir, entries)
		}
	}
	_ = wsID
	_ = regConnector
	_ = regWorkspace
	assertNoLeftoverNativeAckDirs(t, h.serviceDir)
	assertNoSecretMarkers(t, "PTY output", finalOut)
	assertNoSecretMarkers(t, "daemon log", readHelperDaemonLog(h.serviceDir))

	if spec.verifySecondReplaceDecline {
		// Stop the first helper daemon cleanly so the existing registration is inspected
		// for replacement confirmation rather than blocked as an unmanaged foreground lock.
		stopHelperDaemonIfRunning(h.serviceDir)
		secondCode := h.stack.IssueEnrollCode(h.stack.TeamA())
		secondRun := h.startOneLinerPTY(t, h.formatOneLiner(t, secondCode))
		const replacePrompt = "Replace the local registration? [Y/n]: "
		secondRun.waitForOutput(t, h.serviceDir, "Replace [Y/n] confirmation prompt", func(out string) bool {
			return strings.Contains(out, replacePrompt)
		})
		if _, writeErr := secondRun.ptmx.WriteString("n\r"); writeErr != nil {
			t.Fatalf("write n to second one-liner PTY: %v", writeErr)
		}
		secondOut, secondErr := secondRun.waitExit(t, h.serviceDir)
		if secondErr == nil {
			t.Fatalf("declined replacement one-liner unexpectedly exited 0:\n%s", secondOut)
		}
		if h.stack.RedeemCalls() != 1 || h.stack.BindCalls() != 1 {
			t.Fatalf("declined replacement must not redeem or rebind: redeem=%d bind=%d",
				h.stack.RedeemCalls(), h.stack.BindCalls())
		}
		gotWS, _, gotOK, regErr := cliapp.ExternalReadSavedRegistration(h.serviceDir)
		if regErr != nil || !gotOK || gotWS != regWorkspace {
			t.Fatalf("declined replacement altered registration: (%q, %t, %v), want %q", gotWS, gotOK, regErr, regWorkspace)
		}
		assertNoSecretMarkers(t, "second declined PTY output", secondOut)
	}

	if !spec.runPostBindLifecycle {
		return
	}

	// 6. Fresh independent processes invoke installed memoh with zero PAT / zero second login.
	installedBin := filepath.Join(h.baseTmp, ".local", "bin", "memoh")
	runInstalled := func(args ...string) string {
		t.Helper()
		c := exec.CommandContext(t.Context(), installedBin, args...) //nolint:gosec // G204: invokes verified installed test binary in t.TempDir().
		c.Env = h.childEnv
		c.Dir = h.projectDir
		var outBuf, errBuf bytes.Buffer
		c.Stdout = &outBuf
		c.Stderr = &errBuf
		if execErr := c.Run(); execErr != nil {
			t.Fatalf("installed memoh %v failed: %v\nstdout:\n%s\nstderr:\n%s",
				args, execErr, outBuf.String(), errBuf.String())
		}
		assertNoSecretMarkers(t, fmt.Sprintf("memoh %v output", args), outBuf.String()+errBuf.String())
		return outBuf.String()
	}

	helpOut := runInstalled("--help")
	for _, want := range []string{"Remote Commands:", "session", "ask"} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("fresh memoh --help missing %q:\n%s", want, helpOut)
		}
	}
	sessOut := runInstalled("session", "list", "--json")
	if h.stack.ListConvCalls() < 1 || !strings.Contains(sessOut, h.stack.SampleConvID().String()) {
		t.Fatalf("fresh memoh session list failed (calls=%d):\n%s", h.stack.ListConvCalls(), sessOut)
	}
	askOut := runInstalled("ask", "list", "--session", h.stack.SampleConvID().String(), "--json")
	if h.stack.GetConvCalls() < 1 || !strings.Contains(askOut, "7") {
		t.Fatalf("fresh memoh ask list failed (calls=%d):\n%s", h.stack.GetConvCalls(), askOut)
	}

	// 7. Logout closes WSS, persists signed_out tombstone, and restarted daemon dials ZERO Links.
	logoutRaw := runInstalled("config", "logout", "--json")
	var logoutJSON map[string]any
	if unmarshalErr := json.Unmarshal([]byte(logoutRaw), &logoutJSON); unmarshalErr != nil {
		t.Fatalf("unmarshal logout json: %v\nraw=%s", unmarshalErr, logoutRaw)
	}
	if logoutJSON["local_cleared"] != true ||
		logoutJSON["remote_revocation"] != "confirmed" ||
		logoutJSON["link_closed"] != true {
		t.Fatalf("unexpected logout response: %v", logoutJSON)
	}
	waitUntilCond(t, "active Link streams drop to zero after logout", func() bool {
		return h.stack.ActiveLinkStreams() == 0
	})

	stopHelperDaemonIfRunning(h.serviceDir)
	idBeforeRestart := h.stack.LinkIdentifyCalls()
	connBeforeRestart := h.stack.LinkConnectCalls()

	// Restart fresh daemon process on the same serviceDir and verify signed_out + zero Link dials.
	restartCmd := exec.CommandContext(t.Context(), installedBin, cliapp.ExternalHelperServeCmd) //nolint:gosec // G204: invokes verified installed test binary in t.TempDir().
	restartCmd.Env = h.childEnv
	restartCmd.Dir = h.projectDir
	restartCmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if startErr := restartCmd.Start(); startErr != nil {
		t.Fatalf("start restarted helper daemon: %v", startErr)
	}
	t.Cleanup(func() {
		_ = restartCmd.Process.Signal(syscall.SIGTERM)
		_ = restartCmd.Wait()
	})
	ipcCli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: h.serviceDir})
	waitUntilCond(t, "restarted daemon owner IPC ready", func() bool {
		st, stErr := ipcCli.Status(t.Context(), owneripc.StatusRequest{})
		return stErr == nil && st.Mode == owneripc.ModeSignedOut
	})
	time.Sleep(250 * time.Millisecond)
	if h.stack.LinkIdentifyCalls() != idBeforeRestart || h.stack.LinkConnectCalls() != connBeforeRestart {
		t.Fatalf("restarted signed-out daemon dialed Link WSS: identify %d->%d connect %d->%d",
			idBeforeRestart, h.stack.LinkIdentifyCalls(),
			connBeforeRestart, h.stack.LinkConnectCalls())
	}
	statusRaw := runInstalled("config", "status", "--json")
	var statusJSON map[string]any
	if unmarshalErr := json.Unmarshal([]byte(statusRaw), &statusJSON); unmarshalErr != nil {
		t.Fatalf("unmarshal status json: %v\nraw=%s", unmarshalErr, statusRaw)
	}
	if statusJSON["mode"] != "signed_out" || statusJSON["authenticated"] != false {
		t.Fatalf("unexpected restarted config status: %v", statusJSON)
	}
}

func runWebOneLinerPTYReplaceThenLoginScenario(t *testing.T) {
	t.Helper()
	h := newWebOneLinerHarness(t)
	browserTok := h.stack.IssueBrowserToken(h.stack.UserID())
	browserCli, withBrowserAuth := h.stack.NewBrowserClient(browserTok)

	const loginPrompt = "Sign in and bind this workspace now? [Y/n]: "
	const replacePrompt = "Replace the local registration? [Y/n]: "

	// 1. Seed initial local registration via one-liner, declining personal sign-in.
	firstCode := h.stack.IssueEnrollCode(h.stack.TeamA())
	firstRun := h.startOneLinerPTY(t, h.formatOneLiner(t, firstCode))
	firstRun.waitForOutput(t, h.serviceDir, "first setup standby and login prompt", func(out string) bool {
		return strings.Contains(out, "◌ Standby (awaiting bind)") && strings.Contains(out, loginPrompt)
	})
	if _, wErr := firstRun.ptmx.WriteString("n\r"); wErr != nil {
		t.Fatalf("write n to first setup PTY: %v", wErr)
	}
	firstOut, firstErr := firstRun.waitExit(t, h.serviceDir)
	if firstErr != nil {
		t.Fatalf("initial setup failed: %v\n%s", firstErr, firstOut)
	}
	firstWS, _, ok, err := cliapp.ExternalReadSavedRegistration(h.serviceDir)
	if err != nil || !ok || firstWS == "" {
		t.Fatalf("initial ExternalReadSavedRegistration = (%q, %t, %v)", firstWS, ok, err)
	}
	// Stop initial helper daemon cleanly so the previous workspace lock is released before replacement.
	stopHelperDaemonIfRunning(h.serviceDir)

	// 2. Run second one-liner to trigger replacement confirmation [Y/n]: send empty Enter PLUS extra newline.
	secondCode := h.stack.IssueEnrollCode(h.stack.TeamA())
	secondRun := h.startOneLinerPTY(t, h.formatOneLiner(t, secondCode))
	secondRun.waitForOutput(t, h.serviceDir, "replacement [Y/n] prompt", func(out string) bool {
		return strings.Contains(out, replacePrompt)
	})
	if _, wErr := secondRun.ptmx.WriteString("\r\n\r\n"); wErr != nil {
		t.Fatalf("write default Enter + extra CRLF to replacement PTY: %v", wErr)
	}

	// 3. Replacement succeeds on default Y and enters post-replacement personal login prompt [Y/n]:
	//    extra newline from the first prompt must be drained and MUST NOT auto-trigger browser login!
	secondRun.waitForOutput(t, h.serviceDir, "post-replacement pre-prompt ignored notice and [Y/n] login prompt", func(out string) bool {
		return strings.Contains(out, "Input received before the prompt was ignored. Please answer again.") &&
			strings.Contains(out, loginPrompt)
	})
	if h.stack.RedeemCalls() != 2 {
		t.Fatalf("RedeemCalls after replacement = %d, want 2", h.stack.RedeemCalls())
	}
	if strings.Contains(secondRun.ptyOut.String(), "mode=native") || h.stack.BindCalls() != 0 {
		t.Fatalf("extra newline from replacement prompt prematurely started login/bind:\n%s", secondRun.ptyOut.String())
	}

	// 4. Explicit fresh empty Enter on post-replacement [Y/n]: starts login and binds cleanly.
	if _, wErr := secondRun.ptmx.WriteString("\r"); wErr != nil {
		t.Fatalf("write fresh Enter to post-replacement login prompt: %v", wErr)
	}
	var userCode string
	secondRun.waitForOutput(t, h.serviceDir, "post-replacement verification URL", func(out string) bool {
		if !strings.Contains(out, "mode=native") {
			return false
		}
		match := setupUserCodeRe.FindStringSubmatch(out)
		if len(match) != 2 {
			return false
		}
		userCode = match[1]
		return true
	})
	wantTenantID := iampub.FormatTenantID(h.stack.TeamA())
	if _, approveErr := browserCli.ApproveNativeLogin(withBrowserAuth(t.Context()), &iamv1.ApproveNativeLoginRequest{
		UserCode: userCode,
		TenantId: wantTenantID,
	}); approveErr != nil {
		t.Fatalf("ApproveNativeLogin(%q): %v", userCode, approveErr)
	}
	finalOut, finalErr := secondRun.waitExit(t, h.serviceDir)
	if finalErr != nil {
		t.Fatalf("post-replacement setup failed: %v\n%s\ndaemon log:\n%s",
			finalErr, finalOut, readHelperDaemonLog(h.serviceDir))
	}
	if !strings.Contains(finalOut, "Machine: Online · Personal session: Signed in · Workspace: Bound") {
		t.Fatalf("missing post-replacement bound summary:\n%s", finalOut)
	}
	secondWS, _, ok, err := cliapp.ExternalReadSavedRegistration(h.serviceDir)
	if err != nil || !ok || secondWS == "" || secondWS == firstWS {
		t.Fatalf("expected replaced workspace != %q, got (%q, %t, %v)", firstWS, secondWS, ok, err)
	}
	if h.stack.BindCalls() != 1 {
		t.Fatalf("BindCalls = %d, want 1", h.stack.BindCalls())
	}
	assertNoLeftoverNativeAckDirs(t, h.serviceDir)
	assertNoSecretMarkers(t, "replacement PTY output", finalOut)
}

func TestControllingPTYNegativePathsAndNonInteractiveTerminal(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("MEMOH_NO_INPUT", "")

	runPTYScenario := func(t *testing.T, withCTTY bool, ptyInputs [][]byte, wantExit int, wantSubstr string) {
		t.Helper()
		baseTmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatalf("eval temp dir symlinks: %v", err)
		}
		if chmodErr := os.Chmod(baseTmp, 0o700); chmodErr != nil { //nolint:gosec // G302: private temp directory requires owner execute bit 0700.
			t.Fatalf("chmod baseTmp: %v", chmodErr)
		}
		t.Setenv("HOME", baseTmp)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(baseTmp, ".config"))
		t.Setenv("XDG_STATE_HOME", filepath.Join(baseTmp, ".local", "state"))

		projectDir := filepath.Join(baseTmp, "project")
		binDir := filepath.Join(baseTmp, ".local", "bin")
		tmpSubDir := filepath.Join(baseTmp, "tmp")
		for _, d := range []string{projectDir, binDir, tmpSubDir} {
			if mkErr := os.MkdirAll(d, 0o700); mkErr != nil {
				t.Fatalf("mkdir %s: %v", d, mkErr)
			}
		}
		serviceDir, err := cliapp.ExternalDefaultServiceDir()
		if err != nil {
			t.Fatalf("defaultServiceDir: %v", err)
		}
		t.Cleanup(func() { stopHelperDaemonIfRunning(serviceDir) })

		exePath, err := os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
		binBytes, err := os.ReadFile(exePath)
		if err != nil {
			t.Fatalf("read test binary: %v", err)
		}
		installedBin := filepath.Join(binDir, "memoh")
		if writeErr := os.WriteFile(installedBin, binBytes, 0o700); writeErr != nil { //nolint:gosec // G306: private test executable requires owner execute bit 0700.
			t.Fatalf("write installed memoh: %v", writeErr)
		}

		stack := cliapp.NewExternalSyntheticStack(t)
		enrollCode := stack.IssueEnrollCode(stack.TeamA())

		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		defer func() {
			_ = inR.Close()
			_ = inW.Close()
		}()
		if _, writeErr := io.WriteString(inW, enrollCode+"\n"); writeErr != nil {
			t.Fatalf("write enroll code: %v", writeErr)
		}
		_ = inW.Close()

		cmd := exec.CommandContext(t.Context(), installedBin, "setup", "--server", stack.URL(), "--workdir", projectDir) //nolint:gosec // G204: invokes verified installed test binary in t.TempDir().
		cmd.Env = buildIsolatedSSHEnv(baseTmp, tmpSubDir)
		cmd.Dir = projectDir
		cmd.Stdin = inR

		var outBuf lockedOutputBuffer
		var ptmx, tty *os.File
		if withCTTY {
			ptmx, tty, err = pty.Open()
			if err != nil {
				t.Fatalf("pty.Open: %v", err)
			}
			defer func() {
				_ = tty.Close()
				_ = ptmx.Close()
			}()
			cmd.Stdout = tty
			cmd.Stderr = tty
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 1}
		} else {
			cmd.Stdout = &outBuf
			cmd.Stderr = &outBuf
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		}

		if startErr := cmd.Start(); startErr != nil {
			t.Fatalf("start setup: %v", startErr)
		}
		_ = inR.Close()
		readDone := make(chan struct{})
		if withCTTY {
			_ = tty.Close()
			go func() {
				defer close(readDone)
				_, _ = io.Copy(&outBuf, ptmx)
			}()
			cursor := 0
			for _, chunk := range ptyInputs {
				deadline := time.Now().Add(15 * time.Second)
				for {
					cur := outBuf.String()
					if idx := strings.Index(cur[cursor:], "[Y/n]: "); idx >= 0 {
						cursor += idx + len("[Y/n]: ")
						break
					}
					if time.Now().After(deadline) {
						_ = cmd.Process.Kill()
						t.Fatalf("timed out waiting for [Y/n]: prompt:\n%s", cur)
					}
					time.Sleep(25 * time.Millisecond)
				}
				if _, wErr := ptmx.Write(chunk); wErr != nil {
					t.Fatalf("write PTY input: %v", wErr)
				}
			}
		} else {
			close(readDone)
		}

		runErr := cmd.Wait()
		if withCTTY {
			_ = ptmx.Close()
		}
		<-readDone

		gotExit := 0
		if runErr != nil {
			if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
				gotExit = exitErr.ExitCode()
			} else {
				t.Fatalf("unexpected wait error: %v", runErr)
			}
		}
		if gotExit != wantExit {
			t.Fatalf("exit code = %d, want %d\noutput:\n%s", gotExit, wantExit, outBuf.String())
		}
		out := outBuf.String()
		if !strings.Contains(out, wantSubstr) {
			t.Fatalf("output missing %q:\n%s", wantSubstr, out)
		}
		if !strings.Contains(out, "Next: memoh config login --bind-workspace") {
			t.Fatalf("output missing recovery command:\n%s", out)
		}
		if stack.RedeemCalls() != 1 || stack.BindCalls() != 0 {
			t.Fatalf("unexpected RPC counts: redeem=%d bind=%d", stack.RedeemCalls(), stack.BindCalls())
		}
		assertNoSecretMarkers(t, "pty negative output", out)
	}

	t.Run("decline_n", func(t *testing.T) {
		runPTYScenario(t, true, [][]byte{[]byte("n\r")}, clikit.ExitOK, "Machine: Standby (awaiting bind) · Personal session: Not signed in (declined)")
	})
	t.Run("eof_ctrl_d", func(t *testing.T) {
		runPTYScenario(t, true, [][]byte{{0x04}}, clikit.ExitOK, "Machine: Standby (awaiting bind) · Personal session: Not signed in (input closed)")
	})
	t.Run("invalid_input_exhausted", func(t *testing.T) {
		runPTYScenario(t, true, [][]byte{[]byte("yy\r"), []byte("foo\r"), []byte("bar\r")}, clikit.ExitOK, "Machine: Standby (awaiting bind) · Personal session: Not signed in (invalid input)")
	})
	t.Run("ctrl_c_interrupt_130", func(t *testing.T) {
		runPTYScenario(t, true, [][]byte{{0x03}}, cliapp.ExternalExitInterrupted, "Machine: Standby (awaiting bind) · Personal session: Not signed in (canceled)")
	})
	t.Run("no_controlling_terminal", func(t *testing.T) {
		runPTYScenario(t, false, nil, clikit.ExitOK, "Machine: Standby (awaiting bind) · Personal session: Not signed in (no interactive terminal)")
	})
}

func renderRealPosixInstallerFromPack(t *testing.T, version, baseURL, platformKey, binSHA string) []byte {
	t.Helper()
	packScript, err := filepath.Abs(filepath.Join("..", "..", "..", "cli", "release", "scripts", "pack.mjs"))
	if err != nil {
		t.Fatalf("resolve pack.mjs path: %v", err)
	}
	if _, statErr := os.Stat(packScript); statErr != nil {
		t.Fatalf("pack.mjs not found at %s: %v", packScript, statErr)
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node required to execute pack.mjs: %v", err)
	}
	packURL := (&url.URL{Scheme: "file", Path: packScript}).String()
	js := `
import { renderPosixInstaller, loadPlatforms } from ` + strconv.Quote(packURL) + `;
const allPlatforms = loadPlatforms();
const out = renderPosixInstaller({
  version: process.env.MEMOH_PACK_VER,
  baseURL: process.env.MEMOH_PACK_BASE,
  artifacts: { [process.env.MEMOH_PACK_PLAT]: { sha256: process.env.MEMOH_PACK_SHA } },
  allPlatforms,
});
process.stdout.write(out);
`
	cmd := exec.CommandContext(t.Context(), nodePath, "--input-type=module", "-e", js) //nolint:gosec // G204: runs local node with repository pack.mjs in test.
	cmd.Env = append(os.Environ(),
		"MEMOH_PACK_VER="+version,
		"MEMOH_PACK_BASE="+baseURL,
		"MEMOH_PACK_PLAT="+platformKey,
		"MEMOH_PACK_SHA="+binSHA,
	)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if runErr := cmd.Run(); runErr != nil {
		t.Fatalf("pack.mjs renderPosixInstaller failed: %v\nstderr=%s", runErr, errBuf.String())
	}
	return out.Bytes()
}

// buildByteIsomorphicWebPrivateSetupCommand mirrors oss/apps/web/src/data/workspaces/connectCommand.ts
// buildPrivateSetupCommand byte-for-byte without duplicating or altering the web implementation.
func buildByteIsomorphicWebPrivateSetupCommand(t *testing.T, canonicalCmd, token string) string {
	t.Helper()
	const anchor = `; sh "$d/install.sh" --server `
	const suffix = `)`
	if !strings.HasSuffix(canonicalCmd, suffix) {
		t.Fatalf("unexpected canonical command suffix: %q", canonicalCmd)
	}
	idx := strings.Index(canonicalCmd, anchor)
	if idx < 0 || strings.Contains(canonicalCmd[idx+1:], anchor) {
		t.Fatalf("unexpected canonical command anchor: %q", canonicalCmd)
	}
	prefix := canonicalCmd[:idx]
	execCmd := canonicalCmd[idx+2 : len(canonicalCmd)-len(suffix)]
	return fmt.Sprintf(
		`%s; case "$(LC_ALL=C \type printf 2>/dev/null)" in *builtin*) \printf '%%s\n' '%s' | %s;; *) echo 'built-in printf is required' >&2; exit 1;; esac%s`,
		prefix, token, execCmd, suffix,
	)
}

func buildIsolatedSSHEnv(baseTmp, tmpSubDir string) []string {
	pathVal := os.Getenv("PATH")
	if pathVal == "" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	return []string{
		"PATH=" + pathVal,
		"HOME=" + baseTmp,
		"XDG_CONFIG_HOME=" + filepath.Join(baseTmp, ".config"),
		"XDG_STATE_HOME=" + filepath.Join(baseTmp, ".local", "state"),
		"TMPDIR=" + tmpSubDir,
		"MEMOH_NO_AUTO_UPDATE=1",
		"SSH_CONNECTION=192.0.2.10 52123 192.0.2.20 22",
		"SSH_TTY=/dev/pts/9",
		"TERM=xterm-256color",
		"NO_PROXY=127.0.0.1,localhost",
		"no_proxy=127.0.0.1,localhost",
		cliapp.ExternalHelperEnv + "=1",
	}
}

func pickPosixShell(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{"/bin/bash", "/usr/bin/bash", "/bin/sh"} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	t.Fatal("no POSIX shell found")
	return ""
}

func stopHelperDaemonIfRunning(serviceDir string) {
	pid, ok := cliapp.ReadExternalHelperDaemonPID(serviceDir)
	if !ok {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	_ = os.Remove(filepath.Join(serviceDir, cliapp.ExternalHelperDaemonPIDFile))
}

func readHelperDaemonLog(serviceDir string) string {
	raw, err := os.ReadFile(filepath.Join(serviceDir, cliapp.ExternalHelperDaemonLogFile))
	if err != nil {
		return ""
	}
	return string(raw)
}

func waitUntilCond(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func assertNoLeftoverNativeAckDirs(t *testing.T, serviceDir string) {
	t.Helper()
	entries, err := os.ReadDir(serviceDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", serviceDir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".native-ack-") {
			t.Fatalf("leftover native ack rendezvous directory not cleaned up: %s", entry.Name())
		}
	}
}

func assertNoSecretMarkers(t *testing.T, label, text string) {
	t.Helper()
	lower := strings.ToLower(text)
	for _, marker := range []string{"mc_enr_", "mc_wk_", "mc_ng_", "mc_nta_", "mc_ntc_", "mc_ntl_"} {
		if strings.Contains(lower, marker) {
			t.Fatalf("%s leaked secret marker %q", label, marker)
		}
	}
}
