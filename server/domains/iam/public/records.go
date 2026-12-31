package public

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// Customer, tenant, and tenant invitation lifecycle states.
const (
	// UserActive indicates an active customer account eligible to sign in.
	UserActive UserStatus = "ACTIVE"
	// UserSuspended indicates a suspended customer account.
	UserSuspended UserStatus = "SUSPENDED"
	// UserDeletedTombstone indicates an erased user retained only as an audit tombstone.
	UserDeletedTombstone UserStatus = "DELETED_TOMBSTONE"

	// TenantActive indicates an active operational tenant.
	TenantActive TenantStatus = "ACTIVE"
	// TenantPendingDeletion indicates a tenant inside its deletion grace period awaiting purge or restore.
	TenantPendingDeletion TenantStatus = "PENDING_DELETION"
	// TenantDeleted indicates a purged tenant tombstone.
	TenantDeleted TenantStatus = "DELETED"

	// TenantInvitationPending indicates the tenant invitation is open and awaiting response.
	TenantInvitationPending TenantInvitationStatus = "PENDING"
	// TenantInvitationAccepted indicates an invitee accepted the tenant invitation and joined the tenant.
	TenantInvitationAccepted TenantInvitationStatus = "ACCEPTED"
	// TenantInvitationRevoked indicates a tenant administrator revoked the tenant invitation.
	TenantInvitationRevoked TenantInvitationStatus = "REVOKED"
	// TenantInvitationExpired indicates the tenant invitation passed its expiration deadline.
	TenantInvitationExpired TenantInvitationStatus = "EXPIRED"
)

// CredentialRequest carries a presented credential and the optional, explicit tenant context.
type CredentialRequest struct {
	// Token is the raw presented session or machine credential string.
	Token string
	// Kind selects whether Token is a session, PAT, or tenant API key.
	Kind authctx.CredentialKind
	// TenantID is the optional explicit tenant UUID selected by header.
	TenantID uuid.UUID
	// TenantSupplied reports whether the caller explicitly supplied a tenant header.
	TenantSupplied bool
	// AllowPendingDeletionTenant permits a tenant owner session to address a pending-deletion tenant
	// on lifecycle recovery procedures.
	AllowPendingDeletionTenant bool
	// NativeTicketAudience selects the expected target audience (API or CONNECTOR) when Token is a short-lived native ticket.
	NativeTicketAudience NativeTicketAudience
	// NativeRootGrant indicates Token is a native root grant presented on a native-session management procedure.
	NativeRootGrant bool
	// TenantHeaderExplicit reports whether TenantID came from an explicit HTTP tenant header rather than single-tenant defaulting.
	TenantHeaderExplicit bool
}

// SessionActivityResult reports the outcome of deferred post-authorization session activity tracking.
type SessionActivityResult struct {
	// Renewed reports whether the backing session expiry was extended.
	Renewed bool
	// ExpiresAt holds the updated session expiration timestamp in UTC when Renewed is true.
	ExpiresAt time.Time
}

// SessionActivityRecorder records deferred session touch and/or bounded sliding renewal after authorization.
type SessionActivityRecorder func(ctx context.Context) (SessionActivityResult, error)

// CredentialResolver resolves a presented credential into the verified principal and its permissions.
type CredentialResolver interface {
	// ResolveCredential validates in and builds the caller's AuthContext and RBAC permissions.
	// Browser session resolution is strictly read-only and returns an optional deferred SessionActivityRecorder
	// to invoke only after route or RPC authorization succeeds.
	ResolveCredential(ctx context.Context, in CredentialRequest) (authctx.AuthContext, SessionActivityRecorder, error)
}

// UserStatus is the lifecycle state of a customer identity.
type UserStatus string

// TenantStatus is the lifecycle state of a tenant.
type TenantStatus string

// Membership joins a user's membership with the corresponding tenant.
type Membership struct {
	// Tenant holds the tenant record.
	Tenant Tenant
	// Member holds the user's membership edge within Tenant.
	Member TenantMember
}

// TenantInvitationStatus is the lifecycle state of a tenant's membership invitation.
type TenantInvitationStatus string

// TenantInvitation holds tenant invitation metadata, never its token or digest.
type TenantInvitation struct {
	// ID is the typed identifier of the tenant invitation ("tinv_<base32>").
	ID TenantInvitationID
	// TenantID identifies the tenant extending the invitation.
	TenantID TenantID
	// EmailNormalized is the normalized email address of the invitee.
	EmailNormalized string
	// Role is the role granted upon acceptance.
	Role Role
	// InvitedByUserID identifies the tenant member that sent the invitation.
	InvitedByUserID UserID
	// Status tracks whether the invitation is pending, accepted, revoked, or expired.
	Status TenantInvitationStatus
	// ExpiresAt records when the invitation token expires in UTC.
	ExpiresAt time.Time
	// AcceptedByUserID identifies the accepting user once accepted.
	AcceptedByUserID *UserID
	// AcceptedAt records when the invitation was accepted in UTC.
	AcceptedAt *time.Time
	// CreatedAt records when the invitation was created in UTC.
	CreatedAt time.Time
	// UpdatedAt records when the invitation was last updated or rotated in UTC.
	UpdatedAt time.Time
}

// Session holds browser session metadata without its bearer credential or digest.
type Session struct {
	// ID uniquely identifies the browser session.
	ID uuid.UUID
	// UserID identifies the authenticated customer user.
	UserID UserID
	// UserAgentSummary holds a normalized browser/OS summary string.
	UserAgentSummary string
	// IPMasked holds the privacy-masked client IP associated with the session.
	IPMasked string
	// CreatedAt records when the session was issued in UTC.
	CreatedAt time.Time
	// LastSeenAt records the latest session activity timestamp in UTC.
	LastSeenAt time.Time
	// ExpiresAt records when the session expires in UTC.
	ExpiresAt time.Time
	// AbsoluteExpiresAt records the immutable upper-bound expiration deadline of the session in UTC.
	AbsoluteExpiresAt time.Time
	// RevokedAt records when the session was explicitly revoked, if ever.
	RevokedAt *time.Time
	// AAL records the NIST authenticator assurance level ("aal1" or "aal2").
	AAL string
	// StepUpVerifiedAt records the latest step-up MFA verification timestamp in UTC.
	StepUpVerifiedAt *time.Time
	// SessionSource classifies whether the session originated from a browser ("browser") or native daemon ("native").
	SessionSource string
}

// TenantAPIKey holds metadata for a credential owned by a tenant.
type TenantAPIKey struct {
	// ID uniquely identifies the tenant API key record.
	ID uuid.UUID
	// TenantID identifies the owning tenant.
	TenantID TenantID
	// Name is the human-readable key label.
	Name string
	// KeyPrefix stores the visible token prefix shown in listings.
	KeyPrefix string
	// Scopes lists the permission strings bound to the key.
	Scopes []string
	// Environment identifies the target environment (such as live or test).
	Environment string
	// CreatedByUserID identifies the user that created the key.
	CreatedByUserID UserID
	// ExpiresAt optionally records when the key expires in UTC.
	ExpiresAt *time.Time
	// GraceEndsAt tracks the predecessor key overlap expiry after rotation.
	GraceEndsAt *time.Time
	// RotatedFromID links to the superseded key ID when rotated.
	RotatedFromID *uuid.UUID
	// LastUsedAt records the most recent authenticated use in UTC.
	LastUsedAt *time.Time
	// RevokedAt records when the key was revoked, if ever.
	RevokedAt *time.Time
	// CreatedAt records when the key was created in UTC.
	CreatedAt time.Time
}

// PersonalAccessToken holds metadata for a user-owned credential optionally limited to a tenant.
type PersonalAccessToken struct {
	// ID uniquely identifies the personal access token record.
	ID uuid.UUID
	// UserID identifies the owning customer user.
	UserID UserID
	// Name is the human-readable token label.
	Name string
	// TokenPrefix stores the visible token prefix shown in listings.
	TokenPrefix string
	// Scopes lists the permission strings bound to the token.
	Scopes []string
	// ScopedTenantID optionally limits token usage to a single tenant.
	ScopedTenantID *TenantID
	// Environment identifies the target environment (such as live or test).
	Environment string
	// ExpiresAt records when the token expires in UTC.
	ExpiresAt time.Time
	// GraceEndsAt tracks the predecessor token overlap expiry after rotation.
	GraceEndsAt *time.Time
	// RotatedFromID links to the superseded token ID when rotated.
	RotatedFromID *uuid.UUID
	// LastUsedAt records the most recent authenticated use in UTC.
	LastUsedAt *time.Time
	// RevokedAt records when the token was revoked, if ever.
	RevokedAt *time.Time
	// CreatedAt records when the token was created in UTC.
	CreatedAt time.Time
}

// Valid reports whether s is a supported tenant invitation lifecycle status.
func (s TenantInvitationStatus) Valid() bool {
	return s == TenantInvitationPending ||
		s == TenantInvitationAccepted ||
		s == TenantInvitationRevoked ||
		s == TenantInvitationExpired
}
