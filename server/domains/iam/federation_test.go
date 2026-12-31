package iam

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

func TestBuildFederationWiringLoginMFADelegate(t *testing.T) {
	t.Parallel()

	t.Run("default_disables_delegation", func(t *testing.T) {
		t.Parallel()
		cfg := DefaultConfig().withOperationalDefaults().withFederationDefaults()
		_, _, fedSettings, _ := buildFederationWiring(cfg, nil, nil, nil, nil, nil)
		if fedSettings.LoginMFADelegate != "" {
			t.Fatalf("default LoginMFADelegate = %q, want empty", fedSettings.LoginMFADelegate)
		}
	})

	t.Run("enabled_oidc_without_skip_local_mfa_disables_delegation", func(t *testing.T) {
		t.Parallel()
		cfg := DefaultConfig().withOperationalDefaults().withFederationDefaults()
		cfg.OAuth.OIDC = CustomerOIDCConfig{
			Enabled:      true,
			IssuerURL:    "https://idp.example.com/oauth2/default",
			ClientID:     "memoh-web",
			ClientSecret: config.NewSecret("oidc-secret"),
		}
		reg, _, fedSettings, _ := buildFederationWiring(cfg, nil, nil, nil, nil, nil)
		if _, ok := reg.Lookup(providerOIDC); !ok {
			t.Fatal("expected built-in oidc provider to be registered")
		}
		if fedSettings.LoginMFADelegate != "" {
			t.Fatalf("LoginMFADelegate with SkipLocalMFA=false = %q, want empty", fedSettings.LoginMFADelegate)
		}
	})

	t.Run("enabled_builtin_oidc_with_skip_local_mfa_delegates_only_oidc", func(t *testing.T) {
		t.Parallel()
		cfg := DefaultConfig().withOperationalDefaults().withFederationDefaults()
		cfg.OAuth.Google.Enabled = true
		cfg.OAuth.Google.ClientID = "google-cid"
		cfg.OAuth.Google.ClientSecret = config.NewSecret("google-secret")
		cfg.OAuth.GitHub.Enabled = true
		cfg.OAuth.GitHub.ClientID = "gh-cid"
		cfg.OAuth.GitHub.ClientSecret = config.NewSecret("gh-secret")
		cfg.OAuth.OIDC = CustomerOIDCConfig{
			Enabled:      true,
			IssuerURL:    "https://idp.example.com/oauth2/default",
			ClientID:     "memoh-web",
			ClientSecret: config.NewSecret("oidc-secret"),
			SkipLocalMFA: true,
		}
		extra := []iamspi.IdentityProvider{
			&iamtest.StubIdentityProvider{ProviderName: "corp_sso", AuthEmail: true, AutoLink: true},
		}
		reg, _, fedSettings, _ := buildFederationWiring(cfg, extra, nil, nil, nil, nil)
		if _, ok := reg.Lookup(providerOIDC); !ok {
			t.Fatal("expected built-in oidc provider to be registered")
		}
		if fedSettings.LoginMFADelegate != providerOIDC {
			t.Fatalf("LoginMFADelegate = %q, want %q", fedSettings.LoginMFADelegate, providerOIDC)
		}
	})

	t.Run("disabled_builtin_oidc_never_delegates_even_with_extension_named_oidc", func(t *testing.T) {
		t.Parallel()
		cfg := DefaultConfig().withOperationalDefaults().withFederationDefaults()
		cfg.OAuth.Google.Enabled = true
		cfg.OAuth.Google.ClientID = "google-cid"
		cfg.OAuth.Google.ClientSecret = config.NewSecret("google-secret")
		cfg.OAuth.OIDC.Enabled = false
		cfg.OAuth.OIDC.SkipLocalMFA = true

		extra := []iamspi.IdentityProvider{
			&iamtest.StubIdentityProvider{ProviderName: providerOIDC, AuthEmail: true, AutoLink: true},
		}
		reg, _, fedSettings, _ := buildFederationWiring(cfg, extra, nil, nil, nil, nil)
		if _, ok := reg.Lookup(providerOIDC); !ok {
			t.Fatal("expected extension oidc provider to be registered")
		}
		if fedSettings.LoginMFADelegate != "" {
			t.Fatalf("LoginMFADelegate with disabled built-in OIDC = %q, want empty", fedSettings.LoginMFADelegate)
		}
	})
}
