//go:build linux || darwin

package cliapp_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	"github.com/felinics/memoh/v2/daemon/internal/cliapp"
)

type lockedOutputBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

type webOneLinerHarness struct {
	projectDir     string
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

func TestPTYSetupRequiresActiveSessionBeforeUsingLegacyCode(t *testing.T) {
	h := newWebOneLinerHarness(t)
	run := h.startOneLinerPTY(t, h.formatOneLiner(t, h.stack.IssueEnrollCode(h.stack.TeamA())))
	out, err := run.waitExit(t, h.serviceDir)
	assertNoSecretMarkers(t, "setup", out)
	if err == nil || !strings.Contains(out, "Settings > Workspaces") || strings.Contains(out, "config login") || strings.Contains(out, "/device") ||
		strings.Contains(out, "Machine: Online") || strings.Contains(out, "Standby") {
		t.Fatalf("expected a sign-in prerequisite, got %v: %s", err, out)
	}
	if h.stack.RedeemCalls() != 0 || h.stack.BindCalls() != 0 || h.stack.NativeLinkConnects() != 0 {
		t.Fatal("signed-out setup must not redeem, bind, or connect")
	}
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
		projectDir:     projectDir,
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
	return pipeLegacySetupCode(t, canonicalCmd, enrollCode)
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

func pipeLegacySetupCode(t *testing.T, canonicalCmd, token string) string {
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

func assertNoSecretMarkers(t *testing.T, label, text string) {
	t.Helper()
	lower := strings.ToLower(text)
	for _, marker := range []string{"mc_penr_", "mc_enr_", "mc_wk_", "mc_ng_", "mc_nta_", "mc_ntc_", "mc_ntl_"} {
		if strings.Contains(lower, marker) {
			t.Fatalf("%s leaked secret marker %q", label, marker)
		}
	}
}
