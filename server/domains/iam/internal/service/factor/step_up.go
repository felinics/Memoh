package factor

import (
	"context"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	stepUpPurpose              = "STEP_UP"
	rateLimitStepUpSend        = "step_up.send"
	stepUpCodeDigits           = 6
	stepUpDedupPrefix          = "iam.step_up:"
	rateLimitStepUpTOTPUsr     = "iam:step_up.totp:user"
	rateLimitStepUpPasswordUsr = "iam:step_up.password:user"
	stepUpHMACDomain           = "STEP_UP\x00"
)

// BeginStepUp advertises strong methods when available, otherwise offers local password
// verification (paired with on-demand email_otp when available) or sends a session-bound email challenge.
// Passing preferredMethod="email_otp" when no strong factor exists dispatches the email challenge immediately.
// All Redis rate-limit calls execute strictly outside PG FOR UPDATE transactions.
func (s *Service) BeginStepUp(ctx context.Context, actor public.SessionActor, preferredMethod, clientIP string) (public.StepUpOptions, error) {
	preferred, err := normalizePreferredStepUpMethod(preferredMethod)
	if err != nil {
		return public.StepUpOptions{}, err
	}
	directMethods, userEmail, err := s.checkStepUpPreconditions(ctx, actor, preferred)
	if err != nil {
		return public.StepUpOptions{}, err
	}
	if len(directMethods) > 0 {
		return public.StepUpOptions{Methods: directMethods}, nil
	}
	// Charge the email step-up rate limiter outside any PostgreSQL transaction.
	if limitErr := s.rates.LimitPublicRequest(ctx, rateLimitStepUpSend, clientIP, userEmail); limitErr != nil {
		return public.StepUpOptions{}, limitErr
	}
	// Re-verify enrolled factors and persist the session-bound email OTP challenge atomically.
	var out public.StepUpOptions
	err = s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		out = public.StepUpOptions{}
		return s.issueEmailStepUpTx(txCtx, tx, user, session, preferred, &out)
	})
	if err != nil {
		return public.StepUpOptions{}, err
	}
	return out, nil
}

// VerifyStepUp verifies a strong TOTP proof, or without strong factors, either a local password
// or the session's email OTP challenge.
func (s *Service) VerifyStepUp(ctx context.Context, actor public.SessionActor, proof public.StepUpProof) error {
	err := s.verifyStepUp(ctx, actor, proof)
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodStepUp, public.AuthOutcomeAuthenticated, err)
	return err
}

func (s *Service) verifyStepUp(ctx context.Context, actor public.SessionActor, proof public.StepUpProof) error {
	hasPassword, hasTOTP, err := validateStepUpProof(proof)
	if err != nil {
		return err
	}
	if hasPassword {
		return s.verifyStepUpPassword(ctx, actor, proof.Password)
	}
	if hasTOTP {
		if rateErr := s.rates.AllowBucket(ctx, rateLimitStepUpTOTPUsr, actor.UserID.String(), s.rates.AuthActionLimit()); rateErr != nil {
			return rateErr
		}
	}
	var denied bool
	err = s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		denied = false
		return s.verifyStepUpTx(txCtx, tx, user, session, proof, &denied)
	})
	if err == nil && denied {
		return domain.OTPInvalid()
	}
	return err
}

func validateStepUpProof(proof public.StepUpProof) (bool, bool, error) {
	hasTOTP := proof.TOTPCode != ""
	hasPassword := proof.Password != ""
	hasEmailOTP := proof.OTPCode != "" || proof.ChallengeID != uuid.Nil()
	proofCount := 0
	for _, present := range []bool{hasTOTP, hasPassword, hasEmailOTP} {
		if present {
			proofCount++
		}
	}
	if proofCount == 1 {
		return hasPassword, hasTOTP, nil
	}
	vcode := apperr.ViolationConflict
	if proofCount == 0 {
		vcode = apperr.ViolationRequired
	}
	v := apperr.NewValidator(public.CodeInvalidInput, "provide exactly one step-up proof")
	if proofCount == 0 || hasPassword {
		v.Add("password", vcode, "provide exactly one step-up proof")
	}
	if proofCount == 0 || hasTOTP {
		v.Add("totp_code", vcode, "provide exactly one step-up proof")
	}
	if proofCount == 0 || hasEmailOTP {
		v.Add("otp_code", vcode, "provide exactly one step-up proof")
	}
	return false, false, v.Err()
}

func (s *Service) verifyStepUpPassword(ctx context.Context, actor public.SessionActor, rawPassword string) error {
	if !s.settings.LocalPasswordEnabled {
		s.logger.WarnContext(ctx, "iam password step-up rejected because local password is disabled",
			slog.String("user_id", actor.UserID.String()),
		)
		return domain.AuthMethodDisabled("local password authentication is disabled")
	}
	if s.passwords == nil || s.sessionRepo == nil {
		return shared.NotConfigured("password step-up ports")
	}
	if err := s.rates.AllowBucket(ctx, rateLimitStepUpPasswordUsr, actor.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return err
	}
	stored, session, found, err := s.loadPasswordForStepUp(ctx, actor)
	if err != nil {
		return err
	}
	if !found {
		domain.VerifyDummyPassword(rawPassword)
		s.recordProofFailure(ctx, actor.UserID, shared.AuditStepUpVerify, session.IPMasked, session.UserAgentSummary)
		return domain.InvalidCredentials()
	}
	if !domain.VerifyPassword(rawPassword, stored.PasswordHash) {
		s.logger.WarnContext(ctx, "iam step-up password verification failed",
			slog.String("user_id", actor.UserID.String()),
			slog.String("session_id", actor.SessionID.String()),
		)
		s.recordProofFailure(ctx, actor.UserID, shared.AuditStepUpVerify, session.IPMasked, session.UserAgentSummary)
		return domain.InvalidCredentials()
	}
	return s.commitPasswordStepUp(ctx, actor, stored.PasswordHash)
}

func (s *Service) loadPasswordForStepUp(ctx context.Context, actor public.SessionActor) (ports.UserPassword, public.Session, bool, error) {
	var (
		stored  ports.UserPassword
		session public.Session
		found   bool
	)
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, sess public.Session) error {
		if err := s.requireNoStrongFactorsTx(txCtx, tx, user.ID); err != nil {
			return err
		}
		session = sess
		var pwErr error
		stored, found, pwErr = s.passwords.GetUserPasswordHash(txCtx, tx, user.ID)
		return pwErr
	})
	return stored, session, found, err
}

func (s *Service) commitPasswordStepUp(ctx context.Context, actor public.SessionActor, expectedHash string) error {
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		if err := s.requireNoStrongFactorsTx(txCtx, tx, user.ID); err != nil {
			return err
		}
		current, exists, pwErr := s.passwords.GetUserPasswordHash(txCtx, tx, user.ID)
		if pwErr != nil {
			return pwErr
		}
		if !exists || current.PasswordHash != expectedHash {
			return domain.InvalidCredentials()
		}
		if upErr := s.sessionRepo.VerifySessionStepUp(txCtx, tx, session.ID, shared.AAL1, s.clock.Now()); upErr != nil {
			return upErr
		}
		s.logger.InfoContext(txCtx, "iam session step-up verified with password",
			slog.String("user_id", user.ID.String()),
			slog.String("session_id", session.ID.String()),
		)
		return nil
	})
}

func (s *Service) requireNoStrongFactorsTx(ctx context.Context, tx db.GlobalTx, userID public.UserID) error {
	keys, factor, err := s.customerFactors(ctx, tx, userID)
	if err != nil {
		return err
	}
	if s.hasStrongFactor(keys, factor) {
		return apperr.New(apperr.KindPermissionDenied, public.CodeStepUpRequired, "step-up requires a passkey or verified TOTP")
	}
	return nil
}

func (s *Service) verifyStepUpTx(
	txCtx context.Context,
	tx db.GlobalTx,
	user public.User,
	session public.Session,
	proof public.StepUpProof,
	denied *bool,
) error {
	keys, factor, facErr := s.customerFactors(txCtx, tx, user.ID)
	if facErr != nil {
		return facErr
	}
	now := s.clock.Now()
	if proof.TOTPCode != "" {
		return s.verifyStepUpTOTP(txCtx, tx, user.ID, factor, session, proof.TOTPCode, now, denied)
	}
	if s.hasStrongFactor(keys, factor) {
		return apperr.New(apperr.KindPermissionDenied, public.CodeStepUpRequired, "step-up requires a passkey or verified TOTP")
	}
	if !s.sessions.EmailLoginAvailable(user) {
		if !s.mailer.CanEnqueue() {
			s.mailer.LogUnavailable(txCtx, "verify_step_up", slog.String("user_id", user.ID.String()))
			return shared.EmailDeliveryUnavailable("email step-up")
		}
		return shared.NotConfigured("email step-up verification")
	}
	ok, verErr := s.verifyStepUpEmail(txCtx, tx, user, session, proof, now)
	if verErr != nil {
		if shared.HasCode(verErr, public.CodeOTPInvalid) {
			*denied = true
			return s.recordProofFailureTx(txCtx, tx, user.ID, shared.AuditStepUpVerify, session.IPMasked, session.UserAgentSummary, now)
		}
		return verErr
	}
	*denied = !ok
	if *denied {
		return s.recordProofFailureTx(txCtx, tx, user.ID, shared.AuditStepUpVerify, session.IPMasked, session.UserAgentSummary, now)
	}
	if s.sessionRepo == nil {
		return shared.NotConfigured("session repository")
	}
	return s.sessionRepo.VerifySessionStepUp(txCtx, tx, session.ID, shared.AAL1, now)
}

// RequireStepUp locks the live session and checks its current assurance level and timestamp.
func (s *Service) RequireStepUp(ctx context.Context, tx db.GlobalTx, sessionID uuid.UUID) error {
	if s.sessionRepo == nil {
		return shared.NotConfigured("factor database ports")
	}
	session, err := s.sessions.LockLiveSession(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	return s.sessions.CheckSessionStepUp(ctx, tx, session.UserID, session, s.clock.Now())
}

func (s *Service) verifyStepUpTOTP(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	factor ports.TOTPFactor,
	session public.Session,
	code string,
	now time.Time,
	denied *bool,
) error {
	if factor.VerifiedAt == nil {
		*denied = true
		return s.recordProofFailureTx(ctx, tx, userID, shared.AuditStepUpVerify, session.IPMasked, session.UserAgentSummary, now)
	}
	ok, err := s.verifyTOTP(ctx, tx, factor, code, now)
	if err != nil {
		return err
	}
	if !ok {
		*denied = true
		return s.recordProofFailureTx(ctx, tx, userID, shared.AuditStepUpVerify, session.IPMasked, session.UserAgentSummary, now)
	}
	if s.sessionRepo == nil {
		return shared.NotConfigured("session repository")
	}
	return s.sessionRepo.VerifySessionStepUp(ctx, tx, session.ID, shared.AAL2, now)
}

func (s *Service) verifyStepUpEmail(ctx context.Context, tx db.GlobalTx, user public.User, session public.Session, proof public.StepUpProof, now time.Time) (bool, error) {
	if s.otp == nil {
		return false, shared.NotConfigured("OTP repository")
	}
	row, err := s.otp.LockStepUpOTP(ctx, tx, proof.ChallengeID)
	if shared.HasCode(err, public.CodeOTPChallengeNotFound) {
		return false, domain.OTPInvalid()
	}
	if err != nil {
		return false, err
	}
	challenge := domain.RehydrateOTPChallenge(row)
	if !challenge.IsUsable(stepUpPurpose, user.EmailNormalized, now) {
		return false, domain.OTPInvalid()
	}
	digest := s.stepUpHMAC(row.ID, session.ID, user.EmailNormalized, proof.OTPCode)
	ok := len(proof.OTPCode) == stepUpCodeDigits && crypto.ConstantTimeEqual(row.CodeHMAC, digest)
	updated, err := s.otp.AttemptOrConsumeOTPChallenge(ctx, tx, row.ID, now, ok)
	return ok && updated, err
}

func (s *Service) stepUpHMAC(id, sessionID uuid.UUID, email, code string) []byte {
	return crypto.HMACSHA256([]byte(s.settings.OTPPepper.ExposeSecret()), stepUpHMACDomain+id.String()+"\x00"+sessionID.String()+"\x00"+email+"\x00"+code)
}

func (s *Service) canUsePasswordStepUp(ctx context.Context, tx db.GlobalTx, userID public.UserID) (bool, error) {
	if !s.settings.LocalPasswordEnabled || s.passwords == nil {
		return false, nil
	}
	return s.passwords.HasUserPassword(ctx, tx, userID)
}

func (s *Service) checkStepUpPreconditions(ctx context.Context, actor public.SessionActor, preferredMethod string) ([]string, string, error) {
	var (
		directMethods []string
		userEmail     string
	)
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		methods, facErr := s.directStepUpMethodsTx(txCtx, tx, user, preferredMethod)
		if facErr != nil {
			return facErr
		}
		if len(methods) > 0 {
			directMethods = methods
			return nil
		}
		if !s.sessions.EmailLoginAvailable(user) {
			return s.emailStepUpUnavailable(txCtx, user.ID)
		}
		userEmail = user.EmailNormalized
		return nil
	})
	return directMethods, userEmail, err
}

func (s *Service) enrolledStrongMethods(ctx context.Context, tx db.GlobalTx, userID public.UserID) ([]string, error) {
	keys, factor, err := s.customerFactors(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	var methods []string
	if s.passkeysUsable() && len(keys) > 0 {
		methods = append(methods, shared.MethodPasskey)
	}
	if factor.VerifiedAt != nil {
		methods = append(methods, shared.MethodTOTP)
	}
	return methods, nil
}

func (s *Service) issueEmailStepUpTx(
	txCtx context.Context,
	tx db.GlobalTx,
	user public.User,
	session public.Session,
	preferredMethod string,
	out *public.StepUpOptions,
) error {
	methods, err := s.directStepUpMethodsTx(txCtx, tx, user, preferredMethod)
	if err != nil {
		return err
	}
	if len(methods) > 0 {
		out.Methods = methods
		return nil
	}
	if !s.sessions.EmailLoginAvailable(user) {
		return s.emailStepUpUnavailable(txCtx, user.ID)
	}
	return s.persistEmailStepUpChallengeTx(txCtx, tx, user, session, out)
}

func (s *Service) directStepUpMethodsTx(ctx context.Context, tx db.GlobalTx, user public.User, preferredMethod string) ([]string, error) {
	methods, err := s.enrolledStrongMethods(ctx, tx, user.ID)
	if err != nil || len(methods) > 0 {
		return methods, err
	}
	if preferredMethod == shared.MethodEmailOTP {
		return nil, nil
	}
	hasPassword, err := s.canUsePasswordStepUp(ctx, tx, user.ID)
	if err != nil || !hasPassword {
		return nil, err
	}
	if s.sessions.EmailLoginAvailable(user) {
		return []string{shared.MethodPassword, shared.MethodEmailOTP}, nil
	}
	return []string{shared.MethodPassword}, nil
}

func normalizePreferredStepUpMethod(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "", shared.MethodEmailOTP, shared.MethodPassword, shared.MethodTOTP, shared.MethodPasskey:
		return trimmed, nil
	default:
		return "", domain.FieldError("preferred_method", apperr.ViolationInvalidEnum, "unsupported step-up method")
	}
}

func (s *Service) emailStepUpUnavailable(ctx context.Context, userID public.UserID) error {
	if !s.mailer.CanEnqueue() {
		s.mailer.LogUnavailable(ctx, "begin_step_up", slog.String("user_id", userID.String()))
		return shared.EmailDeliveryUnavailable("email step-up")
	}
	return shared.NotConfigured("email step-up delivery")
}

func (s *Service) persistEmailStepUpChallengeTx(
	txCtx context.Context,
	tx db.GlobalTx,
	user public.User,
	session public.Session,
	out *public.StepUpOptions,
) error {
	code, codeErr := crypto.RandomDigits(stepUpCodeDigits)
	if codeErr != nil {
		return apperr.Wrap(codeErr, apperr.KindInternal, public.CodeStoreFailed, "failed to generate step-up OTP")
	}
	now := s.clock.Now()
	challenge := public.SendEmailOTPResult{ChallengeID: public.NewChallengeID().UUID(), ExpiresAt: now.Add(s.settings.OTPTTL)}
	otpAgg, aggErr := domain.NewOTPChallenge(
		challenge.ChallengeID, user.EmailNormalized, stepUpPurpose,
		s.stepUpHMAC(challenge.ChallengeID, session.ID, user.EmailNormalized, code),
		s.settings.OTPMaxAttempts, s.settings.OTPTTL,
		s.locale.Normalize(user.Locale), now,
	)
	if aggErr != nil {
		return aggErr
	}
	if s.otp == nil {
		return shared.NotConfigured("OTP repository")
	}
	if createErr := s.otp.CreateOTPChallenge(txCtx, tx, otpAgg.Record); createErr != nil {
		return createErr
	}
	if enqErr := s.mailer.EnqueueAuthOTPTx(txCtx, tx, "begin_step_up", iamspi.AuthOTPMail{
		DedupKey:     stepUpDedupPrefix + challenge.ChallengeID.String(),
		ToEmail:      user.Email,
		Locale:       s.locale.Normalize(user.Locale),
		ExpiresAt:    challenge.ExpiresAt,
		Code:         crypto.NewBearer(code),
		ValidMinutes: int(s.settings.OTPTTL / time.Minute),
	}); enqErr != nil {
		return enqErr
	}
	out.Methods = []string{shared.MethodEmailOTP}
	out.EmailChallenge = &challenge
	return nil
}
