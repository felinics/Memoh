package memohcli_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

func TestCustomerHelpKeepsGlobalFlags(t *testing.T) {
	t.Parallel()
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
	for _, name := range []string{"acp", "agent", "session", "provider", "schedule", "tool", "ask", "environment", "script", "config", "daemon", "launcher"} {
		if app.Root.Find(name) == nil || !strings.Contains(out.String(), "  "+name+" ") {
			t.Errorf("unified CLI missing Kodex-aligned command %s", name)
		}
	}
}

func TestDirectCommandsStillResolveLoginEnvironment(t *testing.T) {
	t.Parallel()
	svc := &fakeCustomerServer{}
	srv := newTestServer(t, svc)
	env := map[string]string{
		"XDG_CONFIG_HOME":    t.TempDir(),
		runtime.EnvProfile:   "local",
		runtime.EnvServer:    srv.URL,
		runtime.EnvToken:     "mc_pat_test",
		runtime.EnvTeam:      "tnt_test",
		"MEMOHD_TOOL_SOCKET": "unused",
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
}
