package factor_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestRecoveryCodesSurvivePepperToggleAndKeyRotationAndEmitAlerts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	limiter := redistest.NewFakeRateLimiter(true)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 100, AuthAction: 100})

	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "pepper-rotate@example.com", "pepper-rotate@example.com"
	})
	st.Users.Seed(user)
	st.Passkeys.Seed(ports.Passkey{ID: uuid.NewV7(), UserID: user.ID, CredentialID: []byte("pk-rot-1"), SignCount: 5})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})
	st.Sessions.Seed(sess)

	keyV1 := strings.Repeat("a", 32)
	keyV2 := strings.Repeat("b", 32)
	buildSvc := func(otpPepper, activeTOTPKey string, prevKeys []config.Secret, wa ports.WebAuthnProvider) *factor.Service {
		settings := shared.CustomerSettings{
			WebAuthnEnabled:    true,
			OTPPepper:          config.NewSecret(otpPepper),
			TOTPEncryptionKey:  config.NewSecret(activeTOTPKey),
			PreviousTOTPKeys:   prevKeys,
			StepUpWindow:       5 * time.Minute,
			SessionTTL:         time.Hour,
			FactorChallengeTTL: 5 * time.Minute,
		}
		security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
		sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)
		return factor.New(factor.Deps{
			Passkeys: st.Passkeys, MFA: st.MFA, SessionRepo: st.Sessions, Ceremonies: st.Ceremonies,
			WebAuthn: wa, Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
		})
	}

	ctx := t.Context()
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	// 1. Mint codes on a mailerless deployment (only totp_encryption_key=keyV1).
	svcV1 := buildSvc("", keyV1, nil, &iamtest.FakeWebAuthnProvider{})
	codes, err := svcV1.RegenerateRecoveryCodes(ctx, actor)
	if err != nil || len(codes) < 3 {
		t.Fatalf("RegenerateRecoveryCodes failed: len=%d err=%v", len(codes), err)
	}
	if !hasSecurityAlert(pub.Events, public.SecurityAlertRecoveryCodeRegenerated) {
		t.Fatal("expected recovery_code_regenerated security alert")
	}
	if !hasSecurityAudit(st.SecurityEvents.Events(), shared.AuditRecoveryCodeRegenerate) {
		t.Fatal("expected iam.recovery_code.regenerate audit event")
	}

	redeemWith := func(svc *factor.Service, code string) {
		t.Helper()
		var gate factor.MFAGate
		if txErr := globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var gErr error
			gate, gErr = svc.CheckPrimaryLoginMFA(txCtx, tx, user)
			return gErr
		}); txErr != nil || !gate.Required() {
			t.Fatalf("CheckPrimaryLoginMFA failed: gate=%+v err=%v", gate, txErr)
		}
		mfaRes, iErr := svc.IssueMFAChallenge(ctx, gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
		if iErr != nil {
			t.Fatalf("IssueMFAChallenge failed: %v", iErr)
		}
		res, vErr := svc.VerifyMFAChallenge(ctx, public.MFAProof{
			Ticket: mfaRes.MFATicket, RecoveryCode: code,
		}, public.LoginClient{ClientIP: "198.51.100.1", UserAgent: "TestBrowser/1.0"})
		if vErr != nil || res.Outcome != public.AuthOutcomeAuthenticated || !res.UsedRecoveryCode {
			t.Fatalf("VerifyMFAChallenge(%s) = (%+v, %v)", code, res, vErr)
		}
	}

	// 2. Enabling SMTP (adding otp_pepper) must not break existing recovery codes.
	svcWithSMTP := buildSvc("new-smtp-otp-pepper-1234567890", keyV1, nil, &iamtest.FakeWebAuthnProvider{})
	redeemWith(svcWithSMTP, codes[0])
	if !hasSecurityAlert(pub.Events, public.SecurityAlertRecoveryCodeUsed) {
		t.Fatal("expected recovery_code_used security alert")
	}
	if !hasSecurityAudit(st.SecurityEvents.Events(), shared.AuditRecoveryCodeConsume) {
		t.Fatal("expected iam.recovery_code.consume audit event")
	}

	// 3. Rotating totp_encryption_key -> keyV2 with previous_totp_keys=[keyV1] preserves existing codes.
	svcRotated := buildSvc("", keyV2, []config.Secret{config.NewSecret(keyV1)}, &iamtest.FakeWebAuthnProvider{})
	redeemWith(svcRotated, codes[1])

	// 4. Both otp_pepper added AND totp_encryption_key rotated still matches keyV1 codes.
	svcBoth := buildSvc("new-smtp-otp-pepper-1234567890", keyV2, []config.Secret{config.NewSecret(keyV1)}, &iamtest.FakeWebAuthnProvider{})
	redeemWith(svcBoth, codes[2])

	// 5. Passkey clone detection emits passkey_cloned security alert alongside AuditPasskeyCloneDetected.
	cloneWA := &iamtest.FakeWebAuthnProvider{
		RawCredentialID: []byte("pk-rot-1"),
		AssertionResult: ports.WebAuthnAssertionResult{
			CredentialID:    []byte("pk-rot-1"),
			AssertedCounter: 3, // <= stored SignCount(5) on non-synced key
			NewSignCount:    3,
		},
	}
	cloneSvc := buildSvc("", keyV2, nil, cloneWA)
	loginOpts, err := cloneSvc.BeginPasskeyLogin(ctx, "198.51.100.9")
	if err != nil {
		t.Fatalf("BeginPasskeyLogin failed: %v", err)
	}
	_, err = cloneSvc.FinishPasskeyLogin(ctx, loginOpts.ChallengeID, "{}", public.LoginClient{ClientIP: "198.51.100.9", UserAgent: "CloneUA/1.0"})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodePasskeyCloned)
	if !hasSecurityAlert(pub.Events, public.SecurityAlertPasskeyCloned) {
		t.Fatal("expected passkey_cloned security alert on clone detection")
	}

	// 6. RegenerateRecoveryCodes enforces per-user rate limit.
	limiter.SetAllow(false)
	_, err = svcV1.RegenerateRecoveryCodes(ctx, actor)
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, "")
}

func hasSecurityAlert(envs []events.Envelope, kind public.SecurityAlertKind) bool {
	return slices.ContainsFunc(envs, func(env events.Envelope) bool {
		alert, ok := env.Data.(public.SecurityAlertV1)
		return env.Type == public.EventSecurityAlertV1 && ok && alert.AlertKind == kind
	})
}

func hasSecurityAudit(evts []ports.AuthSecurityEvent, action string) bool {
	return slices.ContainsFunc(evts, func(evt ports.AuthSecurityEvent) bool {
		return evt.Action == action
	})
}

func TestBackendFactorHygieneDisablePendingTOTPStatusMaskingAndFailureAudits(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	rates := shared.NewRateGuard(redistest.NewFakeRateLimiter(true), nil, shared.RateLimitSettings{PublicPerIP: 100, AuthAction: 100})

	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "hygiene@example.com", "hygiene@example.com"
	})
	st.Users.Seed(user)
	st.Passwords.Seed(ports.UserPassword{UserID: user.ID, PasswordHash: "$argon2id$v=19$m=65536,t=3,p=1$c2FsdHNhbHRzYWx0c2FsdA$hash", UpdatedAt: now})
	st.Passkeys.Seed(ports.Passkey{ID: uuid.NewV7(), UserID: user.ID, CredentialID: []byte("pk-stepup-clone"), SignCount: 9})
	// Pending (unverified) TOTP row must NOT emit SecurityAlertTOTPDisabled when DisableTOTP is called.
	st.MFA.SeedTOTP(ports.TOTPFactor{UserID: user.ID, SecretCiphertext: []byte("pending"), VerifiedAt: nil})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
		s.IPMasked = "198.51.100.0"
		s.UserAgentSummary = "TestAgent"
	})
	st.Sessions.Seed(sess)
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	settings := shared.CustomerSettings{
		LocalPasswordEnabled: false,
		WebAuthnEnabled:      true,
		OTPPepper:            config.NewSecret("hygiene-otp-pepper-1234567890"),
		StepUpWindow:         5 * time.Minute,
		SessionTTL:           time.Hour,
		FactorChallengeTTL:   5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)
	wa := &iamtest.FakeWebAuthnProvider{
		AssertionResult: ports.WebAuthnAssertionResult{
			CredentialID:    []byte("pk-stepup-clone"),
			AssertedCounter: 4, // <= SignCount(9) triggers clone detection
			NewSignCount:    4,
		},
	}
	svc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		Ceremonies: st.Ceremonies, WebAuthn: wa, Sessions: sessions, Security: security,
		Rates: rates, Clock: clock, Settings: settings,
	})
	ctx := t.Context()

	// 1. GetMFAStatus masks HasPassword=false when LocalPasswordEnabled is false.
	status, err := svc.GetMFAStatus(ctx, actor)
	if err != nil || status.HasPassword {
		t.Fatalf("GetMFAStatus with local password disabled = (%+v, %v), want HasPassword=false", status, err)
	}

	// 2. DisableTOTP on an unverified pending row emits zero disable audit/alert and leaves the pending row alone.
	if err = svc.DisableTOTP(ctx, actor); err != nil {
		t.Fatalf("DisableTOTP(pending) failed: %v", err)
	}
	if hasSecurityAlert(pub.Events, public.SecurityAlertTOTPDisabled) || hasSecurityAudit(st.SecurityEvents.Events(), shared.AuditTOTPDisable) {
		t.Fatal("DisableTOTP on unverified pending TOTP row falsely emitted disable alert/audit")
	}

	// 3. Failed Step-Up TOTP writes a failure security event.
	err = svc.VerifyStepUp(ctx, actor, public.StepUpProof{TOTPCode: "000000"})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)
	failedStepUp := slices.ContainsFunc(st.SecurityEvents.Events(), func(evt ports.AuthSecurityEvent) bool {
		return evt.Action == shared.AuditStepUpVerify && evt.Outcome == shared.SecurityOutcomeFailure
	})
	if !failedStepUp {
		t.Fatal("expected failed VerifyStepUp to record iam.step_up.verify failure security event")
	}

	// 4. FinishPasskeyStepUp forwards client IP and User-Agent into AuditPasskeyCloneDetected.
	stepOpts, err := svc.BeginPasskeyStepUp(ctx, actor)
	if err != nil {
		t.Fatalf("BeginPasskeyStepUp failed: %v", err)
	}
	err = svc.FinishPasskeyStepUp(ctx, actor, stepOpts.ChallengeID, "{}", public.LoginClient{
		ClientIP:  "203.0.113.42",
		UserAgent: "Mozilla/5.0 Chrome/130.0",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodePasskeyCloned)
	hasCloneClient := slices.ContainsFunc(st.SecurityEvents.Events(), func(evt ports.AuthSecurityEvent) bool {
		return evt.Action == shared.AuditPasskeyCloneDetected && evt.IPMasked != "" && evt.UserAgentSummary != ""
	})
	if !hasCloneClient {
		t.Fatalf("FinishPasskeyStepUp clone audit dropped client IP/UA: %+v", st.SecurityEvents.Events())
	}
}
