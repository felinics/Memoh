package identity_test

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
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
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type signupHarness struct {
	st          *iamtest.MemStore
	admission   *iamtest.FakeSignupAdmissionHook
	tenantSvc   *tenant.Service
	identitySvc *identity.Service
	now         time.Time
	otpPepper   string
	settings    shared.CustomerSettings
}

func newSignupHarness(
	t *testing.T,
	tenancy public.TenancyMode,
	admissionPolicy public.AdmissionPolicy,
	docs []public.LegalDocument,
) *signupHarness {
	t.Helper()
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	st.Ceremonies = iamtest.NewCeremonyRepo(func() time.Time { return now })
	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	enq := &jobstest.FakeEnqueuer{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	pepper := "test-otp-pepper-at-least-16-bytes"

	totpKey := strings.Repeat("k", 32)
	kr, err := crypto.NewKeyringFromSecret("v1", totpKey, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret: %v", err)
	}
	settings := shared.CustomerSettings{
		TenancyMode:               tenancy,
		SingleTenantName:          "Memoh",
		SingleTenantSlug:          "default",
		Admission:                 admissionPolicy,
		RequireSignupConfirmation: true,
		RequiredLegalDocuments:    docs,
		SignupTicketTTL:           15 * time.Minute,
		LocalPasswordEnabled:      true,
		PasswordMinLength:         12,
		PasswordMaxLength:         128,
		OTPPepper:                 config.NewSecret(pepper),
		OTPTTL:                    10 * time.Minute,
		OTPMaxAttempts:            5,
		SessionTTL:                24 * time.Hour,
		InvitationTTL:             7 * 24 * time.Hour,
		TOTPIssuer:                "Memoh",
		TOTPEncryptionKey:         config.NewSecret(totpKey),
		TOTPKeyring:               kr,
		StepUpWindow:              5 * time.Minute,
		FirstFactorWindow:         15 * time.Minute,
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
		Sessions: sessions, Security: security, Mailer: mailer, Rates: rates, Policy: policy, Clock: clock, Settings: settings,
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
		Mailer: mailer, Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})
	return &signupHarness{
		st:          st,
		admission:   admission,
		tenantSvc:   tenantSvc,
		identitySvc: identitySvc,
		now:         now,
		otpPepper:   pepper,
		settings:    settings,
	}
}

func (h *signupHarness) seedOTP(t *testing.T, email, code string) uuid.UUID {
	t.Helper()
	cid := uuid.NewV4()
	normEmail := strings.ToLower(strings.TrimSpace(email))
	mac := crypto.HMACSHA256([]byte(h.otpPepper), cid.String()+"\x00"+normEmail+"\x00"+code)
	ch, err := domain.NewOTPChallenge(cid, normEmail, "LOGIN", mac, 5, 10*time.Minute, "en-US", h.now)
	if err != nil {
		t.Fatalf("NewOTPChallenge: %v", err)
	}
	if createErr := h.st.OTP.CreateOTPChallenge(t.Context(), nil, ch.Record); createErr != nil {
		t.Fatalf("CreateOTPChallenge: %v", createErr)
	}
	return cid
}

func TestOTPPreSignupConsentValidationBeforeBurnAtomicProvisionAndReplay(t *testing.T) {
	t.Parallel()

	docs := []public.LegalDocument{
		{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/legal/terms"},
		{Type: "privacy_policy", Version: "2026-12-01", URL: "https://example.com/legal/privacy"},
	}
	h := newSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true}, docs)
	ctx := t.Context()

	// 1. VerifyEmailOTP for a new email consumes the OTP first, provisions NO user, and issues a SignupTicket.
	cid := h.seedOTP(t, "alice@example.com", "123456")
	verifyRes, err := h.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID:       cid,
		Email:             "alice@example.com",
		Code:              "123456",
		UserDisplayName:   "Alice",
		TenantDisplayName: "Alice Lab",
		ClientIP:          "203.0.113.10",
		UserAgent:         "Mozilla/5.0 TestBrowser",
	})
	if err != nil {
		t.Fatalf("VerifyEmailOTP: %v", err)
	}
	if verifyRes.Outcome != public.AuthOutcomeSignupRequired || !public.IsSignupTicketShape(verifyRes.SignupTicket) {
		t.Fatalf("unexpected VerifyEmailOTP result: outcome=%q ticket=%q", verifyRes.Outcome, verifyRes.SignupTicket)
	}
	if verifyRes.SessionToken != "" || !verifyRes.User.ID.IsZero() {
		t.Fatal("VerifyEmailOTP must not provision a user or session before CompleteSignup")
	}
	if len(h.st.LegalAcceptances.All()) != 0 {
		t.Fatal("no legal acceptances should exist before CompleteSignup")
	}

	// 2. OTP challenge was atomically consumed — replaying the OTP code fails.
	_, replayOTPErr := h.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID: cid,
		Email:       "alice@example.com",
		Code:        "123456",
		ClientIP:    "203.0.113.10",
	})
	_ = apperrtest.RequireCode(t, replayOTPErr, public.CodeOTPInvalid)

	// 3. GetPendingSignup returns verified email, CREATE_PERSONAL tenant mode, and live required legal documents.
	pending, err := h.identitySvc.GetPendingSignup(ctx, verifyRes.SignupTicket, "203.0.113.10")
	if err != nil {
		t.Fatalf("GetPendingSignup: %v", err)
	}
	if pending.Email != "alice@example.com" ||
		pending.AuthMethod != "EMAIL_OTP" ||
		pending.SuggestedDisplayName != "Alice" ||
		pending.SuggestedTenantName != "Alice Lab" ||
		pending.TenantMode != public.SignupTenantModeCreatePersonal ||
		len(pending.RequiredLegalDocuments) != 2 {
		t.Fatalf("unexpected PendingSignup: %+v", pending)
	}

	// 4. Validation-before-burn: missing, stale, duplicate, or unknown agreements fail WITHOUT burning the ticket.
	invalidAgreements := [][]public.AcceptedLegalDocument{
		nil,
		{{Type: "terms_of_service", Version: "2026-12-01"}},
		{
			{Type: "terms_of_service", Version: "2025-01-01"},
			{Type: "privacy_policy", Version: "2026-12-01"},
		},
		{
			{Type: "terms_of_service", Version: "2026-12-01"},
			{Type: "terms_of_service", Version: "2026-12-01"},
			{Type: "privacy_policy", Version: "2026-12-01"},
		},
		{
			{Type: "terms_of_service", Version: "2026-12-01"},
			{Type: "privacy_policy", Version: "2026-12-01"},
			{Type: "unknown_doc", Version: "1"},
		},
	}
	for i, bad := range invalidAgreements {
		_, consumed, completeErr := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
			SignupTicket:       verifyRes.SignupTicket,
			AcceptedAgreements: bad,
			Client:             public.LoginClient{ClientIP: "203.0.113.10", UserAgent: "TestBrowser/1.0"},
		})
		_ = apperrtest.RequireError(t, completeErr, apperr.KindInvalidInput, public.CodeLegalAcceptanceRequired)
		if consumed || h.st.Ceremonies.SignupTicketCount() != 1 {
			t.Fatalf("case %d burned signup ticket prematurely: consumed=%v count=%d", i, consumed, h.st.Ceremonies.SignupTicketCount())
		}
	}

	// 5. Invalid display_name (control char) also fails WITHOUT burning the ticket.
	_, badNameConsumed, badNameErr := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
		SignupTicket: verifyRes.SignupTicket,
		DisplayName:  "Alice\nBad",
		AcceptedAgreements: []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
			{Type: "privacy_policy", Version: "2026-12-01"},
		},
		Client: public.LoginClient{ClientIP: "203.0.113.10", UserAgent: "TestBrowser/1.0"},
	})
	_ = apperrtest.RequireError(t, badNameErr, apperr.KindInvalidInput, public.CodeInvalidInput)
	if badNameConsumed || h.st.Ceremonies.SignupTicketCount() != 1 {
		t.Fatalf("invalid display_name burned signup ticket prematurely: consumed=%v", badNameConsumed)
	}

	// 6. Valid CompleteSignup atomically consumes ticket, provisions user+tenant+session, and records legal acceptances.
	completed, consumedOK, err := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
		SignupTicket:      verifyRes.SignupTicket,
		DisplayName:       "Alice Confirmed",
		TenantDisplayName: "Alice Tenant",
		AcceptedAgreements: []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
			{Type: "privacy_policy", Version: "2026-12-01"},
		},
		Client: public.LoginClient{ClientIP: "203.0.113.42", UserAgent: "TestBrowser/2.0"},
	})
	if err != nil || !consumedOK {
		t.Fatalf("CompleteSignup: consumed=%v err=%v", consumedOK, err)
	}
	if completed.Outcome != public.AuthOutcomeAuthenticated ||
		completed.User.DisplayName != "Alice Confirmed" ||
		!public.IsSessionTokenShape(completed.SessionToken) ||
		len(completed.Tenants) != 1 ||
		completed.Tenants[0].Tenant.DisplayName != "Alice Tenant" {
		t.Fatalf("unexpected CompleteSignup result: %+v", completed)
	}
	if !regexp.MustCompile(`^alice-tenant-[0-9a-hjkmnp-tv-z]{6}$`).MatchString(completed.Tenants[0].Tenant.Slug) {
		t.Fatalf("expected auto-derived initial tenant slug from TenantDisplayName, got %q", completed.Tenants[0].Tenant.Slug)
	}
	acceptances := h.st.LegalAcceptances.All()
	if len(acceptances) != 2 {
		t.Fatalf("legal acceptances len = %d, want 2", len(acceptances))
	}
	for _, acc := range acceptances {
		if acc.UserID != completed.User.ID ||
			acc.SignupMethod != "EMAIL_OTP" ||
			acc.IPMasked != "203.0.113.0/24" ||
			acc.UserAgentSummary != "TestBrowser/2.0" ||
			acc.DocumentURL == "" {
			t.Fatalf("unexpected legal acceptance row: %+v", acc)
		}
	}

	// 7. Replaying consumed signup ticket fails with CodeSignupTicketInvalid.
	_, replayConsumed, replayErr := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
		SignupTicket: verifyRes.SignupTicket,
		AcceptedAgreements: []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
			{Type: "privacy_policy", Version: "2026-12-01"},
		},
		Client: public.LoginClient{ClientIP: "203.0.113.42"},
	})
	_ = apperrtest.RequireCode(t, replayErr, public.CodeSignupTicketInvalid)
	if replayConsumed {
		t.Fatal("replaying already-consumed ticket must report consumed=false")
	}

	// 8. Existing active user logging in via OTP NEVER gets routed to SignupTicket.
	cid2 := h.seedOTP(t, "alice@example.com", "654321")
	loginRes, err := h.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID: cid2,
		Email:       "alice@example.com",
		Code:        "654321",
		ClientIP:    "203.0.113.42",
	})
	if err != nil {
		t.Fatalf("existing user VerifyEmailOTP: %v", err)
	}
	if loginRes.Outcome != public.AuthOutcomeAuthenticated || loginRes.SignupTicket != "" {
		t.Fatalf("existing user must authenticate directly without SignupTicket: %+v", loginRes)
	}
}

func TestCompleteSignupConcurrentDoubleSubmitAllowsStrictlyOneWinner(t *testing.T) {
	t.Parallel()

	docs := []public.LegalDocument{
		{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/terms"},
	}
	h := newSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true}, docs)
	ctx := t.Context()

	cid := h.seedOTP(t, "race@example.com", "111222")
	issued, err := h.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID: cid,
		Email:       "race@example.com",
		Code:        "111222",
		ClientIP:    "198.51.100.5",
	})
	if err != nil || issued.Outcome != public.AuthOutcomeSignupRequired {
		t.Fatalf("VerifyEmailOTP = (%+v, %v)", issued, err)
	}

	var winners atomic.Int32
	var invalidErrs atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			res, consumed, cErr := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
				SignupTicket: issued.SignupTicket,
				AcceptedAgreements: []public.AcceptedLegalDocument{
					{Type: "terms_of_service", Version: "2026-12-01"},
				},
				Client: public.LoginClient{ClientIP: "198.51.100.5"},
			})
			if cErr == nil && consumed && res.Outcome == public.AuthOutcomeAuthenticated {
				winners.Add(1)
				return
			}
			if ae, ok := errors.AsType[*apperr.Error](cErr); ok && ae.Code == public.CodeSignupTicketInvalid {
				invalidErrs.Add(1)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 || invalidErrs.Load() != 7 {
		t.Fatalf("concurrent CompleteSignup winners=%d invalidErrs=%d, want 1 and 7", winners.Load(), invalidErrs.Load())
	}
}

func TestSignupConsentAdmissionDeniedCancelTenantInviteSingleTenantAndPasswordParity(t *testing.T) {
	t.Parallel()

	docs := []public.LegalDocument{
		{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/terms"},
	}
	ctx := t.Context()

	// 1. Denied admission (INVITE_REQUIRED) NEVER issues a SignupTicket.
	hClosed := newSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: false, AllowTenantInviteSignup: true}, docs)
	cid := hClosed.seedOTP(t, "blocked@example.com", "333444")
	blockedRes, err := hClosed.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID: cid,
		Email:       "blocked@example.com",
		Code:        "333444",
		ClientIP:    "198.51.100.20",
	})
	if err != nil {
		t.Fatalf("VerifyEmailOTP blocked: %v", err)
	}
	if blockedRes.Outcome != public.AuthOutcomeInviteRequired || blockedRes.SignupTicket != "" || hClosed.st.Ceremonies.SignupTicketCount() != 0 {
		t.Fatalf("denied admission must never issue signup ticket: %+v count=%d", blockedRes, hClosed.st.Ceremonies.SignupTicketCount())
	}

	// 2. Tenant invitation signup: GetPendingSignup reports JOIN_INVITED_TENANT + tenant name, Cancel keeps invitation PENDING.
	founder := iamtest.NewTestUser()
	founderTenant := iamtest.NewTestTenant(founder.ID)
	founderTenant.DisplayName = "Acme Research"
	hClosed.st.Users.Seed(founder)
	hClosed.st.Tenants.SeedTenant(founderTenant)
	hClosed.st.Tenants.SeedMember(public.TenantMember{TenantID: founderTenant.ID, UserID: founder.ID, Role: public.RoleOwner})
	invToken, _, invDigest, err := crypto.GenerateStructuredToken(public.TenantInvitationTokenPrefix, 32)
	if err != nil {
		t.Fatal(err)
	}
	_, err = hClosed.st.Invitations.InsertTenantInvitation(ctx, dbtest.FakeTx(), public.TenantInvitation{
		ID:              public.NewTenantInvitationID(),
		TenantID:        founderTenant.ID,
		EmailNormalized: "invitee@example.com",
		Role:            public.RoleMember,
		InvitedByUserID: founder.ID,
		Status:          public.TenantInvitationPending,
		ExpiresAt:       hClosed.now.Add(24 * time.Hour),
		CreatedAt:       hClosed.now,
	}, invDigest[:])
	if err != nil {
		t.Fatal(err)
	}
	cidInv := hClosed.seedOTP(t, "invitee@example.com", "555666")
	invSignup, err := hClosed.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID:           cidInv,
		Email:                 "invitee@example.com",
		Code:                  "555666",
		TenantInvitationToken: invToken,
		ClientIP:              "198.51.100.21",
	})
	if err != nil || invSignup.Outcome != public.AuthOutcomeSignupRequired {
		t.Fatalf("invited VerifyEmailOTP = (%+v, %v)", invSignup, err)
	}
	pendingInv, err := hClosed.identitySvc.GetPendingSignup(ctx, invSignup.SignupTicket, "198.51.100.21")
	if err != nil {
		t.Fatalf("GetPendingSignup invited: %v", err)
	}
	if pendingInv.TenantMode != public.SignupTenantModeJoinInvitedTenant ||
		pendingInv.InvitedTenantName != "Acme Research" ||
		pendingInv.InvitedRole != public.RoleMember {
		t.Fatalf("unexpected invited PendingSignup: %+v", pendingInv)
	}
	if cancelErr := hClosed.identitySvc.CancelPendingSignup(ctx, invSignup.SignupTicket, "198.51.100.21"); cancelErr != nil {
		t.Fatalf("CancelPendingSignup: %v", cancelErr)
	}
	_, afterCancelErr := hClosed.identitySvc.GetPendingSignup(ctx, invSignup.SignupTicket, "198.51.100.21")
	_ = apperrtest.RequireCode(t, afterCancelErr, public.CodeSignupTicketInvalid)
	// Verify invitation remained PENDING after Cancel by starting a second OTP and completing signup.
	cidInv2 := hClosed.seedOTP(t, "invitee@example.com", "777888")
	invSignup2, err := hClosed.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID:           cidInv2,
		Email:                 "invitee@example.com",
		Code:                  "777888",
		TenantInvitationToken: invToken,
		ClientIP:              "198.51.100.21",
	})
	if err != nil || invSignup2.Outcome != public.AuthOutcomeSignupRequired {
		t.Fatalf("second invited VerifyEmailOTP after cancel = (%+v, %v)", invSignup2, err)
	}
	completedInv, invConsumed, err := hClosed.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
		SignupTicket: invSignup2.SignupTicket,
		AcceptedAgreements: []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
		},
		Client: public.LoginClient{ClientIP: "198.51.100.21"},
	})
	if err != nil || !invConsumed || completedInv.Outcome != public.AuthOutcomeAuthenticated || completedInv.Tenants[0].Tenant.ID != founderTenant.ID {
		t.Fatalf("invited CompleteSignup = (%+v, consumed=%v, err=%v)", completedInv, invConsumed, err)
	}

	// 3. Single-tenant bootstrap with require_signup_confirmation=true pauses at BOOTSTRAP_INSTANCE then bootstraps atomically.
	hSingle := newSignupHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{OpenSignup: true}, docs)
	cidST := hSingle.seedOTP(t, "owner@example.com", "999000")
	stSignup, err := hSingle.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID: cidST,
		Email:       "owner@example.com",
		Code:        "999000",
		ClientIP:    "198.51.100.22",
	})
	if err != nil || stSignup.Outcome != public.AuthOutcomeSignupRequired {
		t.Fatalf("single-tenant VerifyEmailOTP = (%+v, %v)", stSignup, err)
	}
	pendingST, err := hSingle.identitySvc.GetPendingSignup(ctx, stSignup.SignupTicket, "198.51.100.22")
	if err != nil || pendingST.TenantMode != public.SignupTenantModeBootstrapInstance {
		t.Fatalf("single-tenant PendingSignup = (%+v, %v), want BOOTSTRAP_INSTANCE", pendingST, err)
	}
	completedST, stConsumed, err := hSingle.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
		SignupTicket: stSignup.SignupTicket,
		AcceptedAgreements: []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
		},
		Client: public.LoginClient{ClientIP: "198.51.100.22"},
	})
	if err != nil || !stConsumed || completedST.Outcome != public.AuthOutcomeAuthenticated ||
		len(completedST.Tenants) != 1 || completedST.Tenants[0].Tenant.DisplayName != "Memoh" || completedST.Tenants[0].Tenant.Slug != "default" {
		t.Fatalf("single-tenant CompleteSignup = (%+v, consumed=%v, err=%v)", completedST, stConsumed, err)
	}

	// 4. RegisterWithPassword parity: rejects missing legal agreements fail-closed and persists PASSWORD acceptances.
	hPW := newSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true}, docs)
	_, pwNoAgreeErr := hPW.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "pw@example.com",
		Password: "VeryStrongPassword!2026",
		Client:   public.LoginClient{ClientIP: "198.51.100.23"},
	})
	_ = apperrtest.RequireError(t, pwNoAgreeErr, apperr.KindInvalidInput, public.CodeLegalAcceptanceRequired)
	pwRes, err := hPW.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "pw@example.com",
		Password: "VeryStrongPassword!2026",
		AcceptedAgreements: []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
		},
		Client: public.LoginClient{ClientIP: "198.51.100.23", UserAgent: "PasswordClient/1.0"},
	})
	if err != nil || pwRes.Outcome != public.AuthOutcomeAuthenticated ||
		len(pwRes.Tenants) != 1 || pwRes.Tenants[0].Tenant.DisplayName != "pw's Team" {
		t.Fatalf("RegisterWithPassword with agreements = (%+v, %v)", pwRes, err)
	}
	pwAccepts := hPW.st.LegalAcceptances.All()
	if len(pwAccepts) != 1 || pwAccepts[0].SignupMethod != "PASSWORD" || pwAccepts[0].UserID != pwRes.User.ID {
		t.Fatalf("unexpected PASSWORD legal acceptances: %+v", pwAccepts)
	}

	// 5. Concurrent signup race (another flow registers email before CompleteSignup) returns CodeEmailTaken.
	hRace := newSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true}, docs)
	cidRace := hRace.seedOTP(t, "dupe@example.com", "123123")
	raceIssued, err := hRace.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID: cidRace,
		Email:       "dupe@example.com",
		Code:        "123123",
		ClientIP:    "198.51.100.24",
	})
	if err != nil || raceIssued.Outcome != public.AuthOutcomeSignupRequired {
		t.Fatalf("race VerifyEmailOTP = (%+v, %v)", raceIssued, err)
	}
	otherUser := iamtest.NewTestUser()
	otherUser.Email = "dupe@example.com"
	otherUser.EmailNormalized = "dupe@example.com"
	hRace.st.Users.Seed(otherUser)
	_, raceConsumed, raceCompleteErr := hRace.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
		SignupTicket: raceIssued.SignupTicket,
		AcceptedAgreements: []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
		},
		Client: public.LoginClient{ClientIP: "198.51.100.24"},
	})
	_ = apperrtest.RequireError(t, raceCompleteErr, apperr.KindConflict, public.CodeEmailTaken)
	if !raceConsumed {
		t.Fatal("post-GetDel concurrent signup error must report consumed=true so transport clears dead cookie")
	}

	// 6. Invalid suggested display/tenant hints are sanitized on IssueSignupTicket and never poison CompleteSignup,
	// while a corrupted fallback hint stored directly in CeremonyStore is rejected BEFORE GetDel without burning the ticket.
	hHint := newSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true}, docs)
	sanitizedIssued, err := hHint.identitySvc.IssueSignupTicket(ctx, identity.IssueSignupTicketInput{
		Email:                "hint@example.com",
		AuthMethod:           "OAUTH",
		SuggestedDisplayName: "Bad\x00Name",
		SuggestedTenantName:  strings.Repeat("x", 300),
		Client:               public.LoginClient{ClientIP: "198.51.100.25"},
	})
	if err != nil {
		t.Fatalf("IssueSignupTicket invalid hints: %v", err)
	}
	sanitizedPending, err := hHint.identitySvc.GetPendingSignup(ctx, sanitizedIssued.SignupTicket, "198.51.100.25")
	if err != nil || sanitizedPending.SuggestedDisplayName != "" || sanitizedPending.SuggestedTenantName != "" {
		t.Fatalf("expected invalid suggested hints to be sanitized to empty, got %+v err=%v", sanitizedPending, err)
	}

	rawCorrupt, _, corruptDigest, err := crypto.GenerateStructuredToken(public.SignupTicketTokenPrefix, 32)
	if err != nil {
		t.Fatal(err)
	}
	if saveErr := hHint.st.Ceremonies.SaveSignupTicket(ctx, corruptDigest[:], domain.SignupTicketRecord{
		TicketID:             uuid.NewV7(),
		EmailNormalized:      "corrupt@example.com",
		AuthMethod:           "EMAIL_OTP",
		SuggestedDisplayName: "Corrupt\nHint",
		IssuedAt:             hHint.now,
		ExpiresAt:            hHint.now.Add(15 * time.Minute),
	}, 15*time.Minute); saveErr != nil {
		t.Fatal(saveErr)
	}
	_, corruptConsumed, corruptErr := hHint.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
		SignupTicket: rawCorrupt,
		AcceptedAgreements: []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
		},
		Client: public.LoginClient{ClientIP: "198.51.100.25"},
	})
	_ = apperrtest.RequireError(t, corruptErr, apperr.KindInvalidInput, public.CodeInvalidInput)
	if corruptConsumed {
		t.Fatal("invalid fallback hint must be rejected BEFORE GetDel without burning the ticket")
	}
	if _, stillAliveErr := hHint.st.Ceremonies.GetSignupTicket(ctx, corruptDigest[:]); stillAliveErr != nil {
		t.Fatalf("corrupt fallback ticket was unexpectedly burned: %v", stillAliveErr)
	}
}

func TestInitialPersonalTenantNamingDerivation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true}, nil)

	// 1. Explicit TenantDisplayName wins over user display name and email derivation.
	explicitRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:             "explicit@example.com",
		Password:          "VeryStrongPassword!2026",
		DisplayName:       "Alice",
		TenantDisplayName: "Acme Studio",
		Client:            public.LoginClient{ClientIP: "198.51.100.31"},
	})
	if err != nil || explicitRes.Membership == nil || explicitRes.Membership.Tenant.DisplayName != "Acme Studio" {
		t.Fatalf("explicit TenantDisplayName = (%+v, %v), want Acme Studio", explicitRes, err)
	}

	// 2. Empty TenantDisplayName derives "<DisplayName>'s Team" for CJK display names
	// and falls back to the ASCII email local part for the slug (never "s-team-<suffix>").
	namedRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:       "zhangsan@example.com",
		Password:    "VeryStrongPassword!2026",
		DisplayName: "张三",
		Client:      public.LoginClient{ClientIP: "198.51.100.32"},
	})
	if err != nil || namedRes.Membership == nil || namedRes.Membership.Tenant.DisplayName != "张三's Team" {
		t.Fatalf("CJK DisplayName derivation = (%+v, %v), want 张三's Team", namedRes, err)
	}
	if !regexp.MustCompile(`^zhangsan-[0-9a-hjkmnp-tv-z]{6}$`).MatchString(namedRes.Membership.Tenant.Slug) {
		t.Fatalf("CJK DisplayName slug = %q, want zhangsan-<suffix>", namedRes.Membership.Tenant.Slug)
	}

	// 3. Max-length CJK DisplayName (255 bytes) derives safely within 255-byte UTF-8 boundary,
	// and a 120-char ASCII DisplayName is capped at 120 runes total.
	longCJK := strings.Repeat("张", 85)
	longRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:       "longcjk@example.com",
		Password:    "VeryStrongPassword!2026",
		DisplayName: longCJK,
		Client:      public.LoginClient{ClientIP: "198.51.100.33"},
	})
	wantLongName := strings.Repeat("张", 82) + "'s Team"
	if err != nil || longRes.Membership == nil || longRes.Membership.Tenant.DisplayName != wantLongName {
		t.Fatalf("long CJK derivation = (%+v, %v), want %q", longRes, err, wantLongName)
	}
	if !regexp.MustCompile(`^longcjk-[0-9a-hjkmnp-tv-z]{6}$`).MatchString(longRes.Membership.Tenant.Slug) {
		t.Fatalf("long CJK slug = %q, want longcjk-<suffix>", longRes.Membership.Tenant.Slug)
	}

	longASCIIRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:       "longascii@example.com",
		Password:    "VeryStrongPassword!2026",
		DisplayName: strings.Repeat("a", 120),
		Client:      public.LoginClient{ClientIP: "198.51.100.36"},
	})
	wantLongASCII := strings.Repeat("a", 113) + "'s Team"
	if err != nil || longASCIIRes.Membership == nil || longASCIIRes.Membership.Tenant.DisplayName != wantLongASCII {
		t.Fatalf("long ASCII derivation = (%+v, %v), want %q", longASCIIRes, err, wantLongASCII)
	}

	// 4. Non-ASCII DisplayName with non-ASCII email local part avoids "s-team-" and uses "personal-team-<suffix>".
	nonASCIIRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:       "用户@example.com",
		Password:    "VeryStrongPassword!2026",
		DisplayName: "李四",
		Client:      public.LoginClient{ClientIP: "198.51.100.37"},
	})
	if err != nil || nonASCIIRes.Membership == nil || nonASCIIRes.Membership.Tenant.DisplayName != "李四's Team" {
		t.Fatalf("non-ASCII email derivation = (%+v, %v), want 李四's Team", nonASCIIRes, err)
	}
	if !regexp.MustCompile(`^personal-team-[0-9a-hjkmnp-tv-z]{6}$`).MatchString(nonASCIIRes.Membership.Tenant.Slug) {
		t.Fatalf("non-ASCII email slug = %q, want personal-team-<suffix>", nonASCIIRes.Membership.Tenant.Slug)
	}

	// 5. Blank DisplayName derives "<email-local>'s Team" from email local part.
	emailFallbackRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:    "alex.chen@example.com",
		Password: "VeryStrongPassword!2026",
		Client:   public.LoginClient{ClientIP: "198.51.100.34"},
	})
	if err != nil || emailFallbackRes.Membership == nil || emailFallbackRes.Membership.Tenant.DisplayName != "alex.chen's Team" {
		t.Fatalf("email local-part derivation = (%+v, %v), want alex.chen's Team", emailFallbackRes, err)
	}
	if !regexp.MustCompile(`^alex-chens-team-[0-9a-hjkmnp-tv-z]{6}$`).MatchString(emailFallbackRes.Membership.Tenant.Slug) {
		t.Fatalf("unexpected derived slug: %q", emailFallbackRes.Membership.Tenant.Slug)
	}

	// 6. CompleteSignup without TenantDisplayName derives from finalized DisplayName.
	cid := h.seedOTP(t, "confirm@example.com", "246810")
	otpRes, err := h.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID: cid,
		Email:       "confirm@example.com",
		Code:        "246810",
		ClientIP:    "198.51.100.35",
	})
	if err != nil || otpRes.Outcome != public.AuthOutcomeSignupRequired {
		t.Fatalf("VerifyEmailOTP = (%+v, %v)", otpRes, err)
	}
	compRes, compConsumed, err := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
		SignupTicket: otpRes.SignupTicket,
		DisplayName:  "Grace Hopper",
		Client:       public.LoginClient{ClientIP: "198.51.100.35"},
	})
	if err != nil || !compConsumed || len(compRes.Tenants) != 1 || compRes.Tenants[0].Tenant.DisplayName != "Grace Hopper's Team" {
		t.Fatalf("CompleteSignup derivation = (%+v, consumed=%v, err=%v), want Grace Hopper's Team", compRes, compConsumed, err)
	}
	if !regexp.MustCompile(`^grace-hoppers-team-[0-9a-hjkmnp-tv-z]{6}$`).MatchString(compRes.Tenants[0].Tenant.Slug) {
		t.Fatalf("unexpected CompleteSignup derived slug: %q", compRes.Tenants[0].Tenant.Slug)
	}
}
