package public

import (
	"time"
	"uuid"
)

// Stable customer federation and CLI device authorization error codes.
const (
	// CodeOAuthUnavailable indicates the configured OAuth provider cannot be reached or is disabled.
	CodeOAuthUnavailable = "iam.oauth_unavailable"
	// CodeOAuthInvalidState indicates the OAuth state or browser binding validation failed.
	CodeOAuthInvalidState = "iam.oauth_invalid_state"
	// CodeOAuthCanceled indicates the customer canceled authorization or the identity provider returned an error without a code.
	CodeOAuthCanceled = "iam.oauth_canceled"
	// CodeOAuthInvalidIdentity indicates the external provider returned an unusable identity claim.
	CodeOAuthInvalidIdentity = "iam.oauth_invalid_identity"
	// CodeOAuthEmailUnverified indicates the provider did not assert a verified email address.
	CodeOAuthEmailUnverified = "iam.oauth_email_unverified"
	// CodeOAuthAlreadyLinked indicates the external identity is already bound to an account.
	CodeOAuthAlreadyLinked = "iam.oauth_already_linked"
	// CodeOAuthLinkRequired indicates first-time social login requires linking to an existing user.
	CodeOAuthLinkRequired = "iam.oauth_link_required"
	// CodeOAuthIdentityNotFound indicates the specified linked OAuth identity does not exist.
	CodeOAuthIdentityNotFound = "iam.oauth_identity_not_found"
	// CodeDeviceCodeConflict indicates conflicting device authorization code state.
	CodeDeviceCodeConflict = "iam.device_code_conflict"
	// CodeDeviceExpiredToken indicates the CLI device authorization code has expired.
	CodeDeviceExpiredToken = "iam.device_expired_token" //nolint:gosec // Error code identifier, not a credential.
	// CodeDeviceSlowDown instructs a polling CLI client to increase its polling interval.
	CodeDeviceSlowDown = "iam.device_slow_down"
	// CodeDeviceAuthorizationPending indicates the user has not yet completed device approval.
	CodeDeviceAuthorizationPending = "iam.device_authorization_pending"
	// CodeDeviceAccessDenied indicates the user explicitly denied the device authorization request.
	CodeDeviceAccessDenied = "iam.device_access_denied"
	// CodeDeviceAlreadyConsumed indicates the device code was already exchanged for a credential.
	CodeDeviceAlreadyConsumed = "iam.device_already_consumed"
	// CodeDeviceNotPending indicates the device grant is no longer awaiting approval.
	CodeDeviceNotPending = "iam.device_not_pending"
)

// OAuthIdentity is the customer-visible metadata for a linked provider.
type OAuthIdentity struct {
	// ID uniquely identifies the linked external identity record.
	ID uuid.UUID
	// Provider names the external OAuth provider (for example google or github).
	Provider string
	// ProviderEmail is the verified email returned by the external provider.
	ProviderEmail string
	// CreatedAt records when the identity was linked in UTC.
	CreatedAt time.Time
	// LastUsedAt records when this identity was last used to sign in.
	LastUsedAt *time.Time
}

// OAuthStart carries the provider redirect and separate browser binding value.
type OAuthStart struct {
	// AuthorizeURL is the provider authorization endpoint URL with state and PKCE parameters.
	AuthorizeURL string
	// BrowserBinding is the high-entropy cookie value binding the callback to the initiating browser.
	BrowserBinding string
}

// OAuthCallbackInput carries the response and binding needed to complete a ceremony.
type OAuthCallbackInput struct {
	// Provider names the external OAuth provider handling the callback.
	Provider string
	// State is the opaque state token returned by the provider.
	State string
	// Code is the OAuth authorization code returned by the provider.
	Code string
	// ProviderError captures any error parameter returned by the provider (for example access_denied).
	ProviderError string
	// BrowserBinding is the ceremony cookie value read from the browser request.
	BrowserBinding string
	// DisplayName overrides the profile display name when creating a new user.
	DisplayName string
	// LoginClient captures client IP and User-Agent metadata.
	LoginClient
}

// OAuthLogin distinguishes link completion from login and admission outcomes.
type OAuthLogin struct {
	// LoginResult holds the authenticated session result when sign-in completed.
	LoginResult
	// ReturnTo holds the validated post-callback redirect path.
	ReturnTo string
	// Provider names the external OAuth provider that handled the callback.
	Provider string
	// Linked reports whether an external identity was newly attached to an existing account.
	Linked bool
	// LinkIntent reports whether the consumed OAuth ceremony was initiated from account linking.
	LinkIntent bool
	// LinkRequired reports whether login stopped pending explicit account linking.
	LinkRequired bool
}

// GoogleOneTapConfig carries the public client settings and server-bound nonce for a Google One Tap ceremony.
type GoogleOneTapConfig struct {
	// Enabled reports whether Google One Tap sign-in is enabled for this deployment.
	Enabled bool
	// ClientID is the public Google OAuth client identifier passed to Google Identity Services.
	ClientID string
	// Nonce is the high-entropy one-time nonce passed to Google Identity Services and verified in the returned ID token.
	Nonce string `json:"-"`
	// BrowserBinding is the high-entropy cookie value binding the One Tap completion request to the initiating browser.
	BrowserBinding string `json:"-"`
}

// CompleteGoogleOneTapInput carries a Google Identity Services ID token credential and its browser ceremony binding.
type CompleteGoogleOneTapInput struct {
	// Credential is the raw JWT ID token returned by Google Identity Services.
	Credential string `json:"-"`
	// BrowserBinding is the ceremony cookie value read from the browser request to verify the bound nonce.
	BrowserBinding string `json:"-"`
	// TenantInvitationToken is an optional pending tenant invitation token applied upon signup.
	TenantInvitationToken string `json:"-"`
	// SignupInviteCode is an optional signup invitation code redeemed by an admission extension upon signup.
	SignupInviteCode string `json:"-"`
	// Locale is the caller preferred BCP-47 locale tag.
	Locale string
	// LoginClient captures client IP and User-Agent metadata.
	LoginClient
}

// DeviceStartInput requests a new CLI device grant with explicit or default scopes.
type DeviceStartInput struct {
	// ClientName is the human-readable CLI/client label shown during user approval.
	ClientName string
	// ClientIP is the sanitized caller IP initiating the device flow.
	ClientIP string
	// Scopes lists the permission strings requested for the issued token.
	Scopes []string
	// ScopedTenantID optionally pins the resulting credential to a single tenant.
	ScopedTenantID *TenantID
}

// DeviceStart contains the two one-time codes and device polling parameters.
type DeviceStart struct {
	// DeviceCode is the high-entropy code polled by the CLI client.
	DeviceCode string
	// UserCode is the short confirmation code entered by the user in the browser.
	UserCode string
	// ExpiresIn specifies how many seconds remain before the device grant expires.
	ExpiresIn int32
	// Interval specifies the minimum polling interval in seconds.
	Interval int32
}

// DeviceDetails is the grant metadata displayed to the approving customer.
type DeviceDetails struct {
	// ClientName is the requesting CLI/client name shown on the approval screen.
	ClientName string
	// RequestedScopes lists the permissions requested by the device grant.
	RequestedScopes []string
	// ScopedTenantID optionally identifies the pre-selected target tenant.
	ScopedTenantID *TenantID
	// ExpiresAt records when the device authorization code expires in UTC.
	ExpiresAt time.Time
}
