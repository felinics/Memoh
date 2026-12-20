package identity_test

import (
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestGetTenantLifecycleStateSnapshots(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	suspAt := now.Add(-2 * time.Hour)
	delAfter := now.Add(7 * 24 * time.Hour)
	ownerID := public.NewUserID()

	activeTenant := iamtest.NewTestTenant(ownerID, func(tm *public.Tenant) {
		tm.Status = public.TenantActive
	})
	pendingSuspendedTenant := iamtest.NewTestTenant(ownerID, func(tm *public.Tenant) {
		tm.Status = public.TenantPendingDeletion
		tm.SuspendedAt = &suspAt
		tm.DeleteAfter = &delAfter
	})
	deletedTenant := iamtest.NewTestTenant(ownerID, func(tm *public.Tenant) {
		tm.Status = public.TenantDeleted
	})

	st := iamtest.NewMemStore()
	st.Tenants.SeedTenant(activeTenant)
	st.Tenants.SeedTenant(pendingSuspendedTenant)
	st.Tenants.SeedTenant(deletedTenant)

	tx := &dbtest.FakeTenantTransactor{}
	svc := identity.New(identity.Deps{
		Tx:      tx,
		Tenants: st.Tenants,
		Clock:   shared.NewClock(func() time.Time { return now }),
	})

	// 1. Missing tenant_id fails validation.
	_, err := svc.GetTenantLifecycleState(t.Context(), public.TenantID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 2. Active tenant snapshot.
	gotActive, err := svc.GetTenantLifecycleState(t.Context(), activeTenant.ID)
	if err != nil || !gotActive.Found || gotActive.TenantID != activeTenant.ID ||
		gotActive.Status != public.TenantActive || gotActive.Suspended ||
		gotActive.SuspendedAt != nil || gotActive.DeleteAfter != nil || !gotActive.ResolvedAt.Equal(now) {
		t.Fatalf("unexpected active tenant snapshot: (%+v, %v)", gotActive, err)
	}

	// 3. Pending deletion + orthogonal suspension snapshot.
	gotPending, err := svc.GetTenantLifecycleState(t.Context(), pendingSuspendedTenant.ID)
	if err != nil || !gotPending.Found || gotPending.Status != public.TenantPendingDeletion ||
		!gotPending.Suspended || gotPending.SuspendedAt == nil || !gotPending.SuspendedAt.Equal(suspAt) ||
		gotPending.DeleteAfter == nil || !gotPending.DeleteAfter.Equal(delAfter) {
		t.Fatalf("unexpected pending suspended tenant snapshot: (%+v, %v)", gotPending, err)
	}

	// 4. Deleted tenant tombstone snapshot.
	gotDeleted, err := svc.GetTenantLifecycleState(t.Context(), deletedTenant.ID)
	if err != nil || !gotDeleted.Found || gotDeleted.Status != public.TenantDeleted || gotDeleted.Suspended {
		t.Fatalf("unexpected deleted tenant snapshot: (%+v, %v)", gotDeleted, err)
	}

	// 5. Unknown tenant returns Found=false without error.
	unknownID := public.NewTenantID()
	gotUnknown, err := svc.GetTenantLifecycleState(t.Context(), unknownID)
	if err != nil || gotUnknown.Found || gotUnknown.TenantID != unknownID || gotUnknown.Status != "" || !gotUnknown.ResolvedAt.Equal(now) {
		t.Fatalf("unexpected missing tenant snapshot: (%+v, %v)", gotUnknown, err)
	}
}

func TestGetUserLifecycleStateSnapshots(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	suspAt := now.Add(-30 * time.Minute)

	activeUser := iamtest.NewTestUser(func(u *public.User) {
		u.Status = public.UserActive
		u.UpdatedAt = now.Add(-time.Hour)
	})
	suspendedUser := iamtest.NewTestUser(func(u *public.User) {
		u.Status = public.UserSuspended
		u.UpdatedAt = suspAt
	})
	deletedUser := iamtest.NewTestUser(func(u *public.User) {
		u.Status = public.UserDeletedTombstone
		u.UpdatedAt = now.Add(-5 * time.Minute)
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(activeUser, suspendedUser, deletedUser)

	globalTx := &dbtest.FakeGlobalTransactor{}
	clock := shared.NewClock(func() time.Time { return now })
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), nil, nil, nil, clock, shared.CustomerSettings{})
	svc := identity.New(identity.Deps{
		Users:    st.Users,
		Sessions: sessions,
		Clock:    clock,
	})

	// 1. Missing user_id fails validation.
	_, err := svc.GetUserLifecycleState(t.Context(), public.UserID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 2. Active user snapshot.
	gotActive, err := svc.GetUserLifecycleState(t.Context(), activeUser.ID)
	if err != nil || !gotActive.Found || gotActive.UserID != activeUser.ID ||
		gotActive.Status != public.UserActive || gotActive.Suspended || gotActive.SuspendedAt != nil || !gotActive.ResolvedAt.Equal(now) {
		t.Fatalf("unexpected active user snapshot: (%+v, %v)", gotActive, err)
	}

	// 3. Suspended user snapshot exposes Suspended=true and SuspendedAt.
	gotSusp, err := svc.GetUserLifecycleState(t.Context(), suspendedUser.ID)
	if err != nil || !gotSusp.Found || gotSusp.Status != public.UserSuspended ||
		!gotSusp.Suspended || gotSusp.SuspendedAt == nil || !gotSusp.SuspendedAt.Equal(suspAt) {
		t.Fatalf("unexpected suspended user snapshot: (%+v, %v)", gotSusp, err)
	}

	// 4. Erased tombstone user snapshot.
	gotDeleted, err := svc.GetUserLifecycleState(t.Context(), deletedUser.ID)
	if err != nil || !gotDeleted.Found || gotDeleted.Status != public.UserDeletedTombstone ||
		gotDeleted.Suspended || gotDeleted.SuspendedAt != nil {
		t.Fatalf("unexpected deleted user snapshot: (%+v, %v)", gotDeleted, err)
	}

	// 5. Unknown user returns Found=false without error.
	unknownID := public.NewUserID()
	gotUnknown, err := svc.GetUserLifecycleState(t.Context(), unknownID)
	if err != nil || gotUnknown.Found || gotUnknown.UserID != unknownID || gotUnknown.Status != "" || !gotUnknown.ResolvedAt.Equal(now) {
		t.Fatalf("unexpected missing user snapshot: (%+v, %v)", gotUnknown, err)
	}
}
