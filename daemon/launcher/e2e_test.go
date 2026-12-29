package main_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const releasePkg = "github.com/felinics/memoh/v2/daemon/internal/release"

type localClient struct {
	home, launcher, original, core string
	key                            ed25519.PrivateKey
}

func newLocalClient(t *testing.T, key ed25519.PrivateKey) localClient {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	root := filepath.Join(home, "client install")
	launcher := filepath.Join(root, "bin", "memoh-client"+suffix)
	core := filepath.Join(root, "versions", "42", "memoh-client-core"+suffix)
	original := filepath.Join(home, "memoh"+suffix)
	writeExecutable(t, original, []byte("original CLI"))
	return localClient{home: home, launcher: launcher, original: original, core: core, key: key}
}

func writeExecutable(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o700); err != nil { //nolint:gosec // G306: private test binaries must be executable by their owner.
		t.Fatal(err)
	}
}

func buildLocalClient(t *testing.T, overlay string) localClient {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := newLocalClient(t, key)
	// No release URL: an unsatisfied minimum cannot fetch or run a fallback.
	buildClient(t, client.launcher, ".", "-X "+releasePkg+".Build=41 -X "+releasePkg+".ManifestURL= -X "+releasePkg+".PublicKey="+base64.StdEncoding.EncodeToString(pub), overlay)
	buildClient(t, client.core, "../memohd", "-X "+releasePkg+".Build=42", overlay)
	writeManifest(t, client.core, 42, key, readFixture(t, client.core))
	return client
}

func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeManifest(t *testing.T, core string, number uint64, signer ed25519.PrivateKey, binary []byte) {
	t.Helper()
	payload := []byte(fmt.Sprintf(`{"release":%d,"os":%q,"arch":%q,"size":%d,"sha256":"%x"}`,
		number, runtime.GOOS, runtime.GOARCH, len(binary), sha256.Sum256(binary)))
	signature := ed25519.Sign(signer, payload)
	envelope := fmt.Sprintf(`{"payload":%q,"signature":%q}`, base64.StdEncoding.EncodeToString(payload), base64.StdEncoding.EncodeToString(signature))
	if err := os.WriteFile(filepath.Join(filepath.Dir(core), "manifest.json"), []byte(envelope), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLauncherRunsSignedCoreOffline(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the launcher and client core")
	}
	client := buildLocalClient(t, "")
	client.checkVersion(t, 42)
	checkExit(t, client.command(t, "--version"), 0, "memoh-client-core 42\n", "")
	checkExit(t, client.command(t, "--profile=example", "--team", "example", "--version"), 2, "", "Usage:")
	checkExit(t, client.command(t, "ask", "list"), 69, "", "unavailable")
	checkExit(t, client.command(t, "tool", "list", "--json"), 69, "", "unavailable")
	for _, args := range [][]string{
		{"--tenant=example", "--", "session", "list"},
		{"--server", "https://example.invalid", "agent", "read"},
		{"session", "list"},
		{"agent", "read"},
		{"provider", "list"},
		{"schedule", "list"},
		{"auth", "login"},
	} {
		cmd := client.command(t, args...)
		cmd.Env = append(cmd.Env, "MEMOH_TOKEN=test-only", "MEMOH_CONFIG=not-a-profile")
		checkExit(t, cmd, 2, "", "Usage: memoh-client")
	}
	help := client.command(t, "--help")
	help.Env = append(help.Env, "MEMOH_NO_PROFILE=1")
	if out, err := help.Output(); err != nil || string(out) != "Usage: memoh-client version | update | launcher status|update|clean | daemon run|connect|enroll|register|unregister|status\n" {
		t.Fatalf("signed client help: %v %q", err, out)
	}
	for _, args := range [][]string{
		{"agent", "session", "list"},
		{"agent", "provider", "list"},
		{"agent", "tool", "list"},
		{"session", "submit"},
	} {
		checkExit(t, client.command(t, args...), 2, "", "Usage:")
	}
	checkExit(t, client.command(t, "tool", "ask", "list"), 64, "", "Usage: memoh tool <command>")
	tool := client
	tool.launcher = filepath.Join(filepath.Dir(client.launcher), filepath.Base(client.original))
	writeExecutable(t, tool.launcher, readFixture(t, client.launcher))
	t.Run("tool shell", func(t *testing.T) {
		for _, args := range [][]string{{"daemon", "run", "--help"}, {"daemon", "register"}, {"launcher", "clean"}, {"--minimum-release", "43", "daemon", "run"}} {
			cmd := client.command(t, args...)
			cmd.Env = append(cmd.Env, "MEMOH_NO_PROFILE=1")
			checkExit(t, cmd, 1, "", "managed session")
		}
		for _, socket := range []string{"", "test-socket"} {
			cmd := client.command(t, "--version")
			cmd.Env = append(cmd.Env, "MEMOHD_TOOL_SOCKET="+socket)
			checkExit(t, cmd, 2, "", "Usage:")
		}
		for _, args := range [][]string{
			{"session", "list"},
			{"agent", "status", "--agent", "00000000-0000-4000-8000-000000000001"},
			{"provider", "list"},
			{"schedule", "list"},
		} {
			checkExit(t, tool.command(t, args...), 69, "", "unavailable")
			cmd := client.command(t, args...)
			cmd.Env = append(cmd.Env, "MEMOHD_TOOL_SOCKET=", "MEMOH_TOKEN=test-only", "MEMOH_SERVER=https://example.invalid")
			checkExit(t, cmd, 69, "", "unavailable")
		}
		checkExit(t, tool.command(t, "--profile", "default", "tool", "list"), 2, "", "Usage:")
		checkExit(t, tool.command(t, "--server=https://example.invalid", "session", "list"), 2, "", "Usage:")
		checkExit(t, tool.command(t, "auth", "login"), 2, "", "Usage:")
		checkExit(t, tool.command(t, "update"), 1, "", "update failed")
		for _, args := range [][]string{{"update"}, {"launcher", "clean"}, {"launcher", "update"}, {"launcher", "status"}, {"--version"}} {
			cmd := tool.command(t, args...)
			cmd.Env = append(cmd.Env, "MEMOH_NO_PROFILE=1")
			checkExit(t, cmd, 2, "", "Usage:")
		}
		checkExit(t, tool.command(t, "ask", "--help"), 69, "", "unavailable")
		checkExit(t, tool.command(t, "--help"), 0, "Usage: memoh tool|ask|agent|session|provider|schedule <command>\n       memoh version | update | launcher status|update|clean\n", "")
		checkExit(t, tool.command(t, "tool", "ask", "list"), 64, "", "Usage: memoh tool <command>")
		checkExit(t, tool.command(t, "tool", "help"), 69, "", "unavailable")
		cmd := client.command(t, "tool", "list")
		cmd.Env = append(cmd.Env, "MEMOHD_TOOL_SOCKET=")
		checkExit(t, cmd, 69, "", "unavailable")
		cmd = client.command(t, "daemon", "run", "--help")
		cmd.Env = append(cmd.Env, "MEMOHD_TOOL_SOCKET=")
		checkExit(t, cmd, 2, "", "Usage:")
	})
	t.Run("untrusted invocation", func(t *testing.T) {
		cmd := client.command(t, "daemon", "run", "--help")
		cmd.Args[0] = filepath.Join(client.home, filepath.Base(client.launcher))
		checkExit(t, cmd, 1, "", "installation")
	})
	t.Run("daemon pipe and minimum", client.checkStartup)
	client.checkVersion(t, 42)
	// Keep the executable runnable so an OS loader failure cannot mask a missing check.
	_, untrusted, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	binary := readFixture(t, client.core)
	writeManifest(t, client.core, 42, untrusted, binary)
	checkExit(t, client.command(t, "version"), 1, "", "update")
	checkExit(t, client.command(t, "--version"), 1, "", "update")
	checkExit(t, client.command(t, "provider", "models", "list"), 2, "", "Usage:")
	checkExit(t, tool.command(t, "provider", "models", "list"), 1, "", "update")
	checkExit(t, tool.command(t, "tool", "help"), 1, "", "update")
	checkExit(t, tool.command(t, "ask", "list"), 1, "", "update")
	checkExit(t, tool.command(t, "--version"), 1, "", "update")
	// The socket admits only tools, before the common signature check.
	cmd := client.command(t, "--server", "https://example.invalid", "agent", "status")
	cmd.Env = append(cmd.Env, "MEMOHD_TOOL_SOCKET=")
	checkExit(t, cmd, 2, "", "Usage:")
	cmd = client.command(t, "agent", "status")
	cmd.Env = append(cmd.Env, "MEMOHD_TOOL_SOCKET=")
	checkExit(t, cmd, 1, "", "update")
	cmd = client.command(t, "tool", "list")
	cmd.Env = append(cmd.Env, "MEMOHD_TOOL_SOCKET=")
	checkExit(t, cmd, 1, "", "update")
	binary[0] ^= 1
	writeManifest(t, client.core, 42, client.key, binary)
	checkExit(t, client.command(t, "version"), 1, "", "update")
	checkExit(t, client.command(t, "--version"), 1, "", "update")
	if data, err := os.ReadFile(client.original); err != nil || string(data) != "original CLI" {
		t.Fatal("the original CLI on PATH was removed or replaced")
	}
}

func buildClient(t *testing.T, output, target, flags, overlay string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(output), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-mod=readonly", "-ldflags", flags, "-o", output) //nolint:gosec // G204: fixed local packages and test-owned output paths.
	if overlay != "" {
		cmd.Args = append(cmd.Args, "-overlay", overlay)
	}
	cmd.Args = append(cmd.Args, target)
	cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOPROXY=off", "GOENV=off", "GOFLAGS=-p=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", target, err, out)
	}
}

func (c localClient) command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, c.launcher, args...) //nolint:gosec // G204: the launcher was built in this test's private directory.
	cmd.WaitDelay = time.Second
	// The daemon treats the working directory as its project by default.
	cmd.Dir = t.TempDir()
	cmd.Env = []string{
		"HOME=" + c.home, "PATH=" + c.home, "XDG_CONFIG_HOME=" + c.home, "TMPDIR=" + c.home,
		"USERPROFILE=" + c.home, "APPDATA=" + c.home, "LOCALAPPDATA=" + c.home, "TEMP=" + c.home, "TMP=" + c.home,
	}
	return cmd
}

func (c localClient) checkVersion(t *testing.T, number uint64) {
	t.Helper()
	checkExit(t, c.command(t, "version"), 0, fmt.Sprintf("memoh-client-core %d\n", number), "")
}

func (c localClient) checkStartup(t *testing.T) {
	t.Helper()
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !strings.HasSuffix(r.URL.Path, "/GetIdentity") || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("expected an identity probe authenticated by the pipe credential")
		}
		// Stop after the first authenticated request, before any Link is opened.
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	for _, tc := range []struct {
		name, minimum string
		exit          int
		probes        int32
		diagnostic    string
	}{
		{"ordinary", "", 77, 1, ""},
		{"satisfied", "42", 77, 1, ""},
		{"insufficient", "43", 1, 0, "update"},
		{"invalid", "0", 2, 0, "Usage:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"daemon", "run", "--server", server.URL, "--workspace", "wrk_test", "--state-dir", t.TempDir()}
			if tc.minimum != "" {
				args = append([]string{"--minimum-release", tc.minimum}, args...)
			}
			cmd := c.command(t, args...)
			cmd.Stdin = strings.NewReader(token + "\n")
			checkExit(t, cmd, tc.exit, "", tc.diagnostic)
			if got := calls.Swap(0); got != tc.probes {
				t.Fatalf("identity probes = %d, want %d", got, tc.probes)
			}
		})
	}
}

func checkExit(t *testing.T, cmd *exec.Cmd, code int, stdout, diagnostic string) {
	t.Helper()
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); !ok {
			t.Fatal(err)
		}
	}
	if bytes.Contains(out.Bytes(), []byte("mc_wk_")) || bytes.Contains(stderr.Bytes(), []byte("mc_wk_")) {
		t.Fatal("machine credential leaked to process output")
	}
	if got := cmd.ProcessState.ExitCode(); got != code || out.String() != stdout || !strings.Contains(stderr.String(), diagnostic) {
		t.Fatalf("exit = %d, want %d; stdout = %q, stderr = %q", got, code, out.String(), stderr.String())
	}
}
