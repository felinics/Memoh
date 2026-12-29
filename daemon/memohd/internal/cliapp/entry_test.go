package cliapp

import (
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/release"
)

func TestClientCoreCommands(t *testing.T) {
	var out, diag strings.Builder
	if code := Run([]string{"version"}, &out, &diag); code != 0 || out.String() != fmt.Sprintf("memoh-client-core %d\n", release.Number()) || diag.Len() != 0 {
		t.Fatal("expected just the client release number")
	}
	out.Reset()
	if code := Run([]string{"--version"}, &out, &diag); code != 0 || out.String() != fmt.Sprintf("memoh-client-core %d\n", release.Number()) || diag.Len() != 0 {
		t.Fatalf("client version: exit=%d stdout=%q stderr=%q", code, out.String(), diag.String())
	}
	for _, args := range [][]string{{"--help"}, {"daemon", "run", "--help"}} {
		diag.Reset()
		if code := Run(args, io.Discard, &diag); code != 0 || !strings.Contains(diag.String(), credentialHint) {
			t.Fatal("both daemon entries must use the same startup options")
		}
	}
	for _, action := range []string{"register", "unregister", "status", "__service-run"} {
		if code := Run([]string{"daemon", action}, io.Discard, io.Discard); code != clikit.ExitConfig {
			t.Fatalf("standalone core did not refuse service action %s", action)
		}
	}
	if code := Run([]string{"daemon", "connect"}, io.Discard, io.Discard); code != clikit.ExitUsage {
		t.Fatalf("daemon connect without required flags returned %d, want ExitUsage", code)
	}
	for _, args := range [][]string{{"unknown"}, {"daemon", "run", "unknown"}, {"session", "list"}, {"agent", "read"}, {"provider", "list"}, {"schedule", "list"}, {"auth", "login"}} {
		diag.Reset()
		if code := Run(args, io.Discard, &diag); code != clikit.ExitUsage || !strings.Contains(diag.String(), "unexpected positional argument") {
			t.Fatalf("daemon arguments %q returned exit %d: %q", args, code, diag.String())
		}
	}
}

func TestAskNeverUsesUserCommands(t *testing.T) {
	t.Setenv("MEMOH_TOKEN", "test-only")
	t.Setenv("MEMOH_CONFIG", "not-a-profile")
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
	for _, name := range []string{"memoh", "memoh.exe", original} {
		os.Args[0] = name
		if name == original {
			t.Setenv(toolipc.SocketEnv, "")
		}
		for _, args := range [][]string{
			{"agent"},
			{"--version"},
			{"agent", "session", "list"},
			{"agent", "provider", "list"},
			{"agent", "tool", "list"},
			{"session", "submit"},
			{"auth", "login"},
			{"profile", "list"},
			{"--server", "https://example.invalid", "provider", "list"},
			{"--tenant=example", "session", "list"},
			{"--config", "config", "schedule", "list"},
			{"--profile", "default", "tool", "list"},
			{"--", "session", "list"},
			{"tool", "ask", "create"},
			{"daemon", "connect"},
			{"daemon", "register"},
			{"daemon", "unregister"},
			{"daemon", "status"},
			{"daemon", "__service-run"},
			{"daemon", "run", "--help"},
			{"version"},
			{"update"},
			{"unknown"},
			{"quarantine"},
			{"__launch"},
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
			{"--help"},
			{"-h"},
		} {
			if code := Run(args, io.Discard, io.Discard); code != clikit.ExitUnavailable {
				t.Fatalf("managed entry %q must use the command socket, got %d", args, code)
			}
		}
	}
}
