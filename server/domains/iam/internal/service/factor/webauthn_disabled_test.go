package factor_test

import (
	"context"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestDisabledWebAuthnNeverAdvertisesPasskeysAndKeepsRecoveryPathsOpen(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		LocalPasswordEnabled: true,
		PasswordMinLength:    12,
		PasswordMaxLength:    128,
		StepUpWindow:         5 * time.Minute,
		FirstFactorWindow:    15 * time.Minute,
		FactorChallengeTTL:   5 * time.Minute,
	}
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 30, PublicPerEmail: 5, AuthAction: 10, Invite: 30,
	})
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "disabled-webauthn@example.com", "disabled-webauthn@example.com"
	})
	st.Users.Seed(user)
	const password = "correct horse battery staple"
	hash, err := domain.HashPassword(password, 12, 128)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	st.Passwords.Seed(ports.UserPassword{UserID: user.ID, PasswordHash: hash, UpdatedAt: now})
	passkeyID := uuid.NewV7()
	st.Passkeys.Seed(ports.Passkey{ID: passkeyID, UserID: user.ID})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-30 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})
	st.Sessions.Seed(sess)
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	svc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		OTP: st.OTP, Ceremonies: st.Ceremonies, OAuth: st.OAuth,
		Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
	})
	ctx := t.Context()

	// Primary login is not gated on a passkey challenge that cannot run.
	var gate factor.MFAGate
	if txErr := globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var gateErr error
		gate, gateErr = svc.CheckPrimaryLoginMFA(txCtx, tx, user)
		return gateErr
	}); txErr != nil {
		t.Fatalf("CheckPrimaryLoginMFA failed: %v", txErr)
	}
	if gate.Required() {
		t.Fatalf("expected no MFA gate when only passkeys exist and WebAuthn is disabled, got %+v", gate)
	}

	// Step-up falls back to the local password instead of an unusable passkey.
	opts, err := svc.BeginStepUp(ctx, actor, "", "198.51.100.7")
	if err != nil || !slices.Equal(opts.Methods, []string{shared.MethodPassword}) {
		t.Fatalf("BeginStepUp = (%+v, %v), want [password]", opts, err)
	}

	// Every passkey ceremony reports a disabled method rather than an internal failure.
	_, err = svc.BeginPasskeyStepUp(ctx, actor)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
	_, err = svc.BeginPasskeyMFAChallenge(ctx, "mc_mfa_unused", "198.51.100.7")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
	_, err = svc.BeginPasskeyRegistration(ctx, actor)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
	_, err = svc.BeginPasskeyLogin(ctx, "198.51.100.7")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)

	// After a password step-up the customer can still remove the credential that no longer works.
	if err = svc.VerifyStepUp(ctx, actor, public.StepUpProof{Password: password}); err != nil {
		t.Fatalf("password VerifyStepUp failed: %v", err)
	}
	if err = svc.DeletePasskey(ctx, actor, passkeyID); err != nil {
		t.Fatalf("DeletePasskey with WebAuthn disabled failed: %v", err)
	}
	var keys []ports.Passkey
	err = globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var listErr error
		keys, listErr = st.Passkeys.ListPasskeys(txCtx, tx, user.ID)
		return listErr
	})
	if err != nil || len(keys) != 0 {
		t.Fatalf("expected passkey to be deleted, got keys=%d err=%v", len(keys), err)
	}
}

func TestLoadEnrolledFactorsCountsOnlyUsableLoginMethods(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	clock := shared.NewClock(func() time.Time { return now })
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "usable-methods@example.com", "usable-methods@example.com"
	})
	st.Users.Seed(user)
	st.Passkeys.Seed(ports.Passkey{ID: uuid.NewV7(), UserID: user.ID})
	for _, provider := range []string{"google", "retired"} {
		if err := st.OAuth.CreateOAuthIdentity(t.Context(), nil, ports.OAuthIdentity{
			ID: uuid.NewV7(), Provider: provider, UserID: user.ID, Subject: provider + "-sub",
		}); err != nil {
			t.Fatalf("CreateOAuthIdentity(%s) failed: %v", provider, err)
		}
	}
	providers, err := iamspi.NewIdentityProviderRegistry(&iamtest.StubIdentityProvider{
		ProviderName:  "google",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
	})
	if err != nil {
		t.Fatalf("NewIdentityProviderRegistry failed: %v", err)
	}

	load := func(settings shared.CustomerSettings) domain.EnrolledFactors {
		t.Helper()
		sessions := shared.NewSessionHelper(globalTx, st.Repositories(), nil, nil, nil, clock, settings)
		sessions.AttachIdentityProviders(providers)
		var out domain.EnrolledFactors
		if txErr := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var loadErr error
			out, loadErr = sessions.LoadEnrolledFactors(txCtx, tx, user)
			return loadErr
		}); txErr != nil {
			t.Fatalf("LoadEnrolledFactors failed: %v", txErr)
		}
		return out
	}

	disabled := load(shared.CustomerSettings{})
	if len(disabled.PasskeyIDs) != 0 {
		t.Fatalf("passkeys must not count as login methods while WebAuthn is disabled, got %v", disabled.PasskeyIDs)
	}
	if !slices.Equal(disabled.OAuthProviders, []string{"google"}) {
		t.Fatalf("only registered OAuth providers may count as login methods, got %v", disabled.OAuthProviders)
	}

	enabled := load(shared.CustomerSettings{WebAuthnEnabled: true})
	if len(enabled.PasskeyIDs) != 1 {
		t.Fatalf("expected the passkey to count once WebAuthn is enabled, got %v", enabled.PasskeyIDs)
	}
}

func TestFinishPasskeyRegistrationSurvivesStepUpExpiryAndHonorsRevocationWatermark(t *testing.T) {
	t.Parallel()

	currentNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return currentNow })
	settings := shared.CustomerSettings{
		WebAuthnEnabled:    true,
		OTPPepper:          config.NewSecret("super-secret-pepper-for-tests-123456"),
		StepUpWindow:       5 * time.Minute,
		FirstFactorWindow:  15 * time.Minute,
		FactorChallengeTTL: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, settings)

	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "finish-window@example.com", "finish-window@example.com"
	})
	st.Users.Seed(user)
	// Existing passkey requires an AAL2 step-up window to enroll a replacement passkey.
	st.Passkeys.Seed(ports.Passkey{ID: uuid.NewV7(), UserID: user.ID, CredentialID: []byte("old-cred")})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = currentNow.Add(-20 * time.Minute)
		s.ExpiresAt = currentNow.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = new(currentNow.Add(-4 * time.Minute))
	})
	st.Sessions.Seed(sess)
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	wa := &iamtest.FakeWebAuthnProvider{
		RegistrationResult: ports.WebAuthnRegistrationResult{
			CredentialID:    []byte("new-cred-1"),
			PublicKey:       []byte("pk-new-1"),
			COSEAlgorithm:   "ES256",
			AttestationType: "none",
		},
	}
	svc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, SessionRepo: st.Sessions, Ceremonies: st.Ceremonies,
		WebAuthn: wa, Sessions: sessions, Security: security, Clock: clock, Settings: settings,
	})
	ctx := t.Context()

	// Begin while step-up is still valid (4m old < 5m window), then finish after step-up expires (6m old)
	// while the 5m session-bound WebAuthn challenge is still unexpired (2m old).
	opts, err := svc.BeginPasskeyRegistration(ctx, actor)
	if err != nil {
		t.Fatalf("BeginPasskeyRegistration failed: %v", err)
	}
	currentNow = currentNow.Add(2 * time.Minute)
	if _, err = svc.FinishPasskeyRegistration(ctx, actor, opts.ChallengeID, "Replacement Key", "{}"); err != nil {
		t.Fatalf("FinishPasskeyRegistration failed after step-up window lapsed mid-ceremony: %v", err)
	}

	// CredentialsRevokedAt bumped after Begin must still reject FinishPasskeyRegistration.
	wa.RegistrationResult.CredentialID = []byte("new-cred-2")
	opts2, err := svc.BeginPasskeyRegistration(ctx, actor)
	if err != nil {
		t.Fatalf("second BeginPasskeyRegistration failed: %v", err)
	}
	if bumpErr := st.Users.BumpUserCredentialsRevokedAt(ctx, nil, user.ID, currentNow); bumpErr != nil {
		t.Fatalf("BumpUserCredentialsRevokedAt failed: %v", bumpErr)
	}
	currentNow = currentNow.Add(time.Second)
	_, err = svc.FinishPasskeyRegistration(ctx, actor, opts2.ChallengeID, "Stale Key", "{}")
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
}
