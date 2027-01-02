// Package site implements the standalone edge capability discovery domain serving SiteService.GetSiteMeta.
package site

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	// DefaultEdition is the standalone open-source edition identifier advertised by DefaultConfig.
	DefaultEdition           = "oss"
	maxOAuthDisplayNameRunes = 64
)

// Config configures static deployment metadata served by SiteService.GetSiteMeta.
type Config struct {
	// Edition identifies the deployment distribution (defaults to DefaultEdition).
	Edition string `json:"edition"`
	// Version is the build version of the running server.
	Version string `json:"version,omitzero"`
	// CellID optionally identifies the regional deployment cell; empty is valid in standalone OSS mode.
	CellID string `json:"cell_id,omitzero"`
	// DefaultLocale is the canonical default BCP-47 locale tag (defaults to en-US).
	DefaultLocale string `json:"default_locale"`
	// SupportedLocales lists all supported BCP-47 locale tags (defaults to [en-US, zh-CN]).
	SupportedLocales []string `json:"supported_locales"`
	// OpenSignup sets the static fallback open-signup switch when no dynamic resolver is injected.
	OpenSignup bool `json:"open_signup,omitzero"`
	// WaitlistEnabled sets the static fallback waitlist switch when no dynamic resolver is injected.
	WaitlistEnabled bool `json:"waitlist_enabled,omitzero"`
	// AllowTenantInviteSignup sets the static fallback tenant-invite signup switch when no dynamic resolver is injected.
	AllowTenantInviteSignup bool `json:"allow_tenant_invite_signup,omitzero"`
	// AuthMethods lists the advertised authentication methods (empty remains empty; never fabricated).
	AuthMethods []string `json:"auth_methods"`
	// Features lists static capability feature identifiers merged with module-contributed features.
	Features []string `json:"features,omitzero"`
	// TenancyMode advertises whether the deployment runs in single-tenant or multi-tenant topology.
	TenancyMode sitepub.TenancyMode `json:"tenancy_mode,omitzero"`
	// RequireSignupConfirmation advertises whether new OAuth and email OTP signups pause for pre-signup confirmation.
	RequireSignupConfirmation bool `json:"require_signup_confirmation,omitzero"`
	// RequiredLegalDocuments lists server-required legal agreements advertised during signup.
	RequiredLegalDocuments []sitepub.LegalDocument `json:"required_legal_documents,omitzero"`
	// OAuthProviderDisplayNames maps normalized OAuth/OIDC provider names to optional custom UI display labels.
	OAuthProviderDisplayNames map[string]string `json:"oauth_provider_display_names,omitzero"`
	// PrimaryAuthMethod identifies the configured preferred primary customer authentication method, or empty when unspecified.
	PrimaryAuthMethod string `json:"primary_auth_method,omitzero"`
	// WebAuthnRPID advertises the WebAuthn Relying Party identifier when passkeys are enabled.
	WebAuthnRPID string `json:"webauthn_rp_id,omitzero"`
	// ErrorTracking configures optional public client-side error tracking settings.
	ErrorTracking *sitepub.ErrorTrackingConfig `json:"error_tracking,omitempty"`
}

// DefaultConfig returns production-safe standalone OSS defaults for the site domain.
func DefaultConfig() Config {
	return Config{
		Edition:          DefaultEdition,
		DefaultLocale:    i18n.LocaleEnUS,
		SupportedLocales: []string{i18n.LocaleEnUS, i18n.LocaleZhCN},
	}
}

// Validate enforces site metadata invariants while keeping CellID optional in standalone OSS mode.
func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.Edition) == "" {
		errs = append(errs, errors.New("site: edition is required"))
	}
	if cellID := strings.TrimSpace(c.CellID); cellID != "" && hasWhitespaceOrControl(cellID) {
		errs = append(errs, fmt.Errorf("site: invalid cell_id %q", c.CellID))
	}
	defaultLocale := strings.TrimSpace(c.DefaultLocale)
	if defaultLocale == "" {
		errs = append(errs, errors.New("site: default_locale is required"))
	} else if len(c.SupportedLocales) > 0 && !containsFoldTrimmed(c.SupportedLocales, defaultLocale) {
		errs = append(errs, fmt.Errorf("site: default_locale %q must be present in supported_locales", c.DefaultLocale))
	}
	if c.TenancyMode != "" && !c.TenancyMode.Valid() {
		errs = append(errs, fmt.Errorf("site: invalid tenancy_mode %q", c.TenancyMode))
	}
	errs = append(errs, validateOAuthProviderDisplayNames(c.OAuthProviderDisplayNames)...)
	if method := strings.TrimSpace(c.PrimaryAuthMethod); method != "" && hasWhitespaceOrControl(method) {
		errs = append(errs, fmt.Errorf("site: invalid primary_auth_method %q", c.PrimaryAuthMethod))
	}
	if rpID := strings.TrimSpace(c.WebAuthnRPID); rpID != "" && hasWhitespaceOrControl(rpID) {
		errs = append(errs, fmt.Errorf("site: invalid webauthn_rp_id %q", c.WebAuthnRPID))
	}
	errs = append(errs, validateErrorTracking(c.ErrorTracking)...)
	return errors.Join(errs...)
}

func validateErrorTracking(cfg *sitepub.ErrorTrackingConfig) []error {
	if cfg == nil {
		return nil
	}
	var errs []error
	if !isValidSampleRate(cfg.SampleRate) {
		errs = append(errs, errors.New("site: error_tracking.sample_rate must be between 0 and 1"))
	}
	if !isValidSampleRate(cfg.ReplaySessionSampleRate) {
		errs = append(errs, errors.New("site: error_tracking.replay_session_sample_rate must be between 0 and 1"))
	}
	if !isValidSampleRate(cfg.ReplayOnErrorSampleRate) {
		errs = append(errs, errors.New("site: error_tracking.replay_on_error_sample_rate must be between 0 and 1"))
	}
	if err := telemetry.ValidateSentryTunnel(cfg.Tunnel); err != nil {
		errs = append(errs, fmt.Errorf("site: invalid error_tracking.tunnel: %w", err))
	}
	return errs
}

func validateOAuthProviderDisplayNames(names map[string]string) []error {
	var errs []error
	for _, rawKey := range slices.Sorted(maps.Keys(names)) {
		key := strings.TrimSpace(rawKey)
		if key == "" || hasWhitespaceOrControl(key) {
			errs = append(errs, fmt.Errorf("site: invalid oauth_provider_display_names key %q", rawKey))
		}
		label := strings.TrimSpace(names[rawKey])
		if utf8.RuneCountInString(label) > maxOAuthDisplayNameRunes {
			errs = append(errs, fmt.Errorf("site: oauth_provider_display_names[%q] must be at most %d characters", rawKey, maxOAuthDisplayNameRunes))
		}
		if hasControlChar(label) {
			errs = append(errs, fmt.Errorf("site: oauth_provider_display_names[%q] must not contain control characters", rawKey))
		}
	}
	return errs
}

func isValidSampleRate(rate float64) bool {
	return !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate >= 0 && rate <= 1
}

func hasWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func containsFoldTrimmed(list []string, target string) bool {
	return slices.ContainsFunc(list, func(item string) bool {
		return strings.EqualFold(strings.TrimSpace(item), target)
	})
}
