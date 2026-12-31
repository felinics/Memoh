package domain

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// DefaultMFAMaxAttempts is the hard upper bound on verification attempts per MFA challenge ticket.
const DefaultMFAMaxAttempts int32 = 5

// maxClockSkew bounds tolerated forward clock drift between replicas when checking
// persisted past-event timestamps such as step-up verification and session creation,
// while still failing closed against far-future timestamps.
const maxClockSkew = 5 * time.Second

// OTPChallenge is the auth ceremony aggregate governing OTP expiry, attempt budget, and single consumption.
type OTPChallenge struct {
	Record OTPChallengeRecord
}

// MFAChallenge is the auth ceremony aggregate governing secondary MFA verification tickets.
type MFAChallenge struct {
	Record MFAChallengeRecord
}

// LoginRecoveryEligibilityInput captures the session and factor state evaluated for
// post-login recovery-code completion on a fresh AAL1 browser session.
type LoginRecoveryEligibilityInput struct {
	SessionAAL             string
	StepUpVerifiedAt       *time.Time
	SessionCreatedAt       time.Time
	SessionExpiresAt       time.Time
	HasStrongFactor        bool
	RecoveryCodesRemaining int32
	ChallengeTTL           time.Duration
}

// NewOTPChallenge constructs a new OTP challenge ceremony ticket.
func NewOTPChallenge(
	id uuid.UUID,
	emailNormalized, purpose string,
	codeHMAC []byte,
	maxAttempts int32,
	ttl time.Duration,
	locale string,
	now time.Time,
) (*OTPChallenge, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "otp challenge parameters are invalid")
	if id == uuid.Nil() {
		v.Add("challenge_id", apperr.ViolationRequired, "challenge_id is required")
	}
	if emailNormalized == "" {
		v.Add("email", apperr.ViolationRequired, "email is required")
	}
	if purpose == "" {
		v.Add("purpose", apperr.ViolationRequired, "purpose is required")
	}
	if len(codeHMAC) == 0 {
		v.Add("code", apperr.ViolationRequired, "verification code hmac is required")
	}
	if maxAttempts <= 0 {
		v.Add("max_attempts", apperr.ViolationMinValue, "max_attempts must be positive")
	}
	if ttl <= 0 {
		v.Add("ttl", apperr.ViolationMinValue, "ttl must be positive")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	ts := now.UTC()
	return &OTPChallenge{
		Record: OTPChallengeRecord{
			ID:              id,
			EmailNormalized: emailNormalized,
			Purpose:         purpose,
			CodeHMAC:        codeHMAC,
			MaxAttempts:     maxAttempts,
			ExpiresAt:       ts.Add(ttl),
			Locale:          locale,
			CreatedAt:       ts,
		},
	}, nil
}

// RehydrateOTPChallenge reconstructs an OTPChallenge from persistence.
func RehydrateOTPChallenge(record OTPChallengeRecord) *OTPChallenge {
	return &OTPChallenge{Record: record}
}

// IsUsable reports whether the challenge matches expected purpose (and optional email) and has remaining budget at now.
func (c *OTPChallenge) IsUsable(expectedPurpose, optionalEmail string, now time.Time) bool {
	if c.Record.Purpose != expectedPurpose ||
		c.Record.ConsumedAt != nil ||
		!c.Record.ExpiresAt.After(now.UTC()) ||
		c.Record.Attempts >= c.Record.MaxAttempts {
		return false
	}
	if optionalEmail != "" && c.Record.EmailNormalized != optionalEmail {
		return false
	}
	return true
}

// RecordVerification evaluates whether matched succeeded; on failure it increments attempts, on success it consumes.
func (c *OTPChallenge) RecordVerification(expectedPurpose, optionalEmail string, matched bool, now time.Time) error {
	if !c.IsUsable(expectedPurpose, optionalEmail, now) {
		return OTPInvalid()
	}
	ts := now.UTC()
	if !matched {
		c.Record.Attempts++
		return OTPInvalid()
	}
	c.Record.ConsumedAt = &ts
	return nil
}

// NewMFAChallenge constructs a pending MFA challenge ticket.
func NewMFAChallenge(
	challengeID uuid.UUID,
	userID public.UserID,
	primaryMethod string,
	ttl time.Duration,
	ipMasked, userAgentSummary string,
	pendingLink *PendingOAuthLinkRecord,
	now time.Time,
) (*MFAChallenge, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "mfa challenge parameters are invalid")
	if challengeID == uuid.Nil() {
		v.Add("mfa_ticket", apperr.ViolationRequired, "mfa_ticket is required")
	}
	if userID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if primaryMethod == "" {
		v.Add("primary_method", apperr.ViolationRequired, "primary_method is required")
	}
	if ttl <= 0 {
		v.Add("ttl", apperr.ViolationMinValue, "ttl must be positive")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	ts := now.UTC()
	var linkCopy *PendingOAuthLinkRecord
	if pendingLink != nil {
		cp := *pendingLink
		linkCopy = &cp
	}
	return &MFAChallenge{
		Record: MFAChallengeRecord{
			ChallengeID:      challengeID,
			UserID:           userID,
			PrimaryMethod:    primaryMethod,
			MaxAttempts:      DefaultMFAMaxAttempts,
			IPMasked:         ipMasked,
			UserAgentSummary: userAgentSummary,
			IssuedAt:         ts,
			ExpiresAt:        ts.Add(ttl),
			PendingOAuthLink: linkCopy,
		},
	}, nil
}

// RehydrateMFAChallenge reconstructs an MFAChallenge from persistence.
func RehydrateMFAChallenge(record MFAChallengeRecord) *MFAChallenge {
	return &MFAChallenge{Record: record}
}

// ValidateUsable ensures the MFA ticket is unexpired, issued strictly after credentialsRevokedAt (if set),
// and the user still has at least one enrolled strong factor.
func (m *MFAChallenge) ValidateUsable(hasStrongFactor bool, credentialsRevokedAt *time.Time, now time.Time) error {
	ts := now.UTC()
	if !hasStrongFactor || !m.Record.ExpiresAt.After(ts) {
		return MFAExpired()
	}
	if credentialsRevokedAt != nil && !m.Record.IssuedAt.After(*credentialsRevokedAt) {
		return MFAExpired()
	}
	return nil
}

// ValidateTOTPUsable ensures a TOTP factor was verified before this MFA challenge was issued.
func (m *MFAChallenge) ValidateTOTPUsable(factorVerifiedAt *time.Time) error {
	if factorVerifiedAt == nil || factorVerifiedAt.After(m.Record.IssuedAt) {
		return MFAInvalid()
	}
	return nil
}

// CheckStepUp requires a recent step-up verification within window at now.
func CheckStepUp(stepUpVerifiedAt *time.Time, window time.Duration, now time.Time) error {
	if RecentAt(stepUpVerifiedAt, now, window) {
		return nil
	}
	return apperr.New(apperr.KindPermissionDenied, public.CodeStepUpRequired, "recent verification is required")
}

// CheckStepUpForAssurance requires a recent step-up verification within window at now and,
// when hasStrongFactor is true, mandates AAL2 assurance so AAL1 password/email step-up
// timestamps from other sessions cannot bypass strong MFA after enrollment.
func CheckStepUpForAssurance(sessionAAL string, stepUpVerifiedAt *time.Time, hasStrongFactor bool, window time.Duration, now time.Time) error {
	if err := CheckStepUp(stepUpVerifiedAt, window, now); err != nil {
		return err
	}
	if hasStrongFactor && sessionAAL != "AAL2" {
		return apperr.New(apperr.KindPermissionDenied, public.CodeStepUpRequired, "strong multi-factor verification is required")
	}
	return nil
}

// CheckEnrollmentForAssurance permits first-factor enrollment within firstFactorWindow when no strong
// factor exists, otherwise requiring a recent AAL2 step-up verification.
func CheckEnrollmentForAssurance(sessionCreatedAt time.Time, sessionAAL string, stepUpVerifiedAt *time.Time, hasStrongFactor bool, firstFactorWindow, stepUpWindow time.Duration, now time.Time) error {
	if !hasStrongFactor && RecentAt(&sessionCreatedAt, now, firstFactorWindow) {
		return nil
	}
	return CheckStepUpForAssurance(sessionAAL, stepUpVerifiedAt, hasStrongFactor, stepUpWindow, now)
}

// boundedWindowExpiresAt computes startAt+window clamped to now+window (for bounded forward clock skew)
// and sessionExpiresAt in UTC. Callers enforce their own eligibility and boundary rules beforehand.
func boundedWindowExpiresAt(startAt, sessionExpiresAt time.Time, window time.Duration, now time.Time) *time.Time {
	exp := startAt.UTC().Add(window)
	if maxExp := now.UTC().Add(window); exp.After(maxExp) {
		exp = maxExp
	}
	if exp.After(sessionExpiresAt) {
		exp = sessionExpiresAt.UTC()
	}
	return &exp
}

// LoginRecoveryExpiresAt returns the deadline until which an active AAL1 session may complete
// second-factor verification with a one-time recovery code, or nil when ineligible.
// Eligible sessions must be AAL1 without prior step-up verification, unexpired at now, created
// within ChallengeTTL (allowing bounded forward clock skew), and belong to an account with at
// least one usable strong factor and remaining unused recovery codes.
// Strictly expires once now reaches SessionCreatedAt+ChallengeTTL or SessionExpiresAt;
// forward clock skew is clamped to now+ChallengeTTL, and the deadline never exceeds SessionExpiresAt.
func LoginRecoveryExpiresAt(in LoginRecoveryEligibilityInput, now time.Time) *time.Time {
	ts := now.UTC()
	if !in.HasStrongFactor ||
		in.RecoveryCodesRemaining <= 0 ||
		in.SessionAAL != "AAL1" ||
		in.StepUpVerifiedAt != nil ||
		in.ChallengeTTL <= 0 ||
		in.SessionCreatedAt.IsZero() ||
		!in.SessionExpiresAt.After(ts) ||
		in.SessionCreatedAt.After(ts.Add(maxClockSkew)) ||
		!in.SessionCreatedAt.Add(in.ChallengeTTL).After(ts) {
		return nil
	}
	return boundedWindowExpiresAt(in.SessionCreatedAt, in.SessionExpiresAt, in.ChallengeTTL, ts)
}

// CheckLoginRecoveryEligibility enforces the single domain eligibility rule shared with
// LoginRecoveryExpiresAt, rejecting ineligible sessions or accounts with CodeMFAExpired so
// recovery codes cannot be misused as generic step-up proofs.
func CheckLoginRecoveryEligibility(in LoginRecoveryEligibilityInput, now time.Time) error {
	if LoginRecoveryExpiresAt(in, now) == nil {
		return MFAExpired()
	}
	return nil
}

// RecentAt reports whether at is non-nil and falls within [now-window, now+maxClockSkew].
func RecentAt(at *time.Time, now time.Time, window time.Duration) bool {
	return at != nil && window > 0 && !at.After(now.Add(maxClockSkew)) && !at.Before(now.Add(-window))
}

// StepUpExpiresAt returns the remaining step-up expiry for an active session at now,
// or nil when the session is expired or stepUpVerifiedAt falls outside [now-window, now+maxClockSkew].
// Forward replica skew is clamped to now+window so the advertised TTL never exceeds window,
// and the expiry never extends past sessionExpiresAt.
func StepUpExpiresAt(stepUpVerifiedAt *time.Time, sessionExpiresAt time.Time, window time.Duration, now time.Time) *time.Time {
	if !sessionExpiresAt.After(now) || !RecentAt(stepUpVerifiedAt, now, window) {
		return nil
	}
	return boundedWindowExpiresAt(*stepUpVerifiedAt, sessionExpiresAt, window, now)
}
