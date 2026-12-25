package integration_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestRemoveMemberRunsMultipleHooksInOrderAndRollsBackOnFailurePG(t *testing.T) {
	t.Parallel()

	var calls []string
	var failSecond bool
	hookErr := apperr.New(apperr.KindInternal, "TEST_HOOK_FAILED", "hook rejected removal")

	h := newIAMServiceHarness(t, withMemberRemovalHooks(
		func(_ context.Context, _ db.Tx, tenantID public.TenantID, userID public.UserID) error {
			if tenantID.IsZero() || userID.IsZero() {
				t.Errorf("hook-1 received invalid args: tenant=%v user=%v", tenantID, userID)
			}
			calls = append(calls, "hook-1:"+userID.String())
			return nil
		},
		func(_ context.Context, _ db.Tx, tenantID public.TenantID, userID public.UserID) error {
			if tenantID.IsZero() || userID.IsZero() {
				t.Errorf("hook-2 received invalid args: tenant=%v user=%v", tenantID, userID)
			}
			calls = append(calls, "hook-2:"+userID.String())
			if failSecond {
				return hookErr
			}
			return nil
		},
	))
	now := h.currentNow()

	owner := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "owner-hooks@example.com", "owner-hooks@example.com"
	})
	memberA := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "member-a@example.com", "member-a@example.com" })
	memberB := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "member-b@example.com", "member-b@example.com" })
	tenantRec := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "hooks-team"; tm.DisplayName = "Hooks Team" })
	tid := tenantRec.ID
	h.seedMember(tid, owner.ID, public.RoleOwner, now)
	h.seedMember(tid, memberA.ID, public.RoleMember, now)
	h.seedMember(tid, memberB.ID, public.RoleMember, now)

	// 1. Failing second hook aborts the transaction and keeps membership intact.
	failSecond = true
	err := h.tenantSvc.RemoveMember(t.Context(), public.TenantMemberInput{
		TenantID: tid,
		ActorID:  owner.ID,
		UserID:   memberA.ID,
	})
	if !errors.Is(err, hookErr) {
		t.Fatalf("RemoveMember error = %v, want %v", err, hookErr)
	}
	wantFailCalls := []string{"hook-1:" + memberA.ID.String(), "hook-2:" + memberA.ID.String()}
	if !slices.Equal(calls, wantFailCalls) {
		t.Fatalf("hook order on failure = %v, want %v", calls, wantFailCalls)
	}
	if _, getErr := h.tenantSvc.GetTenantMembership(t.Context(), public.TenantActor{TenantID: tid, ActorID: memberA.ID}); getErr != nil {
		t.Fatalf("memberA membership must remain intact after rollback, got err=%v", getErr)
	}

	// 2. Successful removal runs all registered hooks in order and removes the member.
	calls = nil
	failSecond = false
	okResult(t, h.tenantSvc.RemoveMember(t.Context(), public.TenantMemberInput{
		TenantID: tid,
		ActorID:  owner.ID,
		UserID:   memberA.ID,
	}))
	if !slices.Equal(calls, wantFailCalls) {
		t.Fatalf("hook order on RemoveMember = %v, want %v", calls, wantFailCalls)
	}
	_, getErr := h.tenantSvc.GetTenantMembership(t.Context(), public.TenantActor{TenantID: tid, ActorID: memberA.ID})
	_ = apperrtest.RequireCode(t, getErr, public.CodeMemberNotFound)

	// 3. LeaveTenant runs the same hook chain in order.
	calls = nil
	okResult(t, h.tenantSvc.LeaveTenant(t.Context(), public.TenantActor{TenantID: tid, ActorID: memberB.ID}))
	wantLeaveCalls := []string{"hook-1:" + memberB.ID.String(), "hook-2:" + memberB.ID.String()}
	if !slices.Equal(calls, wantLeaveCalls) {
		t.Fatalf("hook order on LeaveTenant = %v, want %v", calls, wantLeaveCalls)
	}
	_, getErr = h.tenantSvc.GetTenantMembership(t.Context(), public.TenantActor{TenantID: tid, ActorID: memberB.ID})
	_ = apperrtest.RequireCode(t, getErr, public.CodeMemberNotFound)
}
