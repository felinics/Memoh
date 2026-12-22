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
