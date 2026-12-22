package integration_test

import (
	"context"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

func TestDirectorySuspendUserBlocksTenantUnsuspendAndKeepsPATRevokedPG(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h := newIAMServiceHarness(t, withNow(now))
	owner := h.seedUser()
	tenantRec := h.seedTenant(owner.ID, func(tm *public.Tenant) {
		tm.SuspendedAt = new(now.Add(-time.Minute))
	})
	h.seedMember(tenantRec.ID, owner.ID, public.RoleOwner, now.Add(-time.Hour))
	h.seedSession(owner.ID, func(s *public.Session) { s.CreatedAt = now.Add(-time.Minute) })
	h.seedPAT(owner.ID, []string{string(authctx.SelfRead)}, nil)

	devDigest := []byte("device-digest-012345678901234567")
	devID := uuid.NewV7()
	okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if err := h.store.CreateDeviceAuthorization(txCtx, tx, domain.DeviceAuthorizationRecord{
			ID: devID, DeviceCodeSHA256: devDigest, UserCode: "BCDFGHJK", ClientName: "memoh-cli",
			Status: domain.DeviceStatusPending, Scopes: []string{string(authctx.SelfRead)}, Interval: 5, ExpiresAt: now.Add(10 * time.Minute),
		}); err != nil {
			return err
		}
		return h.store.ApproveDeviceAuthorization(txCtx, tx, devID, owner.ID, nil, now.Add(-time.Second))
	}))

	// SuspendUserTx under role_admin_rw revokes PATs + device grants; UnsuspendTenantTx rejects with no active owner;
	// UnsuspendUserTx allows UnsuspendTenantTx while PAT stays revoked.
	okResult(t, h.adminRW.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		suspended, _, err := h.dirSvc.SuspendUserTx(txCtx, tx, owner.ID, now.Add(2*time.Second))
		if err != nil || suspended.Status != public.UserSuspended {
			t.Fatalf("SuspendUserTx = (%+v, %v)", suspended, err)
		}
		_, err = h.dirSvc.UnsuspendTenantTx(txCtx, tx, tenantRec.ID, now.Add(3*time.Second))
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTenantNoActiveOwner)

		_, err = h.dirSvc.UnsuspendUserTx(txCtx, tx, owner.ID, now.Add(4*time.Second))
		okResult(t, err)

		unsuspendedTenant, err := h.dirSvc.UnsuspendTenantTx(txCtx, tx, tenantRec.ID, now.Add(5*time.Second))
		if err != nil || unsuspendedTenant.IsSuspended() {
			t.Fatalf("UnsuspendTenantTx after owner unsuspended = (%+v, %v)", unsuspendedTenant, err)
		}
		return nil
	}))

	// Verify PAT remains revoked and device grant was DENIED.
	var revokedPATs int
	okResult(t, h.observer.QueryRow(t.Context(), `SELECT count(*) FROM public.iam_personal_access_tokens WHERE user_id = $1 AND revoked_at IS NOT NULL`, owner.ID.UUID()).Scan(&revokedPATs))
	if revokedPATs != 1 {
		t.Fatalf("expected PAT to remain revoked after UnsuspendUserTx, got revoked=%d", revokedPATs)
	}
	var devStatus string
	okResult(t, h.observer.QueryRow(t.Context(), `SELECT status FROM public.iam_device_authorizations WHERE id = $1`, devID).Scan(&devStatus))
	if devStatus != string(domain.DeviceStatusDenied) {
		t.Fatalf("device status = %q, want DENIED", devStatus)
	}
}

func TestDirectoryResetUserMFAByEmailAlertsAndNotFoundPG(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	h := newIAMServiceHarness(t, withNow(now))
	user := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "lost-device@example.com", "lost-device@example.com"
	})
	h.seedPasskey(domain.Passkey{UserID: user.ID, CredentialID: []byte("pk-mfa-1")})
	h.seedPasskey(domain.Passkey{UserID: user.ID, CredentialID: []byte("pk-mfa-2")})
	h.seedTOTP(user.ID, []byte("totp-ct"), new(now.Add(-time.Hour)))
	h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-time.Minute) })

	okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		consumedID := uuid.NewV7()
		if err := h.store.InsertRecoveryCode(txCtx, tx, user.ID, store.RecoveryCode{ID: consumedID, HMAC: []byte{0xff}}, now.Add(-time.Hour)); err != nil {
			return err
		}
		if err := h.store.UseRecoveryCode(txCtx, tx, consumedID, now.Add(-30*time.Minute)); err != nil {
			return err
		}
		for i := range 3 {
			if err := h.store.InsertRecoveryCode(txCtx, tx, user.ID, store.RecoveryCode{ID: uuid.NewV7(), HMAC: []byte{byte(i)}}, now); err != nil {
				return err
			}
		}
		return nil
	}))

	out, err := h.dirSvc.ResetUserMFAByEmail(t.Context(), "  Lost-Device@Example.com ", now)
	okResult(t, err)
	want := public.MFAResetResult{TOTPRemoved: true, PasskeysRemoved: 2, RecoveryCodesRevoked: 3, SessionsRevoked: 1}
	if out != want {
		t.Fatalf("ResetUserMFAByEmail = %+v, want %+v", out, want)
	}
	if total := h.totalRecoveryCodeCount(user.ID); total != 0 {
		t.Fatalf("expected all recovery code rows deleted, got %d", total)
	}
	if !h.hasSecurityAlert(public.SecurityAlertMFAReset) || !h.hasSecurityAudit(shared.AuditMFAReset) {
		t.Fatal("expected mfa_reset security alert and audit event")
	}

	_, err = h.dirSvc.ResetUserMFAByEmail(t.Context(), "nobody@example.com", now)
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeUserNotFound)
}

func TestDirectoryListTenantsBySlugsGlobalExactBatchMatchPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t)
	owner := h.seedUser()
	exact := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "acme" })
	h.seedTenant(owner.ID, func(tm *public.Tenant) {
		tm.Slug = "gone"
		tm.Status = public.TenantDeleted
	})
	for i := range 15 {
		h.seedTenant(owner.ID, func(tm *public.Tenant) {
			tm.Slug = "acme-extra-" + string(rune('a'+i))
		})
	}

	var dir public.DirectoryReader = h.dirSvc
	hits, err := dir.ListTenantsBySlugsGlobal(t.Context(), []string{"  ACME ", "acme", "gone", "missing"})
	okResult(t, err)
	if len(hits) != 1 || hits[0].ID != exact.ID {
		t.Fatalf("ListTenantsBySlugsGlobal = %+v, want only %s", hits, exact.ID)
	}
	empty, err := dir.ListTenantsBySlugsGlobal(t.Context(), []string{"", "   "})
	if err != nil || len(empty) != 0 {
		t.Fatalf("ListTenantsBySlugsGlobal(blank) = (%+v, %v), want empty", empty, err)
	}
}

func TestDirectoryForceTransferZeroOwnerSuspendedAndSingleTenantEdgesPG(t *testing.T) {
	t.Parallel()

	t.Run("multi_tenant_and_zero_owner_recovery", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t, withNow(now))
		oldOwner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "old-owner@example.com", "old-owner@example.com" })
		newOwner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "new-owner@example.com", "new-owner@example.com" })
		suspendedMember := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "suspended@example.com", "suspended@example.com"
			u.Status = public.UserSuspended
		})
		tenantRec := h.seedTenant(oldOwner.ID, func(tm *public.Tenant) { tm.Slug = "acme-core" })
		h.seedMember(tenantRec.ID, oldOwner.ID, public.RoleOwner, now.Add(-2*time.Hour))
		h.seedMember(tenantRec.ID, newOwner.ID, public.RoleAdmin, now.Add(-time.Hour))
		h.seedMember(tenantRec.ID, suspendedMember.ID, public.RoleMember, now.Add(-30*time.Minute))

		// 1. Missing tenant in multi_tenant, inactive target, and already-sole-owner target rejected.
		_, err := h.dirSvc.ForceTransferTenantOwnershipByRef(t.Context(), "", newOwner.Email, now)
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

		_, err = h.dirSvc.ForceTransferTenantOwnershipByRef(t.Context(), tenantRec.ID.String(), suspendedMember.Email, now)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)

		_, err = h.dirSvc.ForceTransferTenantOwnershipByRef(t.Context(), tenantRec.Slug, oldOwner.Email, now)
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

		// 2. Valid transfer by slug demotes oldOwner, promotes newOwner, emits domain event + alerts to both + audit.
		out, err := h.dirSvc.ForceTransferTenantOwnershipByRef(t.Context(), "ACME-CORE", " New-Owner@Example.com ", now)
		okResult(t, err)
		if out.Tenant.ID != tenantRec.ID || out.PreviousOwnerUserID != oldOwner.ID || out.NewOwner.UserID != newOwner.ID || out.NewOwner.Role != public.RoleOwner {
			t.Fatalf("unexpected transfer result: %+v", out)
		}
		if got := h.memberRole(tenantRec.ID, oldOwner.ID); got != public.RoleAdmin {
			t.Fatalf("old owner role = %s, want ADMIN", got)
		}
		var transferredEvts, oldAlerts, newAlerts int
		for _, env := range h.pub.Snapshot() {
			switch data := env.Data.(type) {
			case public.TenantOwnershipTransferredV1:
				if data.TenantID == tenantRec.ID.UUID() && data.FromOwnerUserID == oldOwner.ID.UUID() && data.ToOwnerUserID == newOwner.ID.UUID() {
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
			t.Fatalf("expected 1 transfer event + 1 alert each, got transfer=%d old=%d new=%d", transferredEvts, oldAlerts, newAlerts)
		}
		if !h.hasSecurityAudit(shared.AuditTenantTransferOwnershipForced) {
			t.Fatal("expected forced ownership transfer audit event")
		}

		// 3. Zero-owner suspended tenant (after sole-owner account erasure) can be recovered by promoting an active ADMIN.
		orphanTenant := h.seedTenant(oldOwner.ID, func(tm *public.Tenant) {
			tm.Slug = "orphan-suspended"
			tm.SuspendedAt = new(now.Add(-time.Hour))
		})
		h.seedMember(orphanTenant.ID, newOwner.ID, public.RoleAdmin, now.Add(-time.Hour))
		orphanOut, err := h.dirSvc.ForceTransferTenantOwnershipByRef(t.Context(), orphanTenant.ID.String(), newOwner.Email, now)
		okResult(t, err)
		if !orphanOut.PreviousOwnerUserID.IsZero() || orphanOut.NewOwner.Role != public.RoleOwner {
			t.Fatalf("unexpected zero-owner transfer result: %+v", orphanOut)
		}
	})

	t.Run("single_tenant_default_resolution_and_edges", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
		h := newIAMServiceHarness(t, withNow(now), withSettings(func(s *shared.CustomerSettings) {
			s.TenancyMode = public.TenancyModeSingle
		}))
		owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "st-owner@example.com", "st-owner@example.com" })
		member := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "st-member@example.com", "st-member@example.com" })
		outsider := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "outsider@example.com", "outsider@example.com" })
		defaultTenant := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "default-tenant" })
		deletedTenant := h.seedTenant(owner.ID, func(tm *public.Tenant) {
			tm.Slug = "deleted-tenant"
			tm.Status = public.TenantDeleted
		})
		h.seedMember(defaultTenant.ID, owner.ID, public.RoleOwner, now.Add(-time.Hour))
		h.seedMember(defaultTenant.ID, member.ID, public.RoleMember, now.Add(-30*time.Minute))
		h.seedMember(deletedTenant.ID, member.ID, public.RoleMember, now.Add(-30*time.Minute))

		// Empty instance state returns CodeTenantNotFound.
		_, err := h.dirSvc.ForceTransferTenantOwnershipByRef(t.Context(), "", member.Email, now)
		_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeTenantNotFound)

		// Seeded instance state resolves default tenant when tenantRef is omitted.
		h.seedInstanceState(defaultTenant.ID, now.Add(-2*time.Hour))
		out, err := h.dirSvc.ForceTransferTenantOwnershipByRef(t.Context(), "", member.Email, now)
		okResult(t, err)
		if out.Tenant.ID != defaultTenant.ID || out.PreviousOwnerUserID != owner.ID || out.NewOwner.UserID != member.ID {
			t.Fatalf("unexpected single_tenant transfer result: %+v", out)
		}

		// Deleted tenant and non-member target rejected.
		_, err = h.dirSvc.ForceTransferTenantOwnershipByRef(t.Context(), deletedTenant.ID.String(), member.Email, now)
		_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeTenantNotFound)

		_, err = h.dirSvc.ForceTransferTenantOwnershipByRef(t.Context(), defaultTenant.ID.String(), outsider.Email, now)
		_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeMemberNotFound)
	})
}

func TestDirectoryAdminChangeUserEmailValidationErrorsAndDualAlertsPG(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	h := newIAMServiceHarness(t, withNow(now), withMailer(), withSettings(func(s *shared.CustomerSettings) {
		s.SecurityAlertTTL = 36 * time.Hour
	}))

	user := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "old-corp@legacy.example", "old-corp@legacy.example"
		u.Locale = "zh-CN"
	})
	takenUser := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "taken@example.com", "taken@example.com" })
	suspendedUser := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "suspended@example.com", "suspended@example.com"
		u.Status = public.UserSuspended
	})

	h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-time.Minute) })
	okResult(t, h.adminRW.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		// Validation & error guards.
		_, sameErr := h.dirSvc.AdminChangeUserEmailTx(txCtx, tx, user.ID, "OLD-CORP@LEGACY.EXAMPLE", now)
		_ = apperrtest.RequireError(t, sameErr, apperr.KindInvalidInput, public.CodeInvalidInput)

		_, takenErr := h.dirSvc.AdminChangeUserEmailTx(txCtx, tx, user.ID, takenUser.Email, now)
		_ = apperrtest.RequireError(t, takenErr, apperr.KindConflict, public.CodeEmailUnavailable)

		_, badFmtErr := h.dirSvc.AdminChangeUserEmailTx(txCtx, tx, user.ID, "not-an-email", now)
		_ = apperrtest.RequireError(t, badFmtErr, apperr.KindInvalidInput, public.CodeInvalidInput)
		_ = apperrtest.RequireViolation(t, badFmtErr, "new_email", apperr.ViolationInvalidFormat)

		_, tombErr := h.dirSvc.AdminChangeUserEmailTx(txCtx, tx, user.ID, "deleted+"+uuid.NewV7().String()+domain.TombstoneEmailDomain, now)
		_ = apperrtest.RequireError(t, tombErr, apperr.KindInvalidInput, public.CodeInvalidInput)
		_ = apperrtest.RequireViolation(t, tombErr, "new_email", apperr.ViolationInvalidFormat)

		_, inactiveErr := h.dirSvc.AdminChangeUserEmailTx(txCtx, tx, suspendedUser.ID, "fresh@example.com", now)
		_ = apperrtest.RequireError(t, inactiveErr, apperr.KindPermissionDenied, public.CodeUserInactive)

		// Valid replacement.
		res, err := h.dirSvc.AdminChangeUserEmailTx(txCtx, tx, user.ID, "  New-Corp@Modern.Example ", now)
		okResult(t, err)
		if res.PreviousEmailNormalized != "old-corp@legacy.example" || res.User.EmailNormalized != "new-corp@modern.example" || res.SessionsRevoked != 1 {
			t.Fatalf("unexpected AdminChangeUserEmailTx result: %+v", res)
		}
		return nil
	}))

	sentAlerts := h.fakeMailer.SecurityAlerts()
	if len(sentAlerts) != 1 || sentAlerts[0].ToEmail != "old-corp@legacy.example" ||
		sentAlerts[0].AlertKind != public.SecurityAlertEmailAdminChanged ||
		!sentAlerts[0].ExpiresAt.Equal(now.Add(36*time.Hour)) {
		t.Fatalf("expected 1 direct security alert to old mailbox with 36h ExpiresAt, got %+v", sentAlerts)
	}
	alertedNew := slices.ContainsFunc(h.pub.Snapshot(), func(env events.Envelope) bool {
		alert, ok := env.Data.(public.SecurityAlertV1)
		return ok && alert.AlertKind == public.SecurityAlertEmailAdminChanged && alert.UserID == user.ID.UUID() && alert.NewEmailMasked != ""
	})
	if !alertedNew || !h.hasSecurityAudit(shared.AuditUserEmailAdminChanged) {
		t.Fatalf("expected SecurityAlertV1 + audit for AdminChangeUserEmailTx")
	}
}
