package federation_test

import (
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/federation"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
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
	security := shared.NewSecurityRecorder(st.SecurityEvents, nil, nil, nil, clock)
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

func TestTenantScopedDeviceAuthRejectsNonSelfAccountPermissions(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser()
	sess := iamtest.NewTestSession(user.ID)
	tenant := iamtest.NewTestTenant(user.ID)

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)
	st.Tenants.SeedTenant(tenant)
	st.Tenants.SeedMember(public.TenantMember{TenantID: tenant.ID, UserID: user.ID, Role: public.RoleOwner})

	globalTx := &dbtest.FakeGlobalTransactor{}
	limiter := redistest.NewFakeRateLimiter(true)
	clock := shared.NewClock(func() time.Time { return now })
	contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		AccountPerms: []authctx.Permission{"notifications:inbox:write", "announcements:dismiss"},
	})
	policy := shared.NewPolicy([]iamspi.PermissionContributor{contrib}, public.EnvLive)
	security := shared.NewSecurityRecorder(st.SecurityEvents, nil, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 100, AuthAction: 100})
	custSettings := shared.CustomerSettings{FactorChallengeTTL: 5 * time.Minute, SessionTTL: time.Hour}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, custSettings)

	svc := federation.New(federation.Deps{
		Users:            st.Users,
		Tenants:          st.Tenants,
		TenantMembers:    st.Tenants,
		DeviceAuth:       st.DeviceAuth,
		Sessions:         sessions,
		Security:         security,
		Rates:            rates,
		Policy:           policy,
		Clock:            clock,
		CustomerSettings: custSettings,
	})

	// 1. StartDeviceAuthorization with ScopedTenantID rejects non-SelfRead AccountPerms upfront.
	_, err := svc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName:     "cli",
		Scopes:         []string{string(authctx.SelfRead), "notifications:inbox:write"},
		ScopedTenantID: new(tenant.ID),
		ClientIP:       "198.51.100.10",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 2. Unscoped StartDeviceAuthorization accepts AccountPerms, but approving it with overrideTenant rejects them.
	unscopedStart, err := svc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName: "cli",
		Scopes:     []string{string(authctx.SelfRead), "notifications:inbox:write", "announcements:dismiss"},
		ClientIP:   "198.51.100.11",
	})
	if err != nil {
		t.Fatalf("StartDeviceAuthorization(unscoped) failed: %v", err)
	}
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}
	err = svc.ApproveDeviceAuthorization(t.Context(), actor, unscopedStart.UserCode, new(tenant.ID), "198.51.100.11")
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 3. Approving the same unscoped device request without tenant pinning succeeds.
	if err = svc.ApproveDeviceAuthorization(t.Context(), actor, unscopedStart.UserCode, nil, "198.51.100.11"); err != nil {
		t.Fatalf("ApproveDeviceAuthorization(unscoped) failed: %v", err)
	}
}

func TestOAuthPreSignupConfirmationCeremony(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	st := iamtest.NewMemStore()
	st.Ceremonies = iamtest.NewCeremonyRepo(func() time.Time { return now })
	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	enq := &jobstest.FakeEnqueuer{}
	limiter := redistest.NewFakeRateLimiter(true)
	clock := shared.NewClock(func() time.Time { return now })

	provider := &iamtest.StubIdentityProvider{
		ProviderName:  "google",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		AuthEmail:     true,
		AutoLink:      true,
		ExchangeIdentity: iamspi.ExternalAuthIdentity{
			Issuer:             "https://accounts.google.com",
			Subject:            "google-new-sub-1",
			Email:              "oauth-new@example.com",
			DisplayName:        "OAuth Newcomer",
			EmailVerified:      true,
			AuthoritativeEmail: true,
		},
	}
	reg, err := iamspi.NewIdentityProviderRegistry(provider)
	if err != nil {
		t.Fatal(err)
	}

	docs := []public.LegalDocument{
		{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/terms"},
	}
	policy := shared.NewPolicy(nil, public.EnvLive)
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 20})
	custSettings := shared.CustomerSettings{
		TenancyMode:               public.TenancyModeMulti,
		Admission:                 public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true},
		RequireSignupConfirmation: true,
		RequiredLegalDocuments:    docs,
		SignupTicketTTL:           15 * time.Minute,
		FactorChallengeTTL:        5 * time.Minute,
		SessionTTL:                time.Hour,
	}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, custSettings)
	tenantSvc := tenant.New(tenant.Deps{
		Tx: tx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants, Invitations: st.Invitations,
		Events: pub, Jobs: enq, Flags: flags.NewStore(nil, nil),
		Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock, Settings: custSettings,
	})
	factorSvc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Ceremonies: st.Ceremonies, OAuth: st.OAuth,
		Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: custSettings,
	})
	identitySvc := identity.New(identity.Deps{
		Tx: tx, Users: st.Users, LegalAcceptances: st.LegalAcceptances, Tenants: st.Tenants, TenantMembers: st.Tenants,
		SessionRepo: st.Sessions, OAuth: st.OAuth, Ceremonies: st.Ceremonies,
		Events: pub, TenantSvc: tenantSvc, FactorSvc: factorSvc,
		Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock, Settings: custSettings,
	})
	fedSvc := federation.New(federation.Deps{
		Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants, OAuth: st.OAuth, Ceremonies: st.Ceremonies,
		Providers: reg, FactorSvc: factorSvc, IdentitySvc: identitySvc,
		Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock, CustomerSettings: custSettings,
	})

	start, err := fedSvc.StartOAuth(t.Context(), "google", "/workspace", "", "", "en-US", "203.0.113.50", "en-US")
	if err != nil {
		t.Fatalf("StartOAuth: %v", err)
	}
	_, stateTok, _ := strings.Cut(start.AuthorizeURL, "state=")
	stateTok, _, _ = strings.Cut(stateTok, "&")

	out, consumed, err := fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider:       "google",
		State:          stateTok,
		Code:           "auth-code",
		BrowserBinding: start.BrowserBinding,
		ClientIP:       "203.0.113.50",
		UserAgent:      "OAuthBrowser/1.0",
	})
	if err != nil || !consumed {
		t.Fatalf("FinishOAuth = (%+v, consumed=%v, err=%v)", out, consumed, err)
	}
	if out.Outcome != public.AuthOutcomeSignupRequired || !public.IsSignupTicketShape(out.SignupTicket) {
		t.Fatalf("expected AuthOutcomeSignupRequired with structured ticket, got %+v", out)
	}
	if _, findErr := st.OAuth.FindOAuthIdentity(t.Context(), nil, "google", "google-new-sub-1"); findErr == nil {
		t.Fatal("OAuth identity must not be persisted before CompleteSignup")
	}

	pending, err := identitySvc.GetPendingSignup(t.Context(), out.SignupTicket, "203.0.113.50")
	if err != nil {
		t.Fatalf("GetPendingSignup: %v", err)
	}
	if pending.Email != "oauth-new@example.com" || pending.OAuthProvider != "google" || pending.ReturnTo != "/workspace" || pending.SuggestedDisplayName != "OAuth Newcomer" {
		t.Fatalf("unexpected OAuth PendingSignup: %+v", pending)
	}

	completed, signupConsumed, err := identitySvc.CompleteSignup(t.Context(), public.CompleteSignupInput{
		SignupTicket: out.SignupTicket,
		AcceptedAgreements: []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
		},
		Client: public.LoginClient{ClientIP: "203.0.113.50", UserAgent: "OAuthBrowser/1.0"},
	})
	if err != nil || !signupConsumed || completed.Outcome != public.AuthOutcomeAuthenticated || completed.ReturnTo != "/workspace" ||
		len(completed.Tenants) != 1 || completed.Tenants[0].Tenant.DisplayName != "OAuth Newcomer's Team" {
		t.Fatalf("OAuth CompleteSignup = (%+v, consumed=%v, err=%v)", completed, signupConsumed, err)
	}
	linked, err := st.OAuth.FindOAuthIdentity(t.Context(), nil, "google", "google-new-sub-1")
	if err != nil || linked.UserID != completed.User.ID {
		t.Fatalf("expected OAuth identity bound to %s, got (%+v, %v)", completed.User.ID, linked, err)
	}
	acceptances := st.LegalAcceptances.All()
	if len(acceptances) != 1 || acceptances[0].SignupMethod != "OAUTH" {
		t.Fatalf("expected OAUTH legal acceptance, got %+v", acceptances)
	}
}

func TestPollDeviceTokenRejectsGrantsApprovedAtOrBeforeCredentialsRevokedAt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	curTime := now
	user := iamtest.NewTestUser()
	sess := public.Session{
		ID:        uuid.NewV4(),
		UserID:    user.ID,
		CreatedAt: now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
	}

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)

	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return curTime })
	policy := shared.NewPolicy(nil, public.EnvLive)
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{PublicPerIP: 100})
	custSettings := shared.CustomerSettings{
		PATDefaultTTL: 24 * time.Hour,
		PATMaxTTL:     30 * 24 * time.Hour,
	}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, custSettings)
	credSvc := credential.New(credential.Deps{
		Tx:            tx,
		GlobalTx:      globalTx,
		Tenants:       st.Tenants,
		TenantMembers: st.Tenants,
		SessionRepo:   st.Sessions,
		TenantAPIKeys: st.TenantAPIKeys,
		PATs:          st.PATs,
		Sessions:      sessions,
		Security:      security,
		Policy:        policy,
		Clock:         clock,
		Settings:      custSettings,
	})
	fedSvc := federation.New(federation.Deps{
		Users:            st.Users,
		Tenants:          st.Tenants,
		TenantMembers:    st.Tenants,
		DeviceAuth:       st.DeviceAuth,
		CredSvc:          credSvc,
		Sessions:         sessions,
		Security:         security,
		Rates:            rates,
		Policy:           policy,
		Clock:            clock,
		CustomerSettings: custSettings,
		Settings: shared.FederationSettings{
			DeviceLifetime:     10 * time.Minute,
			DevicePollInterval: 5,
		},
	})

	start, err := fedSvc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName: "memoh-cli",
		Scopes:     []string{string(authctx.SelfRead)},
		ClientIP:   "203.0.113.10",
	})
	if err != nil {
		t.Fatalf("StartDeviceAuthorization: %v", err)
	}
	if err = fedSvc.ApproveDeviceAuthorization(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}, start.UserCode, nil, "203.0.113.10"); err != nil {
		t.Fatalf("ApproveDeviceAuthorization: %v", err)
	}

	// Revocation watermark at or after approval timestamp blocks redemption even if the grant row is still APPROVED.
	if err = st.Users.BumpUserCredentialsRevokedAt(t.Context(), nil, user.ID, curTime); err != nil {
		t.Fatalf("BumpUserCredentialsRevokedAt: %v", err)
	}
	_, err = fedSvc.PollDeviceToken(t.Context(), start.DeviceCode, "203.0.113.10")
	_ = apperrtest.RequireCode(t, err, public.CodeDeviceExpiredToken)

	// A fresh grant approved strictly AFTER CredentialsRevokedAt still redeems cleanly.
	curTime = curTime.Add(time.Second)
	start2, err := fedSvc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName: "memoh-cli",
		Scopes:     []string{string(authctx.SelfRead)},
		ClientIP:   "203.0.113.10",
	})
	if err != nil {
		t.Fatalf("second StartDeviceAuthorization: %v", err)
	}
	if err = fedSvc.ApproveDeviceAuthorization(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}, start2.UserCode, nil, "203.0.113.10"); err != nil {
		t.Fatalf("second ApproveDeviceAuthorization: %v", err)
	}
	issued, err := fedSvc.PollDeviceToken(t.Context(), start2.DeviceCode, "203.0.113.10")
	if err != nil || issued.Token == "" {
		t.Fatalf("expected post-revocation device grant to redeem, got issued=%+v err=%v", issued, err)
	}
}

func TestDeviceFlowApproveAndRedeemCaptureLiveClientMeta(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	user := iamtest.NewTestUser()
	sess := public.Session{
		ID:        uuid.NewV4(),
		UserID:    user.ID,
		CreatedAt: now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
	}

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)

	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{PublicPerIP: 100})
	custSettings := shared.CustomerSettings{
		PATDefaultTTL: 24 * time.Hour,
		PATMaxTTL:     30 * 24 * time.Hour,
	}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, custSettings)
	credSvc := credential.New(credential.Deps{
		Tx:          tx,
		GlobalTx:    globalTx,
		SessionRepo: st.Sessions,
		PATs:        st.PATs,
		Sessions:    sessions,
		Security:    security,
		Policy:      policy,
		Clock:       clock,
		Settings:    custSettings,
	})
	fedSvc := federation.New(federation.Deps{
		Users:            st.Users,
		DeviceAuth:       st.DeviceAuth,
		CredSvc:          credSvc,
		Sessions:         sessions,
		Security:         security,
		Rates:            rates,
		Policy:           policy,
		Clock:            clock,
		CustomerSettings: custSettings,
		Settings: shared.FederationSettings{
			DeviceLifetime:     10 * time.Minute,
			DevicePollInterval: 5,
		},
	})

	start, err := fedSvc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName: "memoh-cli",
		Scopes:     []string{string(authctx.SelfRead)},
		ClientIP:   "198.51.100.77",
	})
	if err != nil {
		t.Fatalf("StartDeviceAuthorization: %v", err)
	}

	approveCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        user.ID.UUID(),
		SessionID:      public.FormatSessionID(sess.ID),
	}), authctx.ClientMeta{
		ClientIP:  "203.0.113.55",
		UserAgent: "ApproveBrowser/4.0",
	})
	if err = fedSvc.ApproveDeviceAuthorization(approveCtx, public.SessionActor{UserID: user.ID, SessionID: sess.ID}, start.UserCode, nil, "203.0.113.55"); err != nil {
		t.Fatalf("ApproveDeviceAuthorization: %v", err)
	}

	pollCtx := authctx.WithClientMeta(t.Context(), authctx.ClientMeta{
		ClientIP:  "198.51.100.77",
		UserAgent: "memoh-cli/1.2.3",
	})
	issued, err := fedSvc.PollDeviceToken(pollCtx, start.DeviceCode, "198.51.100.77")
	if err != nil || issued.Token == "" {
		t.Fatalf("PollDeviceToken = (%+v, %v)", issued, err)
	}

	evts := st.SecurityEvents.Events()
	if len(evts) != 2 {
		t.Fatalf("got %d security events, want 2: %+v", len(evts), evts)
	}
	if evts[0].Action != shared.AuditDeviceApprove || evts[0].IPMasked != "203.0.113.0/24" || evts[0].UserAgentSummary != "ApproveBrowser/4.0" {
		t.Errorf("approve event = (%q, %q, %q), want (%q, 203.0.113.0/24, ApproveBrowser/4.0)",
			evts[0].Action, evts[0].IPMasked, evts[0].UserAgentSummary, shared.AuditDeviceApprove)
	}
	if evts[1].Action != shared.AuditPATCreate || evts[1].IPMasked != "198.51.100.0/24" || evts[1].UserAgentSummary != "memoh-cli/1.2.3" {
		t.Errorf("redeem PAT event = (%q, %q, %q), want (%q, 198.51.100.0/24, memoh-cli/1.2.3)",
			evts[1].Action, evts[1].IPMasked, evts[1].UserAgentSummary, shared.AuditPATCreate)
	}
}
