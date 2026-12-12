package site_test

import (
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

	// Invalid ErrorTracking SampleRate fails validation.
	badSampleRate := cfg
	badSampleRate.ErrorTracking = &sitepub.ErrorTrackingConfig{
		DSN:        "https://key@sentry.example.com/1",
		SampleRate: 1.5,
	}
	if err := badSampleRate.Validate(); err == nil {
		t.Fatal("expected Validate to reject SampleRate > 1")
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
