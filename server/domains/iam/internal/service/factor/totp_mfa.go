package factor

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	mfaTicketPrefix            = "mc_mfa"
	mfaTicketRandomLen         = 32
	rateLimitTOTPConfirmUser   = "iam:totp.confirm:user"
	rateLimitRecoveryRegenUser = "iam:recovery_code.regen:user"
	rateLimitMFAVerifyIP       = "iam:mfa.verify:ip"
	rateLimitMFAVerifyTicket   = "iam:mfa.verify:ticket"
)

// MFAGate captures the PG-verified strong-factor gate decision before saving an ephemeral MFA ticket outside PG.
type MFAGate struct {
	UserID   public.UserID
	Methods  []string
	IssuedAt time.Time
}

// BeginTOTPEnrollment replaces only an unverified factor and returns its secret once.
func (s *Service) BeginTOTPEnrollment(ctx context.Context, actor public.SessionActor) (public.TOTPEnrollment, error) {
	var out public.TOTPEnrollment
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		keys, factor, facErr := s.customerFactors(txCtx, tx, user.ID)
		if facErr != nil {
			return facErr
		}
		now := s.clock.Now()
		if enrollErr := domain.CheckEnrollmentForAssurance(
			session.CreatedAt, session.AAL, session.StepUpVerifiedAt,
			s.hasStrongFactor(keys, factor),
			s.settings.FirstFactorWindowOrDefault(), s.settings.StepUpWindow,
			now,
		); enrollErr != nil {
			return enrollErr
		}
		if factor.VerifiedAt != nil {
			return apperr.New(apperr.KindConflict, public.CodeTOTPAlreadyEnabled, "TOTP is already enabled")
		}
		if _, pepErr := s.recoveryCodePepper(); pepErr != nil {
			return pepErr
		}
		secretBase32, otpauthURI, err := domain.GenerateTOTPSecret(s.settings.TOTPIssuer, user.Email)
		if err != nil {
			return err
		}
		ciphertext, err := domain.EncryptTOTPSecret(s.settings.TOTPKeyring, user.ID, secretBase32)
		if err != nil {
			return err
		}
		if err := s.store.UpsertPendingTOTP(txCtx, tx, store.TOTPFactor{
			UserID:           user.ID,
			SecretCiphertext: ciphertext,
			UpdatedAt:        now,
		}); err != nil {
			return err
		}
		out = public.TOTPEnrollment{SecretBase32: secretBase32, OTPAuthURI: otpauthURI}
		return nil
	})
	if err != nil {
		return public.TOTPEnrollment{}, err
	}
	return out, nil
}

// ConfirmTOTPEnrollment proves the pending secret and atomically activates TOTP and any initial recovery codes.
func (s *Service) ConfirmTOTPEnrollment(ctx context.Context, actor public.SessionActor, code string) ([]string, error) {
	if err := s.rates.AllowBucket(ctx, rateLimitTOTPConfirmUser, actor.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return nil, err
	}
	var codes []string
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		keys, factor, facErr := s.customerFactors(txCtx, tx, user.ID)
		if facErr != nil {
			return facErr
		}
		now := s.clock.Now()
		if enrollErr := domain.CheckEnrollmentForAssurance(
			session.CreatedAt, session.AAL, session.StepUpVerifiedAt,
			s.hasStrongFactor(keys, factor),
			s.settings.FirstFactorWindowOrDefault(), s.settings.StepUpWindow,
			now,
		); enrollErr != nil {
			return enrollErr
		}
		if factor.VerifiedAt != nil {
			return apperr.New(apperr.KindConflict, public.CodeTOTPAlreadyEnabled, "TOTP is already enabled")
		}
		ok, err := s.verifyTOTP(txCtx, tx, factor, code, now)
		if err != nil {
			return err
		}
		if !ok {
			return domain.OTPInvalid()
		}
		codes, err = s.ensureInitialRecoveryCodes(txCtx, tx, user.ID, now)
		if err != nil {
			return err
		}
		if err := s.store.VerifySessionStepUp(txCtx, tx, session.ID, shared.AAL2, now); err != nil {
			return err
		}
		if err := s.store.ClearOtherSessionsStepUp(txCtx, tx, user.ID, session.ID); err != nil {
			return err
		}
		return s.security.EmitFactorAlert(txCtx, tx, user, shared.AuditTOTPEnable, shared.AuditTargetTOTPFactor, user.ID.String(), public.SecurityAlertTOTPEnabled, "", "", now)
	})
	if err != nil {
		return nil, err
	}
	return codes, nil
}

// DisableTOTP removes the TOTP factor after recent step-up, preserving recovery codes if passkeys remain.
func (s *Service) DisableTOTP(ctx context.Context, actor public.SessionActor) error {
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		now := s.clock.Now()
		if err := s.sessions.CheckSessionStepUp(txCtx, tx, user.ID, session, now); err != nil {
			return err
		}
		factors, err := s.sessions.LoadEnrolledFactors(txCtx, tx, user)
		if err != nil {
			return err
		}
		if !factors.HasVerifiedTOTP {
			return nil
		}
		userAgg := domain.RehydrateUser(user, factors)
		if removeErr := userAgg.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorTOTP}); removeErr != nil {
			return removeErr
		}
		removed, err := s.store.DeleteTOTP(txCtx, tx, user.ID)
		if err != nil || !removed {
			return err
		}
		// Only discard unused recovery codes when no other strong factor (passkey) remains enrolled.
		if len(factors.PasskeyIDs) == 0 {
			if err := s.store.DeleteRecoveryCodes(txCtx, tx, user.ID, true); err != nil {
				return err
			}
		}
		return s.security.EmitFactorAlert(txCtx, tx, user, shared.AuditTOTPDisable, shared.AuditTargetTOTPFactor, user.ID.String(), public.SecurityAlertTOTPDisabled, "", "", now)
	})
}

// GetMFAStatus returns enabled factor metadata without ever returning secrets.
func (s *Service) GetMFAStatus(ctx context.Context, actor public.SessionActor) (public.MFAStatus, error) {
	if s.store == nil {
		return public.MFAStatus{}, shared.NotConfigured("MFA repository")
	}
	var out public.MFAStatus
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		var err error
		out, err = s.store.GetMFAStatus(txCtx, tx, user.ID)
		if err == nil {
			out.HasPassword = out.HasPassword && s.settings.LocalPasswordEnabled
		}
		return err
	})
	return out, err
}

// RegenerateRecoveryCodes invalidates the previous recovery-code set when issuing new codes
// for any customer with an active strong factor (TOTP or Passkey).
func (s *Service) RegenerateRecoveryCodes(ctx context.Context, actor public.SessionActor) ([]string, error) {
	if err := s.rates.AllowBucket(ctx, rateLimitRecoveryRegenUser, actor.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return nil, err
	}
	var codes []string
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		now := s.clock.Now()
		if err := s.sessions.CheckSessionStepUp(txCtx, tx, user.ID, session, now); err != nil {
			return err
		}
		keys, factor, err := s.customerFactors(txCtx, tx, user.ID)
		if err != nil {
			return err
		}
		if !s.hasStrongFactor(keys, factor) {
			return apperr.New(apperr.KindPrecondition, public.CodeTOTPNotEnabled, "no strong authentication factor is enabled")
		}
		codes, err = s.replaceRecoveryCodes(txCtx, tx, user.ID, now)
		if err != nil {
			return err
		}
		return s.security.EmitFactorAlert(
			txCtx, tx, user,
			shared.AuditRecoveryCodeRegenerate, shared.AuditTargetRecoveryCode, user.ID.String(),
			public.SecurityAlertRecoveryCodeRegenerated, "", "", now,
		)
	})
	if err != nil {
		return nil, err
	}
	return codes, nil
}

func (s *Service) matchTOTPCode(factor store.TOTPFactor, code string, now time.Time) (int64, bool, error) {
	if factor.UserID.IsZero() || len(code) != domain.TOTPCodeDigits {
		return 0, false, nil
	}
	secret, err := domain.DecryptTOTPSecret(s.settings.TOTPKeyring, factor.UserID, factor.SecretCiphertext)
	if err != nil {
		return 0, false, err
	}
	step, ok := domain.MatchTOTPStep(secret, code, now)
	if !ok || step <= factor.LastUsedStep {
		return 0, false, nil
	}
	return step, true, nil
}

func (s *Service) verifyTOTP(ctx context.Context, tx db.GlobalTx, factor store.TOTPFactor, code string, now time.Time) (bool, error) {
	step, ok, err := s.matchTOTPCode(factor, code, now)
	if err != nil || !ok {
		return false, err
	}
	return true, s.store.RecordTOTPStep(ctx, tx, factor.UserID, step, now)
}

func (s *Service) recoveryCodePepper() ([]byte, error) {
	if !s.settings.OTPPepper.IsEmpty() {
		return []byte(s.settings.OTPPepper.ExposeSecret()), nil
	}
	if !s.settings.TOTPEncryptionKey.IsEmpty() {
		return domain.DeriveRecoveryCodePepper(s.settings.TOTPEncryptionKey.ExposeSecret())
	}
	return nil, shared.NotConfigured("recovery code pepper")
}

// recoveryCodeVerificationPeppers returns every candidate pepper that could have signed an existing
// recovery code: the active otp_pepper (if configured), the HKDF-derived pepper from totp_encryption_key,
// and HKDF-derived peppers from previous_totp_keys so toggling otp_pepper or rotating TOTP keys never
// invalidates previously issued backup codes.
func (s *Service) recoveryCodeVerificationPeppers() ([][]byte, error) {
	peppers := make([][]byte, 0, 2+len(s.settings.PreviousTOTPKeys))
	if !s.settings.OTPPepper.IsEmpty() {
		peppers = append(peppers, []byte(s.settings.OTPPepper.ExposeSecret()))
	}
	if !s.settings.TOTPEncryptionKey.IsEmpty() {
		derived, err := domain.DeriveRecoveryCodePepper(s.settings.TOTPEncryptionKey.ExposeSecret())
		if err != nil {
			return nil, err
		}
		peppers = append(peppers, derived)
	}
	for _, prev := range s.settings.PreviousTOTPKeys {
		if prev.IsEmpty() {
			continue
		}
		derived, err := domain.DeriveRecoveryCodePepper(prev.ExposeSecret())
		if err != nil {
			return nil, err
		}
		peppers = append(peppers, derived)
	}
	if len(peppers) == 0 {
		return nil, shared.NotConfigured("recovery code pepper")
	}
	return peppers, nil
}

func (s *Service) ensureInitialRecoveryCodes(ctx context.Context, tx db.GlobalTx, user public.UserID, now time.Time) ([]string, error) {
	unused, err := s.store.ListUnusedRecoveryCodes(ctx, tx, user)
	if err != nil {
		return nil, err
	}
	if len(unused) > 0 {
		return nil, nil
	}
	return s.replaceRecoveryCodes(ctx, tx, user, now)
}

func (s *Service) replaceRecoveryCodes(ctx context.Context, tx db.GlobalTx, user public.UserID, now time.Time) ([]string, error) {
	pepper, err := s.recoveryCodePepper()
	if err != nil {
		return nil, err
	}
	if delErr := s.store.DeleteRecoveryCodes(ctx, tx, user, false); delErr != nil {
		return nil, delErr
	}
	pairs, err := domain.GenerateRecoveryCodes(domain.DefaultRecoveryCodeCount)
	if err != nil {
		return nil, err
	}
	codes := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		if err := s.store.InsertRecoveryCode(ctx, tx, user, store.RecoveryCode{
			ID:   uuid.NewV7(),
			HMAC: domain.RecoveryCodeHMAC(pepper, user, pair.Normalized),
		}, now); err != nil {
			return nil, err
		}
		codes = append(codes, pair.Formatted)
	}
	return codes, nil
}

func (s *Service) matchRecoveryCode(ctx context.Context, tx db.GlobalTx, user public.UserID, code string) (uuid.UUID, bool, error) {
	peppers, err := s.recoveryCodeVerificationPeppers()
	if err != nil {
		return uuid.Nil(), false, err
	}
	normalized, ok := domain.NormalizeRecoveryCode(code)
	if !ok {
		return uuid.Nil(), false, nil
	}
	rows, err := s.store.ListUnusedRecoveryCodes(ctx, tx, user)
	if err != nil {
		return uuid.Nil(), false, err
	}
	digests := make([][]byte, 0, len(peppers))
	for _, pepper := range peppers {
		digests = append(digests, domain.RecoveryCodeHMAC(pepper, user, normalized))
	}
	var match uuid.UUID
	for _, row := range rows {
		for _, digest := range digests {
			if crypto.ConstantTimeEqual(row.HMAC, digest) {
				match = row.ID
			}
		}
	}
	if match == uuid.Nil() {
		return uuid.Nil(), false, nil
	}
	return match, true, nil
}

func (s *Service) verifyRecoveryCode(ctx context.Context, tx db.GlobalTx, user public.UserID, code string, now time.Time) (bool, error) {
	match, ok, err := s.matchRecoveryCode(ctx, tx, user, code)
	if err != nil || !ok {
		return false, err
	}
	return true, s.store.UseRecoveryCode(ctx, tx, match, now)
}

// Required reports whether a primary login must complete strong-factor MFA before minting a session.
func (g MFAGate) Required() bool {
	return len(g.Methods) > 0
}

// CheckPrimaryLoginMFA inspects enrolled strong factors inside an active PG transaction without performing Redis I/O.
// Passkeys only gate primary login while WebAuthn is configured, so disabling WebAuthn never strands a
// customer on a passkey challenge that cannot be completed.
func (s *Service) CheckPrimaryLoginMFA(ctx context.Context, tx db.GlobalTx, user public.User) (MFAGate, error) {
	if s == nil || s.store == nil {
		return MFAGate{}, nil
	}
	status, err := s.store.GetMFAStatus(ctx, tx, user.ID)
	if err != nil {
		return MFAGate{}, err
	}
	passkeyGate := status.PasskeyCount > 0 && s.passkeysUsable()
	if !status.TOTPEnabled && !passkeyGate {
		return MFAGate{}, nil
	}
	var methods []string
	if status.TOTPEnabled {
		methods = append(methods, shared.MethodTOTP)
	}
	if passkeyGate {
		methods = append(methods, shared.MethodPasskey)
	}
	if status.RecoveryCodesRemaining > 0 {
		methods = append(methods, shared.MethodRecovery)
	}
	return MFAGate{
		UserID:   user.ID,
		Methods:  methods,
		IssuedAt: s.clock.Now(),
	}, nil
}

// IssueMFAChallenge persists a short-lived MFA verification ticket (with any merged deferred OAuth link)
// in CeremonyStore strictly outside PostgreSQL transactions.
func (s *Service) IssueMFAChallenge(
	ctx context.Context,
	gate MFAGate,
	primary string,
	client public.LoginClient,
	pendingLink *domain.PendingOAuthLinkRecord,
) (public.LoginResult, error) {
	if !gate.Required() {
		return public.LoginResult{}, nil
	}
	if s == nil || s.ceremonies == nil {
		return public.LoginResult{}, shared.NotConfigured("ceremony store")
	}
	ticket, _, digest, err := crypto.GenerateStructuredToken(mfaTicketPrefix, mfaTicketRandomLen)
	if err != nil {
		return public.LoginResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate MFA ticket")
	}
	issuedAt := gate.IssuedAt
	if issuedAt.IsZero() {
		issuedAt = s.clock.Now()
	}
	ttl := s.settings.FactorChallengeTTLOrDefault()
	mfaAgg, err := domain.NewMFAChallenge(
		uuid.NewV4(), gate.UserID, primary, ttl,
		authctx.MaskIP(client.ClientIP), authctx.SummarizeUserAgent(client.UserAgent),
		pendingLink, issuedAt,
	)
	if err != nil {
		return public.LoginResult{}, err
	}
	if err := s.ceremonies.SaveMFAChallenge(ctx, digest[:], mfaAgg.Record, ttl); err != nil {
		return public.LoginResult{}, err
	}
	return public.LoginResult{Outcome: public.AuthOutcomeMFARequired, MFATicket: ticket, MFAMethods: gate.Methods}, nil
}

func (s *Service) parseMFATicketDigest(ticket string) ([32]byte, error) {
	if s.ceremonies == nil {
		return [32]byte{}, shared.NotConfigured("ceremony store")
	}
	if prefix, ok := crypto.VerifyStructuredTokenCRC32(ticket); !ok || prefix != mfaTicketPrefix {
		return [32]byte{}, domain.MFAExpired()
	}
	return crypto.SHA256Sum(ticket), nil
}

func (s *Service) beginMFAAttempt(ctx context.Context, ticket string) ([32]byte, domain.MFAChallengeRecord, int64, error) {
	digest, err := s.parseMFATicketDigest(ticket)
	if err != nil {
		return [32]byte{}, domain.MFAChallengeRecord{}, 0, err
	}
	ttl := s.settings.FactorChallengeTTLOrDefault()
	attemptCount, err := s.ceremonies.RecordMFAAttempt(ctx, digest[:], domain.DefaultMFAMaxAttempts, ttl)
	if err != nil {
		return digest, domain.MFAChallengeRecord{}, attemptCount, err
	}
	challenge, err := s.ceremonies.GetMFAChallenge(ctx, digest[:])
	if err != nil {
		return digest, domain.MFAChallengeRecord{}, attemptCount, err
	}
	return digest, challenge, attemptCount, nil
}

func (s *Service) validatePendingMFATx(
	ctx context.Context,
	tx db.GlobalTx,
	challenge domain.MFAChallengeRecord,
	now time.Time,
) (public.User, []domain.Passkey, store.TOTPFactor, error) {
	user, err := s.sessions.LockActiveCustomer(ctx, tx, challenge.UserID)
	if shared.HasCode(err, public.CodeUserInactive) {
		return public.User{}, nil, store.TOTPFactor{}, domain.MFAExpired()
	}
	if err != nil {
		return public.User{}, nil, store.TOTPFactor{}, err
	}
	keys, factor, err := s.customerFactors(ctx, tx, user.ID)
	if err != nil {
		return public.User{}, nil, store.TOTPFactor{}, err
	}
	hasStrongFactor := s.hasStrongFactor(keys, factor)
	if err := domain.RehydrateMFAChallenge(challenge).ValidateUsable(hasStrongFactor, user.CredentialsRevokedAt, now); err != nil {
		return public.User{}, nil, store.TOTPFactor{}, err
	}
	return user, keys, factor, nil
}

func (s *Service) finalizeMFAChallengeLogin(
	ctx context.Context,
	ticketDigest [32]byte,
	client public.LoginClient,
	commitProof func(txCtx context.Context, tx db.GlobalTx, user public.User, now time.Time) error,
) (public.LoginResult, error) {
	// Atomically claim the single-use MFA ticket outside PG before committing proof consumption + session issuance.
	if s.consumeMFAChallenge == nil {
		return public.LoginResult{}, shared.NotConfigured("ceremony store")
	}
	consumed, err := s.consumeMFAChallenge(ctx, ticketDigest[:])
	if err != nil {
		return public.LoginResult{}, err
	}
	var (
		out    public.LoginResult
		denial error
	)
	err = s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		denial = nil
		now := s.clock.Now()
		user, lockErr := s.sessions.LockActiveCustomer(txCtx, tx, consumed.UserID)
		if shared.HasCode(lockErr, public.CodeUserInactive) {
			return domain.MFAExpired()
		}
		if lockErr != nil {
			return lockErr
		}
		if user.CredentialsRevokedAt != nil && !consumed.IssuedAt.After(*user.CredentialsRevokedAt) {
			return domain.MFAExpired()
		}
		if commitProof != nil {
			if proofErr := commitProof(txCtx, tx, user, now); proofErr != nil {
				if shared.HasCode(proofErr, public.CodePasskeyCloned) {
					denial = proofErr
					return nil
				}
				return proofErr
			}
		}
		if linkErr := s.completePendingOAuthLinkTx(txCtx, tx, user, consumed.PendingOAuthLink, now); linkErr != nil {
			return linkErr
		}
		var loginErr error
		out, loginErr = s.sessions.CompleteSessionLogin(txCtx, tx, user, client, shared.AssuranceAAL2)
		return loginErr
	})
	if err != nil {
		return public.LoginResult{}, err
	}
	if denial != nil {
		return public.LoginResult{}, denial
	}
	return out, nil
}

// VerifyMFAChallenge enforces the hard CeremonyStore attempt cap, prechecks the TOTP or recovery code
// read-only, atomically claims the single-use MFA ticket via GetDel outside PG, and commits factor
// consumption, any merged deferred OAuth auto-link, and AAL2 session issuance in a single PG transaction.
func (s *Service) VerifyMFAChallenge(ctx context.Context, proof public.MFAProof, client public.LoginClient) (public.LoginResult, error) {
	method := mfaVerifyMetricMethod(proof)
	if err := s.limitVerifyMFARequest(ctx, proof.Ticket, client.ClientIP); err != nil {
		s.metrics.RecordAuthnResult(ctx, method, "", err)
		return public.LoginResult{}, err
	}
	ticketDigest, challenge, attemptCount, err := s.beginMFAAttempt(ctx, proof.Ticket)
	if err != nil {
		s.metrics.RecordAuthnResult(ctx, method, "", err)
		return public.LoginResult{}, err
	}
	denial, err := s.precheckMFAProofTx(ctx, challenge, proof, client)
	if err != nil {
		if shared.HasCode(err, public.CodeMFAExpired) {
			_ = s.ceremonies.DeleteMFAChallenge(ctx, ticketDigest[:])
		}
		s.metrics.RecordAuthnResult(ctx, method, "", err)
		return public.LoginResult{}, err
	}
	if denial != nil {
		if attemptCount >= int64(challenge.MaxAttempts) {
			_ = s.ceremonies.DeleteMFAChallenge(ctx, ticketDigest[:])
			denial = domain.MFAExpired()
		}
		s.metrics.RecordAuthnResult(ctx, method, "", denial)
		return public.LoginResult{}, denial
	}
	var (
		recoveryRemaining int32
		usedRecovery      bool
	)
	out, err := s.finalizeMFAChallengeLogin(ctx, ticketDigest, client, func(txCtx context.Context, tx db.GlobalTx, user public.User, now time.Time) error {
		var commitErr error
		recoveryRemaining, usedRecovery, commitErr = s.commitMFAProofTx(txCtx, tx, user, challenge, proof, client, now)
		return commitErr
	})
	if err != nil {
		s.metrics.RecordAuthnResult(ctx, method, "", err)
		return public.LoginResult{}, err
	}
	out.RecoveryCodesRemaining = recoveryRemaining
	out.UsedRecoveryCode = usedRecovery
	s.metrics.RecordAuthnResult(ctx, method, out.Outcome, nil)
	return out, nil
}

func mfaVerifyMetricMethod(proof public.MFAProof) string {
	if proof.RecoveryCode != "" && proof.TOTPCode == "" {
		return metrics.AuthnMethodRecoveryCode
	}
	return metrics.AuthnMethodTOTPMFA
}

func (s *Service) precheckMFAProofTx(ctx context.Context, challenge domain.MFAChallengeRecord, proof public.MFAProof, client public.LoginClient) (error, error) {
	var denial error
	err := s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		denial = nil
		now := s.clock.Now()
		user, _, factor, valErr := s.validatePendingMFATx(txCtx, tx, challenge, now)
		if valErr != nil {
			return valErr
		}
		if proof.TOTPCode != "" && proof.RecoveryCode == "" {
			denial = domain.RehydrateMFAChallenge(challenge).ValidateTOTPUsable(factor.VerifiedAt)
		}
		if denial == nil {
			ok, proofErr := s.matchMFAProofReadOnly(txCtx, tx, user.ID, factor, proof, now)
			if proofErr != nil {
				return proofErr
			}
			if !ok {
				denial = domain.MFAInvalid()
			}
		}
		if denial != nil {
			return s.recordProofFailureTx(txCtx, tx, user.ID, shared.AuditMFAVerify, authctx.MaskIP(client.ClientIP), authctx.SummarizeUserAgent(client.UserAgent), now)
		}
		return nil
	})
	return denial, err
}

func (s *Service) commitMFAProofTx(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	challenge domain.MFAChallengeRecord,
	proof public.MFAProof,
	client public.LoginClient,
	now time.Time,
) (int32, bool, error) {
	keys, factor, err := s.customerFactors(ctx, tx, user.ID)
	if err != nil {
		return 0, false, err
	}
	hasStrongFactor := s.hasStrongFactor(keys, factor)
	if valErr := domain.RehydrateMFAChallenge(challenge).ValidateUsable(hasStrongFactor, user.CredentialsRevokedAt, now); valErr != nil {
		return 0, false, valErr
	}
	if proof.TOTPCode != "" && proof.RecoveryCode == "" {
		if totpErr := domain.RehydrateMFAChallenge(challenge).ValidateTOTPUsable(factor.VerifiedAt); totpErr != nil {
			return 0, false, totpErr
		}
	}
	ok, proofErr := s.verifyMFAProof(ctx, tx, user.ID, factor, proof, now)
	if proofErr != nil {
		return 0, false, proofErr
	}
	if !ok {
		return 0, false, domain.MFAInvalid()
	}
	if proof.RecoveryCode != "" && proof.TOTPCode == "" {
		if alertErr := s.security.EmitSecurityAlert(ctx, tx, user, domain.AuthSecurityEvent{
			OccurredAt:       now,
			ActorType:        shared.SecurityActorCustomer,
			ActorID:          new(user.ID.UUID()),
			Action:           shared.AuditRecoveryCodeConsume,
			TargetType:       shared.AuditTargetRecoveryCode,
			TargetID:         user.ID.String(),
			Outcome:          shared.SecurityOutcomeSuccess,
			IPMasked:         authctx.MaskIP(client.ClientIP),
			UserAgentSummary: authctx.SummarizeUserAgent(client.UserAgent),
		}, public.SecurityAlertRecoveryCodeUsed, "", ""); alertErr != nil {
			return 0, false, alertErr
		}
		unused, listErr := s.store.ListUnusedRecoveryCodes(ctx, tx, user.ID)
		if listErr != nil {
			return 0, false, listErr
		}
		var remaining int32
		for range unused {
			remaining++
		}
		return remaining, true, nil
	}
	return 0, false, nil
}

func (s *Service) matchMFAProofReadOnly(ctx context.Context, tx db.GlobalTx, userID public.UserID, factor store.TOTPFactor, proof public.MFAProof, now time.Time) (bool, error) {
	switch {
	case proof.TOTPCode != "" && proof.RecoveryCode == "":
		_, ok, err := s.matchTOTPCode(factor, proof.TOTPCode, now)
		return ok, err
	case proof.RecoveryCode != "" && proof.TOTPCode == "":
		_, ok, err := s.matchRecoveryCode(ctx, tx, userID, proof.RecoveryCode)
		return ok, err
	default:
		return false, nil
	}
}

func (s *Service) limitVerifyMFARequest(ctx context.Context, ticket, clientIP string) error {
	if err := s.rates.AllowBucket(ctx, rateLimitMFAVerifyIP, public.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return err
	}
	if ticket != "" {
		return s.rates.AllowBucket(ctx, rateLimitMFAVerifyTicket, ticket, s.rates.AuthActionLimit())
	}
	return nil
}

func (s *Service) verifyMFAProof(ctx context.Context, tx db.GlobalTx, userID public.UserID, factor store.TOTPFactor, proof public.MFAProof, now time.Time) (bool, error) {
	switch {
	case proof.TOTPCode != "" && proof.RecoveryCode == "":
		return s.verifyTOTP(ctx, tx, factor, proof.TOTPCode, now)
	case proof.RecoveryCode != "" && proof.TOTPCode == "":
		return s.verifyRecoveryCode(ctx, tx, userID, proof.RecoveryCode, now)
	default:
		return false, nil
	}
}
