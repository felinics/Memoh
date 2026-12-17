package public

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	// EmailChangeCancelPath is the public, non-mutating confirmation page linked in security mail.
	EmailChangeCancelPath = "/auth/email-change/cancel"

	emailChangeCancelPrefix    = "mc_ecc"
	emailChangeCancelRandomLen = 32
	emailChangeCancelCRCLen    = 6
)

// EmailChange describes the uniform result of beginning an email change.
type EmailChange struct {
	// RequestID identifies the pending email change confirmation workflow.
	RequestID uuid.UUID
	// RequiresOldEmailConfirmation reports whether the current email must also confirm the change.
	RequiresOldEmailConfirmation bool
	// ExpiresAt records when the pending email change expires in UTC.
	ExpiresAt time.Time
}

// PendingEmailChange describes an active, unexpired in-flight primary email change request.
type PendingEmailChange struct {
	// RequestID identifies the pending email change confirmation workflow.
	RequestID uuid.UUID
	// NewEmail is the candidate replacement email address awaiting confirmation.
	NewEmail string
	// RequiresOldEmailConfirm reports whether the current email must also confirm the change.
	RequiresOldEmailConfirm bool
	// OldEmailConfirmedAt records when the current email confirmed the change, if confirmed.
	OldEmailConfirmedAt *time.Time
	// NewEmailConfirmedAt records when the candidate new email confirmed the change, if confirmed.
	NewEmailConfirmedAt *time.Time
	// ExpiresAt records when the pending email change expires in UTC.
	ExpiresAt time.Time
	// CreatedAt records when the email change request was created in UTC.
	CreatedAt time.Time
}

// EmailChangeProof is the caller's proof of control of the required mailboxes.
type EmailChangeProof struct {
	// RequestID identifies the pending email change request.
	RequestID uuid.UUID
	// NewCode is the verification code sent to the candidate new email address.
	NewCode string
	// OldCode is the verification code sent to the current email address when required.
	OldCode string
}

// RotatedSession carries the replacement cookie only as far as the HTTP transport.
type RotatedSession struct {
	// Token is the replacement raw session secret returned once for cookie rotation.
	Token string `json:"-"`
	// ExpiresAt records when the rotated session expires in UTC.
	ExpiresAt time.Time
}

// TeamLifecycleState carries a minimal, secret-free team lifecycle snapshot for internal reconciliation.
type TeamLifecycleState struct {
	// Found reports whether a team record exists for TeamID.
	Found bool
	// TeamID is the canonical typed identifier of the queried team.
	TeamID TeamID
	// Status records the team lifecycle state (ACTIVE, PENDING_DELETION, or DELETED), or empty when not found.
	Status TeamStatus
	// Suspended reports whether the team is currently under administrative suspension.
	Suspended bool
	// SuspendedAt records when the team was suspended in UTC, if currently suspended.
	SuspendedAt *time.Time
	// DeleteAfter records the hard-deletion deadline in UTC when Status is PENDING_DELETION.
	DeleteAfter *time.Time
	// ResolvedAt records the server UTC timestamp at which the snapshot was evaluated.
	ResolvedAt time.Time
}

// UserLifecycleState carries a minimal, secret-free user lifecycle snapshot for internal reconciliation.
type UserLifecycleState struct {
	// Found reports whether a user record exists for UserID.
	Found bool
	// UserID is the canonical typed identifier of the queried user.
	UserID UserID
	// Status records the user lifecycle state (ACTIVE, SUSPENDED, or DELETED_TOMBSTONE), or empty when not found.
	Status UserStatus
	// Suspended reports whether the user account is suspended.
	Suspended bool
	// SuspendedAt records the suspension timestamp in UTC when Suspended is true.
	SuspendedAt *time.Time
	// ResolvedAt records the server UTC timestamp at which the snapshot was evaluated.
	ResolvedAt time.Time
}

// LifecycleReader exposes headless read-only team and user lifecycle snapshots for out-of-process or background reconciliation.
type LifecycleReader interface {
	// GetTeamLifecycleState returns the authoritative lifecycle snapshot for teamID.
	GetTeamLifecycleState(ctx context.Context, teamID TeamID) (TeamLifecycleState, error)
	// GetUserLifecycleState returns the authoritative lifecycle snapshot for userID.
	GetUserLifecycleState(ctx context.Context, userID UserID) (UserLifecycleState, error)
}

// IsEmailChangeCancelTokenShape validates the checksummed structure of an email change cancel token.
func IsEmailChangeCancelTokenShape(token string) bool {
	if len(token) != len(emailChangeCancelPrefix)+1+emailChangeCancelRandomLen+emailChangeCancelCRCLen {
		return false
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	return ok && prefix == emailChangeCancelPrefix
}
