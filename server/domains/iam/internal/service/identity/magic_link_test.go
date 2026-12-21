package identity_test

import (
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func newMagicLinkHarness(t *testing.T, nowFn func() time.Time, requireSignupConfirm bool) (
	*identity.Service, *iamtest.MemStore, *iamtest.FakeOutboundMailer, *redistest.FakeRateLimiter,
) {
	t.Helper()
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	tenantTx := &dbtest.FakeTenantTransactor{}
	pub := &eventstest.FakePublisher{}
	limiter := redistest.NewFakeRateLimiter(true)
	fakeMailer := &iamtest.FakeOutboundMailer{}
	enq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())
	clock := shared.NewClock(nowFn)
	settings := shared.CustomerSettings{
		FrontendBaseURL:           "https://app.example.com",
		LoginMagicPath:            "/login/magic",
		TenancyMode:               public.TenancyModeMulti,
		Admission:                 public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true},
		RequireSignupConfirmation: requireSignupConfirm,
		SignupTicketTTL:           15 * time.Minute,
		OTPPepper:                 config.NewSecret("magic-link-test-otp-pepper-123456"),
		OTPTTL:                    10 * time.Minute,
		OTPMaxAttempts:            5,
		FactorChallengeTTL:        5 * time.Minute,
		SessionTTL:                time.Hour,
	}
	policy := shared.NewPolicy(nil, public.EnvLive)
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 20, PublicPerEmail: 10})
	mailer := shared.NewOutboundMailer(fakeMailer, enq, nil)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, mailer, rates, clock, settings)
	tenantSvc := tenant.New(tenant.Deps{
		Tx: tenantTx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants,
		TenantPurge: st.Tenants, Invitations: st.Invitations, Events: pub,
		Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})
	factorSvc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, SessionRepo: st.Sessions, OTP: st.OTP, Ceremonies: st.Ceremonies,
		Sessions: sessions, Security: security, Mailer: mailer, Rates: rates, Clock: clock, Settings: settings,
	})
	svc := identity.New(identity.Deps{
		Tx: tenantTx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants,
		SessionRepo: st.Sessions, OTP: st.OTP, Ceremonies: st.Ceremonies,
		Events: pub, TenantSvc: tenantSvc, FactorSvc: factorSvc,
		Sessions: sessions, Security: security, Mailer: mailer, Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})
	return svc, st, fakeMailer, limiter
}

func extractMagicTokenFromURL(t *testing.T, rawURL string) string {
	t.Helper()
	prefix := "https://app.example.com/login/magic#"
	token, ok := strings.CutPrefix(rawURL, prefix)
	if !ok || !strings.HasPrefix(token, "mc_mlk_") || len(token) != len("mc_mlk_")+32 {
		t.Fatalf("unexpected MagicLinkURL %q", rawURL)
	}
	return token
}

func TestEmailOTPAndMagicLinkMutualInvalidationSignupMFAAndGuards(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	svc, st, mailer, limiter := newMagicLinkHarness(t, func() time.Time { return now }, false)

	// 1. SendEmailOTP emits both 6-digit code and mc_mlk_ magic link URL; magic link signs up new user and invalidates OTP.
	send1, err := svc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{
		Email: "magic-new@example.com", ClientIP: "198.51.100.1",
	}, "en-US")
	if err != nil {
		t.Fatalf("SendEmailOTP(1): %v", err)
	}
	mails := mailer.AuthOTPs()
	if len(mails) != 1 {
		t.Fatalf("AuthOTPs len = %d, want 1", len(mails))
	}
	code1 := mails[0].Code.Reveal()
	token1 := extractMagicTokenFromURL(t, mails[0].MagicLinkURL.Reveal())

	res1, err := svc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
		MagicToken: token1, ClientIP: "198.51.100.1", UserAgent: "Chrome/126.0",
	})
	if err != nil || res1.Outcome != public.AuthOutcomeAuthenticated || res1.SessionToken == "" || res1.User.EmailNormalized != "magic-new@example.com" {
		t.Fatalf("VerifyEmailMagicLink(new signup) = (%+v, %v)", res1, err)
	}

	// Reusing the 6-digit OTP from the same challenge fails (mutual invalidation).
	_, err = svc.VerifyEmailOTP(t.Context(), public.VerifyEmailOTPInput{
		ChallengeID: send1.ChallengeID, Email: "magic-new@example.com", Code: code1, ClientIP: "198.51.100.1",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)

	// Replaying the magic link fails too.
	_, err = svc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
		MagicToken: token1, ClientIP: "198.51.100.1",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)

	// 2. Reverse mutual invalidation: verifying 6-digit OTP invalidates the paired magic link.
	send2, err := svc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{
		Email: "magic-new@example.com", ClientIP: "198.51.100.2",
	}, "en-US")
	if err != nil {
		t.Fatalf("SendEmailOTP(2): %v", err)
	}
	mails = mailer.AuthOTPs()
	code2 := mails[1].Code.Reveal()
	token2 := extractMagicTokenFromURL(t, mails[1].MagicLinkURL.Reveal())

	res2, err := svc.VerifyEmailOTP(t.Context(), public.VerifyEmailOTPInput{
		ChallengeID: send2.ChallengeID, Email: "magic-new@example.com", Code: code2, ClientIP: "198.51.100.2",
	})
	if err != nil || res2.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("VerifyEmailOTP(2) = (%+v, %v)", res2, err)
	}
	_, err = svc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
		MagicToken: token2, ClientIP: "198.51.100.2",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)

	// 3. Known user with MFA enrolled receives MFA_REQUIRED via magic link.
	st.MFA.SeedTOTP(ports.TOTPFactor{UserID: res1.User.ID, VerifiedAt: &now})
	_, err = svc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{
		Email: "magic-new@example.com", ClientIP: "198.51.100.3",
	}, "en-US")
	if err != nil {
		t.Fatal(err)
	}
	token3 := extractMagicTokenFromURL(t, mailer.AuthOTPs()[2].MagicLinkURL.Reveal())
	mfaRes, err := svc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
		MagicToken: token3, ClientIP: "198.51.100.3",
	})
	if err != nil || mfaRes.Outcome != public.AuthOutcomeMFARequired || mfaRes.MFATicket == "" {
		t.Fatalf("VerifyEmailMagicLink(MFA) = (%+v, %v)", mfaRes, err)
	}

	// 4. STEP_UP challenge row (even if seeded with a magic token hash) is strictly rejected by VerifyEmailMagicLink.
	stepUpToken := "mc_mlk_0123456789abcdef0123456789ABCDEF"
	stepUpDigest := crypto.SHA256Sum(stepUpToken)
	if createErr := st.OTP.CreateOTPChallenge(t.Context(), nil, domain.OTPChallengeRecord{
		ID:               uuid.NewV7(),
		EmailNormalized:  "magic-new@example.com",
		Purpose:          "STEP_UP",
		CodeHMAC:         []byte("hmac"),
		MagicTokenSHA256: stepUpDigest[:],
		MaxAttempts:      5,
		ExpiresAt:        now.Add(10 * time.Minute),
		CreatedAt:        now,
	}); createErr != nil {
		t.Fatal(createErr)
	}
	_, err = svc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
		MagicToken: stepUpToken, ClientIP: "198.51.100.4",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)

	// 5. Malformed tokens and expired challenges fail with CodeOTPInvalid.
	for _, bad := range []string{"", "mc_bad_0123456789abcdef0123456789ABCDEF", "mc_mlk_short", "mc_mlk_0123456789abcdef0123456789ABCDE!"} {
		_, err = svc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
			MagicToken: bad, ClientIP: "198.51.100.4",
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)
	}

	// 6. Expired magic link fails with CodeOTPInvalid.
	_, err = svc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{
		Email: "expire@example.com", ClientIP: "198.51.100.5",
	}, "en-US")
	if err != nil {
		t.Fatal(err)
	}
	token4 := extractMagicTokenFromURL(t, mailer.AuthOTPs()[3].MagicLinkURL.Reveal())
	now = now.Add(15 * time.Minute)
	_, err = svc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
		MagicToken: token4, ClientIP: "198.51.100.5",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)

	// 7. Signup confirmation pauses magic link signup with SIGNUP_REQUIRED.
	confirmSvc, _, confirmMailer, _ := newMagicLinkHarness(t, func() time.Time { return now }, true)
	_, err = confirmSvc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{
		Email: "confirm-mlk@example.com", ClientIP: "198.51.100.6",
	}, "en-US")
	if err != nil {
		t.Fatal(err)
	}
	confirmToken := extractMagicTokenFromURL(t, confirmMailer.AuthOTPs()[0].MagicLinkURL.Reveal())
	confirmRes, err := confirmSvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
		MagicToken: confirmToken, ClientIP: "198.51.100.6",
	})
	if err != nil || confirmRes.Outcome != public.AuthOutcomeSignupRequired || !public.IsSignupTicketShape(confirmRes.SignupTicket) {
		t.Fatalf("VerifyEmailMagicLink(signup confirm) = (%+v, %v)", confirmRes, err)
	}

	// 8. Rate limiting applies to valid-shaped magic link verification attempts.
	limiter.SetAllow(false)
	_, err = svc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
		MagicToken: token4, ClientIP: "198.51.100.7",
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)
}
