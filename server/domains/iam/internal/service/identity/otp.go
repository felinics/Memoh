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
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

const (
	otpPurpose               = "LOGIN"
	rateLimitOTPSend         = "otp.send"
	rateLimitOTPVerify       = "otp.verify"
	otpCodeDigits            = 6
	otpDedupPrefix           = "iam.otp:"
	primaryMethodEmailOTP    = "EMAIL_OTP"
	maxGeneratedSlugAttempts = 3
)

// Sentinel errors signaling optimistic retry races during concurrent signup provisioning.
var (
	ErrConcurrentSignup = errors.New("iam: email enrolled concurrently")
	ErrAdmissionChanged = errors.New("iam: admission changed during signup")
)

// LoginDecision holds the outcome of verifying a primary login proof prior to provisioning.
type LoginDecision struct {
	Email                     string
	Locale                    string
	FallbackDisplayName       string
	Invite                    public.TeamInvitation
	AdmissionGrantID          uuid.UUID
	MFAGate                   factor.MFAGate
	Result                    public.LoginResult
	SingleTenantBootstrap     bool
	SingleTenantJoinTeamID    public.TeamID
	RequireSignupConfirmation bool
}

// VerifiedSignup describes callbacks for atomically provisioning a newly verified customer identity.
type VerifiedSignup struct {
	Client                 public.LoginClient
	TeamInvitationToken    string
	SignupInviteCode       string
	UserDisplayName        string
	TeamDisplayName        string
	AuthMethod             string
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
	if s.settings.OTPPepper.IsEmpty() || s.otp == nil {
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
	err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		return s.sendEmailOTPTx(txCtx, tx, out, email, code, in, acceptLang, now)
	})
	if err != nil {
		return public.SendEmailOTPResult{}, err
	}
	return out, nil
}

func (s *Service) sendEmailOTPTx(
	ctx context.Context,
	tx db.GlobalTx,
	out public.SendEmailOTPResult,
	email, code string,
	in public.SendEmailOTPInput,
	acceptLang string,
	now time.Time,
) error {
	known, user, err := s.sessions.FindUser(ctx, tx, email)
	if err != nil {
		return err
	}
	locale, suppressed, err := s.resolveSendOTPLocaleAndAdmission(ctx, tx, known, user, email, in, acceptLang, now)
	if err != nil || suppressed {
		return err
	}
	challenge, err := domain.NewOTPChallenge(
		out.ChallengeID, email, otpPurpose,
		s.otpHMAC(out.ChallengeID, email, code),
		s.settings.OTPMaxAttempts, s.settings.OTPTTL,
		locale, now,
	)
	if err != nil {
		return err
	}
	if err := s.otp.CreateOTPChallenge(ctx, tx, challenge.Record); err != nil {
		return err
	}
	return s.mailer.EnqueueAuthOTPTx(ctx, tx, "send_email_otp", iamspi.AuthOTPMail{
		DedupKey:     otpDedupPrefix + out.ChallengeID.String(),
		ToEmail:      email,
		Locale:       locale,
		ExpiresAt:    out.ExpiresAt,
		Code:         crypto.NewBearer(code),
		ValidMinutes: int(s.settings.OTPTTL / time.Minute),
	})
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
	suppressed, err := s.shouldSuppressAnonymousOTP(ctx, tx, email, in.TeamInvitationToken, in.SignupInviteCode, now)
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
	if policy.AllowTeamInviteSignup {
		invite, invErr := s.teamSvc.DiscoverInvitation(ctx, tx, inviteToken, email, now)
		if invErr != nil || !invite.ID.IsZero() {
			return false, invErr
		}
	}
	if s.signupAdmission == nil {
		return true, nil
	}
	hasGrant, err := s.signupAdmission.HasRestrictedSignupGrantTx(ctx, tx, email, signupInviteCode, now)
	return !hasGrant, err
}

// VerifyEmailOTP validates a locked challenge, records failed attempts, and issues a one-time session or MFA ticket.
func (s *Service) VerifyEmailOTP(ctx context.Context, in public.VerifyEmailOTPInput) (public.LoginResult, error) {
	res, err := s.verifyEmailOTP(ctx, in)
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodEmailOTP, res.Outcome, err)
	return res, err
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
	for range 2 {
		decision, err := s.verifyLoginChallenge(ctx, in)
		if err != nil || decision.Email == "" {
			return decision.Result, err
		}
		result, err := s.ProvisionVerifiedUser(ctx, s.otpSignup(in), decision)
		if !errors.Is(err, ErrConcurrentSignup) && !errors.Is(err, ErrAdmissionChanged) {
			return result, err
		}
	}
	return public.LoginResult{}, apperr.New(apperr.KindDependency, public.CodeAdmissionDenied, "admission changed; retry verification")
}

func (s *Service) verifyLoginChallenge(ctx context.Context, in public.VerifyEmailOTPInput) (LoginDecision, error) {
	if s.otp == nil || s.users == nil {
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
			if _, updErr := s.otp.AttemptOrConsumeOTPChallenge(txCtx, tx, row.ID, now, false); updErr != nil {
				return updErr
			}
			return s.security.RecordEvent(txCtx, tx, ports.AuthSecurityEvent{
				ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorAnonymous, Action: shared.AuditOTPVerify,
				TargetType: shared.AuditTargetOTPChallenge, TargetID: public.FormatChallengeID(row.ID),
				Outcome: shared.SecurityOutcomeFailure, IPMasked: domain.MaskIP(in.ClientIP),
			})
		}
		var decideErr error
		out, decideErr = s.decideVerifiedLogin(txCtx, tx, row.EmailNormalized, row.Locale, in)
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
	challengeEmail, err := s.otp.GetOTPChallengeEmail(ctx, tx, challengeID)
	if shared.HasCode(err, public.CodeOTPChallengeNotFound) {
		return domain.OTPChallengeRecord{}, domain.OTPInvalid()
	}
	if err != nil {
		return domain.OTPChallengeRecord{}, err
	}
	// Acquire the admission email lock before locking the challenge row to preserve
	// LockAdmissionEmail -> iam_otp_challenges ordering against concurrent email changes.
	if err = s.users.LockAdmissionEmail(ctx, tx, challengeEmail); err != nil {
		return domain.OTPChallengeRecord{}, err
	}
	row, err := s.otp.GetOTPChallengeForUpdate(ctx, tx, challengeID)
	if shared.HasCode(err, public.CodeOTPChallengeNotFound) {
		return domain.OTPChallengeRecord{}, domain.OTPInvalid()
	}
	if err != nil {
		return domain.OTPChallengeRecord{}, err
	}
	return row, nil
}

func (s *Service) finalizeVerifiedOTPDecision(ctx context.Context, out LoginDecision, in public.VerifyEmailOTPInput) (LoginDecision, error) {
	if out.MFAGate.Required() {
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
			Email:                out.Email,
			AuthMethod:           primaryMethodEmailOTP,
			SuggestedDisplayName: firstNonEmpty(in.UserDisplayName, out.FallbackDisplayName),
			SuggestedTeamName:    in.TeamDisplayName,
			TeamInvitationToken:  in.TeamInvitationToken,
			SignupInviteCode:     in.SignupInviteCode,
			Locale:               out.Locale,
			ReturnTo:             "/",
			Client:               client,
		})
		if signupErr != nil {
			return LoginDecision{}, signupErr
		}
		return LoginDecision{Result: signupRes}, nil
	}
	return out, nil
}

func (s *Service) decideVerifiedLogin(ctx context.Context, tx db.GlobalTx, email, challengeLocale string, in public.VerifyEmailOTPInput) (LoginDecision, error) {
	if s.users != nil {
		if err := s.users.LockAdmissionEmail(ctx, tx, email); err != nil {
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
	decision, err := s.DecideVerifiedSignup(ctx, tx, email, in.TeamInvitationToken, in.SignupInviteCode, in.UserDisplayName, challengeLocale)
	if err != nil {
		return LoginDecision{}, err
	}
	if decision.Email == "" {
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
		if gate.Required() {
			return LoginDecision{MFAGate: gate}, nil
		}
	}
	client := public.LoginClient{ClientIP: in.ClientIP, UserAgent: in.UserAgent}
	result, err := s.sessions.CompleteSessionLogin(ctx, tx, locked, client, shared.AssuranceAAL1)
	return LoginDecision{Result: result}, err
}

// DecideVerifiedSignup evaluates single-tenant bootstrap, orthogonal admission switches,
// team invitations, waitlist approvals, and signup invitation codes for a brand-new verified email.
// Read-only: never consumes a signup invitation use here (atomic consumption occurs in ProvisionVerifiedUser).
func (s *Service) DecideVerifiedSignup(
	ctx context.Context,
	tx db.GlobalTx,
	email, token, signupInviteCode, displayName, locale string,
) (LoginDecision, error) {
	token = strings.TrimSpace(token)
	signupInviteCode = strings.TrimSpace(signupInviteCode)
	now := s.clock.Now()

	bootstrapDecision, singleTenantDefaultTeam, handled, err := s.resolveSingleTenantSignupContext(ctx, tx, email, token, signupInviteCode, locale)
	if err != nil || handled {
		return bootstrapDecision, err
	}

	policy, err := s.effectiveAdmissionPolicyInTx(ctx, tx)
	if err != nil {
		return LoginDecision{}, err
	}
	invite, err := s.teamSvc.DiscoverInvitation(ctx, tx, token, email, now)
	if err != nil {
		return LoginDecision{}, err
	}

	// 1. Open signup: allow directly and NEVER burn a signup invitation use.
	if policy.OpenSignup {
		return decideOpenSignup(email, locale, token, invite, singleTenantDefaultTeam)
	}

	// 2. Team invitation signup (when allowed by allow_team_invite_signup).
	if !invite.ID.IsZero() && policy.AllowTeamInviteSignup {
		return LoginDecision{Email: email, Locale: locale, Invite: invite}, nil
	}

	// 3–4. Signup admission grant (approved waitlist or signup invitation code) or restricted fallback.
	return s.decideRestrictedSignup(ctx, tx, policy, email, token, signupInviteCode, displayName, locale, invite, singleTenantDefaultTeam, now)
}

func (s *Service) resolveSingleTenantSignupContext(
	ctx context.Context,
	tx db.GlobalTx,
	email, token, signupInviteCode, locale string,
) (LoginDecision, public.TeamID, bool, error) {
	if !s.settings.IsSingleTenant() {
		return LoginDecision{}, public.TeamID{}, false, nil
	}
	state, initialized, err := s.getInstanceStateInTx(ctx, tx)
	if err != nil {
		return LoginDecision{}, public.TeamID{}, false, err
	}
	if initialized {
		return LoginDecision{}, state.DefaultTeamID, false, nil
	}
	if token != "" {
		return LoginDecision{}, public.TeamID{}, false, domain.InvitationUnavailable()
	}
	if signupInviteCode != "" {
		return LoginDecision{}, public.TeamID{}, false, domain.SignupInvitationInvalid()
	}
	return LoginDecision{
		Email:                 email,
		Locale:                locale,
		SingleTenantBootstrap: true,
	}, public.TeamID{}, true, nil
}

func decideOpenSignup(
	email, locale, token string,
	invite public.TeamInvitation,
	singleTenantDefaultTeam public.TeamID,
) (LoginDecision, error) {
	if token != "" && invite.ID.IsZero() {
		return LoginDecision{}, domain.InvitationUnavailable()
	}
	out := LoginDecision{Email: email, Locale: locale, Invite: invite}
	if invite.ID.IsZero() && !singleTenantDefaultTeam.IsZero() {
		out.SingleTenantJoinTeamID = singleTenantDefaultTeam
	}
	return out, nil
}

func (s *Service) decideRestrictedSignup(
	ctx context.Context,
	tx db.GlobalTx,
	policy public.AdmissionPolicy,
	email, token, signupInviteCode, displayName, locale string,
	invite public.TeamInvitation,
	singleTenantDefaultTeam public.TeamID,
	now time.Time,
) (LoginDecision, error) {
	if s.signupAdmission != nil {
		dec, err := s.signupAdmission.DecideRestrictedSignupTx(ctx, tx, iamspi.RestrictedSignupInput{
			Policy:                      policy,
			EmailNormalized:             email,
			DisplayName:                 displayName,
			Locale:                      locale,
			SignupInviteCode:            signupInviteCode,
			TeamInvitationTokenProvided: token != "",
			TeamInvitationMatched:       !invite.ID.IsZero(),
			Now:                         now,
		})
		if err != nil {
			return LoginDecision{}, err
		}
		if !dec.Allowed {
			return LoginDecision{Result: public.LoginResult{Outcome: dec.Outcome}}, nil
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
		if invite.ID.IsZero() && !singleTenantDefaultTeam.IsZero() {
			out.SingleTenantJoinTeamID = singleTenantDefaultTeam
		}
		return out, nil
	}
	if signupInviteCode != "" {
		return LoginDecision{}, domain.SignupInvitationInvalid()
	}
	if !invite.ID.IsZero() && !policy.AllowTeamInviteSignup {
		return LoginDecision{}, domain.TeamInviteSignupDisabled()
	}
	if policy.WaitlistEnabled {
		return LoginDecision{Result: public.LoginResult{Outcome: public.AuthOutcomeWaitlistRequired}}, nil
	}
	return LoginDecision{Result: public.LoginResult{Outcome: public.AuthOutcomeInviteRequired}}, nil
}

func (s *Service) otpSignup(in public.VerifyEmailOTPInput) VerifiedSignup {
	return VerifiedSignup{
		Client:              public.LoginClient{ClientIP: in.ClientIP, UserAgent: in.UserAgent},
		TeamInvitationToken: strings.TrimSpace(in.TeamInvitationToken),
		SignupInviteCode:    strings.TrimSpace(in.SignupInviteCode),
		UserDisplayName:     in.UserDisplayName,
		TeamDisplayName:     in.TeamDisplayName,
		AuthMethod:          primaryMethodEmailOTP,
		Validate: func(ctx context.Context, tx db.Tx, email string) error {
			return s.revalidateChallenge(ctx, tx, in, email)
		},
		Bind: func(ctx context.Context, tx db.Tx, _ public.User) error {
			return s.consumeChallenge(ctx, tx, in.ChallengeID)
		},
	}
}

// ProvisionVerifiedUser atomically provisions a new user, initial team (or single-tenant/invite membership), and browser session.
// Passes active tx directly into SPI CreateTeam middlewares in multi-tenant mode.
func (s *Service) ProvisionVerifiedUser(ctx context.Context, in VerifiedSignup, decision LoginDecision) (public.LoginResult, error) {
	if s.events == nil {
		return public.LoginResult{}, shared.NotConfigured("event publisher")
	}
	if decision.SingleTenantBootstrap {
		return s.provisionSingleTenantBootstrap(ctx, in, decision)
	}
	if s.tx == nil {
		return public.LoginResult{}, shared.NotConfigured("team database transactor")
	}
	userID := public.NewUserID()
	teamID := decision.Invite.TeamID
	if teamID.IsZero() && !decision.SingleTenantJoinTeamID.IsZero() {
		teamID = decision.SingleTenantJoinTeamID
	}
	if teamID.IsZero() {
		teamID = public.NewTeamID()
	}
	var out public.LoginResult
	provision := func(txCtx context.Context, tx db.Tx) error {
		var err error
		out, err = s.provisionInTeam(txCtx, tx, in, decision, userID, teamID)
		return err
	}
	var err error
	switch {
	case !decision.Invite.ID.IsZero():
		err = s.tx.WithinTeamTx(ctx, teamID.UUID(), nil, provision)
	case !decision.SingleTenantJoinTeamID.IsZero():
		err = s.tx.WithinTeamTx(ctx, teamID.UUID(), nil, provision)
	default:
		err = s.provisionNewTeamUserWithSlugRetry(ctx, userID, teamID, provision)
	}
	if err != nil {
		return public.LoginResult{}, err
	}
	return out, nil
}

func (s *Service) provisionSingleTenantBootstrap(ctx context.Context, in VerifiedSignup, decision LoginDecision) (public.LoginResult, error) {
	if s.instanceState == nil {
		return public.LoginResult{}, shared.NotConfigured("instance state repository")
	}
	userID := public.NewUserID()
	teamID := public.NewTeamID()
	var (
		out              public.LoginResult
		racedInitialized public.TeamID
	)
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, gtx db.GlobalTx) error {
		out = public.LoginResult{}
		racedInitialized = public.TeamID{}
		var txErr error
		out, racedInitialized, txErr = s.executeSingleTenantBootstrapTx(txCtx, gtx, in, decision, userID, teamID)
		return txErr
	})
	if err != nil {
		if !racedInitialized.IsZero() {
			s.recordInstanceInitialized(racedInitialized)
		}
		return public.LoginResult{}, err
	}
	s.recordInstanceInitialized(teamID)
	authMethod := in.AuthMethod
	if authMethod == "" {
		authMethod = "verified_signup"
	}
	s.logger.InfoContext(ctx, "iam single-tenant instance bootstrapped",
		slog.String("default_team_id", teamID.String()),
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
	teamID public.TeamID,
) (public.LoginResult, public.TeamID, error) {
	if lockErr := s.instanceState.LockInstanceBootstrap(txCtx, gtx); lockErr != nil {
		return public.LoginResult{}, public.TeamID{}, lockErr
	}
	existing, initialized, stateErr := s.instanceState.GetInstanceState(txCtx, gtx)
	if stateErr != nil {
		return public.LoginResult{}, public.TeamID{}, stateErr
	}
	if initialized {
		return public.LoginResult{}, existing.DefaultTeamID, ErrAdmissionChanged
	}
	var out public.LoginResult
	if scopeErr := db.WithTeamScope(txCtx, gtx, teamID.UUID(), func(teamCtx context.Context, tx db.Tx) error {
		var provErr error
		out, provErr = s.provisionInTeam(teamCtx, tx, in, decision, userID, teamID)
		return provErr
	}); scopeErr != nil {
		return public.LoginResult{}, public.TeamID{}, scopeErr
	}
	now := s.clock.Now()
	if _, insErr := s.instanceState.InsertInstanceState(txCtx, gtx, teamID, now); insErr != nil {
		return public.LoginResult{}, public.TeamID{}, insErr
	}
	err := s.security.RecordEvent(txCtx, gtx, ports.AuthSecurityEvent{
		ID:               uuid.NewV7(),
		OccurredAt:       now,
		ActorType:        shared.SecurityActorCustomer,
		ActorID:          new(userID.UUID()),
		Action:           shared.AuditInstanceBootstrap,
		TargetType:       shared.AuditTargetTeam,
		TargetID:         teamID.String(),
		Outcome:          shared.SecurityOutcomeSuccess,
		IPMasked:         domain.MaskIP(in.Client.ClientIP),
		UserAgentSummary: domain.SummarizeUserAgent(in.Client.UserAgent),
	})
	return out, public.TeamID{}, err
}

func (s *Service) provisionNewTeamUserWithSlugRetry(
	ctx context.Context,
	userID public.UserID,
	teamID public.TeamID,
	provision func(context.Context, db.Tx) error,
) error {
	var err error
	for range maxGeneratedSlugAttempts {
		err = s.provisionNewTeamUser(ctx, userID, teamID, provision)
		if !shared.HasCode(err, public.CodeTeamSlugTaken) {
			return err
		}
	}
	return err
}

func (s *Service) provisionNewTeamUser(
	ctx context.Context,
	userID public.UserID,
	teamID public.TeamID,
	provision func(context.Context, db.Tx) error,
) error {
	return s.tx.WithinTeamTx(ctx, teamID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		var ownedTeamIDs []public.TeamID
		if s.teams != nil && s.teamMembers != nil {
			if lockErr := s.teams.LockTeamOwner(txCtx, tx, userID); lockErr != nil {
				return lockErr
			}
			if listErr := db.WithActorScope(txCtx, tx, userID.UUID(), func(aCtx context.Context) error {
				var err error
				ownedTeamIDs, err = s.teamMembers.ListOwnedActiveTeamIDsInTx(aCtx, tx, userID, s.policy.OwnerRoles())
				return err
			}); listErr != nil {
				return listErr
			}
		}
		return s.middlewares.RunCreateTeam(txCtx, tx, userID, ownedTeamIDs, func(mwCtx context.Context) error {
			if ctxErr := mwCtx.Err(); ctxErr != nil {
				return ctxErr
			}
			return provision(txCtx, tx)
		})
	})
}

func (s *Service) provisionInTeam(ctx context.Context, tx db.Tx, in VerifiedSignup, decision LoginDecision, userID public.UserID, teamID public.TeamID) (public.LoginResult, error) {
	teamRec, invite, prepared, err := s.prepareSignupInTeam(ctx, tx, in, decision, teamID)
	if err != nil {
		return public.LoginResult{}, err
	}
	now := s.clock.Now()
	name := strings.TrimSpace(in.UserDisplayName)
	if name == "" {
		name = strings.TrimSpace(prepared.FallbackDisplayName)
	}
	userLocale := s.resolveSignupLocale(decision.Locale, prepared.FallbackLocale)
	userAgg, userCreatedEvt, err := domain.NewUser(userID, decision.Email, name, userLocale, now)
	if err != nil {
		return public.LoginResult{}, err
	}
	user, err := s.users.InsertUser(ctx, tx, userAgg.Record)
	if err != nil {
		return public.LoginResult{}, err
	}
	if bindErr := in.Bind(ctx, tx, user); bindErr != nil {
		return public.LoginResult{}, bindErr
	}
	if legalErr := s.recordLegalAcceptancesTx(ctx, tx, user.ID, in.AcceptedLegalDocuments, in.Client, in.AuthMethod, now); legalErr != nil {
		return public.LoginResult{}, legalErr
	}
	membership, err := s.joinInitialTeam(ctx, tx, user, teamID, teamRec, invite, decision, in.TeamDisplayName, now)
	if err != nil {
		return public.LoginResult{}, err
	}
	if s.signupAdmission != nil {
		if convErr := s.signupAdmission.FinalizeSignupInTeamTx(ctx, tx, decision.Email, now); convErr != nil {
			return public.LoginResult{}, convErr
		}
	}
	if pubErr := s.events.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventUserCreatedV1,
		Scope: events.ScopeGlobal, TeamID: uuid.Nil(), Subject: user.ID.String(), Time: now,
		Data: userCreatedEvt,
	}); pubErr != nil {
		return public.LoginResult{}, pubErr
	}
	result, err := s.sessions.IssueBrowserSession(ctx, tx, user, &membership, in.Client, signupSessionAssurance(in.AuthMethod))
	result.Teams = []public.Membership{membership}
	return result, err
}

func signupSessionAssurance(authMethod string) shared.SessionAssurance {
	if authMethod == primaryMethodOAuth {
		return shared.AssuranceAAL1WithStepUp
	}
	return shared.AssuranceAAL1
}

func (s *Service) prepareSignupInTeam(
	ctx context.Context,
	tx db.Tx,
	in VerifiedSignup,
	decision LoginDecision,
	teamID public.TeamID,
) (public.Team, public.TeamInvitation, iamspi.TeamSignupPrepared, error) {
	if err := in.Validate(ctx, tx, decision.Email); err != nil {
		return public.Team{}, public.TeamInvitation{}, iamspi.TeamSignupPrepared{}, err
	}
	if s.users != nil {
		if err := s.users.LockAdmissionEmail(ctx, tx, decision.Email); err != nil {
			return public.Team{}, public.TeamInvitation{}, iamspi.TeamSignupPrepared{}, err
		}
	}
	known, _, err := s.sessions.FindUser(ctx, tx, decision.Email)
	if err != nil {
		return public.Team{}, public.TeamInvitation{}, iamspi.TeamSignupPrepared{}, err
	}
	if known {
		return public.Team{}, public.TeamInvitation{}, iamspi.TeamSignupPrepared{}, ErrConcurrentSignup
	}
	var teamRec public.Team
	var invite public.TeamInvitation
	if !decision.Invite.ID.IsZero() {
		teamRec, invite, err = s.teamSvc.LockInvitation(ctx, tx, teamID, in.TeamInvitationToken, decision.Email)
		if err != nil {
			return public.Team{}, public.TeamInvitation{}, iamspi.TeamSignupPrepared{}, err
		}
	}
	prepared, err := s.prepareAdmissionGrantInTeam(ctx, tx, in, decision, invite)
	if err != nil {
		return public.Team{}, public.TeamInvitation{}, iamspi.TeamSignupPrepared{}, err
	}
	return teamRec, invite, prepared, nil
}

func (s *Service) prepareAdmissionGrantInTeam(
	ctx context.Context,
	tx db.Tx,
	in VerifiedSignup,
	decision LoginDecision,
	invite public.TeamInvitation,
) (iamspi.TeamSignupPrepared, error) {
	grantRequired := false
	if !decision.SingleTenantBootstrap {
		policy, err := s.effectiveAdmissionPolicyInTx(ctx, tx)
		if err != nil {
			return iamspi.TeamSignupPrepared{}, err
		}
		if !policy.OpenSignup && (invite.ID.IsZero() || !policy.AllowTeamInviteSignup) {
			grantRequired = true
		}
	}
	if s.signupAdmission == nil {
		if grantRequired {
			return iamspi.TeamSignupPrepared{}, ErrAdmissionChanged
		}
		return iamspi.TeamSignupPrepared{}, nil
	}
	prepared, err := s.signupAdmission.PrepareSignupInTeamTx(ctx, tx, iamspi.TeamSignupPrepareInput{
		EmailNormalized:  decision.Email,
		GrantRequired:    grantRequired,
		GrantID:          decision.AdmissionGrantID,
		SignupInviteCode: in.SignupInviteCode,
		Now:              s.clock.Now(),
	})
	if errors.Is(err, iamspi.ErrSignupAdmissionChanged) {
		return iamspi.TeamSignupPrepared{}, ErrAdmissionChanged
	}
	return prepared, err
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

func (s *Service) joinInitialTeam(
	ctx context.Context,
	tx db.Tx,
	user public.User,
	teamID public.TeamID,
	teamRec public.Team,
	invite public.TeamInvitation,
	decision LoginDecision,
	name string,
	now time.Time,
) (public.Membership, error) {
	if !invite.ID.IsZero() {
		member, err := s.teamSvc.AcceptInvitationTx(ctx, tx, teamRec, invite, user.ID, now)
		return public.Membership{Team: teamRec, Member: member}, err
	}
	if !decision.SingleTenantJoinTeamID.IsZero() {
		return s.teamSvc.AddMemberToExistingTeamTx(ctx, tx, decision.SingleTenantJoinTeamID, user.ID, public.RoleMember, now)
	}
	displayName := strings.TrimSpace(name)
	var slug string
	if decision.SingleTenantBootstrap {
		slug = s.settings.SingleTenantTeamSlugOrDefault()
		if displayName == "" {
			displayName = s.settings.SingleTenantTeamNameOrDefault()
		}
	} else {
		if displayName == "" {
			displayName = s.settings.PersonalTeamNameOrDefault()
		}
		var slugErr error
		slug, slugErr = domain.GenerateTeamSlug(displayName)
		if slugErr != nil {
			return public.Membership{}, slugErr
		}
	}
	teamAgg, createdEvt, err := domain.NewTeam(teamID, slug, displayName, user.ID, now)
	if err != nil {
		return public.Membership{}, err
	}
	return s.teamSvc.PersistNewTeam(ctx, tx, teamAgg, createdEvt)
}

func (s *Service) revalidateChallenge(ctx context.Context, tx db.Tx, in public.VerifyEmailOTPInput, email string) error {
	// Acquire the admission email lock before locking the challenge row to match
	// verifyLoginChallenge and prevent AB-BA deadlocks with concurrent email changes.
	if s.users != nil {
		if err := s.users.LockAdmissionEmail(ctx, tx, email); err != nil {
			return err
		}
	}
	row, err := s.otp.GetOTPChallengeForUpdate(ctx, tx, in.ChallengeID)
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
	ok, err := s.otp.AttemptOrConsumeOTPChallenge(ctx, tx, id, s.clock.Now(), true)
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
