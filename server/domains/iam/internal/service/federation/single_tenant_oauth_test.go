package federation_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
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

func newSingleTenantOAuthHarness(t *testing.T, admission public.AdmissionPolicy) (*federation.Service, *identity.Service, *iamtest.StubIdentityProvider, *iamtest.MemStore) {
	t.Helper()
	now := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	enq := &jobstest.FakeEnqueuer{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{
		TenancyMode:      public.TenancyModeSingle,
		SingleTenantName: "Memoh",
		SingleTenantSlug: "default",
		Admission:        admission,
		SessionTTL:       24 * time.Hour,
	}
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 100, PublicPerEmail: 20, AuthAction: 20, Invite: 30,
	})
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	tenantSvc := tenant.New(tenant.Deps{
		Tx: tx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants, Invitations: st.Invitations,
		Events: pub, Jobs: enq, Flags: flags.NewStore(nil, nil), Sessions: sessions, Security: security,
		Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})
	factorSvc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		OTP: st.OTP, Ceremonies: st.Ceremonies,
		OAuth: st.OAuth, Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
	})
	credSvc := credential.New(credential.Deps{
		Tx: tx, GlobalTx: globalTx, Tenants: st.Tenants, TenantMembers: st.Tenants,
		SessionRepo: st.Sessions, TenantAPIKeys: st.TenantAPIKeys, PATs: st.PATs,
		Sessions: sessions, Security: security, Policy: policy, Clock: clock, Settings: settings,
	})
	identitySvc := identity.New(identity.Deps{
		Tx: tx, Users: st.Users, Passwords: st.Passwords, InstanceState: st.InstanceState,
		Tenants: st.Tenants, TenantMembers: st.Tenants,
		SessionRepo: st.Sessions, OTP: st.OTP, EmailChanges: st.EmailChanges, Maintenance: st.Maintenance,
		Events:    pub,
		TenantSvc: tenantSvc, FactorSvc: factorSvc, Sessions: sessions, Security: security,
		Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})

	oidcProv := &iamtest.StubIdentityProvider{
		ProviderName:  "oidc",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		AuthEmail:     true,
		AutoLink:      true,
	}
	reg, err := iamspi.NewIdentityProviderRegistry(oidcProv)
	if err != nil {
		t.Fatalf("NewIdentityProviderRegistry failed: %v", err)
	}
	fedSvc := federation.New(federation.Deps{
		Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants, OAuth: st.OAuth, Ceremonies: st.Ceremonies,
		Providers: reg, FactorSvc: factorSvc, CredSvc: credSvc, IdentitySvc: identitySvc,
		Sessions: sessions, Security: security, Rates: rates, Policy: policy, Clock: clock,
		CustomerSettings: settings,
	})
	return fedSvc, identitySvc, oidcProv, st
}

func runCustomerOIDCSignIn(t *testing.T, fedSvc *federation.Service, oidcProv *iamtest.StubIdentityProvider, sub, email, name string) public.OAuthLogin {
	t.Helper()
	ctx := t.Context()
	var capturedState string
	oidcProv.AuthURLFn = func(_ context.Context, state, _, _ string) (string, error) {
		capturedState = state
		return "https://idp.example.com/authorize?state=" + state, nil
	}
	oidcProv.ExchangeIdentity = iamspi.ExternalAuthIdentity{
		Issuer:             "https://idp.example.com",
		Subject:            sub,
		Email:              email,
		DisplayName:        name,
		EmailVerified:      true,
		AuthoritativeEmail: true,
	}
	start, err := fedSvc.StartOAuth(ctx, "oidc", "/", "", "", "en-US", "198.51.100.1", "en-US")
	if err != nil {
		t.Fatalf("StartOAuth failed: %v", err)
	}
	out, consumed, err := fedSvc.FinishOAuth(ctx, public.OAuthCallbackInput{
		Provider:       "oidc",
		State:          capturedState,
		Code:           "auth-code-" + sub,
		BrowserBinding: start.BrowserBinding,
		ClientIP:       "198.51.100.1",
	})
	if err != nil || !consumed {
		t.Fatalf("FinishOAuth(%s) = (%+v, consumed=%v, err=%v)", sub, out, consumed, err)
	}
	return out
}

func TestSingleTenantOAuthFirstUserBootstrapAndPostInitAdmission(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	// 1. Under invite-only admission, first OIDC user bootstraps the default tenant as OWNER; second uninvited user gets INVITE_REQUIRED.
	fedInv, idInv, provInv, stInv := newSingleTenantOAuthHarness(t, public.AdmissionPolicy{AllowTenantInviteSignup: true})
	first := runCustomerOIDCSignIn(t, fedInv, provInv, "sub-1", "owner@example.com", "OIDC Owner")
	if first.Outcome != public.AuthOutcomeAuthenticated || first.Membership == nil || first.Membership.Tenant.Slug != "default" || first.Membership.Tenant.DisplayName != "Memoh" || first.Membership.Member.Role != public.RoleOwner {
		t.Fatalf("first OIDC single-tenant bootstrap = %+v, want OWNER of default tenant", first)
	}
	if first.Session.AAL != shared.AAL1 || first.Session.StepUpVerifiedAt == nil {
		t.Fatalf("expected fresh OAuth signup to grant an AAL1 step-up window, got AAL=%q StepUpVerifiedAt=%v", first.Session.AAL, first.Session.StepUpVerifiedAt)
	}
	returning := runCustomerOIDCSignIn(t, fedInv, provInv, "sub-1", "owner@example.com", "OIDC Owner")
	if returning.Outcome != public.AuthOutcomeAuthenticated || returning.Session.AAL != shared.AAL1 || returning.Session.StepUpVerifiedAt == nil {
		t.Fatalf("expected fresh interactive OAuth login to grant an AAL1 step-up window, got %+v", returning.Session)
	}
	needs, err := idInv.NeedsInitialSetup(ctx)
	if err != nil || needs {
		t.Fatalf("NeedsInitialSetup after OIDC bootstrap = (%v, %v), want false", needs, err)
	}
	if _, ok := stInv.InstanceState.State(); !ok {
		t.Fatal("expected iam_instance_state row persisted after OIDC bootstrap")
	}

	secondInv := runCustomerOIDCSignIn(t, fedInv, provInv, "sub-2", "outsider@example.com", "Outsider")
	if secondInv.Outcome != public.AuthOutcomeInviteRequired || !secondInv.User.ID.IsZero() {
		t.Fatalf("second uninvited OIDC user under invite-only admission = %+v, want INVITE_REQUIRED", secondInv)
	}

	// 2. Under open signup, first OIDC user becomes OWNER; second OIDC user joins the default tenant as MEMBER (no personal tenant).
	fedOpen, _, provOpen, _ := newSingleTenantOAuthHarness(t, public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true})
	openFirst := runCustomerOIDCSignIn(t, fedOpen, provOpen, "sub-a", "owner-open@example.com", "Open Owner")
	defaultTenantID := openFirst.Membership.Tenant.ID

	openSecond := runCustomerOIDCSignIn(t, fedOpen, provOpen, "sub-b", "member-open@example.com", "Open Member")
	if openSecond.Outcome != public.AuthOutcomeAuthenticated || openSecond.Membership == nil {
		t.Fatalf("second OPEN OIDC user = %+v, want AUTHENTICATED", openSecond)
	}
	if openSecond.Membership.Tenant.ID != defaultTenantID || openSecond.Membership.Member.Role != public.RoleMember {
		t.Fatalf("expected second OPEN OIDC user to join %s as MEMBER, got %+v", defaultTenantID, openSecond.Membership)
	}

	// 3. IdP cancel (?error=access_denied without code) consumes state and returns CodeOAuthCanceled with ReturnTo.
	var cancelState string
	provOpen.AuthURLFn = func(_ context.Context, state, _, _ string) (string, error) {
		cancelState = state
		return "https://idp.example.com/authorize?state=" + state, nil
	}
	startCancel, err := fedOpen.StartOAuth(ctx, "oidc", "/settings/account", "", "", "en-US", "198.51.100.1", "en-US")
	if err != nil {
		t.Fatalf("StartOAuth(cancel): %v", err)
	}
	cancelOut, consumed, cancelErr := fedOpen.FinishOAuth(ctx, public.OAuthCallbackInput{
		Provider:       "oidc",
		State:          cancelState,
		ProviderError:  "access_denied",
		BrowserBinding: startCancel.BrowserBinding,
		ClientIP:       "198.51.100.1",
	})
	if !consumed || cancelOut.ReturnTo != "/settings/account" || cancelOut.Provider != "oidc" {
		t.Fatalf("FinishOAuth(cancel) metadata = (%+v, consumed=%v, err=%v)", cancelOut, consumed, cancelErr)
	}
	if cancelErr == nil || !strings.Contains(cancelErr.Error(), public.CodeOAuthCanceled) {
		t.Fatalf("expected CodeOAuthCanceled, got %v", cancelErr)
	}
}
