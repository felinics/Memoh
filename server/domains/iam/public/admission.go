package public

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// Supported customer tenancy topology, invitation delivery, invitation token formats, and auth outcome modes.
const (
	// TeamInvitationTokenPrefix is the structured token prefix for team-admin-issued membership invitation tokens.
	TeamInvitationTokenPrefix = "mc_tinv"

	invitationTokenRandomLen = 32
	invitationTokenCRCLen    = 6

	// TenancyModeSingle operates the deployment as a single shared default workspace.
	TenancyModeSingle TenancyMode = "single_tenant"
	// TenancyModeMulti allows users to create and belong to multiple isolated tenant teams.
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

	// SignupWorkspaceModeCreatePersonal provisions a new personal team in multi-tenant mode.
	SignupWorkspaceModeCreatePersonal SignupWorkspaceMode = "CREATE_PERSONAL"
	// SignupWorkspaceModeJoinInvitedTeam joins an existing team via a pending team invitation.
	SignupWorkspaceModeJoinInvitedTeam SignupWorkspaceMode = "JOIN_INVITED_TEAM"
	// SignupWorkspaceModeBootstrapInstance bootstraps the unique default workspace in single-tenant mode.
	SignupWorkspaceModeBootstrapInstance SignupWorkspaceMode = "BOOTSTRAP_INSTANCE"
	// SignupWorkspaceModeJoinDefaultTeam joins an already-initialized single-tenant default workspace.
	SignupWorkspaceModeJoinDefaultTeam SignupWorkspaceMode = "JOIN_DEFAULT_TEAM"
)

// AdmissionPolicy holds the effective customer signup admission switches advertised to clients.
type AdmissionPolicy struct {
	// OpenSignup permits any verified email identity to sign up without an invite.
	OpenSignup bool
	// WaitlistEnabled reports whether waitlist admission is enabled by an admission extension.
	WaitlistEnabled bool
	// AllowTeamInviteSignup allows a valid pending team invitation to create a new customer identity when OpenSignup is false.
	AllowTeamInviteSignup bool
}

// TenancyMode controls whether the deployment runs as a single shared workspace or multi-tenant teams.
type TenancyMode string

// InvitationDeliveryMode reports how an invitation link was delivered to the invitee.
type InvitationDeliveryMode string

// SendEmailOTPInput requests a login challenge. ClientIP must come from trusted request metadata.
type SendEmailOTPInput struct {
	// Email is the target email address for OTP delivery.
	Email string
	// TeamInvitationToken is an optional pending team invitation token evaluated during admission checks.
	TeamInvitationToken string `json:"-"`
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
	// TeamDisplayName optionally sets the initial team name when provisioning a new user.
	TeamDisplayName string
	// Code is the one-time passcode submitted by the user.
	Code string
	// TeamInvitationToken is an optional pending team invitation token applied upon signup.
	TeamInvitationToken string `json:"-"`
	// SignupInviteCode is an optional signup invitation code redeemed by an admission extension upon signup.
	SignupInviteCode string `json:"-"`
	// ClientIP is the caller IP recorded on the resulting session.
	ClientIP string
	// UserAgent is the caller User-Agent recorded on the resulting session.
	UserAgent string
}

// AuthOutcome is the typed authentication or signup admission decision returned by customer auth flows.
type AuthOutcome string

// SignupWorkspaceMode describes how a prospective user's initial workspace will be provisioned upon signup completion.
type SignupWorkspaceMode string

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
	// SuggestedTeamName holds the optional initial workspace display name when creating a new team.
	SuggestedTeamName string
	// WorkspaceMode describes how the user's initial workspace will be provisioned.
	WorkspaceMode SignupWorkspaceMode
	// InvitedTeamName holds the inviting team's display name when WorkspaceMode is SignupWorkspaceModeJoinInvitedTeam.
	InvitedTeamName string
	// InvitedRole holds the inviting role when WorkspaceMode is SignupWorkspaceModeJoinInvitedTeam.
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
	// TeamDisplayName optionally overrides the initial workspace display name when creating a new workspace.
	TeamDisplayName string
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
	// Membership holds the active team membership when resolved.
	Membership *Membership
	// Teams lists all active memberships belonging to User.
	Teams []Membership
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
}

// UpdateMyProfileInput updates the authenticated user's mutable profile fields.
type UpdateMyProfileInput struct {
	// UserID identifies the user being updated.
	UserID UserID
	// DisplayName updates the user display name when non-nil.
	DisplayName *string
	// Locale updates the user preferred locale when non-nil.
	Locale *string
}

// ListMyTeamsInput selects a filtered, keyset-paginated page of the caller's team memberships.
type ListMyTeamsInput struct {
	// ActorID identifies the authenticated customer user.
	ActorID UserID
	// Statuses optionally filters memberships by one or more team lifecycle statuses.
	Statuses []TeamStatus
	// PageSize caps the number of returned memberships per page.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListMyTeamsResult carries a keyset-paginated page of team memberships.
type ListMyTeamsResult struct {
	// Items holds the returned team memberships for the current page.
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

// ListTeamMembersInput selects a filtered, keyset-paginated page of team members.
type ListTeamMembersInput struct {
	// TeamActor identifies the target team and acting user.
	TeamActor
	// Roles optionally filters members by one or more role names.
	Roles []Role
	// Query optionally filters members by display name or email substring.
	Query string
	// PageSize caps the number of returned rows.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListTeamMembersResult carries a keyset-paginated page of team members.
type ListTeamMembersResult struct {
	// Items holds the returned team members for the current page.
	Items []TeamMember
	// NextPageToken carries the opaque cursor for fetching the next page, or empty when complete.
	NextPageToken string
	// PrevPageToken carries the opaque cursor for fetching the previous page, or empty on the first page.
	PrevPageToken string
}

// ListTeamInvitationsInput selects a filtered, keyset-paginated page of team invitations.
type ListTeamInvitationsInput struct {
	// TeamActor identifies the target team and acting user.
	TeamActor
	// Statuses optionally filters invitations by one or more lifecycle statuses.
	Statuses []TeamInvitationStatus
	// Query optionally filters invitations by invitee email substring.
	Query string
	// PageSize caps the number of returned rows.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListTeamInvitationsResult carries a keyset-paginated page of team invitations.
type ListTeamInvitationsResult struct {
	// Items holds the returned team invitations for the current page.
	Items []TeamInvitation
	// NextPageToken carries the opaque cursor for fetching the next page, or empty when complete.
	NextPageToken string
	// PrevPageToken carries the opaque cursor for fetching the previous page, or empty on the first page.
	PrevPageToken string
}

// ListTeamAPIKeysInput selects a filtered, keyset-paginated page of team API keys.
type ListTeamAPIKeysInput struct {
	// TeamActor identifies the target team and acting user.
	TeamActor
	// Statuses optionally filters keys by lifecycle status (for example active, revoked, expired).
	Statuses []string
	// Environment optionally filters keys by environment label.
	Environment string
	// Query optionally filters keys by name or key prefix substring.
	Query string
	// PageSize caps the number of returned rows.
	PageSize int32
	// PageToken carries an opaque keyset pagination cursor.
	PageToken string
}

// ListTeamAPIKeysResult carries a keyset-paginated page of team API keys.
type ListTeamAPIKeysResult struct {
	// Items holds the returned team API keys for the current page.
	Items []TeamAPIKey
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
	// Environment optionally filters tokens by environment label.
	Environment string
	// ScopedTeamID optionally filters tokens restricted to a single team.
	ScopedTeamID *TeamID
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

// CreateTeamInput allocates a team for the authenticated user.
type CreateTeamInput struct {
	// OwnerID identifies the initial OWNER user.
	OwnerID UserID
	// Slug is an optional URL-safe identifier for the new team; when empty, it is derived from DisplayName with a collision-resistant suffix.
	Slug string
	// DisplayName is the human-readable team name.
	DisplayName string
}

// UpdateTeamInput updates mutable profile fields on an existing team.
type UpdateTeamInput struct {
	// TeamActor identifies the target team and acting user.
	TeamActor
	// DisplayName updates the team display name when non-nil.
	DisplayName *string
	// Slug updates the URL-safe team slug when non-nil.
	Slug *string
}

// InspectTeamInvitationInput carries an opaque team invitation token and client IP for public preview.
type InspectTeamInvitationInput struct {
	// Token is the raw team invitation token presented by the invitee.
	Token string `json:"-"`
	// ClientIP is the sanitized caller IP used for rate limiting.
	ClientIP string
}

// TeamInvitationPreview exposes unauthenticated team invitation metadata without leaking raw invitee PII.
type TeamInvitationPreview struct {
	// TeamName is the display name of the inviting team.
	TeamName string
	// TeamSlug is the URL-safe slug of the inviting team.
	TeamSlug string
	// Role is the team role granted upon acceptance.
	Role Role
	// MaskedEmail is the privacy-masked invitee email address.
	MaskedEmail string
	// Status is the effective team invitation status (PENDING, ACCEPTED, REVOKED, or EXPIRED).
	Status TeamInvitationStatus
	// ExpiresAt records when the invitation expires in UTC.
	ExpiresAt time.Time
}

// TeamActor identifies a team and the authenticated user, not an asserted role.
type TeamActor struct {
	// TeamID identifies the target team.
	TeamID TeamID
	// ActorID identifies the authenticated acting user.
	ActorID UserID
}

// TeamMemberInput selects a member within a team for a membership mutation.
type TeamMemberInput struct {
	// TeamActor identifies the target team and acting user.
	TeamActor
	// UserID identifies the subject member.
	UserID UserID
}

// UpdateMemberRoleInput selects a non-owner role.
type UpdateMemberRoleInput struct {
	// TeamMemberInput selects the team, acting user, and target member.
	TeamMemberInput
	// Role is the new non-owner role to assign.
	Role Role
}

// CreateTeamInvitationInput requests an email-bound team invitation with a non-owner role.
type CreateTeamInvitationInput struct {
	// TeamActor identifies the team and inviting user.
	TeamActor
	// Email is the invitee email address.
	Email string
	// Role is the role granted if the invitation is accepted.
	Role Role
	// Locale is the preferred BCP-47 locale for the invitation email.
	Locale string
}

// RevokeTeamInvitationInput selects a team invitation in a team the actor manages.
type RevokeTeamInvitationInput struct {
	// TeamActor identifies the team and acting user.
	TeamActor
	// InvitationID identifies the team invitation to revoke.
	InvitationID TeamInvitationID
}

// ResendTeamInvitationInput selects a pending team invitation in a team the actor manages to rotate and re-dispatch.
type ResendTeamInvitationInput struct {
	// TeamActor identifies the team and acting user.
	TeamActor
	// InvitationID identifies the pending team invitation to resend.
	InvitationID TeamInvitationID
	// Locale optionally overrides the preferred BCP-47 locale when the invitee is not yet registered.
	Locale string
}

// RespondTeamInvitationInput uses the authenticated user's verified email to match a team invitation.
type RespondTeamInvitationInput struct {
	// UserID identifies the responding authenticated user.
	UserID UserID
	// Token is the raw team invitation token being accepted or declined.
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
	// TeamDisplayName optionally sets the initial team display name in multi-tenant mode.
	TeamDisplayName string
	// TeamInvitationToken is an optional pending team invitation token applied during signup.
	TeamInvitationToken string `json:"-"`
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

// IssuedTeamInvitation pairs a created or resent team invitation with its delivery mode and optional one-time manual path.
type IssuedTeamInvitation struct {
	// Invitation holds the persisted team invitation metadata.
	Invitation TeamInvitation
	// DeliveryMode reports whether the invitation was emailed or returned as a one-time manual link.
	DeliveryMode InvitationDeliveryMode
	// ManualInvitePath holds the one-time relative invite acceptance path only when DeliveryMode is InvitationDeliveryModeManualLink.
	ManualInvitePath string `json:"-"`
}

// IsTeamInvitationTokenShape validates the checksummed structure of a team-admin-issued membership invitation token.
func IsTeamInvitationTokenShape(token string) bool {
	if len(token) != len(TeamInvitationTokenPrefix)+1+invitationTokenRandomLen+invitationTokenCRCLen {
		return false
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	return ok && prefix == TeamInvitationTokenPrefix
}

// Valid reports whether m is a supported tenancy mode.
func (m TenancyMode) Valid() bool {
	return m == TenancyModeSingle || m == TenancyModeMulti
}

// Valid reports whether m is a supported invitation delivery mode.
func (m InvitationDeliveryMode) Valid() bool {
	return m == InvitationDeliveryModeEmail || m == InvitationDeliveryModeManualLink
}

// Valid reports whether m is a supported signup workspace provisioning mode.
func (m SignupWorkspaceMode) Valid() bool {
	return m == SignupWorkspaceModeCreatePersonal ||
		m == SignupWorkspaceModeJoinInvitedTeam ||
		m == SignupWorkspaceModeBootstrapInstance ||
		m == SignupWorkspaceModeJoinDefaultTeam
}
