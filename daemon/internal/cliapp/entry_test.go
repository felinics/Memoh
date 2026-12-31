package cliapp

import (
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
)

func TestClientCoreCommands(t *testing.T) {
	prevBuild := clientversion.Build
	clientversion.Build = "2.3.4"
	t.Cleanup(func() { clientversion.Build = prevBuild })
	var out, diag strings.Builder
	if code := Run([]string{"version"}, &out, &diag); code != 0 || out.String() != "memoh 2.3.4\n" || diag.Len() != 0 {
		t.Fatalf("version: exit=%d stdout=%q stderr=%q", code, out.String(), diag.String())
	}
	out.Reset()
	if code := Run([]string{"--version"}, &out, &diag); code != 0 || out.String() != "memoh 2.3.4\n" || diag.Len() != 0 {
		t.Fatalf("--version: exit=%d stdout=%q stderr=%q", code, out.String(), diag.String())
	}
	out.Reset()
	wantJSON := fmt.Sprintf("{\"name\":\"memoh\",\"version\":\"2.3.4\",\"client_release\":\"%d\"}\n", clientversion.Number())
	if code := Run([]string{"version", "--json"}, &out, &diag); code != 0 || out.String() != wantJSON || diag.Len() != 0 {
		t.Fatalf("version --json: exit=%d stdout=%q stderr=%q want=%q", code, out.String(), diag.String(), wantJSON)
	}
	diag.Reset()
	if code := Run([]string{"daemon", "run", "--help"}, io.Discard, &diag); code != 0 || !strings.Contains(diag.String(), startupHint) {
		t.Fatal("daemon run --help must describe startup options")
	}
	out.Reset()
	diag.Reset()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("MEMOH_TOKEN", "")
	if code := Run([]string{"--help"}, &out, &diag); code != 0 ||
		!strings.Contains(out.String(), "Remote Commands (unauthenticated):") ||
		!strings.Contains(out.String(), "Local Commands:") ||
		!strings.Contains(out.String(), "memoh daemon ") ||
		!strings.Contains(out.String(), "memoh setup ") ||
		!strings.Contains(out.String(), "memoh unpair ") ||
		!strings.Contains(out.String(), "memoh version") ||
		strings.Contains(out.String(), "memoh agent") ||
		strings.Contains(out.String(), "--no-files") {
		t.Fatalf("root --help should render unified CLI help: code=%d stdout=%q stderr=%q", code, out.String(), diag.String())
	}
	// Local launcher help subcommands remain available offline without backend access.
	for _, helpArgs := range [][]string{{"daemon", "--help"}, {"help", "setup"}, {"help", "unpair"}} {
		out.Reset()
		diag.Reset()
		if code := Run(helpArgs, &out, &diag); code != 0 || diag.Len() != 0 {
			t.Fatalf("%v exit=%d stdout=%q stderr=%q", helpArgs, code, out.String(), diag.String())
		}
		if strings.Contains(out.String(), "--no-files") {
			t.Fatalf("%v must not mention --no-files: %q", helpArgs, out.String())
		}
		if len(helpArgs) == 2 && helpArgs[1] == "setup" && !strings.Contains(out.String(), "--foreground") {
			t.Fatalf("help setup missing --foreground: %q", out.String())
		}
	}
	for _, action := range []string{"register", "unregister", "status"} {
		if code := Run([]string{"daemon", action}, io.Discard, io.Discard); code != clikit.ExitConfig {
			t.Fatalf("standalone core did not refuse service action %s", action)
		}
	}
	if code := Run([]string{"daemon", "connect"}, io.Discard, io.Discard); code != clikit.ExitUsage {
		t.Fatalf("removed daemon action returned %d, want ExitUsage", code)
	}
	diag.Reset()
	if code := Run([]string{"daemon", "run", "unknown"}, io.Discard, &diag); code != clikit.ExitUsage || !strings.Contains(diag.String(), "unexpected positional argument") {
		t.Fatalf("daemon run unknown returned exit %d: %q", code, diag.String())
	}
}

func TestManagedSessionNeverUsesUserCommands(t *testing.T) {
	t.Setenv("MEMOH_TOKEN", "test-only")
	t.Setenv("MEMOH_CONFIG", "not-a-profile")
	t.Setenv(toolipc.SocketEnv, "")
	for _, args := range [][]string{{"ask", "list"}, {"ask", "--help"}, {"ask", "-h"}, {"tool", "list"}} {
		var out, diag strings.Builder
		if code := Run(args, &out, &diag); code != clikit.ExitUnavailable || out.Len() != 0 || !strings.Contains(diag.String(), "unavailable") {
			t.Fatalf("ask without a socket %q: exit=%d stdout=%q stderr=%q", args, code, out.String(), diag.String())
		}
	}
}

func TestToolEntryCannotManageDaemon(t *testing.T) {
	original := os.Args[0]
	t.Cleanup(func() { os.Args[0] = original })
	t.Setenv(toolipc.SocketEnv, "")
	for _, name := range []string{"memoh", "memoh.exe", original} {
		os.Args[0] = name
		for _, args := range [][]string{
			{"agent"},
			{"--version"},
			{"agent", "session", "list"},
			{"agent", "provider", "list"},
			{"agent", "tool", "list"},
			{"session", "submit"},
			{"auth", "login"},
			{"config", "login"},
			{"profile", "list"},
			{"--server", "https://example.invalid", "provider", "list"},
			{"--tenant=example", "session", "list"},
			{"--config", "config", "schedule", "list"},
			{"--profile", "default", "tool", "list"},
			{"--", "session", "list"},
			{"tool", "ask", "create"},
			{"daemon", "connect"},
			{"setup", "--help"},
			{"unpair", "--help"},
			{"daemon", "register"},
			{"daemon", "unregister"},
			{"daemon", "status"},
			{"daemon", "run", "--help"},
			{"version"},
			{"update"},
			{"unknown"},
			{"quarantine"},
			{"__launch"},
			{"__detached-run"},
		} {
			var out, diag strings.Builder
			if code := Run(args, &out, &diag); code != clikit.ExitUsage || out.Len() != 0 || diag.String() != "Usage: memoh tool <command>\n" {
				t.Fatalf("tool entry interpreted %q: exit=%d stdout=%q stderr=%q", args, code, out.String(), diag.String())
			}
		}
		for _, args := range [][]string{
			{"tool", "help"},
			{"tool", "help", "ask"},
			{"tool", "list", "--json"},
			{"ask", "get", "1"},
			{"ask", "list"},
			{"ask", "--help"},
			{"agent", "read", "--agent", "00000000-0000-4000-8000-000000000001"},
			{"session", "list"},
			{"provider", "models", "list", "--provider", "llmp_01h2xcejqtf2nbrexx3vqjhp41"},
			{"schedule", "list"},
			{"mcp", "list"},
			{"--help"},
			{"-h"},
		} {
			if code := Run(args, io.Discard, io.Discard); code != clikit.ExitUnavailable {
				t.Fatalf("managed entry %q must use the command socket, got %d", args, code)
			}
		}
	}
}

func TestIncompleteTerminalEnvironmentCannotManageMachine(t *testing.T) {
	t.Setenv(toolipc.ExecutionIDEnv, "exec_only")
	for _, args := range [][]string{{"setup", "--help"}, {"unpair", "--help"}, {"daemon", "status"}, {"__self-update", "--transaction", "0123456789abcdef"}} {
		var out, diag strings.Builder
		if code := Run(args, &out, &diag); code != clikit.ExitUsage || out.Len() != 0 || !strings.Contains(diag.String(), "Usage: memoh tool") {
			t.Fatalf("terminal entry did not isolate %q", args)
		}
	}
}

func TestManagedGroupsWithoutSocketNeverUsePersonalCLI(t *testing.T) {
	t.Setenv(noProfileEnv, "1")
	t.Setenv("MEMOH_TOKEN", "personal-test-only")
	for _, args := range [][]string{{"mcp", "list"}, {"acp", "client", "list"}, {"event", "await", "--timeout", "10"}, {"session", "list"}, {"provider", "list"}} {
		var out, diag strings.Builder
		if code := Run(args, &out, &diag); code != clikit.ExitUnavailable || out.Len() != 0 || !strings.Contains(diag.String(), "unavailable") {
			t.Fatalf("expected tool-only dispatch for %q, exit %d: %q", args, code, diag.String())
		}
	}
}
