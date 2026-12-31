package identity

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

const (
	otpPurpose                 = "LOGIN"
	rateLimitOTPSend           = "otp.send"
	rateLimitOTPVerify         = "otp.verify"
	otpCodeDigits              = 6
	magicLinkTokenPrefix       = "mc_mlk_"
	magicLinkTokenRandomLen    = 32
	magicLinkTokenLen          = len(magicLinkTokenPrefix) + magicLinkTokenRandomLen
	otpDedupPrefix             = "iam.otp:"
	primaryMethodEmailOTP      = "EMAIL_OTP"
	maxGeneratedSlugAttempts   = 3
	maxGeneratedHandleAttempts = 4
)

// Sentinel errors signaling optimistic retry races during concurrent signup provisioning.
var (
	ErrConcurrentSignup = errors.New("iam: email enrolled concurrently")
	ErrAdmissionChanged = errors.New("iam: admission changed during signup")
)

// LoginDecision holds the outcome of verifying a primary login proof prior to provisioning.
type LoginDecision struct {
	Email                        string
	Locale                       string
	FallbackDisplayName          string
	Invite                       public.TenantInvitation
	AdmissionGrantID             uuid.UUID
	MFAGate                      factor.MFAGate
	Result                       public.LoginResult
	SingleTenantBootstrap        bool
	SingleTenantJoinTenantID     public.TenantID
	RequireSignupConfirmation    bool
	VerifiedAdmissionEmail       string
	VerifiedAdmissionDisplayName string
	VerifiedAdmissionLocale      string
}

// VerifiedSignup describes callbacks for atomically provisioning a newly verified customer identity.
type VerifiedSignup struct {
	Client                 public.LoginClient
	TenantInvitationToken  string
	SignupInviteCode       string
	UserDisplayName        string
	TenantDisplayName      string
	SuggestedAvatarURL     string
	AuthMethod             string
	SessionAssurance       shared.SessionAssurance
	AcceptedLegalDocuments []public.LegalDocument
	Validate               func(context.Context, db.Tx, string) error
	Bind                   func(context.Context, db.Tx, public.User) error
}

// SendEmailOTP creates a challenge and enqueues critical mail in a single global transaction.
// Suppressed challenges return the same random ID and expiry shape as deliverable challenges.
func (s *Service) SendEmailOTP(ctx context.Context, in public.SendEmailOTPInput, acceptLang string) (public.SendEmailOTPResult, error) {
	email, err := domain.NormalizeIdentityEmail(in.Email)
	if err != nil {
		return public.SendEmailOTPResult{}, err
	}
	if !s.mailer.CanEnqueue() {
		s.mailer.LogUnavailable(ctx, "send_email_otp")
		return public.SendEmailOTPResult{}, shared.EmailDeliveryUnavailable("email OTP")
	}
	if s.settings.OTPPepper.IsEmpty() || s.store == nil {
		return public.SendEmailOTPResult{}, shared.NotConfigured("email OTP pepper and repository")
	}
	if limitErr := s.rates.LimitPublicRequest(ctx, rateLimitOTPSend, in.ClientIP, email); limitErr != nil {
		return public.SendEmailOTPResult{}, limitErr
	}
	now := s.clock.Now()
	out := public.SendEmailOTPResult{ChallengeID: public.NewChallengeID().UUID(), ExpiresAt: now.Add(s.settings.OTPTTL)}
	code, err := crypto.RandomDigits(otpCodeDigits)
	if err != nil {
		return public.SendEmailOTPResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate OTP")
	}
	magicRand, err := crypto.RandomBase62(magicLinkTokenRandomLen)
	if err != nil {
		return public.SendEmailOTPResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate magic link token")
	}
	magicToken := magicLinkTokenPrefix + magicRand
	magicDigest := crypto.SHA256Sum(magicToken)
	savedContext, err := s.saveOTPChallengeContextIfNeeded(ctx, out.ChallengeID, magicDigest[:], in, out.ExpiresAt)
	if err != nil {
		return public.SendEmailOTPResult{}, err
	}
	created := false
	err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var txErr error
		created, txErr = s.sendEmailOTPTx(txCtx, tx, out, email, code, magicToken, magicDigest[:], in, acceptLang, now)
		return txErr
	})
	if savedContext && (err != nil || !created) {
		_ = s.ceremonies.DeleteOTPChallengeContext(ctx, out.ChallengeID, magicDigest[:])
	}
	if err != nil {
		return public.SendEmailOTPResult{}, err
	}
	return out, nil
}

func (s *Service) saveOTPChallengeContextIfNeeded(
	ctx context.Context,
	challengeID uuid.UUID,
	magicDigest []byte,
	in public.SendEmailOTPInput,
	expiresAt time.Time,
) (bool, error) {
	inviteToken := strings.TrimSpace(in.TenantInvitationToken)
	signupInviteCode := strings.TrimSpace(in.SignupInviteCode)
	if (inviteToken == "" && signupInviteCode == "") || s.ceremonies == nil {
		return false, nil
	}
	meta := store.OTPChallengeContext{
		TenantInvitationToken: inviteToken,
		SignupInviteCode:      signupInviteCode,
		ExpiresAt:             expiresAt,
	}
	if err := s.ceremonies.SaveOTPChallengeContext(ctx, challengeID, magicDigest, meta, s.settings.OTPTTL); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) sendEmailOTPTx(
	ctx context.Context,
	tx db.GlobalTx,
	out public.SendEmailOTPResult,
	email, code, magicToken string,
	magicDigest []byte,
	in public.SendEmailOTPInput,
	acceptLang string,
	now time.Time,
) (bool, error) {
	known, user, err := s.sessions.FindUser(ctx, tx, email)
	if err != nil {
		return false, err
	}
	locale, suppressed, err := s.resolveSendOTPLocaleAndAdmission(ctx, tx, known, user, email, in, acceptLang, now)
	if err != nil || suppressed {
		return false, err
	}
	challenge, err := domain.NewOTPChallenge(
		out.ChallengeID, email, otpPurpose,
		s.otpHMAC(out.ChallengeID, email, code),
		s.settings.OTPMaxAttempts, s.settings.OTPTTL,
		locale, now,
	)
	if err != nil {
		return false, err
	}
	challenge.Record.MagicTokenSHA256 = magicDigest
	if err := s.store.CreateOTPChallenge(ctx, tx, challenge.Record); err != nil {
		return false, err
	}
	magicURL := strings.TrimRight(strings.TrimSpace(s.settings.FrontendBaseURL), "/") + s.settings.LoginMagicPathOrDefault() + "#" + magicToken
	if err := s.mailer.EnqueueAuthOTPTx(ctx, tx, "send_email_otp", iamspi.AuthOTPMail{
		DedupKey:     otpDedupPrefix + out.ChallengeID.String(),
		ToEmail:      email,
		Locale:       locale,
		ExpiresAt:    out.ExpiresAt,
		Code:         crypto.NewBearer(code),
		MagicLinkURL: crypto.NewBearer(magicURL),
		ValidMinutes: int(s.settings.OTPTTL / time.Minute),
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) resolveSendOTPLocaleAndAdmission(
	ctx context.Context,
	tx db.GlobalTx,
	known bool,
	user public.User,
	email string,
	in public.SendEmailOTPInput,
	acceptLang string,
	now time.Time,
) (string, bool, error) {
	if known {
		locked, lockErr := s.sessions.ActiveUserForWrite(ctx, tx, user.ID)
		if shared.HasCode(lockErr, public.CodeUserInactive) || (lockErr == nil && locked.EmailNormalized != email) {
			return "", true, nil
		}
		if lockErr != nil {
			return "", false, lockErr
		}
		return s.locale.ResolveForUserRequest(ctx, in.Locale, locked.Locale, acceptLang), false, nil
	}
	locale := s.locale.ResolveForAnonymousRequest(ctx, in.Locale, acceptLang)
	suppressed, err := s.shouldSuppressAnonymousOTP(ctx, tx, email, in.TenantInvitationToken, in.SignupInviteCode, now)
	if err != nil || suppressed {
		return "", suppressed, err
	}
	return locale, false, nil
}

func (s *Service) shouldSuppressAnonymousOTP(
	ctx context.Context,
	tx db.GlobalTx,
	email, inviteToken, signupInviteCode string,
	now time.Time,
) (bool, error) {
	policy, err := s.effectiveAdmissionPolicyInTx(ctx, tx)
	if err != nil {
		return false, err
	}
	if policy.OpenSignup || policy.WaitlistEnabled {
		return false, nil
	}
	needsSetup, err := s.isSingleTenantUninitializedInTx(ctx, tx)
	if err != nil || needsSetup {
		return false, err
	}
	if policy.AllowTenantInviteSignup {
		invite, invErr := s.tenantSvc.DiscoverInvitation(ctx, tx, inviteToken, email, now)
		if invErr != nil || !invite.ID.IsZero() {
			return false, invErr
		}
	}
	if s.signupAdmission == nil {
		return true, nil
	}
	grant, err := s.signupAdmission.CheckSignupGrantTx(ctx, tx, iamspi.SignupGrantCheckInput{
		EmailNormalized:  email,
		SignupInviteCode: signupInviteCode,
		Now:              now,
	})
	return !grant.HasGrant(), err
}

// VerifyEmailOTP validates a locked challenge, records failed attempts, and issues a one-time session or MFA ticket.
func (s *Service) VerifyEmailOTP(ctx context.Context, in public.VerifyEmailOTPInput) (public.LoginResult, error) {
	res, err := s.verifyEmailOTP(ctx, in)
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodEmailOTP, res.Outcome, err)
	return res, err
}

// VerifyEmailMagicLink validates a one-click email magic link token, atomically consumes the paired LOGIN OTP challenge,
// and issues a browser session, MFA ticket, or signup confirmation ticket.
func (s *Service) VerifyEmailMagicLink(ctx context.Context, in public.VerifyEmailMagicLinkInput) (public.LoginResult, error) {
	res, err := s.verifyEmailMagicLink(ctx, in)
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodEmailOTP, res.Outcome, err)
	return res, err
}

func (s *Service) verifyEmailMagicLink(ctx context.Context, in public.VerifyEmailMagicLinkInput) (public.LoginResult, error) {
	token := strings.TrimSpace(in.MagicToken)
	if !isValidMagicLinkToken(token) {
		return public.LoginResult{}, domain.OTPInvalid()
	}
	if err := s.rates.LimitPublicRequest(ctx, rateLimitOTPVerify, in.ClientIP, ""); err != nil {
		return public.LoginResult{}, err
	}
	tokenDigest := crypto.SHA256Sum(token)
	if err := s.hydrateMagicLinkAdmissionContext(ctx, tokenDigest[:], &in.TenantInvitationToken, &in.SignupInviteCode); err != nil {
		return public.LoginResult{}, err
	}
	for range 2 {
		decision, challengeID, err := s.verifyMagicLinkChallenge(ctx, in, tokenDigest[:])
		if err != nil || decision.Email == "" {
			if err == nil && isConsumedOTPOutcome(decision.Result.Outcome) {
				s.clearOTPChallengeContext(ctx, challengeID, tokenDigest[:])
			}
			return decision.Result, err
		}
		result, err := s.ProvisionVerifiedUser(ctx, s.magicLinkSignup(in, challengeID, tokenDigest[:]), decision)
		if !errors.Is(err, ErrConcurrentSignup) && !errors.Is(err, ErrAdmissionChanged) {
			if err == nil {
				s.clearOTPChallengeContext(ctx, challengeID, tokenDigest[:])
			}
			return result, err
		}
	}
	return public.LoginResult{}, apperr.New(apperr.KindDependency, public.CodeAdmissionDenied, "admission changed; retry verification")
}

func (s *Service) hydrateMagicLinkAdmissionContext(ctx context.Context, tokenDigest []byte, inviteToken, signupInviteCode *string) error {
	if s.ceremonies == nil || (strings.TrimSpace(*inviteToken) != "" && strings.TrimSpace(*signupInviteCode) != "") {
		return nil
	}
	meta, found, err := s.ceremonies.GetMagicLinkContext(ctx, tokenDigest)
	if err != nil || !found {
		return err
	}
	if strings.TrimSpace(*inviteToken) == "" {
		*inviteToken = strings.TrimSpace(meta.TenantInvitationToken)
	}
	if strings.TrimSpace(*signupInviteCode) == "" {
		*signupInviteCode = strings.TrimSpace(meta.SignupInviteCode)
	}
	return nil
}

func (s *Service) hydrateOTPAdmissionContext(ctx context.Context, challengeID uuid.UUID, inviteToken, signupInviteCode *string) error {
	if s.ceremonies == nil || (strings.TrimSpace(*inviteToken) != "" && strings.TrimSpace(*signupInviteCode) != "") {
		return nil
	}
	meta, found, err := s.ceremonies.GetOTPChallengeContext(ctx, challengeID)
	if err != nil || !found {
		return err
	}
	if strings.TrimSpace(*inviteToken) == "" {
		*inviteToken = strings.TrimSpace(meta.TenantInvitationToken)
	}
	if strings.TrimSpace(*signupInviteCode) == "" {
		*signupInviteCode = strings.TrimSpace(meta.SignupInviteCode)
	}
	return nil
}

func (s *Service) clearOTPChallengeContext(ctx context.Context, challengeID uuid.UUID, magicTokenDigest []byte) {
	if s.ceremonies == nil {
		return
	}
	_ = s.ceremonies.DeleteOTPChallengeContext(ctx, challengeID, magicTokenDigest)
}

func isConsumedOTPOutcome(outcome public.AuthOutcome) bool {
	return outcome == public.AuthOutcomeAuthenticated ||
		outcome == public.AuthOutcomeMFARequired ||
		outcome == public.AuthOutcomeSignupRequired
}

func (s *Service) verifyMagicLinkChallenge(ctx context.Context, in public.VerifyEmailMagicLinkInput, tokenDigest []byte) (LoginDecision, uuid.UUID, error) {
	if s.store == nil {
		return LoginDecision{}, uuid.Nil(), shared.NotConfigured("customer database ports")
	}
	var (
		out   LoginDecision
		otpIn public.VerifyEmailOTPInput
	)
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		out = LoginDecision{}
		row, lockErr := s.lockMagicLinkChallengeTx(txCtx, tx, tokenDigest)
		if lockErr != nil {
			return lockErr
		}
		now := s.clock.Now()
		challenge := domain.RehydrateOTPChallenge(row)
		if !challenge.IsUsable(otpPurpose, "", now) {
			return domain.OTPInvalid()
		}
		otpIn = public.VerifyEmailOTPInput{
			ChallengeID:           row.ID,
			Email:                 row.EmailNormalized,
			UserDisplayName:       in.UserDisplayName,
			TenantDisplayName:     in.TenantDisplayName,
			TenantInvitationToken: in.TenantInvitationToken,
			SignupInviteCode:      in.SignupInviteCode,
			ClientIP:              in.ClientIP,
			UserAgent:             in.UserAgent,
		}
		var decideErr error
		out, decideErr = s.decideVerifiedLogin(txCtx, tx, row.EmailNormalized, row.Locale, otpIn, false)
		return decideErr
	})
	if err != nil {
		return LoginDecision{}, uuid.Nil(), err
	}
	finalized, err := s.finalizeVerifiedOTPDecision(ctx, out, otpIn)
	return finalized, otpIn.ChallengeID, err
}

func (s *Service) lockMagicLinkChallengeTx(ctx context.Context, tx db.GlobalTx, tokenDigest []byte) (domain.OTPChallengeRecord, error) {
	challengeEmail, err := s.store.GetOTPChallengeEmailByMagicToken(ctx, tx, tokenDigest)
	if shared.HasCode(err, public.CodeOTPChallengeNotFound) {
		return domain.OTPChallengeRecord{}, domain.OTPInvalid()
	}
	if err != nil {
		return domain.OTPChallengeRecord{}, err
	}
	// Acquire the admission email lock before locking the challenge row to preserve
	// LockAdmissionEmail -> iam_otp_challenges ordering against concurrent email changes.
	if err = s.store.LockAdmissionEmail(ctx, tx, challengeEmail); err != nil {
		return domain.OTPChallengeRecord{}, err
	}
	row, err := s.store.GetOTPChallengeForUpdateByMagicToken(ctx, tx, tokenDigest)
	if shared.HasCode(err, public.CodeOTPChallengeNotFound) {
		return domain.OTPChallengeRecord{}, domain.OTPInvalid()
	}
	if err != nil {
		return domain.OTPChallengeRecord{}, err
	}
	return row, nil
}

func (s *Service) magicLinkSignup(in public.VerifyEmailMagicLinkInput, challengeID uuid.UUID, tokenDigest []byte) VerifiedSignup {
	return VerifiedSignup{
		Client:                public.LoginClient{ClientIP: in.ClientIP, UserAgent: in.UserAgent},
		TenantInvitationToken: strings.TrimSpace(in.TenantInvitationToken),
		SignupInviteCode:      strings.TrimSpace(in.SignupInviteCode),
		UserDisplayName:       in.UserDisplayName,
		TenantDisplayName:     in.TenantDisplayName,
		AuthMethod:            primaryMethodEmailOTP,
		Validate: func(ctx context.Context, tx db.Tx, email string) error {
			return s.revalidateMagicLinkChallenge(ctx, tx, challengeID, tokenDigest, email)
		},
		Bind: func(ctx context.Context, tx db.Tx, _ public.User) error {
			return s.consumeChallenge(ctx, tx, challengeID)
		},
	}
}

func (s *Service) revalidateMagicLinkChallenge(ctx context.Context, tx db.Tx, challengeID uuid.UUID, tokenDigest []byte, email string) error {
	if s.store != nil {
		if err := s.store.LockAdmissionEmail(ctx, tx, email); err != nil {
			return err
		}
	}
	row, err := s.store.GetOTPChallengeForUpdateByMagicToken(ctx, tx, tokenDigest)
	if shared.HasCode(err, public.CodeOTPChallengeNotFound) {
		return domain.OTPInvalid()
	}
	if err != nil {
		return err
	}
	if row.ID != challengeID {
		return domain.OTPInvalid()
	}
	challenge := domain.RehydrateOTPChallenge(row)
	if !challenge.IsUsable(otpPurpose, email, s.clock.Now()) {
		return domain.OTPInvalid()
	}
	return nil
}

func isValidMagicLinkToken(token string) bool {
	if len(token) != magicLinkTokenLen || !strings.HasPrefix(token, magicLinkTokenPrefix) {
		return false
	}
	for i := len(magicLinkTokenPrefix); i < len(token); i++ {
		c := token[i]
		switch {
		case c >= '0' && c <= '9', c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z':
		default:
			return false
		}
	}
	return true
}

func (s *Service) verifyEmailOTP(ctx context.Context, in public.VerifyEmailOTPInput) (public.LoginResult, error) {
	if in.ChallengeID == uuid.Nil() {
		return public.LoginResult{}, domain.OTPInvalid()
	}
	if s.settings.OTPPepper.IsEmpty() {
		return public.LoginResult{}, shared.NotConfigured("email OTP pepper")
	}
	if in.Email != "" {
		email, err := domain.NormalizeIdentityEmail(in.Email)
		if err != nil {
			return public.LoginResult{}, domain.OTPInvalid()
		}
		in.Email = email
	}
	if err := s.rates.LimitPublicRequest(ctx, rateLimitOTPVerify, in.ClientIP, in.Email); err != nil {
		return public.LoginResult{}, err
	}
	if err := s.hydrateOTPAdmissionContext(ctx, in.ChallengeID, &in.TenantInvitationToken, &in.SignupInviteCode); err != nil {
		return public.LoginResult{}, err
	}
	for range 2 {
		decision, err := s.verifyLoginChallenge(ctx, in)
		if err != nil || decision.Email == "" {
			if err == nil && isConsumedOTPOutcome(decision.Result.Outcome) {
				s.clearOTPChallengeContext(ctx, in.ChallengeID, nil)
			}
			return decision.Result, err
		}
		result, err := s.ProvisionVerifiedUser(ctx, s.otpSignup(in), decision)
		if !errors.Is(err, ErrConcurrentSignup) && !errors.Is(err, ErrAdmissionChanged) {
			if err == nil {
				s.clearOTPChallengeContext(ctx, in.ChallengeID, nil)
			}
			return result, err
		}
	}
	return public.LoginResult{}, apperr.New(apperr.KindDependency, public.CodeAdmissionDenied, "admission changed; retry verification")
}

func (s *Service) verifyLoginChallenge(ctx context.Context, in public.VerifyEmailOTPInput) (LoginDecision, error) {
	if s.store == nil {
		return LoginDecision{}, shared.NotConfigured("customer database ports")
	}
	var out LoginDecision
	var denial error
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		out, denial = LoginDecision{}, nil
		row, lockErr := s.lockLoginChallengeTx(txCtx, tx, in.ChallengeID)
		if lockErr != nil {
			return lockErr
		}
		now := s.clock.Now()
		challenge := domain.RehydrateOTPChallenge(row)
		if !challenge.IsUsable(otpPurpose, "", now) {
			return domain.OTPInvalid()
		}
		matched := (in.Email == "" || in.Email == row.EmailNormalized) && s.correctOTPCode(row, in.Code)
		if recErr := challenge.RecordVerification(otpPurpose, in.Email, matched, now); recErr != nil {
			denial = recErr
			if _, updErr := s.store.AttemptOrConsumeOTPChallenge(txCtx, tx, row.ID, now, false); updErr != nil {
				return updErr
			}
			return s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
				ID:               uuid.NewV7(),
				OccurredAt:       now,
				ActorType:        shared.SecurityActorAnonymous,
				Action:           shared.AuditOTPVerify,
				TargetType:       shared.AuditTargetOTPChallenge,
				TargetID:         public.FormatChallengeID(row.ID),
				Outcome:          shared.SecurityOutcomeFailure,
				IPMasked:         authctx.MaskIP(in.ClientIP),
				UserAgentSummary: authctx.SummarizeUserAgent(in.UserAgent),
			})
		}
		var decideErr error
		out, decideErr = s.decideVerifiedLogin(txCtx, tx, row.EmailNormalized, row.Locale, in, true)
		return decideErr
	})
	if err != nil {
		return LoginDecision{}, err
	}
	if denial != nil {
		return LoginDecision{}, denial
	}
	return s.finalizeVerifiedOTPDecision(ctx, out, in)
}

func (s *Service) lockLoginChallengeTx(ctx context.Context, tx db.GlobalTx, challengeID uuid.UUID) (domain.OTPChallengeRecord, error) {
	challengeEmail, err := s.store.GetOTPChallengeEmail(ctx, tx, challengeID)
	if shared.HasCode(err, public.CodeOTPChallengeNotFound) {
		return domain.OTPChallengeRecord{}, domain.OTPInvalid()
	}
	if err != nil {
		return domain.OTPChallengeRecord{}, err
	}
	// Acquire the admission email lock before locking the challenge row to preserve
	// LockAdmissionEmail -> iam_otp_challenges ordering against concurrent email changes.
	if err = s.store.LockAdmissionEmail(ctx, tx, challengeEmail); err != nil {
		return domain.OTPChallengeRecord{}, err
	}
	row, err := s.store.GetOTPChallengeForUpdate(ctx, tx, challengeID)
	if shared.HasCode(err, public.CodeOTPChallengeNotFound) {
		return domain.OTPChallengeRecord{}, domain.OTPInvalid()
	}
	if err != nil {
		return domain.OTPChallengeRecord{}, err
	}
	return row, nil
}

func (s *Service) finalizeVerifiedOTPDecision(ctx context.Context, out LoginDecision, in public.VerifyEmailOTPInput) (LoginDecision, error) {
	if out.MFAGate.RequiredForLogin() {
		client := public.LoginClient{ClientIP: in.ClientIP, UserAgent: in.UserAgent}
		mfaRes, mfaErr := s.factorSvc.IssueMFAChallenge(ctx, out.MFAGate, primaryMethodEmailOTP, client, nil)
		if mfaErr != nil {
			return LoginDecision{}, mfaErr
		}
		return LoginDecision{Result: mfaRes}, nil
	}
	if out.RequireSignupConfirmation {
		client := public.LoginClient{ClientIP: in.ClientIP, UserAgent: in.UserAgent}
		signupRes, signupErr := s.IssueSignupTicket(ctx, IssueSignupTicketInput{
			Email:                 out.Email,
			AuthMethod:            primaryMethodEmailOTP,
			SuggestedDisplayName:  firstNonEmpty(in.UserDisplayName, out.FallbackDisplayName),
			SuggestedTenantName:   in.TenantDisplayName,
			TenantInvitationToken: in.TenantInvitationToken,
			SignupInviteCode:      in.SignupInviteCode,
			Locale:                out.Locale,
			ReturnTo:              "/",
			Client:                client,
		})
		if signupErr != nil {
			return LoginDecision{}, signupErr
		}
		return LoginDecision{Result: signupRes}, nil
	}
	if out.Email == "" && out.VerifiedAdmissionEmail != "" {
		issued := s.IssueAdmissionTicketIfEligible(ctx, out)
		out.Result.AdmissionTicket = issued.Token
		out.Result.AdmissionTicketTTL = issued.TTL
	}
	return out, nil
}

func (s *Service) decideVerifiedLogin(
	ctx context.Context,
	tx db.GlobalTx,
	email, challengeLocale string,
	in public.VerifyEmailOTPInput,
	consumeOnAdmissionPause bool,
) (LoginDecision, error) {
	if s.store != nil {
		if err := s.store.LockAdmissionEmail(ctx, tx, email); err != nil {
			return LoginDecision{}, err
		}
	}
	known, user, err := s.sessions.FindUser(ctx, tx, email)
	if err != nil {
		return LoginDecision{}, err
	}
	if known {
		return s.completeKnownOTPLogin(ctx, tx, user, email, in)
	}
	decision, err := s.DecideVerifiedSignup(ctx, tx, email, in.TenantInvitationToken, in.SignupInviteCode, in.UserDisplayName, challengeLocale)
	if err != nil {
		return LoginDecision{}, err
	}
	if decision.Email == "" {
		if !consumeOnAdmissionPause {
			// Preserve the paired OTP challenge when magic link verification pauses on admission
			// so the 6-digit code in the same email remains usable.
			return decision, nil
		}
		return decision, s.consumeChallenge(ctx, tx, in.ChallengeID)
	}
	if s.settings.RequireSignupConfirmation {
		// Consume the OTP challenge atomically before issuing a longer-lived signup confirmation ticket.
		if consumeErr := s.consumeChallenge(ctx, tx, in.ChallengeID); consumeErr != nil {
			return LoginDecision{}, consumeErr
		}
		decision.RequireSignupConfirmation = true
	}
	return decision, nil
}

func (s *Service) completeKnownOTPLogin(ctx context.Context, tx db.GlobalTx, user public.User, email string, in public.VerifyEmailOTPInput) (LoginDecision, error) {
	if user.Status != public.UserActive {
		return LoginDecision{}, domain.OTPInvalid()
	}
	locked, err := s.sessions.LockActiveCustomer(ctx, tx, user.ID)
	if err != nil {
		if shared.HasCode(err, public.CodeUserInactive) {
			return LoginDecision{}, domain.OTPInvalid()
		}
		return LoginDecision{}, err
	}
	if locked.EmailNormalized != email {
		return LoginDecision{}, domain.OTPInvalid()
	}
	if consumeErr := s.consumeChallenge(ctx, tx, in.ChallengeID); consumeErr != nil {
		return LoginDecision{}, consumeErr
	}
	if s.factorSvc != nil {
		gate, gateErr := s.factorSvc.CheckPrimaryLoginMFA(ctx, tx, locked)
		if gateErr != nil {
			return LoginDecision{}, gateErr
		}
		if gate.RequiredForLogin() {
			return LoginDecision{MFAGate: gate}, nil
		}
	}
	client := public.LoginClient{ClientIP: in.ClientIP, UserAgent: in.UserAgent}
	result, err := s.sessions.CompleteSessionLogin(ctx, tx, locked, client, shared.SessionIssueOptions{Assurance: shared.AssuranceAAL1})
	return LoginDecision{Result: result}, err
}

// DecideVerifiedSignup evaluates single-tenant bootstrap, orthogonal admission switches,
// tenant invitations, waitlist approvals, and signup invitation codes for a brand-new verified email.
// Read-only: never consumes a signup invitation use here (atomic consumption occurs in ProvisionVerifiedUser).
func (s *Service) DecideVerifiedSignup(
	ctx context.Context,
	tx db.GlobalTx,
	email, token, signupInviteCode, displayName, locale string,
) (LoginDecision, error) {
	return s.decideSignup(ctx, tx, email, token, signupInviteCode, displayName, locale, true)
}

// decideUnverifiedSignup evaluates signup admission for flows that have not proved email ownership
// (such as local password registration), ensuring restricted hooks never treat the email as verified
// or issue a verified admission ticket.
func (s *Service) decideUnverifiedSignup(
	ctx context.Context,
	tx db.GlobalTx,
	email, token, signupInviteCode, displayName, locale string,
) (LoginDecision, error) {
	return s.decideSignup(ctx, tx, email, token, signupInviteCode, displayName, locale, false)
}

func (s *Service) decideSignup(
	ctx context.Context,
	tx db.GlobalTx,
	email, token, signupInviteCode, displayName, locale string,
	emailVerified bool,
) (LoginDecision, error) {
	token = strings.TrimSpace(token)
	signupInviteCode = strings.TrimSpace(signupInviteCode)
	now := s.clock.Now()

	bootstrapDecision, singleTenantDefaultTenant, handled, err := s.resolveSingleTenantSignupContext(ctx, tx, email, token, signupInviteCode, locale)
	if err != nil || handled {
		return bootstrapDecision, err
	}

	policy, err := s.effectiveAdmissionPolicyInTx(ctx, tx)
	if err != nil {
		return LoginDecision{}, err
	}
	invite, err := s.tenantSvc.DiscoverInvitation(ctx, tx, token, email, now)
	if err != nil {
		return LoginDecision{}, err
	}

	// 1. Open signup: allow directly and NEVER burn a signup invitation use.
	if policy.OpenSignup {
		return decideOpenSignup(email, locale, token, invite, singleTenantDefaultTenant)
	}

	// 2. Tenant invitation signup (when allowed by allow_tenant_invite_signup).
	if !invite.ID.IsZero() && policy.AllowTenantInviteSignup {
		return LoginDecision{Email: email, Locale: locale, Invite: invite}, nil
	}

	// 3–4. Signup admission grant (approved waitlist or signup invitation code) or restricted fallback.
	return s.decideRestrictedSignup(ctx, tx, policy, email, token, signupInviteCode, displayName, locale, invite, singleTenantDefaultTenant, now, emailVerified)
}

// IssueAdmissionTicketIfEligible mints a short-lived opaque admission ticket outside any PostgreSQL
// transaction when a verified signup was paused by restricted admission.
// Transient store errors degrade gracefully.
func (s *Service) IssueAdmissionTicketIfEligible(ctx context.Context, decision LoginDecision) iamspi.IssuedAdmissionTicket {
	if decision.VerifiedAdmissionEmail == "" || s.signupAdmission == nil {
		return iamspi.IssuedAdmissionTicket{}
	}
	issued, err := s.signupAdmission.IssueAdmissionTicket(ctx, iamspi.AdmissionTicketInput{
		Outcome:         decision.Result.Outcome,
		EmailNormalized: decision.VerifiedAdmissionEmail,
		DisplayName:     decision.VerifiedAdmissionDisplayName,
		Locale:          decision.VerifiedAdmissionLocale,
	})
	if err != nil {
		s.logger.WarnContext(ctx, "iam admission ticket issuance failed",
			slog.String("outcome", string(decision.Result.Outcome)),
			slog.Any("error", err),
		)
		return iamspi.IssuedAdmissionTicket{}
	}
	issued.Token = strings.TrimSpace(issued.Token)
	if issued.Token == "" {
		return iamspi.IssuedAdmissionTicket{}
	}
	return issued
}

func (s *Service) resolveSingleTenantSignupContext(
	ctx context.Context,
	tx db.GlobalTx,
	email, token, signupInviteCode, locale string,
) (LoginDecision, public.TenantID, bool, error) {
	if !s.settings.IsSingleTenant() {
		return LoginDecision{}, public.TenantID{}, false, nil
	}
	state, initialized, err := s.getInstanceStateInTx(ctx, tx)
	if err != nil {
		return LoginDecision{}, public.TenantID{}, false, err
	}
	if initialized {
		return LoginDecision{}, state.DefaultTenantID, false, nil
	}
	if token != "" {
		return LoginDecision{}, public.TenantID{}, false, domain.InvitationUnavailable()
	}
	if signupInviteCode != "" {
		return LoginDecision{}, public.TenantID{}, false, domain.SignupInvitationInvalid()
	}
	return LoginDecision{
		Email:                 email,
		Locale:                locale,
		SingleTenantBootstrap: true,
	}, public.TenantID{}, true, nil
}

func decideOpenSignup(
	email, locale, token string,
	invite public.TenantInvitation,
	singleTenantDefaultTenant public.TenantID,
) (LoginDecision, error) {
	if token != "" && invite.ID.IsZero() {
		return LoginDecision{}, domain.InvitationUnavailable()
	}
	out := LoginDecision{Email: email, Locale: locale, Invite: invite}
	if invite.ID.IsZero() && !singleTenantDefaultTenant.IsZero() {
		out.SingleTenantJoinTenantID = singleTenantDefaultTenant
	}
	return out, nil
}

func decideStaticRestrictedSignup(
	policy public.AdmissionPolicy,
	signupInviteCode string,
	invite public.TenantInvitation,
) (LoginDecision, error) {
	if signupInviteCode != "" {
		return LoginDecision{}, domain.SignupInvitationInvalid()
	}
	if !invite.ID.IsZero() && !policy.AllowTenantInviteSignup {
		return LoginDecision{}, domain.TenantInviteSignupDisabled()
	}
	if policy.WaitlistEnabled {
		return LoginDecision{Result: public.LoginResult{Outcome: public.AuthOutcomeWaitlistRequired}}, nil
	}
	return LoginDecision{Result: public.LoginResult{Outcome: public.AuthOutcomeInviteRequired}}, nil
}

func (s *Service) decideRestrictedSignup(
	ctx context.Context,
	tx db.GlobalTx,
	policy public.AdmissionPolicy,
	email, token, signupInviteCode, displayName, locale string,
	invite public.TenantInvitation,
	singleTenantDefaultTenant public.TenantID,
	now time.Time,
	emailVerified bool,
) (LoginDecision, error) {
	if s.signupAdmission == nil {
		return decideStaticRestrictedSignup(policy, signupInviteCode, invite)
	}
	tenantInviteBlocked := !invite.ID.IsZero() && !policy.AllowTenantInviteSignup
	dec, err := s.signupAdmission.DecideRestrictedSignupTx(ctx, tx, iamspi.RestrictedSignupInput{
		EmailNormalized:      email,
		EmailVerified:        emailVerified,
		DisplayName:          displayName,
		Locale:               locale,
		SignupInviteCode:     signupInviteCode,
		AllowWaitlistEnqueue: policy.WaitlistEnabled && !tenantInviteBlocked,
		Now:                  now,
	})
	if err != nil {
		return LoginDecision{}, err
	}
	if !dec.Allowed {
		if tenantInviteBlocked {
			return LoginDecision{}, domain.TenantInviteSignupDisabled()
		}
		out := LoginDecision{Result: public.LoginResult{Outcome: dec.Outcome}}
		if emailVerified {
			out.VerifiedAdmissionEmail = email
			out.VerifiedAdmissionDisplayName = displayName
			out.VerifiedAdmissionLocale = locale
		}
		return out, nil
	}
	if token != "" && invite.ID.IsZero() {
		return LoginDecision{}, domain.InvitationUnavailable()
	}
	out := LoginDecision{
		Email:               email,
		Locale:              locale,
		FallbackDisplayName: dec.FallbackDisplayName,
		Invite:              invite,
		AdmissionGrantID:    dec.GrantID,
	}
	if invite.ID.IsZero() && !singleTenantDefaultTenant.IsZero() {
		out.SingleTenantJoinTenantID = singleTenantDefaultTenant
	}
	return out, nil
}

func (s *Service) otpSignup(in public.VerifyEmailOTPInput) VerifiedSignup {
	return VerifiedSignup{
		Client:                public.LoginClient{ClientIP: in.ClientIP, UserAgent: in.UserAgent},
		TenantInvitationToken: strings.TrimSpace(in.TenantInvitationToken),
		SignupInviteCode:      strings.TrimSpace(in.SignupInviteCode),
		UserDisplayName:       in.UserDisplayName,
		TenantDisplayName:     in.TenantDisplayName,
		AuthMethod:            primaryMethodEmailOTP,
		Validate: func(ctx context.Context, tx db.Tx, email string) error {
			return s.revalidateChallenge(ctx, tx, in, email)
		},
		Bind: func(ctx context.Context, tx db.Tx, _ public.User) error {
			return s.consumeChallenge(ctx, tx, in.ChallengeID)
		},
	}
}

// ProvisionVerifiedUser atomically provisions a new user, initial tenant (or single-tenant/invite membership), and browser session.
// Passes active tx directly into SPI CreateTenant middlewares in multi-tenant mode.
func (s *Service) ProvisionVerifiedUser(ctx context.Context, in VerifiedSignup, decision LoginDecision) (public.LoginResult, error) {
	if s.events == nil {
		return public.LoginResult{}, shared.NotConfigured("event publisher")
	}
	if decision.SingleTenantBootstrap {
		return s.provisionSingleTenantBootstrap(ctx, in, decision)
	}
	if s.tx == nil {
		return public.LoginResult{}, shared.NotConfigured("tenant database transactor")
	}
	userID := public.NewUserID()
	tenantID, willCreatePersonalTenant := resolveSignupTenantTarget(decision)
	userAvatarKey, tenantAvatarKey := s.ingestSignupAvatars(ctx, in.SuggestedAvatarURL, userID, tenantID, willCreatePersonalTenant)
	var out public.LoginResult
	runInTenant := func(handleAttempt int) error {
		provision := func(txCtx context.Context, tx db.Tx) error {
			var txErr error
			out, txErr = s.provisionInTenant(txCtx, tx, in, decision, userID, tenantID, userAvatarKey, tenantAvatarKey, handleAttempt)
			return txErr
		}
		if !decision.Invite.ID.IsZero() || !decision.SingleTenantJoinTenantID.IsZero() {
			return s.tx.WithinTenantTx(ctx, tenantID.UUID(), nil, provision)
		}
		return s.provisionNewTenantUser(ctx, userID, tenantID, provision)
	}
	retrySlug := decision.Invite.ID.IsZero() && decision.SingleTenantJoinTenantID.IsZero()
	err := retryGeneratedIdentityCollisions(retrySlug, runInTenant)
	if err != nil {
		s.cleanupSignupAvatars(ctx, userAvatarKey, tenantAvatarKey)
		return public.LoginResult{}, err
	}
	return out, nil
}

func (s *Service) provisionSingleTenantBootstrap(ctx context.Context, in VerifiedSignup, decision LoginDecision) (public.LoginResult, error) {
	if s.store == nil {
		return public.LoginResult{}, shared.NotConfigured("instance state repository")
	}
	userID := public.NewUserID()
	tenantID := public.NewTenantID()
	userAvatarKey, _ := s.ingestSignupAvatars(ctx, in.SuggestedAvatarURL, userID, tenantID, false)
	var (
		out              public.LoginResult
		racedInitialized public.TenantID
	)
	err := retryGeneratedIdentityCollisions(false, func(handleAttempt int) error {
		return s.sessions.WithinGlobal(ctx, func(txCtx context.Context, gtx db.GlobalTx) error {
			out = public.LoginResult{}
			racedInitialized = public.TenantID{}
			var txErr error
			out, racedInitialized, txErr = s.executeSingleTenantBootstrapTx(txCtx, gtx, in, decision, userID, tenantID, userAvatarKey, handleAttempt)
			return txErr
		})
	})
	if err != nil {
		s.cleanupSignupAvatars(ctx, userAvatarKey, "")
		if !racedInitialized.IsZero() {
			s.recordInstanceInitialized(racedInitialized)
		}
		return public.LoginResult{}, err
	}
	s.recordInstanceInitialized(tenantID)
	authMethod := in.AuthMethod
	if authMethod == "" {
		authMethod = "verified_signup"
	}
	s.logger.InfoContext(ctx, "iam single-tenant instance bootstrapped",
		slog.String("default_tenant_id", tenantID.String()),
		slog.String("owner_user_id", userID.String()),
		slog.String("auth_method", authMethod),
	)
	return out, nil
}

func (s *Service) executeSingleTenantBootstrapTx(
	txCtx context.Context,
	gtx db.GlobalTx,
	in VerifiedSignup,
	decision LoginDecision,
	userID public.UserID,
	tenantID public.TenantID,
	userAvatarKey string,
	handleAttempt int,
) (public.LoginResult, public.TenantID, error) {
	if lockErr := s.store.LockInstanceBootstrap(txCtx, gtx); lockErr != nil {
		return public.LoginResult{}, public.TenantID{}, lockErr
	}
	existing, initialized, stateErr := s.store.GetInstanceState(txCtx, gtx)
	if stateErr != nil {
		return public.LoginResult{}, public.TenantID{}, stateErr
	}
	if initialized {
		return public.LoginResult{}, existing.DefaultTenantID, ErrAdmissionChanged
	}
	var out public.LoginResult
	if scopeErr := db.WithTenantScope(txCtx, gtx, tenantID.UUID(), func(tenantCtx context.Context, tx db.Tx) error {
		var provErr error
		out, provErr = s.provisionInTenant(tenantCtx, tx, in, decision, userID, tenantID, userAvatarKey, "", handleAttempt)
		return provErr
	}); scopeErr != nil {
		return public.LoginResult{}, public.TenantID{}, scopeErr
	}
	now := s.clock.Now()
	if _, insErr := s.store.InsertInstanceState(txCtx, gtx, tenantID, now); insErr != nil {
		return public.LoginResult{}, public.TenantID{}, insErr
	}
	err := s.security.RecordEvent(txCtx, gtx, domain.AuthSecurityEvent{
		ID:               uuid.NewV7(),
		OccurredAt:       now,
		ActorType:        shared.SecurityActorCustomer,
		ActorID:          new(userID.UUID()),
		Action:           shared.AuditInstanceBootstrap,
		TargetType:       shared.AuditTargetTenant,
		TargetID:         tenantID.String(),
		Outcome:          shared.SecurityOutcomeSuccess,
		IPMasked:         authctx.MaskIP(in.Client.ClientIP),
		UserAgentSummary: authctx.SummarizeUserAgent(in.Client.UserAgent),
	})
	return out, public.TenantID{}, err
}

func retryGeneratedIdentityCollisions(retrySlug bool, fn func(handleAttempt int) error) error {
	handleAttempt := 0
	slugRetries := 0
	for {
		err := fn(handleAttempt)
		switch {
		case shared.HasCode(err, public.CodeHandleTaken):
			handleAttempt++
			if handleAttempt >= maxGeneratedHandleAttempts {
				return err
			}
		case retrySlug && shared.HasCode(err, public.CodeTenantSlugTaken):
			slugRetries++
			if slugRetries >= maxGeneratedSlugAttempts {
				return err
			}
		default:
			return err
		}
	}
}

func (s *Service) provisionNewTenantUser(
	ctx context.Context,
	userID public.UserID,
	tenantID public.TenantID,
	provision func(context.Context, db.Tx) error,
) error {
	return s.tx.WithinTenantTx(ctx, tenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		var ownedTenantIDs []public.TenantID
		if s.store != nil {
			if lockErr := s.store.LockTenantOwner(txCtx, tx, userID); lockErr != nil {
				return lockErr
			}
			if listErr := db.WithActorScope(txCtx, tx, userID.UUID(), func(aCtx context.Context) error {
				var err error
				ownedTenantIDs, err = s.store.ListOwnedActiveTenantIDsInTx(aCtx, tx, userID, s.policy.OwnerRoles())
				return err
			}); listErr != nil {
				return listErr
			}
		}
		return s.middlewares.RunCreateTenant(txCtx, tx, userID, ownedTenantIDs, func(mwCtx context.Context) error {
			if ctxErr := mwCtx.Err(); ctxErr != nil {
				return ctxErr
			}
			return provision(txCtx, tx)
		})
	})
}

func (s *Service) ingestSignupAvatars(
	ctx context.Context,
	externalURL string,
	userID public.UserID,
	tenantID public.TenantID,
	copyToPersonalTenant bool,
) (string, string) {
	if s.avatars == nil || strings.TrimSpace(externalURL) == "" {
		return "", ""
	}
	webpBytes, err := s.avatars.FetchAndProcess(ctx, externalURL)
	if err != nil {
		s.logger.WarnContext(ctx, "iam_signup_avatar_ingest_skipped", slog.String("error", err.Error()))
		return "", ""
	}
	userKey, err := s.avatars.NewUserKey(userID)
	if err != nil {
		s.logger.WarnContext(ctx, "iam_signup_avatar_key_failed", slog.String("error", err.Error()))
		return "", ""
	}
	if putErr := s.avatars.Put(ctx, userKey, webpBytes); putErr != nil {
		s.logger.WarnContext(ctx, "iam_signup_avatar_upload_failed", slog.String("error", putErr.Error()))
		return "", ""
	}
	if !copyToPersonalTenant || tenantID.IsZero() {
		return userKey, ""
	}
	tenantKey, err := s.avatars.NewTenantKey(tenantID)
	if err != nil {
		s.logger.WarnContext(ctx, "iam_signup_tenant_avatar_key_failed", slog.String("error", err.Error()))
		return userKey, ""
	}
	if putErr := s.avatars.Put(ctx, tenantKey, webpBytes); putErr != nil {
		s.logger.WarnContext(ctx, "iam_signup_tenant_avatar_upload_failed", slog.String("error", putErr.Error()))
		return userKey, ""
	}
	return userKey, tenantKey
}

func resolveSignupTenantTarget(decision LoginDecision) (public.TenantID, bool) {
	if !decision.Invite.TenantID.IsZero() {
		return decision.Invite.TenantID, false
	}
	if !decision.SingleTenantJoinTenantID.IsZero() {
		return decision.SingleTenantJoinTenantID, false
	}
	return public.NewTenantID(), !decision.SingleTenantBootstrap && decision.Invite.ID.IsZero()
}

func (s *Service) cleanupSignupAvatars(ctx context.Context, userKey, tenantKey string) {
	if s.avatars == nil {
		return
	}
	if userKey != "" {
		s.avatars.DeleteBestEffort(ctx, userKey)
	}
	if tenantKey != "" {
		s.avatars.DeleteBestEffort(ctx, tenantKey)
	}
}

func (s *Service) provisionInTenant(
	ctx context.Context,
	tx db.Tx,
	in VerifiedSignup,
	decision LoginDecision,
	userID public.UserID,
	tenantID public.TenantID,
	userAvatarKey string,
	tenantAvatarKey string,
	handleAttempt int,
) (public.LoginResult, error) {
	tenantRec, invite, prepared, err := s.prepareSignupInTenant(ctx, tx, in, decision, tenantID)
	if err != nil {
		return public.LoginResult{}, err
	}
	now := s.clock.Now()
	name := strings.TrimSpace(in.UserDisplayName)
	if name == "" {
		name = strings.TrimSpace(prepared.FallbackDisplayName)
	}
	handle, err := s.generateHandle(name, decision.Email, handleAttempt)
	if err != nil {
		return public.LoginResult{}, err
	}
	userLocale := s.resolveSignupLocale(decision.Locale, prepared.FallbackLocale)
	userAgg, userCreatedEvt, err := domain.NewUser(userID, decision.Email, name, handle, userLocale, now)
	if err != nil {
		return public.LoginResult{}, err
	}
	userAgg.Record.AvatarObjectKey = userAvatarKey
	user, err := s.store.InsertUser(ctx, tx, userAgg.Record)
	if err != nil {
		return public.LoginResult{}, err
	}
	if bindErr := in.Bind(ctx, tx, user); bindErr != nil {
		return public.LoginResult{}, bindErr
	}
	if legalErr := s.recordLegalAcceptancesTx(ctx, tx, user.ID, in.AcceptedLegalDocuments, in.Client, in.AuthMethod, now); legalErr != nil {
		return public.LoginResult{}, legalErr
	}
	membership, err := s.joinInitialTenant(ctx, tx, user, tenantID, tenantRec, invite, decision, in.TenantDisplayName, tenantAvatarKey, now)
	if err != nil {
		return public.LoginResult{}, err
	}
	if pubErr := s.events.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventUserCreatedV1,
		Scope: events.ScopeGlobal, TenantID: uuid.Nil(), Subject: user.ID.String(), Time: now,
		Data: userCreatedEvt,
	}); pubErr != nil {
		return public.LoginResult{}, pubErr
	}
	result, err := s.sessions.IssueBrowserSession(ctx, tx, user, &membership, in.Client, shared.SessionIssueOptions{Assurance: in.SessionAssurance})
	result.Tenants = []public.Membership{membership}
	return result, err
}

func (s *Service) prepareSignupInTenant(
	ctx context.Context,
	tx db.Tx,
	in VerifiedSignup,
	decision LoginDecision,
	tenantID public.TenantID,
) (public.Tenant, public.TenantInvitation, iamspi.SignupAdmissionProfile, error) {
	if err := in.Validate(ctx, tx, decision.Email); err != nil {
		return public.Tenant{}, public.TenantInvitation{}, iamspi.SignupAdmissionProfile{}, err
	}
	if s.store != nil {
		if err := s.store.LockAdmissionEmail(ctx, tx, decision.Email); err != nil {
			return public.Tenant{}, public.TenantInvitation{}, iamspi.SignupAdmissionProfile{}, err
		}
	}
	known, _, err := s.sessions.FindUser(ctx, tx, decision.Email)
	if err != nil {
		return public.Tenant{}, public.TenantInvitation{}, iamspi.SignupAdmissionProfile{}, err
	}
	if known {
		return public.Tenant{}, public.TenantInvitation{}, iamspi.SignupAdmissionProfile{}, ErrConcurrentSignup
	}
	var tenantRec public.Tenant
	var invite public.TenantInvitation
	if !decision.Invite.ID.IsZero() {
		tenantRec, invite, err = s.tenantSvc.LockInvitation(ctx, tx, tenantID, in.TenantInvitationToken, decision.Email)
		if err != nil {
			return public.Tenant{}, public.TenantInvitation{}, iamspi.SignupAdmissionProfile{}, err
		}
	}
	profile, err := s.consumeAdmissionGrantInTenant(ctx, tx, in, decision, invite)
	if err != nil {
		return public.Tenant{}, public.TenantInvitation{}, iamspi.SignupAdmissionProfile{}, err
	}
	return tenantRec, invite, profile, nil
}

func (s *Service) consumeAdmissionGrantInTenant(
	ctx context.Context,
	tx db.Tx,
	in VerifiedSignup,
	decision LoginDecision,
	invite public.TenantInvitation,
) (iamspi.SignupAdmissionProfile, error) {
	grantRequired := false
	if !decision.SingleTenantBootstrap {
		policy, err := s.effectiveAdmissionPolicyInTx(ctx, tx)
		if err != nil {
			return iamspi.SignupAdmissionProfile{}, err
		}
		if !policy.OpenSignup && (invite.ID.IsZero() || !policy.AllowTenantInviteSignup) {
			grantRequired = true
		}
	}
	if s.signupAdmission == nil {
		if grantRequired {
			return iamspi.SignupAdmissionProfile{}, ErrAdmissionChanged
		}
		return iamspi.SignupAdmissionProfile{}, nil
	}
	profile, err := s.signupAdmission.ConsumeSignupAdmissionTx(ctx, tx, iamspi.SignupConsumeInput{
		EmailNormalized:  decision.Email,
		GrantRequired:    grantRequired,
		GrantID:          decision.AdmissionGrantID,
		SignupInviteCode: in.SignupInviteCode,
		Now:              s.clock.Now(),
	})
	if errors.Is(err, iamspi.ErrSignupAdmissionChanged) {
		return iamspi.SignupAdmissionProfile{}, ErrAdmissionChanged
	}
	return profile, err
}

func (s *Service) resolveSignupLocale(challengeOrStateLocale, waitlistLocale string) string {
	if loc, ok := s.locale.MatchTag(challengeOrStateLocale); ok {
		return loc
	}
	if loc, ok := s.locale.MatchTag(waitlistLocale); ok {
		return loc
	}
	return s.locale.DefaultLocale()
}

func (s *Service) joinInitialTenant(
	ctx context.Context,
	tx db.Tx,
	user public.User,
	tenantID public.TenantID,
	tenantRec public.Tenant,
	invite public.TenantInvitation,
	decision LoginDecision,
	name string,
	tenantAvatarKey string,
	now time.Time,
) (public.Membership, error) {
	if !invite.ID.IsZero() {
		member, err := s.tenantSvc.AcceptInvitationTx(ctx, tx, tenantRec, invite, user.ID, now)
		return public.Membership{Tenant: tenantRec, Member: member}, err
	}
	if !decision.SingleTenantJoinTenantID.IsZero() {
		return s.tenantSvc.AddMemberToExistingTenantTx(ctx, tx, decision.SingleTenantJoinTenantID, user.ID, public.RoleMember, now)
	}
	displayName, slug, err := s.resolveInitialTenantIdentity(user, decision, name)
	if err != nil {
		return public.Membership{}, err
	}
	tenantAgg, createdEvt, err := domain.NewTenant(tenantID, slug, displayName, user.ID, now)
	if err != nil {
		return public.Membership{}, err
	}
	if !decision.SingleTenantBootstrap && tenantAvatarKey != "" {
		tenantAgg.Record.AvatarObjectKey = tenantAvatarKey
	}
	return s.tenantSvc.PersistNewTenant(ctx, tx, tenantAgg, createdEvt)
}

func (s *Service) resolveInitialTenantIdentity(user public.User, decision LoginDecision, name string) (string, string, error) {
	displayName := strings.TrimSpace(name)
	if decision.SingleTenantBootstrap {
		if displayName == "" {
			displayName = s.settings.SingleTenantNameOrDefault()
		}
		return displayName, s.settings.SingleTenantSlugOrDefault(), nil
	}
	if displayName != "" {
		slug, err := domain.GenerateTenantSlug(displayName)
		return displayName, slug, err
	}
	fallback := s.settings.PersonalTenantNameOrDefault()
	displayName = domain.DerivePersonalTenantDisplayName(user.DisplayName, user.Email, fallback)
	slug, err := domain.GeneratePersonalTenantSlug(user.DisplayName, user.Email, fallback)
	return displayName, slug, err
}

func (s *Service) revalidateChallenge(ctx context.Context, tx db.Tx, in public.VerifyEmailOTPInput, email string) error {
	// Acquire the admission email lock before locking the challenge row to match
	// verifyLoginChallenge and prevent AB-BA deadlocks with concurrent email changes.
	if s.store != nil {
		if err := s.store.LockAdmissionEmail(ctx, tx, email); err != nil {
			return err
		}
	}
	row, err := s.store.GetOTPChallengeForUpdate(ctx, tx, in.ChallengeID)
	if shared.HasCode(err, public.CodeOTPChallengeNotFound) {
		return domain.OTPInvalid()
	}
	if err != nil {
		return err
	}
	challenge := domain.RehydrateOTPChallenge(row)
	if !challenge.IsUsable(otpPurpose, email, s.clock.Now()) || !s.correctOTPCode(row, in.Code) {
		return domain.OTPInvalid()
	}
	return nil
}

func (s *Service) consumeChallenge(ctx context.Context, tx db.WriteTx, id uuid.UUID) error {
	ok, err := s.store.AttemptOrConsumeOTPChallenge(ctx, tx, id, s.clock.Now(), true)
	if err != nil {
		return err
	}
	if !ok {
		return domain.OTPInvalid()
	}
	return nil
}

func (s *Service) otpHMAC(id uuid.UUID, email, code string) []byte {
	return crypto.HMACSHA256([]byte(s.settings.OTPPepper.ExposeSecret()), id.String()+"\x00"+email+"\x00"+code)
}

func (s *Service) correctOTPCode(challenge domain.OTPChallengeRecord, code string) bool {
	if len(code) != otpCodeDigits {
		return false
	}
	return crypto.ConstantTimeEqual(challenge.CodeHMAC, s.otpHMAC(challenge.ID, challenge.EmailNormalized, code))
}
