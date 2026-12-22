package federation_test

import (
	"context"
	"errors"
	"image/color"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/federation"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestOAuthFinishThreadsAvatarURLThroughPendingSignupToPersonalTenantCopy(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	st := iamtest.NewMemStore()
	st.Ceremonies = iamtest.NewCeremonyRepo(func() time.Time { return now })
	avatars := iamtest.NewFakeAvatarStore()
	samplePNG := iamtest.SamplePNG(48, 48, color.RGBA{R: 12, G: 200, B: 100, A: 255})
	sanitized, err := avatars.Process(t.Context(), samplePNG, "image/png")
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	const idpAvatarURL = "https://lh3.googleusercontent.com/a/alice-photo"
	avatars.SetFetchFunc(func(_ context.Context, rawURL string) ([]byte, error) {
		if rawURL != idpAvatarURL {
			return nil, errors.New("unexpected avatar url: " + rawURL)
		}
		return sanitized, nil
	})

	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	enq := &jobstest.FakeEnqueuer{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{
		TenancyMode:               public.TenancyModeMulti,
		Admission:                 public.AdmissionPolicy{OpenSignup: true},
		RequireSignupConfirmation: true,
		SignupTicketTTL:           15 * time.Minute,
		SessionTTL:                24 * time.Hour,
		FactorChallengeTTL:        5 * time.Minute,
	}
	admission := iamtest.NewFakeSignupAdmissionHook()
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 100, PublicPerEmail: 20, AuthAction: 20, Invite: 30,
	})
	mailer := shared.NewOutboundMailer(nil, enq, nil)
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, mailer, rates, clock, settings)

	tenantSvc := tenant.New(tenant.Deps{
		Tx: tx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants, Invitations: st.Invitations,
		SignupAdmission: admission, Events: pub, Jobs: enq, Flags: flags.NewStore(nil, nil),
		Sessions: sessions, Security: security, Mailer: mailer, Rates: rates, Policy: policy, Avatars: avatars, Clock: clock, Settings: settings,
	})
	factorSvc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		OTP: st.OTP, OAuth: st.OAuth, Ceremonies: st.Ceremonies,
		Sessions: sessions, Security: security, Mailer: mailer, Rates: rates, Clock: clock, Settings: settings,
	})
	identitySvc := identity.New(identity.Deps{
		Tx: tx, Users: st.Users, LegalAcceptances: st.LegalAcceptances, Passwords: st.Passwords,
		InstanceState: st.InstanceState, Tenants: st.Tenants, TenantMembers: st.Tenants,
		SessionRepo: st.Sessions, OTP: st.OTP, OAuth: st.OAuth, Ceremonies: st.Ceremonies,
		EmailChanges: st.EmailChanges, Maintenance: st.Maintenance,
		Events: pub, SignupAdmission: admission,
		TenantSvc: tenantSvc, FactorSvc: factorSvc, Sessions: sessions, Security: security,
		Mailer: mailer, Rates: rates, Policy: policy, Avatars: avatars, Clock: clock, Settings: settings,
	})

	googleProv := &iamtest.StubIdentityProvider{
		ProviderName:  "google",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		AuthEmail:     true,
		AutoLink:      true,
		ExchangeIdentity: iamspi.ExternalAuthIdentity{
			Issuer:             "https://accounts.google.com",
			Subject:            "google-sub-alice",
			Email:              "alice@example.com",
			EmailVerified:      true,
			AuthoritativeEmail: true,
			DisplayName:        "Alice",
			AvatarURL:          idpAvatarURL,
		},
	}
	reg, err := iamspi.NewIdentityProviderRegistry(googleProv)
	if err != nil {
		t.Fatalf("NewIdentityProviderRegistry: %v", err)
	}
	fedSvc := federation.New(federation.Deps{
		Users:            st.Users,
		OAuth:            st.OAuth,
		Ceremonies:       st.Ceremonies,
		DeviceAuth:       st.DeviceAuth,
		Providers:        reg,
		IdentitySvc:      identitySvc,
		FactorSvc:        factorSvc,
		Sessions:         sessions,
		Security:         security,
		Rates:            rates,
		Policy:           policy,
		Clock:            clock,
		CustomerSettings: settings,
	})

	start, err := fedSvc.StartOAuth(t.Context(), "google", "/dashboard", "", "", "en-US", "198.51.100.1", "en-US")
	if err != nil {
		t.Fatalf("StartOAuth failed: %v", err)
	}
	_, stateToken, _ := strings.Cut(start.AuthorizeURL, "state=")

	out, consumed, err := fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider:       "google",
		State:          stateToken,
		Code:           "code-123",
		BrowserBinding: start.BrowserBinding,
		ClientIP:       "198.51.100.1",
	})
	if err != nil || !consumed || out.Outcome != public.AuthOutcomeSignupRequired || out.SignupTicket == "" {
		t.Fatalf("expected SIGNUP_REQUIRED, got out=%+v consumed=%v err=%v", out, consumed, err)
	}

	completed, ok, err := identitySvc.CompleteSignup(t.Context(), public.CompleteSignupInput{
		SignupTicket: out.SignupTicket,
		Client:       public.LoginClient{ClientIP: "198.51.100.1"},
	})
	if err != nil || !ok {
		t.Fatalf("CompleteSignup failed: ok=%v err=%v", ok, err)
	}
	userKey := completed.User.AvatarObjectKey
	if !strings.HasPrefix(userKey, "users/"+completed.User.ID.String()+"/") || !avatars.Has(userKey) {
		t.Fatalf("expected ingested user avatar key, got %q (stored=%v)", userKey, avatars.Has(userKey))
	}
	allTenants := st.Tenants.AllTenants()
	if len(allTenants) != 1 {
		t.Fatalf("expected 1 personal tenant, got %d", len(allTenants))
	}
	tenantKey := allTenants[0].AvatarObjectKey
	if !strings.HasPrefix(tenantKey, "tenants/"+allTenants[0].ID.String()+"/") || tenantKey == userKey || !avatars.Has(tenantKey) {
		t.Fatalf("expected independent personal tenant avatar key, got user=%q tenant=%q (stored=%v)", userKey, tenantKey, avatars.Has(tenantKey))
	}
}

func TestGoogleOneTapAvatarIngestAndExternalAvatarURLSanitization(t *testing.T) {
	t.Parallel()

	samplePNG := iamtest.SamplePNG(48, 48, color.RGBA{R: 90, G: 40, B: 200, A: 255})

	// 1. Google One Tap first signup ingests picture claim into both user and independent personal tenant.
	t.Run("one_tap_first_signup_ingests_avatar", func(t *testing.T) {
		t.Parallel()
		now := iamtest.DefaultNow()
		st := iamtest.NewMemStore()
		st.Ceremonies = iamtest.NewCeremonyRepo(func() time.Time { return now })
		avatars := iamtest.NewFakeAvatarStore()
		sanitized, err := avatars.Process(t.Context(), samplePNG, "image/png")
		if err != nil {
			t.Fatalf("Process: %v", err)
		}
		const oneTapPic = "https://lh3.googleusercontent.com/a/onetap-photo"
		avatars.SetFetchFunc(func(_ context.Context, rawURL string) ([]byte, error) {
			if rawURL != oneTapPic {
				return nil, errors.New("unexpected url: " + rawURL)
			}
			return sanitized, nil
		})

		provider := &stubOneTapProvider{
			ProviderName:  "google",
			IdentityPlane: iamspi.IdentityPlaneCustomer,
			AuthEmail:     true,
			AutoLink:      true,
			clientID:      "google-client-id.apps.googleusercontent.com",
			verifyIdentity: iamspi.ExternalAuthIdentity{
				Issuer:             "https://accounts.google.com",
				Subject:            "google-sub-onetap",
				Email:              "onetap@example.com",
				EmailVerified:      true,
				AuthoritativeEmail: true,
				DisplayName:        "OneTap User",
				AvatarURL:          oneTapPic,
			},
		}
		reg, err := iamspi.NewIdentityProviderRegistry(provider)
		if err != nil {
			t.Fatalf("NewIdentityProviderRegistry: %v", err)
		}

		tx := &dbtest.FakeTenantTransactor{}
		globalTx := &dbtest.FakeGlobalTransactor{}
		enq := &jobstest.FakeEnqueuer{}
		pub := &eventstest.FakePublisher{}
		clock := shared.NewClock(func() time.Time { return now })
		policy := shared.NewPolicy(nil, public.EnvLive)
		settings := shared.CustomerSettings{
			TenancyMode:               public.TenancyModeMulti,
			Admission:                 public.AdmissionPolicy{OpenSignup: true},
			RequireSignupConfirmation: false,
			SessionTTL:                time.Hour,
			FactorChallengeTTL:        5 * time.Minute,
		}
		rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{PublicPerIP: 100})
		security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
		sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)
		tenantSvc := tenant.New(tenant.Deps{
			Tx: tx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants, Invitations: st.Invitations,
			Events: pub, Jobs: enq, Flags: flags.NewStore(nil, nil), Sessions: sessions, Security: security, Rates: rates, Policy: policy,
			Avatars: avatars, Clock: clock, Settings: settings,
		})
		factorSvc := factor.New(factor.Deps{
			Passkeys: st.Passkeys, MFA: st.MFA, SessionRepo: st.Sessions, Ceremonies: st.Ceremonies, OAuth: st.OAuth,
			Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
		})
		identitySvc := identity.New(identity.Deps{
			Tx: tx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants,
			SessionRepo: st.Sessions, OTP: st.OTP, OAuth: st.OAuth, Ceremonies: st.Ceremonies,
			Events: pub, Jobs: enq, TenantSvc: tenantSvc, FactorSvc: factorSvc, Sessions: sessions, Security: security,
			Rates: rates, Policy: policy, Avatars: avatars, Clock: clock, Settings: settings,
		})
		fedSvc := federation.New(federation.Deps{
			Users: st.Users, OAuth: st.OAuth, Ceremonies: st.Ceremonies, DeviceAuth: st.DeviceAuth,
			Providers: reg, IdentitySvc: identitySvc, FactorSvc: factorSvc,
			Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock,
			CustomerSettings: settings,
			Settings:         shared.FederationSettings{StateTTL: 10 * time.Minute, GoogleOneTapEnabled: true},
		})

		begin, err := fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.10")
		if err != nil || !begin.Enabled {
			t.Fatalf("BeginGoogleOneTap = (%+v, %v)", begin, err)
		}
		res, err := fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential:     "signed-id-token",
			BrowserBinding: begin.BrowserBinding,
			ClientIP:       "198.51.100.10",
		}, "en-US")
		if err != nil {
			t.Fatalf("CompleteGoogleOneTap failed: %v", err)
		}
		if !strings.HasPrefix(res.User.AvatarObjectKey, "users/"+res.User.ID.String()+"/") || !avatars.Has(res.User.AvatarObjectKey) {
			t.Fatalf("expected One Tap user avatar key, got %q", res.User.AvatarObjectKey)
		}
		allTenants := st.Tenants.AllTenants()
		if len(allTenants) != 1 || allTenants[0].AvatarObjectKey == "" || allTenants[0].AvatarObjectKey == res.User.AvatarObjectKey {
			t.Fatalf("expected independent personal tenant avatar for One Tap signup, got %+v", allTenants)
		}
	})

	// 2. Invalid external avatar URLs (data:, http://, userinfo, >2048 bytes) are silently cleared before signup/ticket persistence.
	t.Run("invalid_external_avatar_urls_silently_cleared", func(t *testing.T) {
		t.Parallel()
		for _, badURL := range []string{
			"data:image/png;base64,AAAA",
			"http://insecure.example/avatar.png",
			"https://user:pass@cdn.example/avatar.png",
			"https://cdn.example/" + strings.Repeat("a", 2100),
		} {
			now := iamtest.DefaultNow()
			st := iamtest.NewMemStore()
			st.Ceremonies = iamtest.NewCeremonyRepo(func() time.Time { return now })
			avatars := iamtest.NewFakeAvatarStore()
			fetchCalled := false
			avatars.SetFetchFunc(func(_ context.Context, _ string) ([]byte, error) {
				fetchCalled = true
				return nil, errors.New("should not be called for sanitized-out URL")
			})

			prov := &iamtest.StubIdentityProvider{
				ProviderName:  "google",
				IdentityPlane: iamspi.IdentityPlaneCustomer,
				AuthEmail:     true,
				AutoLink:      true,
				ExchangeIdentity: iamspi.ExternalAuthIdentity{
					Issuer:             "https://accounts.google.com",
					Subject:            "sub-bad-url",
					Email:              "badurl@example.com",
					EmailVerified:      true,
					AuthoritativeEmail: true,
					DisplayName:        "BadURL",
					AvatarURL:          badURL,
				},
			}
			reg, err := iamspi.NewIdentityProviderRegistry(prov)
			if err != nil {
				t.Fatalf("NewIdentityProviderRegistry: %v", err)
			}
			tx := &dbtest.FakeTenantTransactor{}
			globalTx := &dbtest.FakeGlobalTransactor{}
			pub := &eventstest.FakePublisher{}
			clock := shared.NewClock(func() time.Time { return now })
			policy := shared.NewPolicy(nil, public.EnvLive)
			settings := shared.CustomerSettings{
				TenancyMode:               public.TenancyModeMulti,
				Admission:                 public.AdmissionPolicy{OpenSignup: true},
				RequireSignupConfirmation: false,
				SessionTTL:                time.Hour,
			}
			rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{PublicPerIP: 100})
			security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
			sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)
			tenantSvc := tenant.New(tenant.Deps{
				Tx: tx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants,
				Events: pub, Flags: flags.NewStore(nil, nil), Sessions: sessions, Security: security, Rates: rates, Policy: policy,
				Avatars: avatars, Clock: clock, Settings: settings,
			})
			factorSvc := factor.New(factor.Deps{
				Passkeys: st.Passkeys, MFA: st.MFA, SessionRepo: st.Sessions, Ceremonies: st.Ceremonies, OAuth: st.OAuth,
				Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
			})
			identitySvc := identity.New(identity.Deps{
				Tx: tx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants,
				SessionRepo: st.Sessions, OTP: st.OTP, OAuth: st.OAuth, Ceremonies: st.Ceremonies,
				Events: pub, TenantSvc: tenantSvc, FactorSvc: factorSvc, Sessions: sessions, Security: security,
				Rates: rates, Policy: policy, Avatars: avatars, Clock: clock, Settings: settings,
			})
			fedSvc := federation.New(federation.Deps{
				Users: st.Users, OAuth: st.OAuth, Ceremonies: st.Ceremonies, DeviceAuth: st.DeviceAuth,
				Providers: reg, IdentitySvc: identitySvc, FactorSvc: factorSvc,
				Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock,
				CustomerSettings: settings,
			})

			start, err := fedSvc.StartOAuth(t.Context(), "google", "/", "", "", "en-US", "198.51.100.11", "en-US")
			if err != nil {
				t.Fatalf("StartOAuth(%q): %v", badURL, err)
			}
			_, stateToken, _ := strings.Cut(start.AuthorizeURL, "state=")
			res, consumed, err := fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
				Provider: "google", State: stateToken, Code: "code-1",
				BrowserBinding: start.BrowserBinding, ClientIP: "198.51.100.11",
			})
			if err != nil || !consumed || res.User.AvatarObjectKey != "" || fetchCalled {
				t.Fatalf("badURL=%q: res=%+v consumed=%v fetchCalled=%v err=%v", badURL, res, consumed, fetchCalled, err)
			}
		}
	})
}
