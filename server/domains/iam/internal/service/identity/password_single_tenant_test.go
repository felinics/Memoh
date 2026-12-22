package identity_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type passwordHarness struct {
	st          *iamtest.MemStore
	tx          *dbtest.FakeTenantTransactor
	pub         *eventstest.FakePublisher
	admission   *iamtest.FakeSignupAdmissionHook
	tenantSvc   *tenant.Service
	factorSvc   *factor.Service
	identitySvc *identity.Service
	clock       shared.Clock
	settings    shared.CustomerSettings
}

func newPasswordHarness(t *testing.T, tenancy public.TenancyMode, admissionPolicy public.AdmissionPolicy, localPassword bool) *passwordHarness {
	t.Helper()
	now := time.Date(2026, 12, 7, 17, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	enq := &jobstest.FakeEnqueuer{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)

	totpKey := strings.Repeat("k", 32)
	kr, err := crypto.NewKeyringFromSecret("v1", totpKey, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret failed: %v", err)
	}
	settings := shared.CustomerSettings{
		TenancyMode:          tenancy,
		SingleTenantName:     "Memoh",
		SingleTenantSlug:     "default",
		Admission:            admissionPolicy,
		LocalPasswordEnabled: localPassword,
		PasswordMinLength:    12,
		PasswordMaxLength:    128,
		SessionTTL:           24 * time.Hour,
		InvitationTTL:        7 * 24 * time.Hour,
		TOTPIssuer:           "Memoh",
		TOTPEncryptionKey:    config.NewSecret(totpKey),
		TOTPKeyring:          kr,
		StepUpWindow:         5 * time.Minute,
		FirstFactorWindow:    15 * time.Minute,
	}
	admission := iamtest.NewFakeSignupAdmissionHook()
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 100, PublicPerEmail: 20, AuthAction: 20, Invite: 30,
	})
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	tenantSvc := tenant.New(tenant.Deps{
		Tx: tx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants, Invitations: st.Invitations,
		SignupAdmission: admission,
		Events:          pub, Jobs: enq, Flags: flags.NewStore(nil, nil), Sessions: sessions, Security: security,
		Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})
	factorSvc := factor.New(factor.Deps{
		Passkeys: st.Passkeys, MFA: st.MFA, Passwords: st.Passwords, SessionRepo: st.Sessions,
		OTP: st.OTP, Ceremonies: st.Ceremonies,
		OAuth: st.OAuth, Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
	})
	identitySvc := identity.New(identity.Deps{
		Tx: tx, Users: st.Users, Passwords: st.Passwords, InstanceState: st.InstanceState,
		Tenants: st.Tenants, TenantMembers: st.Tenants, SessionRepo: st.Sessions,
		OTP: st.OTP, EmailChanges: st.EmailChanges, Maintenance: st.Maintenance,
		Events: pub, SignupAdmission: admission,
		TenantSvc: tenantSvc, FactorSvc: factorSvc, Sessions: sessions, Security: security,
		Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})
	return &passwordHarness{
		st: st, tx: tx, pub: pub, admission: admission, tenantSvc: tenantSvc, factorSvc: factorSvc,
		identitySvc: identitySvc, clock: clock, settings: settings,
	}
}

func TestSingleTenantBootstrapCacheRaceAndManualInviteFlow(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newPasswordHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{AllowTenantInviteSignup: true}, true)

	// 1. Fresh single-tenant instance reports NeedsInitialSetup=true and no default tenant yet.
	needs, err := h.identitySvc.NeedsInitialSetup(ctx)
	if err != nil || !needs {
		t.Fatalf("NeedsInitialSetup before bootstrap = (%v, %v), want (true, nil)", needs, err)
	}
	if _, ok, dtErr := h.identitySvc.DefaultTenantID(ctx); dtErr != nil || ok {
		t.Fatalf("DefaultTenantID before bootstrap = (%v, %v), want (false, nil)", ok, dtErr)
	}

	// 2. First user bootstraps the instance as OWNER of the default tenant even under INVITE_ONLY.
	const ownerPass = "correct horse battery staple"
	first, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:       "Owner@Example.com",
		Password:    ownerPass,
		DisplayName: "First Owner",
		Client:      public.LoginClient{ClientIP: "198.51.100.1", UserAgent: "TestBrowser/1.0"},
	})
	if err != nil || first.Outcome != public.AuthOutcomeAuthenticated || first.Membership == nil {
		t.Fatalf("first RegisterWithPassword = (%+v, %v), want AUTHENTICATED", first, err)
	}
	defaultTenantID := first.Membership.Tenant.ID
	if first.Membership.Tenant.Slug != "default" || first.Membership.Tenant.DisplayName != "Memoh" || first.Membership.Member.Role != public.RoleOwner {
		t.Fatalf("unexpected bootstrapped default tenant membership: %+v", first.Membership)
	}
	if h.st.InstanceState.LockCalls() != 1 {
		t.Fatalf("LockInstanceBootstrap calls = %d, want 1", h.st.InstanceState.LockCalls())
	}

	// 3. Monotonic atomic cache: subsequent NeedsInitialSetup and DefaultTenantID never query DB again.
	callsAfterBootstrap := h.st.InstanceState.GetCalls()
	needs, err = h.identitySvc.NeedsInitialSetup(ctx)
	if err != nil || needs {
		t.Fatalf("NeedsInitialSetup after bootstrap = (%v, %v), want (false, nil)", needs, err)
	}
	gotTenantID, found, err := h.identitySvc.DefaultTenantID(ctx)
	if err != nil || !found || gotTenantID != defaultTenantID.UUID() {
		t.Fatalf("DefaultTenantID after bootstrap = (%s, %v, %v), want %s", gotTenantID, found, err, defaultTenantID)
	}
	if h.st.InstanceState.GetCalls() != callsAfterBootstrap {
		t.Fatalf("atomic cache missed: GetCalls grew from %d to %d", callsAfterBootstrap, h.st.InstanceState.GetCalls())
	}

	// 4. Uninvited second user under INVITE_ONLY gets INVITE_REQUIRED with NO user created and NO session issued.
	second, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "stranger@example.com",
		Password: "another strong passphrase",
		Client:   public.LoginClient{ClientIP: "198.51.100.2"},
	})
	if err != nil || second.Outcome != public.AuthOutcomeInviteRequired || second.SessionToken != "" || !second.User.ID.IsZero() {
		t.Fatalf("second uninvited RegisterWithPassword = (%+v, %v), want INVITE_REQUIRED with no user/session", second, err)
	}
	if _, exists := h.st.Users.Get(second.User.ID); exists {
		t.Fatal("stranger user unexpectedly persisted")
	}

	// 5. Owner creates a MANUAL_LINK invitation; invitee registers with password and joins default_tenant_id as MEMBER.
	ownerCtx := authctx.WithContext(ctx, authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        first.User.ID.UUID(),
		TenantID:       defaultTenantID.UUID(),
		SessionID:      public.FormatSessionID(first.Session.ID),
		Permissions:    public.PermissionsForRole(public.RoleOwner),
	})
	issued, err := h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{
		TenantID: defaultTenantID,
		ActorID:  first.User.ID,
		Email:    "invited@example.com",
		Role:     public.RoleMember,
	})
	if err != nil || issued.DeliveryMode != public.InvitationDeliveryModeManualLink {
		t.Fatalf("CreateInvitation(manual) = (%+v, %v)", issued, err)
	}
	inviteToken := strings.TrimPrefix(issued.ManualInvitePath, h.settings.TenantInvitePathPrefixOrDefault())
	invitedReg, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:                 "invited@example.com",
		Password:              "invited user passphrase!",
		DisplayName:           "Invited User",
		TenantInvitationToken: inviteToken,
		Client:                public.LoginClient{ClientIP: "198.51.100.3"},
	})
	if err != nil || invitedReg.Outcome != public.AuthOutcomeAuthenticated || invitedReg.Membership == nil {
		t.Fatalf("invited RegisterWithPassword = (%+v, %v)", invitedReg, err)
	}
	if invitedReg.Membership.Tenant.ID != defaultTenantID || invitedReg.Membership.Member.Role != public.RoleMember {
		t.Fatalf("invited user did not join default tenant as MEMBER: %+v", invitedReg.Membership)
	}

	// 6. Concurrent bootstrap race loser (winner initializes right as loser acquires advisory lock)
	// falls through to INVITE_REQUIRED with no user/session created.
	raceH := newPasswordHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{AllowTenantInviteSignup: true}, true)
	winnerTenantID := public.NewTenantID()
	raceH.st.InstanceState.OnLockBootstrap = func() {
		raceH.st.InstanceState.Seed(ports.InstanceState{DefaultTenantID: winnerTenantID, InitializedAt: raceH.clock.Now()})
	}
	loser, err := raceH.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "loser@example.com",
		Password: "race loser passphrase!",
		Client:   public.LoginClient{ClientIP: "198.51.100.4"},
	})
	if err != nil || loser.Outcome != public.AuthOutcomeInviteRequired || loser.SessionToken != "" || !loser.User.ID.IsZero() {
		t.Fatalf("concurrent bootstrap loser = (%+v, %v), want INVITE_REQUIRED with no user/session", loser, err)
	}
}

func TestSingleTenantOpenAdmissionJoinsDefaultTenantAsMember(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newPasswordHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true}, true)

	owner, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "first@example.com",
		Password: "first owner passphrase",
		Client:   public.LoginClient{ClientIP: "198.51.100.1"},
	})
	if err != nil || owner.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("first bootstrap failed: (%+v, %v)", owner, err)
	}
	defaultTenantID := owner.Membership.Tenant.ID

	second, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "second@example.com",
		Password: "second member passphrase",
		Client:   public.LoginClient{ClientIP: "198.51.100.2"},
	})
	if err != nil || second.Outcome != public.AuthOutcomeAuthenticated || second.Membership == nil {
		t.Fatalf("second OPEN register = (%+v, %v)", second, err)
	}
	if second.Membership.Tenant.ID != defaultTenantID || second.Membership.Member.Role != public.RoleMember {
		t.Fatalf("expected second OPEN user to join default tenant %s as MEMBER, got %+v", defaultTenantID, second.Membership)
	}
	// Duplicate email returns CodeEmailTaken.
	_, dupErr := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "second@example.com",
		Password: "another valid passphrase",
		Client:   public.LoginClient{ClientIP: "198.51.100.2"},
	})
	_ = apperrtest.RequireError(t, dupErr, apperr.KindConflict, public.CodeEmailTaken)
}

func TestPasswordLoginMFAChangeResetAndDisabledGuards(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newPasswordHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true}, true)

	// 1. Register and verify password login (unknown email, wrong password, correct password).
	const pass1 = "initial strong passphrase"
	reg, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "ada@example.com",
		Password: pass1,
		Client:   public.LoginClient{ClientIP: "198.51.100.1"},
	})
	if err != nil || reg.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("RegisterWithPassword failed: (%+v, %v)", reg, err)
	}

	_, err = h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
		Email: "unknown@example.com", Password: pass1, Client: public.LoginClient{ClientIP: "198.51.100.1"},
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeInvalidCredentials)

	_, err = h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
		Email: "ada@example.com", Password: "wrong passphrase value", Client: public.LoginClient{ClientIP: "198.51.100.1"},
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeInvalidCredentials)

	loggedIn, err := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
		Email: "ada@example.com", Password: pass1, Client: public.LoginClient{ClientIP: "198.51.100.2"},
	})
	if err != nil || loggedIn.Outcome != public.AuthOutcomeAuthenticated || loggedIn.User.ID != reg.User.ID {
		t.Fatalf("LoginWithPassword failed: (%+v, %v)", loggedIn, err)
	}

	// 2. ChangePassword with wrong current_password fails; valid current_password + RevokeOtherSessions succeeds.
	const pass2 = "rotated stronger passphrase!"
	actor := public.SessionActor{UserID: reg.User.ID, SessionID: loggedIn.Session.ID}
	err = h.identitySvc.ChangePassword(ctx, public.ChangePasswordInput{
		Actor: actor, CurrentPassword: "wrong current password", NewPassword: pass2,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeInvalidCredentials)

	if cpErr := h.identitySvc.ChangePassword(ctx, public.ChangePasswordInput{
		Actor: actor, CurrentPassword: pass1, NewPassword: pass2, RevokeOtherSessions: true,
	}); cpErr != nil {
		t.Fatalf("ChangePassword failed: %v", cpErr)
	}
	if h.st.Sessions.RevokeCalls() == 0 {
		t.Fatal("expected ChangePassword(RevokeOtherSessions=true) to revoke other sessions")
	}
	if !hasAlertKind(h.pub, public.SecurityAlertPasswordChanged) {
		t.Fatal("expected password_changed security alert after ChangePassword")
	}
	_, err = h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
		Email: "ada@example.com", Password: pass1, Client: public.LoginClient{ClientIP: "198.51.100.2"},
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeInvalidCredentials)

	// 3. LoginWithPassword respects enrolled TOTP MFA challenge chain.
	enroll, err := h.factorSvc.BeginTOTPEnrollment(ctx, actor)
	if err != nil {
		t.Fatalf("BeginTOTPEnrollment failed: %v", err)
	}
	code, err := totp.GenerateCode(enroll.SecretBase32, h.clock.Now())
	if err != nil {
		t.Fatalf("totp.GenerateCode failed: %v", err)
	}
	if _, confErr := h.factorSvc.ConfirmTOTPEnrollment(ctx, actor, code); confErr != nil {
		t.Fatalf("ConfirmTOTPEnrollment failed: %v", confErr)
	}
	mfaRes, err := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
		Email: "ada@example.com", Password: pass2, Client: public.LoginClient{ClientIP: "198.51.100.3"},
	})
	if err != nil || mfaRes.Outcome != public.AuthOutcomeMFARequired || mfaRes.MFATicket == "" {
		t.Fatalf("LoginWithPassword with TOTP = (%+v, %v), want MFA_REQUIRED with ticket", mfaRes, err)
	}

	// 4. ResetPasswordByEmail updates hash and revokes ALL sessions (including current).
	const pass3 = "operator reset passphrase 99"
	revokesBefore := h.st.Sessions.RevokeCalls()
	if resetErr := h.identitySvc.ResetPasswordByEmail(ctx, "ada@example.com", pass3); resetErr != nil {
		t.Fatalf("ResetPasswordByEmail failed: %v", resetErr)
	}
	if h.st.Sessions.RevokeCalls() <= revokesBefore {
		t.Fatal("expected ResetPasswordByEmail to revoke all active sessions")
	}
	if !hasAlertKind(h.pub, public.SecurityAlertPasswordReset) {
		t.Fatal("expected password_reset security alert after ResetPasswordByEmail")
	}
	// Login with pass3 reaches MFA gate (confirming pass3 verified cleanly).
	afterReset, err := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
		Email: "ada@example.com", Password: pass3, Client: public.LoginClient{ClientIP: "198.51.100.4"},
	})
	if err != nil || afterReset.Outcome != public.AuthOutcomeMFARequired {
		t.Fatalf("LoginWithPassword after ResetPasswordByEmail = (%+v, %v), want MFA_REQUIRED", afterReset, err)
	}

	// 5. Multi-tenant NeedsInitialSetup is always false and DefaultTenantID is always absent without querying DB.
	needs, err := h.identitySvc.NeedsInitialSetup(ctx)
	if err != nil || needs || h.st.InstanceState.GetCalls() != 0 {
		t.Fatalf("multi-tenant NeedsInitialSetup = (%v, %v) calls=%d, want (false, nil, 0)", needs, err, h.st.InstanceState.GetCalls())
	}

	// 6. Disabled local_password fails all 4 password operations with CodeAuthMethodDisabled.
	disabled := newPasswordHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{AllowTenantInviteSignup: true}, false)
	_, err = disabled.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{Email: "a@example.com", Password: pass1})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
	_, err = disabled.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{Email: "a@example.com", Password: pass1})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
	err = disabled.identitySvc.ChangePassword(ctx, public.ChangePasswordInput{Actor: actor, NewPassword: pass2})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
	err = disabled.identitySvc.ResetPasswordByEmail(ctx, "a@example.com", pass3)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)
}

func TestLoginWithPasswordRejectsOversizedAndInvalidUTF8Symmetrically(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newPasswordHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true}, true)
	_, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "timing@example.com",
		Password: "valid timing passphrase",
		Client:   public.LoginClient{ClientIP: "198.51.100.10"},
	})
	if err != nil {
		t.Fatalf("RegisterWithPassword failed: %v", err)
	}

	lookupsBefore := h.st.Passwords.LookupCalls()
	for _, badPassword := range []string{
		strings.Repeat("a", 5000),
		"\xff\xfeinvalid-utf8-password",
	} {
		_, loginErr := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
			Email:    "timing@example.com",
			Password: badPassword,
			Client:   public.LoginClient{ClientIP: "198.51.100.10"},
		})
		_ = apperrtest.RequireError(t, loginErr, apperr.KindUnauthenticated, public.CodeInvalidCredentials)
	}
	if h.st.Passwords.LookupCalls() != lookupsBefore {
		t.Fatalf("oversized/invalid-UTF-8 login queried password store %d times, want 0", h.st.Passwords.LookupCalls()-lookupsBefore)
	}
}

func TestChangePasswordRequiresAAL2StepUpWhenStrongMFAEnrolled(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newPasswordHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true}, true)

	const pass1 = "initial mfa passphrase!!"
	reg, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "mfa-user@example.com",
		Password: pass1,
		Client:   public.LoginClient{ClientIP: "198.51.100.20"},
	})
	if err != nil {
		t.Fatalf("RegisterWithPassword failed: %v", err)
	}
	sessA := public.SessionActor{UserID: reg.User.ID, SessionID: reg.Session.ID}

	// Session A completes AAL1 password step-up before TOTP is enrolled.
	if stepErr := h.factorSvc.VerifyStepUp(ctx, sessA, public.StepUpProof{Password: pass1}); stepErr != nil {
		t.Fatalf("VerifyStepUp(password) on session A failed: %v", stepErr)
	}

	// Session B logs in and enrolls TOTP, which elevates Session B to AAL2 and clears Session A's step_up_verified_at.
	loginB, err := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{
		Email:    "mfa-user@example.com",
		Password: pass1,
		Client:   public.LoginClient{ClientIP: "198.51.100.21"},
	})
	if err != nil || loginB.Outcome != public.AuthOutcomeAuthenticated {
		t.Fatalf("LoginWithPassword session B = (%+v, %v)", loginB, err)
	}
	sessB := public.SessionActor{UserID: reg.User.ID, SessionID: loginB.Session.ID}
	enroll, err := h.factorSvc.BeginTOTPEnrollment(ctx, sessB)
	if err != nil {
		t.Fatalf("BeginTOTPEnrollment failed: %v", err)
	}
	code, err := totp.GenerateCode(enroll.SecretBase32, h.clock.Now())
	if err != nil {
		t.Fatalf("totp.GenerateCode failed: %v", err)
	}
	if _, confErr := h.factorSvc.ConfirmTOTPEnrollment(ctx, sessB, code); confErr != nil {
		t.Fatalf("ConfirmTOTPEnrollment failed: %v", confErr)
	}

	storedA, err := h.st.Sessions.GetSessionByID(ctx, nil, reg.User.ID, sessA.SessionID)
	if err != nil {
		t.Fatalf("GetSessionByID(A) failed: %v", err)
	}
	if storedA.StepUpVerifiedAt != nil {
		t.Fatalf("expected ConfirmTOTPEnrollment to clear Session A step_up_verified_at, got %v", *storedA.StepUpVerifiedAt)
	}

	// Defense-in-depth: even if Session A holds a fresh AAL1 step_up_verified_at, GetMe hides step-up and
	// ChangePassword / DeleteMyAccount reject with CodeStepUpRequired.
	now := h.clock.Now()
	storedA.AAL = shared.AAL1
	storedA.StepUpVerifiedAt = &now
	h.st.Sessions.Seed(storedA)

	_, stepUpExpiresAt, err := h.identitySvc.GetMe(ctx, sessA.UserID, sessA.SessionID)
	if err != nil {
		t.Fatalf("GetMe(A) failed: %v", err)
	}
	if stepUpExpiresAt != nil {
		t.Fatalf("GetMe(A) with AAL1 + TOTP returned non-nil StepUpExpiresAt=%v, want nil", *stepUpExpiresAt)
	}
	err = h.identitySvc.ChangePassword(ctx, public.ChangePasswordInput{
		Actor: sessA, CurrentPassword: pass1, NewPassword: "downgrade attempt pass!!",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)

	err = h.identitySvc.DeleteMyAccount(ctx, sessA)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)

	// Session B has fresh AAL2 step-up from TOTP enrollment: wrong current_password still fails, valid succeeds.
	err = h.identitySvc.ChangePassword(ctx, public.ChangePasswordInput{
		Actor: sessB, CurrentPassword: "wrong current password", NewPassword: "rotated aal2 passphrase!",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeInvalidCredentials)

	if cpErr := h.identitySvc.ChangePassword(ctx, public.ChangePasswordInput{
		Actor: sessB, CurrentPassword: pass1, NewPassword: "rotated aal2 passphrase!",
	}); cpErr != nil {
		t.Fatalf("ChangePassword with AAL2 + valid current_password failed: %v", cpErr)
	}
}

func TestRegisterWithPasswordWaitlistDoesNotPolluteExistingUser(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newPasswordHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{WaitlistEnabled: true, AllowTenantInviteSignup: true}, true)

	first, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:             "owner@example.com",
		Password:          "owner bootstrap passphrase",
		DisplayName:       "Owner",
		TenantDisplayName: "Acme Lab",
		Client:            public.LoginClient{ClientIP: "198.51.100.30"},
	})
	if err != nil || first.Outcome != public.AuthOutcomeAuthenticated || first.Membership == nil {
		t.Fatalf("bootstrap RegisterWithPassword = (%+v, %v)", first, err)
	}
	// Single-tenant bootstrap honors explicit TenantDisplayName while retaining configured slug.
	if first.Membership.Tenant.DisplayName != "Acme Lab" || first.Membership.Tenant.Slug != "default" {
		t.Fatalf("bootstrapped tenant = %+v, want DisplayName=Acme Lab Slug=default", first.Membership.Tenant)
	}

	// Re-registering an already-registered email under WAITLIST must NOT create or mutate any waitlist entry.
	existing, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "owner@example.com",
		Password: "another strong passphrase",
		Client:   public.LoginClient{ClientIP: "198.51.100.31"},
	})
	if err != nil || existing.Outcome != public.AuthOutcomeWaitlistRequired || existing.SessionToken != "" {
		t.Fatalf("existing user RegisterWithPassword under WAITLIST = (%+v, %v), want WAITLIST_REQUIRED", existing, err)
	}
	if entries := h.admission.EnqueuedEmails(); len(entries) != 0 {
		t.Fatalf("waitlist entries after existing-user registration = %v, want 0", entries)
	}

	// Brand-new email under WAITLIST returns WAITLIST_REQUIRED and persists an unverified WAITING entry
	// via SignupAdmissionHook without ever issuing a verified admission ticket.
	h.admission.SetAdmissionTicket("opaque_ticket_should_never_issue", nil)
	prospect, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:       "prospect@example.com",
		Password:    "prospect strong passphrase",
		DisplayName: "Prospect",
		Client:      public.LoginClient{ClientIP: "198.51.100.32"},
	})
	if err != nil || prospect.Outcome != public.AuthOutcomeWaitlistRequired || prospect.SessionToken != "" || prospect.AdmissionTicket != "" {
		t.Fatalf("new user RegisterWithPassword under WAITLIST = (%+v, %v), want WAITLIST_REQUIRED without ticket", prospect, err)
	}
	if entries := h.admission.EnqueuedEmails(); len(entries) != 1 || entries[0] != "prospect@example.com" {
		t.Fatalf("waitlist entries after prospect registration = %v", entries)
	}
	if inputs := h.admission.EnqueuedInputs(); len(inputs) != 1 || inputs[0].EmailVerified {
		t.Fatalf("expected unverified restricted signup input for password registration, got %+v", inputs)
	}
	if issued := h.admission.IssuedAdmissionTickets(); len(issued) != 0 {
		t.Fatalf("RegisterWithPassword must never issue an admission ticket, got %+v", issued)
	}
}

func TestRegisterWithPasswordBogusInviteTokenPreventsEmailEnumeration(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("invite_only", func(t *testing.T) {
		t.Parallel()
		h := newPasswordHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{AllowTenantInviteSignup: true}, true)
		owner, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "victim strong passphrase", Client: public.LoginClient{ClientIP: "198.51.100.40"},
		})
		if err != nil || owner.Outcome != public.AuthOutcomeAuthenticated || owner.Membership == nil {
			t.Fatalf("bootstrap failed: (%+v, %v)", owner, err)
		}

		// Bogus invite token MUST produce identical INVITE_REQUIRED for existing vs unknown email.
		for _, email := range []string{"victim@example.com", "unknown@example.com"} {
			res, regErr := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
				Email: email, Password: "probe strong passphrase", TenantInvitationToken: "bogus-token-x",
				Client: public.LoginClient{ClientIP: "198.51.100.41"},
			})
			if regErr != nil || res.Outcome != public.AuthOutcomeInviteRequired || res.SessionToken != "" {
				t.Fatalf("INVITE_ONLY bogus invite for %s = (%+v, %v), want INVITE_REQUIRED", email, res, regErr)
			}
		}

		ownerCtx := authctx.WithContext(ctx, authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			ActorID:        owner.User.ID.UUID(),
			TenantID:       owner.Membership.Tenant.ID.UUID(),
			SessionID:      public.FormatSessionID(owner.Session.ID),
			Permissions:    public.PermissionsForRole(public.RoleOwner),
		})

		// A valid pending invitation issued for a DIFFERENT email must also fail closed as INVITE_REQUIRED.
		otherIssued, err := h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{
			TenantID: owner.Membership.Tenant.ID, ActorID: owner.User.ID, Email: "other@example.com", Role: public.RoleMember,
		})
		if err != nil {
			t.Fatalf("CreateInvitation(other) failed: %v", err)
		}
		otherToken := strings.TrimPrefix(otherIssued.ManualInvitePath, h.settings.TenantInvitePathPrefixOrDefault())
		wrongEmailRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "probe strong passphrase", TenantInvitationToken: otherToken,
			Client: public.LoginClient{ClientIP: "198.51.100.41"},
		})
		if err != nil || wrongEmailRes.Outcome != public.AuthOutcomeInviteRequired || wrongEmailRes.SessionToken != "" {
			t.Fatalf("INVITE_ONLY mismatched-email invite for existing user = (%+v, %v), want INVITE_REQUIRED", wrongEmailRes, err)
		}

		// Valid pending invitation token bound to an existing email still returns CodeEmailTaken.
		issued, err := h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{
			TenantID: owner.Membership.Tenant.ID, ActorID: owner.User.ID, Email: "victim@example.com", Role: public.RoleMember,
		})
		if err != nil {
			t.Fatalf("CreateInvitation failed: %v", err)
		}
		validToken := strings.TrimPrefix(issued.ManualInvitePath, h.settings.TenantInvitePathPrefixOrDefault())
		_, dupErr := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "probe strong passphrase", TenantInvitationToken: validToken,
			Client: public.LoginClient{ClientIP: "198.51.100.41"},
		})
		_ = apperrtest.RequireError(t, dupErr, apperr.KindConflict, public.CodeEmailTaken)
	})

	t.Run("waitlist", func(t *testing.T) {
		t.Parallel()
		h := newPasswordHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{WaitlistEnabled: true, AllowTenantInviteSignup: true}, true)
		owner, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "victim strong passphrase", Client: public.LoginClient{ClientIP: "198.51.100.42"},
		})
		if err != nil || owner.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("bootstrap failed: (%+v, %v)", owner, err)
		}

		// Bogus invite token for existing email returns WAITLIST_REQUIRED with zero waitlist writes.
		existingRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "probe strong passphrase", TenantInvitationToken: "bogus-token-x",
			Client: public.LoginClient{ClientIP: "198.51.100.43"},
		})
		if err != nil || existingRes.Outcome != public.AuthOutcomeWaitlistRequired || existingRes.SessionToken != "" {
			t.Fatalf("WAITLIST bogus invite for existing email = (%+v, %v), want WAITLIST_REQUIRED", existingRes, err)
		}
		if entries := h.admission.EnqueuedEmails(); len(entries) != 0 {
			t.Fatalf("waitlist entries after existing-email bogus invite = %v, want 0", entries)
		}

		// Unknown email with bogus invite token returns identical WAITLIST_REQUIRED.
		unknownRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "unknown@example.com", Password: "probe strong passphrase", TenantInvitationToken: "bogus-token-x",
			Client: public.LoginClient{ClientIP: "198.51.100.43"},
		})
		if err != nil || unknownRes.Outcome != public.AuthOutcomeWaitlistRequired || unknownRes.SessionToken != "" {
			t.Fatalf("WAITLIST bogus invite for unknown email = (%+v, %v), want WAITLIST_REQUIRED", unknownRes, err)
		}
	})

	t.Run("open", func(t *testing.T) {
		t.Parallel()
		h := newPasswordHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true}, true)
		owner, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "victim strong passphrase", Client: public.LoginClient{ClientIP: "198.51.100.44"},
		})
		if err != nil || owner.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("bootstrap failed: (%+v, %v)", owner, err)
		}

		// Under OPEN, bogus invite token MUST return identical CodeTenantInvitationNotFound for existing vs unknown email.
		for _, email := range []string{"victim@example.com", "unknown@example.com"} {
			_, regErr := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
				Email: email, Password: "probe strong passphrase", TenantInvitationToken: "bogus-token-x",
				Client: public.LoginClient{ClientIP: "198.51.100.45"},
			})
			_ = apperrtest.RequireError(t, regErr, apperr.KindNotFound, public.CodeTenantInvitationNotFound)
		}

		// Without an invite token under OPEN, duplicate email returns CodeEmailTaken.
		_, dupErr := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "probe strong passphrase",
			Client: public.LoginClient{ClientIP: "198.51.100.45"},
		})
		_ = apperrtest.RequireError(t, dupErr, apperr.KindConflict, public.CodeEmailTaken)
	})
}

func hasAlertKind(pub *eventstest.FakePublisher, kind public.SecurityAlertKind) bool {
	return slices.ContainsFunc(pub.Events, func(env events.Envelope) bool {
		alert, ok := env.Data.(public.SecurityAlertV1)
		return env.Type == public.EventSecurityAlertV1 && ok && alert.AlertKind == kind
	})
}

func TestChangePasswordRecordsLiveClientMetaNotStaleSession(t *testing.T) {
	t.Parallel()

	h := newPasswordHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true}, true)
	const pass1 = "initial live meta passphrase!"

	reg, err := h.identitySvc.RegisterWithPassword(t.Context(), public.RegisterWithPasswordInput{
		Email:    "change-meta@example.com",
		Password: pass1,
		Client:   public.LoginClient{ClientIP: "198.51.100.12", UserAgent: "OldLoginBrowser/1.0"},
	})
	if err != nil {
		t.Fatalf("RegisterWithPassword failed: %v", err)
	}
	if reg.Session.IPMasked != "198.51.100.0/24" || reg.Session.UserAgentSummary != "OldLoginBrowser/1.0" {
		t.Fatalf("unexpected initial session meta: %+v", reg.Session)
	}

	liveCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        reg.User.ID.UUID(),
		SessionID:      public.FormatSessionID(reg.Session.ID),
	}), authctx.ClientMeta{
		ClientIP:  "203.0.113.88",
		UserAgent: "LiveChangeBrowser/2.0",
	})
	if err = h.identitySvc.ChangePassword(liveCtx, public.ChangePasswordInput{
		Actor:           public.SessionActor{UserID: reg.User.ID, SessionID: reg.Session.ID},
		CurrentPassword: pass1,
		NewPassword:     "rotated live meta passphrase!",
	}); err != nil {
		t.Fatalf("ChangePassword failed: %v", err)
	}

	evts := h.st.SecurityEvents.Events()
	var changeEvt *ports.AuthSecurityEvent
	for i := range evts {
		if evts[i].Action == shared.AuditPasswordChange {
			changeEvt = &evts[i]
		}
	}
	if changeEvt == nil {
		t.Fatalf("expected %s event, got %+v", shared.AuditPasswordChange, evts)
	}
	if changeEvt.IPMasked != "203.0.113.0/24" || changeEvt.UserAgentSummary != "LiveChangeBrowser/2.0" {
		t.Fatalf("ChangePassword recorded (%q, %q), want live (203.0.113.0/24, LiveChangeBrowser/2.0)", changeEvt.IPMasked, changeEvt.UserAgentSummary)
	}
}
