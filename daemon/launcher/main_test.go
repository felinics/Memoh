package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

func TestLauncherCommandBoundary(t *testing.T) {
	for _, args := range [][]string{
		{"version"},
		{"setup", "--server", "https://api.example.com", "--name", "Work laptop"},
		{"unpair", "--server", "https://api.example.com", "--workspace", "wks_demo"},
		{"daemon", "run"},
		{"daemon", "start"},
		{"daemon", "stop"},
		{"daemon", "restart"},
		{"daemon", "register"},
		{"daemon", "unregister"},
		{"daemon", "status"},
		{"config", "login"},
		{"profile", "list"},
		{"environment", "list"},
		{"script", "spawn"},
	} {
		cmd, ok := parse(args, false)
		if !ok || !slices.Equal(cmd.args, args) || cmd.localOnly {
			t.Errorf("unexpected launch for %q: %+v", args, cmd)
		}
		if _, ok := parse(args, true); ok {
			t.Errorf("tool shell accepted %q", args)
		}
	}
	if cmd, ok := parse([]string{"update"}, false); !ok || !cmd.manage || !slices.Equal(cmd.args, []string{"launcher", "update"}) {
		t.Fatalf("update did not route to launcher update: %+v", cmd)
	}
	if cmd, ok := parse([]string{"launcher", "update", "--backend-url", "https://example.invalid"}, false); !ok || !cmd.manage || cmd.backend != "https://example.invalid" {
		t.Fatalf("launcher update --backend-url failed: %+v", cmd)
	}
	if cmd, ok := parse([]string{"launcher", "status"}, false); !ok || !cmd.manage {
		t.Fatalf("launcher status failed: %+v", cmd)
	}
	if cmd, ok := parse([]string{"launcher", "clean"}, false); !ok || !cmd.manage {
		t.Fatalf("launcher clean failed: %+v", cmd)
	}
	for _, args := range [][]string{
		{"tool", "list", "--", "update"},
		{"tool", "help", "ask"},
		{"ask", "create", "--json", "{}"},
		{"ask", "--help"},
		{"session", "list"},
		{"session", "spawn", "--message", "a b"},
		{"agent", "status", "--agent", "example"},
		{"provider", "models", "list"},
		{"schedule", "list"},
		{"mcp", "list"},
		{"acp", "client", "list"},
		{"event", "await", "--timeout", "10"},
		{"--help"},
		{"-h"},
	} {
		cmd, ok := parse(args, true)
		if !ok || !cmd.localOnly || !slices.Equal(cmd.args, args) {
			t.Fatalf("unexpected managed dispatch for %q: %+v", args, cmd)
		}
		cmd, ok = parse(args, false)
		if !ok || !slices.Equal(cmd.args, args) {
			t.Fatalf("unified launcher should pass user command %q through to memoh-core: %+v", args, cmd)
		}
	}
	if _, ok := parse([]string{"--version"}, true); ok {
		t.Fatal("managed entry exposed daemon version")
	}
	for _, args := range [][]string{
		{"__launch"},
		{"setup", "--name=mc_enr_private"},
		{"unpair", "--workspace", "mc_wk_private"},
		{"daemon", "connect"},
		{"daemon", "enroll"},
		{"daemon", "update"},
		{"daemon", "__internal"},
		{"update", "--source"},
		{"launcher"},
		{"launcher", "unknown"},
		{"launcher", "status", "extra"},
		{"launcher", "update", "--backend-url"},
	} {
		for _, restricted := range []bool{false, true} {
			if _, ok := parse(args, restricted); ok {
				t.Errorf("accepted unsupported invocation %q (restricted=%t)", args, restricted)
			}
		}
	}
	for _, args := range [][]string{
		nil,
		{"managed"},
		{"daemon"},
		{"--server", "example"},
		{"--help", "daemon"},
		{"-h", "update"},
		{"--server=https://example.invalid", "tool", "list"},
		{"--server", "https://example.invalid", "--", "session", "spawn", "--message", "a b"},
		{"--profile=default", "--tenant", "example", "tool", "list", "--json"},
		{"--config", "my file", "--team=example", "provider", "test"},
		{"--", "agent", "read"},
		{"help", "session"},
		{"auth", "login"},
		{"profile", "list"},
	} {
		if _, ok := parse(args, true); ok {
			t.Errorf("tool shell accepted non-managed invocation %q", args)
		}
	}
}

func TestMinimumReleaseOnlyRestartsDaemon(t *testing.T) {
	args := []string{"--minimum-release", "18446744073709551615", "daemon", "run", "--workdir", "a b"}
	cmd, ok := parse(args, false)
	if !ok || cmd.minimum != ^uint64(0) || !slices.Equal(cmd.args, args[2:]) || cmd.localOnly {
		t.Fatalf("restart did not preserve daemon arguments: %+v", cmd)
	}
	if _, ok := parse(args, true); ok {
		t.Fatal("tool shell accepted a restart")
	}
	for _, n := range []string{"", "-1", "0", "01", "+1", "1.0", "18446744073709551616"} {
		args[1] = n
		if _, ok := parse(args, false); ok {
			t.Errorf("accepted minimum %q", n)
		}
	}
	for _, tail := range [][]string{nil, {"tool", "run"}, {"agent", "read"}, {"ask", "list"}, {"--version"}, {"daemon", "connect"}, {"daemon", "register"}, {"update"}} {
		if _, ok := parse(append([]string{"--minimum-release", "1"}, tail...), false); ok {
			t.Errorf("minimum redirected to %q", tail)
		}
	}
}

func TestLocalOnlyLaunchHonorsCancellation(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "client")
	if err := os.MkdirAll(filepath.Join(root, "versions"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := invocation{localOnly: true}
	if core, err := cmd.openCore(ctx, root); core != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled local launch: %v, %v", core, err)
	}
}

func TestLauncherRequiresPrivateInstallation(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "client install")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(bin, launcherName)
	if err := os.WriteFile(launcher, nil, 0o700); err != nil { //nolint:gosec // G306: the private launcher fixture must be executable by its owner.
		t.Fatal(err)
	}
	for _, argv0 := range []string{launcher, launcherName} {
		gotRoot, gotLauncher, ok := installation(launcher, argv0)
		if !ok || gotRoot != root || gotLauncher != launcher {
			t.Fatalf("incorrect stable path for %q: %q, %q", argv0, gotRoot, gotLauncher)
		}
	}
	const otherName = "other-launcher" + suffix
	for _, argv0 := range []string{"", otherName, filepath.Join(root, launcherName), filepath.Join(bin, otherName)} {
		if _, _, ok := installation(launcher, argv0); ok {
			t.Errorf("trusted mismatched argv[0] %q", argv0)
		}
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(bin, otherName)
		if err := os.Symlink(launcher, alias); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := installation(alias, alias); ok {
			t.Fatal("accepted a symlink as the stable launcher")
		}
		for _, tc := range []struct {
			path string
			mode os.FileMode
		}{
			{root, 0o755},
			{bin, 0o720},
			{launcher, 0o720},
			{home, 0o720},
		} {
			if err := os.Chmod(tc.path, tc.mode); err != nil {
				t.Fatal(err)
			}
			if _, _, ok := installation(launcher, launcher); ok {
				t.Fatalf("accepted %q with mode %#o", tc.path, tc.mode)
			}
			if err := os.Chmod(tc.path, 0o700); err != nil { //nolint:gosec // G302: restore owner-only traversal or execution before the next case.
				t.Fatal(err)
			}
		}
	}
}

// Re-execute the test binary in both roles without a real daemon or service.
func TestLauncherHandoff(t *testing.T) {
	const runTest = "-test.run=^TestLauncherHandoff$"
	exe, err := release.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if len(os.Args) == 5 && os.Args[1] == runTest && os.Args[2] == "--" {
		switch os.Args[3] {
		case "launcher":
			f, openErr := os.Open(exe)
			if openErr != nil {
				t.Fatal(openErr)
			}
			code := start(t.Context(), f, []string{os.Args[4], runTest, "--", "core", `a "quoted" argument`})
			_ = f.Close()
			os.Exit(code)
		case "core":
			if !filepath.IsAbs(exe) || strings.HasPrefix(exe, "/.vol/") || strings.HasPrefix(exe, "/proc/self/fd/") {
				t.Fatal("could not recover the installed executable path")
			}
			_, _ = fmt.Fprintln(os.Stderr, os.Args[0], os.Args[4])
			if _, copyErr := io.Copy(os.Stdout, os.Stdin); copyErr != nil {
				t.Fatal(copyErr)
			}
			os.Exit(77)
		}
	}
	launcher := filepath.Join(t.TempDir(), "private bin", launcherName)
	cmd := exec.CommandContext(t.Context(), exe, runTest, "--", "launcher", launcher) //nolint:gosec // G204: only re-execute this test binary.
	cmd.Stdin = strings.NewReader("pipe input")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 77 ||
		string(output) != "pipe input" || stderr.String() != launcher+" a \"quoted\" argument\n" {
		t.Fatalf("unexpected handoff: %v, stdout %q, stderr %q", err, output, stderr.String())
	}
}
