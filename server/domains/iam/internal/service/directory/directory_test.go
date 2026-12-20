package directory_test

import (
	"context"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/directory"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
)

func TestSuspendUserRevokesPATsAndDeviceAuthorizationsAndBlocksTenantUnsuspend(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	owner := iamtest.NewTestUser()
	tenant := iamtest.NewTestTenant(owner.ID, func(tm *public.Tenant) {
		tm.SuspendedAt = new(now.Add(-time.Minute))
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(owner)
	st.Tenants.SeedTenant(tenant)
	st.Tenants.SeedMember(public.TenantMember{
		TenantID:   tenant.ID,
		UserID:     owner.ID,
		Role:       public.RoleOwner,
		UserStatus: public.UserActive,
		JoinedAt:   now.Add(-time.Hour),
	})

	globalTx := &dbtest.FakeGlobalTransactor{}
	svc := directory.New(directory.Deps{
		GlobalTx:      globalTx,
		Users:         st.Users,
		Tenants:       st.Tenants,
		TenantMembers: st.Tenants,
		TenantAPIKeys: st.TenantAPIKeys,
		PATs:          st.PATs,
		DeviceAuth:    st.DeviceAuth,
		SessionRepo:   st.Sessions,
	})

	if err := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		sessID := uuid.NewV4()
		if _, err := st.Sessions.CreateSession(txCtx, tx, public.Session{
			ID:        sessID,
			UserID:    owner.ID,
			CreatedAt: now.Add(-time.Minute),
			ExpiresAt: now.Add(time.Hour),
		}, []byte("session-digest-12345678901234567")); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		patID := uuid.NewV7()
		if _, err := st.PATs.CreatePAT(txCtx, tx, public.PersonalAccessToken{
			ID:          patID,
			UserID:      owner.ID,
			Name:        "cli",
			TokenPrefix: "mc_pat_live_abc",
			Scopes:      []string{string(authctx.SelfRead)},
			Environment: public.EnvLive,
			ExpiresAt:   now.Add(24 * time.Hour),
			CreatedAt:   now.Add(-time.Minute),
		}, []byte("pat-digest-012345678901234567890")); err != nil {
			t.Fatalf("CreatePAT: %v", err)
		}

		devDigest := []byte("device-digest-012345678901234567")
		devID := uuid.NewV7()
		if err := st.DeviceAuth.CreateDeviceAuthorization(txCtx, tx, domain.DeviceAuthorizationRecord{
			ID:               devID,
			DeviceCodeSHA256: devDigest,
			UserCode:         "BCDFGHJK",
			ClientName:       "memoh-cli",
			Status:           domain.DeviceStatusPending,
			Scopes:           []string{string(authctx.SelfRead)},
			Interval:         5,
			ExpiresAt:        now.Add(10 * time.Minute),
		}); err != nil {
			t.Fatalf("CreateDeviceAuthorization: %v", err)
		}
		if err := st.DeviceAuth.ApproveDeviceAuthorization(txCtx, tx, devID, owner.ID, nil, now.Add(-time.Second)); err != nil {
			t.Fatalf("ApproveDeviceAuthorization: %v", err)
		}

		// 1. RevokeUserSessionsTx cancels APPROVED device grants and bumps CredentialsRevokedAt.
		revokedSessions, err := svc.RevokeUserSessionsTx(txCtx, tx, owner.ID, now)
		if err != nil || revokedSessions != 1 {
			t.Fatalf("RevokeUserSessionsTx = (%d, %v), want (1, nil)", revokedSessions, err)
		}
		devRec, err := st.DeviceAuth.LockDeviceAuthorization(txCtx, tx, devDigest)
		if err != nil || devRec.Status != domain.DeviceStatusDenied {
			t.Fatalf("expected approved device grant DENIED after RevokeUserSessionsTx, got (%+v, %v)", devRec, err)
		}

		// Re-approve a second device grant before testing SuspendUserTx.
		devDigest2 := []byte("device-digest-second-01234567890")
		devID2 := uuid.NewV7()
		if err = st.DeviceAuth.CreateDeviceAuthorization(txCtx, tx, domain.DeviceAuthorizationRecord{
			ID:               devID2,
			DeviceCodeSHA256: devDigest2,
			UserCode:         "LMNPQRST",
			ClientName:       "memoh-cli",
			Status:           domain.DeviceStatusPending,
			Scopes:           []string{string(authctx.SelfRead)},
			Interval:         5,
			ExpiresAt:        now.Add(10 * time.Minute),
		}); err != nil {
			t.Fatalf("second CreateDeviceAuthorization: %v", err)
		}
		if err = st.DeviceAuth.ApproveDeviceAuthorization(txCtx, tx, devID2, owner.ID, nil, now.Add(time.Second)); err != nil {
			t.Fatalf("second ApproveDeviceAuthorization: %v", err)
		}

		// 2. SuspendUserTx revokes PATs and cancels APPROVED device grants; PATs stay revoked after UnsuspendUserTx.
		suspended, _, err := svc.SuspendUserTx(txCtx, tx, owner.ID, now.Add(2*time.Second))
		if err != nil || suspended.Status != public.UserSuspended {
			t.Fatalf("SuspendUserTx = (%+v, %v)", suspended, err)
		}
		pats, err := st.PATs.ListPATs(txCtx, tx, ports.ListPATsFilter{UserID: owner.ID, Now: now.Add(2 * time.Second)})
		if err != nil || len(pats) != 1 || pats[0].RevokedAt == nil {
			t.Fatalf("expected PAT revoked by SuspendUserTx, got (%+v, %v)", pats, err)
		}
		devRec2, err := st.DeviceAuth.LockDeviceAuthorization(txCtx, tx, devDigest2)
		if err != nil || devRec2.Status != domain.DeviceStatusDenied {
			t.Fatalf("expected second approved device grant DENIED by SuspendUserTx, got (%+v, %v)", devRec2, err)
		}

		// 3. UnsuspendTenantTx re-reads locked owner status and rejects unsuspending a tenant with no active owner,
		// even if the cached member row still carries stale UserStatus=ACTIVE.
		_, err = svc.UnsuspendTenantTx(txCtx, tx, tenant.ID, now.Add(3*time.Second))
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTenantNoActiveOwner)

		// 4. Unsuspending the owner allows UnsuspendTenantTx, while previously revoked PAT stays revoked.
		if _, err = svc.UnsuspendUserTx(txCtx, tx, owner.ID, now.Add(4*time.Second)); err != nil {
			t.Fatalf("UnsuspendUserTx: %v", err)
		}
		patsAfter, err := st.PATs.ListPATs(txCtx, tx, ports.ListPATsFilter{UserID: owner.ID, Now: now.Add(4 * time.Second)})
		if err != nil || len(patsAfter) != 1 || patsAfter[0].RevokedAt == nil {
			t.Fatalf("expected revoked PAT to remain revoked after UnsuspendUserTx, got (%+v, %v)", patsAfter, err)
		}
		unsuspendedTenant, err := svc.UnsuspendTenantTx(txCtx, tx, tenant.ID, now.Add(5*time.Second))
		if err != nil || unsuspendedTenant.IsSuspended() {
			t.Fatalf("UnsuspendTenantTx after owner unsuspended = (%+v, %v)", unsuspendedTenant, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinGlobalTx: %v", err)
	}
}

func TestResetUserMFAByEmailRemovesFactorsRevokesSessionsAndAlerts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "lost-device@example.com", "lost-device@example.com"
	})
	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Passkeys.Seed(
		ports.Passkey{ID: uuid.NewV7(), UserID: user.ID},
		ports.Passkey{ID: uuid.NewV7(), UserID: user.ID},
	)
	st.MFA.SeedTOTP(ports.TOTPFactor{UserID: user.ID, VerifiedAt: new(now.Add(-time.Hour))})

	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	svc := directory.New(directory.Deps{
		GlobalTx:    globalTx,
		Users:       st.Users,
		DeviceAuth:  st.DeviceAuth,
		SessionRepo: st.Sessions,
		Passkeys:    st.Passkeys,
		MFA:         st.MFA,
		Security:    security,
	})

	if err := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		consumedID := uuid.NewV7()
		if err := st.MFA.InsertRecoveryCode(txCtx, tx, user.ID, ports.RecoveryCode{ID: consumedID, HMAC: []byte{0xff}}, now.Add(-time.Hour)); err != nil {
			return err
		}
		if err := st.MFA.UseRecoveryCode(txCtx, tx, consumedID, now.Add(-30*time.Minute)); err != nil {
			return err
		}
		for i := range 3 {
			if err := st.MFA.InsertRecoveryCode(txCtx, tx, user.ID, ports.RecoveryCode{ID: uuid.NewV7(), HMAC: []byte{byte(i)}}, now); err != nil {
				return err
			}
		}
		_, err := st.Sessions.CreateSession(txCtx, tx, public.Session{
			ID: uuid.NewV4(), UserID: user.ID, CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		}, []byte("session-digest-mfa-reset-0123456"))
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	out, err := svc.ResetUserMFAByEmail(t.Context(), "  Lost-Device@Example.com ", now)
	if err != nil {
		t.Fatalf("ResetUserMFAByEmail failed: %v", err)
	}
	want := public.MFAResetResult{TOTPRemoved: true, PasskeysRemoved: 2, RecoveryCodesRevoked: 3, SessionsRevoked: 1}
	if out != want {
		t.Fatalf("ResetUserMFAByEmail = %+v, want %+v", out, want)
	}
	if txErr := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		status, statusErr := st.MFA.GetMFAStatus(txCtx, tx, user.ID)
		if statusErr != nil {
			return statusErr
		}
		if status.TOTPEnabled || status.PasskeyCount != 0 || status.RecoveryCodesRemaining != 0 {
			t.Fatalf("expected every strong factor and recovery code removed, got %+v", status)
		}
		return nil
	}); txErr != nil {
		t.Fatalf("GetMFAStatus: %v", txErr)
	}
	if total := st.MFA.TotalRecoveryCodeCount(user.ID); total != 0 {
		t.Fatalf("expected both consumed and unused recovery code rows removed, got %d remaining", total)
	}
	locked, _ := st.Users.Get(user.ID)
	if locked.CredentialsRevokedAt == nil || !locked.CredentialsRevokedAt.Equal(now) {
		t.Fatalf("expected CredentialsRevokedAt bumped to reset time, got %v", locked.CredentialsRevokedAt)
	}

	audited := slices.ContainsFunc(st.SecurityEvents.Events(), func(evt ports.AuthSecurityEvent) bool {
		return evt.Action == shared.AuditMFAReset && evt.ActorType == shared.SecurityActorSystem && evt.TargetID == user.ID.String()
	})
	if !audited {
		t.Fatalf("expected %s audit event, got %+v", shared.AuditMFAReset, st.SecurityEvents.Events())
	}
	alerted := slices.ContainsFunc(pub.Events, func(env events.Envelope) bool {
		alert, ok := env.Data.(public.SecurityAlertV1)
		return ok && alert.AlertKind == public.SecurityAlertMFAReset && alert.UserID == user.ID.UUID()
	})
	if !alerted {
		t.Fatal("expected mfa_reset security alert to be published")
	}

	_, err = svc.ResetUserMFAByEmail(t.Context(), "nobody@example.com", now)
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeUserNotFound)
}

func TestListTenantsBySlugsGlobalExactBatchMatch(t *testing.T) {
	t.Parallel()

	owner := iamtest.NewTestUser()
	exact := iamtest.NewTestTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "acme" })
	deleted := iamtest.NewTestTenant(owner.ID, func(tm *public.Tenant) {
		tm.Slug = "gone"
		tm.Status = public.TenantDeleted
	})
	st := iamtest.NewMemStore()
	st.Tenants.SeedTenant(exact)
	st.Tenants.SeedTenant(deleted)
	for i := range 15 {
		sub := iamtest.NewTestTenant(owner.ID, func(tm *public.Tenant) {
			tm.Slug = "acme-extra-" + string(rune('a'+i))
		})
		st.Tenants.SeedTenant(sub)
	}

	var dir public.DirectoryReader = directory.New(directory.Deps{
		SystemReader: &dbtest.FakeSystemReadRunner{},
		Tenants:      st.Tenants,
	})

	hits, err := dir.ListTenantsBySlugsGlobal(t.Context(), []string{"  ACME ", "acme", "gone", "missing"})
	if err != nil {
		t.Fatalf("ListTenantsBySlugsGlobal: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != exact.ID {
		t.Fatalf("ListTenantsBySlugsGlobal = %+v, want only exact non-deleted tenant %s", hits, exact.ID)
	}
	empty, err := dir.ListTenantsBySlugsGlobal(t.Context(), []string{"", "   "})
	if err != nil || len(empty) != 0 {
		t.Fatalf("ListTenantsBySlugsGlobal(blank) = (%+v, %v), want (nil, nil)", empty, err)
	}
}
