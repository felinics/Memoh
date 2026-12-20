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
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

type concurrentOwnerTenantMembers struct {
	*iamtest.TenantRepo
	extraOwner public.TenantMember
	listCalls  int
}

type concurrentEmailChangeUserRepo struct {
	*iamtest.UserRepo
	mutatedEmail string
}

func TestForceTransferTenantOwnershipSwapsRolesAlertsBothAndHandlesZeroOwnerSuspendedTenant(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	oldOwner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "old-owner@example.com", "old-owner@example.com"
	})
	newOwner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "new-owner@example.com", "new-owner@example.com"
	})
	suspendedMember := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "suspended@example.com", "suspended@example.com"
		u.Status = public.UserSuspended
	})
	tenant := iamtest.NewTestTenant(oldOwner.ID, func(tm *public.Tenant) {
		tm.Slug = "acme-core"
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(oldOwner, newOwner, suspendedMember)
	st.Tenants.SeedTenant(tenant)
	st.Tenants.SeedMember(public.TenantMember{TenantID: tenant.ID, UserID: oldOwner.ID, Role: public.RoleOwner, UserStatus: public.UserActive, JoinedAt: now.Add(-2 * time.Hour)})
	st.Tenants.SeedMember(public.TenantMember{TenantID: tenant.ID, UserID: newOwner.ID, Role: public.RoleAdmin, UserStatus: public.UserActive, JoinedAt: now.Add(-time.Hour)})
	st.Tenants.SeedMember(public.TenantMember{TenantID: tenant.ID, UserID: suspendedMember.ID, Role: public.RoleMember, UserStatus: public.UserSuspended, JoinedAt: now.Add(-30 * time.Minute)})

	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	svc := directory.New(directory.Deps{
		GlobalTx:      globalTx,
		Users:         st.Users,
		Tenants:       st.Tenants,
		TenantMembers: st.Tenants,
		InstanceState: st.InstanceState,
		Events:        pub,
		TenancyMode:   public.TenancyModeMulti,
		Security:      security,
	})

	// 1. Reject missing tenant in multi_tenant mode and reject inactive target member.
	_, err := svc.ForceTransferTenantOwnershipByRef(t.Context(), "", newOwner.Email, now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = svc.ForceTransferTenantOwnershipByRef(t.Context(), tenant.ID.String(), suspendedMember.Email, now)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)

	// 2. Reject transferring to the user who is already sole OWNER.
	_, err = svc.ForceTransferTenantOwnershipByRef(t.Context(), tenant.Slug, oldOwner.Email, now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 3. Valid transfer by slug demotes oldOwner to ADMIN, promotes newOwner to OWNER, emits domain event + alerts to both.
	out, err := svc.ForceTransferTenantOwnershipByRef(t.Context(), "ACME-CORE", " New-Owner@Example.com ", now)
	if err != nil {
		t.Fatalf("ForceTransferTenantOwnershipByRef failed: %v", err)
	}
	if out.Tenant.ID != tenant.ID || out.PreviousOwnerUserID != oldOwner.ID || out.NewOwner.UserID != newOwner.ID || out.NewOwner.Role != public.RoleOwner {
		t.Fatalf("unexpected transfer result: %+v", out)
	}
	oldMem, err := st.Tenants.GetTenantMember(t.Context(), nil, tenant.ID, oldOwner.ID)
	if err != nil || oldMem.Role != public.RoleAdmin {
		t.Fatalf("expected old owner demoted to ADMIN, got (%+v, %v)", oldMem, err)
	}

	var transferredEvts, oldAlerts, newAlerts int
	for _, env := range pub.Events {
		switch data := env.Data.(type) {
		case public.TenantOwnershipTransferredV1:
			if data.TenantID == tenant.ID.UUID() && data.FromOwnerUserID == oldOwner.ID.UUID() && data.ToOwnerUserID == newOwner.ID.UUID() {
				transferredEvts++
			}
		case public.SecurityAlertV1:
			if data.AlertKind == public.SecurityAlertTenantOwnershipTransferred {
				if data.UserID == oldOwner.ID.UUID() {
					oldAlerts++
				}
				if data.UserID == newOwner.ID.UUID() {
					newAlerts++
				}
			}
		}
	}
	if transferredEvts != 1 || oldAlerts != 1 || newAlerts != 1 {
		t.Fatalf("expected 1 transfer event + 1 alert each (old/new), got transfer=%d old=%d new=%d", transferredEvts, oldAlerts, newAlerts)
	}
	audited := slices.ContainsFunc(st.SecurityEvents.Events(), func(evt ports.AuthSecurityEvent) bool {
		return evt.Action == shared.AuditTenantTransferOwnershipForced && evt.TargetID == tenant.ID.String()
	})
	if !audited {
		t.Fatalf("expected %s audit event, got %+v", shared.AuditTenantTransferOwnershipForced, st.SecurityEvents.Events())
	}

	// 4. Zero-owner suspended tenant (after sole-owner account erasure) can be recovered by promoting an active ADMIN.
	orphanTenant := iamtest.NewTestTenant(oldOwner.ID, func(tm *public.Tenant) {
		tm.Slug = "orphan-suspended"
		tm.SuspendedAt = new(now.Add(-time.Hour))
	})
	st.Tenants.SeedTenant(orphanTenant)
	st.Tenants.SeedMember(public.TenantMember{
		TenantID: orphanTenant.ID, UserID: newOwner.ID, Role: public.RoleAdmin, UserStatus: public.UserActive, JoinedAt: now.Add(-time.Hour),
	})
	orphanOut, err := svc.ForceTransferTenantOwnershipByRef(t.Context(), orphanTenant.ID.String(), newOwner.Email, now)
	if err != nil {
		t.Fatalf("recover zero-owner suspended tenant failed: %v", err)
	}
	if !orphanOut.PreviousOwnerUserID.IsZero() || orphanOut.NewOwner.Role != public.RoleOwner {
		t.Fatalf("unexpected zero-owner transfer result: %+v", orphanOut)
	}
}

func TestAdminChangeUserEmailUpdatesMailboxRevokesSessionsAndNotifiesBothMailboxes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "old-corp@legacy.example", "old-corp@legacy.example"
		u.Locale = "zh-CN"
	})
	takenUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "taken@example.com", "taken@example.com"
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user, takenUser)

	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	enq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())
	fakeMail := &iamtest.FakeOutboundMailer{}
	mailer := shared.NewOutboundMailer(fakeMail, enq, nil)
	clock := shared.NewClock(func() time.Time { return now })
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	svc := directory.New(directory.Deps{
		GlobalTx:     globalTx,
		Users:        st.Users,
		DeviceAuth:   st.DeviceAuth,
		SessionRepo:  st.Sessions,
		EmailChanges: st.EmailChanges,
		OTP:          st.OTP,
		Events:       pub,
		Mailer:       mailer,
		Security:     security,
	})

	oldOTPID := uuid.NewV7()
	newOTPID := uuid.NewV7()
	devDigest := []byte("dev-digest-email-change-01234567")
	if err := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if err := st.EmailChanges.InsertEmailChange(txCtx, tx, domain.EmailChangeRecord{
			RequestID: uuid.NewV7(),
			ExpiresAt: now.Add(20 * time.Minute),
			UserID:    user.ID,
			OldEmail:  user.EmailNormalized,
			NewEmail:  "pending@example.com",
			Status:    "PENDING",
			CreatedAt: now.Add(-time.Minute),
		}); err != nil {
			return err
		}
		if err := st.OTP.CreateOTPChallenge(txCtx, tx, domain.OTPChallengeRecord{
			ID: oldOTPID, EmailNormalized: user.EmailNormalized, Purpose: "LOGIN", ExpiresAt: now.Add(10 * time.Minute), CreatedAt: now.Add(-time.Minute),
		}); err != nil {
			return err
		}
		if err := st.OTP.CreateOTPChallenge(txCtx, tx, domain.OTPChallengeRecord{
			ID: newOTPID, EmailNormalized: "new-corp@modern.example", Purpose: "LOGIN", ExpiresAt: now.Add(10 * time.Minute), CreatedAt: now.Add(-time.Minute),
		}); err != nil {
			return err
		}
		if _, err := st.Sessions.CreateSession(txCtx, tx, public.Session{
			ID: uuid.NewV4(), UserID: user.ID, CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		}, []byte("sess-digest-admin-email-change01")); err != nil {
			return err
		}
		devID := uuid.NewV7()
		if err := st.DeviceAuth.CreateDeviceAuthorization(txCtx, tx, domain.DeviceAuthorizationRecord{
			ID: devID, DeviceCodeSHA256: devDigest, UserCode: "BCDFGHJK", ClientName: "cli",
			Status: domain.DeviceStatusPending, Scopes: []string{string(authctx.SelfRead)}, Interval: 5, ExpiresAt: now.Add(10 * time.Minute),
		}); err != nil {
			return err
		}
		return st.DeviceAuth.ApproveDeviceAuthorization(txCtx, tx, devID, user.ID, nil, now.Add(-time.Second))
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		// 1. Reject unchanged email and already-taken email.
		_, sameErr := svc.AdminChangeUserEmailTx(txCtx, tx, user.ID, "OLD-CORP@LEGACY.EXAMPLE", now)
		_ = apperrtest.RequireError(t, sameErr, apperr.KindInvalidInput, public.CodeInvalidInput)

		_, takenErr := svc.AdminChangeUserEmailTx(txCtx, tx, user.ID, takenUser.Email, now)
		_ = apperrtest.RequireError(t, takenErr, apperr.KindConflict, public.CodeEmailUnavailable)

		// 2. Valid admin email replacement updates address, aborts pending changes, expires OTPs, revokes sessions, alerts both mailboxes.
		res, err := svc.AdminChangeUserEmailTx(txCtx, tx, user.ID, "  New-Corp@Modern.Example ", now)
		if err != nil {
			t.Fatalf("AdminChangeUserEmailTx failed: %v", err)
		}
		if res.PreviousEmailNormalized != "old-corp@legacy.example" ||
			res.User.EmailNormalized != "new-corp@modern.example" ||
			res.PendingEmailChangesAborted != 1 ||
			res.SessionsRevoked != 1 {
			t.Fatalf("unexpected AdminChangeUserEmailTx result: %+v", res)
		}

		// Both OTP challenges must be expired.
		oldOTP, err := st.OTP.GetOTPChallengeForUpdate(txCtx, tx, oldOTPID)
		if err != nil || !oldOTP.ExpiresAt.Equal(now) {
			t.Fatalf("expected old OTP expired at %v, got (%+v, %v)", now, oldOTP, err)
		}
		newOTP, err := st.OTP.GetOTPChallengeForUpdate(txCtx, tx, newOTPID)
		if err != nil || !newOTP.ExpiresAt.Equal(now) {
			t.Fatalf("expected new OTP expired at %v, got (%+v, %v)", now, newOTP, err)
		}
		// Approved device grant must be denied.
		devRec, err := st.DeviceAuth.LockDeviceAuthorization(txCtx, tx, devDigest)
		if err != nil || devRec.Status != domain.DeviceStatusDenied {
			t.Fatalf("expected approved device grant DENIED, got (%+v, %v)", devRec, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinGlobalTx: %v", err)
	}

	// Direct alert sent to superseded old mailbox via OutboundMailer.
	sentAlerts := fakeMail.SecurityAlerts()
	if len(sentAlerts) != 1 ||
		sentAlerts[0].ToEmail != "old-corp@legacy.example" ||
		sentAlerts[0].AlertKind != public.SecurityAlertEmailAdminChanged {
		t.Fatalf("expected 1 direct security alert to old mailbox, got %+v", sentAlerts)
	}
	// SecurityAlertV1 emitted for new mailbox + in-app inbox.
	alertedNew := slices.ContainsFunc(pub.Events, func(env events.Envelope) bool {
		alert, ok := env.Data.(public.SecurityAlertV1)
		return ok && alert.AlertKind == public.SecurityAlertEmailAdminChanged && alert.UserID == user.ID.UUID() && alert.NewEmailMasked != ""
	})
	if !alertedNew {
		t.Fatalf("expected email_admin_changed SecurityAlertV1 event, got %+v", pub.Events)
	}
	audited := slices.ContainsFunc(st.SecurityEvents.Events(), func(evt ports.AuthSecurityEvent) bool {
		return evt.Action == shared.AuditUserEmailAdminChanged && evt.TargetID == user.ID.String()
	})
	if !audited {
		t.Fatalf("expected %s audit event, got %+v", shared.AuditUserEmailAdminChanged, st.SecurityEvents.Events())
	}
}

func (r *concurrentOwnerTenantMembers) ListTenantMembers(ctx context.Context, reader db.Reader, tenantID public.TenantID) ([]public.TenantMember, error) {
	r.listCalls++
	members, err := r.TenantRepo.ListTenantMembers(ctx, reader, tenantID)
	if err != nil {
		return nil, err
	}
	if r.listCalls == 2 {
		members = append(slices.Clone(members), r.extraOwner)
	}
	return members, nil
}

func (r *concurrentEmailChangeUserRepo) LockCustomer(ctx context.Context, tx db.WriteTx, id public.UserID) (public.User, error) {
	u, err := r.UserRepo.LockCustomer(ctx, tx, id)
	if err != nil {
		return public.User{}, err
	}
	u.Email = r.mutatedEmail
	u.EmailNormalized = r.mutatedEmail
	return u, nil
}

func TestForceTransferTenantOwnershipSingleTenantAndEdgeErrors(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "st-owner@example.com", "st-owner@example.com"
	})
	member := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "st-member@example.com", "st-member@example.com"
	})
	outsider := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "outsider@example.com", "outsider@example.com"
	})
	defaultTenant := iamtest.NewTestTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "default-tenant" })
	deletedTenant := iamtest.NewTestTenant(owner.ID, func(tm *public.Tenant) {
		tm.Slug = "deleted-tenant"
		tm.Status = public.TenantDeleted
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(owner, member, outsider)
	st.Tenants.SeedTenant(defaultTenant)
	st.Tenants.SeedTenant(deletedTenant)
	st.Tenants.SeedMember(public.TenantMember{TenantID: defaultTenant.ID, UserID: owner.ID, Role: public.RoleOwner, UserStatus: public.UserActive, JoinedAt: now.Add(-time.Hour)})
	st.Tenants.SeedMember(public.TenantMember{TenantID: defaultTenant.ID, UserID: member.ID, Role: public.RoleMember, UserStatus: public.UserActive, JoinedAt: now.Add(-30 * time.Minute)})
	st.Tenants.SeedMember(public.TenantMember{TenantID: deletedTenant.ID, UserID: member.ID, Role: public.RoleMember, UserStatus: public.UserActive, JoinedAt: now.Add(-30 * time.Minute)})

	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	svc := directory.New(directory.Deps{
		GlobalTx:      globalTx,
		Users:         st.Users,
		Tenants:       st.Tenants,
		TenantMembers: st.Tenants,
		InstanceState: st.InstanceState,
		Events:        pub,
		TenancyMode:   public.TenancyModeSingle,
		Security:      security,
	})

	// 1. Empty instance state in single_tenant mode returns CodeTenantNotFound.
	_, err := svc.ForceTransferTenantOwnershipByRef(t.Context(), "", member.Email, now)
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeTenantNotFound)

	// 2. Seeded instance state resolves default tenant when tenantRef is omitted.
	st.InstanceState.Seed(ports.InstanceState{DefaultTenantID: defaultTenant.ID, InitializedAt: now.Add(-2 * time.Hour)})
	out, err := svc.ForceTransferTenantOwnershipByRef(t.Context(), "", member.Email, now)
	if err != nil {
		t.Fatalf("single_tenant default tenant transfer failed: %v", err)
	}
	if out.Tenant.ID != defaultTenant.ID || out.PreviousOwnerUserID != owner.ID || out.NewOwner.UserID != member.ID {
		t.Fatalf("unexpected single_tenant transfer result: %+v", out)
	}

	// 3. Reject deleted tenant and non-member target user.
	_, err = svc.ForceTransferTenantOwnershipByRef(t.Context(), deletedTenant.ID.String(), member.Email, now)
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeTenantNotFound)

	_, err = svc.ForceTransferTenantOwnershipByRef(t.Context(), defaultTenant.ID.String(), outsider.Email, now)
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeMemberNotFound)

	// 4. Reject concurrent owner-change conflict when an unlocked OWNER appears between lock and re-read.
	racedOwner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "raced-owner@example.com", "raced-owner@example.com"
	})
	st.Users.Seed(racedOwner)
	racedSvc := directory.New(directory.Deps{
		GlobalTx:      globalTx,
		Users:         st.Users,
		Tenants:       st.Tenants,
		TenantMembers: &concurrentOwnerTenantMembers{TenantRepo: st.Tenants, extraOwner: public.TenantMember{TenantID: defaultTenant.ID, UserID: racedOwner.ID, Role: public.RoleOwner, UserStatus: public.UserActive}},
		Events:        pub,
		TenancyMode:   public.TenancyModeSingle,
		Security:      security,
	})
	_, err = racedSvc.ForceTransferTenantOwnershipByRef(t.Context(), defaultTenant.ID.String(), owner.Email, now)
	_ = apperrtest.RequireError(t, err, apperr.KindConflict, public.CodeTenantInvalidState)
}

func TestAdminChangeUserEmailValidationInactiveAndConcurrentConflict(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	activeUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "active@example.com", "active@example.com"
	})
	suspendedUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "suspended@example.com", "suspended@example.com"
		u.Status = public.UserSuspended
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(activeUser, suspendedUser)

	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	newSvc := func(users ports.UserCoreRepository) *directory.Service {
		return directory.New(directory.Deps{
			GlobalTx:     globalTx,
			Users:        users,
			DeviceAuth:   st.DeviceAuth,
			SessionRepo:  st.Sessions,
			EmailChanges: st.EmailChanges,
			OTP:          st.OTP,
			Events:       pub,
			Security:     security,
		})
	}
	svc := newSvc(st.Users)

	if err := globalTx.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		// 1. Malformed email attributes violation to "new_email".
		_, badFmtErr := svc.AdminChangeUserEmailTx(txCtx, tx, activeUser.ID, "not-an-email", now)
		_ = apperrtest.RequireError(t, badFmtErr, apperr.KindInvalidInput, public.CodeInvalidInput)
		_ = apperrtest.RequireViolation(t, badFmtErr, "new_email", apperr.ViolationInvalidFormat)

		// 2. Reserved @tombstone.invalid address is rejected with "new_email" violation.
		_, tombErr := svc.AdminChangeUserEmailTx(txCtx, tx, activeUser.ID, "deleted+"+uuid.NewV7().String()+domain.TombstoneEmailDomain, now)
		_ = apperrtest.RequireError(t, tombErr, apperr.KindInvalidInput, public.CodeInvalidInput)
		_ = apperrtest.RequireViolation(t, tombErr, "new_email", apperr.ViolationInvalidFormat)

		// 3. Inactive (suspended) user is rejected.
		_, inactiveErr := svc.AdminChangeUserEmailTx(txCtx, tx, suspendedUser.ID, "fresh@example.com", now)
		_ = apperrtest.RequireError(t, inactiveErr, apperr.KindPermissionDenied, public.CodeUserInactive)

		// 4. Concurrent email change between pre-read and LockCustomer returns retryable conflict.
		racedSvc := newSvc(&concurrentEmailChangeUserRepo{UserRepo: st.Users, mutatedEmail: "changed-concurrently@example.com"})
		_, raceErr := racedSvc.AdminChangeUserEmailTx(txCtx, tx, activeUser.ID, "target@example.com", now)
		_ = apperrtest.RequireError(t, raceErr, apperr.KindConflict, public.CodeUserInvalidState)
		return nil
	}); err != nil {
		t.Fatalf("WithinGlobalTx: %v", err)
	}
}
