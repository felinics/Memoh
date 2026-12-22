package factor_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/pquerna/otp/totp"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestPasswordStepUpFallbackStrongFactorPrecedenceAndZeroSMTPTOPT(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })

	totpKey := strings.Repeat("t", 32)
	kr, err := crypto.NewKeyringFromSecret("v1", totpKey, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret failed: %v", err)
	}
	// Notice: OTPPepper is intentionally empty and Mailer is nil (zero-SMTP OSS deployment).
	settings := shared.CustomerSettings{
		LocalPasswordEnabled: true,
		PasswordMinLength:    12,
		PasswordMaxLength:    128,
		TOTPIssuer:           "Memoh",
		TOTPEncryptionKey:    config.NewSecret(totpKey),
		TOTPKeyring:          kr,
		StepUpWindow:         5 * time.Minute,
		FirstFactorWindow:    15 * time.Minute,
	}
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 30, PublicPerEmail: 5, AuthAction: 10, Invite: 30,
	})
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	user := public.User{
		ID: public.NewUserID(), Email: "alice@example.com", EmailNormalized: "alice@example.com",
		DisplayName: "Alice", Status: public.UserActive, Locale: "en-US", CreatedAt: now, UpdatedAt: now,
	}
	st.Users.Seed(user)

	const password = "correct horse battery staple"
	hash, err := domain.HashPassword(password, 12, 128)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	st.Passwords.Seed(ports.UserPassword{UserID: user.ID, PasswordHash: hash, UpdatedAt: now})

	// Session older than FirstFactorWindow (20m ago) with no step-up yet.
	sess := public.Session{
		ID:        uuid.NewV4(),
		UserID:    user.ID,
		CreatedAt: now.Add(-20 * time.Minute),
		ExpiresAt: now.Add(24 * time.Hour),
		AAL:       shared.AAL1,
	}
	st.Sessions.Seed(sess)
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	svc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		OTP: st.OTP, Ceremonies: st.Ceremonies,
		OAuth: st.OAuth, Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
	})

	ctx := t.Context()

	// 1. GetMFAStatus reports HasPassword=true and TOTPEnabled=false.
	status, err := svc.GetMFAStatus(ctx, actor)
	if err != nil || !status.HasPassword || status.TOTPEnabled {
		t.Fatalf("GetMFAStatus = (%+v, %v), want HasPassword=true TOTPEnabled=false", status, err)
	}

	// 2. BeginStepUp with no strong factor and Mailer==nil advertises ["password"] with no email challenge.
	opts, err := svc.BeginStepUp(ctx, actor, "", "198.51.100.1")
	if err != nil || !slices.Equal(opts.Methods, []string{shared.MethodPassword}) || opts.EmailChallenge != nil {
		t.Fatalf("BeginStepUp = (%+v, %v), want methods=[password] and nil EmailChallenge", opts, err)
	}
	_, err = svc.BeginStepUp(ctx, actor, shared.MethodEmailOTP, "198.51.100.1")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)
	_, err = svc.BeginStepUp(ctx, actor, "sms", "198.51.100.1")
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 3. Mutually exclusive proofs fail with CodeInvalidInput; wrong password fails with CodeInvalidCredentials.
	err = svc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password, TOTPCode: "123456"})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	err = svc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: "wrong password value"})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeInvalidCredentials)

	// 4. Correct password upgrades session step-up without requiring an outbound mailer.
	if verErr := svc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password}); verErr != nil {
		t.Fatalf("VerifyStepUp(password) failed: %v", verErr)
	}

	// 5. With empty OTPPepper, TOTP enrollment and recovery-code generation succeed via HKDF-derived pepper!
	enroll, err := svc.BeginTOTPEnrollment(ctx, actor)
	if err != nil || enroll.SecretBase32 == "" {
		t.Fatalf("BeginTOTPEnrollment without OTPPepper failed: (%+v, %v)", enroll, err)
	}
	totpCode, err := totp.GenerateCode(enroll.SecretBase32, now)
	if err != nil {
		t.Fatalf("totp.GenerateCode failed: %v", err)
	}
	recoveryCodes, err := svc.ConfirmTOTPEnrollment(ctx, actor, totpCode)
	if err != nil || len(recoveryCodes) == 0 {
		t.Fatalf("ConfirmTOTPEnrollment without OTPPepper failed: (codes=%d, err=%v)", len(recoveryCodes), err)
	}

	// 6. Strong-factor precedence: once TOTP is active, BeginStepUp advertises ["totp"] (not password)
	// even when preferred_method="email_otp" is requested, and VerifyStepUp rejects password proofs with CodeStepUpRequired.
	optsAfterTOTP, err := svc.BeginStepUp(ctx, actor, "", "198.51.100.1")
	if err != nil || !slices.Equal(optsAfterTOTP.Methods, []string{shared.MethodTOTP}) {
		t.Fatalf("BeginStepUp after TOTP = (%+v, %v), want [totp]", optsAfterTOTP, err)
	}
	optsNoDowngrade, err := svc.BeginStepUp(ctx, actor, shared.MethodEmailOTP, "198.51.100.1")
	if err != nil || !slices.Equal(optsNoDowngrade.Methods, []string{shared.MethodTOTP}) || optsNoDowngrade.EmailChallenge != nil {
		t.Fatalf("BeginStepUp(email_otp) after TOTP must not downgrade: (%+v, %v)", optsNoDowngrade, err)
	}
	err = svc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)

	// 7. Recovery code verification also works with empty OTPPepper (via CheckPrimaryLoginMFA + IssueMFAChallenge + VerifyMFAChallenge).
	var gate factor.MFAGate
	if txErr := sessions.WithinGlobal(ctx, func(txCtx context.Context, gtx db.GlobalTx) error {
		var gateErr error
		gate, gateErr = svc.CheckPrimaryLoginMFA(txCtx, gtx, user)
		return gateErr
	}); txErr != nil || !gate.Required() {
		t.Fatalf("CheckPrimaryLoginMFA = (%+v, %v), want Required=true", gate, txErr)
	}
	mfaLogin, err := svc.IssueMFAChallenge(ctx, gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
	if err != nil || mfaLogin.Outcome != public.AuthOutcomeMFARequired {
		t.Fatalf("IssueMFAChallenge = (%+v, %v), want MFA_REQUIRED", mfaLogin, err)
	}
	verified, err := svc.VerifyMFAChallenge(ctx, public.MFAProof{
		Ticket:       mfaLogin.MFATicket,
		RecoveryCode: recoveryCodes[0],
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	if err != nil || verified.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("VerifyMFAChallenge(recovery_code without OTPPepper) = (%+v, %v)", verified, err)
	}

	// 8. When LocalPasswordEnabled is false, VerifyStepUp with password returns CodeAuthMethodDisabled.
	disabledSettings := settings
	disabledSettings.LocalPasswordEnabled = false
	disabledSvc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: disabledSettings,
	})
	err = disabledSvc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
}

func TestVerifyStepUpRejectsEmptyProofAndStrongMFAInvalidatesOtherSessionAAL1StepUp(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })

	totpKey := strings.Repeat("s", 32)
	kr, err := crypto.NewKeyringFromSecret("v1", totpKey, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret failed: %v", err)
	}
	settings := shared.CustomerSettings{
		LocalPasswordEnabled: true,
		PasswordMinLength:    12,
		PasswordMaxLength:    128,
		TOTPIssuer:           "Memoh",
		TOTPEncryptionKey:    config.NewSecret(totpKey),
		TOTPKeyring:          kr,
		StepUpWindow:         5 * time.Minute,
		FirstFactorWindow:    15 * time.Minute,
	}
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 30, PublicPerEmail: 5, AuthAction: 10, Invite: 30,
	})
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	user := public.User{
		ID: public.NewUserID(), Email: "bob@example.com", EmailNormalized: "bob@example.com",
		DisplayName: "Bob", Status: public.UserActive, Locale: "en-US", CreatedAt: now, UpdatedAt: now,
	}
	st.Users.Seed(user)
	const password = "correct horse battery staple"
	hash, err := domain.HashPassword(password, 12, 128)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	st.Passwords.Seed(ports.UserPassword{UserID: user.ID, PasswordHash: hash, UpdatedAt: now})

	sessA := public.Session{
		ID: uuid.NewV4(), UserID: user.ID, CreatedAt: now.Add(-20 * time.Minute), ExpiresAt: now.Add(time.Hour), AAL: shared.AAL1,
	}
	sessB := public.Session{
		ID: uuid.NewV4(), UserID: user.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), AAL: shared.AAL1,
	}
	st.Sessions.Seed(sessA, sessB)
	actorA := public.SessionActor{UserID: user.ID, SessionID: sessA.ID}
	actorB := public.SessionActor{UserID: user.ID, SessionID: sessB.ID}

	svc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		OTP: st.OTP, Ceremonies: st.Ceremonies,
		OAuth: st.OAuth, Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
	})

	ctx := t.Context()

	// 1. Empty StepUpProof{} fails with CodeInvalidInput (NOT CodeEmailDeliveryUnavailable).
	err = svc.VerifyStepUp(ctx, actorA, public.StepUpProof{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 2. Session A completes AAL1 password step-up; Session B enrolls TOTP -> Session A's step_up_verified_at is cleared.
	if verErr := svc.VerifyStepUp(ctx, actorA, public.StepUpProof{Password: password}); verErr != nil {
		t.Fatalf("VerifyStepUp(password) on session A failed: %v", verErr)
	}
	enroll, err := svc.BeginTOTPEnrollment(ctx, actorB)
	if err != nil {
		t.Fatalf("BeginTOTPEnrollment on session B failed: %v", err)
	}
	code, err := totp.GenerateCode(enroll.SecretBase32, now)
	if err != nil {
		t.Fatalf("totp.GenerateCode failed: %v", err)
	}
	if _, confErr := svc.ConfirmTOTPEnrollment(ctx, actorB, code); confErr != nil {
		t.Fatalf("ConfirmTOTPEnrollment on session B failed: %v", confErr)
	}
	updatedA, err := st.Sessions.GetSessionByID(ctx, nil, user.ID, sessA.ID)
	if err != nil {
		t.Fatalf("GetSessionByID(A) failed: %v", err)
	}
	if updatedA.StepUpVerifiedAt != nil {
		t.Fatalf("expected Session A step_up_verified_at to be cleared on TOTP enrollment, got %v", *updatedA.StepUpVerifiedAt)
	}

	// 3. Even if Session A retains an AAL1 step_up_verified_at timestamp, strong-factor operations reject it.
	updatedA.AAL = shared.AAL1
	updatedA.StepUpVerifiedAt = &now
	st.Sessions.Seed(updatedA)

	err = svc.DisableTOTP(ctx, actorA)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)
	_, err = svc.RegenerateRecoveryCodes(ctx, actorA)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)
}

func TestBeginStepUpAdvertisesPasswordAndOnDemandEmailOTP(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	fakeMailer := &iamtest.FakeOutboundMailer{}
	fakeJobs := &jobstest.FakeEnqueuer{}
	mailer := shared.NewOutboundMailer(fakeMailer, fakeJobs, nil)

	settings := shared.CustomerSettings{
		LocalPasswordEnabled: true,
		PasswordMinLength:    12,
		PasswordMaxLength:    128,
		OTPPepper:            config.NewSecret("super-secret-pepper-for-tests-123456"),
		OTPTTL:               5 * time.Minute,
		OTPMaxAttempts:       5,
		StepUpWindow:         5 * time.Minute,
	}
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 30, PublicPerEmail: 5, AuthAction: 10, Invite: 30,
	})
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, mailer, rates, clock, settings)

	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "forgot-pw@example.com", "forgot-pw@example.com"
	})
	st.Users.Seed(user)
	hash, err := domain.HashPassword("correct horse battery staple", 12, 128)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	st.Passwords.Seed(ports.UserPassword{UserID: user.ID, PasswordHash: hash, UpdatedAt: now})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-20 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL1
	})
	st.Sessions.Seed(sess)
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	svc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		OTP: st.OTP, Ceremonies: st.Ceremonies, OAuth: st.OAuth,
		Sessions: sessions, Security: security, Mailer: mailer, Rates: rates, Clock: clock, Settings: settings,
	})
	ctx := t.Context()

	// Default BeginStepUp advertises both password and email_otp without sending an email yet.
	opts, err := svc.BeginStepUp(ctx, actor, "", "198.51.100.1")
	if err != nil || !slices.Equal(opts.Methods, []string{shared.MethodPassword, shared.MethodEmailOTP}) || opts.EmailChallenge != nil {
		t.Fatalf("BeginStepUp({}) = (%+v, %v), want [password email_otp] with nil EmailChallenge", opts, err)
	}
	if len(fakeMailer.AuthOTPs()) != 0 {
		t.Fatalf("expected zero emails sent on default BeginStepUp, got %d", len(fakeMailer.AuthOTPs()))
	}

	// Explicitly requesting preferred_method="email_otp" dispatches the session-bound email challenge.
	emailOpts, err := svc.BeginStepUp(ctx, actor, shared.MethodEmailOTP, "198.51.100.1")
	if err != nil || !slices.Equal(emailOpts.Methods, []string{shared.MethodEmailOTP}) || emailOpts.EmailChallenge == nil {
		t.Fatalf("BeginStepUp(email_otp) = (%+v, %v), want [email_otp] with challenge", emailOpts, err)
	}
	sent := fakeMailer.AuthOTPs()
	if len(sent) != 1 {
		t.Fatalf("expected 1 step-up email sent, got %d", len(sent))
	}
	if err = svc.VerifyStepUp(ctx, actor, public.StepUpProof{
		ChallengeID: emailOpts.EmailChallenge.ChallengeID,
		OTPCode:     sent[0].Code.Reveal(),
	}); err != nil {
		t.Fatalf("VerifyStepUp(email_otp) failed: %v", err)
	}
}

func TestVerifyStepUpFailuresCaptureLiveClientMetaNotStaleSession(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	fakeMailer := &iamtest.FakeOutboundMailer{}
	fakeJobs := &jobstest.FakeEnqueuer{}
	mailer := shared.NewOutboundMailer(fakeMailer, fakeJobs, nil)

	totpKey := strings.Repeat("s", 32)
	kr, err := crypto.NewKeyringFromSecret("v1", totpKey, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret failed: %v", err)
	}
	settings := shared.CustomerSettings{
		LocalPasswordEnabled: true,
		PasswordMinLength:    12,
		PasswordMaxLength:    128,
		OTPPepper:            config.NewSecret("stepup-meta-pepper-for-tests-123456"),
		OTPTTL:               5 * time.Minute,
		OTPMaxAttempts:       5,
		TOTPIssuer:           "Memoh",
		TOTPEncryptionKey:    config.NewSecret(totpKey),
		TOTPKeyring:          kr,
		StepUpWindow:         5 * time.Minute,
	}
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 30, PublicPerEmail: 10, AuthAction: 30, Invite: 30,
	})
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, mailer, rates, clock, settings)

	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "stepup-meta@example.com", "stepup-meta@example.com"
	})
	st.Users.Seed(user)
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-20 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL1
		s.IPMasked = "198.51.100.0/24"
		s.UserAgentSummary = "StaleLoginUA/1.0"
	})
	st.Sessions.Seed(sess)
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	svc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		OTP: st.OTP, Ceremonies: st.Ceremonies, OAuth: st.OAuth,
		Sessions: sessions, Security: security, Mailer: mailer, Rates: rates, Clock: clock, Settings: settings,
	})

	liveCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        user.ID.UUID(),
		SessionID:      public.FormatSessionID(sess.ID),
	}), authctx.ClientMeta{
		ClientIP:  "203.0.113.99",
		UserAgent: "LiveStepUpUA/3.0",
	})

	// 1. Password step-up failure when no password is set.
	err = svc.VerifyStepUp(liveCtx, actor, public.StepUpProof{Password: "missing password attempt"})
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidCredentials)

	// 2. Password step-up failure with wrong password.
	hash, err := domain.HashPassword("correct horse battery staple", 12, 128)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	st.Passwords.Seed(ports.UserPassword{UserID: user.ID, PasswordHash: hash, UpdatedAt: now})
	err = svc.VerifyStepUp(liveCtx, actor, public.StepUpProof{Password: "wrong password attempt"})
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidCredentials)

	// 3. Email OTP step-up failure with unknown challenge ID.
	err = svc.VerifyStepUp(liveCtx, actor, public.StepUpProof{ChallengeID: uuid.NewV7(), OTPCode: "123456"})
	_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)

	// 4. Email OTP step-up failure with wrong code on an active challenge.
	emailOpts, err := svc.BeginStepUp(liveCtx, actor, shared.MethodEmailOTP, "203.0.113.99")
	if err != nil || emailOpts.EmailChallenge == nil {
		t.Fatalf("BeginStepUp(email_otp) = (%+v, %v)", emailOpts, err)
	}
	err = svc.VerifyStepUp(liveCtx, actor, public.StepUpProof{
		ChallengeID: emailOpts.EmailChallenge.ChallengeID,
		OTPCode:     "000000",
	})
	_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)

	// 5. TOTP step-up failure before TOTP is verified.
	err = svc.VerifyStepUp(liveCtx, actor, public.StepUpProof{TOTPCode: "123456"})
	_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)

	// 6. Complete valid password step-up, enroll and verify TOTP, then fail TOTP step-up with wrong code.
	if err = svc.VerifyStepUp(liveCtx, actor, public.StepUpProof{Password: "correct horse battery staple"}); err != nil {
		t.Fatalf("VerifyStepUp(valid password) failed: %v", err)
	}
	enroll, err := svc.BeginTOTPEnrollment(liveCtx, actor)
	if err != nil {
		t.Fatalf("BeginTOTPEnrollment failed: %v", err)
	}
	validCode, err := totp.GenerateCode(enroll.SecretBase32, now)
	if err != nil {
		t.Fatalf("totp.GenerateCode failed: %v", err)
	}
	if _, err = svc.ConfirmTOTPEnrollment(liveCtx, actor, validCode); err != nil {
		t.Fatalf("ConfirmTOTPEnrollment failed: %v", err)
	}
	wrongTOTP := "000000"
	if validCode == wrongTOTP {
		wrongTOTP = "999999"
	}
	err = svc.VerifyStepUp(liveCtx, actor, public.StepUpProof{TOTPCode: wrongTOTP})
	_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)

	var stepUpFailures []ports.AuthSecurityEvent
	for _, evt := range st.SecurityEvents.Events() {
		if evt.Action == shared.AuditStepUpVerify && evt.Outcome == shared.SecurityOutcomeFailure {
			stepUpFailures = append(stepUpFailures, evt)
		}
	}
	if len(stepUpFailures) != 6 {
		t.Fatalf("got %d %s failure events, want 6: %+v", len(stepUpFailures), shared.AuditStepUpVerify, stepUpFailures)
	}
	for i, evt := range stepUpFailures {
		if evt.IPMasked != "203.0.113.0/24" || evt.UserAgentSummary != "LiveStepUpUA/3.0" {
			t.Errorf("step-up failure[%d] recorded (%q, %q), want live (203.0.113.0/24, LiveStepUpUA/3.0)", i, evt.IPMasked, evt.UserAgentSummary)
		}
	}
}
