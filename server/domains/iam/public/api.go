package public

import (
	"context"
	"time"
)

// TeamSummary returns both the Team record and its primary OWNER in a single read transaction.
type TeamSummary struct {
	// Team holds the resolved team record.
	Team Team
	// PrimaryOwner identifies the oldest active OWNER user for Team.
	PrimaryOwner UserID
}

// TeamReader exposes ordinary cross-context read queries without leaking db.Tx.
type TeamReader interface {
	// GetTeamSummary fetches the team record and its primary owner within a single read transaction.
	GetTeamSummary(ctx context.Context, teamID TeamID) (TeamSummary, error)
	// GetTeamByIDGlobal fetches a team record by ID outside tenant RLS scoping.
	GetTeamByIDGlobal(ctx context.Context, teamID TeamID) (Team, error)
	// ListTeamsByIDsGlobal batch-fetches team records keyed by TeamID outside tenant RLS scoping.
	ListTeamsByIDsGlobal(ctx context.Context, teamIDs []TeamID) (map[TeamID]Team, error)
	// GetTeamPrimaryOwner returns the primary OWNER user ID of teamID.
	GetTeamPrimaryOwner(ctx context.Context, teamID TeamID) (UserID, error)
	// IsTeamMember reports whether userID is an active member of an ACTIVE teamID.
	IsTeamMember(ctx context.Context, teamID TeamID, userID UserID) (bool, error)
	// ListOwnedActiveTeams returns active teams where ownerUserID holds the OWNER role.
	ListOwnedActiveTeams(ctx context.Context, ownerUserID UserID) ([]Team, error)
}

// DirectoryReader exposes read-only customer and team profile lookups for peer platform domains.
type DirectoryReader interface {
	// GetUserByIDGlobal fetches a customer user record by ID.
	GetUserByIDGlobal(ctx context.Context, userID UserID) (User, error)
	// ListUsersByIDsGlobal batch-fetches customer user records keyed by UserID.
	ListUsersByIDsGlobal(ctx context.Context, userIDs []UserID) (map[UserID]User, error)
	// ListTeamsBySlugsGlobal batch-fetches non-deleted teams matching exact lowercased slugs outside tenant RLS scoping.
	ListTeamsBySlugsGlobal(ctx context.Context, slugs []string) ([]Team, error)
	// SearchTeamsAdmin searches teams by slug or display name substring bounded by limit.
	SearchTeamsAdmin(ctx context.Context, query string, limit int32) ([]Team, error)
}

// EmailDirectoryReader exposes read-only customer profile lookups by normalized email address.
type EmailDirectoryReader interface {
	// GetUserByEmailGlobal fetches a customer user record by email address (normalized internally).
	GetUserByEmailGlobal(ctx context.Context, email string) (User, error)
	// ListUsersByEmailsGlobal batch-fetches customer user records keyed by normalized email address.
	ListUsersByEmailsGlobal(ctx context.Context, emails []string) (map[string]User, error)
}

// NegativeCache is a minimal short-lived negative-lookup cache for shedding invalid-credential DB traffic.
type NegativeCache interface {
	// IsMissing reports whether key was recently cached as missing.
	IsMissing(ctx context.Context, key string) bool
	// MarkMissing records a short-lived missing-token sentinel for key until ttl expires.
	MarkMissing(ctx context.Context, key string, ttl time.Duration)
}

// User represents a global customer principal stored in iam_users.
type User struct {
	// ID is the typed identifier of the customer user.
	ID UserID
	// Email is the display email stored for the user.
	Email string
	// EmailNormalized is the canonical lowercased/normalized email for uniqueness checks.
	EmailNormalized string
	// DisplayName is the user human-readable name.
	DisplayName string
	// Status tracks whether the user account is active, suspended, or deleted.
	Status UserStatus
	// ExternalID stores the linked external OIDC/OAuth subject when provisioned via SSO.
	ExternalID *string
	// Locale is the user preferred BCP-47 locale tag.
	Locale string
	// CredentialsRevokedAt records the latest credential/session revocation watermark used to invalidate in-flight MFA challenges.
	CredentialsRevokedAt *time.Time
	// CreatedAt records when the user was created in UTC.
	CreatedAt time.Time
	// UpdatedAt records when the user was last modified in UTC.
	UpdatedAt time.Time
}

// Team represents the root tenant boundary stored in iam_teams.
type Team struct {
	// ID is the typed identifier of the team.
	ID TeamID
	// Slug is the unique URL-safe identifier of the team.
	Slug string
	// DisplayName is the human-readable name of the team.
	DisplayName string
	// CreatedBy identifies the user that originally created the team.
	CreatedBy UserID
	// Status tracks active, scheduled-deletion, or purged lifecycle state.
	Status TeamStatus
	// SuspendedAt records when a team is under administrative suspension, orthogonal to Status.
	SuspendedAt *time.Time
	// DeleteAfter records the hard-deletion timestamp when a team is in deletion grace.
	DeleteAfter *time.Time
	// CreatedAt records when the team was created in UTC.
	CreatedAt time.Time
	// UpdatedAt records when the team was last modified in UTC.
	UpdatedAt time.Time
}

// TeamMember binds a User to a Team with an explicit Role in iam_team_members.
type TeamMember struct {
	// TeamID identifies the team.
	TeamID TeamID
	// UserID identifies the member user.
	UserID UserID
	// Role is the member assigned RBAC role in the team.
	Role Role
	// JoinedAt records when the membership took effect in UTC.
	JoinedAt time.Time
	// Email is the hydrated member email address when joined with iam_users.
	Email string
	// DisplayName is the hydrated member display name when joined with iam_users.
	DisplayName string
	// UserStatus is the hydrated member account lifecycle status when joined with iam_users.
	UserStatus UserStatus
}

// MFAResetResult summarizes the factors and sessions removed during an operator MFA reset.
type MFAResetResult struct {
	// TOTPRemoved reports whether a TOTP factor (verified or pending) was deleted.
	TOTPRemoved bool
	// PasskeysRemoved counts the deleted WebAuthn passkeys.
	PasskeysRemoved int32
	// RecoveryCodesRevoked counts the unused recovery codes that were invalidated.
	RecoveryCodesRevoked int32
	// SessionsRevoked counts the live customer browser sessions that were revoked.
	SessionsRevoked int32
}

// TeamOwnershipTransferResult summarizes an operator-initiated forced team ownership transfer.
type TeamOwnershipTransferResult struct {
	// Team holds the affected team record.
	Team Team
	// PreviousOwnerUserID identifies the outgoing OWNER demoted to ADMIN, or zero if the team had no prior owner.
	PreviousOwnerUserID UserID
	// NewOwner holds the updated membership record for the incoming OWNER.
	NewOwner TeamMember
}

// AdminEmailChangeResult summarizes an operator-initiated customer email address replacement.
type AdminEmailChangeResult struct {
	// User holds the updated customer user record with the new email address.
	User User
	// PreviousEmailNormalized holds the superseded normalized email address.
	PreviousEmailNormalized string
	// PendingEmailChangesAborted counts the in-flight customer email-change ceremonies canceled during cutover.
	PendingEmailChangesAborted int32
	// SessionsRevoked counts the live customer browser sessions that were revoked.
	SessionsRevoked int32
}

// IsSuspended reports whether the team is currently under administrative suspension.
func (t Team) IsSuspended() bool {
	return t.SuspendedAt != nil
}
