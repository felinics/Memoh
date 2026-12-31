package memohcli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

func TestCustomerHelpKeepsGlobalFlags(t *testing.T) {
	t.Parallel()
	// 1. Unauthenticated standalone memohcli keeps global flags and local commands,
	//    shows unauthenticated banner, and never leaks remote or launcher-only commands.
	app := memohcli.NewApp()
	app.Getenv = func(string) string { return "" }
	var out bytes.Buffer
	app.Stdout = &out
	if code := app.Run(t.Context(), []string{"--help"}); code != 0 {
		t.Fatalf("help returned %d", code)
	}
	for _, name := range []string{runtime.EnvServer, runtime.EnvToken, runtime.EnvTeam, runtime.EnvProfile} {
		if strings.Count(out.String(), "[env: "+name+"]") != 1 {
			t.Errorf("expected one help entry for %s", name)
		}
	}
	for _, want := range []string{"Remote Commands (unauthenticated):", "Local Commands:", "memoh config login", "memoh profile list", "memoh version"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("unauthenticated root help missing %q:\n%s", want, out.String())
		}
	}
	for _, forbidden := range []string{"memoh agent", "memoh session", "memoh provider", "memoh daemon", "memoh setup", "memoh unpair"} {
		if strings.Contains(out.String(), forbidden) {
			t.Errorf("unauthenticated standalone root help leaked %q:\n%s", forbidden, out.String())
		}
	}

	// 2. Registered remote command groups exist on the command tree and render when discovered.
	for _, name := range []string{"acp", "agent", "session", "provider", "schedule", "tool", "ask", "environment", "script", "config"} {
		if app.Root.Find(name) == nil {
			t.Errorf("customer CLI command tree missing %s", name)
		}
	}
	out.Reset()
	discoveredApp := memohcli.NewApp(memohcli.WithCatalogDiscoverer(func(_ context.Context, _ *clikit.Invocation, _ []string) (clikit.DiscoveryResult, error) {
		return clikit.DiscoveryResult{
			State: clikit.DiscoveryStateOK,
			Entries: []clikit.DiscoveredEntry{
				{Path: []string{"agent", "list"}, Group: "agent", Kind: "leaf", Summary: "List conversations", Forms: []string{"memoh agent list"}},
				{Path: []string{"session", "list"}, Group: "session", Kind: "leaf", Summary: "List sessions", Forms: []string{"memoh session list"}},
			},
		}, nil
	}))
	discoveredApp.Getenv = func(string) string { return "" }
	discoveredApp.Stdout = &out
	if code := discoveredApp.Run(t.Context(), []string{"--help"}); code != 0 {
		t.Fatalf("discovered help returned %d", code)
	}
	for _, want := range []string{"Remote Commands:", "memoh agent list", "memoh session list", "Local Commands:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("discovered root help missing %q:\n%s", want, out.String())
		}
	}
}

func TestDirectCommandsStillResolveLoginEnvironment(t *testing.T) {
	t.Parallel()
	svc := &fakeCustomerServer{}
	srv := newTestServer(t, svc)
	env := map[string]string{
		"XDG_CONFIG_HOME":  t.TempDir(),
		runtime.EnvProfile: "local",
		runtime.EnvServer:  srv.URL,
		runtime.EnvToken:   "mc_pat_test",
		runtime.EnvTeam:    "tnt_test",
	}
	app := memohcli.NewApp()
	app.Getenv = func(key string) string { return env[key] }
	var out bytes.Buffer
	app.Stdout = &out
	if err := app.Execute(t.Context(), []string{"auth", "status", "--json", "--fields=profile", "--compact"}); err != nil {
		t.Fatal(err)
	}
	auth, tenant := svc.headers()
	if strings.TrimSpace(out.String()) != `{"profile":"local"}` || auth != "Bearer mc_pat_test" || tenant != "tnt_test" {
		t.Fatal("the direct command did not use its login environment")
	}

	// Managed terminal markers strictly block owner IPC and personal profiles.
	for _, marker := range []string{"MEMOHD_TOOL_SOCKET", "MEMOHD_EXECUTION_ID"} {
		before := svc.requests.Load()
		managedEnv := map[string]string{
			"XDG_CONFIG_HOME":  env["XDG_CONFIG_HOME"],
			runtime.EnvProfile: "local",
			runtime.EnvServer:  srv.URL,
			runtime.EnvToken:   "mc_pat_test",
			runtime.EnvTeam:    "tnt_test",
			marker:             "managed-marker",
		}
		managedApp := memohcli.NewApp()
		managedApp.Getenv = func(key string) string { return managedEnv[key] }
		managedApp.Stdout = &out
		err := managedApp.Execute(t.Context(), []string{"auth", "status"})
		if clikit.ExitCode(err) != clikit.ExitConfig || svc.requests.Load() != before {
			t.Fatalf("%s must block auth status without network calls: err=%v requests=%d", marker, err, svc.requests.Load()-before)
		}
	}
}
