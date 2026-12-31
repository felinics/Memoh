package public

import (
	"regexp"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	// SessionTokenLength is the length of 48 independently generated Base62 characters.
	SessionTokenLength = 48
	// LocalSessionCookieName is the fallback session cookie name used on local plain HTTP origins.
	LocalSessionCookieName = "memoh_sid"
	// HostSessionCookieName is the default __Host-prefixed session cookie name used over TLS.
	HostSessionCookieName = "__Host-memoh_sid"
	// LocalMFATicketCookieName is the fallback MFA ticket cookie name used on local plain HTTP origins.
	LocalMFATicketCookieName = "memoh_mfa_ticket"
	// HostMFATicketCookieName is the __Host-prefixed HttpOnly cookie carrying a pending OAuth MFA ticket over TLS.
	HostMFATicketCookieName = "__Host-memoh_mfa_ticket"
	// LocalSignupTicketCookieName is the fallback signup ticket cookie name used on local plain HTTP origins.
	LocalSignupTicketCookieName = "memoh_signup_ticket"
	// HostSignupTicketCookieName is the __Host-prefixed HttpOnly cookie carrying a pending pre-signup confirmation ticket over TLS.
	HostSignupTicketCookieName = "__Host-memoh_signup_ticket"
	// LocalOneTapNonceCookieName is the fallback Google One Tap nonce cookie name used on local plain HTTP origins.
	LocalOneTapNonceCookieName = "memoh_one_tap_nonce"
	// HostOneTapNonceCookieName is the __Host-prefixed HttpOnly cookie carrying a browser-bound Google One Tap nonce secret over TLS.
	HostOneTapNonceCookieName = "__Host-memoh_one_tap_nonce"
	// LocalAdmissionTicketCookieName is the fallback admission ticket cookie name used on local plain HTTP origins.
	LocalAdmissionTicketCookieName = "memoh_admission_ticket"
	// HostAdmissionTicketCookieName is the __Host-prefixed HttpOnly cookie carrying a short-lived verified admission ticket over TLS.
	HostAdmissionTicketCookieName = "__Host-memoh_admission_ticket"
	// SignupTicketTokenPrefix is the structured token prefix for short-lived pre-signup completion tickets.
	SignupTicketTokenPrefix = "mc_sgt"

	signupTicketRandomLen = 32
	signupTicketCRCLen    = 6

	// EnvLive is the default production environment identifier for machine credentials.
	EnvLive = "live"
	// EnvTest is the standard non-production test environment identifier for machine credentials.
	EnvTest = "test"

	// CredentialKindTenantAPIKey selects tenant-owned machine API keys.
	CredentialKindTenantAPIKey CredentialKind = "TENANT_API_KEY" // #nosec G101 -- public credential-kind enum value, not secret material.
	// CredentialKindPersonalAccessToken selects user-owned personal access tokens.
	CredentialKindPersonalAccessToken CredentialKind = "PERSONAL_ACCESS_TOKEN"

	tenantKeyTokenPrefix       = "mc_tk_"
	patTokenPrefix             = "mc_pat_"
	nativeRootGrantTokenPrefix = "mc_ng_" // #nosec G101 -- token prefix discriminator, not secret material.
	// NativeAPITicketTokenPrefix is the structured token prefix family for short-lived API-plane native tickets.
	NativeAPITicketTokenPrefix = "mc_nta_" // #nosec G101 -- token prefix discriminator, not secret material.
	// NativeConnectorTicketTokenPrefix is the structured token prefix family for short-lived Connector-plane native tickets.
	NativeConnectorTicketTokenPrefix = "mc_ntc_" // #nosec G101 -- token prefix discriminator, not secret material.
	// NativeLinkTicketTokenPrefix is the structured token prefix family for short-lived Link-handshake native tickets.
	NativeLinkTicketTokenPrefix = "mc_ntl_" // #nosec G101 -- token prefix discriminator, not secret material.
	// NativeRootGrantTokenPrefix is the structured token prefix family for native daemon root grant credentials.
	NativeRootGrantTokenPrefix = nativeRootGrantTokenPrefix

	maxMachineTokenLength = 256
)

var environmentPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

// CredentialKind selects which machine credential type to evaluate grantable scopes for.
type CredentialKind string

// GetGrantableScopesInput specifies the caller and target credential type for querying grantable scopes.
type GetGrantableScopesInput struct {
	// Kind selects whether to evaluate grantable scopes for a Tenant API Key or a Personal Access Token.
	Kind CredentialKind
	// UserID identifies the authenticated acting user.
	UserID UserID
	// TenantID identifies the active tenant when Kind is CredentialKindTenantAPIKey.
	TenantID TenantID
	// ScopedTenantID optionally restricts a Personal Access Token scope evaluation to a single tenant.
	ScopedTenantID *TenantID
}

// CreateCredentialInput contains the caller-selected metadata of a new machine credential.
type CreateCredentialInput struct {
	// Name is the human-readable label for the credential.
	Name string
	// Scopes lists the authorized permission strings bound to the credential.
	Scopes []string
	// ExpiresAt optionally bounds the credential lifetime in UTC.
	ExpiresAt *time.Time
}

// CreateTenantAPIKeyInput creates a credential owned by the selected tenant.
type CreateTenantAPIKeyInput struct {
	// TenantActor identifies the owning tenant and acting user.
	TenantActor
	// CreateCredentialInput carries the requested key metadata.
	CreateCredentialInput
	// SessionID optionally identifies the caller's interactive browser session to lock inside the transaction.
	SessionID uuid.UUID
}

// CreatePersonalAccessTokenInput creates a credential owned by the authenticated user.
type CreatePersonalAccessTokenInput struct {
	// UserID identifies the owning user.
	UserID UserID
	// CreateCredentialInput carries the requested token metadata.
	CreateCredentialInput
	// ScopedTenantID optionally restricts the PAT to a single tenant.
	ScopedTenantID *TenantID
	// SessionID optionally identifies the caller's interactive browser session to lock inside the transaction.
	SessionID uuid.UUID
}

// RotateCredentialInput identifies a predecessor and its desired overlap window.
// Nil grace uses the default; zero ends the predecessor's validity immediately.
type RotateCredentialInput struct {
	// ID identifies the existing credential being rotated.
	ID uuid.UUID
	// Grace optionally configures the overlap window during which the predecessor stays valid.
	Grace *time.Duration
	// SessionID optionally identifies the caller's interactive browser session to lock inside the transaction.
	SessionID uuid.UUID
}

// IssuedTenantAPIKey returns the plaintext once, at creation or rotation.
type IssuedTenantAPIKey struct {
	// Key holds the persisted TenantAPIKey metadata.
	Key TenantAPIKey
	// Token is the raw plaintext secret returned only once upon issuance.
	Token string `json:"-"`
}

// IssuedPersonalAccessToken returns the plaintext once, at creation or rotation.
type IssuedPersonalAccessToken struct {
	// PAT holds the persisted PersonalAccessToken metadata.
	PAT PersonalAccessToken
	// Token is the raw plaintext secret returned only once upon issuance.
	Token string `json:"-"`
}

// Valid reports whether k is a supported machine credential kind.
func (k CredentialKind) Valid() bool {
	return k == CredentialKindTenantAPIKey || k == CredentialKindPersonalAccessToken
}

// ValidEnvironment reports whether env matches the open-set lowercase machine credential environment format.
func ValidEnvironment(env string) bool {
	return environmentPattern.MatchString(env)
}

// MachineCredentialKind recognizes supported checksummed machine credentials across valid environments.
func MachineCredentialKind(token string) authctx.CredentialKind {
	if len(token) > maxMachineTokenLength {
		return ""
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	if !ok {
		return ""
	}
	if env, cut := strings.CutPrefix(prefix, tenantKeyTokenPrefix); cut && ValidEnvironment(env) {
		return authctx.CredentialTenantAPIKey
	}
	if env, cut := strings.CutPrefix(prefix, patTokenPrefix); cut && ValidEnvironment(env) {
		return authctx.CredentialPAT
	}
	return ""
}

// NativeRootGrantEnvironment validates the CRC32 structure of a native root grant token
// ("mc_ng_<env>_<random><crc>") and returns its environment segment, or "" if invalid.
func NativeRootGrantEnvironment(token string) string {
	if len(token) > maxMachineTokenLength {
		return ""
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	if !ok {
		return ""
	}
	if env, cut := strings.CutPrefix(prefix, nativeRootGrantTokenPrefix); cut && ValidEnvironment(env) {
		return env
	}
	return ""
}

// IsNativeRootGrantToken reports whether token is a checksummed native root grant credential.
func IsNativeRootGrantToken(token string) bool {
	return NativeRootGrantEnvironment(token) != ""
}

// NativeTicketAudienceFromToken validates the CRC32 structure of a short-lived native session ticket
// and returns its strict audience (API, CONNECTOR, or LINK) and environment segment.
func NativeTicketAudienceFromToken(token string) (NativeTicketAudience, string, bool) {
	if len(token) > maxMachineTokenLength {
		return "", "", false
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	if !ok {
		return "", "", false
	}
	if env, cut := strings.CutPrefix(prefix, NativeAPITicketTokenPrefix); cut && ValidEnvironment(env) {
		return NativeTicketAudienceAPI, env, true
	}
	if env, cut := strings.CutPrefix(prefix, NativeConnectorTicketTokenPrefix); cut && ValidEnvironment(env) {
		return NativeTicketAudienceConnector, env, true
	}
	if env, cut := strings.CutPrefix(prefix, NativeLinkTicketTokenPrefix); cut && ValidEnvironment(env) {
		return NativeTicketAudienceLink, env, true
	}
	return "", "", false
}

// IsNativeLinkTicketToken reports whether token is a checksummed LINK-audience short-lived native ticket.
func IsNativeLinkTicketToken(token string) bool {
	aud, _, ok := NativeTicketAudienceFromToken(token)
	return ok && aud == NativeTicketAudienceLink
}

// IsSessionTokenShape recognizes only opaque browser session tokens.
func IsSessionTokenShape(token string) bool {
	if len(token) != SessionTokenLength {
		return false
	}
	for i := range len(token) {
		c := token[i]
		switch {
		case c >= '0' && c <= '9', c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z':
		default:
			return false
		}
	}
	return true
}

// SessionCookieName selects a distinct non-__Host cookie only on local plain HTTP.
func SessionCookieName(configured string, localPlainHTTP bool) string {
	if localPlainHTTP {
		return LocalSessionCookieName
	}
	if configured = strings.TrimSpace(configured); configured != "" {
		return configured
	}
	return HostSessionCookieName
}

// MFATicketCookieName selects the HttpOnly MFA ticket cookie name for TLS or local plain HTTP origins.
func MFATicketCookieName(localPlainHTTP bool) string {
	if localPlainHTTP {
		return LocalMFATicketCookieName
	}
	return HostMFATicketCookieName
}

// SignupTicketCookieName selects the HttpOnly signup ticket cookie name for TLS or local plain HTTP origins.
func SignupTicketCookieName(localPlainHTTP bool) string {
	if localPlainHTTP {
		return LocalSignupTicketCookieName
	}
	return HostSignupTicketCookieName
}

// OneTapNonceCookieName selects the HttpOnly Google One Tap nonce cookie name for TLS or local plain HTTP origins.
func OneTapNonceCookieName(localPlainHTTP bool) string {
	if localPlainHTTP {
		return LocalOneTapNonceCookieName
	}
	return HostOneTapNonceCookieName
}

// AdmissionTicketCookieName selects the HttpOnly admission ticket cookie name for TLS or local plain HTTP origins.
func AdmissionTicketCookieName(localPlainHTTP bool) string {
	if localPlainHTTP {
		return LocalAdmissionTicketCookieName
	}
	return HostAdmissionTicketCookieName
}

// IsSignupTicketShape validates the checksummed structure of a pre-signup completion ticket token.
func IsSignupTicketShape(token string) bool {
	if len(token) != len(SignupTicketTokenPrefix)+1+signupTicketRandomLen+signupTicketCRCLen {
		return false
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	return ok && prefix == SignupTicketTokenPrefix
}
