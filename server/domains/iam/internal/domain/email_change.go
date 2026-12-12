package domain

import (
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Supported email change lifecycle statuses and default attempt limits.
const (
	EmailChangeStatusPending   = "PENDING"
	EmailChangeStatusCompleted = "COMPLETED"
	EmailChangeStatusCanceled  = "CANCELED"
	DefaultEmailChangeMaxTries = int32(5)
	TombstoneEmailDomain       = "@tombstone.invalid"
)

// EmailChange is the aggregate governing two-mailbox confirmation and emergency cancellation of an email change request.
type EmailChange struct {
	Record       EmailChangeRecord
	OldConfirmed bool
	NewConfirmed bool
}

// NewEmailChange validates target address invariants and constructs a PENDING EmailChange ceremony.
func NewEmailChange(
	requestID uuid.UUID,
	userID public.UserID,
	currentEmail, rawNewEmail string,
	requiresOldConfirmation bool,
	ttl time.Duration,
	now time.Time,
) (*EmailChange, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "request_id and user_id are required")
	if requestID == uuid.Nil() {
		v.Add("request_id", apperr.ViolationRequired, "request_id is required")
	}
	if userID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	newEmail, err := NormalizeIdentityEmailField(rawNewEmail, "new_email")
	if err != nil {
		return nil, err
	}
	if newEmail == currentEmail {
		return nil, FieldError("new_email", apperr.ViolationConflict, "new email must differ from the current email")
	}
	if strings.HasSuffix(newEmail, TombstoneEmailDomain) {
		return nil, FieldError("new_email", apperr.ViolationInvalidFormat, "valid email address is required")
	}
	if ttl <= 0 {
		return nil, FieldError("ttl", apperr.ViolationMinValue, "positive email change ttl is required")
	}
	ts := now.UTC()
	return &EmailChange{
		Record: EmailChangeRecord{
			EmailChange: public.EmailChange{
				RequestID:                    requestID,
				RequiresOldEmailConfirmation: requiresOldConfirmation,
				ExpiresAt:                    ts.Add(ttl),
			},
			UserID:      userID,
			OldEmail:    currentEmail,
			NewEmail:    newEmail,
			Status:      EmailChangeStatusPending,
			MaxAttempts: DefaultEmailChangeMaxTries,
			CreatedAt:   ts,
		},
		OldConfirmed: !requiresOldConfirmation,
	}, nil
}

// RehydrateEmailChange reconstructs an EmailChange aggregate from persistence state.
func RehydrateEmailChange(record EmailChangeRecord) *EmailChange {
	return &EmailChange{
		Record:       record,
		OldConfirmed: !record.RequiresOldEmailConfirmation,
	}
}

// CanConfirm checks whether the request is still pending, unconsumed, within attempt budget, and matches oldEmail.
func (e *EmailChange) CanConfirm(currentUserEmail string, now time.Time) error {
	if e.Record.Status != EmailChangeStatusPending ||
		!e.Record.ExpiresAt.After(now.UTC()) ||
		(e.Record.MaxAttempts > 0 && e.Record.Attempts >= e.Record.MaxAttempts) ||
		e.Record.OldEmail != currentUserEmail {
		return EmailChangeInvalid()
	}
	return nil
}

// ConfirmOld records verification of the old mailbox proof when required.
func (e *EmailChange) ConfirmOld(verified bool) error {
	if !e.Record.RequiresOldEmailConfirmation {
		e.OldConfirmed = true
		return nil
	}
	if !verified {
		return EmailChangeInvalid()
	}
	e.OldConfirmed = true
	return nil
}

// ConfirmNew records verification of the new mailbox proof.
func (e *EmailChange) ConfirmNew(verified bool) error {
	if !verified {
		return EmailChangeInvalid()
	}
	e.NewConfirmed = true
	return nil
}

// Complete verifies both proofs (recording an attempt on failure) and transitions the request to COMPLETED.
func (e *EmailChange) Complete(currentUserEmail string, oldVerified, newVerified bool, now time.Time) error {
	if err := e.CanConfirm(currentUserEmail, now); err != nil {
		return err
	}
	if e.ConfirmOld(oldVerified) != nil || e.ConfirmNew(newVerified) != nil {
		e.Record.Attempts++
		return EmailChangeInvalid()
	}
	e.Record.Status = EmailChangeStatusCompleted
	return nil
}

// Cancel cancels a pending unexpired email change request via the emergency cancellation capability.
func (e *EmailChange) Cancel(now time.Time) (bool, error) {
	if e.Record.Status != EmailChangeStatusPending || !e.Record.ExpiresAt.After(now.UTC()) {
		return false, nil
	}
	e.Record.Status = EmailChangeStatusCanceled
	return true, nil
}
