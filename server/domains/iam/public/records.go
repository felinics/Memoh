package public

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// Customer, team, and team invitation lifecycle states.
const (
	// UserActive indicates an active customer account eligible to sign in.
	UserActive UserStatus = "ACTIVE"
	// UserSuspended indicates a suspended customer account.
	UserSuspended UserStatus = "SUSPENDED"
	// UserDeletedTombstone indicates an erased user retained only as an audit tombstone.
	UserDeletedTombstone UserStatus = "DELETED_TOMBSTONE"

	// TeamActive indicates an active operational tenant team.
	TeamActive TeamStatus = "ACTIVE"
	// TeamPendingDeletion indicates a team inside its deletion grace period awaiting purge or restore.
	TeamPendingDeletion TeamStatus = "PENDING_DELETION"
	// TeamDeleted indicates a purged team tombstone.
	TeamDeleted TeamStatus = "DELETED"

	// TeamInvitationPending indicates the team invitation is open and awaiting response.
	TeamInvitationPending TeamInvitationStatus = "PENDING"
	// TeamInvitationAccepted indicates an invitee accepted the team invitation and joined the team.
	TeamInvitationAccepted TeamInvitationStatus = "ACCEPTED"
	// TeamInvitationRevoked indicates a team administrator revoked the team invitation.
	TeamInvitationRevoked TeamInvitationStatus = "REVOKED"
	// TeamInvitationExpired indicates the team invitation passed its expiration deadline.
	TeamInvitationExpired TeamInvitationStatus = "EXPIRED"
)

// CredentialRequest carries a presented credential and the optional, explicit team context.
type CredentialRequest struct {
	// Token is the raw presented session or machine credential string.
	Token string
	// Kind selects whether Token is a session, PAT, or team API key.
	Kind authctx.CredentialKind
	// TeamID is the optional explicit team UUID selected by header.
	TeamID uuid.UUID
	// TeamSupplied reports whether the caller explicitly supplied a team header.
	TeamSupplied bool
	// RestoreTeam permits an owner to address a pending team only on the restore RPC.
	RestoreTeam bool
}

// CredentialResolver resolves a presented credential into the verified principal and its permissions.
type CredentialResolver interface {
	// ResolveCredential validates in and builds the caller's AuthContext and RBAC permissions.
	ResolveCredential(ctx context.Context, in CredentialRequest) (authctx.AuthContext, error)
}

// UserStatus is the lifecycle state of a customer identity.
type UserStatus string

// TeamStatus is the lifecycle state of a team.
type TeamStatus string

// Membership joins a user's membership with the corresponding team.
type Membership struct {
	// Team holds the team record.
	Team Team
	// Member holds the user's membership edge within Team.
	Member TeamMember
}

// TeamInvitationStatus is the lifecycle state of a team's membership invitation.
type TeamInvitationStatus string

// TeamInvitation holds team invitation metadata, never its token or digest.
type TeamInvitation struct {
	// ID is the typed identifier of the team invitation ("tinv_<base32>").
	ID TeamInvitationID
	// TeamID identifies the team extending the invitation.
	TeamID TeamID
	// EmailNormalized is the normalized email address of the invitee.
	EmailNormalized string
	// Role is the role granted upon acceptance.
	Role Role
	// InvitedByUserID identifies the team member that sent the invitation.
	InvitedByUserID UserID
	// Status tracks whether the invitation is pending, accepted, revoked, or expired.
	Status TeamInvitationStatus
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
	// RevokedAt records when the session was explicitly revoked, if ever.
	RevokedAt *time.Time
	// AAL records the NIST authenticator assurance level ("aal1" or "aal2").
	AAL string
	// StepUpVerifiedAt records the latest step-up MFA verification timestamp in UTC.
	StepUpVerifiedAt *time.Time
}

// TeamAPIKey holds metadata for a credential owned by a team.
type TeamAPIKey struct {
	// ID uniquely identifies the team API key record.
	ID uuid.UUID
	// TeamID identifies the owning team.
	TeamID TeamID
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

// PersonalAccessToken holds metadata for a user-owned credential optionally limited to a team.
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
	// ScopedTeamID optionally limits token usage to a single team.
	ScopedTeamID *TeamID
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

// Valid reports whether s is a supported team invitation lifecycle status.
func (s TeamInvitationStatus) Valid() bool {
	return s == TeamInvitationPending ||
		s == TeamInvitationAccepted ||
		s == TeamInvitationRevoked ||
		s == TeamInvitationExpired
}
