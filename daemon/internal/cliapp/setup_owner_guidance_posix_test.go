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
	// Isolate completely from host home, config, credentials, proxies, and CI flags.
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

	// Real synthetic stack with auto-approval DISABLED; browser must inspect & approve explicitly.
	stack := cliapp.NewExternalSyntheticStack(t)
	enrollCode := stack.IssueEnrollCode(stack.TeamA())
	browserTok := stack.IssueBrowserToken(stack.UserID())
	browserCli, withBrowserAuth := stack.NewBrowserClient(browserTok)

	// Serve unmodified test binary and real pack.mjs-generated install.sh over loopback HTTP.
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
	defer releaseSrv.Close()

	releaseBaseURL := releaseSrv.URL + "/cli"
	installerBytes = renderRealPosixInstallerFromPack(t, releaseVersion, releaseBaseURL, platformKey, binSHA)
	instSum := sha256.Sum256(installerBytes)
	instSHA := hex.EncodeToString(instSum[:])

	// Construct canonical POSIX command via Go connectcommand.FormatPOSIX and wrap with the
	// exact web buildPrivateSetupCommand one-liner shape (shell builtin printf -> sh install.sh).
	canonicalCmd, err := connectcommand.FormatPOSIX(clientdist.InstallTarget{
		BaseURL:          releaseBaseURL,
		Version:          releaseVersion,
		POSIXScriptSHA:   instSHA,
		WindowsScriptSHA: strings.Repeat("b", 64),
	}, stack.URL(), projectDir, false)
	if err != nil {
		t.Fatalf("connectcommand.FormatPOSIX: %v", err)
	}
	oneLiner := buildByteIsomorphicWebPrivateSetupCommand(t, canonicalCmd, enrollCode)

	// Spawn a real interactive shell bound to a controlling PTY (Setsid + Setctty) in a
	// simulated SSH environment without DISPLAY; feed the one-liner over a private command pipe
	// so neither argv nor PTY echo ever exposes the enrollment token.
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	defer func() {
		_ = tty.Close()
		_ = ptmx.Close()
	}()

	cmdPipeR, cmdPipeW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer func() {
		_ = cmdPipeR.Close()
		_ = cmdPipeW.Close()
	}()

	childEnv := buildIsolatedSSHEnv(baseTmp, tmpSubDir)
	shPath := pickPosixShell(t)
	cmd := exec.CommandContext(t.Context(), shPath) //nolint:gosec // G204: invokes verified local POSIX shell in isolated PTY test.
	cmd.Env = childEnv
	cmd.Dir = projectDir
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

	waitForOutput := func(desc string, pred func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			if pred(ptyOut.String()) {
				return
			}
			select {
			case runErr := <-waitDone:
				<-readDone
				t.Fatalf("shell exited early while waiting for %s (err=%v):\n%s\ndaemon log:\n%s",
					desc, runErr, ptyOut.String(), readHelperDaemonLog(serviceDir))
			default:
			}
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				t.Fatalf("timed out waiting for %s:\n%s\ndaemon log:\n%s",
					desc, ptyOut.String(), readHelperDaemonLog(serviceDir))
			}
			time.Sleep(30 * time.Millisecond)
		}
	}

	// 1. Wait for machine setup card Online + controlling-PTY [y/N] confirmation prompt.
	waitForOutput("machine online and [y/N] confirmation prompt", func(out string) bool {
		return strings.Contains(out, "● Online") && strings.Contains(out, "[y/N]:")
	})
	if stack.RedeemCalls() != 1 {
		t.Fatalf("RedeemConnectToken calls before confirmation = %d, want 1", stack.RedeemCalls())
	}
	if stack.BindCalls() != 0 {
		t.Fatalf("bindCalls before confirmation = %d, want 0", stack.BindCalls())
	}

	// 2. Confirm on the controlling PTY even though setup's stdin came from the printf pipe.
	if _, writeErr := ptmx.WriteString("y\n"); writeErr != nil {
		t.Fatalf("write y to PTY master: %v", writeErr)
	}

	// 3. Wait for verification URL with mode=native & user_code, verify bindCalls == 0 before approval.
	var userCode string
	waitForOutput("browser verification URL with mode=native and user_code", func(out string) bool {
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
	if stack.BindCalls() != 0 {
		t.Fatalf("bindCalls before browser approval = %d, want 0", stack.BindCalls())
	}

	// Read the saved workspace ID from registration.json to assert exact ClientName binding.
	regWorkspace, regConnector, ok, err := cliapp.ExternalReadSavedRegistration(serviceDir)
	if err != nil || !ok || regWorkspace == "" {
		t.Fatalf("ExternalReadSavedRegistration = (%q, %q, %t, %v)", regWorkspace, regConnector, ok, err)
	}
	wsID, err := wspub.ParseWorkspaceID(regWorkspace)
	if err != nil {
		t.Fatalf("ParseWorkspaceID(%q): %v", regWorkspace, err)
	}
	wantTenantID := iampub.FormatTenantID(stack.TeamA())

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
	select {
	case runErr := <-waitDone:
		if runErr != nil {
			_ = ptmx.Close()
			<-readDone
			t.Fatalf("web one-liner shell failed: %v\npty output:\n%s\ndaemon log:\n%s",
				runErr, ptyOut.String(), readHelperDaemonLog(serviceDir))
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("timed out waiting for setup completion:\n%s\ndaemon log:\n%s",
			ptyOut.String(), readHelperDaemonLog(serviceDir))
	}
	_ = ptmx.Close()
	<-readDone

	finalOut := ptyOut.String()
	if !strings.Contains(finalOut, "Machine: Online · Personal session: Signed in · Workspace: Bound") {
		t.Fatalf("missing final layered success line:\n%s", finalOut)
	}
	if !strings.Contains(finalOut, "You can now run 'memoh --help' in any terminal. Signing out of this device will disconnect this workspace.") {
		t.Fatalf("missing final guidance line:\n%s", finalOut)
	}
	if stack.RedeemCalls() != 1 || stack.GetCredCalls() != 1 || stack.BindCalls() != 1 {
		t.Fatalf("unexpected RPC counts: redeem=%d getCred=%d bind=%d",
			stack.RedeemCalls(), stack.GetCredCalls(), stack.BindCalls())
	}
	if !stack.IsStaticRevoked(wsID) {
		t.Fatal("expected static machine credential to be revoked on server after binding")
	}
	waitUntilCond(t, "single active native Link stream", func() bool {
		return stack.NativeLinkConnects() >= 1 && stack.ActiveLinkStreams() == 1
	})
	// Local static vault entry must be deleted after native bind.
	target, err := vault.NewTarget(regConnector, regWorkspace)
	if err != nil {
		t.Fatalf("vault.NewTarget: %v", err)
	}
	if _, loadErr := target.Load(t.Context()); !errors.Is(loadErr, vault.ErrNotFound) {
		t.Fatalf("expected static vault credential deleted after bind, got err=%v", loadErr)
	}
	assertNoLeftoverNativeAckDirs(t, serviceDir)
	assertNoSecretMarkers(t, "PTY output", finalOut)
	assertNoSecretMarkers(t, "daemon log", readHelperDaemonLog(serviceDir))

	// 6. Fresh independent processes invoke installed memoh with zero PAT / zero second login.
	installedBin := filepath.Join(baseTmp, ".local", "bin", "memoh")
	runInstalled := func(args ...string) string {
		t.Helper()
		c := exec.CommandContext(t.Context(), installedBin, args...) //nolint:gosec // G204: invokes verified installed test binary in t.TempDir().
		c.Env = childEnv
		c.Dir = projectDir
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
	if stack.ListConvCalls() < 1 || !strings.Contains(sessOut, stack.SampleConvID().String()) {
		t.Fatalf("fresh memoh session list failed (calls=%d):\n%s", stack.ListConvCalls(), sessOut)
	}
	askOut := runInstalled("ask", "list", "--session", stack.SampleConvID().String(), "--json")
	if stack.GetConvCalls() < 1 || !strings.Contains(askOut, "7") {
		t.Fatalf("fresh memoh ask list failed (calls=%d):\n%s", stack.GetConvCalls(), askOut)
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
		return stack.ActiveLinkStreams() == 0
	})

	stopHelperDaemonIfRunning(serviceDir)
	idBeforeRestart := stack.LinkIdentifyCalls()
	connBeforeRestart := stack.LinkConnectCalls()

	// Restart fresh daemon process on the same serviceDir and verify signed_out + zero Link dials.
	restartCmd := exec.CommandContext(t.Context(), installedBin, cliapp.ExternalHelperServeCmd) //nolint:gosec // G204: invokes verified installed test binary in t.TempDir().
	restartCmd.Env = childEnv
	restartCmd.Dir = projectDir
	restartCmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if startErr := restartCmd.Start(); startErr != nil {
		t.Fatalf("start restarted helper daemon: %v", startErr)
	}
	t.Cleanup(func() {
		_ = restartCmd.Process.Signal(syscall.SIGTERM)
		_ = restartCmd.Wait()
	})
	ipcCli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
	waitUntilCond(t, "restarted daemon owner IPC ready", func() bool {
		st, stErr := ipcCli.Status(t.Context(), owneripc.StatusRequest{})
		return stErr == nil && st.Mode == owneripc.ModeSignedOut
	})
	time.Sleep(250 * time.Millisecond)
	if stack.LinkIdentifyCalls() != idBeforeRestart || stack.LinkConnectCalls() != connBeforeRestart {
		t.Fatalf("restarted signed-out daemon dialed Link WSS: identify %d->%d connect %d->%d",
			idBeforeRestart, stack.LinkIdentifyCalls(),
			connBeforeRestart, stack.LinkConnectCalls())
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

func TestControllingPTYNegativePathsAndNonInteractiveTerminal(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("MEMOH_NO_INPUT", "")

	runPTYScenario := func(t *testing.T, withCTTY bool, ptyInput []byte, wantExit int, wantSubstr string) {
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
			deadline := time.Now().Add(15 * time.Second)
			for !strings.Contains(outBuf.String(), "[y/N]:") {
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatalf("timed out waiting for [y/N]: prompt:\n%s", outBuf.String())
				}
				time.Sleep(25 * time.Millisecond)
			}
			if len(ptyInput) > 0 {
				if _, wErr := ptmx.Write(ptyInput); wErr != nil {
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
		runPTYScenario(t, true, []byte("n\n"), clikit.ExitOK, "Machine: Online · Personal session: Not signed in (declined)")
	})
	t.Run("eof_ctrl_d", func(t *testing.T) {
		runPTYScenario(t, true, []byte{0x04}, clikit.ExitOK, "Machine: Online · Personal session: Not signed in (declined)")
	})
	t.Run("ctrl_c_interrupt_130", func(t *testing.T) {
		runPTYScenario(t, true, []byte{0x03}, cliapp.ExternalExitInterrupted, "Machine: Online · Personal session: Not signed in (canceled)")
	})
	t.Run("no_controlling_terminal", func(t *testing.T) {
		runPTYScenario(t, false, nil, clikit.ExitOK, "Machine: Online · Personal session: Not signed in (no interactive terminal)")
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
