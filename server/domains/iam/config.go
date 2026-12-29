// Package iam implements identity, tenant isolation, and role-based membership management.
package iam

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/webauthn"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

const (
	defaultPublicBaseURL         = "http://localhost:18080"
	defaultFrontendBaseURL       = "http://localhost:3000"
	defaultSessionIdleTTLHours   = shared.DefaultSessionIdleTTLHours
	defaultSessionMaxTTLHours    = shared.DefaultSessionMaxTTLHours
	maxSessionMaxTTLHours        = 8760
	defaultOTPTTLMinutes         = 10
	maxOTPTTLMinutes             = 60
	defaultOTPMaxAttempts        = 5
	defaultPATExpiryDays         = shared.DefaultPATExpiryDays
	maxPATTTLDays                = 365
	defaultTenantDeleteGraceDays = 7
	maxTenantDeleteGraceDays     = 90
	defaultDisplayBrandName      = "Memoh"
	defaultStepUpWindowMinutes   = 5
	maxStepUpWindowMinutes       = 60
	maxInvitationTTLHours        = 720
	maxOAuthStateTTLMinutes      = 60
	maxEmailChangeTTLMinutes     = 120
	maxFactorChallengeTTLMinutes = 30
	maxFirstFactorWindowMinutes  = 60
	maxSecurityAlertTTLHours     = 168
	maxDeviceCodeTTLMinutes      = 60
	maxDevicePollIntervalSeconds = 60
	maxPATMaxRotationGraceHours  = 168

	minRateLimitWindow           = 10 * time.Second
	maxRateLimitWindow           = 24 * time.Hour
	minDevicePollRateLimitWindow = 10 * time.Second
	maxDevicePollRateLimitWindow = time.Hour
	defaultCleanupInterval       = time.Hour
	minCleanupInterval           = time.Minute
	maxCleanupInterval           = 24 * time.Hour
	defaultCleanupTimeout        = 30 * time.Second
	minCleanupTimeout            = 5 * time.Second
	maxCleanupTimeout            = 10 * time.Minute
	defaultCleanupBatchLimit     = 2000
	maxCleanupBatchLimit         = 50000
	defaultPurgeSweeperInterval  = 15 * time.Minute
	minPurgeSweeperInterval      = time.Minute
	maxPurgeSweeperInterval      = 24 * time.Hour

	minOTPPepperLen               = 16
	minTOTPEncryptionKeyLen       = 32
	defaultTOTPKeyID              = "v1"
	defaultSignupTicketTTLMinutes = shared.DefaultSignupTicketTTLMinutes
	maxSignupTicketTTLMinutes     = 60
	maxLegalDocVersionLen         = 64
	maxLegalDocURLLen             = 512
	maxWebAuthnRORLabels          = 5
	minutesPerHour                = 60
)

var (
	legalDocTypePattern   = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)
	authMethodSlugPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
)

// RoutesConfig defines external client redirect paths and backend callback routes rendered into links.
type RoutesConfig struct {
	LoginPath              string `json:"login_path" doc:"Frontend relative path for customer sign-in redirects"`
	LoginMagicPath         string `json:"login_magic_path,omitzero" doc:"Frontend relative path handling email magic link sign-in links"`
	MFAPath                string `json:"mfa_path" doc:"Frontend relative path for second-factor MFA challenge redirects"`
	SignupCompletePath     string `json:"signup_complete_path,omitzero" doc:"Frontend relative path for pre-signup consent and account confirmation redirects"`
	DeviceVerifyPath       string `json:"device_verify_path" doc:"Frontend relative path for RFC 8628 CLI device authorization verification"`
	TenantInvitePathPrefix string `json:"tenant_invite_path_prefix" doc:"Frontend relative path prefix prepended to tenant invitation tokens in email links"`
	EmailChangeCancelPath  string `json:"email_change_cancel_path" doc:"Public backend relative path handling emergency email change cancellation links"`
	EmailChangeResultPath  string `json:"email_change_result_path" doc:"Frontend relative path displaying email change cancellation status"`
}

// WebAuthnConfig defines the relying party, permitted browser origins, and algorithm policy.
type WebAuthnConfig struct {
	RPID             string   `json:"rp_id" doc:"WebAuthn relying party identifier (effective domain without scheme or port)"`
	RPDisplayName    string   `json:"rp_display_name" doc:"Human-readable relying party name displayed in browser passkey prompts"`
	RPOrigins        []string `json:"rp_origins" doc:"Allowed browser origins permitted to complete WebAuthn passkey ceremonies"`
	RelatedOrigins   []string `json:"related_origins,omitzero" doc:"Optional cross-domain origins published at /.well-known/webauthn for WebAuthn Related Origin Requests (at most 5 unique registrable domain labels)"`
	AllowLegacyES256 *bool    `json:"allow_legacy_es256,omitempty" doc:"Whether to append legacy ES256 (-7) at the end of WebAuthn pubKeyCredParams for older authenticators (defaults to true; set false to enforce PQC/CNSA 2.0-only algorithms)"`
}

// SingleTenantConfig configures default tenant naming for single-tenant first-run setup.
type SingleTenantConfig struct {
	DefaultTenantName string `json:"default_tenant_name,omitzero" doc:"Display name for the unique default tenant created during single-tenant first-run setup (defaults to Memoh)"`
	DefaultTenantSlug string `json:"default_tenant_slug,omitzero" doc:"URL-safe slug for the unique default tenant created during single-tenant first-run setup (defaults to default)"`
}

// TenancyConfig controls whether the deployment runs as a single shared default tenant or multiple isolated tenants.
type TenancyConfig struct {
	Mode         public.TenancyMode `json:"mode" schema:"enum=single_tenant|multi_tenant" doc:"Tenant topology mode: single_tenant (one shared default tenant) or multi_tenant"`
	SingleTenant SingleTenantConfig `json:"single_tenant,omitzero" doc:"Default tenant naming applied during single-tenant first-run setup"`
}

// AdmissionConfig configures customer signup admission switches for self-hosted deployments.
type AdmissionConfig struct {
	OpenSignup              bool `json:"open_signup" doc:"Whether anyone with a verified identity may sign up without an invitation"`
	AllowTenantInviteSignup bool `json:"allow_tenant_invite_signup" doc:"Whether a valid pending tenant invitation permits creating a new customer identity when open_signup is false"`
}

// LegalDocumentConfig defines one server-required legal agreement shown during pre-signup consent.
type LegalDocumentConfig struct {
	Type    string `json:"type" doc:"Canonical snake_case legal document identifier (for example terms_of_service, acceptable_use_policy, privacy_policy)"`
	Version string `json:"version" doc:"Exact document version string recorded upon user acceptance (1 to 64 printable characters)"`
	URL     string `json:"url" doc:"Validated relative path or HTTPS URL where prospective users can read the agreement"`
}

// SignupConfig configures optional pre-signup confirmation and Clickwrap legal consent requirements.
type SignupConfig struct {
	RequireSignupConfirmation bool                  `json:"require_signup_confirmation,omitzero" doc:"Whether new OAuth and email OTP signups pause for explicit confirmation before provisioning a user and tenant"`
	RequiredLegalDocuments    []LegalDocumentConfig `json:"required_legal_documents,omitzero" doc:"Server-required legal documents that prospective users must explicitly accept before account creation"`
}

// LocalPasswordConfig configures optional customer email+password authentication backed by Argon2id.
type LocalPasswordConfig struct {
	Enabled   bool `json:"enabled" doc:"Whether customer email+password registration, login, and password step-up are enabled"`
	MinLength int  `json:"min_length,omitzero" doc:"Minimum accepted local password length in Unicode runes (defaults to 12; minimum 8)"`
	MaxLength int  `json:"max_length,omitzero" doc:"Maximum accepted local password length in Unicode runes (defaults to 128; maximum 1024)"`
}

// ValidateOptions configures deployment-scoped policy inputs for IAM startup validation.
type ValidateOptions struct {
	// IsDev indicates a local development or test environment (relaxes weak-secret checks only).
	IsDev bool
	// AllowPrivateHTTP permits plain HTTP URLs on non-loopback private/LAN hosts (security.transport_mode=private_network).
	// Never relaxes weak-secret rejection.
	AllowPrivateHTTP bool
	// EmailOTPEnabled indicates whether an outbound mailer is wired for email OTP and email change delivery.
	// When false, otp_pepper is optional (still validated for minimum length and non-dev entropy if explicitly provided).
	EmailOTPEnabled bool
	// RequirePrimaryAuthMethod fails fast when zero primary customer sign-in/registration methods are enabled
	// (no email OTP, no local password, and no customer OAuth/OIDC provider).
	RequirePrimaryAuthMethod bool
}

// Config defines startup-validated settings for the IAM domain (maps to the "iam:" YAML section).
type Config struct {
	PublicBaseURL             string                   `json:"public_base_url"`
	FrontendBaseURL           string                   `json:"frontend_base_url"`
	Tenancy                   TenancyConfig            `json:"tenancy,omitzero" doc:"Tenant topology mode (single_tenant or multi_tenant) and single-tenant default tenant settings"`
	PrimaryAuthMethod         string                   `json:"primary_auth_method,omitzero" doc:"Optional preferred customer authentication method promoted as the primary sign-in path (must match an enabled method such as email_otp, password, passkey, or oauth_google)"`
	LocalPassword             LocalPasswordConfig      `json:"local_password,omitzero" doc:"Optional customer local email+password authentication settings (Argon2id)"`
	OAuth                     CustomerOAuthConfig      `json:"oauth,omitzero"`
	SessionCookieName         string                   `json:"session_cookie_name"`
	SessionIdleTTLHours       int                      `json:"session_idle_ttl_hours,omitzero" doc:"Idle timeout in hours for customer browser sessions with bounded sliding renewal (1 to session_max_ttl_hours; defaults to 168)"`
	SessionMaxTTLHours        int                      `json:"session_max_ttl_hours,omitzero" doc:"Absolute maximum lifetime in hours for customer browser sessions regardless of activity (session_idle_ttl_hours to 8760; defaults to 720)"`
	MaxTenantsPerUser         int                      `json:"max_tenants_per_user,omitzero" doc:"Optional maximum owned active tenants per user (0 means unlimited)"`
	CredentialEnvironment     string                   `json:"credential_environment,omitzero" doc:"Active credential environment enforced for PAT and Tenant API key issuance/resolution (defaults to live)"`
	Admission                 AdmissionConfig          `json:"admission,omitzero" doc:"Customer signup admission switches (open_signup, allow_tenant_invite_signup)"`
	Signup                    SignupConfig             `json:"signup,omitzero" doc:"Optional pre-signup confirmation ceremony and required legal agreement configuration"`
	OTPPepper                 config.Secret            `json:"otp_pepper" doc:"Required to enable email OTP; provision a secret shared by API replicas"`
	OTPTTLMinutes             int                      `json:"otp_ttl_minutes,omitzero" doc:"Lifetime in minutes of email OTP and magic link challenges (1 to 60; defaults to 10)"`
	OTPMaxAttempts            int32                    `json:"otp_max_attempts"`
	DefaultPATExpiryDays      int                      `json:"pat_default_ttl_days,omitzero" doc:"Default lifetime in days for newly issued Personal Access Tokens (1 to pat_max_ttl_days; defaults to 90)"`
	MaxPATExpiryDays          int                      `json:"pat_max_ttl_days,omitzero" doc:"Maximum allowed lifetime in days for Personal Access Tokens (pat_default_ttl_days to 365; defaults to 365)"`
	TenantDeleteGraceDays     int                      `json:"tenant_deletion_grace_days,omitzero" doc:"Grace period in days before a scheduled tenant deletion is permanently purged (1 to 90; defaults to 7)"`
	WebAuthn                  WebAuthnConfig           `json:"webauthn"`
	TOTPIssuer                string                   `json:"totp_issuer"`
	TOTPEncryptionKey         config.Secret            `json:"totp_encryption_key" doc:"32+ char secret key used to derive AES-256-GCM key for TOTP secrets at rest"`
	TOTPKeyID                 string                   `json:"totp_key_id,omitzero" doc:"Active key identifier (kid) for TOTP secret AEAD encryption (defaults to v1)"`
	PreviousTOTPKeys          map[string]config.Secret `json:"previous_totp_keys,omitzero" doc:"Optional prior TOTP encryption secrets keyed by kid for zero-downtime key rotation"`
	StepUpWindowMinutes       int                      `json:"step_up_window_minutes,omitzero" doc:"Freshness window in minutes after step-up reauthentication for sensitive account mutations (1 to 60 and <= session_idle_ttl_hours*60; defaults to 5)"`
	DefaultPersonalTenantName string                   `json:"default_personal_tenant_name" doc:"Fallback display name for an initial personal team when neither user display name nor email local part is available (defaults to Personal Team)"`
	DefaultCLIClientName      string                   `json:"default_cli_client_name"`
	DefaultPasskeyNickname    string                   `json:"default_passkey_nickname"`
	InvitationTTLHours        int                      `json:"invitation_ttl_hours,omitzero" doc:"Lifetime in hours of pending tenant membership invitations (1 to 720; defaults to 168)"`
	OAuthStateTTLMinutes      int                      `json:"oauth_state_ttl_minutes,omitzero" doc:"Lifetime in minutes of OAuth state, browser ceremony cookies, and Google One Tap nonces (1 to 60; defaults to 10)"`
	EmailChangeTTLMinutes     int                      `json:"email_change_ttl_minutes,omitzero" doc:"Lifetime in minutes of pending email change verification requests (1 to 120; defaults to 20)"`
	FactorChallengeTTLMinutes int                      `json:"factor_challenge_ttl_minutes,omitzero" doc:"Lifetime in minutes of WebAuthn and MFA factor challenges (1 to 30; defaults to 5)"`
	FirstFactorWindowMinutes  int                      `json:"first_factor_window_minutes,omitzero" doc:"Session recency window in minutes allowing first strong-factor enrollment without step-up (1 to 60; defaults to 15)"`
	SignupTicketTTLMinutes    int                      `json:"signup_ticket_ttl_minutes,omitzero" doc:"Lifetime in minutes of short-lived pre-signup confirmation tickets (1 to 60; defaults to 15)"`
	SecurityAlertTTLHours     int                      `json:"security_alert_ttl_hours,omitzero" doc:"Lifetime in hours of direct security alert email delivery jobs (1 to 168; defaults to 24)"`
	DeviceCodeTTLMinutes      int                      `json:"device_code_ttl_minutes,omitzero" doc:"Lifetime in minutes of RFC 8628 CLI device authorization grants (1 to 60; defaults to 10)"`
	DevicePollIntervalSeconds int32                    `json:"device_poll_interval_seconds,omitzero" doc:"Minimum polling interval in seconds for RFC 8628 CLI device token polling (1 to 60; defaults to 5)"`
	PATRotationGraceMinutes   *int                     `json:"pat_rotation_grace_minutes,omitempty" doc:"Default overlap minutes after PAT/API key rotation (0 = immediate cutover; omit to default to 5)"`
	PATMaxRotationGraceHours  int                      `json:"pat_max_rotation_grace_hours,omitzero" doc:"Maximum allowed overlap window in hours during PAT or Tenant API key rotation (1 to 168; defaults to 24)"`
	PublicRateLimitPerIP      int64                    `json:"public_rate_limit_per_ip"`
	PublicRateLimitPerEmail   int64                    `json:"public_rate_limit_per_email"`
	AuthActionRateLimit       int64                    `json:"auth_action_rate_limit"`
	InviteRateLimit           int64                    `json:"invite_rate_limit"`
	RateLimitWindow           time.Duration            `json:"rate_limit_window,omitzero" doc:"Rolling rate-limit window applied to IAM public, auth-action, and invitation buckets (10s to 24h; defaults to 10m)"`
	DevicePollRateLimitWindow time.Duration            `json:"device_poll_rate_limit_window,omitzero" doc:"Rolling rate-limit window applied to RFC 8628 device token polling buckets (10s to 1h; defaults to 1m)"`
	CleanupInterval           time.Duration            `json:"cleanup_interval,omitzero" doc:"Interval between periodic expired IAM operational artifact cleanup runs (1m to 24h; defaults to 1h)"`
	CleanupTimeout            time.Duration            `json:"cleanup_timeout,omitzero" doc:"Per-run timeout for periodic expired IAM operational artifact cleanup (5s to 10m; defaults to 30s)"`
	CleanupBatchLimit         int                      `json:"cleanup_batch_limit,omitzero" doc:"Maximum expired rows deleted per batch during periodic IAM cleanup (1 to 50000; defaults to 2000)"`
	PurgeSweeperInterval      time.Duration            `json:"purge_sweeper_interval,omitzero" doc:"Interval between periodic recovery sweeper scans for overdue pending-deletion tenants (1m to 24h; defaults to 15m)"`
	Routes                    RoutesConfig             `json:"routes"`
	OutboundHTTP              httpclient.Config        `json:"outbound_http"`
	AvatarStorage             storage.StoreConfig      `json:"avatar_storage,omitzero" doc:"Optional dedicated object storage (local filesystem or S3-compatible bucket) and optional CDN public_base_url for user and tenant avatars (omitting or driver=none disables avatar upload)"`
}

// AvatarStorageConfigured reports whether AvatarStorage selects an active driver or carries driver or public_base_url settings.
func (c Config) AvatarStorageConfigured() bool {
	return c.AvatarStorage.IsConfigured()
}

// Policy converts static AdmissionConfig switches into a runtime public.AdmissionPolicy snapshot.
func (a AdmissionConfig) Policy() public.AdmissionPolicy {
	return public.AdmissionPolicy{
		OpenSignup:              a.OpenSignup,
		AllowTenantInviteSignup: a.AllowTenantInviteSignup,
	}
}

// LegalDocuments converts static RequiredLegalDocuments config into normalized public.LegalDocument entries.
func (s SignupConfig) LegalDocuments() []public.LegalDocument {
	if len(s.RequiredLegalDocuments) == 0 {
		return nil
	}
	out := make([]public.LegalDocument, 0, len(s.RequiredLegalDocuments))
	for _, doc := range s.RequiredLegalDocuments {
		out = append(out, public.LegalDocument{
			Type:    strings.TrimSpace(doc.Type),
			Version: strings.TrimSpace(doc.Version),
			URL:     strings.TrimSpace(doc.URL),
		})
	}
	return out
}

// Enabled reports whether a WebAuthn relying party is configured.
func (w WebAuthnConfig) Enabled() bool {
	return w.RPID != "" || w.RPDisplayName != "" || len(w.RPOrigins) > 0
}

// CustomerAuthMethods derives the deterministic list of enabled standalone customer sign-in methods
// declared statically in c (local password, passkey, and ordered oauth_<provider> entries).
func (c Config) CustomerAuthMethods() []string {
	var oauthProviders []string
	if c.OAuth.Apple.Enabled {
		oauthProviders = append(oauthProviders, "apple")
	}
	if c.OAuth.GitHub.Enabled {
		oauthProviders = append(oauthProviders, "github")
	}
	if c.OAuth.Google.Enabled {
		oauthProviders = append(oauthProviders, "google")
	}
	if c.OAuth.OIDC.Enabled {
		oauthProviders = append(oauthProviders, "oidc")
	}
	ordered := OrderOAuthProviders(oauthProviders, c.OAuth.DisplayOrder)
	methods := make([]string, 0, 2+len(ordered))
	if c.LocalPassword.Enabled {
		methods = append(methods, metrics.AuthnMethodPassword)
	}
	if c.WebAuthn.Enabled() {
		methods = append(methods, metrics.AuthnMethodPasskey)
	}
	for _, name := range ordered {
		methods = append(methods, metrics.AuthnMethodOAuthPrefix+name)
	}
	return methods
}

// CustomerOAuthProviderDisplayNames returns optional custom display labels declared statically in c.
func (c Config) CustomerOAuthProviderDisplayNames() map[string]string {
	if !c.OAuth.OIDC.Enabled {
		return nil
	}
	label := strings.TrimSpace(c.OAuth.OIDC.DisplayName)
	if label == "" {
		return nil
	}
	return map[string]string{"oidc": label}
}

func (w WebAuthnConfig) enabled() bool {
	return w.Enabled()
}

func (w WebAuthnConfig) allowLegacyES256() bool {
	if w.AllowLegacyES256 == nil {
		return true
	}
	return *w.AllowLegacyES256
}

func (w WebAuthnConfig) normalizedRelatedOrigins() []string {
	if len(w.RelatedOrigins) == 0 {
		return nil
	}
	out := make([]string, 0, len(w.RelatedOrigins))
	seen := make(map[string]struct{}, len(w.RelatedOrigins))
	for _, raw := range w.RelatedOrigins {
		origin, ok := canonicalOrigin(raw)
		if !ok {
			continue
		}
		if _, dup := seen[origin]; dup {
			continue
		}
		seen[origin] = struct{}{}
		out = append(out, origin)
	}
	return out
}

func (w WebAuthnConfig) effectiveRPOrigins() []string {
	related := w.normalizedRelatedOrigins()
	if len(related) == 0 {
		return w.RPOrigins
	}
	out := make([]string, 0, len(w.RPOrigins)+len(related))
	seen := make(map[string]struct{}, len(w.RPOrigins)+len(related))
	for _, raw := range w.RPOrigins {
		key := strings.TrimSpace(raw)
		if canonical, ok := canonicalOrigin(raw); ok {
			key = canonical
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, raw)
	}
	for _, origin := range related {
		if _, dup := seen[origin]; dup {
			continue
		}
		seen[origin] = struct{}{}
		out = append(out, origin)
	}
	return out
}

func canonicalOrigin(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil {
		return "", false
	}
	if u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), true
}

func relatedOriginLabel(host string) string {
	lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if etld1, err := publicsuffix.EffectiveTLDPlusOne(lower); err == nil && etld1 != "" {
		label, _, _ := strings.Cut(etld1, ".")
		return label
	}
	return lower
}

func defaultAdmissionConfig() AdmissionConfig {
	return AdmissionConfig{
		OpenSignup:              false,
		AllowTenantInviteSignup: true,
	}
}

func defaultRoutesConfig() RoutesConfig {
	return RoutesConfig{
		LoginPath:              shared.DefaultLoginPath,
		LoginMagicPath:         shared.DefaultLoginMagicPath,
		MFAPath:                shared.DefaultMFAPath,
		SignupCompletePath:     shared.DefaultSignupCompletePath,
		DeviceVerifyPath:       shared.DefaultDeviceVerifyPath,
		TenantInvitePathPrefix: shared.DefaultTenantInvitePathPrefix,
		EmailChangeCancelPath:  public.EmailChangeCancelPath,
		EmailChangeResultPath:  shared.DefaultEmailChangeResultPath,
	}
}

func defaultString(dst *string, fallback string) {
	if strings.TrimSpace(*dst) == "" {
		*dst = fallback
	}
}

func defaultZero[T comparable](dst *T, fallback T) {
	var zero T
	if *dst == zero {
		*dst = fallback
	}
}

func (r RoutesConfig) withDefaults() RoutesConfig {
	d := defaultRoutesConfig()
	defaultString(&r.LoginPath, d.LoginPath)
	defaultString(&r.LoginMagicPath, d.LoginMagicPath)
	defaultString(&r.MFAPath, d.MFAPath)
	defaultString(&r.SignupCompletePath, d.SignupCompletePath)
	defaultString(&r.DeviceVerifyPath, d.DeviceVerifyPath)
	defaultString(&r.TenantInvitePathPrefix, d.TenantInvitePathPrefix)
	defaultString(&r.EmailChangeCancelPath, d.EmailChangeCancelPath)
	defaultString(&r.EmailChangeResultPath, d.EmailChangeResultPath)
	return r
}

func validateRoutePath(name, p string) error {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "://") {
		return fmt.Errorf("iam: routes.%s must be a relative path starting with '/'", name)
	}
	return nil
}

// DefaultConfig returns OWASP-hardened session and IAM operational defaults.
func DefaultConfig() Config {
	return Config{
		PublicBaseURL:             defaultPublicBaseURL,
		FrontendBaseURL:           defaultFrontendBaseURL,
		Tenancy:                   defaultTenancyConfig(),
		LocalPassword:             defaultLocalPasswordConfig(),
		OAuth:                     defaultCustomerOAuth(),
		SessionCookieName:         public.HostSessionCookieName,
		SessionIdleTTLHours:       defaultSessionIdleTTLHours,
		SessionMaxTTLHours:        defaultSessionMaxTTLHours,
		MaxTenantsPerUser:         0,
		CredentialEnvironment:     public.EnvLive,
		Admission:                 defaultAdmissionConfig(),
		OTPPepper:                 config.NewSecret(""),
		OTPTTLMinutes:             defaultOTPTTLMinutes,
		OTPMaxAttempts:            defaultOTPMaxAttempts,
		DefaultPATExpiryDays:      defaultPATExpiryDays,
		MaxPATExpiryDays:          maxPATTTLDays,
		TenantDeleteGraceDays:     defaultTenantDeleteGraceDays,
		WebAuthn:                  WebAuthnConfig{AllowLegacyES256: new(true)},
		TOTPIssuer:                defaultDisplayBrandName,
		TOTPEncryptionKey:         config.NewSecret(""),
		TOTPKeyID:                 defaultTOTPKeyID,
		StepUpWindowMinutes:       defaultStepUpWindowMinutes,
		DefaultPersonalTenantName: shared.DefaultPersonalTenantName,
		DefaultCLIClientName:      shared.DefaultCLIClientName,
		DefaultPasskeyNickname:    shared.DefaultPasskeyNickname,
		InvitationTTLHours:        shared.DefaultInvitationTTLHours,
		OAuthStateTTLMinutes:      shared.DefaultOAuthStateTTLMinutes,
		EmailChangeTTLMinutes:     shared.DefaultEmailChangeTTLMinutes,
		FactorChallengeTTLMinutes: shared.DefaultFactorChallengeTTLMinutes,
		FirstFactorWindowMinutes:  shared.DefaultFirstFactorWindowMinutes,
		SignupTicketTTLMinutes:    defaultSignupTicketTTLMinutes,
		SecurityAlertTTLHours:     shared.DefaultSecurityAlertTTLHours,
		DeviceCodeTTLMinutes:      shared.DefaultDeviceCodeTTLMinutes,
		DevicePollIntervalSeconds: shared.DefaultDevicePollIntervalSeconds,
		PATRotationGraceMinutes:   new(shared.DefaultPATRotationGraceMinutes),
		PATMaxRotationGraceHours:  shared.DefaultPATMaxRotationGraceHours,
		PublicRateLimitPerIP:      shared.DefaultPublicRateLimitPerIP,
		PublicRateLimitPerEmail:   shared.DefaultPublicRateLimitPerEmail,
		AuthActionRateLimit:       shared.DefaultAuthActionRateLimit,
		InviteRateLimit:           shared.DefaultInviteRateLimit,
		RateLimitWindow:           shared.DefaultRateLimitWindow,
		DevicePollRateLimitWindow: shared.DefaultDevicePollRateLimitWindow,
		CleanupInterval:           defaultCleanupInterval,
		CleanupTimeout:            defaultCleanupTimeout,
		CleanupBatchLimit:         defaultCleanupBatchLimit,
		PurgeSweeperInterval:      defaultPurgeSweeperInterval,
		Routes:                    defaultRoutesConfig(),
		OutboundHTTP:              httpclient.DefaultTrustedConfig(),
		AvatarStorage:             storage.DefaultStoreConfig(),
	}
}

func defaultTenancyConfig() TenancyConfig {
	return TenancyConfig{
		Mode: public.TenancyModeSingle,
		SingleTenant: SingleTenantConfig{
			DefaultTenantName: shared.DefaultSingleTenantName,
			DefaultTenantSlug: shared.DefaultSingleTenantSlug,
		},
	}
}

func defaultLocalPasswordConfig() LocalPasswordConfig {
	return LocalPasswordConfig{
		Enabled:   true,
		MinLength: domain.DefaultPasswordMinLength,
		MaxLength: domain.DefaultPasswordMaxLength,
	}
}

// Validate enforces IAM configuration invariants at startup (dev/permissive secret hygiene, email OTP optional).
func (c Config) Validate() error {
	return c.ValidateWithOptions(ValidateOptions{
		IsDev:           true,
		EmailOTPEnabled: false,
	})
}

// ValidateEnv enforces environment-aware secret hygiene in addition to Validate.
// In non-dev environments, empty or weak/dev-like TOTP encryption keys and any configured OTP pepper values are rejected.
func (c Config) ValidateEnv(isDev bool) error {
	return c.ValidateWithOptions(ValidateOptions{
		IsDev:           isDev,
		EmailOTPEnabled: false,
	})
}

// ValidateWithOptions enforces IAM startup invariants parameterized by orthogonal deployment planes and capabilities.
func (c Config) ValidateWithOptions(opts ValidateOptions) error {
	c = c.withOperationalDefaults()
	if err := c.validateCoreSettings(opts); err != nil {
		return err
	}
	if err := c.validateOperationalSettings(); err != nil {
		return err
	}
	if err := c.validateRoutesAndSecurity(opts); err != nil {
		return err
	}
	if err := c.validateSignupConfig(opts); err != nil {
		return err
	}
	if err := c.withFederationDefaults().validateFederation(opts); err != nil {
		return err
	}
	if !opts.IsDev {
		if err := c.validateNonDevSecrets(opts); err != nil {
			return err
		}
	}
	if opts.RequirePrimaryAuthMethod && !c.HasConfiguredPrimaryAuthMethod(opts.EmailOTPEnabled) {
		return errors.New("iam: at least one primary customer authentication method is required (enable local_password, configure a customer OAuth/OIDC provider, or wire an outbound mailer for email_otp)")
	}
	return nil
}

// HasConfiguredPrimaryAuthMethod reports whether at least one primary customer sign-in/registration method
// is configured in static config or via a wired outbound mailer (Passkeys alone cannot register the first user).
func (c Config) HasConfiguredPrimaryAuthMethod(emailOTPEnabled bool) bool {
	return emailOTPEnabled ||
		c.LocalPassword.Enabled ||
		c.OAuth.Google.Enabled ||
		c.OAuth.GitHub.Enabled ||
		c.OAuth.Apple.Enabled ||
		c.OAuth.OIDC.Enabled
}

func (c Config) validateNonDevSecrets(opts ValidateOptions) error {
	if opts.EmailOTPEnabled || !c.OTPPepper.IsEmpty() {
		if config.IsWeakDevSecret(c.OTPPepper.ExposeSecret()) {
			return errors.New("iam: otp_pepper must not be empty or use a dev/placeholder value in non-dev environments")
		}
	}
	if config.IsWeakDevSecret(c.TOTPEncryptionKey.ExposeSecret()) {
		return errors.New("iam: totp_encryption_key must not be empty or use a dev/placeholder value in non-dev environments")
	}
	for kid, prevSecret := range c.PreviousTOTPKeys {
		if config.IsWeakDevSecret(prevSecret.ExposeSecret()) {
			return fmt.Errorf("iam: previous_totp_keys[%q] must not be empty or use a dev/placeholder value in non-dev environments", kid)
		}
	}
	return nil
}

func (c Config) withOperationalDefaults() Config {
	d := DefaultConfig()
	defaultString(&c.Tenancy.SingleTenant.DefaultTenantName, d.Tenancy.SingleTenant.DefaultTenantName)
	defaultString(&c.Tenancy.SingleTenant.DefaultTenantSlug, d.Tenancy.SingleTenant.DefaultTenantSlug)
	defaultZero(&c.LocalPassword.MinLength, d.LocalPassword.MinLength)
	defaultZero(&c.LocalPassword.MaxLength, d.LocalPassword.MaxLength)
	defaultString(&c.DefaultPersonalTenantName, d.DefaultPersonalTenantName)
	defaultString(&c.DefaultCLIClientName, d.DefaultCLIClientName)
	defaultString(&c.DefaultPasskeyNickname, d.DefaultPasskeyNickname)
	defaultString(&c.CredentialEnvironment, d.CredentialEnvironment)
	defaultString(&c.TOTPKeyID, d.TOTPKeyID)
	c = c.applyOperationalTimingDefaults(d)
	// Preserve explicit 0 grace window; default only when nil.
	if c.PATRotationGraceMinutes == nil {
		c.PATRotationGraceMinutes = new(shared.DefaultPATRotationGraceMinutes)
	}
	if c.WebAuthn.AllowLegacyES256 == nil {
		c.WebAuthn.AllowLegacyES256 = new(true)
	}
	c.Routes = c.Routes.withDefaults()
	if c.OutboundHTTP == (httpclient.Config{}) {
		c.OutboundHTTP = d.OutboundHTTP
	}
	return c
}

func (c Config) applyOperationalTimingDefaults(d Config) Config {
	defaultZero(&c.SessionIdleTTLHours, d.SessionIdleTTLHours)
	defaultZero(&c.SessionMaxTTLHours, d.SessionMaxTTLHours)
	defaultZero(&c.OTPTTLMinutes, d.OTPTTLMinutes)
	defaultZero(&c.DefaultPATExpiryDays, d.DefaultPATExpiryDays)
	defaultZero(&c.MaxPATExpiryDays, d.MaxPATExpiryDays)
	defaultZero(&c.TenantDeleteGraceDays, d.TenantDeleteGraceDays)
	defaultZero(&c.StepUpWindowMinutes, d.StepUpWindowMinutes)
	defaultZero(&c.InvitationTTLHours, d.InvitationTTLHours)
	defaultZero(&c.OAuthStateTTLMinutes, d.OAuthStateTTLMinutes)
	defaultZero(&c.EmailChangeTTLMinutes, d.EmailChangeTTLMinutes)
	defaultZero(&c.FactorChallengeTTLMinutes, d.FactorChallengeTTLMinutes)
	defaultZero(&c.FirstFactorWindowMinutes, d.FirstFactorWindowMinutes)
	defaultZero(&c.SignupTicketTTLMinutes, d.SignupTicketTTLMinutes)
	defaultZero(&c.SecurityAlertTTLHours, d.SecurityAlertTTLHours)
	defaultZero(&c.DeviceCodeTTLMinutes, d.DeviceCodeTTLMinutes)
	defaultZero(&c.DevicePollIntervalSeconds, d.DevicePollIntervalSeconds)
	defaultZero(&c.PATMaxRotationGraceHours, d.PATMaxRotationGraceHours)
	defaultZero(&c.PublicRateLimitPerIP, d.PublicRateLimitPerIP)
	defaultZero(&c.PublicRateLimitPerEmail, d.PublicRateLimitPerEmail)
	defaultZero(&c.AuthActionRateLimit, d.AuthActionRateLimit)
	defaultZero(&c.InviteRateLimit, d.InviteRateLimit)
	defaultZero(&c.RateLimitWindow, d.RateLimitWindow)
	defaultZero(&c.DevicePollRateLimitWindow, d.DevicePollRateLimitWindow)
	defaultZero(&c.CleanupInterval, d.CleanupInterval)
	defaultZero(&c.CleanupTimeout, d.CleanupTimeout)
	defaultZero(&c.CleanupBatchLimit, d.CleanupBatchLimit)
	defaultZero(&c.PurgeSweeperInterval, d.PurgeSweeperInterval)
	return c
}

func (c Config) patRotationGraceMinutes() int {
	if c.PATRotationGraceMinutes == nil {
		return shared.DefaultPATRotationGraceMinutes
	}
	return *c.PATRotationGraceMinutes
}

func (c Config) validateCoreSettings(opts ValidateOptions) error {
	if strings.TrimSpace(c.SessionCookieName) == "" {
		return errors.New("iam: session_cookie_name is required")
	}
	if err := c.validateSessionAndPATTTLs(); err != nil {
		return err
	}
	if c.MaxTenantsPerUser < 0 {
		return errors.New("iam: max_tenants_per_user must be non-negative")
	}
	if err := c.validateTenancyAndPassword(); err != nil {
		return err
	}
	if !public.ValidEnvironment(strings.TrimSpace(c.CredentialEnvironment)) {
		return errors.New("iam: credential_environment is invalid")
	}
	if opts.EmailOTPEnabled || !c.OTPPepper.IsEmpty() {
		if len(strings.TrimSpace(c.OTPPepper.ExposeSecret())) < minOTPPepperLen {
			return errors.New("iam: otp_pepper must be at least 16 characters")
		}
	}
	if err := validateIntRange("otp_ttl_minutes", c.OTPTTLMinutes, 1, maxOTPTTLMinutes); err != nil {
		return err
	}
	if c.OTPMaxAttempts <= 0 {
		return errors.New("iam: otp_max_attempts must be positive")
	}
	return nil
}

func (c Config) validateSessionAndPATTTLs() error {
	if c.SessionIdleTTLHours < 1 || c.SessionMaxTTLHours < c.SessionIdleTTLHours || c.SessionMaxTTLHours > maxSessionMaxTTLHours {
		return fmt.Errorf("iam: session TTLs must satisfy 1 <= session_idle_ttl_hours <= session_max_ttl_hours <= %d", maxSessionMaxTTLHours)
	}
	if c.DefaultPATExpiryDays < 1 || c.MaxPATExpiryDays < c.DefaultPATExpiryDays || c.MaxPATExpiryDays > maxPATTTLDays {
		return fmt.Errorf("iam: PAT TTLs must satisfy 1 <= pat_default_ttl_days <= pat_max_ttl_days <= %d", maxPATTTLDays)
	}
	return nil
}

func (c Config) validateTenancyAndPassword() error {
	if !c.Tenancy.Mode.Valid() {
		return errors.New("iam: tenancy.mode must be single_tenant or multi_tenant")
	}
	if c.Tenancy.Mode == public.TenancyModeSingle {
		if c.MaxTenantsPerUser > 0 {
			return errors.New("iam: max_tenants_per_user must be 0 when tenancy.mode is single_tenant")
		}
		if _, err := domain.NormalizeSlug(c.Tenancy.SingleTenant.DefaultTenantSlug); err != nil {
			return fmt.Errorf("iam: tenancy.single_tenant.default_tenant_slug is invalid: %w", err)
		}
		if _, err := domain.ValidateDisplayName(c.Tenancy.SingleTenant.DefaultTenantName, "default_tenant_name"); err != nil {
			return errors.New("iam: tenancy.single_tenant.default_tenant_name must be 1 to 255 valid UTF-8 bytes without control characters")
		}
	}
	if _, err := domain.ValidateDisplayName(c.DefaultPersonalTenantName, "default_personal_tenant_name"); err != nil {
		return errors.New("iam: default_personal_tenant_name must be 1 to 255 valid UTF-8 bytes without control characters")
	}
	if c.LocalPassword.MinLength < domain.MinPasswordMinLength {
		return fmt.Errorf("iam: local_password.min_length must be at least %d", domain.MinPasswordMinLength)
	}
	if c.LocalPassword.MaxLength < c.LocalPassword.MinLength || c.LocalPassword.MaxLength > domain.MaxPasswordMaxLength {
		return fmt.Errorf("iam: local_password.max_length must satisfy min_length <= max_length <= %d", domain.MaxPasswordMaxLength)
	}
	if method := strings.TrimSpace(c.PrimaryAuthMethod); method != "" && !authMethodSlugPattern.MatchString(method) {
		return errors.New("iam: primary_auth_method must match ^[a-z][a-z0-9_-]{0,63}$")
	}
	return nil
}

func (c Config) validateOperationalSettings() error {
	for _, bound := range []struct {
		name   string
		val    int
		minVal int
		maxVal int
	}{
		{"tenant_deletion_grace_days", c.TenantDeleteGraceDays, 1, maxTenantDeleteGraceDays},
		{"step_up_window_minutes", c.StepUpWindowMinutes, 1, maxStepUpWindowMinutes},
		{"invitation_ttl_hours", c.InvitationTTLHours, 1, maxInvitationTTLHours},
		{"oauth_state_ttl_minutes", c.OAuthStateTTLMinutes, 1, maxOAuthStateTTLMinutes},
		{"email_change_ttl_minutes", c.EmailChangeTTLMinutes, 1, maxEmailChangeTTLMinutes},
		{"factor_challenge_ttl_minutes", c.FactorChallengeTTLMinutes, 1, maxFactorChallengeTTLMinutes},
		{"first_factor_window_minutes", c.FirstFactorWindowMinutes, 1, maxFirstFactorWindowMinutes},
		{"signup_ticket_ttl_minutes", c.SignupTicketTTLMinutes, 1, maxSignupTicketTTLMinutes},
		{"security_alert_ttl_hours", c.SecurityAlertTTLHours, 1, maxSecurityAlertTTLHours},
		{"device_code_ttl_minutes", c.DeviceCodeTTLMinutes, 1, maxDeviceCodeTTLMinutes},
		{"device_poll_interval_seconds", int(c.DevicePollIntervalSeconds), 1, maxDevicePollIntervalSeconds},
		{"pat_max_rotation_grace_hours", c.PATMaxRotationGraceHours, 1, maxPATMaxRotationGraceHours},
		{"cleanup_batch_limit", c.CleanupBatchLimit, 1, maxCleanupBatchLimit},
	} {
		if err := validateIntRange(bound.name, bound.val, bound.minVal, bound.maxVal); err != nil {
			return err
		}
	}
	if c.StepUpWindowMinutes > c.SessionIdleTTLHours*minutesPerHour {
		return errors.New("iam: step_up_window_minutes must not exceed session_idle_ttl_hours * 60")
	}
	graceMinutes := c.patRotationGraceMinutes()
	if graceMinutes < 0 || graceMinutes > c.PATMaxRotationGraceHours*minutesPerHour {
		return errors.New("iam: pat_rotation_grace_minutes must be between 0 and pat_max_rotation_grace_hours * 60")
	}
	if c.PublicRateLimitPerIP <= 0 || c.PublicRateLimitPerEmail <= 0 || c.AuthActionRateLimit <= 0 || c.InviteRateLimit <= 0 {
		return errors.New("iam: rate limits must be positive")
	}
	for _, dur := range []struct {
		name   string
		val    time.Duration
		minVal time.Duration
		maxVal time.Duration
	}{
		{"rate_limit_window", c.RateLimitWindow, minRateLimitWindow, maxRateLimitWindow},
		{"device_poll_rate_limit_window", c.DevicePollRateLimitWindow, minDevicePollRateLimitWindow, maxDevicePollRateLimitWindow},
		{"cleanup_interval", c.CleanupInterval, minCleanupInterval, maxCleanupInterval},
		{"cleanup_timeout", c.CleanupTimeout, minCleanupTimeout, maxCleanupTimeout},
		{"purge_sweeper_interval", c.PurgeSweeperInterval, minPurgeSweeperInterval, maxPurgeSweeperInterval},
	} {
		if err := validateDurationRange(dur.name, dur.val, dur.minVal, dur.maxVal); err != nil {
			return err
		}
	}
	return nil
}

func validateIntRange(name string, value, minVal, maxVal int) error {
	if value < minVal || value > maxVal {
		return fmt.Errorf("iam: %s must be between %d and %d", name, minVal, maxVal)
	}
	return nil
}

func validateDurationRange(name string, value, minVal, maxVal time.Duration) error {
	if value < minVal || value > maxVal {
		return fmt.Errorf("iam: %s must be between %s and %s", name, minVal, maxVal)
	}
	return nil
}

func (c Config) validateRoutesAndSecurity(opts ValidateOptions) error {
	for _, route := range []struct{ name, path string }{
		{"login_path", c.Routes.LoginPath},
		{"login_magic_path", c.Routes.LoginMagicPath},
		{"mfa_path", c.Routes.MFAPath},
		{"signup_complete_path", c.Routes.SignupCompletePath},
		{"device_verify_path", c.Routes.DeviceVerifyPath},
		{"tenant_invite_path_prefix", c.Routes.TenantInvitePathPrefix},
		{"email_change_cancel_path", c.Routes.EmailChangeCancelPath},
		{"email_change_result_path", c.Routes.EmailChangeResultPath},
	} {
		if err := validateRoutePath(route.name, route.path); err != nil {
			return err
		}
	}
	if err := c.OutboundHTTP.Validate(); err != nil {
		return fmt.Errorf("iam: invalid outbound_http config: %w", err)
	}
	avatarStorage := c.AvatarStorage.Resolve()
	if err := avatarStorage.ValidateEnvWithTransport(opts.IsDev, opts.AllowPrivateHTTP); err != nil {
		return fmt.Errorf("iam: invalid avatar_storage config: %w", err)
	}
	if avatarStorage.IsConfigured() {
		if avatarStorage.MaxUploadBytes < public.AvatarMaxBytes {
			return fmt.Errorf("iam: avatar_storage.max_upload_bytes must be at least %d", public.AvatarMaxBytes)
		}
		if len(avatarStorage.AllowedContentTypes) > 0 && !avatarStorage.AllowsContentType("image/webp") {
			return errors.New("iam: avatar_storage.allowed_content_types must permit image/webp")
		}
	}
	if err := c.validateTOTPKeys(); err != nil {
		return err
	}
	if err := c.validateWebAuthnRelatedOrigins(opts.AllowPrivateHTTP); err != nil {
		return err
	}
	if c.WebAuthn.Enabled() {
		if _, err := webauthn.New(webauthn.Config{
			RPID:             c.WebAuthn.RPID,
			RPDisplayName:    c.WebAuthn.RPDisplayName,
			RPOrigins:        c.WebAuthn.effectiveRPOrigins(),
			ChallengeTimeout: time.Duration(c.FactorChallengeTTLMinutes) * time.Minute,
			AllowLegacyES256: c.WebAuthn.allowLegacyES256(),
		}); err != nil {
			return fmt.Errorf("iam: invalid webauthn config: %w", err)
		}
	}
	return nil
}

func (c Config) validateWebAuthnRelatedOrigins(allowPrivateHTTP bool) error {
	if len(c.WebAuthn.RelatedOrigins) == 0 {
		return nil
	}
	if !c.WebAuthn.Enabled() {
		return errors.New("iam: webauthn.related_origins requires webauthn to be enabled")
	}
	labels := make(map[string]struct{}, maxWebAuthnRORLabels)
	for i, raw := range c.WebAuthn.RelatedOrigins {
		origin, ok := canonicalOrigin(raw)
		if !ok {
			return fmt.Errorf("iam: webauthn.related_origins[%d] must be a bare origin without path, query, or fragment", i)
		}
		if err := validateAuthURL("webauthn.related_origins", origin, false, allowPrivateHTTP); err != nil {
			return err
		}
		u, err := url.Parse(origin)
		if err != nil {
			return fmt.Errorf("iam: webauthn.related_origins[%d] is invalid: %w", i, err)
		}
		labels[relatedOriginLabel(u.Hostname())] = struct{}{}
	}
	if len(labels) > maxWebAuthnRORLabels {
		return fmt.Errorf("iam: webauthn.related_origins may reference at most %d unique registrable domain labels", maxWebAuthnRORLabels)
	}
	return nil
}

func (c Config) validateTOTPKeys() error {
	if !c.TOTPEncryptionKey.IsEmpty() && len(strings.TrimSpace(c.TOTPEncryptionKey.ExposeSecret())) < minTOTPEncryptionKeyLen {
		return errors.New("iam: totp_encryption_key must be at least 32 characters")
	}
	if len(c.PreviousTOTPKeys) == 0 {
		return nil
	}
	if c.TOTPEncryptionKey.IsEmpty() {
		return errors.New("iam: totp_encryption_key is required when previous_totp_keys is configured")
	}
	activeKID := strings.TrimSpace(c.TOTPKeyID)
	if activeKID == "" {
		activeKID = defaultTOTPKeyID
	}
	seen := make(map[string]struct{}, len(c.PreviousTOTPKeys))
	for kid, prevSecret := range c.PreviousTOTPKeys {
		trimmedKID := strings.TrimSpace(kid)
		if trimmedKID == "" {
			return errors.New("iam: previous_totp_keys key id must not be empty")
		}
		if trimmedKID == activeKID {
			return fmt.Errorf("iam: previous_totp_keys must not reuse active totp_key_id %q", activeKID)
		}
		if _, dup := seen[trimmedKID]; dup {
			return fmt.Errorf("iam: previous_totp_keys contains duplicate key id %q", trimmedKID)
		}
		seen[trimmedKID] = struct{}{}
		if len(strings.TrimSpace(prevSecret.ExposeSecret())) < minTOTPEncryptionKeyLen {
			return fmt.Errorf("iam: previous_totp_keys[%q] must be at least 32 characters", kid)
		}
	}
	return nil
}

func (c Config) validateSignupConfig(opts ValidateOptions) error {
	docs := c.Signup.RequiredLegalDocuments
	if len(docs) == 0 {
		return nil
	}
	if !c.Signup.RequireSignupConfirmation {
		return errors.New("iam: signup.require_signup_confirmation must be true when signup.required_legal_documents is configured")
	}
	seen := make(map[string]struct{}, len(docs))
	for i, doc := range docs {
		if err := validateLegalDocumentConfig(i, doc, seen, opts.AllowPrivateHTTP); err != nil {
			return err
		}
	}
	return nil
}

func validateLegalDocumentConfig(index int, doc LegalDocumentConfig, seen map[string]struct{}, allowPrivateHTTP bool) error {
	docType := strings.TrimSpace(doc.Type)
	if !legalDocTypePattern.MatchString(docType) {
		return fmt.Errorf("iam: signup.required_legal_documents[%d].type must match ^[a-z][a-z0-9_]{1,63}$", index)
	}
	if _, dup := seen[docType]; dup {
		return fmt.Errorf("iam: signup.required_legal_documents contains duplicate type %q", docType)
	}
	seen[docType] = struct{}{}

	version := strings.TrimSpace(doc.Version)
	if version == "" || utf8.RuneCountInString(version) > maxLegalDocVersionLen || strings.ContainsFunc(version, unicode.IsControl) {
		return fmt.Errorf("iam: signup.required_legal_documents[%d].version must be 1 to %d printable characters", index, maxLegalDocVersionLen)
	}
	return validateLegalDocumentURL(index, doc.URL, allowPrivateHTTP)
}

func validateLegalDocumentURL(index int, raw string, allowPrivateHTTP bool) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxLegalDocURLLen || strings.ContainsFunc(trimmed, unicode.IsControl) {
		return fmt.Errorf("iam: signup.required_legal_documents[%d].url must be 1 to %d printable characters", index, maxLegalDocURLLen)
	}
	if strings.HasPrefix(trimmed, "/") {
		if strings.HasPrefix(trimmed, "//") || strings.Contains(trimmed, "://") || strings.Contains(trimmed, "\\") {
			return fmt.Errorf("iam: signup.required_legal_documents[%d].url relative path must not be protocol-relative or contain scheme separators", index)
		}
		return nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return fmt.Errorf("iam: signup.required_legal_documents[%d].url must be a valid relative path or absolute HTTPS URL", index)
	}
	if parsed.Scheme == httpkit.SchemeHTTPS {
		return nil
	}
	if parsed.Scheme == httpkit.SchemeHTTP && (allowPrivateHTTP || httpclient.IsLoopbackHost(parsed.Hostname())) {
		return nil
	}
	return fmt.Errorf("iam: signup.required_legal_documents[%d].url requires HTTPS outside loopback", index)
}
