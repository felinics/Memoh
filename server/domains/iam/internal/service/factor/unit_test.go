package factor_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestBeginPasskeyLoginUsesScaledRateLimitForConditionalUI(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	nowFn := func() time.Time { return now }
	ceremonies := store.NewCeremonyStore(redis.NewEphemeralStore(nil, redis.WithEphemeralClock(nowFn)), nowFn)
	limiter := redis.NewMemoryRateLimiterWithClock(nowFn)
	clock := shared.NewClock(nowFn)
	settings := shared.CustomerSettings{
		FactorChallengeTTL: 5 * time.Minute,
	}
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 2})
	svc := factor.New(factor.Deps{
		Ceremonies: ceremonies,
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

func TestFactorPreDBGuardsForDisabledWebAuthnPasswordAndProofShape(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	svc := factor.New(factor.Deps{
		Clock:    shared.NewClock(func() time.Time { return now }),
		Settings: shared.CustomerSettings{LocalPasswordEnabled: false},
	})
	actor := public.SessionActor{UserID: public.NewUserID(), SessionID: uuid.NewV4()}

	// Disabled WebAuthn rejects all passkey ceremonies before touching PostgreSQL.
	_, err := svc.BeginPasskeyLogin(t.Context(), "198.51.100.1")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
	_, err = svc.BeginPasskeyRegistration(t.Context(), actor)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
	_, err = svc.BeginPasskeyStepUp(t.Context(), actor)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
	_, err = svc.BeginPasskeyMFAChallenge(t.Context(), "mc_mfa_dummy", "198.51.100.1")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)

	// StepUpProof validation rejects empty and mutually-exclusive proofs before touching DB.
	err = svc.VerifyStepUp(t.Context(), actor, public.StepUpProof{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	err = svc.VerifyStepUp(t.Context(), actor, public.StepUpProof{Password: "pw", TOTPCode: "123456"})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// Disabled local password rejects password step-up before touching DB.
	err = svc.VerifyStepUp(t.Context(), actor, public.StepUpProof{Password: "pw"})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
}

func TestMFAGateHasStrongFactorAndRequiredForLogin(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		gate         factor.MFAGate
		wantStrong   bool
		wantForLogin bool
	}{
		{
			name:         "no_methods_policy_true",
			gate:         factor.MFAGate{RequireLoginMFA: true},
			wantStrong:   false,
			wantForLogin: false,
		},
		{
			name:         "no_methods_policy_false",
			gate:         factor.MFAGate{RequireLoginMFA: false},
			wantStrong:   false,
			wantForLogin: false,
		},
		{
			name:         "strong_factor_policy_disabled",
			gate:         factor.MFAGate{Methods: []string{shared.MethodPasskey, shared.MethodRecovery}, RequireLoginMFA: false},
			wantStrong:   true,
			wantForLogin: false,
		},
		{
			name:         "strong_factor_policy_enabled",
			gate:         factor.MFAGate{Methods: []string{shared.MethodTOTP, shared.MethodRecovery}, RequireLoginMFA: true},
			wantStrong:   true,
			wantForLogin: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.gate.HasStrongFactor(); got != tc.wantStrong {
				t.Fatalf("HasStrongFactor() = %v, want %v", got, tc.wantStrong)
			}
			if got := tc.gate.RequiredForLogin(); got != tc.wantForLogin {
				t.Fatalf("RequiredForLogin() = %v, want %v", got, tc.wantForLogin)
			}
		})
	}
}

func TestSetLoginMFAAndCompleteLoginMFAWithRecoveryCodePreDBGuards(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	nowFn := func() time.Time { return now }
	limiter := redis.NewMemoryRateLimiterWithClock(nowFn)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 2, AuthAction: 1})
	svc := factor.New(factor.Deps{
		Rates:    rates,
		Clock:    shared.NewClock(nowFn),
		Settings: shared.CustomerSettings{FactorChallengeTTL: 5 * time.Minute},
	})
	actor := public.SessionActor{UserID: public.NewUserID(), SessionID: uuid.NewV4()}

	// Missing actor identity or session is rejected before rate limiting or DB access.
	_, err := svc.SetLoginMFA(t.Context(), public.SessionActor{UserID: actor.UserID}, true)
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)
	_, err = svc.CompleteLoginMFAWithRecoveryCode(t.Context(), public.SessionActor{SessionID: actor.SessionID}, "AAAA-BBBB-CCCC-DDDD", public.LoginClient{ClientIP: "198.51.100.1"})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

	// Blank or whitespace recovery code is rejected with a required field violation.
	_, err = svc.CompleteLoginMFAWithRecoveryCode(t.Context(), actor, "   ", public.LoginClient{ClientIP: "198.51.100.1"})
	_ = apperrtest.RequireViolation(t, err, "recovery_code", apperr.ViolationRequired)

	// Per-user rate limit on SetLoginMFA triggers on the 2nd attempt (AuthAction=1) before DB.
	_, err = svc.SetLoginMFA(t.Context(), actor, true)
	if err == nil {
		t.Fatal("expected unconfigured store error on 1st SetLoginMFA call")
	}
	_, err = svc.SetLoginMFA(t.Context(), actor, true)
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)

	// Per-user rate limit on CompleteLoginMFAWithRecoveryCode triggers on the 2nd attempt (AuthAction=1).
	_, err = svc.CompleteLoginMFAWithRecoveryCode(t.Context(), actor, "AAAA-BBBB-CCCC-DDDD", public.LoginClient{ClientIP: "198.51.100.2"})
	if err == nil {
		t.Fatal("expected unconfigured store error on 1st CompleteLoginMFAWithRecoveryCode call")
	}
	_, err = svc.CompleteLoginMFAWithRecoveryCode(t.Context(), actor, "AAAA-BBBB-CCCC-DDDD", public.LoginClient{ClientIP: "198.51.100.2"})
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)

	// Per-IP rate limit (PublicPerIP=2) blocks a 3rd distinct user from the same IP.
	otherActor1 := public.SessionActor{UserID: public.NewUserID(), SessionID: uuid.NewV4()}
	otherActor2 := public.SessionActor{UserID: public.NewUserID(), SessionID: uuid.NewV4()}
	_, _ = svc.CompleteLoginMFAWithRecoveryCode(t.Context(), otherActor1, "AAAA-BBBB-CCCC-DDDD", public.LoginClient{ClientIP: "198.51.100.3"})
	_, _ = svc.CompleteLoginMFAWithRecoveryCode(t.Context(), otherActor2, "AAAA-BBBB-CCCC-DDDD", public.LoginClient{ClientIP: "198.51.100.3"})
	otherActor3 := public.SessionActor{UserID: public.NewUserID(), SessionID: uuid.NewV4()}
	_, err = svc.CompleteLoginMFAWithRecoveryCode(t.Context(), otherActor3, "AAAA-BBBB-CCCC-DDDD", public.LoginClient{ClientIP: "198.51.100.3"})
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)
}
