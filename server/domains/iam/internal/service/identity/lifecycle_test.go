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

func TestGetTeamLifecycleStateSnapshots(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	suspAt := now.Add(-2 * time.Hour)
	delAfter := now.Add(7 * 24 * time.Hour)
	ownerID := public.NewUserID()

	activeTeam := iamtest.NewTestTeam(ownerID, func(tm *public.Team) {
		tm.Status = public.TeamActive
	})
	pendingSuspendedTeam := iamtest.NewTestTeam(ownerID, func(tm *public.Team) {
		tm.Status = public.TeamPendingDeletion
		tm.SuspendedAt = &suspAt
		tm.DeleteAfter = &delAfter
	})
	deletedTeam := iamtest.NewTestTeam(ownerID, func(tm *public.Team) {
		tm.Status = public.TeamDeleted
	})

	st := iamtest.NewMemStore()
	st.Teams.SeedTeam(activeTeam)
	st.Teams.SeedTeam(pendingSuspendedTeam)
	st.Teams.SeedTeam(deletedTeam)

	tx := &dbtest.FakeTeamTransactor{}
	svc := identity.New(identity.Deps{
		Tx:    tx,
		Teams: st.Teams,
		Clock: shared.NewClock(func() time.Time { return now }),
	})

	// 1. Missing team_id fails validation.
	_, err := svc.GetTeamLifecycleState(t.Context(), public.TeamID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 2. Active team snapshot.
	gotActive, err := svc.GetTeamLifecycleState(t.Context(), activeTeam.ID)
	if err != nil || !gotActive.Found || gotActive.TeamID != activeTeam.ID ||
		gotActive.Status != public.TeamActive || gotActive.Suspended ||
		gotActive.SuspendedAt != nil || gotActive.DeleteAfter != nil || !gotActive.ResolvedAt.Equal(now) {
		t.Fatalf("unexpected active team snapshot: (%+v, %v)", gotActive, err)
	}

	// 3. Pending deletion + orthogonal suspension snapshot.
	gotPending, err := svc.GetTeamLifecycleState(t.Context(), pendingSuspendedTeam.ID)
	if err != nil || !gotPending.Found || gotPending.Status != public.TeamPendingDeletion ||
		!gotPending.Suspended || gotPending.SuspendedAt == nil || !gotPending.SuspendedAt.Equal(suspAt) ||
		gotPending.DeleteAfter == nil || !gotPending.DeleteAfter.Equal(delAfter) {
		t.Fatalf("unexpected pending suspended team snapshot: (%+v, %v)", gotPending, err)
	}

	// 4. Deleted team tombstone snapshot.
	gotDeleted, err := svc.GetTeamLifecycleState(t.Context(), deletedTeam.ID)
	if err != nil || !gotDeleted.Found || gotDeleted.Status != public.TeamDeleted || gotDeleted.Suspended {
		t.Fatalf("unexpected deleted team snapshot: (%+v, %v)", gotDeleted, err)
	}

	// 5. Unknown team returns Found=false without error.
	unknownID := public.NewTeamID()
	gotUnknown, err := svc.GetTeamLifecycleState(t.Context(), unknownID)
	if err != nil || gotUnknown.Found || gotUnknown.TeamID != unknownID || gotUnknown.Status != "" || !gotUnknown.ResolvedAt.Equal(now) {
		t.Fatalf("unexpected missing team snapshot: (%+v, %v)", gotUnknown, err)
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
