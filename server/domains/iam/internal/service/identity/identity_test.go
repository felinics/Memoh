package identity_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/team"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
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
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		Admission:    public.AdmissionPolicy{OpenSignup: true, AllowTeamInviteSignup: true},
		StepUpWindow: 5 * time.Minute,
	}
	admission := iamtest.NewFakeSignupAdmissionHook()
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 10})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	teamSvc := team.New(team.Deps{
		Tx: tx, Teams: st.Teams, TeamMembers: st.Teams, TeamPurge: st.Teams,
		Events: pub, Sessions: sessions, Security: security, Clock: clock, Settings: settings,
	})
	svc := identity.New(identity.Deps{
		Tx:              tx,
		Users:           st.Users,
		Teams:           st.Teams,
		TeamMembers:     st.Teams,
		SessionRepo:     st.Sessions,
		OTP:             st.OTP,
		EmailChanges:    st.EmailChanges,
		Maintenance:     st.Maintenance,
		Events:          pub,
		GlobalEvents:    pub,
		SignupAdmission: admission,
		TeamSvc:         teamSvc,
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
	if len(events) == 0 || events[len(events)-1].Action != shared.AuditUserEmailChangeAborted || events[len(events)-1].TargetID != abortedID.String() {
		t.Fatalf("expected AuditUserEmailChangeAborted event, got %+v", events)
	}

	// 3. DeleteMyAccount tombstones user cleanly and notifies SignupAdmissionHook.
	if delErr := svc.DeleteMyAccount(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}); delErr != nil {
		t.Fatalf("DeleteMyAccount failed: %v", delErr)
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
	changeAgg, err := domain.NewEmailChange(reqID, user.ID, user.EmailNormalized, "attacker@example.com", false, 30*time.Minute, currentNow.Add(-time.Minute))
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
		Admission: public.AdmissionPolicy{OpenSignup: true, AllowTeamInviteSignup: true},
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, pub, nil, nil, clock)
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
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, pub, nil, nil, clock)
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
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{
		PublicPerIP:    3,
		PublicPerEmail: 2,
	})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, mailer, rates, clock, settings)
	svc := identity.New(identity.Deps{
		Users:        st.Users,
		EmailChanges: st.EmailChanges,
		GlobalEvents: pub,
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

func TestSetLastTeamAndLoginDefaultResolution(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "switcher@example.com", "switcher@example.com"
	})
	otherUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "outsider@example.com", "outsider@example.com"
	})
	teamA := iamtest.NewTestTeam(user.ID, func(tm *public.Team) { tm.Slug, tm.DisplayName = "team-a", "Team A" })
	teamB := iamtest.NewTestTeam(user.ID, func(tm *public.Team) { tm.Slug, tm.DisplayName = "team-b", "Team B" })
	teamPendingMember := iamtest.NewTestTeam(otherUser.ID, func(tm *public.Team) {
		tm.Slug, tm.DisplayName = "team-pending", "Pending Team"
		tm.Status = public.TeamPendingDeletion
		tm.DeleteAfter = new(now.Add(24 * time.Hour))
	})
	teamOther := iamtest.NewTestTeam(otherUser.ID, func(tm *public.Team) { tm.Slug, tm.DisplayName = "team-other", "Other Team" })

	st := iamtest.NewMemStore()
	st.Users.Seed(user, otherUser)
	st.Teams.SeedTeam(teamA)
	st.Teams.SeedTeam(teamB)
	st.Teams.SeedTeam(teamPendingMember)
	st.Teams.SeedTeam(teamOther)
	st.Teams.SeedMember(public.TeamMember{TeamID: teamA.ID, UserID: user.ID, Role: public.RoleOwner, JoinedAt: now.Add(-2 * time.Hour)})
	st.Teams.SeedMember(public.TeamMember{TeamID: teamB.ID, UserID: user.ID, Role: public.RoleMember, JoinedAt: now.Add(-time.Hour)})
	st.Teams.SeedMember(public.TeamMember{TeamID: teamPendingMember.ID, UserID: user.ID, Role: public.RoleMember, JoinedAt: now.Add(-30 * time.Minute)})
	st.Teams.SeedMember(public.TeamMember{TeamID: teamOther.ID, UserID: otherUser.ID, Role: public.RoleOwner, JoinedAt: now})

	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{SessionTTL: 24 * time.Hour}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, settings)
	svc := identity.New(identity.Deps{
		Users:       st.Users,
		TeamMembers: st.Teams,
		SessionRepo: st.Sessions,
		Sessions:    sessions,
		Security:    security,
		Clock:       clock,
		Settings:    settings,
	})

	// 1. SetLastTeam rejects non-member team and non-owner PENDING_DELETION team.
	_, err := svc.SetLastTeam(t.Context(), user.ID, teamOther.ID)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)
	_, err = svc.SetLastTeam(t.Context(), user.ID, teamPendingMember.ID)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	// 2. SetLastTeam persists a valid membership and GetMe + CompleteSessionLogin honor it.
	saved, err := svc.SetLastTeam(t.Context(), user.ID, teamB.ID)
	if err != nil || saved != teamB.ID {
		t.Fatalf("SetLastTeam(teamB) = (%v, %v)", saved, err)
	}
	meUser, _, err := svc.GetMe(t.Context(), user.ID, uuid.Nil())
	if err != nil || meUser.LastTeamID == nil || *meUser.LastTeamID != teamB.ID {
		t.Fatalf("GetMe after SetLastTeam = (%+v, %v), want LastTeamID=%v", meUser.LastTeamID, err, teamB.ID)
	}
	var loginRes public.LoginResult
	if loginTxErr := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var loginErr error
		loginRes, loginErr = sessions.CompleteSessionLogin(txCtx, tx, meUser, public.LoginClient{ClientIP: "198.51.100.1"}, false)
		return loginErr
	}); loginTxErr != nil {
		t.Fatalf("CompleteSessionLogin failed: %v", loginTxErr)
	}
	if loginRes.Membership == nil || loginRes.Membership.Team.ID != teamB.ID {
		t.Fatalf("CompleteSessionLogin landed on %+v, want teamB=%v", loginRes.Membership, teamB.ID)
	}

	// 3. After removing membership from teamB, GetMe and CompleteSessionLogin hide stale LastTeamID and fall back to teamA.
	if _, delErr := st.Teams.DeleteTeamMember(t.Context(), db.Tx{}, teamB.ID, user.ID); delErr != nil {
		t.Fatalf("DeleteTeamMember failed: %v", delErr)
	}
	meAfterRemoval, _, err := svc.GetMe(t.Context(), user.ID, uuid.Nil())
	if err != nil || meAfterRemoval.LastTeamID != nil {
		t.Fatalf("GetMe after membership removal = (%v, %v), want nil LastTeamID", meAfterRemoval.LastTeamID, err)
	}
	storedUser, _ := st.Users.Get(user.ID) // Raw DB still holds stale teamB; login must sanitize and fall back to teamA.
	if err := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var loginErr error
		loginRes, loginErr = sessions.CompleteSessionLogin(txCtx, tx, storedUser, public.LoginClient{ClientIP: "198.51.100.1"}, false)
		return loginErr
	}); err != nil {
		t.Fatalf("CompleteSessionLogin after removal failed: %v", err)
	}
	if loginRes.Membership == nil || loginRes.Membership.Team.ID != teamA.ID || loginRes.User.LastTeamID != nil {
		t.Fatalf("CompleteSessionLogin fallback = (membership=%+v, lastTeam=%v), want teamA and nil LastTeamID", loginRes.Membership, loginRes.User.LastTeamID)
	}
}

func TestSetLastTeamSingleTenantEnforcement(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	globalTx := &dbtest.FakeGlobalTransactor{}
	user := public.User{ID: public.NewUserID(), Email: "solo@example.com", EmailNormalized: "solo@example.com", Status: public.UserActive, Locale: "en-US", CreatedAt: now}
	defaultTeam := public.Team{ID: public.NewTeamID(), Slug: "workspace", DisplayName: "Workspace", Status: public.TeamActive, CreatedBy: user.ID, CreatedAt: now}
	strayTeam := public.Team{ID: public.NewTeamID(), Slug: "stray", DisplayName: "Stray", Status: public.TeamActive, CreatedBy: user.ID, CreatedAt: now}
	st.Users.Seed(user)
	st.Teams.SeedTeam(defaultTeam)
	st.Teams.SeedTeam(strayTeam)
	st.Teams.SeedMember(public.TeamMember{TeamID: defaultTeam.ID, UserID: user.ID, Role: public.RoleOwner, JoinedAt: now})
	st.Teams.SeedMember(public.TeamMember{TeamID: strayTeam.ID, UserID: user.ID, Role: public.RoleOwner, JoinedAt: now})
	st.InstanceState.Seed(ports.InstanceState{DefaultTeamID: defaultTeam.ID, InitializedAt: now})

	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		TenancyMode: public.TenancyModeSingle,
		SessionTTL:  24 * time.Hour,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, nil, clock, settings)
	svc := identity.New(identity.Deps{
		Users:         st.Users,
		InstanceState: st.InstanceState,
		TeamMembers:   st.Teams,
		SessionRepo:   st.Sessions,
		Sessions:      sessions,
		Security:      security,
		Clock:         clock,
		Settings:      settings,
	})

	// Non-default team is rejected even if the user holds an active membership row.
	_, err := svc.SetLastTeam(t.Context(), user.ID, strayTeam.ID)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	// Default team is allowed.
	saved, err := svc.SetLastTeam(t.Context(), user.ID, defaultTeam.ID)
	if err != nil || saved != defaultTeam.ID {
		t.Fatalf("SetLastTeam(defaultTeam) = (%v, %v)", saved, err)
	}

	// GetMe strips a non-default last_team_id if one exists in storage under single_tenant mode.
	if setErr := st.Users.UpdateUserLastTeamID(t.Context(), db.GlobalTx{}, user.ID, &strayTeam.ID); setErr != nil {
		t.Fatalf("UpdateUserLastTeamID failed: %v", setErr)
	}
	me, _, err := svc.GetMe(t.Context(), user.ID, uuid.Nil())
	if err != nil || me.LastTeamID != nil {
		t.Fatalf("GetMe with non-default last_team_id in single_tenant = (%v, %v), want nil", me.LastTeamID, err)
	}
}
