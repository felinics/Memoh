package clikit_test

import (
	"bytes"
	json "encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
)

func TestResolveLoginProfileName(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		cfg      *clikit.Config
		explicit string
		target   string
		want     string
	}{
		{
			name:   "nil config returns default",
			cfg:    nil,
			target: "https://api.example.com",
			want:   clikit.DefaultProfile,
		},
		{
			name:   "empty config returns default",
			cfg:    &clikit.Config{},
			target: "https://api.example.com",
			want:   clikit.DefaultProfile,
		},
		{
			name: "default with empty server returns default",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default": {Server: ""},
				},
			},
			target: "https://api.example.com",
			want:   clikit.DefaultProfile,
		},
		{
			name: "default matching normalized origin returns default",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default": {Server: "https://api.example.com/"},
				},
			},
			target: "  HTTPS://API.EXAMPLE.COM:443/// ",
			want:   clikit.DefaultProfile,
		},
		{
			name: "default matching http port 80 returns default",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default": {Server: "http://example.test:80"},
				},
			},
			target: "http://EXAMPLE.TEST/",
			want:   clikit.DefaultProfile,
		},
		{
			name: "explicit name always wins",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default": {Server: "https://api.example.com"},
				},
			},
			explicit: "  custom-prof  ",
			target:   "https://api.example.com",
			want:     "custom-prof",
		},
		{
			name: "reuses existing matching profile deterministically",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default": {Server: "https://prod.example.com"},
					"zeta":    {Server: "https://stage.example.com:443/"},
					"alpha":   {Server: "https://stage.example.com"},
				},
			},
			target: "HTTPS://STAGE.EXAMPLE.COM/",
			want:   "alpha",
		},
		{
			name: "loopback host derives local when default differs",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default": {Server: "https://prod.example.com"},
				},
			},
			target: "http://127.0.0.1:18080",
			want:   "local",
		},
		{
			name: "ipv6 loopback derives local",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default": {Server: "https://prod.example.com"},
				},
			},
			target: "http://[::1]:18080",
			want:   "local",
		},
		{
			name: "second local port derives local-<port>",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default": {Server: "https://prod.example.com"},
					"local":   {Server: "http://127.0.0.1:18080"},
				},
			},
			target: "http://localhost:8081",
			want:   "local-8081",
		},
		{
			name: "colliding local-<port> appends numeric suffix",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default":    {Server: "https://prod.example.com"},
					"local":      {Server: "http://127.0.0.1:18080"},
					"local-8081": {Server: "http://localhost:8081"},
				},
			},
			target: "http://127.0.0.1:8081",
			want:   "local-8081-2",
		},
		{
			name: "remote host sanitizes dots and non-alnum chars",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default": {Server: "http://127.0.0.1:18080"},
				},
			},
			target: "https://API.Staging__1.Example.COM:8443/",
			want:   "api-staging-1-example-com",
		},
		{
			name: "occupied remote host slug appends -2 then -3",
			cfg: &clikit.Config{
				Profiles: map[string]*clikit.Profile{
					"default":         {Server: "http://127.0.0.1:18080"},
					"api-example-com": {Server: "https://other.example.com"},
					"api-example-com-2": {
						Server: "https://another.example.com",
					},
				},
			},
			target: "https://api.example.com",
			want:   "api-example-com-3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := clikit.ResolveLoginProfileName(tc.cfg, tc.explicit, tc.target); got != tc.want {
				t.Fatalf("ResolveLoginProfileName = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProfileCommandGroupAndTokenRedaction(t *testing.T) {
	t.Parallel()

	const (
		secretProd  = "tok_super_secret_prod_999"
		secretLocal = "tok_super_secret_local_888"
	)

	dir := t.TempDir()
	newStore := func(inv *clikit.Invocation) (*clikit.Store, error) {
		return clikit.NewStore("sample-profile-cli", inv.Getenv)
	}
	getenv := func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return dir
		}
		return ""
	}

	// Seed two profiles with plaintext tokens.
	exp := time.Date(2027, 6, 15, 12, 0, 0, 0, time.UTC)
	seedStore, err := clikit.NewStore("sample-profile-cli", getenv)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	err = seedStore.Update(func(c *clikit.Config) error {
		c.CurrentProfile = "prod"
		p := c.Profile("prod")
		p.Server = "https://api.example.test"
		p.Token = secretProd
		p.TokenID = "pat_prod_1"
		p.TenantID = "tnt_acme"
		p.Subject = "alice@example.test"
		p.ExpiresAt = exp
		p.Extra = map[string]string{"region": "us-west", "tier": "primary"}

		l := c.Profile("local")
		l.Server = "http://127.0.0.1:18080"
		l.Token = secretLocal
		l.Subject = "dev@localhost"
		return nil
	})
	if err != nil {
		t.Fatalf("seed Update: %v", err)
	}

	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("sample", "sample cli")
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = getenv
	app.GlobalFlags = []clikit.FlagSpec{
		{Name: "profile", Description: "Override active profile"},
	}
	app.Root.Add(clikit.NewProfileCommand(clikit.ProfileCommandOptions{
		Store: newStore,
		ProfileName: func(inv *clikit.Invocation) string {
			return inv.String("profile")
		},
	}))

	// Tree passes static Validate.
	if vErr := clikit.Validate(app); vErr != nil {
		t.Fatalf("Validate(app): %v", vErr)
	}

	assertNoTokenLeak := func(label, out string) {
		t.Helper()
		if strings.Contains(out, secretProd) || strings.Contains(out, secretLocal) {
			t.Fatalf("%s leaked plaintext token:\n%s", label, out)
		}
	}

	// 1. profile list (JSON & table + --fields projection).
	if code := app.Run(t.Context(), []string{"profile", "list", "--json"}); code != clikit.ExitOK {
		t.Fatalf("profile list --json exit=%d stderr=%s", code, stderr.String())
	}
	assertNoTokenLeak("list json", stdout.String())
	if !strings.Contains(stdout.String(), `"tenant_id": "tnt_acme"`) || strings.Contains(stdout.String(), `"team"`) {
		t.Fatalf("expected tenant_id JSON key in profile list:\n%s", stdout.String())
	}
	var listRes clikit.ProfileListResult
	if uErr := json.Unmarshal(stdout.Bytes(), &listRes); uErr != nil {
		t.Fatalf("unmarshal ProfileListResult: %v\n%s", uErr, stdout.String())
	}
	if listRes.CurrentProfile != "prod" || listRes.Config != seedStore.Path || len(listRes.Items) != 2 {
		t.Fatalf("unexpected ProfileListResult: %+v", listRes)
	}
	if listRes.Items[0].Name != "local" || listRes.Items[0].Current || !listRes.Items[0].HasToken {
		t.Fatalf("unexpected first item: %+v", listRes.Items[0])
	}
	if listRes.Items[1].Name != "prod" || !listRes.Items[1].Current || !listRes.Items[1].HasToken || listRes.Items[1].TenantID != "tnt_acme" || listRes.Items[1].TokenID != "pat_prod_1" {
		t.Fatalf("unexpected second item: %+v", listRes.Items[1])
	}

	stdout.Reset()
	if code := app.Run(t.Context(), []string{"profile", "list"}); code != clikit.ExitOK {
		t.Fatalf("profile list table exit=%d stderr=%s", code, stderr.String())
	}
	assertNoTokenLeak("list table", stdout.String())
	if !strings.Contains(stdout.String(), "TENANT_ID") || !strings.Contains(stdout.String(), "tnt_acme") {
		t.Fatalf("expected tenant_id column in table output:\n%s", stdout.String())
	}

	stdout.Reset()
	if code := app.Run(t.Context(), []string{"profile", "list", "--json", "--compact", "--fields", "name,server"}); code != clikit.ExitOK {
		t.Fatalf("profile list --fields exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"current_profile":"prod"`) || strings.Contains(stdout.String(), `"token_id"`) {
		t.Fatalf("unexpected projected list output:\n%s", stdout.String())
	}

	// 2. profile current (default + --profile override + table).
	stdout.Reset()
	if code := app.Run(t.Context(), []string{"profile", "current", "--json"}); code != clikit.ExitOK {
		t.Fatalf("profile current --json exit=%d stderr=%s", code, stderr.String())
	}
	assertNoTokenLeak("current json", stdout.String())
	if !strings.Contains(stdout.String(), `"tenant_id": "tnt_acme"`) || strings.Contains(stdout.String(), `"team"`) {
		t.Fatalf("expected tenant_id JSON key in profile current:\n%s", stdout.String())
	}
	var curRes clikit.ProfileCurrentResult
	if uErr := json.Unmarshal(stdout.Bytes(), &curRes); uErr != nil {
		t.Fatalf("unmarshal ProfileCurrentResult: %v\n%s", uErr, stdout.String())
	}
	if curRes.Profile != "prod" || !curRes.Configured || !curRes.HasToken || curRes.TenantID != "tnt_acme" || curRes.TokenID != "pat_prod_1" {
		t.Fatalf("unexpected ProfileCurrentResult: %+v", curRes)
	}

	stdout.Reset()
	if code := app.Run(t.Context(), []string{"--profile", "local", "profile", "current"}); code != clikit.ExitOK {
		t.Fatalf("profile current override exit=%d stderr=%s", code, stderr.String())
	}
	assertNoTokenLeak("current table", stdout.String())
	if !strings.Contains(stdout.String(), "local") || !strings.Contains(stdout.String(), "127.0.0.1:18080") {
		t.Fatalf("unexpected current table:\n%s", stdout.String())
	}

	// 3. profile show [name] (default active, explicit name with Extra, missing -> ExitConfig).
	stdout.Reset()
	if code := app.Run(t.Context(), []string{"profile", "show", "--json"}); code != clikit.ExitOK {
		t.Fatalf("profile show default exit=%d stderr=%s", code, stderr.String())
	}
	assertNoTokenLeak("show json", stdout.String())
	if !strings.Contains(stdout.String(), `"tenant_id": "tnt_acme"`) || strings.Contains(stdout.String(), `"team"`) {
		t.Fatalf("expected tenant_id JSON key in profile show:\n%s", stdout.String())
	}
	var showRes clikit.ProfileSummary
	if uErr := json.Unmarshal(stdout.Bytes(), &showRes); uErr != nil {
		t.Fatalf("unmarshal ProfileSummary: %v\n%s", uErr, stdout.String())
	}
	if showRes.Name != "prod" || !showRes.HasToken || showRes.TenantID != "tnt_acme" || showRes.Extra["region"] != "us-west" || !showRes.ExpiresAt.Equal(exp) {
		t.Fatalf("unexpected ProfileSummary: %+v", showRes)
	}

	stdout.Reset()
	if code := app.Run(t.Context(), []string{"profile", "show", "prod"}); code != clikit.ExitOK {
		t.Fatalf("profile show table exit=%d stderr=%s", code, stderr.String())
	}
	assertNoTokenLeak("show table", stdout.String())
	if !strings.Contains(stdout.String(), "extra.region") || !strings.Contains(stdout.String(), "us-west") {
		t.Fatalf("expected extra fields in show table:\n%s", stdout.String())
	}

	stderr.Reset()
	if code := app.Run(t.Context(), []string{"profile", "show", "nonexistent", "--json"}); code != clikit.ExitConfig {
		t.Fatalf("profile show missing exit=%d, want %d; stderr=%s", code, clikit.ExitConfig, stderr.String())
	}

	// 4. profile use <name> (missing -> ExitConfig, existing -> persists CurrentProfile).
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"profile", "use", "missing"}); code != clikit.ExitConfig {
		t.Fatalf("profile use missing exit=%d, want %d", code, clikit.ExitConfig)
	}

	stdout.Reset()
	if code := app.Run(t.Context(), []string{"profile", "use", "local", "--json"}); code != clikit.ExitOK {
		t.Fatalf("profile use local exit=%d stderr=%s", code, stderr.String())
	}
	assertNoTokenLeak("use json", stdout.String())
	reloaded, err := seedStore.Load()
	if err != nil || reloaded.CurrentProfile != "local" {
		t.Fatalf("CurrentProfile after use = %q (err=%v), want local", reloaded.CurrentProfile, err)
	}

	// 5. profile delete <name> & alias rm (missing -> ExitConfig, deleting current clears CurrentProfile).
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"profile", "delete", "missing"}); code != clikit.ExitConfig {
		t.Fatalf("profile delete missing exit=%d, want %d", code, clikit.ExitConfig)
	}

	stdout.Reset()
	if code := app.Run(t.Context(), []string{"profile", "rm", "local", "--json"}); code != clikit.ExitOK {
		t.Fatalf("profile rm local exit=%d stderr=%s", code, stderr.String())
	}
	assertNoTokenLeak("delete json", stdout.String())
	var delRes clikit.ProfileDeleteResult
	if uErr := json.Unmarshal(stdout.Bytes(), &delRes); uErr != nil {
		t.Fatalf("unmarshal ProfileDeleteResult: %v\n%s", uErr, stdout.String())
	}
	if delRes.Deleted != "local" || delRes.CurrentProfile != clikit.DefaultProfile {
		t.Fatalf("unexpected ProfileDeleteResult: %+v", delRes)
	}
	reloaded, err = seedStore.Load()
	if err != nil {
		t.Fatalf("Load after delete: %v", err)
	}
	if reloaded.CurrentProfile != "" || len(reloaded.Profiles) != 1 {
		t.Fatalf("unexpected config after deleting current profile: current=%q profiles=%v", reloaded.CurrentProfile, reloaded.Profiles)
	}
}
