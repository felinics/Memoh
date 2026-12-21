package spi

import (
	"context"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

// AuthOTPMail carries pure IAM intent for a login or step-up one-time passcode email.
type AuthOTPMail struct {
	// DedupKey uniquely identifies this OTP delivery attempt across retries.
	DedupKey string
	// ToEmail is the normalized destination email address.
	ToEmail string
	// Locale is the preferred BCP-47 locale for message localization.
	Locale string
	// ExpiresAt bounds how long the queued OTP delivery remains valid.
	ExpiresAt time.Time
	// Code is the one-time passcode digits presented to the recipient.
	Code crypto.Bearer
	// MagicLinkURL optionally holds a one-click verification URL paired with Code for login emails.
	MagicLinkURL crypto.Bearer
	// ValidMinutes states the OTP expiration window shown in copy.
	ValidMinutes int
}

// EmailChangeConfirmMail carries pure IAM intent for a new-mailbox email-change verification email.
type EmailChangeConfirmMail struct {
	// DedupKey uniquely identifies this email-change delivery attempt across retries.
	DedupKey string
	// ToEmail is the candidate replacement email address receiving the verification code.
	ToEmail string
	// Locale is the preferred BCP-47 locale for message localization.
	Locale string
	// NewEmailMasked holds a redacted preview of the requested replacement email address.
	NewEmailMasked string
	// ExpiresAt bounds how long the queued verification message remains valid.
	ExpiresAt time.Time
	// VerifyCode is the one-time verification code sent to confirm mailbox ownership.
	VerifyCode crypto.Bearer
	// ValidMinutes states how many minutes VerifyCode remains valid.
	ValidMinutes int
}

// SecurityAlertMail carries pure IAM intent for a direct account security alert email
// (for example notifying a superseded mailbox after an email address cutover).
type SecurityAlertMail struct {
	// DedupKey uniquely identifies this alert delivery attempt across retries.
	DedupKey string
	// ToEmail is the destination email address receiving the security alert.
	ToEmail string
	// Locale is the preferred BCP-47 locale for message localization.
	Locale string
	// AlertKind classifies the security event variant.
	AlertKind iampub.SecurityAlertKind
	// Provider optionally names the OAuth provider for link/unlink alerts.
	Provider string
	// NewEmailMasked optionally holds the redacted replacement email for email-change alerts.
	NewEmailMasked string
	// DeviceSummary optionally describes the normalized browser and operating system summary for new-device sign-in alerts.
	DeviceSummary string
	// IPMasked optionally holds the privacy-masked client IP address for new-device sign-in alerts.
	IPMasked string
	// OccurredAtUTC holds the UTC RFC3339 timestamp string rendered into the alert copy.
	OccurredAtUTC string
	// ExpiresAt bounds how long the queued security alert remains deliverable.
	ExpiresAt time.Time
	// CancelURL optionally provides a bearer cancellation link for an in-flight email change.
	CancelURL crypto.Bearer
}

// TenantInvitationMail carries pure IAM intent for a tenant membership invitation email.
type TenantInvitationMail struct {
	// DedupKey uniquely identifies this invitation delivery attempt across retries.
	DedupKey string
	// RecipientUserID identifies the registered IAM user matching ToEmail, or nil for non-account invitees.
	RecipientUserID *uuid.UUID
	// ToEmail is the normalized invitee email address.
	ToEmail string
	// Locale is the preferred BCP-47 locale for message localization.
	Locale string
	// TenantName is the invited tenant display name.
	TenantName string
	// InviterName is the inviting member display name.
	InviterName string
	// ScopeTenantID identifies the inviting tenant for preference scoping.
	ScopeTenantID uuid.UUID
	// ActionPath holds the bearer relative invitation acceptance path.
	ActionPath crypto.Bearer
}

// OutboundMailer prepares River job batch items for IAM transactional emails without leaking db.Tx
// or coupling IAM to any concrete outbound mail domain. Callers enqueue returned items via jobs.Enqueuer.
type OutboundMailer interface {
	// PrepareAuthOTP prepares a critical River job item for a login or step-up email OTP.
	PrepareAuthOTP(ctx context.Context, mail AuthOTPMail) (jobs.BatchItem, error)
	// PrepareEmailChangeConfirm prepares a critical River job item for an email-change verification email.
	PrepareEmailChangeConfirm(ctx context.Context, mail EmailChangeConfirmMail) (jobs.BatchItem, error)
	// PrepareSecurityAlert prepares a critical River job item for a direct account security alert email.
	PrepareSecurityAlert(ctx context.Context, mail SecurityAlertMail) (jobs.BatchItem, error)
	// PrepareTenantInvitation prepares a standard River job item for a tenant membership invitation email.
	PrepareTenantInvitation(ctx context.Context, mail TenantInvitationMail) (jobs.BatchItem, error)
}
