//go:build linux || darwin

package cliapp

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/service"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func init() { //nolint:gochecknoinits // Intercept exec'd daemon run before the test flag parser runs.
	if len(os.Args) >= 3 && filepath.Base(os.Args[0]) == "memoh-client" && os.Args[1] == "daemon" && os.Args[2] == "run" {
		os.Args = append([]string{os.Args[0], "-test.run=^TestConnectHandoffUsesCanonicalDaemonRunArgsAndPipe$", "--"}, os.Args[1:]...)
	}
}

func TestConnectHandoffUsesCanonicalDaemonRunArgsAndPipe(t *testing.T) {
	if len(os.Args) >= 4 && os.Args[1] == "-test.run=^TestConnectHandoffUsesCanonicalDaemonRunArgsAndPipe$" && os.Args[2] == "--" {
		if os.Args[3] == "parent" {
			runConnectHandoffParent(os.Args[4], os.Args[5])
		}
		if os.Args[3] == "daemon" && len(os.Args) >= 5 && os.Args[4] == "run" {
			verifyConnectHandoffChild(os.Args[3:])
		}
	}

	root, err := filepath.EvalSymlinks(privateStateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	release.Build = "7"
	launcher, core := fixtureClient(t, root)
	project := filepath.Join(root, "project")
	stateDir := filepath.Join(root, "state")
	if mkErr := os.MkdirAll(project, 0o700); mkErr != nil {
		t.Fatal(mkErr)
	}
	if mkErr := os.MkdirAll(stateDir, 0o700); mkErr != nil {
		t.Fatal(mkErr)
	}
	token := machineCredential(t)
	cmd := exec.CommandContext(t.Context(), core, "-test.run=^TestConnectHandoffUsesCanonicalDaemonRunArgsAndPipe$", "--", "parent", root, token) //nolint:gosec // G204: private copy of this test binary.
	cmd.Args[0] = launcher
	cmd.WaitDelay = time.Second
	cmd.Env = []string{
		"HOME=" + root,
		"XDG_CONFIG_HOME=" + root,
		"MEMOHD_PROFILE=stale",
		"MEMOHD_SERVER=https://evil.invalid",
		"MEMOHD_TOKEN=" + token,
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("handoff exec failed: %v\nout=%q", err, string(out))
	}
	if strings.Contains(string(out), token) {
		t.Fatal("credential leaked to output")
	}
}

func runConnectHandoffParent(root, token string) {
	release.Build = "7"
	launcher := filepath.Join(root, "bin", "memoh-client")
	project := filepath.Join(root, "project")
	stateDir := filepath.Join(root, "state")
	pinned := service.PinLauncher(launcher)
	if pinned == nil {
		os.Exit(91)
	}
	canonicalArgs := []string{"--server", "https://example.invalid", "--workspace", testWorkspace, "--state-dir", stateDir, "--workdir", project}
	code := handoffPairedDaemon(launcher, pinned, canonicalArgs, config{
		server:      "https://example.invalid",
		workspaceID: testWorkspace,
		stateDir:    stateDir,
		workdir:     project,
		token:       token,
	}, os.Stderr)
	pinned.Close()
	os.Exit(code)
}

func verifyConnectHandoffChild(argv []string) {
	// Verify canonical daemon run argv, stripped MEMOHD_* env, and pipe fd 0.
	if slices.Contains(argv, "connect") || slices.Contains(argv, "--team") || slices.Contains(argv, "--file-root") {
		os.Exit(92)
	}
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(k), "MEMOHD_") {
			os.Exit(94)
		}
	}
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		os.Exit(95)
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(96)
	}
	if pfx, ok := crypto.VerifyStructuredTokenCRC32(string(raw)); !ok || !strings.HasPrefix(pfx, "mc_wk_") {
		os.Exit(97)
	}
	os.Exit(0)
}

func TestConnectSymlinkedConfigDirRefusesBeforePairing(t *testing.T) {
	svc := &fakePairingServer{}
	srv := newTLSPairingServer(t, svc)
	deps, _, project, _ := newTestConnectFixture(t, srv)
	realNested := filepath.Join(project, "real-cfg")
	if err := os.MkdirAll(filepath.Join(realNested, appName), 0o700); err != nil {
		t.Fatal(err)
	}
	linkCfg := filepath.Join(filepath.Dir(project), "link-cfg")
	if err := os.Symlink(realNested, linkCfg); err != nil {
		t.Fatal(err)
	}
	deps.configDir = func() (string, error) { return linkCfg, nil }
	code := runConnectWithDeps([]string{"--server", srv.URL, "--team", testTeamID}, strings.NewReader("\nyes\n"), io.Discard, io.Discard, deps)
	if code != clikit.ExitConfig || svc.startCalls != 0 {
		t.Fatalf("code=%d startCalls=%d, want ExitConfig with 0 StartPairing calls", code, svc.startCalls)
	}
	entries, err := os.ReadDir(filepath.Join(realNested, appName))
	if err != nil || len(entries) != 0 {
		t.Fatalf("empty state subdir was not removed: entries=%v err=%v", entries, err)
	}
}
