package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestInstalledManagementCLI(t *testing.T) {
	t.Parallel()
	dir, home := t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-p", "1", "-o")
	build.Args = append(build.Args, filepath.Join(dir, "memohctl"), ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build memohctl: %v\n%s", err, out)
	}
	var calls atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != iamv1connect.AccountServiceGetMeProcedure || r.UserAgent() != "memohctl/dev" ||
			r.Header.Get("Authorization") != "Bearer test-only" || r.Header.Get(httpkit.DefaultTenantHeader) != "tnt_test" {
			t.Error("unexpected management RPC or profile")
		}
		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
	}))
	srv.Start()
	store := clikit.Store{Path: filepath.Join(home, "memoh", "config.json")}
	if err := store.Save(&clikit.Config{CurrentProfile: "existing", Profiles: map[string]*clikit.Profile{
		"existing": {Server: srv.URL, Token: "test-only", TenantID: "tnt_test"},
	}}); err != nil {
		t.Fatal(err)
	}
	invoke := func(command string, want int, env ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "./memohctl")
		cmd.Dir = dir
		cmd.Args = append(cmd.Args, strings.Fields(command)...)
		cmd.Env = append([]string{"XDG_CONFIG_HOME=" + home, "HOME=" + home}, env...)
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		err := cmd.Run()
		if strings.Contains(out.String()+diag.String(), "test-only") {
			t.Fatal("profile token exposed")
		}
		if want == 0 {
			if err != nil || diag.Len() != 0 {
				t.Fatalf("%s: %v, stderr=%q", command, err, diag.String())
			}
		} else if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != want || out.Len() != 0 || diag.Len() == 0 {
			t.Fatalf("%s: want exit %d, got %v, stdout=%q stderr=%q", command, want, err, out.String(), diag.String())
		}
		return out.String()
	}
	root := invoke("--help", 0)
	for _, name := range []string{"auth", "profile", "team", "inbox", "token", "team-key", "site"} {
		if !strings.Contains(root, "  "+name+" ") || !strings.Contains(invoke("help "+name, 0), "memohctl "+name+" ") {
			t.Fatalf("missing %s in management help", name)
		}
	}
	for _, name := range []string{"session", "agent", "provider", "tool", "ask", "schedule"} {
		if strings.Contains(root, "  "+name+" ") {
			t.Fatalf("managed command %s in management help", name)
		}
		invoke("help "+name, clikit.ExitUsage)
	}
	for _, name := range []string{"session spawn", "agent status", "provider models list", "provider test", "tool list", "ask list", "schedule list"} {
		invoke(name, clikit.ExitUsage, "MEMOHD_TOOL_SOCKET=")
	}
	if out := invoke("profile current --json --compact", 0); !strings.Contains(out, `"profile":"existing"`) || !strings.Contains(out, `"has_token":true`) {
		t.Fatalf("existing profile was not selected: %s", out)
	}
	invoke("auth whoami --json", clikit.ExitConfig, "MEMOH_NO_PROFILE=1")
	invoke("auth whoami --json", 0)
	if calls.Load() != 1 {
		t.Fatalf("expected one management request, got %d", calls.Load())
	}
}
