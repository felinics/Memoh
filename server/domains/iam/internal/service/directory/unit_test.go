package directory

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestVerifyCurrentOwnersLockedDetectsConcurrentOwnerChange(t *testing.T) {
	t.Parallel()

	ownerA := public.NewUserID()
	ownerB := public.NewUserID()
	admin := public.NewUserID()

	members := []public.TenantMember{
		{UserID: ownerA, Role: public.RoleOwner},
		{UserID: ownerB, Role: public.RoleOwner},
		{UserID: admin, Role: public.RoleAdmin},
	}

	if err := verifyCurrentOwnersLocked(members, map[public.UserID]public.User{
		ownerA: {ID: ownerA},
		ownerB: {ID: ownerB},
	}); err != nil {
		t.Fatalf("verifyCurrentOwnersLocked(all owners locked) = %v, want nil", err)
	}

	err := verifyCurrentOwnersLocked(members, map[public.UserID]public.User{
		ownerA: {ID: ownerA},
	})
	_ = apperrtest.RequireError(t, err, apperr.KindConflict, public.CodeTenantInvalidState)
}

func TestHostAdminPreDBValidation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	svc := New(Deps{
		Store:    store.New(),
		Security: shared.NewSecurityRecorder(store.New(), nil, nil, nil, shared.NewClock(func() time.Time { return now })),
	})

	_, err := svc.ForceTransferTenantOwnershipTx(t.Context(), db.GlobalTx{}, public.TenantID{}, public.NewUserID(), now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = svc.ForceTransferTenantOwnershipTx(t.Context(), db.GlobalTx{}, public.NewTenantID(), public.UserID{}, now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = svc.ChangeUserEmailTx(t.Context(), db.GlobalTx{}, public.UserID{}, "ok@example.com", now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = svc.ChangeUserEmailTx(t.Context(), db.GlobalTx{}, public.NewUserID(), "not-an-email", now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = svc.ChangeUserEmailTx(t.Context(), db.GlobalTx{}, public.NewUserID(), "deleted+"+uuid.NewV7().String()+"@tombstone.invalid", now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
}
