// Package public exposes pure Go identity/tenant types, typed IDs, permissions, CloudEvents, and error codes.
package public

import (
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type (
	userPrefix                struct{}
	tenantPrefix              struct{}
	tenantInvitationPrefix    struct{}
	sessionPrefix             struct{}
	passkeyPrefix             struct{}
	tenantAPIKeyPrefix        struct{}
	personalAccessTokenPrefix struct{}
	oauthIdentityPrefix       struct{}
	emailChangePrefix         struct{}
	challengePrefix           struct{}
	deviceAuthorizationPrefix struct{}
	authSecurityEventPrefix   struct{}
	nativeAuthorizationPrefix struct{}
	nativeTicketPrefix        struct{}

	// UserID is a compile-time typed identifier for a user identity ("usr_<base32>").
	UserID = typeid.ID[userPrefix]

	// TenantID is a compile-time typed identifier for a tenant ("tnt_<base32>").
	TenantID = typeid.ID[tenantPrefix]

	// TenantInvitationID is a compile-time typed identifier for a tenant membership invitation ("tinv_<base32>").
	TenantInvitationID = typeid.ID[tenantInvitationPrefix]

	// SessionID is a compile-time typed identifier for a browser or interactive user session ("ses_<base32>").
	SessionID = typeid.ID[sessionPrefix]

	// PasskeyID is a compile-time typed identifier for a WebAuthn passkey credential ("pky_<base32>").
	PasskeyID = typeid.ID[passkeyPrefix]

	// TenantAPIKeyID is a compile-time typed identifier for a tenant-scoped machine API key ("tak_<base32>").
	TenantAPIKeyID = typeid.ID[tenantAPIKeyPrefix]

	// PersonalAccessTokenID is a compile-time typed identifier for a user personal access token ("pat_<base32>").
	PersonalAccessTokenID = typeid.ID[personalAccessTokenPrefix]

	// OAuthIdentityID is a compile-time typed identifier for a linked federated OAuth identity ("oai_<base32>").
	OAuthIdentityID = typeid.ID[oauthIdentityPrefix]

	// EmailChangeID is a compile-time typed identifier for a pending email change request ("emc_<base32>").
	EmailChangeID = typeid.ID[emailChangePrefix]

	// ChallengeID is a compile-time typed identifier for an authentication or step-up challenge ("chl_<base32>").
	ChallengeID = typeid.ID[challengePrefix]

	// DeviceAuthorizationID is a compile-time typed identifier for an OAuth device authorization grant ("dva_<base32>").
	DeviceAuthorizationID = typeid.ID[deviceAuthorizationPrefix]

	// AuthSecurityEventID is a compile-time typed identifier for an authentication security event ("ase_<base32>").
	AuthSecurityEventID = typeid.ID[authSecurityEventPrefix]

	// NativeAuthorizationID is a compile-time typed identifier for a native device login authorization ("ndva_<base32>").
	NativeAuthorizationID = typeid.ID[nativeAuthorizationPrefix]

	// NativeTicketID is a compile-time typed identifier for a short-lived native session ticket ("ntk_<base32>").
	NativeTicketID = typeid.ID[nativeTicketPrefix]
)

func (userPrefix) Prefix() string                { return "usr" }
func (tenantPrefix) Prefix() string              { return "tnt" }
func (tenantInvitationPrefix) Prefix() string    { return "tinv" }
func (sessionPrefix) Prefix() string             { return "ses" }
func (passkeyPrefix) Prefix() string             { return "pky" }
func (tenantAPIKeyPrefix) Prefix() string        { return "tak" }
func (personalAccessTokenPrefix) Prefix() string { return "pat" }
func (oauthIdentityPrefix) Prefix() string       { return "oai" }
func (emailChangePrefix) Prefix() string         { return "emc" }
func (challengePrefix) Prefix() string           { return "chl" }
func (deviceAuthorizationPrefix) Prefix() string { return "dva" }
func (authSecurityEventPrefix) Prefix() string   { return "ase" }
func (nativeAuthorizationPrefix) Prefix() string { return "ndva" }
func (nativeTicketPrefix) Prefix() string        { return "ntk" }

// NewUserID generates a time-ordered UUIDv7-backed UserID.
func NewUserID() UserID {
	return typeid.NewV7[userPrefix]()
}

// ParseUserID strictly decodes a non-empty, non-zero "usr_<base32>" string into a UserID.
func ParseUserID(s string) (UserID, error) {
	return typeid.ParseStrict[userPrefix](s)
}

// UserIDFromUUID wraps a raw stdlib uuid.UUID into a UserID.
func UserIDFromUUID(u uuid.UUID) UserID {
	return typeid.FromUUID[userPrefix](u)
}

// ParseUserUUID strictly parses a canonical "usr_<base32>" UserID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseUserUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[userPrefix](s, "user_id")
}

// FormatUserID formats u as a canonical "usr_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatUserID(u uuid.UUID) string {
	return UserIDFromUUID(u).String()
}

// NewTenantID generates a time-ordered UUIDv7-backed TenantID.
func NewTenantID() TenantID {
	return typeid.NewV7[tenantPrefix]()
}

// ParseTenantID strictly decodes a non-empty, non-zero "tnt_<base32>" string into a TenantID.
func ParseTenantID(s string) (TenantID, error) {
	return typeid.ParseStrict[tenantPrefix](s)
}

// TenantIDFromUUID wraps a raw stdlib uuid.UUID into a TenantID.
func TenantIDFromUUID(u uuid.UUID) TenantID {
	return typeid.FromUUID[tenantPrefix](u)
}

// ParseTenantUUID strictly parses a canonical "tnt_<base32>" TenantID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseTenantUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[tenantPrefix](s, "tenant_id")
}

// FormatTenantID formats u as a canonical "tnt_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatTenantID(u uuid.UUID) string {
	return TenantIDFromUUID(u).String()
}

// NewTenantInvitationID generates a time-ordered UUIDv7-backed TenantInvitationID.
func NewTenantInvitationID() TenantInvitationID {
	return typeid.NewV7[tenantInvitationPrefix]()
}

// ParseTenantInvitationID strictly decodes a non-empty, non-zero "tinv_<base32>" string into a TenantInvitationID.
func ParseTenantInvitationID(s string) (TenantInvitationID, error) {
	return typeid.ParseStrict[tenantInvitationPrefix](s)
}

// TenantInvitationIDFromUUID wraps a raw stdlib uuid.UUID into a TenantInvitationID.
func TenantInvitationIDFromUUID(u uuid.UUID) TenantInvitationID {
	return typeid.FromUUID[tenantInvitationPrefix](u)
}

// ParseTenantInvitationUUID strictly parses a canonical "tinv_<base32>" TenantInvitationID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseTenantInvitationUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[tenantInvitationPrefix](s, "invitation_id")
}

// FormatTenantInvitationID formats u as a canonical "tinv_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatTenantInvitationID(u uuid.UUID) string {
	return TenantInvitationIDFromUUID(u).String()
}

// NewSessionID generates a time-ordered UUIDv7-backed SessionID.
func NewSessionID() SessionID {
	return typeid.NewV7[sessionPrefix]()
}

// ParseSessionID strictly decodes a non-empty, non-zero "ses_<base32>" string into a SessionID.
func ParseSessionID(s string) (SessionID, error) {
	return typeid.ParseStrict[sessionPrefix](s)
}

// SessionIDFromUUID wraps a raw stdlib uuid.UUID into a SessionID.
func SessionIDFromUUID(u uuid.UUID) SessionID {
	return typeid.FromUUID[sessionPrefix](u)
}

// ParseSessionUUID strictly parses a canonical "ses_<base32>" SessionID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseSessionUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[sessionPrefix](s, "session_id")
}

// FormatSessionID formats u as a canonical "ses_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatSessionID(u uuid.UUID) string {
	return SessionIDFromUUID(u).String()
}

// NewPasskeyID generates a time-ordered UUIDv7-backed PasskeyID.
func NewPasskeyID() PasskeyID {
	return typeid.NewV7[passkeyPrefix]()
}

// ParsePasskeyID strictly decodes a non-empty, non-zero "pky_<base32>" string into a PasskeyID.
func ParsePasskeyID(s string) (PasskeyID, error) {
	return typeid.ParseStrict[passkeyPrefix](s)
}

// PasskeyIDFromUUID wraps a raw stdlib uuid.UUID into a PasskeyID.
func PasskeyIDFromUUID(u uuid.UUID) PasskeyID {
	return typeid.FromUUID[passkeyPrefix](u)
}

// ParsePasskeyUUID strictly parses a canonical "pky_<base32>" PasskeyID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParsePasskeyUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[passkeyPrefix](s, "passkey_id")
}

// FormatPasskeyID formats u as a canonical "pky_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatPasskeyID(u uuid.UUID) string {
	return PasskeyIDFromUUID(u).String()
}

// NewTenantAPIKeyID generates a time-ordered UUIDv7-backed TenantAPIKeyID.
func NewTenantAPIKeyID() TenantAPIKeyID {
	return typeid.NewV7[tenantAPIKeyPrefix]()
}

// ParseTenantAPIKeyID strictly decodes a non-empty, non-zero "tak_<base32>" string into a TenantAPIKeyID.
func ParseTenantAPIKeyID(s string) (TenantAPIKeyID, error) {
	return typeid.ParseStrict[tenantAPIKeyPrefix](s)
}

// TenantAPIKeyIDFromUUID wraps a raw stdlib uuid.UUID into a TenantAPIKeyID.
func TenantAPIKeyIDFromUUID(u uuid.UUID) TenantAPIKeyID {
	return typeid.FromUUID[tenantAPIKeyPrefix](u)
}

// ParseTenantAPIKeyUUID strictly parses a canonical "tak_<base32>" TenantAPIKeyID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseTenantAPIKeyUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[tenantAPIKeyPrefix](s, "key_id")
}

// FormatTenantAPIKeyID formats u as a canonical "tak_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatTenantAPIKeyID(u uuid.UUID) string {
	return TenantAPIKeyIDFromUUID(u).String()
}

// NewPersonalAccessTokenID generates a time-ordered UUIDv7-backed PersonalAccessTokenID.
func NewPersonalAccessTokenID() PersonalAccessTokenID {
	return typeid.NewV7[personalAccessTokenPrefix]()
}

// ParsePersonalAccessTokenID strictly decodes a non-empty, non-zero "pat_<base32>" string into a PersonalAccessTokenID.
func ParsePersonalAccessTokenID(s string) (PersonalAccessTokenID, error) {
	return typeid.ParseStrict[personalAccessTokenPrefix](s)
}

// PersonalAccessTokenIDFromUUID wraps a raw stdlib uuid.UUID into a PersonalAccessTokenID.
func PersonalAccessTokenIDFromUUID(u uuid.UUID) PersonalAccessTokenID {
	return typeid.FromUUID[personalAccessTokenPrefix](u)
}

// ParsePersonalAccessTokenUUID strictly parses a canonical "pat_<base32>" PersonalAccessTokenID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParsePersonalAccessTokenUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[personalAccessTokenPrefix](s, "token_id")
}

// FormatPersonalAccessTokenID formats u as a canonical "pat_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatPersonalAccessTokenID(u uuid.UUID) string {
	return PersonalAccessTokenIDFromUUID(u).String()
}

// NewOAuthIdentityID generates a time-ordered UUIDv7-backed OAuthIdentityID.
func NewOAuthIdentityID() OAuthIdentityID {
	return typeid.NewV7[oauthIdentityPrefix]()
}

// ParseOAuthIdentityID strictly decodes a non-empty, non-zero "oai_<base32>" string into an OAuthIdentityID.
func ParseOAuthIdentityID(s string) (OAuthIdentityID, error) {
	return typeid.ParseStrict[oauthIdentityPrefix](s)
}

// OAuthIdentityIDFromUUID wraps a raw stdlib uuid.UUID into an OAuthIdentityID.
func OAuthIdentityIDFromUUID(u uuid.UUID) OAuthIdentityID {
	return typeid.FromUUID[oauthIdentityPrefix](u)
}

// ParseOAuthIdentityUUID strictly parses a canonical "oai_<base32>" OAuthIdentityID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseOAuthIdentityUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[oauthIdentityPrefix](s, "identity_id")
}

// FormatOAuthIdentityID formats u as a canonical "oai_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatOAuthIdentityID(u uuid.UUID) string {
	return OAuthIdentityIDFromUUID(u).String()
}

// NewEmailChangeID generates a time-ordered UUIDv7-backed EmailChangeID.
func NewEmailChangeID() EmailChangeID {
	return typeid.NewV7[emailChangePrefix]()
}

// ParseEmailChangeID strictly decodes a non-empty, non-zero "emc_<base32>" string into an EmailChangeID.
func ParseEmailChangeID(s string) (EmailChangeID, error) {
	return typeid.ParseStrict[emailChangePrefix](s)
}

// EmailChangeIDFromUUID wraps a raw stdlib uuid.UUID into an EmailChangeID.
func EmailChangeIDFromUUID(u uuid.UUID) EmailChangeID {
	return typeid.FromUUID[emailChangePrefix](u)
}

// ParseEmailChangeUUID strictly parses a canonical "emc_<base32>" EmailChangeID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseEmailChangeUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[emailChangePrefix](s, "request_id")
}

// FormatEmailChangeID formats u as a canonical "emc_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatEmailChangeID(u uuid.UUID) string {
	return EmailChangeIDFromUUID(u).String()
}

// NewChallengeID generates a random UUIDv4-backed ChallengeID to avoid leaking creation timestamps on auth challenges.
func NewChallengeID() ChallengeID {
	return typeid.NewV4[challengePrefix]()
}

// ParseChallengeID strictly decodes a non-empty, non-zero "chl_<base32>" string into a ChallengeID.
func ParseChallengeID(s string) (ChallengeID, error) {
	return typeid.ParseStrict[challengePrefix](s)
}

// ChallengeIDFromUUID wraps a raw stdlib uuid.UUID into a ChallengeID.
func ChallengeIDFromUUID(u uuid.UUID) ChallengeID {
	return typeid.FromUUID[challengePrefix](u)
}

// ParseChallengeUUID strictly parses a canonical "chl_<base32>" ChallengeID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseChallengeUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[challengePrefix](s, "challenge_id")
}

// FormatChallengeID formats u as a canonical "chl_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatChallengeID(u uuid.UUID) string {
	return ChallengeIDFromUUID(u).String()
}

// NewDeviceAuthorizationID generates a time-ordered UUIDv7-backed DeviceAuthorizationID.
func NewDeviceAuthorizationID() DeviceAuthorizationID {
	return typeid.NewV7[deviceAuthorizationPrefix]()
}

// ParseDeviceAuthorizationID strictly decodes a non-empty, non-zero "dva_<base32>" string into a DeviceAuthorizationID.
func ParseDeviceAuthorizationID(s string) (DeviceAuthorizationID, error) {
	return typeid.ParseStrict[deviceAuthorizationPrefix](s)
}

// DeviceAuthorizationIDFromUUID wraps a raw stdlib uuid.UUID into a DeviceAuthorizationID.
func DeviceAuthorizationIDFromUUID(u uuid.UUID) DeviceAuthorizationID {
	return typeid.FromUUID[deviceAuthorizationPrefix](u)
}

// ParseDeviceAuthorizationUUID strictly parses a canonical "dva_<base32>" DeviceAuthorizationID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseDeviceAuthorizationUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[deviceAuthorizationPrefix](s, "device_authorization_id")
}

// FormatDeviceAuthorizationID formats u as a canonical "dva_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatDeviceAuthorizationID(u uuid.UUID) string {
	return DeviceAuthorizationIDFromUUID(u).String()
}

// NewAuthSecurityEventID generates a time-ordered UUIDv7-backed AuthSecurityEventID.
func NewAuthSecurityEventID() AuthSecurityEventID {
	return typeid.NewV7[authSecurityEventPrefix]()
}

// ParseAuthSecurityEventID strictly decodes a non-empty, non-zero "ase_<base32>" string into an AuthSecurityEventID.
func ParseAuthSecurityEventID(s string) (AuthSecurityEventID, error) {
	return typeid.ParseStrict[authSecurityEventPrefix](s)
}

// AuthSecurityEventIDFromUUID wraps a raw stdlib uuid.UUID into an AuthSecurityEventID.
func AuthSecurityEventIDFromUUID(u uuid.UUID) AuthSecurityEventID {
	return typeid.FromUUID[authSecurityEventPrefix](u)
}

// ParseAuthSecurityEventUUID strictly parses a canonical "ase_<base32>" AuthSecurityEventID into its underlying non-nil UUID,
// rejecting empty values, bare UUIDs, nil UUIDs, and mismatched TypeID prefixes.
func ParseAuthSecurityEventUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[authSecurityEventPrefix](s, "event_id")
}

// FormatAuthSecurityEventID formats u as a canonical "ase_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatAuthSecurityEventID(u uuid.UUID) string {
	return AuthSecurityEventIDFromUUID(u).String()
}

// NewNativeAuthorizationID generates a time-ordered UUIDv7-backed NativeAuthorizationID.
func NewNativeAuthorizationID() NativeAuthorizationID {
	return typeid.NewV7[nativeAuthorizationPrefix]()
}

// ParseNativeAuthorizationID strictly decodes a non-empty, non-zero "ndva_<base32>" string into a NativeAuthorizationID.
func ParseNativeAuthorizationID(s string) (NativeAuthorizationID, error) {
	return typeid.ParseStrict[nativeAuthorizationPrefix](s)
}

// NativeAuthorizationIDFromUUID wraps a raw stdlib uuid.UUID into a NativeAuthorizationID.
func NativeAuthorizationIDFromUUID(u uuid.UUID) NativeAuthorizationID {
	return typeid.FromUUID[nativeAuthorizationPrefix](u)
}

// ParseNativeAuthorizationUUID strictly parses a canonical "ndva_<base32>" NativeAuthorizationID into its underlying non-nil UUID.
func ParseNativeAuthorizationUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[nativeAuthorizationPrefix](s, "native_authorization_id")
}

// FormatNativeAuthorizationID formats u as a canonical "ndva_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatNativeAuthorizationID(u uuid.UUID) string {
	return NativeAuthorizationIDFromUUID(u).String()
}

// NewNativeTicketID generates a time-ordered UUIDv7-backed NativeTicketID.
func NewNativeTicketID() NativeTicketID {
	return typeid.NewV7[nativeTicketPrefix]()
}

// ParseNativeTicketID strictly decodes a non-empty, non-zero "ntk_<base32>" string into a NativeTicketID.
func ParseNativeTicketID(s string) (NativeTicketID, error) {
	return typeid.ParseStrict[nativeTicketPrefix](s)
}

// NativeTicketIDFromUUID wraps a raw stdlib uuid.UUID into a NativeTicketID.
func NativeTicketIDFromUUID(u uuid.UUID) NativeTicketID {
	return typeid.FromUUID[nativeTicketPrefix](u)
}

// ParseNativeTicketUUID strictly parses a canonical "ntk_<base32>" NativeTicketID into its underlying non-nil UUID.
func ParseNativeTicketUUID(s string) (uuid.UUID, error) {
	return parseStrictTypeID[nativeTicketPrefix](s, "ticket_id")
}

// FormatNativeTicketID formats u as a canonical "ntk_<base32>" wire identifier, returning "" for uuid.Nil().
func FormatNativeTicketID(u uuid.UUID) string {
	return NativeTicketIDFromUUID(u).String()
}

func parseStrictTypeID[P typeid.Prefix](raw, field string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return uuid.Nil(), apperr.FieldError(CodeInvalidInput, "valid "+field+" is required", field, apperr.ViolationRequired, field+" is required")
	}
	id, err := typeid.Parse[P](trimmed)
	if err != nil {
		return uuid.Nil(), apperr.WrapFieldError(err, CodeInvalidInput, "valid "+field+" is required", field, apperr.ViolationInvalidFormat, "must be a valid "+field)
	}
	if id.IsZero() {
		return uuid.Nil(), apperr.FieldError(CodeInvalidInput, "valid "+field+" is required", field, apperr.ViolationInvalidFormat, field+" must not be zero")
	}
	return id.UUID(), nil
}
