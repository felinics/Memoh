package memohcli_test

import (
	"bytes"
	json "encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func newOfflineApp(env map[string]string) (*clikit.App, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = func(key string) string { return env[key] }
	return app, &stdout, &stderr
}

func TestWorkspaceConnectOutputsAndOfflineIsolation(t *testing.T) {
	t.Parallel()

	tenantID := iampub.NewTenantID().String()
	// Place corrupt JSON in XDG config home so any accidental profile read would fail.
	xdgDir := t.TempDir()
	// memohctl keeps existing profiles under the original "memoh" XDG directory.
	cfgDir := filepath.Join(xdgDir, "memoh")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt config: %v", err)
	}

	const ambientSecret = "mc_pat_must_never_be_read_or_printed"
	env := map[string]string{
		"XDG_CONFIG_HOME":  xdgDir,
		runtime.EnvToken:   ambientSecret,
		runtime.EnvProfile: "nonexistent-profile",
		runtime.EnvServer:  "https://ambient.invalid",
		runtime.EnvTeam:    iampub.NewTenantID().String(),
	}

	cases := []struct {
		name       string
		rawServer  string
		wantServer string
		wantCmd    string
	}{
		{
			name:       "standard origin",
			rawServer:  "https://memoh.example.com",
			wantServer: "https://memoh.example.com",
			wantCmd:    "memoh-client daemon connect --server https://memoh.example.com --team " + tenantID,
		},
		{
			name:       "normalizes case default port and trailing slash",
			rawServer:  "HTTPS://App.Example.COM:443/",
			wantServer: "https://app.example.com",
			wantCmd:    "memoh-client daemon connect --server https://app.example.com --team " + tenantID,
		},
		{
			name:       "preserves custom port",
			rawServer:  "https://app.example.com:8443/",
			wantServer: "https://app.example.com:8443",
			wantCmd:    "memoh-client daemon connect --server https://app.example.com:8443 --team " + tenantID,
		},
		{
			name:       "allows https loopback ipv4",
			rawServer:  "https://127.0.0.1:8443",
			wantServer: "https://127.0.0.1:8443",
			wantCmd:    "memoh-client daemon connect --server https://127.0.0.1:8443 --team " + tenantID,
		},
		{
			name:       "allows https localhost",
			rawServer:  "https://localhost:8443",
			wantServer: "https://localhost:8443",
			wantCmd:    "memoh-client daemon connect --server https://localhost:8443 --team " + tenantID,
		},
		{
			name:       "quotes normalized ipv6 origin for shell safety",
			rawServer:  "https://[2001:0DB8::1]:8443/",
			wantServer: "https://[2001:db8::1]:8443",
			wantCmd:    "memoh-client daemon connect --server 'https://[2001:db8::1]:8443' --team " + tenantID,
		},
		{
			name:       "quotes ipv6 loopback with default port stripped",
			rawServer:  "https://[::1]:443",
			wantServer: "https://[::1]",
			wantCmd:    "memoh-client daemon connect --server 'https://[::1]' --team " + tenantID,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, stdout, stderr := newOfflineApp(env)
			code := app.Run(t.Context(), []string{"workspace", "connect", "--server", tc.rawServer, "--team", tenantID})
			if code != clikit.ExitOK {
				t.Fatalf("exit=%d want %d; stderr=%s", code, clikit.ExitOK, stderr.String())
			}
			if got := strings.TrimSpace(stdout.String()); got != tc.wantCmd {
				t.Fatalf("stdout=%q want %q", got, tc.wantCmd)
			}
			if strings.Contains(stdout.String()+stderr.String(), ambientSecret) {
				t.Fatalf("ambient secret leaked")
			}

			// JSON mode exposes canonical server, tenant_id, and command without legacy team key.
			app, stdout, stderr = newOfflineApp(env)
			code = app.Run(t.Context(), []string{"workspace", "connect", "--server", tc.rawServer, "--team", tenantID, "--json", "--compact", "--no-input"})
			if code != clikit.ExitOK {
				t.Fatalf("json exit=%d want %d; stderr=%s", code, clikit.ExitOK, stderr.String())
			}
			var payload map[string]any
			if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
				t.Fatalf("unmarshal json: %v\n%s", err, stdout.String())
			}
			if payload["server"] != tc.wantServer || payload["tenant_id"] != tenantID || payload["command"] != tc.wantCmd {
				t.Fatalf("unexpected json payload: %v", payload)
			}
			if _, hasTeam := payload["team"]; hasTeam {
				t.Fatalf("json payload must not emit legacy team key: %v", payload)
			}
			if strings.Contains(stdout.String()+stderr.String(), ambientSecret) {
				t.Fatalf("ambient secret leaked in json mode")
			}
		})
	}

	// --fields projection works in JSON mode.
	app, stdout, stderr := newOfflineApp(env)
	code := app.Run(t.Context(), []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", tenantID, "--json", "--compact", "--fields", "command"})
	if code != clikit.ExitOK {
		t.Fatalf("fields exit=%d stderr=%s", code, stderr.String())
	}
	var projected map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &projected); err != nil {
		t.Fatalf("unmarshal projected json: %v", err)
	}
	if len(projected) != 1 || projected["command"] != "memoh-client daemon connect --server https://memoh.example.com --team "+tenantID {
		t.Fatalf("unexpected projected payload: %v", projected)
	}
}

func TestWorkspaceConnectHelpAndSchema(t *testing.T) {
	t.Parallel()

	app, stdout, stderr := newOfflineApp(nil)
	if err := clikit.Validate(app); err != nil {
		t.Fatalf("clikit.Validate failed: %v", err)
	}

	if code := app.Run(t.Context(), []string{"--help"}); code != clikit.ExitOK {
		t.Fatalf("root help exit=%d stderr=%s", code, stderr.String())
	}
	if rootHelp := stdout.String(); !strings.Contains(rootHelp, "  workspace ") {
		t.Fatalf("root help missing workspace command:\n%s", rootHelp)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"workspace", "--help"}); code != clikit.ExitOK {
		t.Fatalf("workspace help exit=%d stderr=%s", code, stderr.String())
	}
	if groupHelp := stdout.String(); !strings.Contains(groupHelp, "memohctl workspace <command>") || strings.Contains(groupHelp, "memoh workspace") {
		t.Fatalf("unexpected workspace help:\n%s", groupHelp)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"workspace", "connect", "--help"}); code != clikit.ExitOK {
		t.Fatalf("help exit=%d stderr=%s", code, stderr.String())
	}
	help := stdout.String()
	for _, want := range []string{"memohctl workspace connect", "memoh-client daemon connect", "--server", "--team", "offline", "interactive", "browser"} {
		if !strings.Contains(strings.ToLower(help), strings.ToLower(want)) {
			t.Errorf("help missing %q:\n%s", want, help)
		}
	}
	if strings.Contains(help, "memoh workspace connect") {
		t.Errorf("help still references legacy memoh workspace connect:\n%s", help)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"workspace", "connect", "--describe"}); code != clikit.ExitOK {
		t.Fatalf("describe exit=%d stderr=%s", code, stderr.String())
	}
	var schema clikit.CommandSchema
	if err := json.Unmarshal(stdout.Bytes(), &schema); err != nil {
		t.Fatalf("unmarshal schema: %v\n%s", err, stdout.String())
	}
	if !schema.Annotations.ReadOnly || !schema.Annotations.Idempotent ||
		schema.Annotations.RequiresAuth || schema.Annotations.Interactive ||
		schema.Annotations.SupportsDryRun || schema.Annotations.Destructive {
		t.Fatalf("unexpected annotations: %+v", schema.Annotations)
	}
	for _, example := range schema.Examples {
		if !strings.HasPrefix(example, "memohctl workspace connect ") {
			t.Errorf("unexpected schema example %q", example)
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"schema"}); code != clikit.ExitOK {
		t.Fatalf("schema index exit=%d stderr=%s", code, stderr.String())
	}
	if idx := stdout.String(); !strings.Contains(idx, `"name": "memohctl"`) || !strings.Contains(idx, `"path": "workspace connect"`) {
		t.Fatalf("schema index missing memohctl or workspace connect:\n%s", idx)
	}
}

func TestWorkspaceConnectRejectsMissingForbiddenAndInvalidArgs(t *testing.T) {
	t.Parallel()

	validTenant := iampub.NewTenantID().String()
	const sentinel = "S3CR3T_SENTINEL_VALUE"
	env := map[string]string{
		runtime.EnvServer: "https://env.example.com",
		runtime.EnvTeam:   validTenant,
	}

	cases := []struct {
		name string
		args []string
	}{
		{name: "missing both flags despite env", args: []string{"workspace", "connect"}},
		{name: "missing server despite env", args: []string{"workspace", "connect", "--team", validTenant}},
		{name: "missing team despite env", args: []string{"workspace", "connect", "--server", "https://memoh.example.com"}},
		{name: "rejects token flag", args: []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", validTenant, "--token", sentinel}},
		{name: "rejects empty token flag", args: []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", validTenant, "--token="}},
		{name: "rejects profile flag", args: []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", validTenant, "--profile", "prod"}},
		{name: "rejects empty profile flag", args: []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", validTenant, "--profile="}},
		{name: "rejects positional arg", args: []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", validTenant, "extra"}},
		{name: "rejects unknown yes flag", args: []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", validTenant, "--yes"}},
		{name: "rejects unknown workdir flag", args: []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", validTenant, "--workdir", "/tmp"}},
		{name: "rejects unknown dry-run flag", args: []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", validTenant, "--dry-run"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, stdout, stderr := newOfflineApp(env)
			code := app.Run(t.Context(), tc.args)
			if code != clikit.ExitUsage {
				t.Fatalf("args=%v exit=%d want %d; stdout=%s stderr=%s", tc.args, code, clikit.ExitUsage, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("expected empty stdout on failure, got %q", stdout.String())
			}
			if strings.Contains(stderr.String(), sentinel) {
				t.Fatalf("stderr leaked sentinel: %s", stderr.String())
			}
		})
	}
}

func TestWorkspaceConnectRejectsUnsafeServerAndTeam(t *testing.T) {
	t.Parallel()

	validTenant := iampub.NewTenantID().String()
	wrongPrefix := workspacepub.NewWorkspaceID().String()
	validSuffix := strings.TrimPrefix(validTenant, "tnt_")

	badServers := []string{
		"",
		"   ",
		" https://memoh.example.com",
		"https://memoh.example.com ",
		"http://memoh.example.com",
		"http://localhost.example:18080",
		"http://192.0.2.1:18080",
		"ftp://memoh.example.com",
		"javascript:alert(1)",
		"https://",
		"https://:443",
		"https://user@memoh.example.com",
		"https://user:s3cret_pass@memoh.example.com",
		"https://memoh.example.com/api",
		"https://memoh.example.com//",
		"https://memoh.example.com/%2f",
		"https://memoh.example.com?a=1",
		"https://memoh.example.com?",
		"https://memoh.example.com#frag",
		"https://memoh.example.com:",
		"https://memoh.example.com:0",
		"https://memoh.example.com:0443",
		"https://memoh.example.com:65536",
		"https://memoh.example.com:abc",
		"https://memoh.example.com::443",
		"https://0.0.0.0",
		"https://[::]",
		"https://[::ffff:0.0.0.0]",
		"https://[::ffff:0:0]",
		"https://[fe80::1%25en0]",
		"https://[127.0.0.1]",
		"https://[::1]extra",
		"https://[2001:db8::1][2]",
		"https://[::1]:",
		"https://127.1",
		"https://0127.0.0.1",
		"https://999.999.999.999",
		"https://2130706433",
		"https://.example.com",
		"https://example.com.",
		"https://a..b.example.com",
		"https://-bad.example.com",
		"https://bad-.example.com",
		"https://exämple.com",
		"https://example.com;id",
		"https://example.com&&id",
		"https://example.com|id",
		"https://example.com$(id)",
		"https://example.com`id`",
		"https://example.com\nid",
		"https://example.com\rid",
		"https://example.com'x",
		`https://example.com"x`,
		`https://example.com\x`,
		"https://example.com\x00x",
		"https://" + strings.Repeat("a", 254) + ".example.com",
		"https://" + strings.Repeat("a", 64) + ".example.com",
	}

	for _, raw := range badServers {
		t.Run("server/"+raw, func(t *testing.T) {
			t.Parallel()
			app, stdout, stderr := newOfflineApp(nil)
			code := app.Run(t.Context(), []string{"workspace", "connect", "--server", raw, "--team", validTenant})
			if code != clikit.ExitUsage {
				t.Fatalf("server=%q exit=%d want %d; stdout=%s stderr=%s", raw, code, clikit.ExitUsage, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("expected empty stdout for server=%q, got %q", raw, stdout.String())
			}
			if strings.Contains(stderr.String(), "s3cret_pass") {
				t.Fatalf("stderr leaked credentials from server URL: %s", stderr.String())
			}
		})
	}

	badTeams := []string{
		"",
		"   ",
		"acme",
		"tnt_1",
		" " + validTenant,
		validTenant + " ",
		iampub.NewUserID().String(),
		wrongPrefix,
		"tnt_00000000000000000000000000",
		"tnt_80000000000000000000000000",
		"tnt_" + strings.ToUpper(validSuffix),
		"tnt_" + validSuffix[:25] + "i",
		"tnt_" + validSuffix[:25],
		validTenant + "x",
		validTenant + ";id",
		validTenant + "$(id)",
		validTenant + "`id`",
		validTenant + "\nid",
		validTenant + "'",
		validTenant + "\x00",
		"s3cret_team_token",
	}

	for _, raw := range badTeams {
		t.Run("team/"+raw, func(t *testing.T) {
			t.Parallel()
			app, stdout, stderr := newOfflineApp(nil)
			code := app.Run(t.Context(), []string{"workspace", "connect", "--server", "https://memoh.example.com", "--team", raw})
			if code != clikit.ExitUsage {
				t.Fatalf("team=%q exit=%d want %d; stdout=%s stderr=%s", raw, code, clikit.ExitUsage, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("expected empty stdout for team=%q, got %q", raw, stdout.String())
			}
			if strings.Contains(stderr.String(), "s3cret_team_token") {
				t.Fatalf("stderr leaked raw team input: %s", stderr.String())
			}
		})
	}
}
