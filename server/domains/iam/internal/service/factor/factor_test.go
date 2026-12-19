package factor_test

import (
	"context"
	"encoding/json/v2"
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
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type failingConsumeCeremonyStore struct {
	ports.CeremonyStore
	failConsume atomic.Bool
}

func TestUnifiedPasskeyMFARecoveryDeferredOAuthLinkAndRateLimit(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "passkey-only@example.com", "passkey-only@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})

	// Pure-Passkey user (no TOTP) to verify unified MFA, recovery codes, and deferred OAuth auto-link.
	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Passkeys.Seed(ports.Passkey{ID: uuid.NewV7(), UserID: user.ID})
	st.Sessions.Seed(sess)

	pub := &eventstest.FakePublisher{}
	limiter := redistest.NewFakeRateLimiter(true)
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		WebAuthnEnabled:    true,
		OTPPepper:          config.NewSecret("super-secret-pepper-for-tests-123456"),
		StepUpWindow:       5 * time.Minute,
		SessionTTL:         time.Hour,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 10})
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		WebAuthn:    &iamtest.FakeWebAuthnProvider{},
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		OTP:         st.OTP,
		Ceremonies:  st.Ceremonies,
		OAuth:       st.OAuth,
		Sessions:    sessions,
		Security:    security,
		Rates:       rates,
		Clock:       clock,
		Settings:    settings,
	})

	// 1. Pure-Passkey user can generate recovery codes (not blocked by a TOTP-only check).
	codes, err := svc.RegenerateRecoveryCodes(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID})
	if err != nil || len(codes) == 0 {
		t.Fatalf("pure-Passkey user RegenerateRecoveryCodes failed: len=%d err=%v", len(codes), err)
	}

	// 2. Pure-Passkey user is gated on primary login rather than silently bypassed, with deferred OAuth link merged into the MFA ticket outside PG.
	var gate factor.MFAGate
	if txErr := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var gateErr error
		gate, gateErr = svc.CheckPrimaryLoginMFA(txCtx, tx, user)
		return gateErr
	}); txErr != nil {
		t.Fatalf("CheckPrimaryLoginMFA failed: %v", txErr)
	}
	if !gate.Required() {
		t.Fatalf("expected pure-Passkey user to require MFA, got %+v", gate)
	}
	mfaRes, err := svc.IssueMFAChallenge(t.Context(), gate, "OAUTH", public.LoginClient{ClientIP: "198.51.100.1"}, &ports.PendingOAuthLink{
		UserID:        user.ID,
		Provider:      "google",
		Subject:       "sub-123",
		ProviderEmail: user.EmailNormalized,
		EmailVerified: true,
	})
	if err != nil || mfaRes.Outcome != public.AuthOutcomeMFARequired || mfaRes.MFATicket == "" {
		t.Fatalf("IssueMFAChallenge failed: res=%+v err=%v", mfaRes, err)
	}
	if len(st.OAuth.Links()) != 0 {
		t.Fatal("OAuth identity must not be persisted before MFA passes")
	}

	// 3. VerifyMFAChallenge using recovery code completes login, reports remaining recovery codes, AND persists the deferred OAuth link + emits alert!
	loginRes, err := svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:       mfaRes.MFATicket,
		RecoveryCode: codes[0],
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	if err != nil || loginRes.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("VerifyMFAChallenge with recovery code on pure-Passkey user failed: res=%+v err=%v", loginRes, err)
	}
	if !loginRes.UsedRecoveryCode || loginRes.RecoveryCodesRemaining != int32(len(codes)-1) {
		t.Fatalf("expected UsedRecoveryCode=true RecoveryCodesRemaining=%d, got (%v, %d)", len(codes)-1, loginRes.UsedRecoveryCode, loginRes.RecoveryCodesRemaining)
	}
	links := st.OAuth.Links()
	if len(links) != 1 || links[0].Subject != "sub-123" {
		t.Fatalf("expected deferred OAuth link to be persisted upon MFA pass, got %+v", links)
	}
	alertFound := false
	for _, env := range pub.Events {
		if env.Type == public.EventSecurityAlertV1 {
			if alert, ok := env.Data.(public.SecurityAlertV1); ok && alert.AlertKind == public.SecurityAlertOAuthLinked {
				alertFound = true
			}
		}
	}
	if !alertFound {
		t.Fatal("expected SecurityAlertOAuthLinked event after deferred OAuth link completed")
	}

	// 5. FinishPasskeyMFAChallenge enforces rate limit before opening a DB transaction.
	limiter.SetAllow(false)
	_, err = svc.FinishPasskeyMFAChallenge(t.Context(), "any", uuid.NewV4(), "{}", public.LoginClient{ClientIP: "198.51.100.2"})
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, "")
}

func TestFinishPasskeyRegistrationRecordsCOSEAlgorithmMetric(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "pqc-passkey@example.com", "pqc-passkey@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)
	st.Ceremonies.SetWebAuthnFallback(ports.WebAuthnChallenge{
		UserID:    new(user.ID.UUID()),
		ExpiresAt: now.Add(5 * time.Minute),
	})

	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	rec := metrics.New(prov.MeterProvider, nil)
	settings := shared.CustomerSettings{
		OTPPepper:          config.NewSecret("super-secret-pepper-for-tests-123456"),
		StepUpWindow:       5 * time.Minute,
		FirstFactorWindow:  15 * time.Minute,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, rec, clock)
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, settings)

	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		Ceremonies:  st.Ceremonies,
		WebAuthn: &iamtest.FakeWebAuthnProvider{RegistrationResult: ports.WebAuthnRegistrationResult{
			CredentialID:    []byte("cred-1"),
			PublicKey:       []byte("pk-1"),
			COSEAlgorithm:   "ML-DSA-87",
			AttestationType: "none",
		}},
		Sessions: sessions,
		Security: security,
		Metrics:  rec,
		Clock:    clock,
		Settings: settings,
	})

	if _, err := svc.FinishPasskeyRegistration(
		t.Context(),
		public.SessionActor{UserID: user.ID, SessionID: sess.ID},
		uuid.NewV4(),
		"YubiKey PQC",
		"{}",
	); err != nil {
		t.Fatalf("FinishPasskeyRegistration failed: %v", err)
	}

	if got := prov.CounterInt64(t, "iam.webauthn.credential.registrations", attribute.String("cose_alg", "ML-DSA-87")); got != 1 {
		t.Fatalf("iam.webauthn.credential.registrations{cose_alg=ML-DSA-87} = %d, want 1", got)
	}
}

func TestTOTPEnrollmentUsesKeyringAndSurvivesKeyRotation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "totp-rotate@example.com", "totp-rotate@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)

	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	limiter := redistest.NewFakeRateLimiter(true)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{AuthAction: 10})
	globalTx := &dbtest.FakeGlobalTransactor{}

	keyV1 := "0123456789abcdef0123456789abcdef-totp-v1"
	keyV2 := "fedcba9876543210fedcba9876543210-totp-v2"
	krV1, err := kcrypto.NewKeyringFromSecret("v1", keyV1, nil)
	if err != nil {
		t.Fatal(err)
	}
	krV2, err := kcrypto.NewKeyringFromSecret("v2", keyV2, map[string]string{"v1": keyV1})
	if err != nil {
		t.Fatal(err)
	}

	buildSvc := func(kr *kcrypto.Keyring) *factor.Service {
		settings := shared.CustomerSettings{
			OTPPepper:         config.NewSecret("super-secret-pepper-for-tests-123456"),
			TOTPIssuer:        "Memoh",
			TOTPKeyring:       kr,
			StepUpWindow:      5 * time.Minute,
			FirstFactorWindow: 15 * time.Minute,
		}
		security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
		sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)
		return factor.New(factor.Deps{
			Passkeys: st.Passkeys, MFA: st.MFA, SessionRepo: st.Sessions,
			Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
		})
	}

	// Enroll under v1 keyring.
	enrollSvc := buildSvc(krV1)
	enrolled, err := enrollSvc.BeginTOTPEnrollment(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID})
	if err != nil {
		t.Fatalf("BeginTOTPEnrollment failed: %v", err)
	}
	totpFac, _ := st.MFA.TOTP(user.ID)
	var env kcrypto.SealedEnvelope
	if unmarshalErr := json.Unmarshal(totpFac.SecretCiphertext, &env); unmarshalErr != nil || env.V != 1 || env.Kid != "v1" {
		t.Fatalf("expected stored TOTP ciphertext to be SealedEnvelope kid=v1, got env=%+v err=%v", env, unmarshalErr)
	}

	// Confirm enrollment after rotating service keyring to v2 (with v1 in PreviousTOTPKeys).
	code, err := totp.GenerateCode(enrolled.SecretBase32, now)
	if err != nil {
		t.Fatalf("totp.GenerateCode: %v", err)
	}
	rotatedSvc := buildSvc(krV2)
	// Before TOTP is verified and with Mailer == nil, email-only BeginStepUp fails cleanly with CodeEmailDeliveryUnavailable.
	_, stepUpErr := rotatedSvc.BeginStepUp(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}, "", "198.51.100.1")
	_ = apperrtest.RequireError(t, stepUpErr, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)

	codes, err := rotatedSvc.ConfirmTOTPEnrollment(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}, code)
	if err != nil || len(codes) == 0 {
		t.Fatalf("ConfirmTOTPEnrollment after key rotation failed: codes=%d err=%v", len(codes), err)
	}

	// Once TOTP is verified, BeginStepUp succeeds with strong methods even when Mailer == nil.
	opts, err := rotatedSvc.BeginStepUp(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}, "", "198.51.100.1")
	if err != nil || len(opts.Methods) != 1 || opts.Methods[0] != shared.MethodTOTP {
		t.Fatalf("BeginStepUp with TOTP and nil Mailer = (%+v, %v), want [totp]", opts, err)
	}
}

func TestMFAChallengeAttemptCapSingleUseConcurrencyAndRevocationWatermark(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	currentNow := now
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "mfa-hardened@example.com", "mfa-hardened@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Passkeys.Seed(ports.Passkey{ID: uuid.NewV7(), UserID: user.ID})
	st.Sessions.Seed(sess)

	pub := &eventstest.FakePublisher{}
	limiter := redistest.NewFakeRateLimiter(true)
	clock := shared.NewClock(func() time.Time { return currentNow })
	settings := shared.CustomerSettings{
		WebAuthnEnabled:    true,
		OTPPepper:          config.NewSecret("super-secret-pepper-for-tests-123456"),
		StepUpWindow:       5 * time.Minute,
		SessionTTL:         time.Hour,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 100, AuthAction: 100})
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		WebAuthn:    &iamtest.FakeWebAuthnProvider{},
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		Ceremonies:  st.Ceremonies,
		OAuth:       st.OAuth,
		Sessions:    sessions,
		Security:    security,
		Rates:       rates,
		Clock:       clock,
		Settings:    settings,
	})

	codes, err := svc.RegenerateRecoveryCodes(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID})
	if err != nil || len(codes) < 4 {
		t.Fatalf("RegenerateRecoveryCodes failed: len=%d err=%v", len(codes), err)
	}

	issueTicket := func() string {
		t.Helper()
		var gate factor.MFAGate
		if txErr := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var gErr error
			gate, gErr = svc.CheckPrimaryLoginMFA(txCtx, tx, user)
			return gErr
		}); txErr != nil {
			t.Fatalf("CheckPrimaryLoginMFA failed: %v", txErr)
		}
		res, iErr := svc.IssueMFAChallenge(t.Context(), gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
		if iErr != nil || res.MFATicket == "" {
			t.Fatalf("IssueMFAChallenge failed: res=%+v err=%v", res, iErr)
		}
		return res.MFATicket
	}

	// 1. Hard attempt cap: attempts 1-4 return CodeMFAInvalid and keep the ticket alive; attempt 5 exhausts
	// and deletes the ticket with CodeMFAExpired; a subsequent valid recovery code also fails with CodeMFAExpired.
	capTicket := issueTicket()
	capDigest := kcrypto.SHA256Sum(capTicket)
	for i := range 5 {
		_, verifyErr := svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
			Ticket:       capTicket,
			RecoveryCode: "AAAA-BBBB",
		}, public.LoginClient{ClientIP: "198.51.100.1"})
		wantCode := public.CodeMFAInvalid
		if i == 4 {
			wantCode = public.CodeMFAExpired
		}
		_ = apperrtest.RequireError(t, verifyErr, apperr.KindUnauthenticated, wantCode)
		if i < 4 && !st.Ceremonies.HasMFAChallenge(capDigest[:]) {
			t.Fatalf("ticket deleted prematurely on failed attempt %d", i+1)
		}
	}
	if st.Ceremonies.HasMFAChallenge(capDigest[:]) {
		t.Fatal("expected MFA ticket to be deleted after reaching maxAttempts")
	}
	_, err = svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:       capTicket,
		RecoveryCode: codes[0],
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)

	// 2. Concurrent single-use consumption: two distinct valid recovery codes racing on one ticket mint strictly 1 session.
	raceTicket := issueTicket()
	var (
		wg        sync.WaitGroup
		successes atomic.Int32
	)
	for idx := range 2 {
		wg.Add(1)
		go func(code string) {
			defer wg.Done()
			res, vErr := svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
				Ticket:       raceTicket,
				RecoveryCode: code,
			}, public.LoginClient{ClientIP: "198.51.100.1"})
			if vErr == nil && res.Outcome == public.AuthOutcomeAuthenticated {
				successes.Add(1)
			}
		}(codes[1+idx])
	}
	wg.Wait()
	if got := successes.Load(); got != 1 {
		t.Fatalf("concurrent MFA verification successes = %d, want strictly 1", got)
	}

	// 3. CredentialsRevokedAt watermark invalidates pre-existing MFA tickets with CodeMFAExpired and deletes them.
	wmTicket := issueTicket()
	wmDigest := kcrypto.SHA256Sum(wmTicket)
	if bumpErr := st.Users.BumpUserCredentialsRevokedAt(t.Context(), nil, user.ID, currentNow); bumpErr != nil {
		t.Fatalf("BumpUserCredentialsRevokedAt failed: %v", bumpErr)
	}
	_, err = svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:       wmTicket,
		RecoveryCode: codes[3],
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)
	if st.Ceremonies.HasMFAChallenge(wmDigest[:]) {
		t.Fatal("expected watermark-invalidated MFA ticket to be deleted")
	}
}

func TestMFAChallengePreservesTicketOnWrongMethodProbe(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	totpUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "totp-only@example.com", "totp-only@example.com"
	})
	totpSess := iamtest.NewTestSession(totpUser.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})
	passkeyUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "pk-only-probe@example.com", "pk-only-probe@example.com"
	})
	passkeySess := iamtest.NewTestSession(passkeyUser.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(totpUser, passkeyUser)
	st.Sessions.Seed(totpSess, passkeySess)
	st.Passkeys.Seed(ports.Passkey{ID: uuid.NewV7(), UserID: passkeyUser.ID})

	kr, err := kcrypto.NewKeyringFromSecret("v1", "0123456789abcdef0123456789abcdef-totp-probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		OTPPepper:          config.NewSecret("super-secret-pepper-for-tests-123456"),
		TOTPIssuer:         "Memoh",
		TOTPKeyring:        kr,
		StepUpWindow:       5 * time.Minute,
		FirstFactorWindow:  15 * time.Minute,
		SessionTTL:         time.Hour,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redistest.NewFakeRateLimiter(true), nil, shared.RateLimitSettings{PublicPerIP: 100, AuthAction: 100})
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		Ceremonies:  st.Ceremonies,
		OAuth:       st.OAuth,
		WebAuthn:    &iamtest.FakeWebAuthnProvider{},
		Sessions:    sessions,
		Security:    security,
		Rates:       rates,
		Clock:       clock,
		Settings:    settings,
	})

	// Enroll TOTP on totpUser and recovery codes on passkeyUser.
	enrolled, err := svc.BeginTOTPEnrollment(t.Context(), public.SessionActor{UserID: totpUser.ID, SessionID: totpSess.ID})
	if err != nil {
		t.Fatalf("BeginTOTPEnrollment failed: %v", err)
	}
	totpCode, err := totp.GenerateCode(enrolled.SecretBase32, now)
	if err != nil {
		t.Fatalf("totp.GenerateCode: %v", err)
	}
	if _, confErr := svc.ConfirmTOTPEnrollment(t.Context(), public.SessionActor{UserID: totpUser.ID, SessionID: totpSess.ID}, totpCode); confErr != nil {
		t.Fatalf("ConfirmTOTPEnrollment failed: %v", confErr)
	}
	pkRecoveryCodes, err := svc.RegenerateRecoveryCodes(t.Context(), public.SessionActor{UserID: passkeyUser.ID, SessionID: passkeySess.ID})
	if err != nil || len(pkRecoveryCodes) == 0 {
		t.Fatalf("RegenerateRecoveryCodes failed: len=%d err=%v", len(pkRecoveryCodes), err)
	}

	issueFor := func(u public.User) string {
		t.Helper()
		var gate factor.MFAGate
		if txErr := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var gErr error
			gate, gErr = svc.CheckPrimaryLoginMFA(txCtx, tx, u)
			return gErr
		}); txErr != nil {
			t.Fatalf("CheckPrimaryLoginMFA failed: %v", txErr)
		}
		res, iErr := svc.IssueMFAChallenge(t.Context(), gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
		if iErr != nil || res.MFATicket == "" {
			t.Fatalf("IssueMFAChallenge failed: res=%+v err=%v", res, iErr)
		}
		return res.MFATicket
	}

	// 1. TOTP-only user: read-only BeginPasskeyMFAChallenge probe must NOT delete the valid MFA ticket.
	totpTicket := issueFor(totpUser)
	totpDigest := kcrypto.SHA256Sum(totpTicket)
	_, err = svc.BeginPasskeyMFAChallenge(t.Context(), totpTicket, "198.51.100.1")
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAInvalid)
	if !st.Ceremonies.HasMFAChallenge(totpDigest[:]) {
		t.Fatal("BeginPasskeyMFAChallenge deleted TOTP-only user's valid MFA ticket")
	}
	// Advance clock by 30s so TOTP step differs from ConfirmTOTPEnrollment's consumed step.
	nextStepCode, err := totp.GenerateCode(enrolled.SecretBase32, now.Add(30*time.Second))
	if err != nil {
		t.Fatalf("totp.GenerateCode(nextStep): %v", err)
	}
	loginRes, err := svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:   totpTicket,
		TOTPCode: nextStepCode,
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	if err != nil || loginRes.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("expected TOTP verification to succeed after passkey probe, got (%+v, %v)", loginRes, err)
	}

	// 2. Passkey-only user: wrong-method TOTP code attempt must preserve ticket up to max attempts.
	pkTicket := issueFor(passkeyUser)
	pkDigest := kcrypto.SHA256Sum(pkTicket)
	_, err = svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:   pkTicket,
		TOTPCode: "123456",
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAInvalid)
	if !st.Ceremonies.HasMFAChallenge(pkDigest[:]) {
		t.Fatal("TOTP probe deleted passkey-only user's valid MFA ticket on attempt #1")
	}
	pkLoginRes, err := svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:       pkTicket,
		RecoveryCode: pkRecoveryCodes[0],
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	if err != nil || pkLoginRes.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("expected recovery code to succeed after TOTP mismatch denial, got (%+v, %v)", pkLoginRes, err)
	}
}

func TestPasskeyRegistrationAndStepUpRejectCrossSessionWithoutBurningChallenge(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "cross-sess-pk@example.com", "cross-sess-pk@example.com"
	})
	sessA := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})
	sessB := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sessA, sessB)

	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		OTPPepper:          config.NewSecret("super-secret-pepper-for-tests-123456"),
		StepUpWindow:       5 * time.Minute,
		FirstFactorWindow:  15 * time.Minute,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, settings)

	credID := []byte("cross-session-cred-1")
	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		Ceremonies:  st.Ceremonies,
		WebAuthn: &iamtest.FakeWebAuthnProvider{
			RegistrationResult: ports.WebAuthnRegistrationResult{
				CredentialID:    credID,
				PublicKey:       []byte("pk-cross-session"),
				COSEAlgorithm:   "ES256",
				AttestationType: "none",
			},
			AssertionResult: ports.WebAuthnAssertionResult{
				CredentialID:    credID,
				AssertedCounter: 1,
				NewSignCount:    1,
			},
		},
		Sessions: sessions,
		Security: security,
		Clock:    clock,
		Settings: settings,
	})

	actorA := public.SessionActor{UserID: user.ID, SessionID: sessA.ID}
	actorB := public.SessionActor{UserID: user.ID, SessionID: sessB.ID}

	// 1. Registration started by sessA: cross-session (sessB) & nil-session attempts fail WITHOUT burning sessA's challenge.
	regOpts, err := svc.BeginPasskeyRegistration(t.Context(), actorA)
	if err != nil {
		t.Fatalf("BeginPasskeyRegistration(sessA): %v", err)
	}
	_, err = svc.FinishPasskeyRegistration(t.Context(), actorB, regOpts.ChallengeID, "Cross", "{}")
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
	_, err = svc.FinishPasskeyRegistration(t.Context(), public.SessionActor{UserID: user.ID}, regOpts.ChallengeID, "NilSess", "{}")
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
	if _, finErr := svc.FinishPasskeyRegistration(t.Context(), actorA, regOpts.ChallengeID, "Primary", "{}"); finErr != nil {
		t.Fatalf("FinishPasskeyRegistration(sessA) after cross-session attempt failed: %v", finErr)
	}

	// 2. Step-up started by sessA: cross-session (sessB) & nil-session attempts fail WITHOUT burning sessA's challenge.
	stepOpts, err := svc.BeginPasskeyStepUp(t.Context(), actorA)
	if err != nil {
		t.Fatalf("BeginPasskeyStepUp(sessA): %v", err)
	}
	err = svc.FinishPasskeyStepUp(t.Context(), actorB, stepOpts.ChallengeID, "{}", public.LoginClient{})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
	err = svc.FinishPasskeyStepUp(t.Context(), public.SessionActor{UserID: user.ID}, stepOpts.ChallengeID, "{}", public.LoginClient{})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
	if finErr := svc.FinishPasskeyStepUp(t.Context(), actorA, stepOpts.ChallengeID, "{}", public.LoginClient{}); finErr != nil {
		t.Fatalf("FinishPasskeyStepUp(sessA) after cross-session attempt failed: %v", finErr)
	}
}

func (f *failingConsumeCeremonyStore) ConsumeMFAChallenge(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error) {
	if f.failConsume.Load() {
		return domain.MFAChallengeRecord{}, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "simulated ceremony store failure")
	}
	return f.CeremonyStore.ConsumeMFAChallenge(ctx, ticketDigest)
}

func TestVerifyMFAChallengeDoesNotBurnRecoveryCodeBeforeTicketConsume(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "mfa-atomic-recovery@example.com", "mfa-atomic-recovery@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)
	st.Passkeys.Seed(ports.Passkey{ID: uuid.NewV7(), UserID: user.ID})

	ceremonies := &failingConsumeCeremonyStore{CeremonyStore: st.Ceremonies}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		WebAuthnEnabled:    true,
		OTPPepper:          config.NewSecret("super-secret-pepper-for-tests-123456"),
		StepUpWindow:       5 * time.Minute,
		FirstFactorWindow:  15 * time.Minute,
		SessionTTL:         time.Hour,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redistest.NewFakeRateLimiter(true), nil, shared.RateLimitSettings{PublicPerIP: 100, AuthAction: 100})
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		WebAuthn:    &iamtest.FakeWebAuthnProvider{},
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		Ceremonies:  ceremonies,
		OAuth:       st.OAuth,
		Sessions:    sessions,
		Security:    security,
		Rates:       rates,
		Clock:       clock,
		Settings:    settings,
	})

	codes, err := svc.RegenerateRecoveryCodes(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID})
	if err != nil || len(codes) == 0 {
		t.Fatalf("RegenerateRecoveryCodes failed: len=%d err=%v", len(codes), err)
	}
	var gate factor.MFAGate
	if txErr := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var gErr error
		gate, gErr = svc.CheckPrimaryLoginMFA(txCtx, tx, user)
		return gErr
	}); txErr != nil {
		t.Fatalf("CheckPrimaryLoginMFA: %v", txErr)
	}
	issued, err := svc.IssueMFAChallenge(t.Context(), gate, "PASSWORD", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
	if err != nil || issued.MFATicket == "" {
		t.Fatalf("IssueMFAChallenge: %+v %v", issued, err)
	}

	// Simulate Redis failure during ConsumeMFAChallenge (after read-only proof precheck):
	// the recovery code MUST NOT be burned in PG.
	ceremonies.failConsume.Store(true)
	_, err = svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:       issued.MFATicket,
		RecoveryCode: codes[0],
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	_ = apperrtest.RequireError(t, err, apperr.KindDependency, public.CodeStoreFailed)

	countUnused := func() int {
		t.Helper()
		var n int
		if txErr := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			rows, listErr := st.MFA.ListUnusedRecoveryCodes(txCtx, tx, user.ID)
			if listErr != nil {
				return listErr
			}
			n = len(rows)
			return nil
		}); txErr != nil {
			t.Fatalf("ListUnusedRecoveryCodes: %v", txErr)
		}
		return n
	}
	if got := countUnused(); got != len(codes) {
		t.Fatalf("recovery code burned prematurely on ConsumeMFAChallenge failure: unused=%d want=%d", got, len(codes))
	}

	// Once Redis recovers, the exact same recovery code succeeds and consumes atomically with session creation.
	ceremonies.failConsume.Store(false)
	res, err := svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:       issued.MFATicket,
		RecoveryCode: codes[0],
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	if err != nil || res.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("retry VerifyMFAChallenge failed: res=%+v err=%v", res, err)
	}
	if got := countUnused(); got != len(codes)-1 {
		t.Fatalf("expected strictly 1 recovery code consumed, got unused=%d want=%d", got, len(codes)-1)
	}
}

func TestPasskeyRegistrationEnforcesPerUserCap(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "passkey-cap@example.com", "passkey-cap@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)
	for i := range 31 {
		st.Passkeys.Seed(ports.Passkey{
			ID:           uuid.NewV7(),
			Nickname:     "Key",
			CreatedAt:    now,
			UserID:       user.ID,
			CredentialID: []byte{byte(i + 1), 0xaa, 0xbb},
		})
	}

	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		OTPPepper:          config.NewSecret("super-secret-pepper-for-tests-123456"),
		StepUpWindow:       5 * time.Minute,
		FirstFactorWindow:  15 * time.Minute,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, settings)

	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		Ceremonies:  st.Ceremonies,
		WebAuthn: &iamtest.FakeWebAuthnProvider{
			RegistrationResult: ports.WebAuthnRegistrationResult{
				CredentialID:    []byte("passkey-32-cred"),
				PublicKey:       []byte("pk-32"),
				COSEAlgorithm:   "ES256",
				AttestationType: "none",
			},
		},
		Sessions: sessions,
		Security: security,
		Clock:    clock,
		Settings: settings,
	})
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	// Start two challenges while at 31 passkeys: completing the first reaches 32, and the second must be blocked on Finish as well as Begin.
	firstOpts, err := svc.BeginPasskeyRegistration(t.Context(), actor)
	if err != nil {
		t.Fatalf("BeginPasskeyRegistration #32 failed: %v", err)
	}
	secondOpts, err := svc.BeginPasskeyRegistration(t.Context(), actor)
	if err != nil {
		t.Fatalf("concurrent BeginPasskeyRegistration failed: %v", err)
	}
	if _, finErr := svc.FinishPasskeyRegistration(t.Context(), actor, firstOpts.ChallengeID, "Key 32", "{}"); finErr != nil {
		t.Fatalf("FinishPasskeyRegistration #32 failed: %v", finErr)
	}

	// At 32 passkeys, both BeginPasskeyRegistration and a racing FinishPasskeyRegistration fail with CodePasskeyLimitExceeded.
	_, err = svc.BeginPasskeyRegistration(t.Context(), actor)
	_ = apperrtest.RequireError(t, err, apperr.KindResourceExhausted, public.CodePasskeyLimitExceeded)

	_, err = svc.FinishPasskeyRegistration(t.Context(), actor, secondOpts.ChallengeID, "Key 33", "{}")
	_ = apperrtest.RequireError(t, err, apperr.KindResourceExhausted, public.CodePasskeyLimitExceeded)
}

func TestPasskeyRegistrationInitializesRecoveryCodesWithoutClobberingExisting(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "passkey-recovery@example.com", "passkey-recovery@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
	})
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)

	pub := &eventstest.FakePublisher{}
	limiter := redistest.NewFakeRateLimiter(true)
	clock := shared.NewClock(func() time.Time { return now })
	totpKey := "passkey-recovery-totp-key-minimum-32-chars!"
	kr, err := kcrypto.NewKeyringFromSecret("v1", totpKey, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret: %v", err)
	}
	settings := shared.CustomerSettings{
		TOTPIssuer:         "Memoh",
		TOTPEncryptionKey:  config.NewSecret(totpKey),
		TOTPKeyring:        kr,
		StepUpWindow:       5 * time.Minute,
		FirstFactorWindow:  15 * time.Minute,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 20, AuthAction: 20})
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	wa := &iamtest.FakeWebAuthnProvider{
		RegistrationResult: ports.WebAuthnRegistrationResult{
			CredentialID:    []byte("pk-recovery-1"),
			PublicKey:       []byte("pub-1"),
			COSEAlgorithm:   "ES256",
			AttestationType: "none",
		},
	}
	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		Ceremonies:  st.Ceremonies,
		WebAuthn:    wa,
		Sessions:    sessions,
		Security:    security,
		Rates:       rates,
		Clock:       clock,
		Settings:    settings,
	})

	// 1. First passkey enrollment initializes 10 one-time recovery codes atomically.
	opts1, err := svc.BeginPasskeyRegistration(t.Context(), actor)
	if err != nil {
		t.Fatalf("BeginPasskeyRegistration #1: %v", err)
	}
	res1, err := svc.FinishPasskeyRegistration(t.Context(), actor, opts1.ChallengeID, "Laptop", "{}")
	if err != nil {
		t.Fatalf("FinishPasskeyRegistration #1: %v", err)
	}
	if len(res1.RecoveryCodes) != domain.DefaultRecoveryCodeCount {
		t.Fatalf("first passkey RecoveryCodes len = %d, want %d", len(res1.RecoveryCodes), domain.DefaultRecoveryCodeCount)
	}

	// 2. Second passkey enrollment preserves existing unused recovery codes and returns none.
	wa.RegistrationResult.CredentialID = []byte("pk-recovery-2")
	opts2, err := svc.BeginPasskeyRegistration(t.Context(), actor)
	if err != nil {
		t.Fatalf("BeginPasskeyRegistration #2: %v", err)
	}
	res2, err := svc.FinishPasskeyRegistration(t.Context(), actor, opts2.ChallengeID, "Phone", "{}")
	if err != nil {
		t.Fatalf("FinishPasskeyRegistration #2: %v", err)
	}
	if len(res2.RecoveryCodes) != 0 {
		t.Fatalf("second passkey unexpectedly reissued %d recovery codes", len(res2.RecoveryCodes))
	}

	// 3. Subsequent TOTP enrollment also preserves the already-issued recovery codes instead of invalidating them.
	totpEnroll, err := svc.BeginTOTPEnrollment(t.Context(), actor)
	if err != nil {
		t.Fatalf("BeginTOTPEnrollment: %v", err)
	}
	totpCode, err := totp.GenerateCode(totpEnroll.SecretBase32, now)
	if err != nil {
		t.Fatalf("totp.GenerateCode: %v", err)
	}
	totpCodes, err := svc.ConfirmTOTPEnrollment(t.Context(), actor, totpCode)
	if err != nil {
		t.Fatalf("ConfirmTOTPEnrollment: %v", err)
	}
	if len(totpCodes) != 0 {
		t.Fatalf("ConfirmTOTPEnrollment unexpectedly replaced existing passkey recovery codes with %d new codes", len(totpCodes))
	}

	// 4. The original recovery code issued during passkey #1 still completes an MFA challenge.
	var gate factor.MFAGate
	if txErr := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var gateErr error
		gate, gateErr = svc.CheckPrimaryLoginMFA(txCtx, tx, user)
		return gateErr
	}); txErr != nil {
		t.Fatalf("CheckPrimaryLoginMFA: %v", txErr)
	}
	mfaRes, err := svc.IssueMFAChallenge(t.Context(), gate, "OAUTH", public.LoginClient{ClientIP: "198.51.100.1"}, nil)
	if err != nil || mfaRes.Outcome != public.AuthOutcomeMFARequired {
		t.Fatalf("IssueMFAChallenge = (%+v, %v), want MFA_REQUIRED", mfaRes, err)
	}
	verifyRes, err := svc.VerifyMFAChallenge(t.Context(), public.MFAProof{
		Ticket:       mfaRes.MFATicket,
		RecoveryCode: res1.RecoveryCodes[0],
	}, public.LoginClient{ClientIP: "198.51.100.1"})
	if err != nil || verifyRes.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("VerifyMFAChallenge with initial passkey recovery code = (%+v, %v), want AUTHENTICATED", verifyRes, err)
	}
}

func TestBeginPasskeyRegistrationFailsFastWithoutRecoveryCodePepper(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "no-pepper@example.com", "no-pepper@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
	})
	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)

	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		StepUpWindow:       5 * time.Minute,
		FirstFactorWindow:  15 * time.Minute,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, &eventstest.FakePublisher{}, nil, nil, clock)
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, settings)
	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		Ceremonies:  st.Ceremonies,
		WebAuthn:    &iamtest.FakeWebAuthnProvider{},
		Sessions:    sessions,
		Security:    security,
		Clock:       clock,
		Settings:    settings,
	})

	_, err := svc.BeginPasskeyRegistration(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
}

func TestBeginPasskeyLoginUsesScaledRateLimitForConditionalUI(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	st := iamtest.NewMemStore()
	limiter := redis.NewMemoryRateLimiterWithClock(func() time.Time { return now })
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		FactorChallengeTTL: 5 * time.Minute,
	}
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 2})
	svc := factor.New(factor.Deps{
		Ceremonies: st.Ceremonies,
		WebAuthn:   &iamtest.FakeWebAuthnProvider{},
		Rates:      rates,
		Clock:      clock,
		Settings:   settings,
	})

	// PublicPerIP=2 scales 4x to 8 for stateless BeginPasskeyLogin challenges.
	for i := range 8 {
		if _, err := svc.BeginPasskeyLogin(t.Context(), "198.51.100.77"); err != nil {
			t.Fatalf("BeginPasskeyLogin attempt %d failed unexpectedly: %v", i+1, err)
		}
	}
	_, err := svc.BeginPasskeyLogin(t.Context(), "198.51.100.77")
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)
}
