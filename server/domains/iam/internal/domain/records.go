package domain

import (
	"encoding/json/jsontext"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
)

// AuthSecurityEvent is an append-only event with masked network and user agent context.
type AuthSecurityEvent struct {
	ID                  uuid.UUID
	OccurredAt          time.Time
	ActorType           string
	ActorID             *uuid.UUID
	ImpersonatorStaffID *uuid.UUID
	ContextTenantID     *uuid.UUID
	Action              string
	TargetType          string
	TargetID            string
	Outcome             string
	IPMasked            string
	UserAgentSummary    string
	Reason              string
	RequestID           string
	TraceID             string
	Metadata            jsontext.Value
}

// TenantPurgeCursor tracks the keyset pagination cursor (delete_after, id) when scanning expired tenants.
type TenantPurgeCursor struct {
	DeleteAfter time.Time
	TenantID    uuid.UUID
}

// ExpiredPendingDeletionTenant holds the minimal identifier and deadline for an overdue PENDING_DELETION tenant.
type ExpiredPendingDeletionTenant struct {
	TenantID    public.TenantID
	DeleteAfter time.Time
}

// Passkey stores the verifier data separately from customer-facing metadata.
type Passkey struct {
	public.Passkey
	UserID          public.UserID
	CredentialID    []byte
	PublicKey       []byte
	AttestationType string
	AAGUID          []byte
	SignCount       int64
	Transports      []string
}

// WebAuthnRegistrationResult carries verified attestation output from a passkey registration ceremony.
type WebAuthnRegistrationResult struct {
	CredentialID    []byte
	PublicKey       []byte
	COSEAlgorithm   string
	AttestationType string
	AAGUID          []byte
	SignCount       int64
	Transports      []string
	BackupEligible  bool
	BackupState     bool
}

// WebAuthnAssertionResult carries verified assertion output from a passkey login, MFA, or step-up ceremony.
type WebAuthnAssertionResult struct {
	CredentialID    []byte
	AssertedCounter uint32
	NewSignCount    int64
	BackupState     bool
}

// OTPChallengeRecord holds pure state for an email OTP ceremony.
// CodeHMAC must never appear in a wire response or log.
type OTPChallengeRecord struct {
	ID               uuid.UUID
	EmailNormalized  string
	Purpose          string
	CodeHMAC         []byte
	MagicTokenSHA256 []byte
	Attempts         int32
	MaxAttempts      int32
	ExpiresAt        time.Time
	ConsumedAt       *time.Time
	Locale           string
	CreatedAt        time.Time
}

// PendingOAuthLinkRecord stores an auto-linked OAuth identity deferred until MFA verification completes.
type PendingOAuthLinkRecord struct {
	UserID        public.UserID `json:"user_id"`
	Provider      string        `json:"provider"`
	Subject       string        `json:"subject"`
	ProviderEmail string        `json:"provider_email"`
	EmailVerified bool          `json:"email_verified"`
}

// MFAChallengeRecord holds pure state for a secondary MFA challenge ticket stored in CeremonyStore.
type MFAChallengeRecord struct {
	ChallengeID      uuid.UUID               `json:"challenge_id"`
	UserID           public.UserID           `json:"user_id"`
	PrimaryMethod    string                  `json:"primary_method"`
	MaxAttempts      int32                   `json:"max_attempts"`
	IPMasked         string                  `json:"ip_masked"`
	UserAgentSummary string                  `json:"user_agent_summary"`
	IssuedAt         time.Time               `json:"issued_at"`
	ExpiresAt        time.Time               `json:"expires_at"`
	PendingOAuthLink *PendingOAuthLinkRecord `json:"pending_oauth_link,omitempty"`
}

// PendingOAuthSignupRecord stores verified external OAuth identity claims deferred until pre-signup completion commits.
type PendingOAuthSignupRecord struct {
	Provider           string `json:"provider"`
	Subject            string `json:"subject"`
	ProviderEmail      string `json:"provider_email"`
	EmailVerified      bool   `json:"email_verified"`
	SkipInitialStepUp  bool   `json:"skip_initial_step_up,omitempty"`
	SuggestedAvatarURL string `json:"suggested_avatar_url,omitempty"`
}

// SignupTicketRecord holds pure ephemeral state for a short-lived pre-signup confirmation ceremony in CeremonyStore.
type SignupTicketRecord struct {
	TicketID              uuid.UUID                 `json:"ticket_id"`
	EmailNormalized       string                    `json:"email_normalized"`
	AuthMethod            string                    `json:"auth_method"`
	SuggestedDisplayName  string                    `json:"suggested_display_name,omitempty"`
	SuggestedTenantName   string                    `json:"suggested_tenant_name,omitempty"`
	TenantInvitationToken string                    `json:"tenant_invitation_token,omitempty"`
	SignupInviteCode      string                    `json:"signup_invite_code,omitempty"`
	Locale                string                    `json:"locale,omitempty"`
	ReturnTo              string                    `json:"return_to,omitempty"`
	IPMasked              string                    `json:"ip_masked,omitempty"`
	UserAgentSummary      string                    `json:"user_agent_summary,omitempty"`
	IssuedAt              time.Time                 `json:"issued_at"`
	ExpiresAt             time.Time                 `json:"expires_at"`
	PendingOAuth          *PendingOAuthSignupRecord `json:"pending_oauth,omitempty"`
}

// EmailChangeRecord holds pure state for an email address change ceremony.
type EmailChangeRecord struct {
	public.EmailChange
	UserID       public.UserID
	OldEmail     string
	NewEmail     string
	NewCodeHMAC  []byte
	CancelDigest []byte
	Status       string
	Attempts     int32
	MaxAttempts  int32
	CreatedAt    time.Time
}

// DeviceAuthorizationRecord holds pure state for an RFC 8628 CLI device grant.
type DeviceAuthorizationRecord struct {
	ID               uuid.UUID
	DeviceCodeSHA256 []byte
	UserCode         string
	ClientName       string
	Status           string
	Scopes           []string
	ScopedTenantID   *public.TenantID
	ApprovedBy       *uuid.UUID
	ApprovedAt       *time.Time
	Interval         int32
	LastPolledAt     *time.Time
	ExpiresAt        time.Time
}
