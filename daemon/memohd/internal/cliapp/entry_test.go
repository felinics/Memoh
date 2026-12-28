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
	for _, args := range [][]string{{"unknown"}, {"daemon", "run", "unknown"}} {
		diag.Reset()
		if code := Run(args, io.Discard, &diag); code != clikit.ExitUsage || !strings.Contains(diag.String(), "unexpected positional argument") {
			t.Fatalf("daemon arguments %q returned exit %d: %q", args, code, diag.String())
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
			{"daemon", "register"},
			{"daemon", "unregister"},
			{"daemon", "status"},
			{"daemon", "__service-run"},
			{"daemon", "run", "--help"},
			{"version"},
			{"update"},
			{"--help"},
			{"unknown"},
			{"quarantine"},
			{"__launch"},
		} {
			var diag strings.Builder
			if code := Run(args, io.Discard, &diag); code != clikit.ExitUsage || diag.String() != "Usage: memoh tool <command>\n" {
				t.Fatalf("tool entry interpreted %q", args)
			}
		}
	}
	if code := Run([]string{"tool", "help"}, io.Discard, io.Discard); code != clikit.ExitUnavailable {
		t.Fatal("tool must use the command socket, not the user CLI")
	}
}
