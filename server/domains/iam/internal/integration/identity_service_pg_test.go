package integration_test

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/pquerna/otp/totp"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func extractMagicTokenFromURLPG(t *testing.T, rawURL string) string {
	t.Helper()
	const prefix = "https://app.example.com/login/magic#"
	token, ok := strings.CutPrefix(rawURL, prefix)
	if !ok || !strings.HasPrefix(token, "mc_mlk_") || len(token) != len("mc_mlk_")+32 {
		t.Fatalf("unexpected MagicLinkURL %q", rawURL)
	}
	return token
}

func noopSignupValidatePG(context.Context, db.Tx, string) error { return nil }
func noopSignupBindPG(context.Context, db.Tx, public.User) error {
	return nil
}

func TestIdentityGDPRErasureCancelWatermarkAndOperationalPurgePG(t *testing.T) {
	t.Parallel()

	t.Run("get_me_abort_email_change_delete_account_and_operational_purge", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withFakeLimiter(), withAdmissionHook())
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "erase@example.com", "erase@example.com" })
		sess, _ := h.seedSession(user.ID, func(s *public.Session) { s.StepUpVerifiedAt = &now })

		// 1. GetMe populates step_up_expires_at when active, omits for PAT (nil session).
		meUser, stepUpExp, err := h.identitySvc.GetMe(t.Context(), user.ID, sess.ID)
		wantExp := now.Add(h.settings.StepUpWindow)
		if err != nil || meUser.ID != user.ID || stepUpExp == nil || !stepUpExp.Equal(wantExp) {
			t.Fatalf("GetMe(active step-up) = (%+v, %v, %v), want %v", meUser, stepUpExp, err, wantExp)
		}
		_, patStepUpExp, err := h.identitySvc.GetMe(t.Context(), user.ID, uuid.Nil())
		if err != nil || patStepUpExp != nil {
			t.Fatalf("GetMe(PAT) = (%v, %v), want nil", patStepUpExp, err)
		}

		// 2. AbortPendingEmailChange cancels pending request, audits emc_ target, and does NOT revoke sessions.
		reqID := uuid.NewV7()
		changeAgg, err := domain.NewEmailChange(reqID, user.ID, user.EmailNormalized, "pending-next@example.com", 30*time.Minute, now.Add(-time.Minute))
		okResult(t, err)
		changeAgg.Record.NewCodeHMAC = []byte("hmac-bytes")
		changeAgg.Record.CancelDigest = []byte("cancel-digest-bytes-012345678901")
		okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			return h.store.InsertEmailChange(txCtx, tx, changeAgg.Record)
		}))
		okResult(t, h.identitySvc.AbortPendingEmailChange(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}))
		if h.activeSessionCount(user.ID) != 1 {
			t.Fatalf("AbortPendingEmailChange unexpectedly revoked sessions")
		}
		evts := h.securityEvents()
		if len(evts) == 0 || evts[len(evts)-1].Action != shared.AuditUserEmailChangeAborted || evts[len(evts)-1].TargetID != public.FormatEmailChangeID(reqID) {
			t.Fatalf("expected AuditUserEmailChangeAborted with emc_ target, got %+v", evts)
		}

		// 3. DeleteMyAccount tombstones user cleanly and notifies SignupAdmissionHook.
		okResult(t, h.identitySvc.DeleteMyAccount(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}))
		evts = h.securityEvents()
		if len(evts) == 0 || evts[len(evts)-1].Action != shared.AuditUserDeletedTombstone || evts[len(evts)-1].TargetID != user.ID.String() {
			t.Fatalf("expected AuditUserDeletedTombstone with usr_ target, got %+v", evts)
		}
		if stored := h.getUser(user.ID); stored.Status != public.UserDeletedTombstone {
			t.Fatalf("expected user tombstoned, got %+v", stored)
		}
		if erased := h.admission.ErasedEmails(); len(erased) != 1 || erased[0] != "erase@example.com" {
			t.Fatalf("expected EraseCustomerAdmissionTx for erase@example.com, got %v", erased)
		}

		// 4. PurgeExpiredOperationalStateBatch purges expired OTP challenges in real PG18.
		h.seedOTPChallenge("expired-purge@example.com", "LOGIN", "123456", "")
		deleted, err := h.identitySvc.PurgeExpiredOperationalStateBatch(t.Context(), now.Add(48*time.Hour), 500)
		if err != nil || deleted < 1 {
			t.Fatalf("PurgeExpiredOperationalStateBatch = (%d, %v), want >= 1", deleted, err)
		}

		// 5. CancelEmailChange enforces IP rate limiting.
		h.fakeLimiter.SetAllow(false)
		err = h.identitySvc.CancelEmailChange(t.Context(), "any-token", "198.51.100.9")
		_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)
	})

	t.Run("cancel_email_change_bumps_watermark_and_replays_idempotently", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t)
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "victim@example.com", "victim@example.com" })

		cancelToken, _, cancelDigest, err := crypto.GenerateStructuredToken("mc_ecc", 32)
		okResult(t, err)
		changeAgg, err := domain.NewEmailChange(uuid.NewV7(), user.ID, user.EmailNormalized, "attacker@example.com", 30*time.Minute, now.Add(-time.Minute))
		okResult(t, err)
		changeAgg.Record.NewCodeHMAC = []byte("hmac-bytes")
		changeAgg.Record.CancelDigest = cancelDigest[:]
		okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			return h.store.InsertEmailChange(txCtx, tx, changeAgg.Record)
		}))

		okResult(t, h.identitySvc.CancelEmailChange(t.Context(), cancelToken, "198.51.100.77"))
		updated := h.getUser(user.ID)
		if updated.CredentialsRevokedAt == nil || !updated.CredentialsRevokedAt.Equal(now) {
			t.Fatalf("CredentialsRevokedAt = %v, want %v", updated.CredentialsRevokedAt, now)
		}
		evts := h.securityEvents()
		if len(evts) == 0 || evts[len(evts)-1].Action != shared.AuditUserEmailChangeCanceled || evts[len(evts)-1].IPMasked != "198.51.100.0/24" {
			t.Fatalf("unexpected CancelEmailChange audit: %+v", evts)
		}

		// Replaying canceled token is an idempotent no-op without re-bumping watermark.
		firstRevokedAt := *updated.CredentialsRevokedAt
		h.advance(5 * time.Minute)
		okResult(t, h.identitySvc.CancelEmailChange(t.Context(), cancelToken, "198.51.100.77"))
		replayed := h.getUser(user.ID)
		if replayed.CredentialsRevokedAt == nil || !replayed.CredentialsRevokedAt.Equal(firstRevokedAt) {
			t.Fatalf("CredentialsRevokedAt after replay = %v, want unchanged %v", replayed.CredentialsRevokedAt, firstRevokedAt)
		}
	})
}

func TestIdentityListSessionsEmailChangeBucketsAndUnifiedFlowPG(t *testing.T) {
	t.Parallel()

	t.Run("list_sessions_bidirectional_keyset_pagination", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t)
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "sessions@example.com", "sessions@example.com" })

		s1, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-3 * time.Minute) })
		s2, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-2 * time.Minute) })
		s3, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-1 * time.Minute) })
		h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now; s.ExpiresAt = now.Add(-time.Second) }) // expired

		p1, err := h.identitySvc.ListSessions(t.Context(), public.ListSessionsInput{UserID: user.ID, CurrentSessionID: s2.ID, PageSize: 2})
		if err != nil || len(p1.Items) != 2 || p1.NextPageToken == "" || p1.PrevPageToken != "" ||
			p1.Items[0].ID != s3.ID || p1.Items[0].Current || p1.Items[1].ID != s2.ID || !p1.Items[1].Current {
			t.Fatalf("ListSessions page 1 = (%+v, %v)", p1, err)
		}
		p2, err := h.identitySvc.ListSessions(t.Context(), public.ListSessionsInput{UserID: user.ID, CurrentSessionID: s2.ID, PageSize: 2, PageToken: p1.NextPageToken})
		if err != nil || len(p2.Items) != 1 || p2.NextPageToken != "" || p2.PrevPageToken == "" || p2.Items[0].ID != s1.ID {
			t.Fatalf("ListSessions page 2 = (%+v, %v)", p2, err)
		}
		backP1, err := h.identitySvc.ListSessions(t.Context(), public.ListSessionsInput{UserID: user.ID, CurrentSessionID: s2.ID, PageSize: 2, PageToken: p2.PrevPageToken})
		if err != nil || len(backP1.Items) != 2 || backP1.PrevPageToken != "" || backP1.NextPageToken == "" ||
			backP1.Items[0].ID != s3.ID || backP1.Items[1].ID != s2.ID || !backP1.Items[1].Current {
			t.Fatalf("ListSessions prev -> page 1 = (%+v, %v)", backP1, err)
		}
		_, err = h.identitySvc.ListSessions(t.Context(), public.ListSessionsInput{UserID: user.ID, CurrentSessionID: s2.ID, PageSize: -5})
		_ = apperrtest.RequireKind(t, err, apperr.KindInvalidInput)
		_, err = h.identitySvc.ListSessions(t.Context(), public.ListSessionsInput{UserID: user.ID, CurrentSessionID: s2.ID, PageToken: "bad-token"})
		_ = apperrtest.RequireKind(t, err, apperr.KindInvalidInput)
	})

	t.Run("begin_email_change_independent_rate_limit_buckets", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t,
			withMailer(),
			withRateSettings(shared.RateLimitSettings{PublicPerIP: 3, PublicPerEmail: 2}),
			withSettings(func(s *shared.CustomerSettings) { s.OTPPepper = config.NewSecret("test-otp-pepper-32-characters-long") }),
		)
		now := h.currentNow()
		seedActor := func(email string) public.SessionActor {
			u := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = email, email })
			s, _ := h.seedSession(u.ID, func(s *public.Session) { s.StepUpVerifiedAt = &now })
			return public.SessionActor{UserID: u.ID, SessionID: s.ID}
		}
		actorA, actorB, actorC := seedActor("a@example.com"), seedActor("b@example.com"), seedActor("c@example.com")
		actorD, actorE, actorF := seedActor("d@example.com"), seedActor("e@example.com"), seedActor("f@example.com")

		// 1. Per-user cap (2).
		_, err := h.identitySvc.BeginEmailChange(t.Context(), actorA, "rot-1@example.net", "198.51.100.1")
		okResult(t, err)
		_, err = h.identitySvc.BeginEmailChange(t.Context(), actorA, "rot-2@example.net", "198.51.100.2")
		okResult(t, err)
		_, err = h.identitySvc.BeginEmailChange(t.Context(), actorA, "rot-3@example.net", "198.51.100.3")
		_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)

		// 2. Per-target-email cap (2).
		_, err = h.identitySvc.BeginEmailChange(t.Context(), actorB, "  Victim@Example.NET ", "198.51.100.11")
		okResult(t, err)
		_, err = h.identitySvc.BeginEmailChange(t.Context(), actorC, "victim@example.net", "198.51.100.12")
		okResult(t, err)
		_, err = h.identitySvc.BeginEmailChange(t.Context(), actorD, "VICTIM@example.net", "198.51.100.13")
		_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)

		// 3. Per-IP cap (3).
		const sharedIP = "198.51.100.99"
		_, err = h.identitySvc.BeginEmailChange(t.Context(), actorD, "ip-target-1@example.net", sharedIP)
		okResult(t, err)
		_, err = h.identitySvc.BeginEmailChange(t.Context(), actorE, "ip-target-2@example.net", sharedIP)
		okResult(t, err)
		_, err = h.identitySvc.BeginEmailChange(t.Context(), actorF, "ip-target-3@example.net", sharedIP)
		okResult(t, err)
		_, err = h.identitySvc.BeginEmailChange(t.Context(), actorE, "ip-target-4@example.net", sharedIP)
		_ = apperrtest.RequireError(t, err, apperr.KindRateLimited, public.CodeRateLimited)
	})

	for _, tc := range []struct {
		name string
		aal  string
	}{
		{name: "unified_email_change_aal1", aal: shared.AAL1},
		{name: "unified_email_change_aal2", aal: shared.AAL2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newIAMServiceHarness(t, withMailer(), withSettings(func(s *shared.CustomerSettings) {
				s.OTPPepper = config.NewSecret("test-otp-pepper-32-characters-long")
				s.SecurityAlertTTL = 48 * time.Hour
			}))
			now := h.currentNow()
			user := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "old@example.com", "old@example.com" })
			taken := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "taken@example.com", "taken@example.com" })
			sess, _ := h.seedSession(user.ID, func(s *public.Session) { s.AAL = tc.aal; s.StepUpVerifiedAt = &now })
			otherSess, _ := h.seedSession(user.ID, func(s *public.Session) { s.AAL = tc.aal })
			actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

			// 1. Anti-enumeration collision publishes SecurityAlertEmailChangeCollision without preparing email.
			coll, err := h.identitySvc.BeginEmailChange(t.Context(), actor, taken.Email, "198.51.100.1")
			if err != nil || coll.RequestID == uuid.Nil() || len(h.fakeMailer.EmailChangeConfirms()) != 0 || len(h.fakeMailer.SecurityAlerts()) != 0 {
				t.Fatalf("BeginEmailChange(collision) = (%+v, %v)", coll, err)
			}
			if !h.hasSecurityAlert(public.SecurityAlertEmailChangeCollision) {
				t.Fatal("expected SecurityAlertEmailChangeCollision")
			}

			// 2. Unified flow sends 1 confirm code to NEW email + 1 #mc_ecc_ cancelable alert to OLD email.
			beginOut, err := h.identitySvc.BeginEmailChange(t.Context(), actor, "  New@Example.NET ", "198.51.100.1")
			okResult(t, err)
			confirms := h.fakeMailer.EmailChangeConfirms()
			alerts := h.fakeMailer.SecurityAlerts()
			if len(confirms) != 1 || confirms[0].ToEmail != "new@example.net" || len(alerts) != 1 || alerts[0].ToEmail != "old@example.com" ||
				!strings.Contains(alerts[0].CancelURL.Reveal(), public.EmailChangeCancelPath+"#mc_ecc_") {
				t.Fatalf("unexpected begin mails: confirms=%+v alerts=%+v", confirms, alerts)
			}
			pending, found, err := h.identitySvc.GetPendingEmailChange(t.Context(), user.ID)
			if err != nil || !found || pending.RequestID != beginOut.RequestID || pending.NewEmail != "new@example.net" {
				t.Fatalf("GetPendingEmailChange = (%+v, %v, %v)", pending, found, err)
			}

			// 3. Wrong code rejected; valid code completes cutover, revokes other session, rotates cookie, alerts old mailbox.
			_, badErr := h.identitySvc.ConfirmEmailChange(t.Context(), actor, public.EmailChangeProof{RequestID: beginOut.RequestID, NewCode: "000000"})
			_ = apperrtest.RequireError(t, badErr, apperr.KindUnauthenticated, public.CodeEmailChangeInvalid)

			rotated, err := h.identitySvc.ConfirmEmailChange(t.Context(), actor, public.EmailChangeProof{
				RequestID: beginOut.RequestID, NewCode: confirms[0].VerifyCode.Reveal(),
			})
			if err != nil || rotated.Token == "" {
				t.Fatalf("ConfirmEmailChange = (%+v, %v)", rotated, err)
			}
			if h.getSession(user.ID, otherSess.ID).RevokedAt == nil {
				t.Fatal("ConfirmEmailChange did not revoke other sessions")
			}
			alerts = h.fakeMailer.SecurityAlerts()
			if len(alerts) != 2 || alerts[1].ToEmail != "old@example.com" ||
				alerts[1].AlertKind != public.SecurityAlertEmailChanged ||
				!alerts[1].ExpiresAt.Equal(now.Add(48*time.Hour)) {
				t.Fatalf("expected SecurityAlertEmailChanged to old@example.com with 48h ExpiresAt, got %+v", alerts)
			}

			// 4. Five wrong attempts permanently lock out a subsequent pending change.
			lockOut, err := h.identitySvc.BeginEmailChange(t.Context(), actor, "locked@example.net", "198.51.100.1")
			okResult(t, err)
			lockConfirms := h.fakeMailer.EmailChangeConfirms()
			lockCode := lockConfirms[len(lockConfirms)-1].VerifyCode.Reveal()
			for range domain.DefaultEmailChangeMaxTries {
				_, tryErr := h.identitySvc.ConfirmEmailChange(t.Context(), actor, public.EmailChangeProof{RequestID: lockOut.RequestID, NewCode: "999999"})
				_ = apperrtest.RequireError(t, tryErr, apperr.KindUnauthenticated, public.CodeEmailChangeInvalid)
			}
			_, lockedErr := h.identitySvc.ConfirmEmailChange(t.Context(), actor, public.EmailChangeProof{RequestID: lockOut.RequestID, NewCode: lockCode})
			_ = apperrtest.RequireError(t, lockedErr, apperr.KindUnauthenticated, public.CodeEmailChangeInvalid)
		})
	}
}

func TestIdentitySessionLoginRevokeGuardsNewDeviceAlertAndLiveClientMetaPG(t *testing.T) {
	t.Parallel()

	t.Run("complete_session_login_default_tenant_and_new_device_alert", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t)
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "landing@example.com", "landing@example.com" })
		otherUser := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner@example.com", "owner@example.com" })

		suspendedTenant := h.seedTenant(user.ID, func(tm *public.Tenant) { tm.Slug = "tenant-suspended"; tm.SuspendedAt = new(now.Add(-time.Hour)) })
		pendingMemberTenant := h.seedTenant(otherUser.ID, func(tm *public.Tenant) {
			tm.Slug = "tenant-pending-member"
			tm.Status = public.TenantPendingDeletion
			tm.DeleteAfter = new(now.Add(24 * time.Hour))
		})
		healthyTenant := h.seedTenant(user.ID, func(tm *public.Tenant) { tm.Slug = "tenant-healthy" })
		h.seedMember(suspendedTenant.ID, user.ID, public.RoleOwner, now.Add(-3*time.Hour))
		h.seedMember(pendingMemberTenant.ID, user.ID, public.RoleMember, now.Add(-2*time.Hour))
		h.seedMember(healthyTenant.ID, user.ID, public.RoleMember, now.Add(-time.Hour))

		// 1. First login skips suspended + non-owner PENDING_DELETION, lands on healthy tenant (no new-device alert on first session).
		var loginRes public.LoginResult
		okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var err error
			loginRes, err = h.sessions.CompleteSessionLogin(txCtx, tx, user, public.LoginClient{ClientIP: "198.51.100.1", UserAgent: "Chrome/120"}, shared.SessionIssueOptions{Assurance: shared.AssuranceAAL1})
			return err
		}))
		if loginRes.Membership == nil || loginRes.Membership.Tenant.ID != healthyTenant.ID || len(loginRes.Tenants) != 2 {
			t.Fatalf("CompleteSessionLogin = (%+v), want healthyTenant + 2 visible tenants", loginRes)
		}
		if h.hasSecurityAlert(public.SecurityAlertNewDeviceLogin) {
			t.Fatal("first login must not emit new_device_login alert")
		}

		// 2. Second login from a new IP+UA emits SecurityAlertNewDeviceLogin; zero selectable tenants still succeeds.
		h.deleteMember(suspendedTenant.ID, user.ID)
		h.deleteMember(healthyTenant.ID, user.ID)
		okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var err error
			loginRes, err = h.sessions.CompleteSessionLogin(txCtx, tx, user, public.LoginClient{ClientIP: "203.0.113.5", UserAgent: "Safari/17"}, shared.SessionIssueOptions{Assurance: shared.AssuranceAAL1})
			return err
		}))
		if loginRes.Membership != nil || len(loginRes.Tenants) != 0 {
			t.Fatalf("zero-tenant CompleteSessionLogin = (%+v), want nil membership and 0 tenants", loginRes)
		}
		if !h.hasSecurityAlert(public.SecurityAlertNewDeviceLogin) {
			t.Fatal("expected SecurityAlertNewDeviceLogin on new IP/UA login")
		}
	})

	t.Run("revoke_other_sessions_guards_and_live_client_meta", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) {
			s.OTPPepper = config.NewSecret("otp-pepper-test-secret-0123456789")
		}))
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "meta-sess@example.com", "meta-sess@example.com" })
		other := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "other-sess@example.com", "other-sess@example.com" })
		s1, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.CreatedAt = now.Add(-10 * time.Minute)
			s.IPMasked = "198.51.100.0/24"
			s.UserAgentSummary = "OldLoginUA/1.0"
		})
		s2, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-5 * time.Minute) })
		s3, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-2 * time.Minute) })
		sRevoked, _ := h.seedSession(user.ID, func(s *public.Session) {
			s.CreatedAt = now.Add(-3 * time.Minute)
			s.RevokedAt = new(now.Add(-time.Second))
		})
		sExpired, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-2 * time.Hour); s.ExpiresAt = now.Add(-time.Second) })
		sForeign, _ := h.seedSession(other.ID, func(s *public.Session) { s.CreatedAt = now.Add(-time.Minute) })

		// 1. Revoked, expired, foreign, unknown sessions rejected without touching s2 or watermark.
		for _, badID := range []uuid.UUID{sRevoked.ID, sExpired.ID, sForeign.ID, uuid.NewV4()} {
			err := h.identitySvc.RevokeOtherSessions(t.Context(), user.ID, badID)
			_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)
		}
		if h.getSession(user.ID, s2.ID).RevokedAt != nil || h.getUser(user.ID).CredentialsRevokedAt != nil {
			t.Fatal("stale RevokeOtherSessions attempts mutated state")
		}

		// 2. Suspended user rejected even with live session.
		h.setUserStatus(user.ID, public.UserSuspended)
		err := h.identitySvc.RevokeOtherSessions(t.Context(), user.ID, s1.ID)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)
		h.setUserStatus(user.ID, public.UserActive)

		// 3. RevokeSession, RevokeOtherSessions, Logout, and VerifyEmailOTP failure record live client IP & UA.
		liveCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
			Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
			ActorID: user.ID.UUID(), SessionID: public.FormatSessionID(s1.ID),
		}), authctx.ClientMeta{ClientIP: "203.0.113.55", UserAgent: "LiveSessionUA/2.0"})

		okResult(t, h.identitySvc.RevokeSession(liveCtx, user.ID, s2.ID))
		h.advance(time.Second)
		okResult(t, h.identitySvc.RevokeOtherSessions(liveCtx, user.ID, s1.ID))
		if h.getSession(user.ID, s3.ID).RevokedAt == nil || h.getSession(user.ID, s1.ID).RevokedAt != nil {
			t.Fatal("expected s3 revoked and s1 still active")
		}
		h.advance(time.Second)
		okResult(t, h.identitySvc.Logout(liveCtx, user.ID, s1.ID))
		h.advance(time.Second)

		cid := h.seedOTPChallenge(user.EmailNormalized, "LOGIN", "123456", "")
		_, err = h.identitySvc.VerifyEmailOTP(t.Context(), public.VerifyEmailOTPInput{
			ChallengeID: cid, Email: user.EmailNormalized, Code: "000000", ClientIP: "198.51.100.77", UserAgent: "OTPBrowser/3.0\n",
		})
		_ = apperrtest.RequireCode(t, err, public.CodeOTPInvalid)

		evts := h.securityEvents()
		if len(evts) != 4 {
			t.Fatalf("got %d security events, want 4: %+v", len(evts), evts)
		}
		want := []struct{ action, ip, ua string }{
			{shared.AuditSessionRevoke, "203.0.113.0/24", "LiveSessionUA/2.0"},
			{shared.AuditSessionRevokeOthers, "203.0.113.0/24", "LiveSessionUA/2.0"},
			{shared.AuditSessionLogout, "203.0.113.0/24", "LiveSessionUA/2.0"},
			{shared.AuditOTPVerify, "198.51.100.0/24", "OTPBrowser/3.0"},
		}
		for i, w := range want {
			if evts[i].Action != w.action || evts[i].IPMasked != w.ip || evts[i].UserAgentSummary != w.ua {
				t.Errorf("event[%d] = (%q, %q, %q), want (%q, %q, %q)", i, evts[i].Action, evts[i].IPMasked, evts[i].UserAgentSummary, w.action, w.ip, w.ua)
			}
		}
	})
}

func TestIdentityAvatarUploadRaceRollbackCleanupAndSignupBoundariesPG(t *testing.T) {
	t.Parallel()

	samplePNG1 := iamtest.SamplePNG(64, 64, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	samplePNG2 := iamtest.SamplePNG(64, 64, color.RGBA{R: 0, G: 255, B: 0, A: 255})

	t.Run("upload_overwrite_db_rollback_delete_and_erasure_cleanup", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withAvatars())
		now := h.currentNow()
		user := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "ada@example.com", "ada@example.com" })
		sess, _ := h.seedSession(user.ID, func(s *public.Session) { s.StepUpVerifiedAt = &now })

		up1, err := h.identitySvc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{UserID: user.ID, ImageData: samplePNG1, ContentType: "image/png"})
		okResult(t, err)
		key1 := up1.AvatarObjectKey
		if !strings.HasPrefix(key1, "users/"+user.ID.String()+"/") || !h.avatars.Has(key1) {
			t.Fatalf("unexpected first avatar key %q", key1)
		}

		up2, err := h.identitySvc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{UserID: user.ID, ImageData: samplePNG2})
		okResult(t, err)
		key2 := up2.AvatarObjectKey
		if key2 == key1 || !h.avatars.Has(key2) || !h.avatars.Has(key1) {
			t.Fatalf("overwrite must store %q while keeping %q readable during grace window", key2, key1)
		}
		replaceJob, ok := h.enqueuedAvatarDeleteJob(key1)
		if !ok || replaceJob.Opts == nil || !replaceJob.Opts.ScheduledAt.Equal(now.Add(shared.AvatarReplaceDeleteDelay)) {
			t.Fatalf("expected delayed delete job for %q at %v, got ok=%v opts=%+v", key1, now.Add(shared.AvatarReplaceDeleteDelay), ok, replaceJob.Opts)
		}

		// Post-S3 PG tx failure via ctx cancel in SetAfterPutFunc cleans up newly uploaded object while preserving key1 (grace) and key2 (active).
		enqBeforeFail := len(h.enqueuedAvatarDeleteKeys())
		failCtx, cancel := context.WithCancel(t.Context())
		h.avatars.SetAfterPutFunc(func(string) { cancel() })
		_, failErr := h.identitySvc.UploadMyAvatar(failCtx, public.UploadMyAvatarInput{UserID: user.ID, ImageData: samplePNG1})
		h.avatars.SetAfterPutFunc(nil)
		if failErr == nil {
			t.Fatal("expected canceled DB tx to abort UploadMyAvatar")
		}
		if keys := h.avatars.Keys(); len(keys) != 2 || !h.avatars.Has(key1) || !h.avatars.Has(key2) {
			t.Fatalf("expected zero orphaned avatar objects after DB failure (only grace %q and active %q), got %v", key1, key2, keys)
		}
		if got := len(h.enqueuedAvatarDeleteKeys()); got != enqBeforeFail {
			t.Fatalf("failed DB update unexpectedly enqueued delete job: %d -> %d", enqBeforeFail, got)
		}

		// DeleteMyAvatar clears DB, enqueues immediate durable delete job, deletes key2 immediately; repeat is idempotent.
		cleared, err := h.identitySvc.DeleteMyAvatar(t.Context(), user.ID)
		if err != nil || cleared.AvatarObjectKey != "" || h.avatars.Has(key2) {
			t.Fatalf("DeleteMyAvatar failed: %+v err=%v", cleared, err)
		}
		delJob2, ok := h.enqueuedAvatarDeleteJob(key2)
		if !ok || (delJob2.Opts != nil && !delJob2.Opts.ScheduledAt.IsZero()) {
			t.Fatalf("expected immediate delete job for %q, got ok=%v opts=%+v", key2, ok, delJob2.Opts)
		}
		clearedAgain, err := h.identitySvc.DeleteMyAvatar(t.Context(), user.ID)
		if err != nil || clearedAgain.AvatarObjectKey != "" {
			t.Fatalf("second DeleteMyAvatar should be idempotent: %+v err=%v", clearedAgain, err)
		}

		// DeleteMyAccount deletes BOTH user avatar and expedited-deleted PENDING_DELETION tenant avatar immediately.
		reUp, err := h.identitySvc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{UserID: user.ID, ImageData: samplePNG1})
		okResult(t, err)
		userAvatarKey := reUp.AvatarObjectKey

		pendingTenant := h.seedTenant(user.ID, func(tm *public.Tenant) {
			tm.Slug = "expiring-team"
			tm.Status = public.TenantPendingDeletion
			tm.DeleteAfter = new(now.Add(7 * 24 * time.Hour))
		})
		tenantAvatarKey, err := h.avatars.NewTenantKey(pendingTenant.ID)
		okResult(t, err)
		h.avatars.SeedObject(tenantAvatarKey, samplePNG2)
		pendingTenant.AvatarObjectKey = tenantAvatarKey
		h.updateTenantRow(pendingTenant)
		h.seedMember(pendingTenant.ID, user.ID, public.RoleOwner, now)

		okResult(t, h.identitySvc.DeleteMyAccount(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}))
		if h.avatars.Has(userAvatarKey) || h.avatars.Has(tenantAvatarKey) {
			t.Fatalf("DeleteMyAccount left avatars in S3: %v", h.avatars.Keys())
		}
		for _, wantKey := range []string{userAvatarKey, tenantAvatarKey} {
			job, found := h.enqueuedAvatarDeleteJob(wantKey)
			if !found || (job.Opts != nil && !job.Opts.ScheduledAt.IsZero()) {
				t.Fatalf("expected immediate durable delete job for %q, got ok=%v opts=%+v", wantKey, found, job.Opts)
			}
		}
		if h.getUser(user.ID).AvatarObjectKey != "" {
			t.Fatal("expected tombstoned user avatar_object_key cleared")
		}

		// Executing queued avatar delete jobs reclaims the delayed replacement key1 cleanly.
		h.drainAvatarDeleteJobs()
		if len(h.avatars.Keys()) != 0 {
			t.Fatalf("expected all avatar objects reclaimed after draining delete jobs, got %v", h.avatars.Keys())
		}
	})

	t.Run("concurrent_overwrite_zero_orphans_race_on_pg18", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withAvatars())
		user := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "race@example.com", "race@example.com" })

		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for range workers {
			wg.Go(func() {
				if _, err := h.identitySvc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{UserID: user.ID, ImageData: samplePNG1}); err != nil {
					errs <- err
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent UploadMyAvatar failed: %v", err)
		}

		finalUser := h.getUser(user.ID)
		if finalUser.AvatarObjectKey == "" {
			t.Fatal("expected final user to have active avatar key")
		}
		if keys := h.avatars.Keys(); len(keys) != workers || !h.avatars.Has(finalUser.AvatarObjectKey) {
			t.Fatalf("expected all %d uploaded avatars readable during grace window including active %q, got %v", workers, finalUser.AvatarObjectKey, keys)
		}
		delJobs := h.enqueuedAvatarDeleteKeys()
		if len(delJobs) != workers-1 || slices.Contains(delJobs, finalUser.AvatarObjectKey) {
			t.Fatalf("expected %d superseded delete jobs excluding active key %q, got %v", workers-1, finalUser.AvatarObjectKey, delJobs)
		}
		wantScheduledAt := h.currentNow().Add(shared.AvatarReplaceDeleteDelay)
		for _, k := range delJobs {
			job, ok := h.enqueuedAvatarDeleteJob(k)
			if !ok || job.Opts == nil || !job.Opts.ScheduledAt.Equal(wantScheduledAt) {
				t.Fatalf("expected delayed delete job for %q at %v, got ok=%v opts=%+v", k, wantScheduledAt, ok, job.Opts)
			}
		}
		h.drainAvatarDeleteJobs()
		if keys := h.avatars.Keys(); len(keys) != 1 || keys[0] != finalUser.AvatarObjectKey {
			t.Fatalf("expected strictly 1 live avatar matching DB (%q) after draining delayed delete jobs, got %v", finalUser.AvatarObjectKey, keys)
		}
	})

	t.Run("signup_avatar_independent_copy_single_tenant_ingest_fail_and_rollback", func(t *testing.T) {
		t.Parallel()
		// 1. Multi-tenant CREATE_PERSONAL independent copy + DeleteMyAvatar + manual CreateTenant + rollback + pending signup ticket.
		h := newIAMServiceHarness(t, withAvatars())
		sanitized, err := h.avatars.Process(t.Context(), samplePNG1, "image/png")
		okResult(t, err)
		h.avatars.SetFetchFunc(func(_ context.Context, rawURL string) ([]byte, error) {
			if strings.Contains(rawURL, "evil.svg") {
				return nil, errors.New("simulated ssrf or svg rejection")
			}
			return sanitized, nil
		})

		res, err := h.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName: "Alice", SuggestedAvatarURL: "https://cdn.idp.example/alice.png",
			AuthMethod: "oauth_google", Client: public.LoginClient{ClientIP: "198.51.100.1"},
			Validate: noopSignupValidatePG, Bind: noopSignupBindPG,
		}, identity.LoginDecision{Email: "alice@example.com", Locale: "en-US"})
		okResult(t, err)
		userKey := res.User.AvatarObjectKey
		allTenants := h.allTenants()
		if len(allTenants) != 1 {
			t.Fatalf("expected 1 personal tenant, got %d", len(allTenants))
		}
		tenantKey := allTenants[0].AvatarObjectKey
		userBytes, okU := h.avatars.GetBytes(userKey)
		tenantBytes, okT := h.avatars.GetBytes(tenantKey)
		if !okU || !okT || tenantKey == userKey || !bytes.Equal(userBytes, tenantBytes) {
			t.Fatalf("expected independent identical avatar copies: user=%q tenant=%q", userKey, tenantKey)
		}

		// Deleting user avatar does not affect personal tenant; manual CreateTenant does not copy user avatar.
		_, err = h.identitySvc.DeleteMyAvatar(t.Context(), res.User.ID)
		okResult(t, err)
		if h.avatars.Has(userKey) || !h.avatars.Has(tenantKey) || h.getTenant(allTenants[0].ID).AvatarObjectKey != tenantKey {
			t.Fatal("DeleteMyAvatar unexpectedly affected personal tenant avatar")
		}
		_, err = h.identitySvc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{UserID: res.User.ID, ImageData: samplePNG1})
		okResult(t, err)
		second, err := h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: res.User.ID, Slug: "second-team", DisplayName: "Second Team"})
		okResult(t, err)
		if second.Tenant.AvatarObjectKey != "" {
			t.Fatalf("manual CreateTenant copied user avatar: %q", second.Tenant.AvatarObjectKey)
		}

		// Ingest failure never fails signup.
		resilient, err := h.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName: "Resilient", SuggestedAvatarURL: "https://cdn.idp.example/evil.svg",
			AuthMethod: "oauth_oidc", Client: public.LoginClient{ClientIP: "198.51.100.4"},
			Validate: noopSignupValidatePG, Bind: noopSignupBindPG,
		}, identity.LoginDecision{Email: "resilient@example.com", Locale: "en-US"})
		if err != nil || resilient.User.AvatarObjectKey != "" {
			t.Fatalf("ingest failure should not fail signup: (%+v, %v)", resilient, err)
		}

		// DB failure during signup (failing Bind callback) rolls back PG tx AND cleans up both pre-uploaded S3 blobs.
		keysBeforeRollback := len(h.avatars.Keys())
		putsBeforeRollback := len(h.avatars.Puts())
		_, provErr := h.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName: "Rollback", SuggestedAvatarURL: "https://cdn.idp.example/rollback.png",
			AuthMethod: "oauth_google", Client: public.LoginClient{ClientIP: "198.51.100.5"},
			Validate: noopSignupValidatePG,
			Bind: func(context.Context, db.Tx, public.User) error {
				return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "simulated db failure")
			},
		}, identity.LoginDecision{Email: "rollback@example.com", Locale: "en-US"})
		if provErr == nil {
			t.Fatal("expected signup to fail on Bind error")
		}
		if len(h.avatars.Puts())-putsBeforeRollback != 2 || len(h.avatars.Keys()) != keysBeforeRollback {
			t.Fatalf("expected 2 pre-tx puts cleaned up on rollback: putsDelta=%d keysBefore=%d keysAfter=%d",
				len(h.avatars.Puts())-putsBeforeRollback, keysBeforeRollback, len(h.avatars.Keys()))
		}

		// 2. Single-tenant BOOTSTRAP_INSTANCE and JOIN_DEFAULT_TENANT never copy user avatar to shared default tenant.
		hSingle := newIAMServiceHarness(t, withAvatars(), withSettings(func(s *shared.CustomerSettings) {
			s.TenancyMode = public.TenancyModeSingle
		}))
		hSingle.avatars.SetFetchFunc(func(_ context.Context, _ string) ([]byte, error) { return sanitized, nil })
		first, err := hSingle.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName: "Founder", SuggestedAvatarURL: "https://cdn.idp.example/founder.png",
			AuthMethod: "oauth_github", Client: public.LoginClient{ClientIP: "198.51.100.2"},
			Validate: noopSignupValidatePG, Bind: noopSignupBindPG,
		}, identity.LoginDecision{Email: "founder@example.com", Locale: "en-US", SingleTenantBootstrap: true})
		okResult(t, err)
		singleTenants := hSingle.allTenants()
		if first.User.AvatarObjectKey == "" || len(singleTenants) != 1 || singleTenants[0].AvatarObjectKey != "" {
			t.Fatalf("BOOTSTRAP_INSTANCE avatar mismatch: user=%q tenants=%+v", first.User.AvatarObjectKey, singleTenants)
		}
		joined, err := hSingle.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName: "Member", SuggestedAvatarURL: "https://cdn.idp.example/member.png",
			AuthMethod: "oauth_github", Client: public.LoginClient{ClientIP: "198.51.100.3"},
			Validate: noopSignupValidatePG, Bind: noopSignupBindPG,
		}, identity.LoginDecision{Email: "member@example.com", Locale: "en-US", SingleTenantJoinTenantID: singleTenants[0].ID})
		okResult(t, err)
		if joined.User.AvatarObjectKey == "" || hSingle.getTenant(singleTenants[0].ID).AvatarObjectKey != "" {
			t.Fatal("JOIN_DEFAULT_TENANT avatar mismatch")
		}
	})
}

func TestIdentityLifecycleSnapshotsMagicLinkAndPreSignupConsentPG(t *testing.T) {
	t.Parallel()

	t.Run("lifecycle_snapshots", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t)
		now := h.currentNow()
		suspAt := now.Add(-2 * time.Hour)
		delAfter := now.Add(7 * 24 * time.Hour)

		activeUser := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "snap-active@example.com", "snap-active@example.com"
		})
		suspUser := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "snap-susp@example.com", "snap-susp@example.com"
			u.Status = public.UserSuspended
			u.UpdatedAt = suspAt
		})
		delUser := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "snap-del@example.com", "snap-del@example.com"
			u.Status = public.UserDeletedTombstone
		})

		activeTenant := h.seedTenant(activeUser.ID, func(tm *public.Tenant) { tm.Slug = "snap-active" })
		pendingSuspTenant := h.seedTenant(activeUser.ID, func(tm *public.Tenant) {
			tm.Slug = "snap-pending-susp"
			tm.Status = public.TenantPendingDeletion
			tm.SuspendedAt = &suspAt
			tm.DeleteAfter = &delAfter
		})
		deletedTenant := h.seedTenant(activeUser.ID, func(tm *public.Tenant) { tm.Slug = "snap-deleted"; tm.Status = public.TenantDeleted })

		gotActive, err := h.identitySvc.GetTenantLifecycleState(t.Context(), activeTenant.ID)
		if err != nil || !gotActive.Found || gotActive.Status != public.TenantActive || gotActive.Suspended || !gotActive.ResolvedAt.Equal(now) {
			t.Fatalf("active tenant snapshot = (%+v, %v)", gotActive, err)
		}
		gotPending, err := h.identitySvc.GetTenantLifecycleState(t.Context(), pendingSuspTenant.ID)
		if err != nil || !gotPending.Found || gotPending.Status != public.TenantPendingDeletion || !gotPending.Suspended || !gotPending.SuspendedAt.Equal(suspAt) || !gotPending.DeleteAfter.Equal(delAfter) {
			t.Fatalf("pending suspended tenant snapshot = (%+v, %v)", gotPending, err)
		}
		gotDeleted, err := h.identitySvc.GetTenantLifecycleState(t.Context(), deletedTenant.ID)
		if err != nil || !gotDeleted.Found || gotDeleted.Status != public.TenantDeleted || gotDeleted.Suspended {
			t.Fatalf("deleted tenant snapshot = (%+v, %v)", gotDeleted, err)
		}
		gotUnknownT, err := h.identitySvc.GetTenantLifecycleState(t.Context(), public.NewTenantID())
		if err != nil || gotUnknownT.Found {
			t.Fatalf("unknown tenant snapshot = (%+v, %v)", gotUnknownT, err)
		}

		gotUActive, err := h.identitySvc.GetUserLifecycleState(t.Context(), activeUser.ID)
		if err != nil || !gotUActive.Found || gotUActive.Status != public.UserActive || gotUActive.IsSuspended() {
			t.Fatalf("active user snapshot = (%+v, %v)", gotUActive, err)
		}
		gotUSusp, err := h.identitySvc.GetUserLifecycleState(t.Context(), suspUser.ID)
		if err != nil || !gotUSusp.Found || gotUSusp.Status != public.UserSuspended || !gotUSusp.IsSuspended() || !gotUSusp.SuspendedAt.Equal(suspAt) {
			t.Fatalf("suspended user snapshot = (%+v, %v)", gotUSusp, err)
		}
		gotUDel, err := h.identitySvc.GetUserLifecycleState(t.Context(), delUser.ID)
		if err != nil || !gotUDel.Found || gotUDel.Status != public.UserDeletedTombstone || gotUDel.IsSuspended() {
			t.Fatalf("deleted user snapshot = (%+v, %v)", gotUDel, err)
		}
		gotUnknownU, err := h.identitySvc.GetUserLifecycleState(t.Context(), public.NewUserID())
		if err != nil || gotUnknownU.Found {
			t.Fatalf("unknown user snapshot = (%+v, %v)", gotUnknownU, err)
		}
	})

	t.Run("magic_link_mutual_invalidation_admission_context_and_guards", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withFakeLimiter(), withMailer(), withSettings(func(s *shared.CustomerSettings) {
			s.OTPPepper = config.NewSecret("magic-link-test-otp-pepper-123456")
		}))
		now := h.currentNow()

		// 1. Magic link signs up new user and invalidates paired OTP code (and replay).
		send1, err := h.identitySvc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{Email: "magic-new@example.com", ClientIP: "198.51.100.1"}, "en-US")
		okResult(t, err)
		m1 := h.fakeMailer.AuthOTPs()[0]
		tok1 := extractMagicTokenFromURLPG(t, m1.MagicLinkURL.Reveal())
		res1, err := h.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
			MagicToken: tok1, ClientIP: "198.51.100.1", UserAgent: "Chrome/126.0",
		})
		if err != nil || res1.Outcome != public.AuthOutcomeAuthenticated || res1.User.EmailNormalized != "magic-new@example.com" {
			t.Fatalf("VerifyEmailMagicLink(signup) = (%+v, %v)", res1, err)
		}
		_, err = h.identitySvc.VerifyEmailOTP(t.Context(), public.VerifyEmailOTPInput{
			ChallengeID: send1.ChallengeID, Email: "magic-new@example.com", Code: m1.Code.Reveal(), ClientIP: "198.51.100.1",
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)
		_, err = h.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{MagicToken: tok1, ClientIP: "198.51.100.1"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)

		// 2. Reverse mutual invalidation: OTP invalidates paired magic link.
		send2, err := h.identitySvc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{Email: "magic-new@example.com", ClientIP: "198.51.100.2"}, "en-US")
		okResult(t, err)
		m2 := h.fakeMailer.AuthOTPs()[1]
		tok2 := extractMagicTokenFromURLPG(t, m2.MagicLinkURL.Reveal())
		res2, err := h.identitySvc.VerifyEmailOTP(t.Context(), public.VerifyEmailOTPInput{
			ChallengeID: send2.ChallengeID, Email: "magic-new@example.com", Code: m2.Code.Reveal(), ClientIP: "198.51.100.2",
		})
		if err != nil || res2.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("VerifyEmailOTP(2) = (%+v, %v)", res2, err)
		}
		_, err = h.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{MagicToken: tok2, ClientIP: "198.51.100.2"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)

		// 3. MFA user receives MFA_REQUIRED via magic link; STEP_UP challenge row rejected; malformed & expired rejected; rate limit applies.
		h.seedTOTP(res1.User.ID, []byte("totp-ct"), &now)
		_, err = h.identitySvc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{Email: "magic-new@example.com", ClientIP: "198.51.100.3"}, "en-US")
		okResult(t, err)
		tok3 := extractMagicTokenFromURLPG(t, h.fakeMailer.AuthOTPs()[2].MagicLinkURL.Reveal())
		mfaRes, err := h.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{MagicToken: tok3, ClientIP: "198.51.100.3"})
		if err != nil || mfaRes.Outcome != public.AuthOutcomeMFARequired || mfaRes.MFATicket == "" {
			t.Fatalf("VerifyEmailMagicLink(MFA) = (%+v, %v)", mfaRes, err)
		}

		const stepUpTok = "mc_mlk_0123456789abcdef0123456789ABCDEF"
		h.seedOTPChallenge("magic-new@example.com", "STEP_UP", "123456", stepUpTok)
		_, err = h.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{MagicToken: stepUpTok, ClientIP: "198.51.100.4"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)

		for _, bad := range []string{"", "mc_bad_0123456789abcdef0123456789ABCDEF", "mc_mlk_short"} {
			_, err = h.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{MagicToken: bad, ClientIP: "198.51.100.4"})
			_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)
		}

		_, err = h.identitySvc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{Email: "expire@example.com", ClientIP: "198.51.100.5"}, "en-US")
		okResult(t, err)
		tok4 := extractMagicTokenFromURLPG(t, h.fakeMailer.AuthOTPs()[3].MagicLinkURL.Reveal())
		h.advance(15 * time.Minute)
		_, err = h.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{MagicToken: tok4, ClientIP: "198.51.100.5"})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeOTPInvalid)

		h.fakeLimiter.SetAllow(false)
		_, err = h.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{MagicToken: tok4, ClientIP: "198.51.100.7"})
		_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)

		// 4. Closed-signup server-stored admission context (tenant invite + signup invite code) and non-burning OTP on denial.
		hClosed := newIAMServiceHarness(t, withMailer(), withAdmissionHook(), withSettings(func(s *shared.CustomerSettings) {
			s.Admission = public.AdmissionPolicy{OpenSignup: false, AllowTenantInviteSignup: true}
			s.OTPPepper = config.NewSecret("magic-link-closed-otp-pepper-123456")
		}))
		hClosed.admission.SeedInviteCode("mc_sinv_valid_1", uuid.Nil())
		founder := hClosed.seedUser()
		founderTenant := hClosed.seedTenant(founder.ID, func(tm *public.Tenant) { tm.DisplayName = "Invited Workspace" })
		hClosed.seedMember(founderTenant.ID, founder.ID, public.RoleOwner, hClosed.currentNow())
		invToken := hClosed.seedMemberInvitation(founderTenant.ID, founder.ID, "invited-mlk@example.com")

		_, err = hClosed.identitySvc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{
			Email: "invited-mlk@example.com", TenantInvitationToken: invToken, ClientIP: "198.51.100.10",
		}, "en-US")
		okResult(t, err)
		invURL := hClosed.fakeMailer.AuthOTPs()[0].MagicLinkURL.Reveal()
		if strings.Contains(invURL, invToken) {
			t.Fatalf("magic link URL leaked invitation token: %q", invURL)
		}
		invRes, err := hClosed.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
			MagicToken: extractMagicTokenFromURLPG(t, invURL), ClientIP: "198.51.100.10",
		})
		if err != nil || invRes.Outcome != public.AuthOutcomeAuthenticated || len(invRes.Tenants) != 1 || invRes.Tenants[0].Tenant.ID != founderTenant.ID {
			t.Fatalf("VerifyEmailMagicLink(invited) = (%+v, %v)", invRes, err)
		}

		_, err = hClosed.identitySvc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{
			Email: "code-mlk@example.com", SignupInviteCode: "mc_sinv_valid_1", ClientIP: "198.51.100.11",
		}, "en-US")
		okResult(t, err)
		codeURL := hClosed.fakeMailer.AuthOTPs()[1].MagicLinkURL.Reveal()
		if strings.Contains(codeURL, "mc_sinv_valid_1") {
			t.Fatalf("magic link URL leaked signup invite code: %q", codeURL)
		}
		codeRes, err := hClosed.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{
			MagicToken: extractMagicTokenFromURLPG(t, codeURL), ClientIP: "198.51.100.11",
		})
		if err != nil || codeRes.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("VerifyEmailMagicLink(signup invite code) = (%+v, %v)", codeRes, err)
		}

		const deniedMagic = "mc_mlk_11112222333344445555666677778888"
		deniedCID := hClosed.seedOTPChallenge("denied-mlk@example.com", "LOGIN", "654321", deniedMagic)
		deniedRes, err := hClosed.identitySvc.VerifyEmailMagicLink(t.Context(), public.VerifyEmailMagicLinkInput{MagicToken: deniedMagic, ClientIP: "198.51.100.12"})
		if err != nil || deniedRes.Outcome != public.AuthOutcomeInviteRequired {
			t.Fatalf("VerifyEmailMagicLink(denied) = (%+v, %v)", deniedRes, err)
		}
		hClosed.admission.SeedInviteCode("mc_sinv_valid_2", uuid.Nil())
		otpRes, err := hClosed.identitySvc.VerifyEmailOTP(t.Context(), public.VerifyEmailOTPInput{
			ChallengeID: deniedCID, Email: "denied-mlk@example.com", Code: "654321", SignupInviteCode: "mc_sinv_valid_2", ClientIP: "198.51.100.12",
		})
		if err != nil || otpRes.Outcome != public.AuthOutcomeAuthenticated {
			t.Fatalf("VerifyEmailOTP after denied magic link = (%+v, %v)", otpRes, err)
		}
	})

	t.Run("pre_signup_consent_validation_concurrency_and_parity", func(t *testing.T) {
		t.Parallel()
		docs := []public.LegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/legal/terms"},
			{Type: "privacy_policy", Version: "2026-12-01", URL: "https://example.com/legal/privacy"},
		}
		h := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) {
			s.RequireSignupConfirmation = true
			s.RequiredLegalDocuments = docs
			s.LocalPasswordEnabled = true
			s.OTPPepper = config.NewSecret("test-otp-pepper-at-least-16-bytes")
		}))
		ctx := t.Context()

		// 1. VerifyEmailOTP consumes OTP, issues SignupTicket, validates agreements & display_name BEFORE burning ticket, provisions atomically.
		cid := h.seedOTPChallenge("alice@example.com", "LOGIN", "123456", "")
		verifyRes, err := h.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
			ChallengeID: cid, Email: "alice@example.com", Code: "123456",
			UserDisplayName: "Alice", TenantDisplayName: "Alice Lab", ClientIP: "203.0.113.10", UserAgent: "TestBrowser/1.0",
		})
		okResult(t, err)
		if verifyRes.Outcome != public.AuthOutcomeSignupRequired || !public.IsSignupTicketShape(verifyRes.SignupTicket) || len(h.legalAcceptances()) != 0 {
			t.Fatalf("unexpected VerifyEmailOTP pre-signup result: %+v", verifyRes)
		}
		_, replayOTPErr := h.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{ChallengeID: cid, Email: "alice@example.com", Code: "123456", ClientIP: "203.0.113.10"})
		_ = apperrtest.RequireCode(t, replayOTPErr, public.CodeOTPInvalid)

		// Validation-before-burn (missing/stale/dup/unknown legal docs + control-char display name).
		for _, bad := range [][]public.AcceptedLegalDocument{
			nil,
			{{Type: "terms_of_service", Version: "2026-12-01"}},
			{{Type: "terms_of_service", Version: "2025-01-01"}, {Type: "privacy_policy", Version: "2026-12-01"}},
			{{Type: "terms_of_service", Version: "2026-12-01"}, {Type: "terms_of_service", Version: "2026-12-01"}, {Type: "privacy_policy", Version: "2026-12-01"}},
			{{Type: "terms_of_service", Version: "2026-12-01"}, {Type: "privacy_policy", Version: "2026-12-01"}, {Type: "unknown_doc", Version: "1"}},
		} {
			_, consumed, cErr := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
				SignupTicket: verifyRes.SignupTicket, AcceptedAgreements: bad, Client: public.LoginClient{ClientIP: "203.0.113.10"},
			})
			_ = apperrtest.RequireError(t, cErr, apperr.KindInvalidInput, public.CodeLegalAcceptanceRequired)
			if consumed {
				t.Fatal("invalid agreements burned signup ticket prematurely")
			}
		}
		validAgreements := []public.AcceptedLegalDocument{
			{Type: "terms_of_service", Version: "2026-12-01"},
			{Type: "privacy_policy", Version: "2026-12-01"},
		}
		_, badNameConsumed, badNameErr := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
			SignupTicket: verifyRes.SignupTicket, DisplayName: "Alice\nBad", AcceptedAgreements: validAgreements, Client: public.LoginClient{ClientIP: "203.0.113.10"},
		})
		_ = apperrtest.RequireError(t, badNameErr, apperr.KindInvalidInput, public.CodeInvalidInput)
		if badNameConsumed {
			t.Fatal("invalid display_name burned signup ticket")
		}

		completed, consumedOK, err := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
			SignupTicket: verifyRes.SignupTicket, DisplayName: "Alice Confirmed", TenantDisplayName: "Alice Tenant",
			AcceptedAgreements: validAgreements, Client: public.LoginClient{ClientIP: "203.0.113.42", UserAgent: "TestBrowser/2.0"},
		})
		if err != nil || !consumedOK || completed.Outcome != public.AuthOutcomeAuthenticated ||
			!regexp.MustCompile(`^alice-tenant-[0-9a-hjkmnp-tv-z]{6}$`).MatchString(completed.Tenants[0].Tenant.Slug) {
			t.Fatalf("CompleteSignup = (%+v, consumed=%v, err=%v)", completed, consumedOK, err)
		}
		if accepts := h.legalAcceptances(); len(accepts) != 2 || accepts[0].SignupMethod != "EMAIL_OTP" || accepts[0].IPMasked != "203.0.113.0/24" {
			t.Fatalf("unexpected legal acceptances: %+v", accepts)
		}
		_, replayConsumed, replayErr := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
			SignupTicket: verifyRes.SignupTicket, AcceptedAgreements: validAgreements, Client: public.LoginClient{ClientIP: "203.0.113.42"},
		})
		_ = apperrtest.RequireCode(t, replayErr, public.CodeSignupTicketInvalid)
		if replayConsumed {
			t.Fatal("replaying consumed ticket must report consumed=false")
		}

		// 2. Concurrent double-submit of CompleteSignup allows strictly 1 winner.
		raceCID := h.seedOTPChallenge("race-signup@example.com", "LOGIN", "111222", "")
		raceIssued, err := h.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
			ChallengeID: raceCID, Email: "race-signup@example.com", Code: "111222", ClientIP: "198.51.100.5",
		})
		okResult(t, err)
		var winners, invalidErrs atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				r, c, cErr := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
					SignupTicket: raceIssued.SignupTicket, AcceptedAgreements: validAgreements, Client: public.LoginClient{ClientIP: "198.51.100.5"},
				})
				if cErr == nil && c && r.Outcome == public.AuthOutcomeAuthenticated {
					winners.Add(1)
				} else if ae, ok := errors.AsType[*apperr.Error](cErr); ok && ae.Code == public.CodeSignupTicketInvalid {
					invalidErrs.Add(1)
				}
			})
		}
		wg.Wait()
		if winners.Load() != 1 || invalidErrs.Load() != 7 {
			t.Fatalf("concurrent CompleteSignup winners=%d invalid=%d, want 1 and 7", winners.Load(), invalidErrs.Load())
		}

		// 3. Password parity, concurrent duplicate email race, corrupted fallback hint validation before burn.
		_, pwNoAgreeErr := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "pw@example.com", Password: "VeryStrongPassword!2026", Client: public.LoginClient{ClientIP: "198.51.100.23"},
		})
		_ = apperrtest.RequireError(t, pwNoAgreeErr, apperr.KindInvalidInput, public.CodeLegalAcceptanceRequired)
		pwRes, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "pw@example.com", Password: "VeryStrongPassword!2026", AcceptedAgreements: validAgreements,
			Client: public.LoginClient{ClientIP: "198.51.100.23", UserAgent: "PasswordClient/1.0"},
		})
		if err != nil || pwRes.Outcome != public.AuthOutcomeAuthenticated || pwRes.Tenants[0].Tenant.DisplayName != "pw's Team" {
			t.Fatalf("RegisterWithPassword with agreements = (%+v, %v)", pwRes, err)
		}

		// Corrupt fallback hint rejected before GetDel without burning ticket.
		rawCorrupt, _, corruptDigest, err := crypto.GenerateStructuredToken(public.SignupTicketTokenPrefix, 32)
		okResult(t, err)
		okResult(t, h.ceremonies.SaveSignupTicket(ctx, corruptDigest[:], domain.SignupTicketRecord{
			TicketID: uuid.NewV7(), EmailNormalized: "corrupt@example.com", AuthMethod: "EMAIL_OTP",
			SuggestedDisplayName: "Corrupt\nHint", IssuedAt: h.currentNow(), ExpiresAt: h.currentNow().Add(15 * time.Minute),
		}, 15*time.Minute))
		_, corruptConsumed, corruptErr := h.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
			SignupTicket: rawCorrupt, AcceptedAgreements: validAgreements, Client: public.LoginClient{ClientIP: "198.51.100.25"},
		})
		_ = apperrtest.RequireError(t, corruptErr, apperr.KindInvalidInput, public.CodeInvalidInput)
		if corruptConsumed {
			t.Fatal("invalid fallback hint burned ticket")
		}
		_, stillAliveErr := h.ceremonies.GetSignupTicket(ctx, corruptDigest[:])
		okResult(t, stillAliveErr)

		// 4. Closed-admission invite cancel keeps invitation PENDING + single-tenant BOOTSTRAP_INSTANCE pre-signup.
		hClosed := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) {
			s.Admission = public.AdmissionPolicy{OpenSignup: false, AllowTenantInviteSignup: true}
			s.RequireSignupConfirmation = true
			s.RequiredLegalDocuments = docs[:1]
			s.OTPPepper = config.NewSecret("test-otp-pepper-at-least-16-bytes")
		}))
		founder := hClosed.seedUser()
		founderTenant := hClosed.seedTenant(founder.ID, func(tm *public.Tenant) { tm.DisplayName = "Acme Research" })
		hClosed.seedMember(founderTenant.ID, founder.ID, public.RoleOwner, hClosed.currentNow())
		invToken := hClosed.seedMemberInvitation(founderTenant.ID, founder.ID, "invitee@example.com")

		cidInv := hClosed.seedOTPChallenge("invitee@example.com", "LOGIN", "555666", "")
		invSignup, err := hClosed.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
			ChallengeID: cidInv, Email: "invitee@example.com", Code: "555666", TenantInvitationToken: invToken, ClientIP: "198.51.100.21",
		})
		okResult(t, err)
		pendingInv, err := hClosed.identitySvc.GetPendingSignup(ctx, invSignup.SignupTicket, "198.51.100.21")
		if err != nil || pendingInv.TenantMode != public.SignupTenantModeJoinInvitedTenant || pendingInv.InvitedTenantName != "Acme Research" {
			t.Fatalf("invited PendingSignup = (%+v, %v)", pendingInv, err)
		}
		okResult(t, hClosed.identitySvc.CancelPendingSignup(ctx, invSignup.SignupTicket, "198.51.100.21"))
		_, afterCancelErr := hClosed.identitySvc.GetPendingSignup(ctx, invSignup.SignupTicket, "198.51.100.21")
		_ = apperrtest.RequireCode(t, afterCancelErr, public.CodeSignupTicketInvalid)
		cidInv2 := hClosed.seedOTPChallenge("invitee@example.com", "LOGIN", "777888", "")
		invSignup2, err := hClosed.identitySvc.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
			ChallengeID: cidInv2, Email: "invitee@example.com", Code: "777888", TenantInvitationToken: invToken, ClientIP: "198.51.100.21",
		})
		okResult(t, err)
		completedInv, invConsumed, err := hClosed.identitySvc.CompleteSignup(ctx, public.CompleteSignupInput{
			SignupTicket: invSignup2.SignupTicket, AcceptedAgreements: validAgreements[:1], Client: public.LoginClient{ClientIP: "198.51.100.21"},
		})
		if err != nil || !invConsumed || completedInv.Tenants[0].Tenant.ID != founderTenant.ID {
			t.Fatalf("invited CompleteSignup after cancel = (%+v, consumed=%v, err=%v)", completedInv, invConsumed, err)
		}
	})
}

func TestIdentityPasswordSingleTenantBootstrapWaitlistAntiEnumerationAndLiveMetaPG(t *testing.T) {
	t.Parallel()

	t.Run("single_tenant_bootstrap_concurrent_race_and_manual_invite", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) {
			s.TenancyMode = public.TenancyModeSingle
			s.Admission = public.AdmissionPolicy{AllowTenantInviteSignup: true}
			s.LocalPasswordEnabled = true
		}))
		ctx := t.Context()

		needs, err := h.identitySvc.NeedsInitialSetup(ctx)
		if err != nil || !needs {
			t.Fatalf("NeedsInitialSetup before bootstrap = (%v, %v)", needs, err)
		}

		// Real PG18 concurrent bootstrap race under LockInstanceBootstrap: strictly 1 OWNER winner and 1 INVITE_REQUIRED loser!
		type regOut struct {
			res public.LoginResult
			err error
		}
		outCh := make(chan regOut, 2)
		startCh := make(chan struct{})
		for _, email := range []string{"racer-1@example.com", "racer-2@example.com"} {
			go func() {
				<-startCh
				r, rErr := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
					Email: email, Password: "correct horse battery staple", DisplayName: "Founder",
					Client: public.LoginClient{ClientIP: "198.51.100.1", UserAgent: "TestBrowser/1.0"},
				})
				outCh <- regOut{res: r, err: rErr}
			}()
		}
		close(startCh)
		var winner public.LoginResult
		var authCount, invReqCount int
		for range 2 {
			o := <-outCh
			okResult(t, o.err)
			switch o.res.Outcome {
			case public.AuthOutcomeAuthenticated:
				authCount++
				winner = o.res
			case public.AuthOutcomeInviteRequired:
				invReqCount++
			default:
				t.Fatalf("unexpected concurrent bootstrap outcome: %s", o.res.Outcome)
			}
		}
		if authCount != 1 || invReqCount != 1 || winner.Membership == nil || winner.Membership.Member.Role != public.RoleOwner {
			t.Fatalf("concurrent single-tenant bootstrap: auth=%d invReq=%d winner=%+v", authCount, invReqCount, winner)
		}
		defaultTenantID := winner.Membership.Tenant.ID

		// Monotonic cache reports initialized & DefaultTenantID.
		needs, err = h.identitySvc.NeedsInitialSetup(ctx)
		gotDefault, found, dtErr := h.identitySvc.DefaultTenantID(ctx)
		if err != nil || needs || dtErr != nil || !found || gotDefault != defaultTenantID.UUID() {
			t.Fatalf("post-bootstrap state = (needs=%v, default=%s, found=%v, errs=%v/%v)", needs, gotDefault, found, err, dtErr)
		}

		// Owner creates MANUAL_LINK invite -> invitee registers with password and joins default tenant as MEMBER.
		ownerCtx := authctx.WithContext(ctx, authctx.AuthContext{
			Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
			ActorID: winner.User.ID.UUID(), TenantID: defaultTenantID.UUID(),
			SessionID: public.FormatSessionID(winner.Session.ID), Permissions: public.PermissionsForRole(public.RoleOwner),
		})
		issued, err := h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{
			TenantID: defaultTenantID, ActorID: winner.User.ID, Email: "invited@example.com", Role: public.RoleMember,
		})
		okResult(t, err)
		inviteToken := strings.TrimPrefix(issued.ManualInvitePath, h.settings.TenantInvitePathPrefixOrDefault())
		invitedReg, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "invited@example.com", Password: "invited user passphrase!", DisplayName: "Invited User",
			TenantInvitationToken: inviteToken, Client: public.LoginClient{ClientIP: "198.51.100.3"},
		})
		if err != nil || invitedReg.Outcome != public.AuthOutcomeAuthenticated || invitedReg.Membership.Tenant.ID != defaultTenantID || invitedReg.Membership.Member.Role != public.RoleMember {
			t.Fatalf("invited RegisterWithPassword = (%+v, %v)", invitedReg, err)
		}
	})

	t.Run("password_login_mfa_aal2_change_reset_and_live_client_meta", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t,
			withTOTPKey(t, strings.Repeat("k", 32)),
			withSettings(func(s *shared.CustomerSettings) { s.LocalPasswordEnabled = true }),
		)
		ctx := t.Context()
		const pass1 = "initial strong passphrase"
		const pass2 = "rotated stronger passphrase!"
		const pass3 = "operator reset passphrase 99"

		reg, err := h.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "ada@example.com", Password: pass1,
			Client: public.LoginClient{ClientIP: "198.51.100.12", UserAgent: "OldLoginBrowser/1.0"},
		})
		okResult(t, err)
		_, err = h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{Email: "unknown@example.com", Password: pass1, Client: public.LoginClient{ClientIP: "198.51.100.1"}})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeInvalidCredentials)
		_, err = h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{Email: "ada@example.com", Password: "wrong passphrase value", Client: public.LoginClient{ClientIP: "198.51.100.1"}})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeInvalidCredentials)

		loginB, err := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{Email: "ada@example.com", Password: pass1, Client: public.LoginClient{ClientIP: "198.51.100.2"}})
		okResult(t, err)
		sessA := public.SessionActor{UserID: reg.User.ID, SessionID: reg.Session.ID}
		sessB := public.SessionActor{UserID: reg.User.ID, SessionID: loginB.Session.ID}

		// ChangePassword records live ClientMeta (not stale login IP/UA) and revokes other sessions.
		liveCtx := authctx.WithClientMeta(authctx.WithContext(ctx, authctx.AuthContext{
			Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
			ActorID: reg.User.ID.UUID(), SessionID: public.FormatSessionID(reg.Session.ID),
		}), authctx.ClientMeta{ClientIP: "203.0.113.88", UserAgent: "LiveChangeBrowser/2.0"})
		okResult(t, h.identitySvc.ChangePassword(liveCtx, public.ChangePasswordInput{
			Actor: sessA, CurrentPassword: pass1, NewPassword: pass2, RevokeOtherSessions: true,
		}))
		if h.getSession(reg.User.ID, sessB.SessionID).RevokedAt == nil || !h.hasSecurityAlert(public.SecurityAlertPasswordChanged) {
			t.Fatal("ChangePassword did not revoke other session or emit alert")
		}
		var changeEvt *domain.AuthSecurityEvent
		for _, evt := range h.securityEvents() {
			if evt.Action == shared.AuditPasswordChange {
				e := evt
				changeEvt = &e
			}
		}
		if changeEvt == nil || changeEvt.IPMasked != "203.0.113.0/24" || changeEvt.UserAgentSummary != "LiveChangeBrowser/2.0" {
			t.Fatalf("ChangePassword audit recorded %+v, want live (203.0.113.0/24, LiveChangeBrowser/2.0)", changeEvt)
		}

		// Re-login on session C, enroll TOTP on C -> A's step_up cleared & AAL1 step-up rejected on ChangePassword/DeleteMyAccount.
		loginC, err := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{Email: "ada@example.com", Password: pass2, Client: public.LoginClient{ClientIP: "198.51.100.3"}})
		okResult(t, err)
		sessC := public.SessionActor{UserID: reg.User.ID, SessionID: loginC.Session.ID}
		enroll, err := h.factorSvc.BeginTOTPEnrollment(ctx, sessC)
		okResult(t, err)
		code, err := totp.GenerateCode(enroll.SecretBase32, h.currentNow())
		okResult(t, err)
		_, err = h.factorSvc.ConfirmTOTPEnrollment(ctx, sessC, code)
		okResult(t, err)
		if h.getSession(reg.User.ID, sessA.SessionID).StepUpVerifiedAt != nil {
			t.Fatal("expected ConfirmTOTPEnrollment to clear Session A step_up_verified_at")
		}

		// Force AAL1 step_up on sessA -> GetMe hides it, ChangePassword & DeleteMyAccount reject with CodeStepUpRequired.
		staleA := h.getSession(reg.User.ID, sessA.SessionID)
		staleA.AAL = shared.AAL1
		staleA.StepUpVerifiedAt = new(h.currentNow())
		h.updateSessionRow(staleA)
		_, stepExp, err := h.identitySvc.GetMe(ctx, sessA.UserID, sessA.SessionID)
		if err != nil || stepExp != nil {
			t.Fatalf("GetMe with AAL1 + TOTP returned non-nil stepUpExp=%v err=%v", stepExp, err)
		}
		err = h.identitySvc.ChangePassword(ctx, public.ChangePasswordInput{Actor: sessA, CurrentPassword: pass2, NewPassword: "downgrade attempt pass!!"})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)
		err = h.identitySvc.DeleteMyAccount(ctx, sessA)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)

		// ResetPasswordByEmail revokes ALL sessions, emits password_reset alert, and login reaches MFA gate.
		okResult(t, h.identitySvc.ResetPasswordByEmail(ctx, "ada@example.com", pass3))
		if h.activeSessionCount(reg.User.ID) != 0 || !h.hasSecurityAlert(public.SecurityAlertPasswordReset) {
			t.Fatal("ResetPasswordByEmail did not revoke all sessions or emit alert")
		}
		afterReset, err := h.identitySvc.LoginWithPassword(ctx, public.LoginWithPasswordInput{Email: "ada@example.com", Password: pass3, Client: public.LoginClient{ClientIP: "198.51.100.4"}})
		if err != nil || afterReset.Outcome != public.AuthOutcomeMFARequired {
			t.Fatalf("LoginWithPassword after reset = (%+v, %v), want MFA_REQUIRED", afterReset, err)
		}
	})

	t.Run("waitlist_no_pollution_and_anti_enumeration_across_modes", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		// 1. WAITLIST mode: existing user does not pollute waitlist; new user enqueues unverified entry without admission ticket; bogus invite matches unknown email.
		hWait := newIAMServiceHarness(t, withAdmissionHook(), withSettings(func(s *shared.CustomerSettings) {
			s.TenancyMode = public.TenancyModeSingle
			s.Admission = public.AdmissionPolicy{WaitlistEnabled: true, AllowTenantInviteSignup: true}
			s.LocalPasswordEnabled = true
		}))
		first, err := hWait.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "owner@example.com", Password: "owner bootstrap passphrase", DisplayName: "Owner", TenantDisplayName: "Acme Lab",
			Client: public.LoginClient{ClientIP: "198.51.100.30"},
		})
		if err != nil || first.Membership.Tenant.DisplayName != "Acme Lab" || first.Membership.Tenant.Slug != "default" {
			t.Fatalf("bootstrap = (%+v, %v)", first, err)
		}
		existingRes, err := hWait.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "owner@example.com", Password: "another strong passphrase", Client: public.LoginClient{ClientIP: "198.51.100.31"},
		})
		if err != nil || existingRes.Outcome != public.AuthOutcomeWaitlistRequired || len(hWait.admission.EnqueuedEmails()) != 0 {
			t.Fatalf("existing user WAITLIST = (%+v, enqueued=%v, err=%v)", existingRes, hWait.admission.EnqueuedEmails(), err)
		}
		hWait.admission.SetAdmissionTicket("opaque_ticket_should_never_issue", nil)
		prospect, err := hWait.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "prospect@example.com", Password: "prospect strong passphrase", DisplayName: "Prospect", Client: public.LoginClient{ClientIP: "198.51.100.32"},
		})
		if err != nil || prospect.Outcome != public.AuthOutcomeWaitlistRequired || prospect.AdmissionTicket != "" ||
			len(hWait.admission.EnqueuedEmails()) != 1 || hWait.admission.EnqueuedInputs()[0].EmailVerified || len(hWait.admission.IssuedAdmissionTickets()) != 0 {
			t.Fatalf("prospect WAITLIST = (%+v, err=%v)", prospect, err)
		}
		for _, email := range []string{"owner@example.com", "unknown@example.com"} {
			r, rErr := hWait.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
				Email: email, Password: "probe strong passphrase", TenantInvitationToken: "bogus-token-x", Client: public.LoginClient{ClientIP: "198.51.100.43"},
			})
			if rErr != nil || r.Outcome != public.AuthOutcomeWaitlistRequired || r.SessionToken != "" {
				t.Fatalf("WAITLIST bogus invite for %s = (%+v, %v)", email, r, rErr)
			}
		}

		// 2. INVITE_ONLY mode: bogus or wrong-email invite yields identical INVITE_REQUIRED; valid invite for existing email yields CodeEmailTaken.
		hInv := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) {
			s.TenancyMode = public.TenancyModeSingle
			s.Admission = public.AdmissionPolicy{AllowTenantInviteSignup: true}
			s.LocalPasswordEnabled = true
		}))
		owner, err := hInv.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "victim strong passphrase", Client: public.LoginClient{ClientIP: "198.51.100.40"},
		})
		okResult(t, err)
		for _, email := range []string{"victim@example.com", "unknown@example.com"} {
			r, rErr := hInv.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
				Email: email, Password: "probe strong passphrase", TenantInvitationToken: "bogus-token-x", Client: public.LoginClient{ClientIP: "198.51.100.41"},
			})
			if rErr != nil || r.Outcome != public.AuthOutcomeInviteRequired {
				t.Fatalf("INVITE_ONLY bogus invite for %s = (%+v, %v)", email, r, rErr)
			}
		}
		otherTok := hInv.seedMemberInvitation(owner.Membership.Tenant.ID, owner.User.ID, "other@example.com")
		wrongRes, err := hInv.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "probe strong passphrase", TenantInvitationToken: otherTok, Client: public.LoginClient{ClientIP: "198.51.100.41"},
		})
		if err != nil || wrongRes.Outcome != public.AuthOutcomeInviteRequired {
			t.Fatalf("mismatched-email invite = (%+v, %v)", wrongRes, err)
		}
		validTok := hInv.seedMemberInvitation(owner.Membership.Tenant.ID, owner.User.ID, "victim@example.com")
		_, dupErr := hInv.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "probe strong passphrase", TenantInvitationToken: validTok, Client: public.LoginClient{ClientIP: "198.51.100.41"},
		})
		_ = apperrtest.RequireError(t, dupErr, apperr.KindConflict, public.CodeEmailTaken)

		// 3. OPEN single-tenant mode: second user joins default tenant as MEMBER, bogus invite yields identical CodeTenantInvitationNotFound, dup email yields CodeEmailTaken.
		hOpen := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) {
			s.TenancyMode = public.TenancyModeSingle
			s.Admission = public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true}
			s.LocalPasswordEnabled = true
		}))
		openOwner, err := hOpen.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "victim strong passphrase", Client: public.LoginClient{ClientIP: "198.51.100.44"},
		})
		okResult(t, err)
		openSecond, err := hOpen.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "second@example.com", Password: "second member passphrase", Client: public.LoginClient{ClientIP: "198.51.100.44"},
		})
		if err != nil || openSecond.Membership.Tenant.ID != openOwner.Membership.Tenant.ID || openSecond.Membership.Member.Role != public.RoleMember {
			t.Fatalf("second OPEN register = (%+v, %v)", openSecond, err)
		}
		for _, email := range []string{"victim@example.com", "unknown@example.com"} {
			_, rErr := hOpen.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
				Email: email, Password: "probe strong passphrase", TenantInvitationToken: "bogus-token-x", Client: public.LoginClient{ClientIP: "198.51.100.45"},
			})
			_ = apperrtest.RequireError(t, rErr, apperr.KindNotFound, public.CodeTenantInvitationNotFound)
		}
		_, dupErr = hOpen.identitySvc.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
			Email: "victim@example.com", Password: "probe strong passphrase", Client: public.LoginClient{ClientIP: "198.51.100.45"},
		})
		_ = apperrtest.RequireError(t, dupErr, apperr.KindConflict, public.CodeEmailTaken)
	})
}
