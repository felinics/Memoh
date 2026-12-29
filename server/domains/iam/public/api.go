package public

import (
	"context"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// AvatarRoutePrefix is the public unauthenticated HTTP path prefix serving immutable sanitized avatars.
const (
	AvatarRoutePrefix = "/auth/v1/avatars"
	// AvatarMaxBytes is the maximum accepted upload and served avatar byte size (2 MiB).
	AvatarMaxBytes = 2 << 20
)

// TenantSummary returns both the Tenant record and its primary OWNER in a single read transaction.
type TenantSummary struct {
	// Tenant holds the resolved tenant record.
	Tenant Tenant
	// PrimaryOwner identifies the oldest active OWNER user for Tenant.
	PrimaryOwner UserID
}

// TenantReader exposes ordinary cross-context read queries without leaking db.Tx.
type TenantReader interface {
	// GetTenantSummary fetches the tenant record and its primary owner within a single read transaction.
	GetTenantSummary(ctx context.Context, tenantID TenantID) (TenantSummary, error)
	// GetTenantByIDGlobal fetches a tenant record by ID outside tenant RLS scoping.
	GetTenantByIDGlobal(ctx context.Context, tenantID TenantID) (Tenant, error)
	// ListTenantsByIDsGlobal batch-fetches tenant records keyed by TenantID outside tenant RLS scoping.
	ListTenantsByIDsGlobal(ctx context.Context, tenantIDs []TenantID) (map[TenantID]Tenant, error)
	// ListTenantsBySlugsGlobal batch-fetches non-deleted tenants matching exact lowercased slugs outside tenant RLS scoping.
	ListTenantsBySlugsGlobal(ctx context.Context, slugs []string) ([]Tenant, error)
	// GetTenantPrimaryOwner returns the primary OWNER user ID of tenantID.
	GetTenantPrimaryOwner(ctx context.Context, tenantID TenantID) (UserID, error)
	// IsTenantMember reports whether userID is an active member of an ACTIVE tenantID.
	IsTenantMember(ctx context.Context, tenantID TenantID, userID UserID) (bool, error)
	// ListOwnedActiveTenants returns active tenants where ownerUserID holds the OWNER role.
	ListOwnedActiveTenants(ctx context.Context, ownerUserID UserID) ([]Tenant, error)
}

// TenantMembershipReader exposes batch membership checks for peer domains that notify or contact tenant members.
type TenantMembershipReader interface {
	// FilterActiveTenantMembers returns which of userIDs are active users that currently belong to an ACTIVE tenantID.
	// Unlike TenantReader.IsTenantMember, administrative suspension does not exclude an ACTIVE tenant;
	// PENDING_DELETION and DELETED tenants always return an empty set.
	FilterActiveTenantMembers(ctx context.Context, tenantID TenantID, userIDs []UserID) (map[UserID]struct{}, error)
}

// MemberCredentialChecker rechecks a previously authenticated member principal and permission without recording activity.
type MemberCredentialChecker interface {
	// CheckMemberCredential verifies that credentialID still authorizes member and principal in tenant with required permission.
	CheckMemberCredential(ctx context.Context, tenant, member, principal uuid.UUID, kind authctx.CredentialKind, credentialID string, required authctx.Permission) error
}

// DirectoryReader exposes read-only customer profile lookups by user ID for peer platform domains.
type DirectoryReader interface {
	// GetUserByIDGlobal fetches a customer user record by ID.
	GetUserByIDGlobal(ctx context.Context, userID UserID) (User, error)
	// ListUsersByIDsGlobal batch-fetches customer user records keyed by UserID.
	ListUsersByIDsGlobal(ctx context.Context, userIDs []UserID) (map[UserID]User, error)
}

// EmailDirectoryReader exposes read-only customer profile lookups by normalized email address.
type EmailDirectoryReader interface {
	// GetUserByEmailGlobal fetches a customer user record by email address (normalized internally).
	GetUserByEmailGlobal(ctx context.Context, email string) (User, error)
	// ListUsersByEmailsGlobal batch-fetches customer user records keyed by normalized email address.
	ListUsersByEmailsGlobal(ctx context.Context, emails []string) (map[string]User, error)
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
	// Handle is the optional globally unique lowercase username, or empty when unset.
	Handle string
	// AvatarObjectKey is the internal object storage key for the user's sanitized WebP avatar, or empty when unset.
	AvatarObjectKey string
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

// Tenant represents the root tenant boundary stored in iam_tenants.
type Tenant struct {
	// ID is the typed identifier of the tenant.
	ID TenantID
	// Slug is the unique URL-safe identifier of the tenant.
	Slug string
	// DisplayName is the human-readable name of the tenant.
	DisplayName string
	// AvatarObjectKey is the internal object storage key for the tenant's sanitized WebP avatar, or empty when unset.
	AvatarObjectKey string
	// CreatedBy identifies the user that originally created the tenant.
	CreatedBy UserID
	// Status tracks active, scheduled-deletion, or purged lifecycle state.
	Status TenantStatus
	// SuspendedAt records when a tenant is under administrative suspension, orthogonal to Status.
	SuspendedAt *time.Time
	// DeleteAfter records the hard-deletion timestamp when a tenant is in deletion grace.
	DeleteAfter *time.Time
	// CreatedAt records when the tenant was created in UTC.
	CreatedAt time.Time
	// UpdatedAt records when the tenant was last modified in UTC.
	UpdatedAt time.Time
}

// TenantMember binds a User to a Tenant with an explicit Role in iam_tenant_members.
type TenantMember struct {
	// TenantID identifies the tenant.
	TenantID TenantID
	// UserID identifies the member user.
	UserID UserID
	// Role is the member assigned RBAC role in the tenant.
	Role Role
	// JoinedAt records when the membership took effect in UTC.
	JoinedAt time.Time
	// Email is the hydrated member email address when joined with iam_users.
	Email string
	// DisplayName is the hydrated member display name when joined with iam_users.
	DisplayName string
	// Handle is the hydrated member lowercase username when joined with iam_users, or empty when unset.
	Handle string
	// AvatarObjectKey is the hydrated member avatar object key when joined with iam_users.
	AvatarObjectKey string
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

// TenantOwnershipTransferResult summarizes an operator-initiated forced tenant ownership transfer.
type TenantOwnershipTransferResult struct {
	// Tenant holds the affected tenant record.
	Tenant Tenant
	// PreviousOwnerUserID identifies the outgoing OWNER demoted to ADMIN, or zero if the tenant had no prior owner.
	PreviousOwnerUserID UserID
	// NewOwner holds the updated membership record for the incoming OWNER.
	NewOwner TenantMember
}

// EmailChangeResult summarizes an operator-initiated customer email address replacement.
type EmailChangeResult struct {
	// User holds the updated customer user record with the new email address.
	User User
	// PreviousEmailNormalized holds the superseded normalized email address.
	PreviousEmailNormalized string
	// PendingEmailChangesAborted counts the in-flight customer email-change ceremonies canceled during cutover.
	PendingEmailChangesAborted int32
	// SessionsRevoked counts the live customer browser sessions that were revoked.
	SessionsRevoked int32
}

// IsSuspended reports whether the tenant is currently under administrative suspension.
func (t Tenant) IsSuspended() bool {
	return t.SuspendedAt != nil
}

// AvatarBaseURL resolves the public serving base URL for avatars.
// When avatarPublicBaseURL is non-empty, it returns the trimmed external CDN or static origin base URL.
// Otherwise, when apiPublicBaseURL is non-empty, it returns <apiPublicBaseURL>/auth/v1/avatars.
// Returns empty string when both inputs are blank.
func AvatarBaseURL(apiPublicBaseURL, avatarPublicBaseURL string) string {
	if cdnBase := strings.TrimRight(strings.TrimSpace(avatarPublicBaseURL), "/"); cdnBase != "" {
		return cdnBase
	}
	if apiBase := strings.TrimRight(strings.TrimSpace(apiPublicBaseURL), "/"); apiBase != "" {
		return apiBase + AvatarRoutePrefix
	}
	return ""
}

// AvatarURL formats an internal avatar object key into its public read-only serving URL
// using a resolved avatar serving base URL returned by AvatarBaseURL.
// Returns empty string when either avatarBaseURL or objectKey is blank.
func AvatarURL(avatarBaseURL, objectKey string) string {
	base := strings.TrimRight(strings.TrimSpace(avatarBaseURL), "/")
	key := strings.TrimLeft(strings.TrimSpace(objectKey), "/")
	if base == "" || key == "" {
		return ""
	}
	return base + "/" + key
}
