package public

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// Supported customer tenancy topology, invitation delivery, invitation token formats, and auth outcome modes.
const (
	// TenantInvitationTokenPrefix is the structured token prefix for tenant-admin-issued membership invitation tokens.
	TenantInvitationTokenPrefix = "mc_tinv"

	invitationTokenRandomLen = 32
	invitationTokenCRCLen    = 6

	// TenancyModeSingle operates the deployment as a single shared default tenant.
	TenancyModeSingle TenancyMode = "single_tenant"
	// TenancyModeMulti allows users to create and belong to multiple isolated tenants.
	TenancyModeMulti TenancyMode = "multi_tenant"

	// InvitationDeliveryModeEmail indicates the invitation link was enqueued for outbound email delivery.
	InvitationDeliveryModeEmail InvitationDeliveryMode = "EMAIL"
	// InvitationDeliveryModeManualLink indicates no outbound mailer is configured and the caller must share ManualInvitePath directly.
	InvitationDeliveryModeManualLink InvitationDeliveryMode = "MANUAL_LINK"

	// AuthOutcomeAuthenticated indicates full authentication succeeded and a session was issued.
	AuthOutcomeAuthenticated AuthOutcome = "AUTHENTICATED"
	// AuthOutcomeWaitlistRequired indicates new signup is blocked behind waitlist admission.
	AuthOutcomeWaitlistRequired AuthOutcome = "WAITLIST_REQUIRED"
	// AuthOutcomeInviteRequired indicates new signup requires an invitation.
	AuthOutcomeInviteRequired AuthOutcome = "INVITE_REQUIRED"
	// AuthOutcomeMFARequired indicates primary authentication succeeded and second-factor step-up is required.
	AuthOutcomeMFARequired AuthOutcome = "MFA_REQUIRED"
	// AuthOutcomeSignupRequired indicates verified email ownership requires explicit pre-signup consent and completion.
	AuthOutcomeSignupRequired AuthOutcome = "SIGNUP_REQUIRED"

	// SignupTenantModeCreatePersonal provisions a new personal tenant in multi-tenant mode.
	SignupTenantModeCreatePersonal SignupTenantMode = "CREATE_PERSONAL"
	// SignupTenantModeJoinInvitedTenant joins an existing tenant via a pending tenant invitation.
	SignupTenantModeJoinInvitedTenant SignupTenantMode = "JOIN_INVITED_TENANT"
	// SignupTenantModeBootstrapInstance bootstraps the unique default tenant in single-tenant mode.
	SignupTenantModeBootstrapInstance SignupTenantMode = "BOOTSTRAP_INSTANCE"
	// SignupTenantModeJoinDefaultTenant joins an already-initialized single-tenant default tenant.
	SignupTenantModeJoinDefaultTenant SignupTenantMode = "JOIN_DEFAULT_TENANT"
)

// AdmissionPolicy holds the effective customer signup admission switches advertised to clients.
type AdmissionPolicy struct {
	// OpenSignup permits any verified email identity to sign up without an invite.
	OpenSignup bool
	// WaitlistEnabled reports whether waitlist admission is enabled by an admission extension.
	WaitlistEnabled bool
	// AllowTenantInviteSignup allows a valid pending tenant invitation to create a new customer identity when OpenSignup is false.
	AllowTenantInviteSignup bool
}

// TenancyMode controls whether the deployment runs as a single shared default tenant or multiple isolated tenants.
type TenancyMode string

// InvitationDeliveryMode reports how an invitation link was delivered to the invitee.
type InvitationDeliveryMode string

// SendEmailOTPInput requests a login challenge. ClientIP must come from trusted request metadata.
type SendEmailOTPInput struct {
	// Email is the target email address for OTP delivery.
	Email string
	// TenantInvitationToken is an optional pending tenant invitation token evaluated during admission checks.
	TenantInvitationToken string `json:"-"`
	// SignupInviteCode is an optional signup invitation code evaluated by an admission extension.
	SignupInviteCode string `json:"-"`
	// ClientIP is the caller IP used for rate limiting and audit logging.
	ClientIP string
	// Locale is the preferred BCP-47 locale for the OTP email.
	Locale string
}

// SendEmailOTPResult is identical in shape whether or not the email was sent.
type SendEmailOTPResult struct {
	// ChallengeID identifies the created OTP challenge for verification submission.
	ChallengeID uuid.UUID
	// ExpiresAt records when the OTP challenge expires in UTC.
	ExpiresAt time.Time
}

// VerifyEmailOTPInput verifies ownership of the email bound to the challenge.
type VerifyEmailOTPInput struct {
	// ChallengeID identifies the OTP challenge being verified.
	ChallengeID uuid.UUID
	// Email is the email address bound to the challenge.
	Email string
	// UserDisplayName optionally sets the display name when provisioning a new user.
	UserDisplayName string
	// TenantDisplayName optionally sets the initial tenant name when provisioning a new user.
	TenantDisplayName string
	// Code is the one-time passcode submitted by the user.
	Code string
	// TenantInvitationToken is an optional pending tenant invitation token applied upon signup.
	TenantInvitationToken string `json:"-"`
	// SignupInviteCode is an optional signup invitation code redeemed by an admission extension upon signup.
	SignupInviteCode string `json:"-"`
	// ClientIP is the caller IP recorded on the resulting session.
	ClientIP string
	// UserAgent is the caller User-Agent recorded on the resulting session.
	UserAgent string
}

// VerifyEmailMagicLinkInput verifies ownership of the email bound to a one-click magic link token.
type VerifyEmailMagicLinkInput struct {
	// MagicToken is the raw bearer magic link token presented from the login email URL.
	MagicToken string `json:"-"`
	// UserDisplayName optionally sets the display name when provisioning a new user.
	UserDisplayName string
	// TenantDisplayName optionally sets the initial tenant name when provisioning a new user.
	TenantDisplayName string
	// TenantInvitationToken is an optional pending tenant invitation token applied upon signup.
	TenantInvitationToken string `json:"-"`
	// SignupInviteCode is an optional signup invitation code redeemed by an admission extension upon signup.
	SignupInviteCode string `json:"-"`
	// ClientIP is the caller IP recorded on the resulting session.
	ClientIP string
	// UserAgent is the caller User-Agent recorded on the resulting session.
	UserAgent string
}

// AuthOutcome is the typed authentication or signup admission decision returned by customer auth flows.
type AuthOutcome string

// SignupTenantMode describes how a prospective user's initial tenant will be provisioned upon signup completion.
type SignupTenantMode string

// LegalDocument describes a server-required legal agreement shown during pre-signup consent.
type LegalDocument struct {
	// Type is the canonical snake_case legal document identifier (for example terms_of_service).
	Type string
	// Version is the immutable document version string required by the deployment.
	Version string
	// URL is the validated relative or HTTPS URL where the user can read the document.
	URL string
}

// AcceptedLegalDocument records one explicit legal agreement submitted by a prospective user.
type AcceptedLegalDocument struct {
	// Type is the canonical snake_case legal document identifier accepted by the user.
	Type string
	// Version is the exact document version string accepted by the user.
	Version string
}

// LegalAcceptance is an immutable persisted legal agreement acceptance record for a user.
type LegalAcceptance struct {
	// ID uniquely identifies the acceptance record.
	ID uuid.UUID
	// UserID identifies the user who accepted the legal document.
	UserID UserID
	// DocumentType is the canonical snake_case legal document identifier.
	DocumentType string
	// DocumentVersion is the exact document version string accepted by the user.
	DocumentVersion string
	// DocumentURL is the server-configured document URL snapshot at acceptance time.
	DocumentURL string
	// AcceptedAt records when the user accepted the document in UTC.
	AcceptedAt time.Time
	// IPMasked holds the privacy-masked client IP address recorded at acceptance time.
	IPMasked string
	// UserAgentSummary holds the truncated client User-Agent summary recorded at acceptance time.
	UserAgentSummary string
	// SignupMethod identifies the primary signup flow (EMAIL_OTP, OAUTH, or PASSWORD).
	SignupMethod string
}

// PendingSignup describes the verified identity and live consent requirements bound to a short-lived signup ticket.
type PendingSignup struct {
	// Email is the verified normalized email address for the pending signup.
	Email string
	// AuthMethod identifies the primary authentication flow that verified the email (EMAIL_OTP or OAUTH).
	AuthMethod string
	// OAuthProvider holds the lowercase OAuth provider name when AuthMethod is OAUTH.
	OAuthProvider string
	// SuggestedDisplayName holds the optional initial display name suggested from OAuth, OTP input, or admission records.
	SuggestedDisplayName string
	// SuggestedTenantName holds the optional initial tenant display name when creating a new tenant.
	SuggestedTenantName string
	// TenantMode describes how the user's initial tenant will be provisioned.
	TenantMode SignupTenantMode
	// InvitedTenantName holds the inviting tenant's display name when TenantMode is SignupTenantModeJoinInvitedTenant.
	InvitedTenantName string
	// InvitedRole holds the inviting role when TenantMode is SignupTenantModeJoinInvitedTenant.
	InvitedRole Role
	// Locale holds the resolved BCP-47 locale tag for the pending signup.
	Locale string
	// ReturnTo holds the validated safe relative post-signup redirect path.
	ReturnTo string
	// RequiredLegalDocuments lists the live server-required legal agreements that must be accepted before completion.
	RequiredLegalDocuments []LegalDocument
	// ExpiresAt records when the underlying signup completion ticket expires in UTC.
	ExpiresAt time.Time
}

// CompleteSignupInput carries the caller's confirmed profile fields and explicit legal acceptances for a signup ticket.
type CompleteSignupInput struct {
	// SignupTicket is the raw one-time pre-signup completion ticket resolved from the HttpOnly ceremony cookie.
	SignupTicket string `json:"-"`
	// DisplayName optionally overrides the user's initial display name.
	DisplayName string
	// TenantDisplayName optionally overrides the initial tenant display name when creating a new tenant.
	TenantDisplayName string
	// Locale optionally overrides the user's preferred BCP-47 locale tag.
	Locale string
	// AcceptedAgreements lists the explicit legal document types and versions accepted by the caller.
	AcceptedAgreements []AcceptedLegalDocument
	// Client holds sanitized client IP and User-Agent metadata for rate limiting, legal evidence, and session issuance.
	Client LoginClient
}

// CompleteSignupResult pairs the login outcome of CompleteSignup with the safe relative post-signup return path.
type CompleteSignupResult struct {
	// LoginResult holds the authentication outcome, provisioned user, memberships, and issued browser session.
	LoginResult
	// ReturnTo holds the validated safe relative post-signup redirect path from the ceremony ticket.
	ReturnTo string
}

// LoginResult carries the session bearer token once, for the caller's cookie issuance only.
type LoginResult struct {
	// Outcome classifies the authentication result.
	Outcome AuthOutcome
	// User holds the authenticated user record when known.
	User User
	// Membership holds the active tenant membership when resolved.
	Membership *Membership
	// Tenants lists all active memberships belonging to User.
	Tenants []Membership
	// Session holds persisted metadata for the newly created session.
	Session Session
	// SessionToken is the raw bearer token issued once for cookie/header transport.
	SessionToken string `json:"-"`
	// MFATicket is the short-lived step-up challenge token issued when Outcome is AuthOutcomeMFARequired.
	MFATicket string `json:"-"`
	// MFAMethods lists available second-factor methods when Outcome is AuthOutcomeMFARequired.
	MFAMethods []string
	// SignupTicket is the short-lived pre-signup ticket issued once for HttpOnly cookie transport when Outcome is AuthOutcomeSignupRequired.
	SignupTicket string `json:"-"`
	// AdmissionTicket is an optional short-lived ticket issued once for HttpOnly cookie transport when restricted signup admission pauses a verified identity.
	AdmissionTicket string `json:"-"`
	// AdmissionTicketTTL is the authoritative lifetime of AdmissionTicket supplied by the admission ticket issuer.
	AdmissionTicketTTL time.Duration
	// RecoveryCodesRemaining reports how many unused recovery codes remain after completing an MFA challenge with a recovery code.
	RecoveryCodesRemaining int32
	// UsedRecoveryCode reports whether the MFA challenge was completed using a backup recovery code.
	UsedRecoveryCode bool
}

// UpdateMyProfileInput updates the authenticated user's mutable profile fields.
type UpdateMyProfileInput struct {
	// UserID identifies the user being updated.
	UserID UserID
	// DisplayName updates the user display name when non-nil.
	DisplayName *string
	// Locale updates the user preferred locale when non-nil.
	Locale *string
	// Handle updates the user handle when non-nil; an empty or whitespace-only value clears the handle.
	Handle *string
}

// ListMyTenantsInput selects a filtered, keyset-paginated page of the caller's tenant memberships.
type ListMyTenantsInput struct {
	// ActorID identifies the authenticated customer user.
	ActorID UserID
	// Statuses optionally filters memberships by one or more tenant lifecycle statuses.
	Statuses []TenantStatus
	// PageSize caps the number of returned memberships per page.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListMyTenantsResult carries a keyset-paginated page of tenant memberships.
type ListMyTenantsResult struct {
	// Items holds the returned tenant memberships for the current page.
	Items []Membership
	// NextPageToken carries the opaque cursor for fetching the next page, or empty when complete.
	NextPageToken string
	// PrevPageToken carries the opaque cursor for fetching the previous page, or empty on the first page.
	PrevPageToken string
}

// ListSessionsInput selects a keyset-paginated page of the caller's active browser sessions.
type ListSessionsInput struct {
	// UserID identifies the authenticated customer user.
	UserID UserID
	// CurrentSessionID identifies the caller's active session for Current flagging.
	CurrentSessionID uuid.UUID
	// PageSize caps the number of returned sessions per page.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListSessionsResult carries a keyset-paginated page of active browser sessions.
type ListSessionsResult struct {
	// Items holds the returned active sessions for the current page.
	Items []SessionView
	// NextPageToken carries the opaque cursor for fetching the next page, or empty when complete.
	NextPageToken string
	// PrevPageToken carries the opaque cursor for fetching the previous page, or empty on the first page.
	PrevPageToken string
}

// ListTenantMembersInput selects a filtered, keyset-paginated page of tenant members.
type ListTenantMembersInput struct {
	// TenantActor identifies the target tenant and acting user.
	TenantActor
	// Roles optionally filters members by one or more role names.
	Roles []Role
	// Query optionally filters members by display name, handle, or email substring.
	Query string
	// PageSize caps the number of returned rows.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListTenantMembersResult carries a keyset-paginated page of tenant members.
type ListTenantMembersResult struct {
	// Items holds the returned tenant members for the current page.
	Items []TenantMember
	// NextPageToken carries the opaque cursor for fetching the next page, or empty when complete.
	NextPageToken string
	// PrevPageToken carries the opaque cursor for fetching the previous page, or empty on the first page.
	PrevPageToken string
}

// ListTenantInvitationsInput selects a filtered, keyset-paginated page of tenant invitations.
type ListTenantInvitationsInput struct {
	// TenantActor identifies the target tenant and acting user.
	TenantActor
	// Statuses optionally filters invitations by one or more lifecycle statuses.
	Statuses []TenantInvitationStatus
	// Query optionally filters invitations by invitee email substring.
	Query string
	// PageSize caps the number of returned rows.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListTenantInvitationsResult carries a keyset-paginated page of tenant invitations.
type ListTenantInvitationsResult struct {
	// Items holds the returned tenant invitations for the current page.
	Items []TenantInvitation
	// NextPageToken carries the opaque cursor for fetching the next page, or empty when complete.
	NextPageToken string
	// PrevPageToken carries the opaque cursor for fetching the previous page, or empty on the first page.
	PrevPageToken string
}

// ListTenantAPIKeysInput selects a filtered, keyset-paginated page of tenant API keys.
type ListTenantAPIKeysInput struct {
	// TenantActor identifies the target tenant and acting user.
	TenantActor
	// Statuses optionally filters keys by lifecycle status (for example active, revoked, expired).
	Statuses []string
	// Query optionally filters keys by name or key prefix substring.
	Query string
	// PageSize caps the number of returned rows.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListTenantAPIKeysResult carries a keyset-paginated page of tenant API keys.
type ListTenantAPIKeysResult struct {
	// Items holds the returned tenant API keys for the current page.
	Items []TenantAPIKey
	// NextPageToken carries the opaque cursor for fetching the next page, or empty when complete.
	NextPageToken string
	// PrevPageToken carries the opaque cursor for fetching the previous page, or empty on the first page.
	PrevPageToken string
}

// ListPersonalAccessTokensInput selects a filtered, keyset-paginated page of user PATs.
type ListPersonalAccessTokensInput struct {
	// UserID identifies the owning user.
	UserID UserID
	// Statuses optionally filters tokens by lifecycle status (for example active, revoked, expired).
	Statuses []string
	// ScopedTenantID optionally filters tokens restricted to a single tenant.
	ScopedTenantID *TenantID
	// Query optionally filters tokens by name or token prefix substring.
	Query string
	// PageSize caps the number of returned rows.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListPersonalAccessTokensResult carries a keyset-paginated page of user PATs.
type ListPersonalAccessTokensResult struct {
	// Items holds the returned personal access tokens for the current page.
	Items []PersonalAccessToken
	// NextPageToken carries the opaque cursor for fetching the next page, or empty when complete.
	NextPageToken string
	// PrevPageToken carries the opaque cursor for fetching the previous page, or empty on the first page.
	PrevPageToken string
}

// SessionView identifies the current session without exposing a bearer credential.
type SessionView struct {
	// Session holds the underlying persisted session metadata.
	Session
	// Current reports whether this session matches the caller's active credential.
	Current bool
}

// CreateTenantInput allocates a tenant for the authenticated user.
type CreateTenantInput struct {
	// OwnerID identifies the initial OWNER user.
	OwnerID UserID
	// Slug is an optional URL-safe identifier for the new tenant; when empty, it is derived from DisplayName with a collision-resistant suffix.
	Slug string
	// DisplayName is the human-readable tenant name.
	DisplayName string
}

// UpdateTenantInput updates mutable profile fields on an existing tenant.
type UpdateTenantInput struct {
	// TenantActor identifies the target tenant and acting user.
	TenantActor
	// DisplayName updates the tenant display name when non-nil.
	DisplayName *string
	// Slug updates the URL-safe tenant slug when non-nil.
	Slug *string
}

// InspectTenantInvitationInput carries an opaque tenant invitation token and client IP for public preview.
type InspectTenantInvitationInput struct {
	// Token is the raw tenant invitation token presented by the invitee.
	Token string `json:"-"`
	// ClientIP is the sanitized caller IP used for rate limiting.
	ClientIP string
}

// TenantInvitationPreview exposes unauthenticated tenant invitation metadata without leaking raw invitee PII.
type TenantInvitationPreview struct {
	// TenantName is the display name of the inviting tenant.
	TenantName string
	// TenantSlug is the URL-safe slug of the inviting tenant.
	TenantSlug string
	// Role is the tenant role granted upon acceptance.
	Role Role
	// MaskedEmail is the privacy-masked invitee email address.
	MaskedEmail string
	// Status is the effective tenant invitation status (PENDING, ACCEPTED, REVOKED, or EXPIRED).
	Status TenantInvitationStatus
	// ExpiresAt records when the invitation expires in UTC.
	ExpiresAt time.Time
}

// TenantActor identifies a tenant and the authenticated user, not an asserted role.
type TenantActor struct {
	// TenantID identifies the target tenant.
	TenantID TenantID
	// ActorID identifies the authenticated acting user.
	ActorID UserID
}

// TenantMemberInput selects a member within a tenant for a membership mutation.
type TenantMemberInput struct {
	// TenantActor identifies the target tenant and acting user.
	TenantActor
	// UserID identifies the subject member.
	UserID UserID
}

// UpdateMemberRoleInput selects a non-owner role.
type UpdateMemberRoleInput struct {
	// TenantMemberInput selects the tenant, acting user, and target member.
	TenantMemberInput
	// Role is the new non-owner role to assign.
	Role Role
}

// CreateTenantInvitationInput requests an email-bound tenant invitation with a non-owner role.
type CreateTenantInvitationInput struct {
	// TenantActor identifies the tenant and inviting user.
	TenantActor
	// Email is the invitee email address.
	Email string
	// Role is the role granted if the invitation is accepted.
	Role Role
	// Locale is the preferred BCP-47 locale for the invitation email.
	Locale string
}

// RevokeTenantInvitationInput selects a tenant invitation in a tenant the actor manages.
type RevokeTenantInvitationInput struct {
	// TenantActor identifies the tenant and acting user.
	TenantActor
	// InvitationID identifies the tenant invitation to revoke.
	InvitationID TenantInvitationID
}

// ResendTenantInvitationInput selects a pending tenant invitation in a tenant the actor manages to rotate and re-dispatch.
type ResendTenantInvitationInput struct {
	// TenantActor identifies the tenant and acting user.
	TenantActor
	// InvitationID identifies the pending tenant invitation to resend.
	InvitationID TenantInvitationID
	// Locale optionally overrides the preferred BCP-47 locale when the invitee is not yet registered.
	Locale string
}

// RespondTenantInvitationInput uses the authenticated user's verified email to match a tenant invitation.
type RespondTenantInvitationInput struct {
	// UserID identifies the responding authenticated user.
	UserID UserID
	// Token is the raw tenant invitation token being accepted or declined.
	Token string `json:"-"`
}

// RegisterWithPasswordInput requests customer signup using a local email and password.
type RegisterWithPasswordInput struct {
	// Email is the caller email address used as the account login identifier.
	Email string
	// Password is the raw plaintext password submitted for Argon2id hashing.
	Password string `json:"-"`
	// DisplayName optionally sets the user human-readable display name.
	DisplayName string
	// TenantDisplayName optionally sets the initial tenant display name in multi-tenant mode.
	TenantDisplayName string
	// TenantInvitationToken is an optional pending tenant invitation token applied during signup.
	TenantInvitationToken string `json:"-"`
	// SignupInviteCode is an optional signup invitation code redeemed by an admission extension during signup.
	SignupInviteCode string `json:"-"`
	// Locale is the caller preferred BCP-47 locale tag.
	Locale string
	// AcceptedAgreements lists the explicit legal document types and versions accepted by the caller.
	AcceptedAgreements []AcceptedLegalDocument
	// Client holds sanitized client IP and User-Agent metadata for rate limiting and session issuance.
	Client LoginClient
}

// LoginWithPasswordInput requests customer authentication using a local email and password.
type LoginWithPasswordInput struct {
	// Email is the account email address being authenticated.
	Email string
	// Password is the raw plaintext password submitted for verification.
	Password string `json:"-"`
	// Client holds sanitized client IP and User-Agent metadata for rate limiting and session issuance.
	Client LoginClient
}

// ChangePasswordInput sets or rotates the authenticated customer's local password.
type ChangePasswordInput struct {
	// Actor identifies the authenticated customer user and active browser session.
	Actor SessionActor
	// CurrentPassword is the user existing password when rotating an already-configured password.
	CurrentPassword string `json:"-"`
	// NewPassword is the new raw plaintext password to hash and store.
	NewPassword string `json:"-"`
	// RevokeOtherSessions revokes all other active browser sessions for the user when true.
	RevokeOtherSessions bool
}

// UploadMyAvatarInput uploads and sanitizes a new avatar image for the authenticated customer.
type UploadMyAvatarInput struct {
	// UserID identifies the authenticated customer user.
	UserID UserID
	// ImageData carries the raw uploaded image bytes (at most 2 MiB).
	ImageData []byte `json:"-"`
	// ContentType optionally declares the uploaded image MIME type for pre-validation.
	ContentType string
}

// UploadTenantAvatarInput uploads and sanitizes a new avatar image for the target tenant.
type UploadTenantAvatarInput struct {
	// TenantActor identifies the target tenant and authenticated acting member.
	TenantActor
	// ImageData carries the raw uploaded image bytes (at most 2 MiB).
	ImageData []byte `json:"-"`
	// ContentType optionally declares the uploaded image MIME type for pre-validation.
	ContentType string
}

// IssuedTenantInvitation pairs a created or resent tenant invitation with its delivery mode and optional one-time manual path.
type IssuedTenantInvitation struct {
	// Invitation holds the persisted tenant invitation metadata.
	Invitation TenantInvitation
	// DeliveryMode reports whether the invitation was emailed or returned as a one-time manual link.
	DeliveryMode InvitationDeliveryMode
	// ManualInvitePath holds the one-time relative invite acceptance path only when DeliveryMode is InvitationDeliveryModeManualLink.
	ManualInvitePath string `json:"-"`
}

// IsTenantInvitationTokenShape validates the checksummed structure of a tenant-admin-issued membership invitation token.
func IsTenantInvitationTokenShape(token string) bool {
	if len(token) != len(TenantInvitationTokenPrefix)+1+invitationTokenRandomLen+invitationTokenCRCLen {
		return false
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	return ok && prefix == TenantInvitationTokenPrefix
}

// Valid reports whether m is a supported tenancy mode.
func (m TenancyMode) Valid() bool {
	return m == TenancyModeSingle || m == TenancyModeMulti
}

// Valid reports whether m is a supported invitation delivery mode.
func (m InvitationDeliveryMode) Valid() bool {
	return m == InvitationDeliveryModeEmail || m == InvitationDeliveryModeManualLink
}

// Valid reports whether m is a supported signup tenant provisioning mode.
func (m SignupTenantMode) Valid() bool {
	return m == SignupTenantModeCreatePersonal ||
		m == SignupTenantModeJoinInvitedTenant ||
		m == SignupTenantModeBootstrapInstance ||
		m == SignupTenantModeJoinDefaultTenant
}
