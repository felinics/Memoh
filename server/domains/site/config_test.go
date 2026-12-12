package site_test

import (
	"math"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/site"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
)

func TestConfigValidateStandaloneAndErrors(t *testing.T) {
	t.Parallel()

	// Standalone OSS defaults with empty CellID must be valid.
	cfg := site.DefaultConfig()
	if cfg.CellID != "" {
		t.Fatalf("DefaultConfig().CellID = %q, want empty in standalone OSS mode", cfg.CellID)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() failed: %v", err)
	}

	// Non-empty valid CellID is also accepted.
	withCell := cfg
	withCell.CellID = "cell-us-east-1a"
	if err := withCell.Validate(); err != nil {
		t.Fatalf("Validate with valid CellID failed: %v", err)
	}

	// Whitespace in CellID fails validation.
	badCell := cfg
	badCell.CellID = "bad cell"
	if err := badCell.Validate(); err == nil {
		t.Fatal("expected Validate to reject CellID containing whitespace")
	}

	// Empty Edition fails validation.
	badEdition := cfg
	badEdition.Edition = "   "
	if err := badEdition.Validate(); err == nil {
		t.Fatal("expected Validate to reject empty Edition")
	}

	// DefaultLocale missing from SupportedLocales fails validation.
	badLocale := cfg
	badLocale.DefaultLocale = "fr-FR"
	if err := badLocale.Validate(); err == nil {
		t.Fatal("expected Validate to reject DefaultLocale absent from SupportedLocales")
	}

	// Invalid ErrorTracking SampleRate and replay rates fail validation.
	for _, invalidRate := range []float64{-0.1, 1.5, math.NaN(), math.Inf(1)} {
		badSampleRate := cfg
		badSampleRate.ErrorTracking = &sitepub.ErrorTrackingConfig{
			DSN:        "https://key@sentry.example.com/1",
			SampleRate: invalidRate,
		}
		if err := badSampleRate.Validate(); err == nil {
			t.Fatalf("expected Validate to reject SampleRate=%v", invalidRate)
		}

		badSessionReplay := cfg
		badSessionReplay.ErrorTracking = &sitepub.ErrorTrackingConfig{
			DSN:                     "https://key@sentry.example.com/1",
			SampleRate:              1.0,
			ReplaySessionSampleRate: invalidRate,
		}
		if err := badSessionReplay.Validate(); err == nil {
			t.Fatalf("expected Validate to reject ReplaySessionSampleRate=%v", invalidRate)
		}

		badErrorReplay := cfg
		badErrorReplay.ErrorTracking = &sitepub.ErrorTrackingConfig{
			DSN:                     "https://key@sentry.example.com/1",
			SampleRate:              1.0,
			ReplayOnErrorSampleRate: invalidRate,
		}
		if err := badErrorReplay.Validate(); err == nil {
			t.Fatalf("expected Validate to reject ReplayOnErrorSampleRate=%v", invalidRate)
		}
	}

	validReplay := cfg
	validReplay.ErrorTracking = &sitepub.ErrorTrackingConfig{
		DSN:                     "https://key@sentry.example.com/1",
		SampleRate:              1.0,
		ReplaySessionSampleRate: 0.1,
		ReplayOnErrorSampleRate: 1.0,
		Tunnel:                  "/_/t",
	}
	if err := validReplay.Validate(); err != nil {
		t.Fatalf("Validate with valid ErrorTracking replay rates and relative tunnel failed: %v", err)
	}

	validHTTPSTunnel := cfg
	validHTTPSTunnel.ErrorTracking = &sitepub.ErrorTrackingConfig{
		DSN:        "https://key@sentry.example.com/1",
		SampleRate: 1.0,
		Tunnel:     "https://tunnel.example.com/envelope",
	}
	if err := validHTTPSTunnel.Validate(); err != nil {
		t.Fatalf("Validate with valid ErrorTracking https tunnel failed: %v", err)
	}

	for _, badTunnel := range []string{
		"//evil.example/t",
		`/\evil.example/t`,
		"http://remote.example/t",
		"javascript:alert(1)",
		"https://user:pass@t.example/x",
		"/_/t?a=1",
		"/_/t#frag",
		"/_/t bad",
	} {
		invalidTunnelCfg := cfg
		invalidTunnelCfg.ErrorTracking = &sitepub.ErrorTrackingConfig{
			DSN:        "https://key@sentry.example.com/1",
			SampleRate: 1.0,
			Tunnel:     badTunnel,
		}
		if err := invalidTunnelCfg.Validate(); err == nil {
			t.Fatalf("expected Validate to reject invalid ErrorTracking.Tunnel=%q", badTunnel)
		}
	}

	// Valid and invalid TenancyMode values (orthogonal admission booleans accept any combination).
	validModes := cfg
	validModes.TenancyMode = sitepub.TenancyModeSingle
	validModes.OpenSignup = false
	validModes.WaitlistEnabled = true
	validModes.AllowTeamInviteSignup = true
	if err := validModes.Validate(); err != nil {
		t.Fatalf("Validate with valid modes failed: %v", err)
	}
	badTenancy := cfg
	badTenancy.TenancyMode = "invalid_tenancy"
	if err := badTenancy.Validate(); err == nil {
		t.Fatal("expected Validate to reject invalid TenancyMode")
	}
}
