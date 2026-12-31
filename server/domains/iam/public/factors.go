package public

import (
	"time"
	"uuid"
)

// SessionActor identifies a customer and their current browser session.
type SessionActor struct {
	// UserID identifies the authenticated customer user.
	UserID UserID
	// SessionID identifies the active browser session.
	SessionID uuid.UUID
}

// LoginClient describes the client from trusted request metadata.
type LoginClient struct {
	// ClientIP is the sanitized caller IP address.
	ClientIP string
	// UserAgent is the bounded caller User-Agent header.
	UserAgent string
}

// Passkey exposes credential management metadata, not cryptographic material.
type Passkey struct {
	// ID is the internal passkey record identifier.
	ID uuid.UUID
	// Nickname is the user-assigned passkey label.
	Nickname string
	// CreatedAt records when the passkey was enrolled in UTC.
	CreatedAt time.Time
	// LastUsedAt records when the passkey was last used to authenticate.
	LastUsedAt *time.Time
	// BackupEligible indicates the authenticator supports credential backup.
	BackupEligible bool
	// BackupState indicates the credential is currently backed up.
	BackupState bool
	// CredentialID is the base64url-encoded WebAuthn credential identifier.
	CredentialID string
	// AAGUID is the canonical lowercase UUID of the authenticator attestation GUID, or empty when absent or zero.
	AAGUID string
}

// PasskeyList pairs a customer's registered passkeys with their base64url-encoded WebAuthn user handle.
type PasskeyList struct {
	// Items holds the customer's enrolled passkeys.
	Items []Passkey
	// WebAuthnUserID is the base64url-encoded raw 16-byte WebAuthn user handle.
	WebAuthnUserID string
}

// PasskeyRegistrationResult carries the enrolled passkey metadata and any initial one-time recovery codes
// issued when the account had no unused recovery codes prior to enrollment.
type PasskeyRegistrationResult struct {
	// Passkey holds the enrolled passkey metadata.
	Passkey Passkey
	// RecoveryCodes holds one-time backup recovery codes emitted once when initialized, or nil if unused codes already existed.
	RecoveryCodes []string `json:"-"`
}

// WebAuthnOptions contains the challenge locator and browser ceremony options.
type WebAuthnOptions struct {
	// ChallengeID identifies the persisted WebAuthn ceremony state.
	ChallengeID uuid.UUID
	// OptionsJSON holds the serialized navigator.credentials options payload.
	OptionsJSON string
}

// TOTPEnrollment is the one-time secret and provisioning URI.
type TOTPEnrollment struct {
	// SecretBase32 is the Base32-encoded shared TOTP secret emitted once at enrollment.
	SecretBase32 string `json:"-"`
	// OTPAuthURI is the otpauth:// provisioning URI emitted once for QR rendering.
	OTPAuthURI string `json:"-"`
}

// MFAStatus describes enabled factors, login MFA policy, and unused recovery codes.
type MFAStatus struct {
	// TOTPEnabled reports whether a TOTP authenticator is active on the account.
	TOTPEnabled bool
	// PasskeyCount reports the number of enrolled passkeys.
	PasskeyCount int32
	// RecoveryCodesRemaining reports how many unused backup recovery codes remain.
	RecoveryCodesRemaining int32
	// HasPassword reports whether the account has a local password configured.
	HasPassword bool
	// LoginMFAEnabled reports whether non-passkey primary sign-in currently requires second-factor verification.
	LoginMFAEnabled bool
	// LoginRecoveryExpiresAt is the deadline until which the caller's current browser session
	// may complete second-factor verification with a one-time recovery code, or nil when ineligible.
	LoginRecoveryExpiresAt *time.Time
}

// StepUpOptions lists eligible methods and the email challenge if one was sent.
type StepUpOptions struct {
	// Methods enumerates the step-up verification factors allowed for this user.
	Methods []string
	// EmailChallenge carries an initiated email OTP challenge when email step-up is offered.
	EmailChallenge *SendEmailOTPResult
}

// StepUpProof contains exactly one proof, chosen from the eligible methods.
type StepUpProof struct {
	// ChallengeID identifies the email OTP challenge when authenticating by OTP.
	ChallengeID uuid.UUID
	// OTPCode is the email one-time code when verifying via email.
	OTPCode string
	// TOTPCode is the authenticator code when verifying via TOTP.
	TOTPCode string
	// Password is the account local password when verifying step-up by password.
	Password string `json:"-"`
}

// PasswordStepUp carries a customer local-password proof for session step-up reauthentication.
type PasswordStepUp struct {
	// Password is the raw plaintext account password submitted for step-up verification.
	Password string `json:"-"`
}

// MFAProof completes a pending login with exactly one second-factor proof.
type MFAProof struct {
	// Ticket is the short-lived MFA challenge token returned by primary login.
	Ticket string
	// TOTPCode is a time-based one-time passcode from the enrolled authenticator.
	TOTPCode string
	// RecoveryCode is a single-use backup recovery code.
	RecoveryCode string
}
