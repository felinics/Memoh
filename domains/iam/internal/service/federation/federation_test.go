package federation_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/domains/iam/internal/service/federation"
	"github.com/felinics/memoh/v2/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/domains/iam/spi"
	"github.com/felinics/memoh/v2/kernel/app"
	"github.com/felinics/memoh/v2/kernel/apperr"
	"github.com/felinics/memoh/v2/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/kernel/authctx"
	"github.com/felinics/memoh/v2/kernel/crypto"
	"github.com/felinics/memoh/v2/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/kernel/redis/redistest"
)

func TestPolymorphicOAuthDeferredMFALinkExchangeErrorsAndDeviceRateLimit(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser()

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.MFA.SeedTOTP(ports.TOTPFactor{UserID: user.ID, VerifiedAt: &now})
	st.Passkeys.Seed(ports.Passkey{UserID: user.ID})

	customerTx := &dbtest.FakeGlobalTransactor{}
	limiter := redistest.NewFakeRateLimiter(true)
	clock := shared.NewClock(func() time.Time { return now })

	custProvider := &iamtest.StubIdentityProvider{
		ProviderName:  "corp_sso",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		AuthEmail:     true,
		AutoLink:      true,
		ExchangeIdentity: iamspi.ExternalAuthIdentity{
			Issuer:             "https://idp.example.com",
			Subject:            "corp-sub-1",
			Email:              "alice@example.com",
			EmailVerified:      true,
			AuthoritativeEmail: true,
		},
	}
	reg, err := iamspi.NewIdentityProviderRegistry(custProvider)
	if err != nil {
		t.Fatal(err)
	}

	policy := shared.NewPolicy(nil, public.EnvLive)
	security := shared.NewSecurityRecorder(st.SecurityEvents, nil, nil, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 10})
	custSettings := shared.CustomerSettings{FactorChallengeTTL: 5 * time.Minute, SessionTTL: time.Hour}
	sessions := shared.NewSessionHelper(customerTx, st.Repositories(), security, nil, rates, clock, custSettings)
	factorSvc := factor.New(factor.Deps{
		Passkeys:   st.Passkeys,
		MFA:        st.MFA,
		Ceremonies: st.Ceremonies,
		OAuth:      st.OAuth,
		Sessions:   sessions,
		Security:   security,
		Rates:      rates,
		Clock:      clock,
		Settings:   custSettings,
	})

	svc := federation.New(federation.Deps{
		Users:            st.Users,
		OAuth:            st.OAuth,
		Ceremonies:       st.Ceremonies,
		DeviceAuth:       st.DeviceAuth,
		Providers:        reg,
		FactorSvc:        factorSvc,
		Sessions:         sessions,
		Security:         security,
		Rates:            rates,
		Policy:           policy,
		Clock:            clock,
		CustomerSettings: custSettings,
	})

	// 1. Polymorphic customer OAuth auto-link on an MFA user defers CreateOAuthIdentity until MFA passes.
	start, err := svc.StartOAuth(t.Context(), "corp_sso", "/dashboard", "", "", "en-US", "198.51.100.1", "en-US")
	if err != nil {
		t.Fatalf("StartOAuth(corp_sso) failed: %v", err)
	}
	_, stateToken, _ := strings.Cut(start.AuthorizeURL, "state=")
	out, consumed, err := svc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider:       "corp_sso",
		State:          stateToken,
		Code:           "auth-code",
		BrowserBinding: start.BrowserBinding,
		ClientIP:       "198.51.100.1",
	})
	if err != nil || !consumed || out.Outcome != public.AuthOutcomeMFARequired || out.MFATicket == "" {
		t.Fatalf("expected MFA_REQUIRED on auto-link, got out=%+v consumed=%v err=%v", out, consumed, err)
	}
	if st.OAuth.CreatedCount() != 0 {
		t.Fatalf("CreateOAuthIdentity must not be called before MFA passes (got %d calls)", st.OAuth.CreatedCount())
	}
	digest := crypto.SHA256Sum(out.MFATicket)
	mfaTicket, err := st.Ceremonies.GetMFAChallenge(t.Context(), digest[:])
	if err != nil || mfaTicket.PendingOAuthLink == nil || mfaTicket.PendingOAuthLink.Provider != "corp_sso" || mfaTicket.PendingOAuthLink.Subject != "corp-sub-1" {
		t.Fatalf("expected merged PendingOAuthLink in CeremonyStore MFA ticket, got (%+v, err=%v)", mfaTicket, err)
	}

	// 2. Raw provider.Exchange error maps to CodeOAuthInvalidIdentity (403), while existing *apperr.Error is preserved.
	custProvider.ExchangeErr = errors.New("invalid ID token subject or nonce")
	badStart, err := svc.StartOAuth(t.Context(), "corp_sso", "/dashboard", "", "", "en-US", "198.51.100.2", "en-US")
	if err != nil {
		t.Fatalf("StartOAuth(badNonce): %v", err)
	}
	_, badState, _ := strings.Cut(badStart.AuthorizeURL, "state=")
	_, _, exchErr := svc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider:       "corp_sso",
		State:          badState,
		Code:           "bad-code",
		BrowserBinding: badStart.BrowserBinding,
		ClientIP:       "198.51.100.2",
	})
	_ = apperrtest.RequireError(t, exchErr, apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity)

	custProvider.ExchangeErr = apperr.New(apperr.KindDependency, public.CodeOAuthUnavailable, "upstream unavailable")
	unavailStart, err := svc.StartOAuth(t.Context(), "corp_sso", "/dashboard", "", "", "en-US", "198.51.100.3", "en-US")
	if err != nil {
		t.Fatalf("StartOAuth(unavail): %v", err)
	}
	_, unavailState, _ := strings.Cut(unavailStart.AuthorizeURL, "state=")
	_, _, exchErr = svc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider:       "corp_sso",
		State:          unavailState,
		Code:           "unavail-code",
		BrowserBinding: unavailStart.BrowserBinding,
		ClientIP:       "198.51.100.3",
	})
	_ = apperrtest.RequireError(t, exchErr, apperr.KindDependency, public.CodeOAuthUnavailable)
	custProvider.ExchangeErr = nil

	// 3. Unknown/forged OAuth state normalizes store KindNotFound to KindPermissionDenied (no existence oracle).
	_, _, stateErr := svc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider:       "corp_sso",
		State:          "forged-unknown-state",
		Code:           "auth-code",
		BrowserBinding: "some-binding",
		ClientIP:       "198.51.100.4",
	})
	_ = apperrtest.RequireError(t, stateErr, apperr.KindPermissionDenied, public.CodeOAuthInvalidState)

	// 4. StartOAuth and PollDeviceToken enforce rate limits before opening a DB transaction.
	limiter.SetAllow(false)
	if _, limErr := svc.StartOAuth(t.Context(), "corp_sso", "/", "", "", "en-US", "198.51.100.7", "en-US"); limErr == nil {
		t.Fatal("expected StartOAuth rate limit error")
	}
	_, err = svc.PollDeviceToken(t.Context(), "mc_dev_abc", "198.51.100.7")
	_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)
}

func TestTeamScopedDeviceAuthRejectsNonSelfAccountPermissions(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser()
	sess := iamtest.NewTestSession(user.ID)
	team := iamtest.NewTestTeam(user.ID)

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)
	st.Teams.SeedTeam(team)
	st.Teams.SeedMember(public.TeamMember{TeamID: team.ID, UserID: user.ID, Role: public.RoleOwner})

	globalTx := &dbtest.FakeGlobalTransactor{}
	limiter := redistest.NewFakeRateLimiter(true)
	clock := shared.NewClock(func() time.Time { return now })
	contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		AccountPerms: []authctx.Permission{"notifications:inbox:write", "announcements:dismiss"},
	})
	policy := shared.NewPolicy([]iamspi.PermissionContributor{contrib}, public.EnvLive)
	security := shared.NewSecurityRecorder(st.SecurityEvents, nil, nil, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 100, AuthAction: 100})
	custSettings := shared.CustomerSettings{FactorChallengeTTL: 5 * time.Minute, SessionTTL: time.Hour}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, custSettings)

	svc := federation.New(federation.Deps{
		Users:            st.Users,
		Teams:            st.Teams,
		TeamMembers:      st.Teams,
		DeviceAuth:       st.DeviceAuth,
		Sessions:         sessions,
		Security:         security,
		Rates:            rates,
		Policy:           policy,
		Clock:            clock,
		CustomerSettings: custSettings,
	})

	// 1. StartDeviceAuthorization with ScopedTeamID rejects non-SelfRead AccountPerms upfront.
	_, err := svc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName:   "cli",
		Scopes:       []string{string(authctx.SelfRead), "notifications:inbox:write"},
		ScopedTeamID: new(team.ID),
		ClientIP:     "198.51.100.10",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 2. Unscoped StartDeviceAuthorization accepts AccountPerms, but approving it with overrideTeam rejects them.
	unscopedStart, err := svc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName: "cli",
		Scopes:     []string{string(authctx.SelfRead), "notifications:inbox:write", "announcements:dismiss"},
		ClientIP:   "198.51.100.11",
	})
	if err != nil {
		t.Fatalf("StartDeviceAuthorization(unscoped) failed: %v", err)
	}
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}
	err = svc.ApproveDeviceAuthorization(t.Context(), actor, unscopedStart.UserCode, new(team.ID), "198.51.100.11")
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 3. Approving the same unscoped device request without team pinning succeeds.
	if err = svc.ApproveDeviceAuthorization(t.Context(), actor, unscopedStart.UserCode, nil, "198.51.100.11"); err != nil {
		t.Fatalf("ApproveDeviceAuthorization(unscoped) failed: %v", err)
	}
}
