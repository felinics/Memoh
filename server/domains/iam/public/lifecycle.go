package public

import (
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

// IsEmailChangeCancelTokenShape validates the checksummed structure of an email change cancel token.
func IsEmailChangeCancelTokenShape(token string) bool {
	if len(token) != len(emailChangeCancelPrefix)+1+emailChangeCancelRandomLen+emailChangeCancelCRCLen {
		return false
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	return ok && prefix == emailChangeCancelPrefix
}
