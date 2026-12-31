package shared

import (
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/portalurl"
)

// Canonical IAM operational and route defaults shared by domain config, services, and transport.
const (
	HoursPerDay                      = 24
	DefaultPersonalTenantName        = domain.DefaultPersonalTenantName
	DefaultSingleTenantName          = "Memoh"
	DefaultSingleTenantSlug          = "default"
	DefaultPasskeyNickname           = "Passkey"
	DefaultCLIClientName             = "Memoh CLI"
	DefaultSessionIdleTTLHours       = 7 * HoursPerDay
	DefaultSessionMaxTTLHours        = 30 * HoursPerDay
	DefaultPATExpiryDays             = 90
	DefaultInvitationTTLHours        = 7 * HoursPerDay
	DefaultOAuthStateTTLMinutes      = 10
	DefaultEmailChangeTTLMinutes     = 20
	DefaultFactorChallengeTTLMinutes = 5
	DefaultFirstFactorWindowMinutes  = 15
	DefaultSignupTicketTTLMinutes    = 15
	DefaultSecurityAlertTTLHours     = HoursPerDay
	DefaultDeviceCodeTTLMinutes      = 10
	DefaultDevicePollIntervalSeconds = 5
	DefaultPATRotationGraceMinutes   = 5
	DefaultPATMaxRotationGraceHours  = HoursPerDay
	DefaultPublicRateLimitPerIP      = 30
	DefaultPublicRateLimitPerEmail   = 5
	DefaultAuthActionRateLimit       = 10
	DefaultInviteRateLimit           = 30
	DefaultRateLimitWindow           = 10 * time.Minute
	DefaultDevicePollRateLimitWindow = time.Minute

	DefaultLoginPath              = portalurl.PathLogin
	DefaultLoginMagicPath         = portalurl.PathLoginMagic
	DefaultMFAPath                = portalurl.PathLoginMFA
	DefaultSignupCompletePath     = portalurl.PathSignupComplete
	DefaultDeviceVerifyPath       = portalurl.PathDevice
	DefaultTenantInvitePathPrefix = portalurl.PathTenantInvitePrefix
	DefaultEmailChangeResultPath  = portalurl.PathEmailChange

	defaultSessionIdleTTL      = DefaultSessionIdleTTLHours * time.Hour
	defaultSessionMaxTTL       = DefaultSessionMaxTTLHours * time.Hour
	defaultPATDefaultTTL       = DefaultPATExpiryDays * HoursPerDay * time.Hour
	defaultInvitationTTL       = DefaultInvitationTTLHours * time.Hour
	defaultEmailChangeTTL      = DefaultEmailChangeTTLMinutes * time.Minute
	defaultFactorChallengeTTL  = DefaultFactorChallengeTTLMinutes * time.Minute
	defaultFirstFactorWindow   = DefaultFirstFactorWindowMinutes * time.Minute
	defaultSignupTicketTTL     = DefaultSignupTicketTTLMinutes * time.Minute
	defaultSecurityAlertTTL    = DefaultSecurityAlertTTLHours * time.Hour
	defaultOAuthStateTTL       = DefaultOAuthStateTTLMinutes * time.Minute
	defaultDeviceLifetime      = DefaultDeviceCodeTTLMinutes * time.Minute
	defaultPATRotationGrace    = DefaultPATRotationGraceMinutes * time.Minute
	defaultPATMaxRotationGrace = DefaultPATMaxRotationGraceHours * time.Hour
)

// SessionAssurance selects the initial assurance level and step-up freshness on a newly issued browser session.
type SessionAssurance uint8

// RateLimitSettings holds bounded rate-limit thresholds and window per IAM bucket class.
type RateLimitSettings struct {
	PublicPerIP    int64
	PublicPerEmail int64
	AuthAction     int64
	Invite         int64
	Window         time.Duration
}

// CustomerSettings holds immutable customer authentication and lifecycle parameters
// mapped from the domain root Config.
type CustomerSettings struct {
	PublicBaseURL             string
	FrontendBaseURL           string
	TenancyMode               public.TenancyMode
	SingleTenantName          string
	SingleTenantSlug          string
	LocalPasswordEnabled      bool
	WebAuthnEnabled           bool
	PasswordMinLength         int
	PasswordMaxLength         int
	Admission                 public.AdmissionPolicy
	RequireSignupConfirmation bool
	RequiredLegalDocuments    []public.LegalDocument
	SignupTicketTTL           time.Duration
	SignupCompletePath        string
	OTPPepper                 config.Secret
	OTPTTL                    time.Duration
	OTPMaxAttempts            int32
	SessionIdleTTL            time.Duration
	SessionMaxTTL             time.Duration
	TenantDeletionGrace       time.Duration
	PATDefaultTTL             time.Duration
	PATMaxTTL                 time.Duration
	PATRotationGrace          time.Duration
	PATRotationGraceSet       bool
	PATMaxRotationGrace       time.Duration
	TOTPIssuer                string
	TOTPEncryptionKey         config.Secret
	PreviousTOTPKeys          []config.Secret
	TOTPKeyring               *kcrypto.Keyring
	StepUpWindow              time.Duration
	DefaultPersonalTenantName string
	DefaultPasskeyNickname    string
	InvitationTTL             time.Duration
	EmailChangeTTL            time.Duration
	FactorChallengeTTL        time.Duration
	FirstFactorWindow         time.Duration
	SecurityAlertTTL          time.Duration
	LoginPath                 string
	LoginMagicPath            string
	TenantInvitePathPrefix    string
	EmailChangeCancelPath     string
	MaxTenantsPerUser         int
}

// FederationSettings holds immutable OAuth/OIDC and RFC 8628 CLI device-flow parameters.
type FederationSettings struct {
	StateTTL                  time.Duration
	DefaultClientName         string
	DeviceLifetime            time.Duration
	DevicePollInterval        int32
	DevicePollRateLimitWindow time.Duration
	GoogleOneTapEnabled       bool
	LoginMFADelegate          string
}

func (s RateLimitSettings) PublicIPOrDefault() int64 {
	if s.PublicPerIP > 0 {
		return s.PublicPerIP
	}
	return DefaultPublicRateLimitPerIP
}

func (s RateLimitSettings) PublicEmailOrDefault() int64 {
	if s.PublicPerEmail > 0 {
		return s.PublicPerEmail
	}
	return DefaultPublicRateLimitPerEmail
}

func (s RateLimitSettings) AuthActionOrDefault() int64 {
	if s.AuthAction > 0 {
		return s.AuthAction
	}
	return DefaultAuthActionRateLimit
}

func (s RateLimitSettings) InviteOrDefault() int64 {
	if s.Invite > 0 {
		return s.Invite
	}
	return DefaultInviteRateLimit
}

func (s RateLimitSettings) WindowOrDefault() time.Duration {
	if s.Window > 0 {
		return s.Window
	}
	return DefaultRateLimitWindow
}

// SessionIdleTTLOrDefault returns the configured browser session idle lifetime or the 7-day default.
func (s CustomerSettings) SessionIdleTTLOrDefault() time.Duration {
	if s.SessionIdleTTL > 0 {
		return s.SessionIdleTTL
	}
	return defaultSessionIdleTTL
}

// SessionMaxTTLOrDefault returns the configured browser session absolute maximum lifetime or the 30-day default.
func (s CustomerSettings) SessionMaxTTLOrDefault() time.Duration {
	if s.SessionMaxTTL > 0 {
		return s.SessionMaxTTL
	}
	return defaultSessionMaxTTL
}

// PATDefaultTTLOrDefault returns the configured default PAT lifetime or the 90-day default.
func (s CustomerSettings) PATDefaultTTLOrDefault() time.Duration {
	if s.PATDefaultTTL > 0 {
		return s.PATDefaultTTL
	}
	return defaultPATDefaultTTL
}

func (s CustomerSettings) PersonalTenantNameOrDefault() string {
	if v := strings.TrimSpace(s.DefaultPersonalTenantName); v != "" {
		return v
	}
	return DefaultPersonalTenantName
}

// IsSingleTenant reports whether the deployment runs in single_tenant topology mode.
func (s CustomerSettings) IsSingleTenant() bool {
	return s.TenancyMode == public.TenancyModeSingle
}

// SingleTenantNameOrDefault returns the configured default tenant display name for single-tenant bootstrap.
func (s CustomerSettings) SingleTenantNameOrDefault() string {
	if v := strings.TrimSpace(s.SingleTenantName); v != "" {
		return v
	}
	return DefaultSingleTenantName
}

// SingleTenantSlugOrDefault returns the configured default tenant slug for single-tenant bootstrap.
func (s CustomerSettings) SingleTenantSlugOrDefault() string {
	if v := strings.TrimSpace(s.SingleTenantSlug); v != "" {
		return v
	}
	return DefaultSingleTenantSlug
}

func (s CustomerSettings) PasskeyNicknameOrDefault() string {
	if v := strings.TrimSpace(s.DefaultPasskeyNickname); v != "" {
		return v
	}
	return DefaultPasskeyNickname
}

func (s CustomerSettings) InvitationTTLOrDefault() time.Duration {
	if s.InvitationTTL > 0 {
		return s.InvitationTTL
	}
	return defaultInvitationTTL
}

func (s CustomerSettings) EmailChangeTTLOrDefault() time.Duration {
	if s.EmailChangeTTL > 0 {
		return s.EmailChangeTTL
	}
	return defaultEmailChangeTTL
}

func (s CustomerSettings) FactorChallengeTTLOrDefault() time.Duration {
	if s.FactorChallengeTTL > 0 {
		return s.FactorChallengeTTL
	}
	return defaultFactorChallengeTTL
}

func (s CustomerSettings) FirstFactorWindowOrDefault() time.Duration {
	if s.FirstFactorWindow > 0 {
		return s.FirstFactorWindow
	}
	return defaultFirstFactorWindow
}

// SignupTicketTTLOrDefault returns the configured pre-signup confirmation ticket TTL or the 15-minute default.
func (s CustomerSettings) SignupTicketTTLOrDefault() time.Duration {
	if s.SignupTicketTTL > 0 {
		return s.SignupTicketTTL
	}
	return defaultSignupTicketTTL
}

// SignupCompletePathOrDefault returns the configured frontend signup completion path or "/signup/complete".
func (s CustomerSettings) SignupCompletePathOrDefault() string {
	if v := strings.TrimSpace(s.SignupCompletePath); v != "" {
		return v
	}
	return DefaultSignupCompletePath
}

// RequiredLegalDocs returns a defensive copy of the server-required legal agreements.
func (s CustomerSettings) RequiredLegalDocs() []public.LegalDocument {
	return slices.Clone(s.RequiredLegalDocuments)
}

func (s CustomerSettings) SecurityAlertTTLOrDefault() time.Duration {
	if s.SecurityAlertTTL > 0 {
		return s.SecurityAlertTTL
	}
	return defaultSecurityAlertTTL
}

func (s CustomerSettings) LoginPathOrDefault() string {
	if v := strings.TrimSpace(s.LoginPath); v != "" {
		return v
	}
	return DefaultLoginPath
}

func (s CustomerSettings) LoginMagicPathOrDefault() string {
	if v := strings.TrimSpace(s.LoginMagicPath); v != "" {
		return v
	}
	return DefaultLoginMagicPath
}

func (s CustomerSettings) TenantInvitePathPrefixOrDefault() string {
	if v := strings.TrimSpace(s.TenantInvitePathPrefix); v != "" {
		return v
	}
	return DefaultTenantInvitePathPrefix
}

func (s CustomerSettings) EmailChangeCancelPathOrDefault() string {
	if v := strings.TrimSpace(s.EmailChangeCancelPath); v != "" {
		return v
	}
	return public.EmailChangeCancelPath
}

// PATRotationGraceOrDefault preserves an explicit 0 grace window when PATRotationGraceSet is true.
func (s CustomerSettings) PATRotationGraceOrDefault() time.Duration {
	if s.PATRotationGraceSet {
		return s.PATRotationGrace
	}
	if s.PATRotationGrace > 0 {
		return s.PATRotationGrace
	}
	return defaultPATRotationGrace
}

func (s CustomerSettings) PATMaxRotationGraceOrDefault() time.Duration {
	if s.PATMaxRotationGrace > 0 {
		return s.PATMaxRotationGrace
	}
	return defaultPATMaxRotationGrace
}

func (s FederationSettings) StateTTLOrDefault() time.Duration {
	if s.StateTTL > 0 {
		return s.StateTTL
	}
	return defaultOAuthStateTTL
}

func (s FederationSettings) DeviceLifetimeOrDefault() time.Duration {
	if s.DeviceLifetime > 0 {
		return s.DeviceLifetime
	}
	return defaultDeviceLifetime
}

func (s FederationSettings) DevicePollIntervalOrDefault() int32 {
	if s.DevicePollInterval > 0 {
		return s.DevicePollInterval
	}
	return DefaultDevicePollIntervalSeconds
}

func (s FederationSettings) DevicePollRateLimitWindowOrDefault() time.Duration {
	if s.DevicePollRateLimitWindow > 0 {
		return s.DevicePollRateLimitWindow
	}
	return DefaultDevicePollRateLimitWindow
}

func (s FederationSettings) DefaultCLIClientNameOrDefault() string {
	if v := strings.TrimSpace(s.DefaultClientName); v != "" {
		return v
	}
	return DefaultCLIClientName
}
