package store

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
)

// CredentialRotation holds only the newly minted material and the predecessor grace schedule.
// Ownership, scopes, environment and expiry are inherited from the predecessor in SQL.
type CredentialRotation struct {
	NewID       uuid.UUID
	Prefix      string
	TokenSHA256 []byte
	At          time.Time
	GraceEndsAt time.Time
}

// ResolvedUserCredential carries a candidate session or PAT joined with user status and optional tenant context.
type ResolvedUserCredential struct {
	ID                uuid.UUID
	UserID            public.UserID
	UserStatus        public.UserStatus
	Scopes            []string
	ScopedTenantID    *public.TenantID
	ExpiresAt         time.Time
	AbsoluteExpiresAt time.Time
	GraceEndsAt       *time.Time
	LastUsedAt        *time.Time
	RevokedAt         *time.Time
	TenantStatus      public.TenantStatus
	TenantSuspended   bool
	TenantRole        public.Role
}

// ResolvedTenantAPIKey carries a candidate Tenant API key joined with its owning tenant's status and suspension state.
type ResolvedTenantAPIKey struct {
	Key             public.TenantAPIKey
	TenantStatus    public.TenantStatus
	TenantSuspended bool
}

// WebAuthnChallenge holds the ephemeral state of a single WebAuthn ceremony.
type WebAuthnChallenge struct {
	ID             uuid.UUID  `json:"id"`
	Purpose        string     `json:"purpose"`
	UserID         *uuid.UUID `json:"user_id,omitempty"`
	SessionID      *uuid.UUID `json:"session_id,omitempty"`
	MFAChallengeID *uuid.UUID `json:"mfa_challenge_id,omitempty"`
	SessionJSON    []byte     `json:"session_json"`
	ExpiresAt      time.Time  `json:"expires_at"`
	CreatedAt      time.Time  `json:"created_at"`
}

// TOTPFactor contains the encrypted authenticator secret and replay state.
type TOTPFactor struct {
	UserID           public.UserID
	SecretCiphertext []byte
	VerifiedAt       *time.Time
	LastUsedStep     int64
	UpdatedAt        time.Time
}

// MFAStatus holds raw persisted factor counts and the stored login MFA policy column.
type MFAStatus struct {
	TOTPEnabled            bool
	PasskeyCount           int32
	RecoveryCodesRemaining int32
	HasPassword            bool
	RequireLoginMFA        bool
}

// UserPassword holds a customer's Argon2id PHC password hash and last update timestamp.
type UserPassword struct {
	UserID       public.UserID
	PasswordHash string `json:"-"`
	UpdatedAt    time.Time
}

// InstanceState holds the immutable single-tenant bootstrap singleton record.
type InstanceState struct {
	DefaultTenantID public.TenantID
	InitializedAt   time.Time
}

// RecoveryCode contains only the verifier for an unused recovery code.
type RecoveryCode struct {
	ID   uuid.UUID
	HMAC []byte
}

// OAuthState records a short-lived, browser-bound authorization attempt stored in CeremonyStore.
type OAuthState struct {
	ID                   uuid.UUID  `json:"id"`
	Plane                string     `json:"plane"`
	Provider             string     `json:"provider"`
	Intent               string     `json:"intent"`
	StateSHA256          []byte     `json:"state_sha256"`
	BrowserBindingSHA256 []byte     `json:"browser_binding_sha256"`
	Verifier             string     `json:"verifier"`
	Nonce                string     `json:"nonce"`
	InitiatorUserID      *uuid.UUID `json:"initiator_user_id,omitempty"`
	InitiatorSessionID   *uuid.UUID `json:"initiator_session_id,omitempty"`
	InviteToken          string     `json:"invite_token,omitempty"`
	SignupInviteCode     string     `json:"signup_invite_code,omitempty"`
	ReturnTo             string     `json:"return_to,omitempty"`
	Locale               string     `json:"locale,omitempty"`
	ExpiresAt            time.Time  `json:"expires_at"`
}

// OTPChallengeContext holds ephemeral signup admission credentials bound to an email OTP / magic link challenge
// in CeremonyStore so magic link redemption never carries sensitive tokens in URL query parameters.
type OTPChallengeContext struct {
	TenantInvitationToken string    `json:"tenant_invitation_token,omitempty"`
	SignupInviteCode      string    `json:"signup_invite_code,omitempty"`
	ExpiresAt             time.Time `json:"expires_at"`
}

// OAuthIdentity binds a provider subject to its owning customer.
type OAuthIdentity struct {
	public.OAuthIdentity
	UserID        public.UserID
	Subject       string
	EmailVerified bool
}

// ErasedCredentials carries deleted token digests for post-commit cache eviction.
type ErasedCredentials struct {
	Sessions [][]byte
	PATs     [][]byte
}

// RevokedSessionInfo summarizes a single revoked session row for hook dispatch and negative-cache eviction.
type RevokedSessionInfo struct {
	ID            uuid.UUID
	UserID        public.UserID
	SessionSource string
	LinkTenantID  *public.TenantID
	TokenSHA256   []byte
}

// ResolvedNativeTicket carries a short-lived native ticket joined with its parent native session and owning user.
type ResolvedNativeTicket struct {
	ID                       uuid.UUID
	SessionID                uuid.UUID
	UserID                   public.UserID
	TenantID                 *public.TenantID
	Audience                 public.NativeTicketAudience
	ContextGeneration        int64
	WorkspaceCredentialID    *uuid.UUID
	ExpiresAt                time.Time
	SessionSource            string
	SessionActiveTenantID    *public.TenantID
	SessionLinkTenantID      *public.TenantID
	SessionContextGeneration int64
	SessionExpiresAt         time.Time
	SessionAbsoluteExpiresAt time.Time
	SessionRevokedAt         *time.Time
	UserStatus               public.UserStatus
}

// ListUserMembershipsFilter narrows keyset-paginated actor-scoped tenant membership queries.
type ListUserMembershipsFilter struct {
	UserID      public.UserID
	Statuses    []string
	VisibleOnly bool
	CursorTs    *time.Time
	CursorID    *uuid.UUID
	Backward    bool
	Limit       int32
}

// ListSessionsFilter narrows keyset-paginated active customer session queries.
type ListSessionsFilter struct {
	UserID   public.UserID
	At       time.Time
	CursorTs *time.Time
	CursorID *uuid.UUID
	Backward bool
	Limit    int32
}

// SessionDeviceSnapshot holds recent session device and masked IP context for new-device sign-in checks.
type SessionDeviceSnapshot struct {
	UserAgentSummary string
	IPMasked         string
}

// ListTenantMembersFilter narrows keyset-paginated tenant member queries.
type ListTenantMembersFilter struct {
	TenantID     public.TenantID
	Roles        []string
	QueryLike    string
	HandleLike   string
	CursorTs     *time.Time
	CursorUserID *uuid.UUID
	Backward     bool
	Limit        int32
}

// ListTenantInvitationsFilter narrows keyset-paginated tenant invitation queries.
type ListTenantInvitationsFilter struct {
	TenantID  public.TenantID
	Statuses  []string
	Now       time.Time
	QueryLike string
	CursorTs  *time.Time
	CursorID  *uuid.UUID
	Backward  bool
	Limit     int32
}

// ListTenantAPIKeysFilter narrows keyset-paginated tenant API key queries.
type ListTenantAPIKeysFilter struct {
	TenantID  public.TenantID
	Statuses  []string
	Now       time.Time
	QueryLike string
	CursorTs  *time.Time
	CursorID  *uuid.UUID
	Backward  bool
	Limit     int32
}

// ListPATsFilter narrows keyset-paginated personal access token queries.
type ListPATsFilter struct {
	UserID         public.UserID
	Statuses       []string
	Now            time.Time
	ScopedTenantID *uuid.UUID
	QueryLike      string
	CursorTs       *time.Time
	CursorID       *uuid.UUID
	Backward       bool
	Limit          int32
}
