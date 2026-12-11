package domain

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/domains/iam/public"
)

// OTPChallengeRecord holds pure state for an email OTP ceremony.
// CodeHMAC must never appear in a wire response or log.
type OTPChallengeRecord struct {
	ID              uuid.UUID
	EmailNormalized string
	Purpose         string
	CodeHMAC        []byte
	Attempts        int32
	MaxAttempts     int32
	ExpiresAt       time.Time
	ConsumedAt      *time.Time
	Locale          string
	CreatedAt       time.Time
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

// EmailChangeRecord holds pure state for a two-mailbox email change ceremony.
type EmailChangeRecord struct {
	public.EmailChange
	UserID       public.UserID
	OldEmail     string
	NewEmail     string
	OldCodeHMAC  []byte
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
	ScopedTeamID     *public.TeamID
	ApprovedBy       *uuid.UUID
	Interval         int32
	LastPolledAt     *time.Time
	ExpiresAt        time.Time
}
