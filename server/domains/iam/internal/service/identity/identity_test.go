package identity_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestIdentityGDPRErasureNoDeadlockAndCancelRateLimit(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "erase@example.com", "erase@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = now.Add(time.Hour)
		s.StepUpVerifiedAt = &now
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)
	st.Maintenance.SetReturnCount(7)

	limiter := redistest.NewFakeRateLimiter(true)
	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		Admission:    public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true},
		StepUpWindow: 5 * time.Minute,
	}
	admission := iamtest.NewFakeSignupAdmissionHook()
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 10})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	tenantSvc := tenant.New(tenant.Deps{
		Tx: tx, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants,
		Events: pub, Sessions: sessions, Security: security, Clock: clock, Settings: settings,
	})
	svc := identity.New(identity.Deps{
		Tx:              tx,
		Users:           st.Users,
		Tenants:         st.Tenants,
		TenantMembers:   st.Tenants,
		SessionRepo:     st.Sessions,
		OTP:             st.OTP,
		EmailChanges:    st.EmailChanges,
		Maintenance:     st.Maintenance,
		Events:          pub,
		SignupAdmission: admission,
		TenantSvc:       tenantSvc,
		Sessions:        sessions,
		Security:        security,
		Rates:           rates,
		Clock:           clock,
		Settings:        settings,
	})

	// 1. GetMe populates step_up_expires_at when active, omits when PAT (nil session) or expired.
	meUser, stepUpExp, err := svc.GetMe(t.Context(), user.ID, sess.ID)
	wantExp := now.Add(settings.StepUpWindow)
	if err != nil || meUser.ID != user.ID || stepUpExp == nil || !stepUpExp.Equal(wantExp) {
		t.Fatalf("GetMe(active step-up) = (%+v, %v, %v), want stepUpExp=%v", meUser, stepUpExp, err, wantExp)
	}
	_, patStepUpExp, err := svc.GetMe(t.Context(), user.ID, uuid.Nil())
	if err != nil || patStepUpExp != nil {
		t.Fatalf("GetMe(PAT) = (%v, %v), want nil stepUpExp", patStepUpExp, err)
	}

	// 2. AbortPendingEmailChange cancels pending request, audits it, and does NOT revoke sessions.
	abortedID := uuid.NewV7()
	st.EmailChanges.SetAbortedIDs(abortedID)
	if abortErr := svc.AbortPendingEmailChange(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}); abortErr != nil {
		t.Fatalf("AbortPendingEmailChange failed: %v", abortErr)
	}
	if st.EmailChanges.AbortCalls() != 1 || st.Sessions.RevokeCalls() != 0 {
		t.Fatalf("AbortPendingEmailChange abortCalls=%d revokedCalls=%d, want 1 and 0", st.EmailChanges.AbortCalls(), st.Sessions.RevokeCalls())
	}
	events := st.SecurityEvents.Events()
	if len(events) == 0 || events[len(events)-1].Action != shared.AuditUserEmailChangeAborted || events[len(events)-1].TargetID != public.FormatEmailChangeID(abortedID) {
		t.Fatalf("expected AuditUserEmailChangeAborted event with emc_ target_id, got %+v", events)
	}

	// 3. DeleteMyAccount tombstones user cleanly and notifies SignupAdmissionHook.
	if delErr := svc.DeleteMyAccount(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}); delErr != nil {
		t.Fatalf("DeleteMyAccount failed: %v", delErr)
	}
	if evts := st.SecurityEvents.Events(); len(evts) == 0 || evts[len(evts)-1].Action != shared.AuditUserDeletedTombstone || evts[len(evts)-1].TargetID != user.ID.String() {
		t.Fatalf("expected AuditUserDeletedTombstone event with usr_ target_id, got %+v", evts)
	}
	storedUser, _ := st.Users.Get(user.ID)
	if !st.Users.Tombstoned() || storedUser.Status != public.UserDeletedTombstone {
		t.Fatalf("expected user tombstoned, got %+v", storedUser)
	}
	if erased := admission.ErasedEmails(); len(erased) != 1 || erased[0] != "erase@example.com" {
		t.Fatalf("expected EraseCustomerAdmissionTx for erase@example.com, got %v", erased)
	}

	// 4. PurgeExpiredOperationalStateBatch delegates bounded batch limit.
	deleted, err := svc.PurgeExpiredOperationalStateBatch(t.Context(), now, 500)
	if err != nil || deleted != 7 || st.Maintenance.LastLimit() != 500 {
		t.Fatalf("PurgeExpiredOperationalStateBatch = (%d, %v, limit=%d)", deleted, err, st.Maintenance.LastLimit())
	}

	// 5. CancelEmailChange enforces IP rate limiting.
	limiter.SetAllow(false)
	err = svc.CancelEmailChange(t.Context(), "any-token", "198.51.100.9")
	_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)

	// 6. Email-dependent flows fail cleanly with CodeEmailDeliveryUnavailable when Mailer == nil.
	limiter.SetAllow(true)
	_, otpErr := svc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{Email: "nomail@example.com", ClientIP: "198.51.100.1"}, "en-US")
	_ = apperrtest.RequireError(t, otpErr, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)

	_, beginErr := svc.BeginEmailChange(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}, "next@example.com", "198.51.100.1")
	_ = apperrtest.RequireError(t, beginErr, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)

	_, confirmErr := svc.ConfirmEmailChange(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}, public.EmailChangeProof{RequestID: uuid.NewV7(), NewCode: "123456"})
	_ = apperrtest.RequireError(t, confirmErr, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)
}

func TestCancelEmailChangeBumpsCredentialsRevokedAt(t *testing.T) {
	t.Parallel()

	currentNow := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "victim@example.com", "victim@example.com"
	})
	st := iamtest.NewMemStore()
	st.Users.Seed(user)

	cancelToken, _, cancelDigest, err := crypto.GenerateStructuredToken("mc_ecc", 32)
	if err != nil {
		t.Fatalf("GenerateStructuredToken: %v", err)
	}
	reqID := uuid.NewV7()
	changeAgg, err := domain.NewEmailChange(reqID, user.ID, user.EmailNormalized, "attacker@example.com", 30*time.Minute, currentNow.Add(-time.Minute))
	if err != nil {
		t.Fatalf("NewEmailChange: %v", err)
	}
	changeAgg.Record.CancelDigest = cancelDigest[:]
	if insErr := st.EmailChanges.InsertEmailChange(t.Context(), db.GlobalTx{}, changeAgg.Record); insErr != nil {
		t.Fatalf("InsertEmailChange: %v", insErr)
	}

	limiter := redistest.NewFakeRateLimiter(true)
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return currentNow })
	settings := shared.CustomerSettings{
		Admission: public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true},
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 10})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	svc := identity.New(identity.Deps{
		Users:        st.Users,
		EmailChanges: st.EmailChanges,
		Sessions:     sessions,
		Security:     security,
		Rates:        rates,
		Clock:        clock,
		Settings:     settings,
	})

	if err := svc.CancelEmailChange(t.Context(), cancelToken, "198.51.100.77"); err != nil {
		t.Fatalf("CancelEmailChange failed: %v", err)
	}
	updated, ok := st.Users.Get(user.ID)
	if !ok {
		t.Fatal("user missing from store")
	}
	if updated.CredentialsRevokedAt == nil || !updated.CredentialsRevokedAt.Equal(currentNow) {
		t.Fatalf("CredentialsRevokedAt = %v, want %v", updated.CredentialsRevokedAt, currentNow)
	}
	events := st.SecurityEvents.Events()
	if len(events) == 0 || events[len(events)-1].Action != shared.AuditUserEmailChangeCanceled {
		t.Fatalf("expected AuditUserEmailChangeCanceled event, got %+v", events)
	}
	if events[len(events)-1].IPMasked != "198.51.100.0/24" {
		t.Fatalf("CancelEmailChange IPMasked = %q, want 198.51.100.0/24", events[len(events)-1].IPMasked)
	}

	// Replaying an already-canceled token must be an idempotent no-op without re-bumping the watermark.
	firstRevokedAt := *updated.CredentialsRevokedAt
	currentNow = currentNow.Add(5 * time.Minute)
	if err := svc.CancelEmailChange(t.Context(), cancelToken, "198.51.100.77"); err != nil {
		t.Fatalf("CancelEmailChange replay failed: %v", err)
	}
	replayed, _ := st.Users.Get(user.ID)
	if replayed.CredentialsRevokedAt == nil || !replayed.CredentialsRevokedAt.Equal(firstRevokedAt) {
		t.Fatalf("CredentialsRevokedAt after replay = %v, want unchanged %v", replayed.CredentialsRevokedAt, firstRevokedAt)
	}
}

func TestListSessionsKeysetPagination(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "sessions@example.com", "sessions@example.com"
	})
	st := iamtest.NewMemStore()
	st.Users.Seed(user)

	s1 := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-3 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})
	s2 := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-2 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})
	s3 := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-1 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})
	expired := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(-time.Second)
	})
	st.Sessions.Seed(s1, s2, s3, expired)

	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, settings)
	svc := identity.New(identity.Deps{
		Users:        st.Users,
		SessionRepo:  st.Sessions,
		Sessions:     sessions,
		Security:     security,
		CursorSealer: iamtest.NewTestCursorSealer(),
		Clock:        clock,
		Settings:     settings,
	})

	// Descending created_at order: s3, s2 on page 1; s1 on page 2; expired omitted.
	p1, err := svc.ListSessions(t.Context(), public.ListSessionsInput{
		UserID:           user.ID,
		CurrentSessionID: s2.ID,
		PageSize:         2,
	})
	if err != nil || len(p1.Items) != 2 || p1.NextPageToken == "" || p1.PrevPageToken != "" ||
		p1.Items[0].ID != s3.ID || p1.Items[0].Current ||
		p1.Items[1].ID != s2.ID || !p1.Items[1].Current {
		t.Fatalf("ListSessions page 1 = (%+v, %v)", p1, err)
	}

	p2, err := svc.ListSessions(t.Context(), public.ListSessionsInput{
		UserID:           user.ID,
		CurrentSessionID: s2.ID,
		PageSize:         2,
		PageToken:        p1.NextPageToken,
	})
	if err != nil || len(p2.Items) != 1 || p2.NextPageToken != "" || p2.PrevPageToken == "" || p2.Items[0].ID != s1.ID || p2.Items[0].Current {
		t.Fatalf("ListSessions page 2 = (%+v, %v)", p2, err)
	}

	// Bidirectional walk back to Page 1 preserves forward display order (s3, s2).
	backToP1, err := svc.ListSessions(t.Context(), public.ListSessionsInput{
		UserID:           user.ID,
		CurrentSessionID: s2.ID,
		PageSize:         2,
		PageToken:        p2.PrevPageToken,
	})
	if err != nil || len(backToP1.Items) != 2 || backToP1.PrevPageToken != "" || backToP1.NextPageToken == "" ||
		backToP1.Items[0].ID != s3.ID || backToP1.Items[1].ID != s2.ID || !backToP1.Items[1].Current {
		t.Fatalf("ListSessions prev -> page 1 = (%+v, %v)", backToP1, err)
	}

	// Invalid page_size and malformed page_token return KindInvalidInput.
	_, err = svc.ListSessions(t.Context(), public.ListSessionsInput{UserID: user.ID, CurrentSessionID: s2.ID, PageSize: -5})
	_ = apperrtest.RequireKind(t, err, apperr.KindInvalidInput)
	_, err = svc.ListSessions(t.Context(), public.ListSessionsInput{UserID: user.ID, CurrentSessionID: s2.ID, PageToken: "bad-token"})
	_ = apperrtest.RequireKind(t, err, apperr.KindInvalidInput)
}

func TestBeginEmailChangeIndependentRateLimitBuckets(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	st := iamtest.NewMemStore()
	seedActor := func(email string) public.SessionActor {
		u := iamtest.NewTestUser(func(u *public.User) {
			u.Email, u.EmailNormalized = email, email
		})
		s := iamtest.NewTestSession(u.ID, func(s *public.Session) {
			s.ExpiresAt = now.Add(time.Hour)
			s.StepUpVerifiedAt = &now
		})
		st.Users.Seed(u)
		st.Sessions.Seed(s)
		return public.SessionActor{UserID: u.ID, SessionID: s.ID}
	}

	actorA := seedActor("a@example.com")
	actorB := seedActor("b@example.com")
	actorC := seedActor("c@example.com")
	actorD := seedActor("d@example.com")
	actorE := seedActor("e@example.com")
	actorF := seedActor("f@example.com")

	limiter := redis.NewMemoryRateLimiterWithClock(func() time.Time { return now })
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	enq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		PublicBaseURL: "https://api.example.com",
		OTPPepper:     config.NewSecret("test-otp-pepper-32-characters-long"),
		StepUpWindow:  5 * time.Minute,
	}
	mailer := shared.NewOutboundMailer(&iamtest.FakeOutboundMailer{}, enq, nil)
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{
		PublicPerIP:    3,
		PublicPerEmail: 2,
	})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, mailer, rates, clock, settings)
	svc := identity.New(identity.Deps{
		Users:        st.Users,
		EmailChanges: st.EmailChanges,
		Events:       pub,
		Sessions:     sessions,
		Security:     security,
		Mailer:       mailer,
		Rates:        rates,
		Clock:        clock,
		Settings:     settings,
	})

	// 1. Rotating IPs and target addresses cannot bypass the independent per-user cap (2 per window).
	if _, callErr := svc.BeginEmailChange(t.Context(), actorA, "rot-1@example.net", "198.51.100.1"); callErr != nil {
		t.Fatalf("actorA attempt 1 failed: %v", callErr)
	}
	if _, callErr := svc.BeginEmailChange(t.Context(), actorA, "rot-2@example.net", "198.51.100.2"); callErr != nil {
		t.Fatalf("actorA attempt 2 failed: %v", callErr)
	}
	_, err := svc.BeginEmailChange(t.Context(), actorA, "rot-3@example.net", "198.51.100.3")
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)

	// 2. Distinct users and IPs targeting the same normalized email hit the per-target-email cap (2 per window).
	if _, callErr := svc.BeginEmailChange(t.Context(), actorB, "  Victim@Example.NET ", "198.51.100.11"); callErr != nil {
		t.Fatalf("actorB victim attempt 1 failed: %v", callErr)
	}
	if _, callErr := svc.BeginEmailChange(t.Context(), actorC, "victim@example.net", "198.51.100.12"); callErr != nil {
		t.Fatalf("actorC victim attempt 2 failed: %v", callErr)
	}
	_, err = svc.BeginEmailChange(t.Context(), actorD, "VICTIM@example.net", "198.51.100.13")
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)

	// 3. Shared IP across distinct users and distinct targets hits the independent per-IP cap (3 per window).
	const sharedIP = "198.51.100.99"
	if _, callErr := svc.BeginEmailChange(t.Context(), actorD, "ip-target-1@example.net", sharedIP); callErr != nil {
		t.Fatalf("sharedIP attempt 1 failed: %v", callErr)
	}
	if _, callErr := svc.BeginEmailChange(t.Context(), actorE, "ip-target-2@example.net", sharedIP); callErr != nil {
		t.Fatalf("sharedIP attempt 2 failed: %v", callErr)
	}
	if _, callErr := svc.BeginEmailChange(t.Context(), actorF, "ip-target-3@example.net", sharedIP); callErr != nil {
		t.Fatalf("sharedIP attempt 3 failed: %v", callErr)
	}
	_, err = svc.BeginEmailChange(t.Context(), actorE, "ip-target-4@example.net", sharedIP)
	_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)
}

func TestEmailChangeUnifiedFlowForAAL1AndAAL2(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		aal  string
	}{
		{name: "aal1_session", aal: shared.AAL1},
		{name: "aal2_session", aal: shared.AAL2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			now := iamtest.DefaultNow()
			user := iamtest.NewTestUser(func(u *public.User) {
				u.Email, u.EmailNormalized = "old@example.com", "old@example.com"
			})
			taken := iamtest.NewTestUser(func(u *public.User) {
				u.Email, u.EmailNormalized = "taken@example.com", "taken@example.com"
			})
			sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
				s.AAL = tc.aal
				s.ExpiresAt = now.Add(time.Hour)
				s.StepUpVerifiedAt = &now
			})
			otherSess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
				s.AAL = tc.aal
				s.ExpiresAt = now.Add(time.Hour)
			})
			st := iamtest.NewMemStore()
			st.Users.Seed(user, taken)
			st.Sessions.Seed(sess, otherSess)

			fakeMailer := &iamtest.FakeOutboundMailer{}
			enq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())
			pub := &eventstest.FakePublisher{}
			clock := shared.NewClock(func() time.Time { return now })
			settings := shared.CustomerSettings{
				PublicBaseURL: "https://api.example.com",
				OTPPepper:     config.NewSecret("test-otp-pepper-32-characters-long"),
				StepUpWindow:  5 * time.Minute,
			}
			mailer := shared.NewOutboundMailer(fakeMailer, enq, nil)
			security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
			rates := shared.NewRateGuard(redistest.NewFakeRateLimiter(true), nil, shared.RateLimitSettings{
				PublicPerIP:    20,
				PublicPerEmail: 20,
			})
			sessions := shared.NewSessionHelper(&dbtest.FakeGlobalTransactor{}, st.Repositories(), security, mailer, rates, clock, settings)
			svc := identity.New(identity.Deps{
				Users:        st.Users,
				SessionRepo:  st.Sessions,
				EmailChanges: st.EmailChanges,
				Events:       pub,
				Sessions:     sessions,
				Security:     security,
				Mailer:       mailer,
				Rates:        rates,
				Clock:        clock,
				Settings:     settings,
			})

			actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

			// 1. Anti-enumeration collision publishes SecurityAlertEmailChangeCollision without staging a change or sending codes.
			coll, err := svc.BeginEmailChange(t.Context(), actor, taken.Email, "198.51.100.1")
			if err != nil || coll.RequestID == uuid.Nil() {
				t.Fatalf("BeginEmailChange(collision) = (%+v, %v)", coll, err)
			}
			if len(fakeMailer.EmailChangeConfirms()) != 0 || len(fakeMailer.SecurityAlerts()) != 0 {
				t.Fatalf("collision unexpectedly prepared emails: confirms=%d alerts=%d", len(fakeMailer.EmailChangeConfirms()), len(fakeMailer.SecurityAlerts()))
			}
			if len(pub.Events) != 1 || pub.Events[0].Type != public.EventSecurityAlertV1 {
				t.Fatalf("expected 1 collision SecurityAlertV1 event, got %+v", pub.Events)
			}

			// 2. Unified flow sends exactly 1 verification code to the NEW email and 1 #mc_ecc_ cancelable security alert to the OLD email.
			beginOut, err := svc.BeginEmailChange(t.Context(), actor, "  New@Example.NET ", "198.51.100.1")
			if err != nil || beginOut.RequestID == uuid.Nil() {
				t.Fatalf("BeginEmailChange = (%+v, %v)", beginOut, err)
			}
			confirms := fakeMailer.EmailChangeConfirms()
			alerts := fakeMailer.SecurityAlerts()
			if len(confirms) != 1 || confirms[0].ToEmail != "new@example.net" || confirms[0].VerifyCode.Reveal() == "" {
				t.Fatalf("expected 1 confirm mail to new@example.net, got %+v", confirms)
			}
			if len(alerts) != 1 || alerts[0].ToEmail != "old@example.com" || alerts[0].AlertKind != public.SecurityAlertEmailChangeRequested ||
				!strings.Contains(alerts[0].CancelURL.Reveal(), public.EmailChangeCancelPath+"#mc_ecc_") {
				t.Fatalf("expected 1 cancelable SecurityAlertEmailChangeRequested to old@example.com, got %+v", alerts)
			}

			pending, found, err := svc.GetPendingEmailChange(t.Context(), user.ID)
			if err != nil || !found || pending.RequestID != beginOut.RequestID || pending.NewEmail != "new@example.net" {
				t.Fatalf("GetPendingEmailChange = (%+v, %v, %v)", pending, found, err)
			}

			// 3. Wrong code increments attempts and rejects; valid new-email code completes cutover, revokes other sessions, rotates cookie, and alerts old mailbox.
			_, badErr := svc.ConfirmEmailChange(t.Context(), actor, public.EmailChangeProof{
				RequestID: beginOut.RequestID,
				NewCode:   "000000",
			})
			_ = apperrtest.RequireError(t, badErr, apperr.KindUnauthenticated, public.CodeEmailChangeInvalid)

			rotated, err := svc.ConfirmEmailChange(t.Context(), actor, public.EmailChangeProof{
				RequestID: beginOut.RequestID,
				NewCode:   confirms[0].VerifyCode.Reveal(),
			})
			if err != nil || rotated.Token == "" {
				t.Fatalf("ConfirmEmailChange = (%+v, %v)", rotated, err)
			}
			if st.Sessions.RevokeCalls() == 0 {
				t.Fatal("ConfirmEmailChange did not revoke other sessions")
			}
			alerts = fakeMailer.SecurityAlerts()
			if len(alerts) != 2 || alerts[1].ToEmail != "old@example.com" || alerts[1].AlertKind != public.SecurityAlertEmailChanged {
				t.Fatalf("expected SecurityAlertEmailChanged to old@example.com, got %+v", alerts)
			}

			// 4. Five wrong attempts permanently lock out a subsequent pending change even with the right code.
			lockOut, err := svc.BeginEmailChange(t.Context(), actor, "locked@example.net", "198.51.100.1")
			if err != nil {
				t.Fatalf("BeginEmailChange(lockout) failed: %v", err)
			}
			lockConfirms := fakeMailer.EmailChangeConfirms()
			lockCode := lockConfirms[len(lockConfirms)-1].VerifyCode.Reveal()
			for range domain.DefaultEmailChangeMaxTries {
				_, tryErr := svc.ConfirmEmailChange(t.Context(), actor, public.EmailChangeProof{
					RequestID: lockOut.RequestID,
					NewCode:   "999999",
				})
				_ = apperrtest.RequireError(t, tryErr, apperr.KindUnauthenticated, public.CodeEmailChangeInvalid)
			}
			_, lockedErr := svc.ConfirmEmailChange(t.Context(), actor, public.EmailChangeProof{
				RequestID: lockOut.RequestID,
				NewCode:   lockCode,
			})
			_ = apperrtest.RequireError(t, lockedErr, apperr.KindUnauthenticated, public.CodeEmailChangeInvalid)
		})
	}
}

func TestCompleteSessionLoginResolvesHealthyDefaultTenant(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	user := iamtest.NewTestUser(func(u *public.User) { u.Email, u.EmailNormalized = "landing@example.com", "landing@example.com" })
	otherUser := iamtest.NewTestUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner@example.com", "owner@example.com" })

	suspendedTenant := iamtest.NewTestTenant(user.ID, func(tm *public.Tenant) {
		tm.Slug, tm.DisplayName = "tenant-suspended", "Suspended Tenant"
		tm.SuspendedAt = new(now.Add(-time.Hour))
	})
	pendingMemberTenant := iamtest.NewTestTenant(otherUser.ID, func(tm *public.Tenant) {
		tm.Slug, tm.DisplayName = "tenant-pending-member", "Pending Member Tenant"
		tm.Status = public.TenantPendingDeletion
		tm.DeleteAfter = new(now.Add(24 * time.Hour))
	})
	healthyTenant := iamtest.NewTestTenant(user.ID, func(tm *public.Tenant) {
		tm.Slug, tm.DisplayName = "tenant-healthy", "Healthy Tenant"
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user, otherUser)
	st.Tenants.SeedTenant(suspendedTenant)
	st.Tenants.SeedTenant(pendingMemberTenant)
	st.Tenants.SeedTenant(healthyTenant)
	st.Tenants.SeedMember(public.TenantMember{TenantID: suspendedTenant.ID, UserID: user.ID, Role: public.RoleOwner, JoinedAt: now.Add(-3 * time.Hour)})
	st.Tenants.SeedMember(public.TenantMember{TenantID: pendingMemberTenant.ID, UserID: user.ID, Role: public.RoleMember, JoinedAt: now.Add(-2 * time.Hour)})
	st.Tenants.SeedMember(public.TenantMember{TenantID: healthyTenant.ID, UserID: user.ID, Role: public.RoleMember, JoinedAt: now.Add(-time.Hour)})

	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{SessionTTL: 24 * time.Hour}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, settings)

	// 1. Login skips suspended and non-owner PENDING_DELETION tenants, landing on the healthy ACTIVE tenant.
	var loginRes public.LoginResult
	if err := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var loginErr error
		loginRes, loginErr = sessions.CompleteSessionLogin(txCtx, tx, user, public.LoginClient{ClientIP: "198.51.100.1"}, shared.AssuranceAAL1)
		return loginErr
	}); err != nil {
		t.Fatalf("CompleteSessionLogin failed: %v", err)
	}
	if loginRes.Membership == nil || loginRes.Membership.Tenant.ID != healthyTenant.ID {
		t.Fatalf("CompleteSessionLogin landed on %+v, want healthyTenant=%v", loginRes.Membership, healthyTenant.ID)
	}
	if len(loginRes.Tenants) != 2 {
		t.Fatalf("CompleteSessionLogin visible tenants len = %d, want 2 (suspended + healthy)", len(loginRes.Tenants))
	}

	// 2. When no selectable tenants remain, login still succeeds with nil Membership and empty Tenants.
	_, _ = st.Tenants.DeleteTenantMember(t.Context(), db.Tx{}, suspendedTenant.ID, user.ID)
	_, _ = st.Tenants.DeleteTenantMember(t.Context(), db.Tx{}, healthyTenant.ID, user.ID)
	if err := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var loginErr error
		loginRes, loginErr = sessions.CompleteSessionLogin(txCtx, tx, user, public.LoginClient{ClientIP: "198.51.100.1"}, shared.AssuranceAAL1)
		return loginErr
	}); err != nil {
		t.Fatalf("CompleteSessionLogin with zero selectable tenants failed: %v", err)
	}
	if loginRes.Membership != nil || len(loginRes.Tenants) != 0 {
		t.Fatalf("CompleteSessionLogin zero-tenant result = (membership=%+v, tenants=%d), want (nil, 0)", loginRes.Membership, len(loginRes.Tenants))
	}
}

func TestRevokeOtherSessionsRejectsSuspendedUserAndStaleCallerSession(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "revoke-others@example.com", "revoke-others@example.com"
	})
	other := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "revoke-other-user@example.com", "revoke-other-user@example.com"
	})
	s1 := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-2 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})
	s2 := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})
	sRevoked := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-3 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
		s.RevokedAt = new(now.Add(-time.Second))
	})
	sExpired := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-2 * time.Hour)
		s.ExpiresAt = now.Add(-time.Second)
	})
	sForeign := iamtest.NewTestSession(other.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user, other)
	st.Sessions.Seed(s1, s2, sRevoked, sExpired, sForeign)

	globalTx := &dbtest.FakeGlobalTransactor{}
	clock := shared.NewClock(func() time.Time { return now })
	security := shared.NewSecurityRecorder(st.SecurityEvents, &eventstest.FakePublisher{}, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, shared.CustomerSettings{})
	svc := identity.New(identity.Deps{
		Users:       st.Users,
		SessionRepo: st.Sessions,
		Sessions:    sessions,
		Security:    security,
		Clock:       clock,
	})

	// 1. Revoked, expired, unknown, and foreign caller sessions fail closed without revoking s2 or bumping watermark.
	for _, badSessID := range []uuid.UUID{sRevoked.ID, sExpired.ID, sForeign.ID, uuid.NewV4()} {
		err := svc.RevokeOtherSessions(t.Context(), user.ID, badSessID)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)
	}
	gotS2, err := st.Sessions.GetSessionByID(t.Context(), nil, user.ID, s2.ID)
	if err != nil || gotS2.RevokedAt != nil {
		t.Fatalf("expected s2 untouched after stale RevokeOtherSessions attempts, got (%+v, %v)", gotS2, err)
	}
	if u, _ := st.Users.Get(user.ID); u.CredentialsRevokedAt != nil {
		t.Fatalf("expected credentials_revoked_at untouched after stale attempts, got %v", u.CredentialsRevokedAt)
	}

	// 2. Suspended user fails closed even with a live session row.
	suspended := user
	suspended.Status = public.UserSuspended
	st.Users.Seed(suspended)
	err = svc.RevokeOtherSessions(t.Context(), user.ID, s1.ID)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)
	if gotS2, _ = st.Sessions.GetSessionByID(t.Context(), nil, user.ID, s2.ID); gotS2.RevokedAt != nil {
		t.Fatalf("expected s2 untouched while user is suspended, got %+v", gotS2)
	}

	// 3. Active user + live caller session revokes s2, keeps s1 active, and bumps credentials_revoked_at.
	st.Users.Seed(user)
	if err = svc.RevokeOtherSessions(t.Context(), user.ID, s1.ID); err != nil {
		t.Fatalf("RevokeOtherSessions(active, live) failed: %v", err)
	}
	gotS1, _ := st.Sessions.GetSessionByID(t.Context(), nil, user.ID, s1.ID)
	gotS2, _ = st.Sessions.GetSessionByID(t.Context(), nil, user.ID, s2.ID)
	if gotS1.RevokedAt != nil || gotS2.RevokedAt == nil {
		t.Fatalf("expected s1 live and s2 revoked, got s1.RevokedAt=%v s2.RevokedAt=%v", gotS1.RevokedAt, gotS2.RevokedAt)
	}
	if u, _ := st.Users.Get(user.ID); u.CredentialsRevokedAt == nil || !u.CredentialsRevokedAt.Equal(now) {
		t.Fatalf("expected credentials_revoked_at=%v, got %v", now, u.CredentialsRevokedAt)
	}
}

func TestSessionLogoutRevokeAndOTPVerifyCaptureLiveClientMeta(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "meta-sess@example.com", "meta-sess@example.com"
	})
	s1 := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-10 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
		s.IPMasked = "198.51.100.0/24"
		s.UserAgentSummary = "OldLoginUA/1.0"
	})
	s2 := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-5 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})
	s3 := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-2 * time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(s1, s2, s3)

	globalTx := &dbtest.FakeGlobalTransactor{}
	clock := shared.NewClock(func() time.Time { return now })
	security := shared.NewSecurityRecorder(st.SecurityEvents, &eventstest.FakePublisher{}, nil, nil, clock)
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{PublicPerIP: 30, PublicPerEmail: 10})
	settings := shared.CustomerSettings{
		OTPPepper:      config.NewSecret("otp-pepper-test-secret-0123456789"),
		OTPTTL:         5 * time.Minute,
		OTPMaxAttempts: 5,
	}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)
	svc := identity.New(identity.Deps{
		Users:       st.Users,
		SessionRepo: st.Sessions,
		OTP:         st.OTP,
		Sessions:    sessions,
		Security:    security,
		Rates:       rates,
		Clock:       clock,
		Settings:    settings,
	})

	liveCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        user.ID.UUID(),
		SessionID:      public.FormatSessionID(s1.ID),
	}), authctx.ClientMeta{
		ClientIP:  "203.0.113.55",
		UserAgent: "LiveSessionUA/2.0",
	})

	if err := svc.RevokeSession(liveCtx, user.ID, s2.ID); err != nil {
		t.Fatalf("RevokeSession failed: %v", err)
	}
	if err := svc.RevokeOtherSessions(liveCtx, user.ID, s1.ID); err != nil {
		t.Fatalf("RevokeOtherSessions failed: %v", err)
	}
	if err := svc.Logout(liveCtx, user.ID, s1.ID); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}

	// Seed an email login OTP challenge and submit a wrong code on a bare context to verify
	// VerifyEmailOTP failure explicitly records both IPMasked and UserAgentSummary.
	challengeID := uuid.NewV7()
	challengeAgg, err := domain.NewOTPChallenge(
		challengeID, user.EmailNormalized, "LOGIN",
		crypto.HMACSHA256([]byte(settings.OTPPepper.ExposeSecret()), challengeID.String()+"\x00"+user.EmailNormalized+"\x00123456"),
		settings.OTPMaxAttempts, settings.OTPTTL, "en-US", now,
	)
	if err != nil {
		t.Fatalf("NewOTPChallenge failed: %v", err)
	}
	if err = st.OTP.CreateOTPChallenge(t.Context(), nil, challengeAgg.Record); err != nil {
		t.Fatalf("CreateOTPChallenge failed: %v", err)
	}
	_, err = svc.VerifyEmailOTP(t.Context(), public.VerifyEmailOTPInput{
		ChallengeID: challengeID,
		Email:       user.EmailNormalized,
		Code:        "000000",
		ClientIP:    "198.51.100.77",
		UserAgent:   "OTPBrowser/3.0\n",
	})
	_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)

	evts := st.SecurityEvents.Events()
	if len(evts) != 4 {
		t.Fatalf("got %d security events, want 4: %+v", len(evts), evts)
	}
	wantActions := []struct {
		action string
		ip     string
		ua     string
	}{
		{action: shared.AuditSessionRevoke, ip: "203.0.113.0/24", ua: "LiveSessionUA/2.0"},
		{action: shared.AuditSessionRevokeOthers, ip: "203.0.113.0/24", ua: "LiveSessionUA/2.0"},
		{action: shared.AuditSessionLogout, ip: "203.0.113.0/24", ua: "LiveSessionUA/2.0"},
		{action: shared.AuditOTPVerify, ip: "198.51.100.0/24", ua: "OTPBrowser/3.0"},
	}
	for i, want := range wantActions {
		if evts[i].Action != want.action || evts[i].IPMasked != want.ip || evts[i].UserAgentSummary != want.ua {
			t.Errorf("event[%d] = (action=%q ip=%q ua=%q), want (%q %q %q)",
				i, evts[i].Action, evts[i].IPMasked, evts[i].UserAgentSummary, want.action, want.ip, want.ua)
		}
	}
}
