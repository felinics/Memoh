package integration_test

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/pquerna/otp/totp"
	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestFactorUnifiedPasskeyMFARecoveryDeferredOAuthLinkAndRateLimitPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t,
		withFakeLimiter(),
		withWebAuthn(nil),
		withSettings(func(s *shared.CustomerSettings) {
			s.WebAuthnEnabled = true
			s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
		}),
	)
	now := h.currentNow()
	user := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "passkey-only@example.com", "passkey-only@example.com"
	})
	h.seedPasskey(domain.Passkey{UserID: user.ID})
	sess, _ := h.seedSession(user.ID, func(s *public.Session) {
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})

	// 1. Pure-Passkey user can generate recovery codes.
	codes, err := h.factorSvc.RegenerateRecoveryCodes(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID})
	if err != nil || len(codes) == 0 {
		t.Fatalf("pure-Passkey user RegenerateRecoveryCodes failed: len=%d err=%v", len(codes), err)
	}

	// 2. Pure-Passkey user is gated on primary login, with deferred OAuth link merged into MFA ticket.
	var gate factor.MFAGate
	okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var gErr error
		gate, gErr = h.factorSvc.CheckPrimaryLoginMFA(txCtx, tx, user)
		return gErr
	}))
	if !gate.HasStrongFactor() {
		t.Fatalf("expected pure-Passkey user to have strong factor, got %+v", gate)
	}
	mfaRes, err := h.factorSvc.IssueMFAChallenge(t.Context(), gate, "OAUTH", public.LoginClient{ClientIP: "198.51.100.1"}, &domain.PendingOAuthLinkRecord{
		UserID:        user.ID,
		Provider:      "google",
		Subject:       "sub-123",
		ProviderEmail: user.EmailNormalized,
		EmailVerified: true,
	})
	if err != nil || mfaRes.Outcome != public.AuthOutcomeMFARequired || mfaRes.MFATicket == "" {
		t.Fatalf("IssueMFAChallenge = (%+v, %v)", mfaRes, err)
	}
	if len(h.oauthIdentities()) != 0 {
		t.Fatal("OAuth identity must not be persisted before MFA passes")
	}

	// 3. VerifyMFAChallenge using recovery code completes login, reports remaining codes, and persists deferred OAuth link + alert.
	loginRes, err := h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:       mfaRes.MFATicket,
		RecoveryCode: codes[0],
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	if err != nil || loginRes.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("VerifyMFAChallenge = (%+v, %v)", loginRes, err)
	}
	if !loginRes.UsedRecoveryCode || loginRes.RecoveryCodesRemaining != int32(len(codes)-1) {
		t.Fatalf("UsedRecoveryCode=%v remaining=%d, want true/%d", loginRes.UsedRecoveryCode, loginRes.RecoveryCodesRemaining, len(codes)-1)
	}
	links := h.oauthIdentities()
	if len(links) != 1 || links[0].Subject != "sub-123" {
		t.Fatalf("expected deferred OAuth link persisted, got %+v", links)
	}
	if !h.hasSecurityAlert(public.SecurityAlertOAuthLinked) {
		t.Fatal("expected SecurityAlertOAuthLinked after deferred OAuth link completed")
	}

	// 4. FinishPasskeyMFAChallenge enforces rate limit.
	h.fakeLimiter.SetAllow(false)
	_, err = h.factorSvc.FinishPasskeyMFAChallenge(t.Context(), "any", uuid.NewV4(), "{}", public.LoginClient{ClientIP: "198.51.100.2"})
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, "")
}

func TestFactorPasskeyRegistrationCOSEMetricRecoveryInitCapCrossSessionAndNoPepperPG(t *testing.T) {
	t.Parallel()

	t.Run("cose_metric_and_initial_recovery_codes_without_clobbering", func(t *testing.T) {
		t.Parallel()
		prov := telemetrytest.NewProviders(t)
		rec := metrics.New(prov.MeterProvider, nil)
		wa := &iamtest.FakeWebAuthnProvider{
			RegistrationResult: domain.WebAuthnRegistrationResult{
				CredentialID:    []byte("pk-recovery-1"),
				PublicKey:       []byte("pub-1"),
				COSEAlgorithm:   "ML-DSA-87",
				AttestationType: "none",
			},
		}
		h := newIAMServiceHarness(t,
			withWebAuthn(wa),
			withMetrics(rec),
			withTOTPKey(t, "passkey-recovery-totp-key-minimum-32-chars!"),
			withSettings(func(s *shared.CustomerSettings) {
				s.WebAuthnEnabled = true
			}),
		)
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "passkey-recovery@example.com", "passkey-recovery@example.com"
		})
		sess, _ := h.seedSession(user.ID)
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

		// 1. First passkey enrollment initializes 10 one-time recovery codes + records COSE metric.
		opts1, err := h.factorSvc.BeginPasskeyRegistration(t.Context(), actor)
		okResult(t, err)
		res1, err := h.factorSvc.FinishPasskeyRegistration(t.Context(), actor, opts1.ChallengeID, "YubiKey PQC", "{}", nil)
		okResult(t, err)
		if len(res1.RecoveryCodes) != domain.DefaultRecoveryCodeCount {
			t.Fatalf("first passkey RecoveryCodes len = %d, want %d", len(res1.RecoveryCodes), domain.DefaultRecoveryCodeCount)
		}
		if got := prov.CounterInt64(t, "iam.webauthn.credential.registrations", attribute.String("cose_alg", "ML-DSA-87")); got != 1 {
			t.Fatalf("iam.webauthn.credential.registrations{cose_alg=ML-DSA-87} = %d, want 1", got)
		}

		// 2. Second passkey preserves existing recovery codes and returns none.
		wa.RegistrationResult.CredentialID = []byte("pk-recovery-2")
		wa.RegistrationResult.COSEAlgorithm = "ES256"
		opts2, err := h.factorSvc.BeginPasskeyRegistration(t.Context(), actor)
		okResult(t, err)
		res2, err := h.factorSvc.FinishPasskeyRegistration(t.Context(), actor, opts2.ChallengeID, "Phone", "{}", nil)
		okResult(t, err)
		if len(res2.RecoveryCodes) != 0 {
			t.Fatalf("second passkey unexpectedly reissued %d recovery codes", len(res2.RecoveryCodes))
		}

		// 3. Subsequent TOTP enrollment also preserves existing recovery codes.
		totpEnroll, err := h.factorSvc.BeginTOTPEnrollment(t.Context(), actor)
		okResult(t, err)
		totpCode, err := totp.GenerateCode(totpEnroll.SecretBase32, now)
		okResult(t, err)
		totpCodes, err := h.factorSvc.ConfirmTOTPEnrollment(t.Context(), actor, totpCode)
		okResult(t, err)
		if len(totpCodes) != 0 {
			t.Fatalf("ConfirmTOTPEnrollment unexpectedly replaced existing recovery codes with %d new codes", len(totpCodes))
		}

		// 4. Original recovery code from passkey #1 still completes MFA.
		var gate factor.MFAGate
		okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var gErr error
			gate, gErr = h.factorSvc.CheckPrimaryLoginMFA(txCtx, tx, user)
			return gErr
		}))
		mfaRes, err := h.factorSvc.IssueMFAChallenge(t.Context(), gate, "OAUTH", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
		okResult(t, err)
		verifyRes, err := h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{
			Ticket: mfaRes.MFATicket, RecoveryCode: res1.RecoveryCodes[0],
		}, public.LoginClient{ClientIP: "198.51.100.1"})
		if err != nil || verifyRes.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("VerifyMFAChallenge with initial passkey recovery code = (%+v, %v)", verifyRes, err)
		}
	})

	t.Run("per_user_cap_32", func(t *testing.T) {
		t.Parallel()
		wa := &iamtest.FakeWebAuthnProvider{
			RegistrationResult: domain.WebAuthnRegistrationResult{
				CredentialID:    []byte("passkey-32-cred"),
				PublicKey:       []byte("pk-32"),
				COSEAlgorithm:   "ES256",
				AttestationType: "none",
			},
		}
		h := newIAMServiceHarness(t, withWebAuthn(wa), withSettings(func(s *shared.CustomerSettings) {
			s.WebAuthnEnabled = true
			s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
		}))
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "passkey-cap@example.com", "passkey-cap@example.com"
		})
		sess, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.AAL = shared.AAL2
			s.StepUpVerifiedAt = &now
		})
		for i := range 31 {
			h.seedPasskey(domain.Passkey{UserID: user.ID, CredentialID: []byte{byte(i + 1), 0xaa, 0xbb}})
		}
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

		firstOpts, err := h.factorSvc.BeginPasskeyRegistration(t.Context(), actor)
		okResult(t, err)
		secondOpts, err := h.factorSvc.BeginPasskeyRegistration(t.Context(), actor)
		okResult(t, err)
		_, err = h.factorSvc.FinishPasskeyRegistration(t.Context(), actor, firstOpts.ChallengeID, "Key 32", "{}", nil)
		okResult(t, err)

		_, err = h.factorSvc.BeginPasskeyRegistration(t.Context(), actor)
		_ = apperrtest.RequireError(t, err, apperr.KindResourceExhausted, public.CodePasskeyLimitExceeded)

		wa.RegistrationResult.CredentialID = []byte("passkey-33-cred")
		_, err = h.factorSvc.FinishPasskeyRegistration(t.Context(), actor, secondOpts.ChallengeID, "Key 33", "{}", nil)
		_ = apperrtest.RequireError(t, err, apperr.KindResourceExhausted, public.CodePasskeyLimitExceeded)
	})

	t.Run("cross_session_rejection_and_missing_pepper_fail_fast", func(t *testing.T) {
		t.Parallel()
		credID := []byte("cross-session-cred-1")
		wa := &iamtest.FakeWebAuthnProvider{
			RegistrationResult: domain.WebAuthnRegistrationResult{
				CredentialID:    credID,
				PublicKey:       []byte("pk-cross-session"),
				COSEAlgorithm:   "ES256",
				AttestationType: "none",
			},
			AssertionResult: domain.WebAuthnAssertionResult{
				CredentialID:    credID,
				AssertedCounter: 1,
				NewSignCount:    1,
			},
		}
		h := newIAMServiceHarness(t, withWebAuthn(wa), withSettings(func(s *shared.CustomerSettings) {
			s.WebAuthnEnabled = true
			s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
		}))
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "cross-sess-pk@example.com", "cross-sess-pk@example.com"
		})
		sessA, _ := h.seedSession(user.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })
		sessB, _ := h.seedSession(user.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })
		actorA := public.SessionActor{UserID: user.ID, SessionID: sessA.ID}
		actorB := public.SessionActor{UserID: user.ID, SessionID: sessB.ID}

		regOpts, err := h.factorSvc.BeginPasskeyRegistration(t.Context(), actorA)
		okResult(t, err)
		_, err = h.factorSvc.FinishPasskeyRegistration(t.Context(), actorB, regOpts.ChallengeID, "Cross", "{}", nil)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
		_, err = h.factorSvc.FinishPasskeyRegistration(t.Context(), public.SessionActor{UserID: user.ID}, regOpts.ChallengeID, "NilSess", "{}", nil)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
		_, err = h.factorSvc.FinishPasskeyRegistration(t.Context(), actorA, regOpts.ChallengeID, "Primary", "{}", nil)
		okResult(t, err)

		stepOpts, err := h.factorSvc.BeginPasskeyStepUp(t.Context(), actorA)
		okResult(t, err)
		err = h.factorSvc.FinishPasskeyStepUp(t.Context(), actorB, stepOpts.ChallengeID, "{}", public.LoginClient{})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
		err = h.factorSvc.FinishPasskeyStepUp(t.Context(), public.SessionActor{UserID: user.ID}, stepOpts.ChallengeID, "{}", public.LoginClient{})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
		okResult(t, h.factorSvc.FinishPasskeyStepUp(t.Context(), actorA, stepOpts.ChallengeID, "{}", public.LoginClient{}))

		// Missing recovery-code pepper fails fast on BeginPasskeyRegistration for a user with no recovery codes yet.
		noPepperUser := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "no-pepper@example.com", "no-pepper@example.com" })
		noPepperSess, _ := h.seedSession(noPepperUser.ID)
		noPepperSettings := h.settings
		noPepperSettings.OTPPepper = config.Secret{}
		noPepperSettings.TOTPEncryptionKey = config.Secret{}
		noPepperSvc := factor.New(factor.Deps{
			Store: h.store, Ceremonies: h.ceremonies, WebAuthn: wa,
			Sessions: h.sessions, Security: h.security, Clock: h.clock, Settings: noPepperSettings,
		})
		_, err = noPepperSvc.BeginPasskeyRegistration(t.Context(), public.SessionActor{UserID: noPepperUser.ID, SessionID: noPepperSess.ID})
		_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
	})
}

func TestFactorTOTPEnrollmentKeyringRotationAndPasswordStepUpPrecedencePG(t *testing.T) {
	t.Parallel()

	t.Run("totp_keyring_rotation_and_mailerless_step_up", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
		keyV1 := "0123456789abcdef0123456789abcdef-totp-v1"
		keyV2 := "fedcba9876543210fedcba9876543210-totp-v2"
		krV1, err := kcrypto.NewKeyringFromSecret("v1", keyV1, nil)
		okResult(t, err)
		krV2, err := kcrypto.NewKeyringFromSecret("v2", keyV2, map[string]string{"v1": keyV1})
		okResult(t, err)

		h := newIAMServiceHarness(t, withNow(now), withSettings(func(s *shared.CustomerSettings) {
			s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
			s.TOTPKeyring = krV1
		}))
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "totp-rotate@example.com", "totp-rotate@example.com"
		})
		sess, _ := h.seedSession(user.ID)
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

		enrolled, err := h.factorSvc.BeginTOTPEnrollment(t.Context(), actor)
		okResult(t, err)
		var env kcrypto.SealedEnvelope
		if unmarshalErr := json.Unmarshal(h.getTOTPCiphertext(user.ID), &env); unmarshalErr != nil || env.V != 1 || env.Kid != "v1" {
			t.Fatalf("expected SealedEnvelope kid=v1, got env=%+v err=%v", env, unmarshalErr)
		}

		// Rotate keyring to v2 (with v1 in previous keys) and confirm enrollment.
		rotSettings := h.settings
		rotSettings.TOTPKeyring = krV2
		rotatedSvc := factor.New(factor.Deps{
			Store: h.store, Ceremonies: h.ceremonies, Sessions: h.sessions,
			Security: h.security, Rates: h.rates, Clock: h.clock, Settings: rotSettings,
		})
		_, stepUpErr := rotatedSvc.BeginStepUp(t.Context(), actor, "", "198.51.100.1")
		_ = apperrtest.RequireError(t, stepUpErr, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)

		code, err := totp.GenerateCode(enrolled.SecretBase32, now)
		okResult(t, err)
		codes, err := rotatedSvc.ConfirmTOTPEnrollment(t.Context(), actor, code)
		if err != nil || len(codes) == 0 {
			t.Fatalf("ConfirmTOTPEnrollment after rotation failed: codes=%d err=%v", len(codes), err)
		}
		opts, err := rotatedSvc.BeginStepUp(t.Context(), actor, "", "198.51.100.1")
		if err != nil || !slices.Equal(opts.Methods, []string{shared.MethodTOTP}) {
			t.Fatalf("BeginStepUp after TOTP = (%+v, %v), want [totp]", opts, err)
		}
	})

	t.Run("password_step_up_fallback_strong_precedence_and_zero_smtp_totp", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t,
			withNow(now),
			withTOTPKey(t, strings.Repeat("t", 32)),
			withSettings(func(s *shared.CustomerSettings) {
				s.LocalPasswordEnabled = true
				s.OTPPepper = config.Secret{} // intentionally empty: HKDF fallback
			}),
		)
		user := h.seedUser()
		const password = "correct horse battery staple"
		h.seedPassword(user.ID, password)
		sess, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-20 * time.Minute) })
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}
		ctx := t.Context()

		status, err := h.factorSvc.GetMFAStatus(ctx, actor)
		if err != nil || !status.HasPassword || status.TOTPEnabled {
			t.Fatalf("GetMFAStatus = (%+v, %v)", status, err)
		}

		opts, err := h.factorSvc.BeginStepUp(ctx, actor, "", "198.51.100.1")
		if err != nil || !slices.Equal(opts.Methods, []string{shared.MethodPassword}) || opts.EmailChallenge != nil {
			t.Fatalf("BeginStepUp = (%+v, %v), want [password]", opts, err)
		}
		_, err = h.factorSvc.BeginStepUp(ctx, actor, shared.MethodEmailOTP, "198.51.100.1")
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)
		_, err = h.factorSvc.BeginStepUp(ctx, actor, "sms", "198.51.100.1")
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

		err = h.factorSvc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password, TOTPCode: "123456"})
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		err = h.factorSvc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: "wrong password value"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeInvalidCredentials)
		okResult(t, h.factorSvc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password}))

		// Empty OTPPepper TOTP + recovery codes via HKDF-derived pepper.
		enroll, err := h.factorSvc.BeginTOTPEnrollment(ctx, actor)
		okResult(t, err)
		totpCode, err := totp.GenerateCode(enroll.SecretBase32, now)
		okResult(t, err)
		recoveryCodes, err := h.factorSvc.ConfirmTOTPEnrollment(ctx, actor, totpCode)
		if err != nil || len(recoveryCodes) == 0 {
			t.Fatalf("ConfirmTOTPEnrollment without OTPPepper = (%d, %v)", len(recoveryCodes), err)
		}

		// Strong-factor precedence: once TOTP active, password step-up & email_otp downgrade blocked.
		optsAfter, err := h.factorSvc.BeginStepUp(ctx, actor, shared.MethodEmailOTP, "198.51.100.1")
		if err != nil || !slices.Equal(optsAfter.Methods, []string{shared.MethodTOTP}) || optsAfter.EmailChallenge != nil {
			t.Fatalf("BeginStepUp after TOTP = (%+v, %v)", optsAfter, err)
		}
		err = h.factorSvc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)

		// Recovery code verification works with empty OTPPepper.
		var gate factor.MFAGate
		okResult(t, h.sessions.WithinGlobal(ctx, func(txCtx context.Context, gtx db.GlobalTx) error {
			var gErr error
			gate, gErr = h.factorSvc.CheckPrimaryLoginMFA(txCtx, gtx, user)
			return gErr
		}))
		mfaLogin, err := h.factorSvc.IssueMFAChallenge(ctx, gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
		okResult(t, err)
		verified, err := h.factorSvc.VerifyMFAChallenge(ctx, public.MFAProof{
			Ticket: mfaLogin.MFATicket, RecoveryCode: recoveryCodes[0],
		}, public.LoginClient{ClientIP: "198.51.100.1"})
		if err != nil || verified.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("VerifyMFAChallenge(HKDF recovery) = (%+v, %v)", verified, err)
		}
	})
}

func TestFactorMFAChallengeHardeningWrongMethodProbeAndAtomicConsumePG(t *testing.T) {
	t.Parallel()

	t.Run("attempt_cap_single_use_race_and_revocation_watermark", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withWebAuthn(nil), withSettings(func(s *shared.CustomerSettings) {
			s.WebAuthnEnabled = true
			s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
		}))
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "mfa-hardened@example.com", "mfa-hardened@example.com"
		})
		h.seedPasskey(domain.Passkey{UserID: user.ID})
		sess, _ := h.seedSession(user.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })
		codes, err := h.factorSvc.RegenerateRecoveryCodes(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID})
		okResult(t, err)

		issueTicket := func() string {
			t.Helper()
			var gate factor.MFAGate
			okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
				var gErr error
				gate, gErr = h.factorSvc.CheckPrimaryLoginMFA(txCtx, tx, user)
				return gErr
			}))
			res, iErr := h.factorSvc.IssueMFAChallenge(t.Context(), gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
			okResult(t, iErr)
			return res.MFATicket
		}

		// 1. Attempt cap: 1-4 return CodeMFAInvalid keeping ticket alive; #5 returns CodeMFAExpired and deletes it.
		capTicket := issueTicket()
		capDigest := kcrypto.SHA256Sum(capTicket)
		for i := range 5 {
			_, vErr := h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: capTicket, RecoveryCode: "AAAA-BBBB"}, public.LoginClient{ClientIP: "198.51.100.1"})
			wantCode := public.CodeMFAInvalid
			if i == 4 {
				wantCode = public.CodeMFAExpired
			}
			_ = apperrtest.RequireError(t, vErr, apperr.KindUnauthenticated, wantCode)
			_, getErr := h.ceremonies.GetMFAChallenge(t.Context(), capDigest[:])
			if i < 4 && getErr != nil {
				t.Fatalf("ticket deleted prematurely on attempt %d: %v", i+1, getErr)
			}
		}
		if _, getErr := h.ceremonies.GetMFAChallenge(t.Context(), capDigest[:]); getErr == nil {
			t.Fatal("expected MFA ticket deleted after reaching maxAttempts")
		}
		_, err = h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: capTicket, RecoveryCode: codes[0]}, public.LoginClient{ClientIP: "198.51.100.1"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)

		// 2. Concurrent single-use consumption: strictly 1 winner.
		raceTicket := issueTicket()
		var (
			wg        sync.WaitGroup
			successes atomic.Int32
		)
		for idx := range 2 {
			code := codes[1+idx]
			wg.Go(func() {
				res, vErr := h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: raceTicket, RecoveryCode: code}, public.LoginClient{ClientIP: "198.51.100.1"})
				if vErr == nil && res.Outcome == public.AuthOutcomeAuthenticated {
					successes.Add(1)
				}
			})
		}
		wg.Wait()
		if successes.Load() != 1 {
			t.Fatalf("concurrent MFA successes = %d, want 1", successes.Load())
		}

		// 3. CredentialsRevokedAt watermark invalidates pre-existing MFA tickets.
		wmTicket := issueTicket()
		wmDigest := kcrypto.SHA256Sum(wmTicket)
		h.bumpUserCredentialsRevokedAt(user.ID, h.currentNow())
		_, err = h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: wmTicket, RecoveryCode: codes[3]}, public.LoginClient{ClientIP: "198.51.100.1"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)
		if _, getErr := h.ceremonies.GetMFAChallenge(t.Context(), wmDigest[:]); getErr == nil {
			t.Fatal("expected watermark-invalidated MFA ticket deleted")
		}
	})

	t.Run("wrong_method_probe_preserves_ticket", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t,
			withWebAuthn(nil),
			withTOTPKey(t, "0123456789abcdef0123456789abcdef-totp-probe"),
			withSettings(func(s *shared.CustomerSettings) {
				s.WebAuthnEnabled = true
				s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
			}),
		)
		now := h.currentNow()
		totpUser := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "totp-only@example.com", "totp-only@example.com" })
		totpSess, _ := h.seedSession(totpUser.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })
		pkUser := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "pk-only-probe@example.com", "pk-only-probe@example.com"
		})
		pkSess, _ := h.seedSession(pkUser.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })
		h.seedPasskey(domain.Passkey{UserID: pkUser.ID})

		enrolled, err := h.factorSvc.BeginTOTPEnrollment(t.Context(), public.SessionActor{UserID: totpUser.ID, SessionID: totpSess.ID})
		okResult(t, err)
		totpCode, err := totp.GenerateCode(enrolled.SecretBase32, now)
		okResult(t, err)
		_, err = h.factorSvc.ConfirmTOTPEnrollment(t.Context(), public.SessionActor{UserID: totpUser.ID, SessionID: totpSess.ID}, totpCode)
		okResult(t, err)
		pkCodes, err := h.factorSvc.RegenerateRecoveryCodes(t.Context(), public.SessionActor{UserID: pkUser.ID, SessionID: pkSess.ID})
		okResult(t, err)

		issueFor := func(u public.User) string {
			t.Helper()
			var gate factor.MFAGate
			okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
				var gErr error
				gate, gErr = h.factorSvc.CheckPrimaryLoginMFA(txCtx, tx, u)
				return gErr
			}))
			res, iErr := h.factorSvc.IssueMFAChallenge(t.Context(), gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
			okResult(t, iErr)
			return res.MFATicket
		}

		// TOTP-only user: BeginPasskeyMFAChallenge probe preserves ticket.
		totpTicket := issueFor(totpUser)
		_, err = h.factorSvc.BeginPasskeyMFAChallenge(t.Context(), totpTicket, "198.51.100.1")
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAInvalid)
		h.advance(30 * time.Second)
		nextCode, err := totp.GenerateCode(enrolled.SecretBase32, h.currentNow())
		okResult(t, err)
		res, err := h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: totpTicket, TOTPCode: nextCode}, public.LoginClient{ClientIP: "198.51.100.1"})
		if err != nil || res.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("TOTP verify after passkey probe = (%+v, %v)", res, err)
		}

		// Passkey-only user: wrong TOTP attempt preserves ticket for subsequent recovery code.
		pkTicket := issueFor(pkUser)
		_, err = h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: pkTicket, TOTPCode: "123456"}, public.LoginClient{ClientIP: "198.51.100.1"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAInvalid)
		pkRes, err := h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: pkTicket, RecoveryCode: pkCodes[0]}, public.LoginClient{ClientIP: "198.51.100.1"})
		if err != nil || pkRes.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("recovery code after TOTP probe = (%+v, %v)", pkRes, err)
		}
	})

	t.Run("does_not_burn_recovery_code_before_ticket_consume", func(t *testing.T) {
		t.Parallel()
		var failConsume atomic.Bool
		var ceremoniesRef *store.CeremonyStore
		h := newIAMServiceHarness(t,
			withWebAuthn(nil),
			withSettings(func(s *shared.CustomerSettings) {
				s.WebAuthnEnabled = true
				s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
			}),
			withConsumeMFAChallenge(func(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error) {
				if failConsume.Load() {
					return domain.MFAChallengeRecord{}, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "simulated ceremony store failure")
				}
				return ceremoniesRef.ConsumeMFAChallenge(ctx, ticketDigest)
			}),
		)
		ceremoniesRef = h.ceremonies
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "mfa-atomic-recovery@example.com", "mfa-atomic-recovery@example.com"
		})
		sess, _ := h.seedSession(user.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })
		h.seedPasskey(domain.Passkey{UserID: user.ID})

		codes, err := h.factorSvc.RegenerateRecoveryCodes(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID})
		okResult(t, err)
		var gate factor.MFAGate
		okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var gErr error
			gate, gErr = h.factorSvc.CheckPrimaryLoginMFA(txCtx, tx, user)
			return gErr
		}))
		issued, err := h.factorSvc.IssueMFAChallenge(t.Context(), gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
		okResult(t, err)

		failConsume.Store(true)
		_, err = h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: issued.MFATicket, RecoveryCode: codes[0]}, public.LoginClient{ClientIP: "198.51.100.1"})
		_ = apperrtest.RequireError(t, err, apperr.KindDependency, public.CodeStoreFailed)
		if got := h.unusedRecoveryCodeCount(user.ID); got != len(codes) {
			t.Fatalf("recovery code burned prematurely on ConsumeMFAChallenge failure: unused=%d want=%d", got, len(codes))
		}

		failConsume.Store(false)
		res, err := h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: issued.MFATicket, RecoveryCode: codes[0]}, public.LoginClient{ClientIP: "198.51.100.1"})
		if err != nil || res.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("retry VerifyMFAChallenge = (%+v, %v)", res, err)
		}
		if got := h.unusedRecoveryCodeCount(user.ID); got != len(codes)-1 {
			t.Fatalf("expected strictly 1 recovery code consumed, got unused=%d want=%d", got, len(codes)-1)
		}
	})

	t.Run("canceled_passkey_mfa_prompts_preserve_attempt_budget", func(t *testing.T) {
		t.Parallel()
		credID := []byte("cross-device-mfa-cred")
		wa := &iamtest.FakeWebAuthnProvider{
			AssertionResult: domain.WebAuthnAssertionResult{
				CredentialID:    credID,
				AssertedCounter: 0,
				NewSignCount:    0,
				BackupState:     true,
			},
		}
		h := newIAMServiceHarness(t,
			withWebAuthn(wa),
			withSettings(func(s *shared.CustomerSettings) {
				s.WebAuthnEnabled = true
				s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
			}),
		)
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "mfa-cancel-budget@example.com", "mfa-cancel-budget@example.com"
		})
		h.seedPasskey(domain.Passkey{
			UserID:         user.ID,
			CredentialID:   credID,
			Transports:     []string{"internal"},
			BackupEligible: true,
		})

		issueTicket := func() string {
			t.Helper()
			var gate factor.MFAGate
			okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
				var gErr error
				gate, gErr = h.factorSvc.CheckPrimaryLoginMFA(txCtx, tx, user)
				return gErr
			}))
			res, iErr := h.factorSvc.IssueMFAChallenge(t.Context(), gate, "EMAIL_OTP", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
			okResult(t, iErr)
			return res.MFATicket
		}

		// 1. Opening and canceling BeginPasskeyMFAChallenge 6 times (> DefaultMFAMaxAttempts=5)
		// never consumes MFA verification attempts and still allows completing login on the next challenge.
		ticket := issueTicket()
		var lastOpts public.WebAuthnOptions
		for range 6 {
			var err error
			lastOpts, err = h.factorSvc.BeginPasskeyMFAChallenge(t.Context(), ticket, "198.51.100.1")
			okResult(t, err)
		}
		res, err := h.factorSvc.FinishPasskeyMFAChallenge(t.Context(), ticket, lastOpts.ChallengeID, "{}", public.LoginClient{ClientIP: "198.51.100.1"})
		if err != nil || res.Outcome != public.AuthOutcomeAuthenticated || res.Session.AAL != shared.AAL2 {
			t.Fatalf("FinishPasskeyMFAChallenge after canceled prompts = (%+v, %v)", res, err)
		}

		// 2. After 4 failed attempts, canceling another passkey prompt still preserves the 5th attempt.
		ticket2 := issueTicket()
		for range 4 {
			_, fErr := h.factorSvc.VerifyMFAChallenge(t.Context(), public.MFAProof{Ticket: ticket2, RecoveryCode: "AAAA-BBBB"}, public.LoginClient{ClientIP: "198.51.100.1"})
			_ = apperrtest.RequireError(t, fErr, apperr.KindUnauthenticated, public.CodeMFAInvalid)
		}
		_, err = h.factorSvc.BeginPasskeyMFAChallenge(t.Context(), ticket2, "198.51.100.1")
		okResult(t, err)
		finalOpts, err := h.factorSvc.BeginPasskeyMFAChallenge(t.Context(), ticket2, "198.51.100.1")
		okResult(t, err)
		res2, err := h.factorSvc.FinishPasskeyMFAChallenge(t.Context(), ticket2, finalOpts.ChallengeID, "{}", public.LoginClient{ClientIP: "198.51.100.1"})
		if err != nil || res2.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("FinishPasskeyMFAChallenge on 5th attempt after cancel = (%+v, %v)", res2, err)
		}
	})
}

func TestFactorPasskeySignalsDisabledWebAuthnAndEnrolledFactorsPG(t *testing.T) {
	t.Parallel()

	t.Run("list_passkeys_metadata_and_signal_errors", func(t *testing.T) {
		t.Parallel()
		wa := &iamtest.FakeWebAuthnProvider{}
		h := newIAMServiceHarness(t, withWebAuthn(wa), withSettings(func(s *shared.CustomerSettings) {
			s.WebAuthnEnabled = true
		}))
		now := h.currentNow()
		activeUser := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "signal-active@example.com", "signal-active@example.com"
		})
		suspendedUser := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "signal-suspended@example.com", "signal-suspended@example.com"
			u.Status = public.UserSuspended
		})
		sess, _ := h.seedSession(activeUser.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })

		aaguid := uuid.MustParse("08987058-cadc-4b81-b6e1-30de50dcbe96")
		zeroAAGUID := make([]byte, 16)
		credActive := []byte("active-cred-id-bytes")
		credZero := []byte("zero-aaguid-cred-id")
		credSuspended := []byte("suspended-cred-id-bytes")
		credUnknown := []byte("deleted-cred-id-bytes")

		h.seedPasskey(domain.Passkey{UserID: activeUser.ID, Nickname: "Legacy", CreatedAt: now.Add(-time.Minute), CredentialID: credZero, AAGUID: zeroAAGUID})
		h.seedPasskey(domain.Passkey{UserID: activeUser.ID, Nickname: "MacBook", CreatedAt: now, CredentialID: credActive, AAGUID: aaguid[:]})
		h.seedPasskey(domain.Passkey{UserID: suspendedUser.ID, Nickname: "SuspendedKey", CreatedAt: now, CredentialID: credSuspended})

		list, err := h.factorSvc.ListPasskeys(t.Context(), public.SessionActor{UserID: activeUser.ID, SessionID: sess.ID})
		okResult(t, err)
		uidBytes := activeUser.ID.UUID()
		if list.WebAuthnUserID != base64.RawURLEncoding.EncodeToString(uidBytes[:]) || len(list.Items) != 2 {
			t.Fatalf("unexpected ListPasskeys: %+v", list)
		}
		if list.Items[0].CredentialID != base64.RawURLEncoding.EncodeToString(credActive) || list.Items[0].AAGUID != aaguid.String() {
			t.Fatalf("Items[0] = %+v, want active AAGUID", list.Items[0])
		}
		if list.Items[1].CredentialID != base64.RawURLEncoding.EncodeToString(credZero) || list.Items[1].AAGUID != "" {
			t.Fatalf("Items[1] = %+v, want empty AAGUID for zero bytes", list.Items[1])
		}

		opts1, err := h.factorSvc.BeginPasskeyLogin(t.Context(), "198.51.100.1")
		okResult(t, err)
		wa.RawCredentialID = credUnknown
		_, err = h.factorSvc.FinishPasskeyLogin(t.Context(), opts1.ChallengeID, "{}", public.LoginClient{ClientIP: "198.51.100.1"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyNotFound)

		opts2, err := h.factorSvc.BeginPasskeyLogin(t.Context(), "198.51.100.2")
		okResult(t, err)
		wa.RawCredentialID = credSuspended
		_, err = h.factorSvc.FinishPasskeyLogin(t.Context(), opts2.ChallengeID, "{}", public.LoginClient{ClientIP: "198.51.100.2"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
	})

	t.Run("disabled_webauthn_and_usable_enrolled_factors", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t,
			withNow(now),
			withProviders(&iamtest.StubIdentityProvider{ProviderName: "google"}),
			withSettings(func(s *shared.CustomerSettings) {
				s.LocalPasswordEnabled = true
				s.WebAuthnEnabled = false
			}),
		)
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "disabled-webauthn@example.com", "disabled-webauthn@example.com"
		})
		const password = "correct horse battery staple"
		h.seedPassword(user.ID, password)
		pk := h.seedPasskey(domain.Passkey{UserID: user.ID})
		h.seedOAuthIdentity(store.OAuthIdentity{Provider: "google", UserID: user.ID, Subject: "google-sub"})
		h.seedOAuthIdentity(store.OAuthIdentity{Provider: "retired", UserID: user.ID, Subject: "retired-sub"})
		sess, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-30 * time.Minute) })
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}
		ctx := t.Context()

		// LoadEnrolledFactors counts only usable login methods (ignores disabled passkeys and unregistered OAuth providers).
		var disabledFactors domain.EnrolledFactors
		okResult(t, h.appPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var err error
			disabledFactors, err = h.sessions.LoadEnrolledFactors(txCtx, tx, user)
			return err
		}))
		if len(disabledFactors.PasskeyIDs) != 0 || !slices.Equal(disabledFactors.OAuthProviders, []string{"google"}) {
			t.Fatalf("LoadEnrolledFactors(disabled WebAuthn) = %+v", disabledFactors)
		}

		// Primary login is not gated on unusable passkey, step-up falls back to password, and customer can delete passkey.
		var gate factor.MFAGate
		okResult(t, h.appPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var err error
			gate, err = h.factorSvc.CheckPrimaryLoginMFA(txCtx, tx, user)
			return err
		}))
		if gate.HasStrongFactor() {
			t.Fatalf("expected no MFA gate when WebAuthn disabled, got %+v", gate)
		}
		opts, err := h.factorSvc.BeginStepUp(ctx, actor, "", "198.51.100.7")
		if err != nil || !slices.Equal(opts.Methods, []string{shared.MethodPassword}) {
			t.Fatalf("BeginStepUp = (%+v, %v), want [password]", opts, err)
		}
		okResult(t, h.factorSvc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password}))
		okResult(t, h.factorSvc.DeletePasskey(ctx, actor, pk.ID))
		assertObserverCount(t, h.observer, `SELECT count(*) FROM public.iam_passkey_credentials WHERE user_id = $1`, user.ID.UUID(), 0)
	})

	t.Run("finish_registration_survives_step_up_expiry_and_honors_watermark", func(t *testing.T) {
		t.Parallel()
		wa := &iamtest.FakeWebAuthnProvider{
			RegistrationResult: domain.WebAuthnRegistrationResult{
				CredentialID: []byte("new-cred-1"), PublicKey: []byte("pk-new-1"), COSEAlgorithm: "ES256", AttestationType: "none",
			},
		}
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t, withNow(now), withWebAuthn(wa), withSettings(func(s *shared.CustomerSettings) {
			s.WebAuthnEnabled = true
			s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
		}))
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "finish-window@example.com", "finish-window@example.com"
		})
		h.seedPasskey(domain.Passkey{UserID: user.ID, CredentialID: []byte("old-cred")})
		sess, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.CreatedAt = now.Add(-20 * time.Minute)
			s.AAL = shared.AAL2
			s.StepUpVerifiedAt = new(now.Add(-4 * time.Minute))
		})
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

		opts, err := h.factorSvc.BeginPasskeyRegistration(t.Context(), actor)
		okResult(t, err)
		h.advance(2 * time.Minute) // step-up expired (6m > 5m), challenge still alive (2m < 5m)
		_, err = h.factorSvc.FinishPasskeyRegistration(t.Context(), actor, opts.ChallengeID, "Replacement Key", "{}", nil)
		okResult(t, err)

		// Bump CredentialsRevokedAt after Begin -> Finish rejects with CodePasskeyInvalid.
		wa.RegistrationResult.CredentialID = []byte("new-cred-2")
		// Refresh step-up for second Begin.
		sess.StepUpVerifiedAt = new(h.currentNow())
		h.updateSessionRow(sess)
		opts2, err := h.factorSvc.BeginPasskeyRegistration(t.Context(), actor)
		okResult(t, err)
		h.bumpUserCredentialsRevokedAt(user.ID, h.currentNow())
		h.advance(time.Second)
		_, err = h.factorSvc.FinishPasskeyRegistration(t.Context(), actor, opts2.ChallengeID, "Stale Key", "{}", nil)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
	})
}

func TestFactorStepUpInvalidationOnDemandOTPAlertsHygieneAndLiveClientMetaPG(t *testing.T) {
	t.Parallel()

	t.Run("strong_mfa_invalidates_other_session_aal1_and_on_demand_email_otp", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t,
			withNow(now),
			withMailer(),
			withTOTPKey(t, strings.Repeat("s", 32)),
			withSettings(func(s *shared.CustomerSettings) {
				s.LocalPasswordEnabled = true
				s.OTPPepper = config.NewSecret("super-secret-pepper-for-tests-123456")
			}),
		)
		user := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "bob@example.com", "bob@example.com" })
		const password = "correct horse battery staple"
		h.seedPassword(user.ID, password)
		sessA, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-20 * time.Minute) })
		sessB, _ := h.seedSession(user.ID)
		actorA := public.SessionActor{UserID: user.ID, SessionID: sessA.ID}
		actorB := public.SessionActor{UserID: user.ID, SessionID: sessB.ID}
		ctx := t.Context()

		// Default BeginStepUp advertises [password, email_otp] without sending email yet.
		opts, err := h.factorSvc.BeginStepUp(ctx, actorA, "", "198.51.100.1")
		if err != nil || !slices.Equal(opts.Methods, []string{shared.MethodPassword, shared.MethodEmailOTP}) || opts.EmailChallenge != nil || len(h.fakeMailer.AuthOTPs()) != 0 {
			t.Fatalf("BeginStepUp({}) = (%+v, mails=%d, err=%v)", opts, len(h.fakeMailer.AuthOTPs()), err)
		}
		// Explicitly requesting email_otp sends challenge and verifies cleanly.
		emailOpts, err := h.factorSvc.BeginStepUp(ctx, actorA, shared.MethodEmailOTP, "198.51.100.1")
		if err != nil || !slices.Equal(emailOpts.Methods, []string{shared.MethodEmailOTP}) || emailOpts.EmailChallenge == nil {
			t.Fatalf("BeginStepUp(email_otp) = (%+v, %v)", emailOpts, err)
		}
		sent := h.fakeMailer.AuthOTPs()
		okResult(t, h.factorSvc.VerifyStepUp(ctx, actorA, public.StepUpProof{
			ChallengeID: emailOpts.EmailChallenge.ChallengeID, OTPCode: sent[0].Code.Reveal(),
		}))

		// Session B enrolls TOTP -> Session A's step_up_verified_at is cleared in PG.
		enroll, err := h.factorSvc.BeginTOTPEnrollment(ctx, actorB)
		okResult(t, err)
		code, err := totp.GenerateCode(enroll.SecretBase32, now)
		okResult(t, err)
		_, err = h.factorSvc.ConfirmTOTPEnrollment(ctx, actorB, code)
		okResult(t, err)
		updatedA := h.getSession(user.ID, sessA.ID)
		if updatedA.StepUpVerifiedAt != nil {
			t.Fatalf("expected Session A step_up_verified_at cleared on TOTP enrollment, got %v", *updatedA.StepUpVerifiedAt)
		}

		// Even if Session A retains an AAL1 step_up_verified_at, strong-factor mutations reject it.
		updatedA.AAL = shared.AAL1
		updatedA.StepUpVerifiedAt = &now
		h.updateSessionRow(updatedA)
		err = h.factorSvc.DisableTOTP(ctx, actorA)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)
		_, err = h.factorSvc.RegenerateRecoveryCodes(ctx, actorA)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)
	})

	t.Run("step_up_failures_capture_live_client_meta_not_stale_session", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t,
			withNow(now),
			withMailer(),
			withTOTPKey(t, strings.Repeat("s", 32)),
			withSettings(func(s *shared.CustomerSettings) {
				s.LocalPasswordEnabled = true
				s.OTPPepper = config.NewSecret("stepup-meta-pepper-for-tests-123456")
			}),
		)
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "stepup-meta@example.com", "stepup-meta@example.com"
		})
		sess, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.CreatedAt = now.Add(-20 * time.Minute)
			s.IPMasked = "198.51.100.0/24"
			s.UserAgentSummary = "StaleLoginUA/1.0"
		})
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}
		liveCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
			Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
			ActorID: user.ID.UUID(), SessionID: public.FormatSessionID(sess.ID),
		}), authctx.ClientMeta{ClientIP: "203.0.113.99", UserAgent: "LiveStepUpUA/3.0"})

		// 1. Missing password.
		err := h.factorSvc.VerifyStepUp(liveCtx, actor, public.StepUpProof{Password: "missing password attempt"})
		_ = apperrtest.RequireCode(t, err, public.CodeInvalidCredentials)
		// 2. Wrong password.
		h.seedPassword(user.ID, "correct horse battery staple")
		err = h.factorSvc.VerifyStepUp(liveCtx, actor, public.StepUpProof{Password: "wrong password attempt"})
		_ = apperrtest.RequireCode(t, err, public.CodeInvalidCredentials)
		// 3. Unknown email OTP challenge.
		err = h.factorSvc.VerifyStepUp(liveCtx, actor, public.StepUpProof{ChallengeID: uuid.NewV7(), OTPCode: "123456"})
		_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)
		// 4. Wrong email OTP code on active challenge.
		emailOpts, err := h.factorSvc.BeginStepUp(liveCtx, actor, shared.MethodEmailOTP, "203.0.113.99")
		okResult(t, err)
		err = h.factorSvc.VerifyStepUp(liveCtx, actor, public.StepUpProof{ChallengeID: emailOpts.EmailChallenge.ChallengeID, OTPCode: "000000"})
		_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)
		// 5. TOTP before verified.
		err = h.factorSvc.VerifyStepUp(liveCtx, actor, public.StepUpProof{TOTPCode: "123456"})
		_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)
		// 6. Wrong TOTP after verified.
		okResult(t, h.factorSvc.VerifyStepUp(liveCtx, actor, public.StepUpProof{Password: "correct horse battery staple"}))
		enroll, err := h.factorSvc.BeginTOTPEnrollment(liveCtx, actor)
		okResult(t, err)
		validCode, err := totp.GenerateCode(enroll.SecretBase32, now)
		okResult(t, err)
		_, err = h.factorSvc.ConfirmTOTPEnrollment(liveCtx, actor, validCode)
		okResult(t, err)
		wrongTOTP := "000000"
		if validCode == wrongTOTP {
			wrongTOTP = "999999"
		}
		err = h.factorSvc.VerifyStepUp(liveCtx, actor, public.StepUpProof{TOTPCode: wrongTOTP})
		_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)

		var failures []domain.AuthSecurityEvent
		for _, evt := range h.securityEvents() {
			if evt.Action == shared.AuditStepUpVerify && evt.Outcome == shared.SecurityOutcomeFailure {
				failures = append(failures, evt)
			}
		}
		if len(failures) != 6 {
			t.Fatalf("got %d step_up failure events, want 6: %+v", len(failures), failures)
		}
		for i, evt := range failures {
			if evt.IPMasked != "203.0.113.0/24" || evt.UserAgentSummary != "LiveStepUpUA/3.0" {
				t.Errorf("step-up failure[%d] = (%q, %q), want (203.0.113.0/24, LiveStepUpUA/3.0)", i, evt.IPMasked, evt.UserAgentSummary)
			}
		}
	})

	t.Run("pepper_toggle_key_rotation_clone_alerts_and_factor_hygiene", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
		keyV1 := strings.Repeat("a", 32)
		keyV2 := strings.Repeat("b", 32)
		h := newIAMServiceHarness(t, withNow(now), withFakeLimiter(), withWebAuthn(nil), withSettings(func(s *shared.CustomerSettings) {
			s.WebAuthnEnabled = true
			s.LocalPasswordEnabled = false
			s.TOTPEncryptionKey = config.NewSecret(keyV1)
		}))
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "pepper-rotate@example.com", "pepper-rotate@example.com"
		})
		h.seedPassword(user.ID, "hygiene test passphrase 123")
		h.seedPasskey(domain.Passkey{UserID: user.ID, CredentialID: []byte("pk-rot-1"), SignCount: 9})
		h.seedTOTP(user.ID, []byte("pending"), nil) // unverified pending TOTP
		sess, _ := h.seedSession(user.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}
		ctx := t.Context()

		// GetMFAStatus masks HasPassword=false when LocalPasswordEnabled is false; DisableTOTP on pending row emits zero disable alerts/audits.
		st, err := h.factorSvc.GetMFAStatus(ctx, actor)
		if err != nil || st.HasPassword {
			t.Fatalf("GetMFAStatus(disabled password) = (%+v, %v)", st, err)
		}
		okResult(t, h.factorSvc.DisableTOTP(ctx, actor))
		if h.hasSecurityAlert(public.SecurityAlertTOTPDisabled) || h.hasSecurityAudit(shared.AuditTOTPDisable) {
			t.Fatal("DisableTOTP on pending row falsely emitted disable alert/audit")
		}

		// Mint recovery codes under keyV1 only; verify redemption survives adding OTPPepper and rotating to keyV2.
		codes, err := h.factorSvc.RegenerateRecoveryCodes(ctx, actor)
		okResult(t, err)
		if !h.hasSecurityAlert(public.SecurityAlertRecoveryCodeRegenerated) || !h.hasSecurityAudit(shared.AuditRecoveryCodeRegenerate) {
			t.Fatal("expected recovery_code_regenerated alert and audit")
		}

		buildRotated := func(otpPepper, activeKey string, prevKeys []config.Secret, wa factor.WebAuthnProvider) *factor.Service {
			s := h.settings
			s.OTPPepper = config.NewSecret(otpPepper)
			s.TOTPEncryptionKey = config.NewSecret(activeKey)
			s.PreviousTOTPKeys = prevKeys
			return factor.New(factor.Deps{
				Store: h.store, Ceremonies: h.ceremonies, WebAuthn: wa,
				Sessions: h.sessions, Security: h.security, Rates: h.rates, Clock: h.clock, Settings: s,
			})
		}
		redeemWith := func(svc *factor.Service, code string) {
			t.Helper()
			var gate factor.MFAGate
			okResult(t, h.appPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
				var gErr error
				gate, gErr = svc.CheckPrimaryLoginMFA(txCtx, tx, user)
				return gErr
			}))
			mfaRes, iErr := svc.IssueMFAChallenge(ctx, gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
			okResult(t, iErr)
			res, vErr := svc.VerifyMFAChallenge(ctx, public.MFAProof{Ticket: mfaRes.MFATicket, RecoveryCode: code}, public.LoginClient{ClientIP: "198.51.100.1", UserAgent: "TestBrowser/1.0"})
			if vErr != nil || res.Outcome != public.AuthOutcomeAuthenticated || !res.UsedRecoveryCode {
				t.Fatalf("VerifyMFAChallenge = (%+v, %v)", res, vErr)
			}
		}

		redeemWith(buildRotated("new-smtp-otp-pepper-1234567890", keyV1, nil, h.webauthn), codes[0])
		if !h.hasSecurityAlert(public.SecurityAlertRecoveryCodeUsed) || !h.hasSecurityAudit(shared.AuditRecoveryCodeConsume) {
			t.Fatal("expected recovery_code_used alert and audit")
		}
		redeemWith(buildRotated("", keyV2, []config.Secret{config.NewSecret(keyV1)}, h.webauthn), codes[1])
		redeemWith(buildRotated("new-smtp-otp-pepper-1234567890", keyV2, []config.Secret{config.NewSecret(keyV1)}, h.webauthn), codes[2])

		// Clone detection on login and step-up emits passkey_cloned alert + client IP/UA audit.
		cloneWA := &iamtest.FakeWebAuthnProvider{
			RawCredentialID: []byte("pk-rot-1"),
			AssertionResult: domain.WebAuthnAssertionResult{CredentialID: []byte("pk-rot-1"), AssertedCounter: 3, NewSignCount: 3},
		}
		cloneSvc := buildRotated("", keyV2, nil, cloneWA)
		loginOpts, err := cloneSvc.BeginPasskeyLogin(ctx, "198.51.100.9")
		okResult(t, err)
		_, err = cloneSvc.FinishPasskeyLogin(ctx, loginOpts.ChallengeID, "{}", public.LoginClient{ClientIP: "198.51.100.9", UserAgent: "CloneUA/1.0"})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodePasskeyCloned)
		if !h.hasSecurityAlert(public.SecurityAlertPasskeyCloned) {
			t.Fatal("expected passkey_cloned alert")
		}
		stepOpts, err := cloneSvc.BeginPasskeyStepUp(ctx, actor)
		okResult(t, err)
		err = cloneSvc.FinishPasskeyStepUp(ctx, actor, stepOpts.ChallengeID, "{}", public.LoginClient{ClientIP: "203.0.113.42", UserAgent: "Mozilla/5.0 Chrome/130.0"})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodePasskeyCloned)
		hasCloneClient := slices.ContainsFunc(h.securityEvents(), func(evt domain.AuthSecurityEvent) bool {
			return evt.Action == shared.AuditPasskeyCloneDetected && evt.IPMasked == "203.0.113.0/24" && evt.UserAgentSummary != ""
		})
		if !hasCloneClient {
			t.Fatalf("FinishPasskeyStepUp clone audit dropped client IP/UA: %+v", h.securityEvents())
		}

		// Rate limit on RegenerateRecoveryCodes.
		h.fakeLimiter.SetAllow(false)
		_, err = h.factorSvc.RegenerateRecoveryCodes(ctx, actor)
		_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, "")
	})
}

func TestFactorLoginMFAPolicyAndRecoveryCodeCompletionPG(t *testing.T) {
	t.Parallel()

	t.Run("first_passkey_new_vs_legacy_second_key_totp_primary_login_and_cleanup", func(t *testing.T) {
		t.Parallel()
		wa := &iamtest.FakeWebAuthnProvider{
			RegistrationResult: domain.WebAuthnRegistrationResult{
				CredentialID: []byte("policy-pk-1"), PublicKey: []byte("pub-policy-1"),
				COSEAlgorithm: "ES256", AttestationType: "none",
			},
			RawCredentialID: []byte("policy-pk-1"),
			AssertionResult: domain.WebAuthnAssertionResult{
				CredentialID: []byte("policy-pk-1"), AssertedCounter: 1, NewSignCount: 1,
			},
		}
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t,
			withNow(now),
			withWebAuthn(wa),
			withMailer(),
			withTOTPKey(t, "login-mfa-policy-totp-key-32-chars!!"),
			withSettings(func(s *shared.CustomerSettings) {
				s.WebAuthnEnabled = true
				s.LocalPasswordEnabled = true
				s.OTPPepper = config.NewSecret("login-mfa-policy-otp-pepper-123456")
			}),
		)
		ctx := t.Context()
		const password = "correct horse battery staple"
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "policy-new@example.com", "policy-new@example.com"
		})
		h.seedPassword(user.ID, password)
		sess, _ := h.seedSession(user.ID)
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

		// 1. Account without strong factors always reports login_mfa_enabled=false despite DB default TRUE.
		st0, err := h.factorSvc.GetMFAStatus(ctx, actor)
		if err != nil || st0.LoginMFAEnabled || st0.PasskeyCount != 0 || st0.TOTPEnabled {
			t.Fatalf("GetMFAStatus(no strong factors) = (%+v, %v), want LoginMFAEnabled=false", st0, err)
		}

		// 2. New portal first passkey explicitly passes require_login_mfa=false -> quick sign-in mode.
		opts1, err := h.factorSvc.BeginPasskeyRegistration(ctx, actor)
		okResult(t, err)
		res1, err := h.factorSvc.FinishPasskeyRegistration(ctx, actor, opts1.ChallengeID, "Laptop", "{}", new(false))
		okResult(t, err)
		if len(res1.RecoveryCodes) != domain.DefaultRecoveryCodeCount {
			t.Fatalf("first passkey recovery codes = %d, want %d", len(res1.RecoveryCodes), domain.DefaultRecoveryCodeCount)
		}
		st1, err := h.factorSvc.GetMFAStatus(ctx, actor)
		if err != nil || st1.PasskeyCount != 1 || st1.LoginMFAEnabled {
			t.Fatalf("GetMFAStatus(after quick passkey) = (%+v, %v), want PasskeyCount=1 LoginMFAEnabled=false", st1, err)
		}

		// CheckPrimaryLoginMFA keeps HasStrongFactor()=true (for deferred OAuth links) while RequiredForLogin()=false.
		var gate factor.MFAGate
		okResult(t, h.appPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var gErr error
			gate, gErr = h.factorSvc.CheckPrimaryLoginMFA(txCtx, tx, user)
			return gErr
		}))
		if !gate.HasStrongFactor() || gate.RequiredForLogin() {
			t.Fatalf("CheckPrimaryLoginMFA(quick passkey) = (HasStrongFactor=%v, RequiredForLogin=%v), want (true, false)", gate.HasStrongFactor(), gate.RequiredForLogin())
		}

		// Password, Email OTP, and Magic Link sign-in bypass MFA and issue AAL1 with NO Step-Up.
		pwLogin, err := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
			Email: user.Email, Password: password, Client: public.LoginClient{ClientIP: "198.51.100.1"},
		})
		if err != nil || pwLogin.Outcome != public.AuthOutcomeAuthenticated || pwLogin.Session.AAL != shared.AAL1 || pwLogin.Session.StepUpVerifiedAt != nil {
			t.Fatalf("LoginWithPassword(login_mfa=false) = (%+v, %v), want AUTHENTICATED AAL1 without step-up", pwLogin, err)
		}
		otpID := h.seedOTPChallenge(user.EmailNormalized, "LOGIN", "123456", "")
		otpLogin, err := h.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
			ChallengeID: otpID, Code: "123456", ClientIP: "198.51.100.1",
		})
		if err != nil || otpLogin.Outcome != public.AuthOutcomeAuthenticated || otpLogin.Session.AAL != shared.AAL1 || otpLogin.Session.StepUpVerifiedAt != nil {
			t.Fatalf("VerifyEmailOTP(login_mfa=false) = (%+v, %v), want AUTHENTICATED AAL1 without step-up", otpLogin, err)
		}
		const magicTok = "mc_mlk_0123456789abcdefghijklmnopqrstuv"
		_ = h.seedOTPChallenge(user.EmailNormalized, "LOGIN", "654321", magicTok)
		magicLogin, err := h.identitySvc.VerifyEmailMagicLink(ctx, public.VerifyEmailMagicLinkInput{
			MagicToken: magicTok, ClientIP: "198.51.100.1",
		})
		if err != nil || magicLogin.Outcome != public.AuthOutcomeAuthenticated || magicLogin.Session.AAL != shared.AAL1 || magicLogin.Session.StepUpVerifiedAt != nil {
			t.Fatalf("VerifyEmailMagicLink(login_mfa=false) = (%+v, %v), want AUTHENTICATED AAL1 without step-up", magicLogin, err)
		}
		// Real Passkey UV login still mints AAL2 with fresh step-up.
		pkLoginOpts, err := h.factorSvc.BeginPasskeyLogin(ctx, "198.51.100.1")
		okResult(t, err)
		pkLogin, err := h.factorSvc.FinishPasskeyLogin(ctx, pkLoginOpts.ChallengeID, "{}", public.LoginClient{ClientIP: "198.51.100.1"})
		if err != nil || pkLogin.Outcome != public.AuthOutcomeAuthenticated || pkLogin.Session.AAL != shared.AAL2 || pkLogin.Session.StepUpVerifiedAt == nil {
			t.Fatalf("FinishPasskeyLogin = (%+v, %v), want AUTHENTICATED AAL2 with step-up", pkLogin, err)
		}

		// 3. Adding a second passkey NEVER alters existing require_login_mfa=false regardless of passed flag.
		wa.RegistrationResult.CredentialID = []byte("policy-pk-2")
		opts2, err := h.factorSvc.BeginPasskeyRegistration(ctx, actor)
		okResult(t, err)
		res2, err := h.factorSvc.FinishPasskeyRegistration(ctx, actor, opts2.ChallengeID, "Phone", "{}", new(true))
		okResult(t, err)
		st2, err := h.factorSvc.GetMFAStatus(ctx, actor)
		if err != nil || st2.PasskeyCount != 2 || st2.LoginMFAEnabled {
			t.Fatalf("GetMFAStatus(after 2nd passkey) = (%+v, %v), want PasskeyCount=2 LoginMFAEnabled=false", st2, err)
		}

		// 4. ConfirmTOTPEnrollment explicitly sets require_login_mfa=true; password/OTP now require MFA.
		totpEnroll, err := h.factorSvc.BeginTOTPEnrollment(ctx, actor)
		okResult(t, err)
		totpCode, err := totp.GenerateCode(totpEnroll.SecretBase32, now)
		okResult(t, err)
		_, err = h.factorSvc.ConfirmTOTPEnrollment(ctx, actor, totpCode)
		okResult(t, err)
		st3, err := h.factorSvc.GetMFAStatus(ctx, actor)
		if err != nil || !st3.TOTPEnabled || !st3.LoginMFAEnabled {
			t.Fatalf("GetMFAStatus(after TOTP) = (%+v, %v), want TOTPEnabled=true LoginMFAEnabled=true", st3, err)
		}
		pwMFA, err := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
			Email: user.Email, Password: password, Client: public.LoginClient{ClientIP: "198.51.100.1"},
		})
		if err != nil || pwMFA.Outcome != public.AuthOutcomeMFARequired {
			t.Fatalf("LoginWithPassword(after TOTP) = (%+v, %v), want MFA_REQUIRED", pwMFA, err)
		}

		// 5. Adding a third passkey with require_login_mfa=false NEVER downgrades existing true setting.
		wa.RegistrationResult.CredentialID = []byte("policy-pk-3")
		opts3, err := h.factorSvc.BeginPasskeyRegistration(ctx, actor)
		okResult(t, err)
		res3, err := h.factorSvc.FinishPasskeyRegistration(ctx, actor, opts3.ChallengeID, "Backup", "{}", new(false))
		okResult(t, err)
		st4, err := h.factorSvc.GetMFAStatus(ctx, actor)
		if err != nil || !st4.LoginMFAEnabled {
			t.Fatalf("GetMFAStatus(after 3rd passkey) = (%+v, %v), want LoginMFAEnabled=true", st4, err)
		}

		// 6. SetLoginMFA(false) disables login MFA without deleting factors/codes and audits iam.login_mfa.disable.
		disCodes, err := h.factorSvc.SetLoginMFA(ctx, actor, false)
		if err != nil || len(disCodes) != 0 {
			t.Fatalf("SetLoginMFA(false) = (%v, %v)", disCodes, err)
		}
		if !h.hasSecurityAudit(shared.AuditLoginMFADisable) {
			t.Fatal("expected iam.login_mfa.disable audit event")
		}
		// TOTP remains usable for Step-Up even with login_mfa_enabled=false; password Step-Up remains blocked.
		h.advance(30 * time.Second)
		freshTOTP, err := totp.GenerateCode(totpEnroll.SecretBase32, h.currentNow())
		okResult(t, err)
		okResult(t, h.factorSvc.VerifyStepUp(ctx, actor, public.StepUpProof{TOTPCode: freshTOTP}))
		err = h.factorSvc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)

		// 7. Temporary WebAuthn disable during DisableTOTP does NOT wipe require_login_mfa while persistent passkeys remain.
		noWASettings := h.settings
		noWASettings.WebAuthnEnabled = false
		noWASessions := shared.NewSessionHelper(h.appPool, nil, h.store, h.security, h.mailer, h.rates, h.clock, noWASettings)
		noWASvc := factor.New(factor.Deps{
			Store: h.store, Ceremonies: h.ceremonies, WebAuthn: nil,
			Sessions: noWASessions, Security: h.security, Rates: h.rates, Clock: h.clock, Settings: noWASettings,
		})
		okResult(t, noWASvc.DisableTOTP(ctx, actor))
		// Once WebAuthn is enabled again, persisted passkeys still have require_login_mfa=false.
		stAfterTOTPDisable, err := h.factorSvc.GetMFAStatus(ctx, actor)
		if err != nil || stAfterTOTPDisable.TOTPEnabled || stAfterTOTPDisable.PasskeyCount != 3 || stAfterTOTPDisable.LoginMFAEnabled {
			t.Fatalf("GetMFAStatus(after DisableTOTP with persisted passkeys) = (%+v, %v), want PasskeyCount=3 LoginMFAEnabled=false", stAfterTOTPDisable, err)
		}

		// 8. Removing the last persistent passkey resets require_login_mfa back to safe default TRUE.
		okResult(t, h.factorSvc.DeletePasskey(ctx, actor, res3.Passkey.ID))
		okResult(t, h.factorSvc.DeletePasskey(ctx, actor, res2.Passkey.ID))
		okResult(t, h.factorSvc.DeletePasskey(ctx, actor, res1.Passkey.ID))
		var rawAfterDelete store.MFAStatus
		okResult(t, h.appPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var getErr error
			rawAfterDelete, getErr = h.store.GetMFAStatus(txCtx, tx, user.ID)
			return getErr
		}))
		if !rawAfterDelete.RequireLoginMFA || rawAfterDelete.RecoveryCodesRemaining != 0 {
			t.Fatalf("store.GetMFAStatus(after removing last persistent passkey) = %+v, want RequireLoginMFA=true RecoveryCodesRemaining=0", rawAfterDelete)
		}

		// 9. Legacy client omitting require_login_mfa on first passkey preserves TRUE; ResetUserMFATx also resets to TRUE.
		wa.RegistrationResult.CredentialID = []byte("policy-pk-legacy")
		optsLegacy, err := h.factorSvc.BeginPasskeyRegistration(ctx, actor)
		okResult(t, err)
		_, err = h.factorSvc.FinishPasskeyRegistration(ctx, actor, optsLegacy.ChallengeID, "Legacy", "{}", nil)
		okResult(t, err)
		stLegacy, err := h.factorSvc.GetMFAStatus(ctx, actor)
		if err != nil || !stLegacy.LoginMFAEnabled {
			t.Fatalf("GetMFAStatus(legacy first passkey) = (%+v, %v), want LoginMFAEnabled=true", stLegacy, err)
		}
		_, err = h.factorSvc.SetLoginMFA(ctx, actor, false)
		okResult(t, err)
		okResult(t, h.appPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			_, resetErr := h.dirSvc.ResetUserMFATx(txCtx, tx, user.ID, h.currentNow())
			return resetErr
		}))
		var rawAfterReset store.MFAStatus
		okResult(t, h.appPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var getErr error
			rawAfterReset, getErr = h.store.GetMFAStatus(txCtx, tx, user.ID)
			return getErr
		}))
		if !rawAfterReset.RequireLoginMFA {
			t.Fatalf("ResetUserMFATx did not reset require_login_mfa to TRUE: %+v", rawAfterReset)
		}
	})

	t.Run("set_login_mfa_guards_and_recovery_code_minting", func(t *testing.T) {
		t.Parallel()
		wa := &iamtest.FakeWebAuthnProvider{}
		now := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t, withNow(now), withWebAuthn(wa), withSettings(func(s *shared.CustomerSettings) {
			s.WebAuthnEnabled = true
			s.OTPPepper = config.NewSecret("set-login-mfa-guards-pepper-123456")
		}))
		ctx := t.Context()
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "policy-guards@example.com", "policy-guards@example.com"
		})
		sess, _ := h.seedSession(user.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })
		actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

		// 1. No strong factors -> generic KindPrecondition (never misleading CodeTOTPNotEnabled).
		_, err := h.factorSvc.SetLoginMFA(ctx, actor, true)
		preErr := apperrtest.RequireError(t, err, apperr.KindPrecondition, "")
		if preErr.Code == public.CodeTOTPNotEnabled || apperr.Resolve(err, "", "").Code != apperr.KindPrecondition.String() {
			t.Fatalf("SetLoginMFA(no strong factors) code=%q resolved=%q", preErr.Code, apperr.Resolve(err, "", "").Code)
		}

		// 2. Passkey enrolled while WebAuthn disabled -> no usable strong factor -> KindPrecondition & LoginMFAEnabled=false.
		h.seedPasskey(domain.Passkey{UserID: user.ID, CredentialID: []byte("guard-pk-1")})
		noWASvc := factor.New(factor.Deps{
			Store: h.store, Ceremonies: h.ceremonies, WebAuthn: nil,
			Sessions: h.sessions, Security: h.security, Rates: h.rates, Clock: h.clock, Settings: h.settings,
		})
		stNoWA, err := noWASvc.GetMFAStatus(ctx, actor)
		if err != nil || stNoWA.LoginMFAEnabled || stNoWA.LoginRecoveryExpiresAt != nil {
			t.Fatalf("GetMFAStatus(WebAuthn disabled) = (%+v, %v), want LoginMFAEnabled=false LoginRecoveryExpiresAt=nil", stNoWA, err)
		}
		_, err = noWASvc.SetLoginMFA(ctx, actor, false)
		preNoWA := apperrtest.RequireError(t, err, apperr.KindPrecondition, "")
		if preNoWA.Code == public.CodeTOTPNotEnabled || apperr.Resolve(err, "", "").Code != apperr.KindPrecondition.String() {
			t.Fatalf("SetLoginMFA(WebAuthn disabled) code=%q resolved=%q", preNoWA.Code, apperr.Resolve(err, "", "").Code)
		}

		// 3. AAL1 step-up or expired step-up cannot toggle SetLoginMFA.
		sess.AAL = shared.AAL1
		sess.StepUpVerifiedAt = &now
		h.updateSessionRow(sess)
		_, err = h.factorSvc.SetLoginMFA(ctx, actor, false)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)

		sess.AAL = shared.AAL2
		sess.StepUpVerifiedAt = new(now.Add(-10 * time.Minute))
		h.updateSessionRow(sess)
		_, err = h.factorSvc.SetLoginMFA(ctx, actor, false)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)

		// 4. Fresh AAL2 step-up disables then re-enables; enabling with 0 unused recovery codes mints 10 new codes.
		sess.StepUpVerifiedAt = &now
		h.updateSessionRow(sess)
		_, err = h.factorSvc.SetLoginMFA(ctx, actor, false)
		okResult(t, err)
		minted, err := h.factorSvc.SetLoginMFA(ctx, actor, true)
		if err != nil || len(minted) != domain.DefaultRecoveryCodeCount {
			t.Fatalf("SetLoginMFA(true with 0 codes) = (%d codes, %v), want %d", len(minted), err, domain.DefaultRecoveryCodeCount)
		}
		if !h.hasSecurityAudit(shared.AuditLoginMFAEnable) {
			t.Fatal("expected iam.login_mfa.enable audit event")
		}
		// Idempotent SetLoginMFA(true) returns nil without reissuing codes or recording duplicate audits.
		beforeCount := len(h.securityEvents())
		dupCodes, err := h.factorSvc.SetLoginMFA(ctx, actor, true)
		if err != nil || len(dupCodes) != 0 || len(h.securityEvents()) != beforeCount {
			t.Fatalf("idempotent SetLoginMFA(true) = (%v, %v, events=%d->%d)", dupCodes, err, beforeCount, len(h.securityEvents()))
		}
	})

	t.Run("complete_login_mfa_with_recovery_code_freshness_replay_and_old_device", func(t *testing.T) {
		t.Parallel()
		wa := &iamtest.FakeWebAuthnProvider{}
		now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t, withNow(now), withWebAuthn(wa), withSettings(func(s *shared.CustomerSettings) {
			s.WebAuthnEnabled = true
			s.FactorChallengeTTL = 5 * time.Minute
			s.OTPPepper = config.NewSecret("recovery-complete-pepper-123456789")
		}))
		ctx := t.Context()
		client := public.LoginClient{ClientIP: "198.51.100.44", UserAgent: "RecoveryBrowser/1.0"}
		user := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "recovery-complete@example.com", "recovery-complete@example.com"
		})
		// No strong factor -> GetMFAStatus reports nil deadline and redemption rejects with CodeMFAExpired.
		noFactorSess, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now; s.AAL = shared.AAL1; s.StepUpVerifiedAt = nil })
		noFactorActor := public.SessionActor{UserID: user.ID, SessionID: noFactorSess.ID}
		stNoFactor, err := h.factorSvc.GetMFAStatus(ctx, noFactorActor)
		if err != nil || stNoFactor.LoginRecoveryExpiresAt != nil {
			t.Fatalf("GetMFAStatus(no strong factor) = (%+v, %v), want LoginRecoveryExpiresAt=nil", stNoFactor, err)
		}
		_, err = h.factorSvc.CompleteLoginMFAWithRecoveryCode(ctx, noFactorActor, "AAAA-BBBB-CCCC-DDDD", client)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)

		// Strong factor with 0 remaining recovery codes -> nil deadline and CodeMFAExpired.
		h.seedPasskey(domain.Passkey{UserID: user.ID, CredentialID: []byte("rec-complete-pk")})
		stNoCodes, err := h.factorSvc.GetMFAStatus(ctx, noFactorActor)
		if err != nil || stNoCodes.LoginRecoveryExpiresAt != nil {
			t.Fatalf("GetMFAStatus(0 recovery codes) = (%+v, %v), want LoginRecoveryExpiresAt=nil", stNoCodes, err)
		}
		_, err = h.factorSvc.CompleteLoginMFAWithRecoveryCode(ctx, noFactorActor, "AAAA-BBBB-CCCC-DDDD", client)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)

		// Mint 10 recovery codes: fresh AAL1 session is eligible regardless of login MFA toggle (true or false).
		adminSess, _ := h.seedSession(user.ID, func(s *public.Session) { s.AAL = shared.AAL2; s.StepUpVerifiedAt = &now })
		codes, err := h.factorSvc.RegenerateRecoveryCodes(ctx, public.SessionActor{UserID: user.ID, SessionID: adminSess.ID})
		okResult(t, err)
		stWithMFAOn, err := h.factorSvc.GetMFAStatus(ctx, noFactorActor)
		wantOnExp := now.Add(5 * time.Minute)
		if err != nil || !stWithMFAOn.LoginMFAEnabled || stWithMFAOn.LoginRecoveryExpiresAt == nil || !stWithMFAOn.LoginRecoveryExpiresAt.Equal(wantOnExp) {
			t.Fatalf("GetMFAStatus(fresh AAL1, login_mfa=true) = (%+v, %v), want LoginRecoveryExpiresAt=%v", stWithMFAOn, err, wantOnExp)
		}
		_, err = h.factorSvc.SetLoginMFA(ctx, public.SessionActor{UserID: user.ID, SessionID: adminSess.ID}, false)
		okResult(t, err)

		// Short-lived fresh AAL1 session clamps LoginRecoveryExpiresAt to session.ExpiresAt.
		shortExp := now.Add(2 * time.Minute)
		shortSess, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.CreatedAt = now
			s.ExpiresAt = shortExp
			s.AAL = shared.AAL1
			s.StepUpVerifiedAt = nil
		})
		stShort, err := h.factorSvc.GetMFAStatus(ctx, public.SessionActor{UserID: user.ID, SessionID: shortSess.ID})
		if err != nil || stShort.LoginRecoveryExpiresAt == nil || !stShort.LoginRecoveryExpiresAt.Equal(shortExp) {
			t.Fatalf("GetMFAStatus(short session) = (%+v, %v), want LoginRecoveryExpiresAt=%v", stShort, err, shortExp)
		}

		// Old device session (CreatedAt older than FactorChallengeTTL) reports nil deadline and cannot use recovery code.
		oldSess, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.CreatedAt = now.Add(-10 * time.Minute)
			s.AAL = shared.AAL1
			s.StepUpVerifiedAt = nil
		})
		oldActor := public.SessionActor{UserID: user.ID, SessionID: oldSess.ID}
		stOld, err := h.factorSvc.GetMFAStatus(ctx, oldActor)
		if err != nil || stOld.LoginRecoveryExpiresAt != nil {
			t.Fatalf("GetMFAStatus(old session) = (%+v, %v), want LoginRecoveryExpiresAt=nil", stOld, err)
		}
		_, err = h.factorSvc.CompleteLoginMFAWithRecoveryCode(ctx, oldActor, codes[0], client)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)

		// Fresh AAL1 session that already has StepUpVerifiedAt set reports nil deadline and cannot use recovery code.
		steppedSess, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.CreatedAt = now
			s.AAL = shared.AAL1
			s.StepUpVerifiedAt = &now
		})
		steppedActor := public.SessionActor{UserID: user.ID, SessionID: steppedSess.ID}
		stStepped, err := h.factorSvc.GetMFAStatus(ctx, steppedActor)
		if err != nil || stStepped.LoginRecoveryExpiresAt != nil {
			t.Fatalf("GetMFAStatus(stepped AAL1) = (%+v, %v), want LoginRecoveryExpiresAt=nil", stStepped, err)
		}
		_, err = h.factorSvc.CompleteLoginMFAWithRecoveryCode(ctx, steppedActor, codes[0], client)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)

		// Fresh AAL1 session without StepUpVerifiedAt (with login_mfa=false): reports exact deadline;
		// wrong code records failure audit and leaves session AAL1.
		freshSess, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.CreatedAt = now.Add(-time.Minute)
			s.AAL = shared.AAL1
			s.StepUpVerifiedAt = nil
		})
		freshActor := public.SessionActor{UserID: user.ID, SessionID: freshSess.ID}
		stFresh, err := h.factorSvc.GetMFAStatus(ctx, freshActor)
		wantFreshExp := now.Add(4 * time.Minute)
		if err != nil || stFresh.LoginMFAEnabled || stFresh.LoginRecoveryExpiresAt == nil || !stFresh.LoginRecoveryExpiresAt.Equal(wantFreshExp) {
			t.Fatalf("GetMFAStatus(fresh AAL1, login_mfa=false) = (%+v, %v), want LoginRecoveryExpiresAt=%v", stFresh, err, wantFreshExp)
		}
		_, err = h.factorSvc.CompleteLoginMFAWithRecoveryCode(ctx, freshActor, "0000-0000-0000-0000", client)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAInvalid)
		if !h.hasSecurityAudit(shared.AuditMFAVerify) {
			t.Fatal("expected iam.mfa.verify failure audit on invalid recovery code")
		}
		if got := h.getSession(user.ID, freshSess.ID); got.AAL != shared.AAL1 || got.StepUpVerifiedAt != nil {
			t.Fatalf("failed recovery code mutated session: %+v", got)
		}

		// Valid recovery code consumes code atomically, upgrades session to AAL2+StepUpVerifiedAt=now,
		// clears LoginRecoveryExpiresAt on subsequent GetMFAStatus, and emits alert+audit.
		remaining, err := h.factorSvc.CompleteLoginMFAWithRecoveryCode(ctx, freshActor, codes[0], client)
		if err != nil || remaining != 9 {
			t.Fatalf("CompleteLoginMFAWithRecoveryCode(valid) = (%d, %v), want (9, nil)", remaining, err)
		}
		upgraded := h.getSession(user.ID, freshSess.ID)
		if upgraded.AAL != shared.AAL2 || upgraded.StepUpVerifiedAt == nil || !upgraded.StepUpVerifiedAt.Equal(now) {
			t.Fatalf("upgraded session = %+v, want AAL2 with StepUpVerifiedAt=%v", upgraded, now)
		}
		stAfterUpgrade, err := h.factorSvc.GetMFAStatus(ctx, freshActor)
		if err != nil || stAfterUpgrade.RecoveryCodesRemaining != 9 || stAfterUpgrade.LoginRecoveryExpiresAt != nil {
			t.Fatalf("GetMFAStatus(after recovery upgrade) = (%+v, %v), want remaining=9 LoginRecoveryExpiresAt=nil", stAfterUpgrade, err)
		}
		if !h.hasSecurityAlert(public.SecurityAlertRecoveryCodeUsed) || !h.hasSecurityAudit(shared.AuditRecoveryCodeConsume) {
			t.Fatal("expected SecurityAlertRecoveryCodeUsed and iam.recovery_code.consume audit")
		}

		// Replay on the same (now AAL2) session is rejected with CodeMFAExpired.
		_, err = h.factorSvc.CompleteLoginMFAWithRecoveryCode(ctx, freshActor, codes[1], client)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)

		// Replay of the already-consumed code on a brand-new fresh AAL1 session is rejected with CodeMFAInvalid.
		freshSess2, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.CreatedAt = now
			s.AAL = shared.AAL1
			s.StepUpVerifiedAt = nil
		})
		_, err = h.factorSvc.CompleteLoginMFAWithRecoveryCode(ctx, public.SessionActor{UserID: user.ID, SessionID: freshSess2.ID}, codes[0], client)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAInvalid)
	})
}
