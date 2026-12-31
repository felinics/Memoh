package identity

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"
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
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	primaryMethodPassword       = "PASSWORD"
	rateLimitPasswordRegister   = "password.register"
	rateLimitPasswordLogin      = "password.login"
	rateLimitPasswordChangeUser = "iam:password.change:user"
)

type passwordCandidate struct {
	known  bool
	user   public.User
	stored store.UserPassword
	hasPW  bool
}

// RegisterWithPassword creates a new customer account authenticated by a local Argon2id password.
// In single_tenant mode before initialization, atomically bootstraps the unique OWNER and default tenant.
// After initialization, enforces admission_mode (returning INVITE_REQUIRED / WAITLIST_REQUIRED without creating a user or session).
func (s *Service) RegisterWithPassword(ctx context.Context, in public.RegisterWithPasswordInput) (public.LoginResult, error) {
	res, err := s.registerWithPassword(ctx, in)
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodPassword, res.Outcome, err)
	return res, err
}

// LoginWithPassword authenticates an active customer with email + Argon2id password,
// running constant-time verification outside PostgreSQL locks and gating enrolled MFA factors.
func (s *Service) LoginWithPassword(ctx context.Context, in public.LoginWithPasswordInput) (public.LoginResult, error) {
	res, err := s.loginWithPassword(ctx, in)
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodPassword, res.Outcome, err)
	return res, err
}

// ChangePassword sets or rotates the authenticated customer's local password.
// Verifies current_password when the user already has a password and supplied it,
// otherwise requires a fresh session step-up proof. Optionally revokes all other sessions.
func (s *Service) ChangePassword(ctx context.Context, in public.ChangePasswordInput) error {
	if err := s.validateChangePasswordInput(ctx, in); err != nil {
		return err
	}
	stored, hasExisting, verifyCurrentPass, err := s.checkChangePasswordPreconditions(ctx, in)
	if err != nil {
		return err
	}
	if verifyCurrentPass && !domain.VerifyPassword(in.CurrentPassword, stored.PasswordHash) {
		s.logger.WarnContext(ctx, "iam password change rejected",
			slog.String("user_id", in.Actor.UserID.String()),
			slog.String("reason", "invalid_current_password"),
		)
		return domain.InvalidCredentials()
	}
	newHash, err := domain.HashPassword(in.NewPassword, s.settings.PasswordMinLength, s.settings.PasswordMaxLength)
	if err != nil {
		return err
	}
	return s.commitPasswordChange(ctx, in, stored.PasswordHash, newHash, hasExisting, verifyCurrentPass)
}

// ResetPasswordByEmail replaces a customer's local password and revokes all active browser sessions.
// Intended for operator CLI recovery workflows such as `memoh-oss reset-password`.
func (s *Service) ResetPasswordByEmail(ctx context.Context, email, newPassword string) error {
	if !s.settings.LocalPasswordEnabled {
		s.logger.WarnContext(ctx, "iam local password operation rejected because local password is disabled",
			slog.String("operation", "reset_password_by_email"),
		)
		return domain.AuthMethodDisabled("local password authentication is disabled")
	}
	normalizedEmail, err := domain.NormalizeIdentityEmail(email)
	if err != nil {
		return err
	}
	if valErr := domain.ValidatePassword(newPassword, s.settings.PasswordMinLength, s.settings.PasswordMaxLength); valErr != nil {
		return valErr
	}
	if s.store == nil {
		return shared.NotConfigured("password reset ports")
	}
	newHash, err := domain.HashPassword(newPassword, s.settings.PasswordMinLength, s.settings.PasswordMaxLength)
	if err != nil {
		return err
	}
	var (
		revoked     []store.RevokedSessionInfo
		postCommits []iamspi.PostCommitFunc
	)
	err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		revoked, postCommits = nil, nil
		var txErr error
		revoked, postCommits, txErr = s.resetPasswordByEmailTx(txCtx, tx, normalizedEmail, newHash)
		return txErr
	})
	if err != nil {
		return err
	}
	s.nativeRevoker.RunPostCommit(ctx, revoked, postCommits)
	return nil
}

func (s *Service) registerWithPassword(ctx context.Context, in public.RegisterWithPasswordInput) (public.LoginResult, error) {
	email, acceptedDocs, err := s.validateRegisterPasswordInput(ctx, in)
	if err != nil {
		return public.LoginResult{}, err
	}
	// Hash outside any database transaction to avoid holding PostgreSQL locks during Argon2id KDF.
	passwordHash, err := domain.HashPassword(in.Password, s.settings.PasswordMinLength, s.settings.PasswordMaxLength)
	if err != nil {
		return public.LoginResult{}, err
	}
	locale := s.locale.ResolveForAnonymousRequest(ctx, in.Locale, "")
	signup := s.buildPasswordSignup(in, passwordHash, acceptedDocs)

	for range 2 {
		decision, decErr := s.evaluatePasswordRegistration(ctx, email, signup.TenantInvitationToken, signup.SignupInviteCode, in.DisplayName, locale)
		if decErr != nil {
			return public.LoginResult{}, decErr
		}
		if decision.Email == "" {
			s.logger.InfoContext(ctx, "iam password registration blocked by admission policy",
				slog.String("outcome", string(decision.Result.Outcome)),
				slog.String("ip_masked", authctx.MaskIP(in.Client.ClientIP)),
			)
			return decision.Result, nil
		}
		result, provErr := s.ProvisionVerifiedUser(ctx, signup, decision)
		if errors.Is(provErr, ErrConcurrentSignup) {
			return public.LoginResult{}, apperr.New(apperr.KindConflict, public.CodeEmailTaken, "an account with this email already exists")
		}
		if errors.Is(provErr, ErrAdmissionChanged) {
			continue
		}
		if provErr == nil {
			s.logger.InfoContext(ctx, "iam password registration succeeded",
				slog.String("user_id", result.User.ID.String()),
				slog.Bool("single_tenant_bootstrap", decision.SingleTenantBootstrap),
			)
		}
		return result, provErr
	}
	return public.LoginResult{}, apperr.New(apperr.KindDependency, public.CodeAdmissionDenied, "admission changed; retry registration")
}

func (s *Service) validateRegisterPasswordInput(ctx context.Context, in public.RegisterWithPasswordInput) (string, []public.LegalDocument, error) {
	if !s.settings.LocalPasswordEnabled {
		s.logger.WarnContext(ctx, "iam local password operation rejected because local password is disabled",
			slog.String("operation", "register_with_password"),
		)
		return "", nil, domain.AuthMethodDisabled("local password authentication is disabled")
	}
	email, err := domain.NormalizeIdentityEmail(in.Email)
	if err != nil {
		return "", nil, err
	}
	if valErr := domain.ValidatePassword(in.Password, s.settings.PasswordMinLength, s.settings.PasswordMaxLength); valErr != nil {
		return "", nil, valErr
	}
	acceptedDocs, err := domain.ValidateAcceptedLegalDocuments(s.settings.RequiredLegalDocs(), in.AcceptedAgreements)
	if err != nil {
		return "", nil, err
	}
	if limitErr := s.rates.LimitPublicRequest(ctx, rateLimitPasswordRegister, in.Client.ClientIP, email); limitErr != nil {
		return "", nil, limitErr
	}
	if s.store == nil || s.events == nil || s.tenantSvc == nil {
		return "", nil, shared.NotConfigured("password registration ports")
	}
	return email, acceptedDocs, nil
}

func (s *Service) buildPasswordSignup(
	in public.RegisterWithPasswordInput,
	passwordHash string,
	acceptedDocs []public.LegalDocument,
) VerifiedSignup {
	return VerifiedSignup{
		Client:                 in.Client,
		TenantInvitationToken:  strings.TrimSpace(in.TenantInvitationToken),
		SignupInviteCode:       strings.TrimSpace(in.SignupInviteCode),
		UserDisplayName:        in.DisplayName,
		TenantDisplayName:      in.TenantDisplayName,
		AuthMethod:             primaryMethodPassword,
		AcceptedLegalDocuments: acceptedDocs,
		Validate:               func(context.Context, db.Tx, string) error { return nil },
		Bind: func(txCtx context.Context, tx db.Tx, user public.User) error {
			now := s.clock.Now()
			if upErr := s.store.UpsertUserPassword(txCtx, tx, user.ID, passwordHash, now); upErr != nil {
				return upErr
			}
			return s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
				ID:               uuid.NewV7(),
				OccurredAt:       now,
				ActorType:        shared.SecurityActorCustomer,
				ActorID:          new(user.ID.UUID()),
				Action:           shared.AuditPasswordRegister,
				TargetType:       shared.AuditTargetUser,
				TargetID:         user.ID.String(),
				Outcome:          shared.SecurityOutcomeSuccess,
				IPMasked:         authctx.MaskIP(in.Client.ClientIP),
				UserAgentSummary: authctx.SummarizeUserAgent(in.Client.UserAgent),
			})
		},
	}
}

func (s *Service) evaluatePasswordRegistration(
	ctx context.Context,
	email, inviteToken, signupInviteCode, displayName, locale string,
) (LoginDecision, error) {
	var decision LoginDecision
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		decision = LoginDecision{}
		if s.store != nil {
			if lockErr := s.store.LockAdmissionEmail(txCtx, tx, email); lockErr != nil {
				return lockErr
			}
		}
		known, _, findErr := s.sessions.FindUser(txCtx, tx, email)
		if findErr != nil {
			return findErr
		}
		if known {
			var knownErr error
			decision, knownErr = s.decideKnownPasswordRegistration(txCtx, tx, email, inviteToken, signupInviteCode)
			return knownErr
		}
		var decErr error
		decision, decErr = s.decideUnverifiedSignup(txCtx, tx, email, inviteToken, signupInviteCode, displayName, locale)
		return decErr
	})
	return decision, err
}

// decideKnownPasswordRegistration prevents waitlist table pollution for already-registered emails
// while keeping responses indistinguishable from unknown emails unless the caller holds a valid
// admission grant (or open_signup is enabled without a bogus invite token).
func (s *Service) decideKnownPasswordRegistration(
	ctx context.Context,
	tx db.GlobalTx,
	email, inviteToken, signupInviteCode string,
) (LoginDecision, error) {
	now := s.clock.Now()
	policy, policyErr := s.effectiveAdmissionPolicyInTx(ctx, tx)
	if policyErr != nil {
		return LoginDecision{}, policyErr
	}
	invite, err := s.tenantSvc.DiscoverInvitation(ctx, tx, inviteToken, email, now)
	if err != nil {
		return LoginDecision{}, err
	}
	if policy.OpenSignup {
		if strings.TrimSpace(inviteToken) != "" && invite.ID.IsZero() {
			return LoginDecision{}, domain.InvitationUnavailable()
		}
		return LoginDecision{}, apperr.New(apperr.KindConflict, public.CodeEmailTaken, "an account with this email already exists")
	}
	if !invite.ID.IsZero() {
		return LoginDecision{}, apperr.New(apperr.KindConflict, public.CodeEmailTaken, "an account with this email already exists")
	}
	if code := strings.TrimSpace(signupInviteCode); code != "" {
		if s.signupAdmission == nil {
			return LoginDecision{}, domain.SignupInvitationInvalid()
		}
		grant, sinvErr := s.signupAdmission.CheckSignupGrantTx(ctx, tx, iamspi.SignupGrantCheckInput{
			EmailNormalized:  email,
			SignupInviteCode: code,
			Now:              now,
		})
		if sinvErr != nil {
			return LoginDecision{}, sinvErr
		}
		if !grant.InviteCodeValid {
			return LoginDecision{}, domain.SignupInvitationInvalid()
		}
		if strings.TrimSpace(inviteToken) != "" {
			return LoginDecision{}, domain.InvitationUnavailable()
		}
		return LoginDecision{}, apperr.New(apperr.KindConflict, public.CodeEmailTaken, "an account with this email already exists")
	}
	if policy.WaitlistEnabled {
		return LoginDecision{Result: public.LoginResult{Outcome: public.AuthOutcomeWaitlistRequired}}, nil
	}
	return LoginDecision{Result: public.LoginResult{Outcome: public.AuthOutcomeInviteRequired}}, nil
}

func (s *Service) loginWithPassword(ctx context.Context, in public.LoginWithPasswordInput) (public.LoginResult, error) {
	if !s.settings.LocalPasswordEnabled {
		s.logger.WarnContext(ctx, "iam local password operation rejected because local password is disabled",
			slog.String("operation", "login_with_password"),
		)
		return public.LoginResult{}, domain.AuthMethodDisabled("local password authentication is disabled")
	}
	email, emailErr := domain.NormalizeIdentityEmail(in.Email)
	rateEmail := ""
	if emailErr == nil {
		rateEmail = email
	}
	if limitErr := s.rates.LimitPublicRequest(ctx, rateLimitPasswordLogin, in.Client.ClientIP, rateEmail); limitErr != nil {
		return public.LoginResult{}, limitErr
	}
	if s.store == nil {
		return public.LoginResult{}, shared.NotConfigured("password login ports")
	}
	// Reject malformed/oversized passwords symmetrically BEFORE querying user/password records so
	// VerifyPassword's early length/UTF-8 short-circuit can never create an email-enumeration timing oracle.
	if emailErr != nil || !isPlausibleLoginPassword(in.Password) {
		domain.VerifyDummyPassword(in.Password)
		return public.LoginResult{}, domain.InvalidCredentials()
	}

	cand, err := s.loadPasswordCandidate(ctx, email)
	if err != nil {
		return public.LoginResult{}, err
	}
	if !cand.known || !cand.hasPW || cand.user.Status != public.UserActive {
		domain.VerifyDummyPassword(in.Password)
		s.logger.WarnContext(ctx, "iam password login rejected",
			slog.String("reason", "invalid_credentials"),
			slog.String("ip_masked", authctx.MaskIP(in.Client.ClientIP)),
		)
		return public.LoginResult{}, domain.InvalidCredentials()
	}
	if !domain.VerifyPassword(in.Password, cand.stored.PasswordHash) {
		s.recordFailedPasswordLogin(ctx, cand.user.ID, in.Client)
		s.logger.WarnContext(ctx, "iam password login rejected",
			slog.String("user_id", cand.user.ID.String()),
			slog.String("reason", "invalid_credentials"),
			slog.String("ip_masked", authctx.MaskIP(in.Client.ClientIP)),
		)
		return public.LoginResult{}, domain.InvalidCredentials()
	}
	return s.completePasswordLogin(ctx, cand.user.ID, cand.stored.PasswordHash, in.Client)
}

func isPlausibleLoginPassword(raw string) bool {
	return raw != "" && utf8.ValidString(raw) && len(raw) <= domain.MaxPasswordMaxLength*utf8.UTFMax
}

func (s *Service) loadPasswordCandidate(ctx context.Context, email string) (passwordCandidate, error) {
	var cand passwordCandidate
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var findErr error
		cand.known, cand.user, findErr = s.sessions.FindUser(txCtx, tx, email)
		if findErr != nil || !cand.known {
			return findErr
		}
		var pwErr error
		cand.stored, cand.hasPW, pwErr = s.store.GetUserPasswordHash(txCtx, tx, cand.user.ID)
		return pwErr
	})
	return cand, err
}

func (s *Service) completePasswordLogin(ctx context.Context, userID public.UserID, expectedHash string, client public.LoginClient) (public.LoginResult, error) {
	var (
		out  public.LoginResult
		gate factor.MFAGate
	)
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var txErr error
		out, gate, txErr = s.completePasswordLoginTx(txCtx, tx, userID, expectedHash, client)
		return txErr
	})
	if err != nil {
		return public.LoginResult{}, err
	}
	if gate.RequiredForLogin() {
		out, err = s.factorSvc.IssueMFAChallenge(ctx, gate, primaryMethodPassword, client, nil)
		if err != nil {
			return public.LoginResult{}, err
		}
	}
	s.logger.InfoContext(ctx, "iam password login succeeded",
		slog.String("user_id", userID.String()),
		slog.String("outcome", string(out.Outcome)),
	)
	return out, nil
}

func (s *Service) completePasswordLoginTx(
	txCtx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	expectedHash string,
	client public.LoginClient,
) (public.LoginResult, factor.MFAGate, error) {
	locked, lockErr := s.sessions.LockActiveCustomer(txCtx, tx, userID)
	if lockErr != nil {
		if shared.HasCode(lockErr, public.CodeUserInactive) {
			return public.LoginResult{}, factor.MFAGate{}, domain.InvalidCredentials()
		}
		return public.LoginResult{}, factor.MFAGate{}, lockErr
	}
	current, exists, pwErr := s.store.GetUserPasswordHash(txCtx, tx, locked.ID)
	if pwErr != nil {
		return public.LoginResult{}, factor.MFAGate{}, pwErr
	}
	if !exists || current.PasswordHash != expectedHash {
		return public.LoginResult{}, factor.MFAGate{}, domain.InvalidCredentials()
	}
	if auditErr := s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
		ID:               uuid.NewV7(),
		OccurredAt:       s.clock.Now(),
		ActorType:        shared.SecurityActorCustomer,
		ActorID:          new(locked.ID.UUID()),
		Action:           shared.AuditPasswordLogin,
		TargetType:       shared.AuditTargetUser,
		TargetID:         locked.ID.String(),
		Outcome:          shared.SecurityOutcomeSuccess,
		IPMasked:         authctx.MaskIP(client.ClientIP),
		UserAgentSummary: authctx.SummarizeUserAgent(client.UserAgent),
	}); auditErr != nil {
		return public.LoginResult{}, factor.MFAGate{}, auditErr
	}
	if s.factorSvc != nil {
		gate, mfaErr := s.factorSvc.CheckPrimaryLoginMFA(txCtx, tx, locked)
		if mfaErr != nil {
			return public.LoginResult{}, factor.MFAGate{}, mfaErr
		}
		if gate.RequiredForLogin() {
			return public.LoginResult{}, gate, nil
		}
	}
	res, loginErr := s.sessions.CompleteSessionLogin(txCtx, tx, locked, client, shared.SessionIssueOptions{Assurance: shared.AssuranceAAL1})
	return res, factor.MFAGate{}, loginErr
}

func (s *Service) recordFailedPasswordLogin(ctx context.Context, userID public.UserID, client public.LoginClient) {
	if s.security == nil || !s.sessions.HasGlobalTx() {
		return
	}
	now := s.clock.Now()
	if err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		return s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
			ID:               uuid.NewV7(),
			OccurredAt:       now,
			ActorType:        shared.SecurityActorCustomer,
			ActorID:          new(userID.UUID()),
			Action:           shared.AuditPasswordLogin,
			TargetType:       shared.AuditTargetUser,
			TargetID:         userID.String(),
			Outcome:          shared.SecurityOutcomeFailure,
			IPMasked:         authctx.MaskIP(client.ClientIP),
			UserAgentSummary: authctx.SummarizeUserAgent(client.UserAgent),
		})
	}); err != nil {
		s.logger.WarnContext(ctx, "iam failed password login audit write failed",
			slog.String("user_id", userID.String()),
			slog.Any("error", err),
		)
	}
}

func (s *Service) validateChangePasswordInput(ctx context.Context, in public.ChangePasswordInput) error {
	if !s.settings.LocalPasswordEnabled {
		s.logger.WarnContext(ctx, "iam local password operation rejected because local password is disabled",
			slog.String("operation", "change_password"),
			slog.String("user_id", in.Actor.UserID.String()),
		)
		return domain.AuthMethodDisabled("local password authentication is disabled")
	}
	if in.Actor.UserID.IsZero() || in.Actor.SessionID == uuid.Nil() {
		v := apperr.NewValidator(public.CodeInvalidInput, "authenticated session is required")
		if in.Actor.UserID.IsZero() {
			v.Add("user_id", apperr.ViolationRequired, "user_id is required")
		}
		if in.Actor.SessionID == uuid.Nil() {
			v.Add("session_id", apperr.ViolationRequired, "session_id is required")
		}
		return v.Err()
	}
	if valErr := domain.ValidatePasswordForField("new_password", in.NewPassword, s.settings.PasswordMinLength, s.settings.PasswordMaxLength); valErr != nil {
		return valErr
	}
	if s.store == nil {
		return shared.NotConfigured("password change ports")
	}
	return s.rates.AllowBucket(ctx, rateLimitPasswordChangeUser, in.Actor.UserID.String(), s.rates.AuthActionLimit())
}

func (s *Service) checkChangePasswordPreconditions(ctx context.Context, in public.ChangePasswordInput) (store.UserPassword, bool, bool, error) {
	var (
		stored            store.UserPassword
		hasExisting       bool
		verifyCurrentPass bool
	)
	err := s.sessions.AuthenticatedFactorTx(ctx, in.Actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		var pwErr error
		stored, hasExisting, pwErr = s.store.GetUserPasswordHash(txCtx, tx, user.ID)
		if pwErr != nil {
			return pwErr
		}
		hasStrong, facErr := s.sessions.HasStrongFactor(txCtx, tx, user.ID)
		if facErr != nil {
			return facErr
		}
		verifyCurrentPass = hasExisting && in.CurrentPassword != ""
		if hasStrong || !verifyCurrentPass {
			return domain.CheckStepUpForAssurance(session.AAL, session.StepUpVerifiedAt, hasStrong, s.settings.StepUpWindow, s.clock.Now())
		}
		return nil
	})
	return stored, hasExisting, verifyCurrentPass, err
}

func (s *Service) commitPasswordChange(
	ctx context.Context,
	in public.ChangePasswordInput,
	expectedHash, newHash string,
	hasExisting, verifyCurrentPass bool,
) error {
	var (
		revoked     []store.RevokedSessionInfo
		postCommits []iamspi.PostCommitFunc
	)
	err := s.sessions.AuthenticatedFactorTx(ctx, in.Actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		revoked, postCommits = nil, nil
		now := s.clock.Now()
		if err := s.reverifyChangePasswordAuthTx(txCtx, tx, user.ID, session, expectedHash, verifyCurrentPass, now); err != nil {
			return err
		}
		if upErr := s.store.UpsertUserPassword(txCtx, tx, user.ID, newHash, now); upErr != nil {
			return upErr
		}
		if in.RevokeOtherSessions {
			var revErr error
			revoked, postCommits, revErr = s.nativeRevoker.RevokeOtherSessionsTx(txCtx, tx, user.ID, session.ID, now)
			if revErr != nil {
				return revErr
			}
		}
		if s.store != nil {
			if bumpErr := s.store.BumpUserCredentialsRevokedAt(txCtx, tx, user.ID, now); bumpErr != nil {
				return bumpErr
			}
		}
		if auditErr := s.security.EmitSecurityAlert(txCtx, tx, user, domain.AuthSecurityEvent{
			OccurredAt: now,
			ActorType:  shared.SecurityActorCustomer,
			ActorID:    new(user.ID.UUID()),
			Action:     shared.AuditPasswordChange,
			TargetType: shared.AuditTargetUser,
			TargetID:   user.ID.String(),
			Outcome:    shared.SecurityOutcomeSuccess,
		}, public.SecurityAlertPasswordChanged, "", ""); auditErr != nil {
			return auditErr
		}
		s.logger.InfoContext(txCtx, "iam customer password updated",
			slog.String("user_id", user.ID.String()),
			slog.String("session_id", session.ID.String()),
			slog.Bool("had_existing_password", hasExisting),
			slog.Bool("revoked_other_sessions", in.RevokeOtherSessions),
		)
		return nil
	})
	if err != nil {
		return err
	}
	s.nativeRevoker.RunPostCommit(ctx, revoked, postCommits)
	return nil
}

func (s *Service) reverifyChangePasswordAuthTx(
	txCtx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	session public.Session,
	expectedHash string,
	verifyCurrentPass bool,
	now time.Time,
) error {
	hasStrong, err := s.sessions.HasStrongFactor(txCtx, tx, userID)
	if err != nil {
		return err
	}
	if hasStrong || !verifyCurrentPass {
		if stepErr := domain.CheckStepUpForAssurance(session.AAL, session.StepUpVerifiedAt, hasStrong, s.settings.StepUpWindow, now); stepErr != nil {
			return stepErr
		}
	}
	if !verifyCurrentPass {
		return nil
	}
	current, exists, err := s.store.GetUserPasswordHash(txCtx, tx, userID)
	if err != nil {
		return err
	}
	if !exists || current.PasswordHash != expectedHash {
		return domain.InvalidCredentials()
	}
	return nil
}

func (s *Service) resetPasswordByEmailTx(txCtx context.Context, tx db.GlobalTx, normalizedEmail, newHash string) ([]store.RevokedSessionInfo, []iamspi.PostCommitFunc, error) {
	known, user, findErr := s.sessions.FindUser(txCtx, tx, normalizedEmail)
	if findErr != nil {
		return nil, nil, findErr
	}
	if !known {
		return nil, nil, apperr.New(apperr.KindNotFound, public.CodeUserNotFound, "user not found")
	}
	locked, lockErr := s.sessions.ActiveUserForWrite(txCtx, tx, user.ID)
	if lockErr != nil {
		return nil, nil, lockErr
	}
	now := s.clock.Now()
	if upErr := s.store.UpsertUserPassword(txCtx, tx, locked.ID, newHash, now); upErr != nil {
		return nil, nil, upErr
	}
	revoked, postCommits, revErr := s.nativeRevoker.RevokeOtherSessionsTx(txCtx, tx, locked.ID, uuid.Nil(), now)
	if revErr != nil {
		return nil, nil, revErr
	}
	if bumpErr := s.store.BumpUserCredentialsRevokedAt(txCtx, tx, locked.ID, now); bumpErr != nil {
		return nil, nil, bumpErr
	}
	if auditErr := s.security.EmitSecurityAlert(txCtx, tx, locked, domain.AuthSecurityEvent{
		OccurredAt: now,
		ActorType:  shared.SecurityActorSystem,
		Action:     shared.AuditPasswordReset,
		TargetType: shared.AuditTargetUser,
		TargetID:   locked.ID.String(),
		Outcome:    shared.SecurityOutcomeSuccess,
	}, public.SecurityAlertPasswordReset, "", ""); auditErr != nil {
		return nil, nil, auditErr
	}
	s.logger.InfoContext(txCtx, "iam customer password reset by operator",
		slog.String("user_id", locked.ID.String()),
	)
	return revoked, postCommits, nil
}
