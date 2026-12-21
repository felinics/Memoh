package federation_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/federation"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type stubOneTapProvider struct {
	iamtest.StubIdentityProvider
	clientID       string
	verifyIdentity iamspi.ExternalAuthIdentity
	verifyErr      error
	lastRawToken   string
	lastNonce      string
}

type oneTapHarness struct {
	svc     *federation.Service
	store   *iamtest.MemStore
	limiter *redistest.FakeRateLimiter
}

func (p *stubOneTapProvider) ClientID() string { return p.clientID }

func (p *stubOneTapProvider) VerifyIDToken(_ context.Context, rawIDToken, nonce string) (iamspi.ExternalAuthIdentity, error) {
	p.lastRawToken = rawIDToken
	p.lastNonce = nonce
	if p.verifyErr != nil {
		return iamspi.ExternalAuthIdentity{}, p.verifyErr
	}
	return p.verifyIdentity, nil
}

func newOneTapHarness(t *testing.T, enabled, requireSignupConfirm bool, provider iamspi.IdentityProvider) oneTapHarness {
	t.Helper()
	now := iamtest.DefaultNow()
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	tenantTx := &dbtest.FakeTenantTransactor{}
	limiter := redistest.NewFakeRateLimiter(true)
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })

	reg, err := iamspi.NewIdentityProviderRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if provider != nil {
		reg.MustRegister(provider)
	}

	policy := shared.NewPolicy(nil, public.EnvLive)
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 20})
	custSettings := shared.CustomerSettings{
		TenancyMode:               public.TenancyModeMulti,
		Admission:                 public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true},
		RequireSignupConfirmation: requireSignupConfirm,
		SignupTicketTTL:           15 * time.Minute,
		FactorChallengeTTL:        5 * time.Minute,
		SessionTTL:                time.Hour,
	}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, custSettings)
	sessions.AttachIdentityProviders(reg)

	tenantSvc := tenant.New(tenant.Deps{
		Tx: tenantTx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants,
		TenantPurge: st.Tenants, Invitations: st.Invitations, Events: pub,
		Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock, Settings: custSettings,
	})
	factorSvc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, SessionRepo: st.Sessions, Ceremonies: st.Ceremonies, OAuth: st.OAuth,
		Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: custSettings,
	})
	identitySvc := identity.New(identity.Deps{
		Tx: tenantTx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants,
		SessionRepo: st.Sessions, OTP: st.OTP, OAuth: st.OAuth, Ceremonies: st.Ceremonies,
		Events: pub, TenantSvc: tenantSvc, FactorSvc: factorSvc,
		Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock, Settings: custSettings,
	})
	fedSvc := federation.New(federation.Deps{
		Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants,
		OAuth: st.OAuth, Ceremonies: st.Ceremonies, DeviceAuth: st.DeviceAuth,
		Providers: reg, FactorSvc: factorSvc, IdentitySvc: identitySvc,
		Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock,
		CustomerSettings: custSettings,
		Settings: shared.FederationSettings{
			StateTTL:            10 * time.Minute,
			GoogleOneTapEnabled: enabled,
		},
	})
	return oneTapHarness{svc: fedSvc, store: st, limiter: limiter}
}

func TestBeginGoogleOneTapDisabledReuseMintAndRateLimit(t *testing.T) {
	t.Parallel()

	provider := &stubOneTapProvider{
		ProviderName:  "google",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		AuthEmail:     true,
		AutoLink:      true,
		clientID:      "google-web-client.apps.googleusercontent.com",
	}

	// Disabled flag returns Enabled=false without error.
	disabledH := newOneTapHarness(t, false, false, provider)
	disabledCfg, err := disabledH.svc.BeginGoogleOneTap(t.Context(), "", "198.51.100.1")
	if err != nil || disabledCfg.Enabled || disabledCfg.ClientID != "" || disabledCfg.Nonce != "" {
		t.Fatalf("disabled BeginGoogleOneTap = (%+v, %v), want Enabled=false", disabledCfg, err)
	}

	// Enabled mints fresh 32-byte raw-base64url secret and SHA-256 nonce.
	h := newOneTapHarness(t, true, false, provider)
	first, err := h.svc.BeginGoogleOneTap(t.Context(), "", "198.51.100.2")
	if err != nil || !first.Enabled || first.ClientID != provider.clientID {
		t.Fatalf("first BeginGoogleOneTap = (%+v, %v)", first, err)
	}
	wantHash := sha256.Sum256([]byte(first.BrowserBinding))
	wantNonce := base64.RawURLEncoding.EncodeToString(wantHash[:])
	if first.Nonce != wantNonce {
		t.Fatalf("first.Nonce = %q, want sha256(secret) %q", first.Nonce, wantNonce)
	}

	// Valid existing secret is reused across concurrent tabs without clobbering.
	reused, err := h.svc.BeginGoogleOneTap(t.Context(), first.BrowserBinding, "198.51.100.2")
	if err != nil || reused.BrowserBinding != first.BrowserBinding || reused.Nonce != first.Nonce {
		t.Fatalf("reused BeginGoogleOneTap = %+v (err=%v), want identical binding/nonce", reused, err)
	}

	// Malformed existing secret is ignored and replaced with a fresh 32-byte secret.
	replaced, err := h.svc.BeginGoogleOneTap(t.Context(), "too-short", "198.51.100.2")
	if err != nil || !replaced.Enabled || replaced.BrowserBinding == "too-short" || len(replaced.BrowserBinding) != 43 {
		t.Fatalf("replaced BeginGoogleOneTap = (%+v, %v)", replaced, err)
	}

	// Rate limit enforced.
	h.limiter.SetAllow(false)
	_, err = h.svc.BeginGoogleOneTap(t.Context(), "", "198.51.100.2")
	_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)
}

func TestCompleteGoogleOneTapFlowsAndErrors(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	provider := &stubOneTapProvider{
		ProviderName:  "google",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		AuthEmail:     true,
		AutoLink:      true,
		clientID:      "google-web-client.apps.googleusercontent.com",
		verifyIdentity: iamspi.ExternalAuthIdentity{
			Issuer:             "https://accounts.google.com",
			Subject:            "google-sub-1",
			Email:              "newuser@example.com",
			DisplayName:        "New User",
			EmailVerified:      true,
			AuthoritativeEmail: true,
		},
	}

	// 1. Disabled returns CodeAuthMethodDisabled.
	disabledH := newOneTapHarness(t, false, false, provider)
	_, err := disabledH.svc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
		Credential:     "jwt",
		BrowserBinding: "binding",
		ClientIP:       "198.51.100.1",
	}, "en-US")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)

	// 2. Open signup provisions user, links Google, and returns authenticated session.
	h := newOneTapHarness(t, true, false, provider)
	cfg, err := h.svc.BeginGoogleOneTap(t.Context(), "", "198.51.100.1")
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.svc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
		Credential:     "valid-google-id-token",
		BrowserBinding: cfg.BrowserBinding,
		Locale:         "en-US",
		ClientIP:       "198.51.100.1",
		UserAgent:      "Chrome/126.0",
	}, "en-US")
	if err != nil || res.Outcome != public.AuthOutcomeAuthenticated || res.SessionToken == "" || res.User.EmailNormalized != "newuser@example.com" {
		t.Fatalf("CompleteGoogleOneTap(signup) = (%+v, %v)", res, err)
	}
	if provider.lastNonce != cfg.Nonce || provider.lastRawToken != "valid-google-id-token" {
		t.Fatalf("verifier called with token=%q nonce=%q, want nonce=%q", provider.lastRawToken, provider.lastNonce, cfg.Nonce)
	}
	if h.store.OAuth.CreatedCount() != 1 {
		t.Fatalf("expected 1 created OAuth identity, got %d", h.store.OAuth.CreatedCount())
	}

	// 3. Authoritative auto-link for existing MFA user defers link and returns MFA_REQUIRED.
	mfaUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "mfa@example.com", "mfa@example.com"
	})
	h.store.Users.Seed(mfaUser)
	h.store.MFA.SeedTOTP(ports.TOTPFactor{UserID: mfaUser.ID, VerifiedAt: &now})
	provider.verifyIdentity = iamspi.ExternalAuthIdentity{
		Issuer:             "https://accounts.google.com",
		Subject:            "google-sub-mfa",
		Email:              "mfa@example.com",
		EmailVerified:      true,
		AuthoritativeEmail: true,
	}
	mfaRes, err := h.svc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
		Credential:     "valid-mfa-token",
		BrowserBinding: cfg.BrowserBinding,
		ClientIP:       "198.51.100.2",
	}, "en-US")
	if err != nil || mfaRes.Outcome != public.AuthOutcomeMFARequired || mfaRes.MFATicket == "" {
		t.Fatalf("CompleteGoogleOneTap(mfa auto-link) = (%+v, %v)", mfaRes, err)
	}
	if h.store.OAuth.CreatedCount() != 1 {
		t.Fatalf("expected deferred link not persisted pre-MFA, created count=%d", h.store.OAuth.CreatedCount())
	}

	// 4. Signup confirmation enabled pauses new user with SIGNUP_REQUIRED and a signup ticket.
	confirmH := newOneTapHarness(t, true, true, provider)
	provider.verifyIdentity = iamspi.ExternalAuthIdentity{
		Issuer:             "https://accounts.google.com",
		Subject:            "google-sub-confirm",
		Email:              "confirm@example.com",
		DisplayName:        "Confirm User",
		EmailVerified:      true,
		AuthoritativeEmail: true,
	}
	confirmRes, err := confirmH.svc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
		Credential:     "valid-confirm-token",
		BrowserBinding: cfg.BrowserBinding,
		ClientIP:       "198.51.100.3",
	}, "en-US")
	if err != nil || confirmRes.Outcome != public.AuthOutcomeSignupRequired || !public.IsSignupTicketShape(confirmRes.SignupTicket) {
		t.Fatalf("CompleteGoogleOneTap(signup confirmation) = (%+v, %v)", confirmRes, err)
	}

	// 5. Validation and verifier errors.
	_, err = h.svc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
		Credential:     "valid",
		BrowserBinding: "bad-binding",
		ClientIP:       "198.51.100.4",
	}, "en-US")
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidState)

	_, err = h.svc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
		Credential:     "   ",
		BrowserBinding: cfg.BrowserBinding,
		ClientIP:       "198.51.100.4",
	}, "en-US")
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	provider.verifyErr = errors.New("nonce mismatch")
	_, err = h.svc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
		Credential:     "bad-jwt",
		BrowserBinding: cfg.BrowserBinding,
		ClientIP:       "198.51.100.4",
	}, "en-US")
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity)

	// 6. Rate limit enforced.
	h.limiter.SetAllow(false)
	_, err = h.svc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
		Credential:     "jwt",
		BrowserBinding: cfg.BrowserBinding,
		ClientIP:       "198.51.100.4",
	}, "en-US")
	_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)
}
