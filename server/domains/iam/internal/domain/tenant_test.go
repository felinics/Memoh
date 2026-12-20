package domain_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestTenantAggregateLifecycleAndInvariants(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	tenantID := public.NewTenantID()
	founder := public.NewUserID()
	memberID := public.NewUserID()

	tenant, createdEvt, err := domain.NewTenant(tenantID, "Acme-Labs", "Acme Labs", founder, now)
	if err != nil {
		t.Fatalf("NewTenant failed: %v", err)
	}
	if tenant.Record.Slug != "acme-labs" || createdEvt.OwnerUserID != founder.UUID() {
		t.Fatalf("unexpected tenant/event: %+v / %+v", tenant.Record, createdEvt)
	}
	if owner, ownerErr := tenant.PrimaryOwner(); ownerErr != nil || owner != founder {
		t.Fatalf("PrimaryOwner = %v, %v; want %v", owner, ownerErr, founder)
	}

	// UpdateProfile validates display_name and slug and updates visible tenants.
	blankName := "   "
	_ = apperrtest.RequireError(t, tenant.UpdateProfile(&blankName, nil, now.Add(10*time.Second)), apperr.KindInvalidInput, public.CodeInvalidInput)
	badSlug := "-bad-slug-"
	_ = apperrtest.RequireError(t, tenant.UpdateProfile(nil, &badSlug, now.Add(10*time.Second)), apperr.KindInvalidInput, public.CodeInvalidInput)
	newName := "  Acme Platform  "
	newSlug := "Acme-Platform"
	if updErr := tenant.UpdateProfile(&newName, &newSlug, now.Add(20*time.Second)); updErr != nil {
		t.Fatalf("UpdateProfile failed: %v", updErr)
	}
	if tenant.Record.DisplayName != "Acme Platform" || tenant.Record.Slug != "acme-platform" {
		t.Fatalf("unexpected updated tenant profile: %+v", tenant.Record)
	}

	// Forbids direct OWNER assignment in AddMember.
	_, _, err = tenant.AddMember(memberID, public.RoleOwner, now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// Add ordinary member succeeds.
	added, addedEvt, err := tenant.AddMember(memberID, public.RoleMember, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("AddMember failed: %v", err)
	}
	if added.Role != public.RoleMember || addedEvt.UserID != memberID.UUID() {
		t.Fatalf("unexpected added member/event: %+v / %+v", added, addedEvt)
	}

	// Duplicate member rejected.
	_, _, err = tenant.AddMember(memberID, public.RoleAdmin, now.Add(2*time.Minute))
	_ = apperrtest.RequireError(t, err, apperr.KindConflict, public.CodeMemberAlreadyExists)

	// Sole-owner invariant: founder cannot leave or be demoted via ChangeMemberRole or RemoveMember.
	_, err = tenant.Leave(founder)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeLastOwner)
	_, err = tenant.ChangeMemberRole(founder, public.RoleAdmin)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeLastOwner)
	_, err = tenant.RemoveMember(founder)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeLastOwner)

	// Promote member to ADMIN, then transfer ownership.
	changed, err := tenant.ChangeMemberRole(memberID, public.RoleAdmin)
	if err != nil || changed.Role != public.RoleAdmin {
		t.Fatalf("ChangeMemberRole failed: %+v, %v", changed, err)
	}

	// Non-owner cannot transfer ownership.
	if badDemoted, badPromoted, badEvt, transferErr := tenant.TransferOwnership(memberID, founder, now.Add(3*time.Minute)); badDemoted != (public.TenantMember{}) || badPromoted != (public.TenantMember{}) || badEvt != (public.TenantOwnershipTransferredV1{}) {
		t.Fatalf("expected zero values on failed TransferOwnership, got %+v %+v %+v", badDemoted, badPromoted, badEvt)
	} else {
		_ = apperrtest.RequireError(t, transferErr, apperr.KindPermissionDenied, public.CodeTenantForbidden)
	}

	demoted, promoted, txEvt, err := tenant.TransferOwnership(founder, memberID, now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("TransferOwnership failed: %v", err)
	}
	if demoted.Role != public.RoleAdmin || promoted.Role != public.RoleOwner || txEvt.ToOwnerUserID != memberID.UUID() {
		t.Fatalf("unexpected transfer result: demoted=%+v promoted=%+v evt=%+v", demoted, promoted, txEvt)
	}
	if owner, ownerErr := tenant.PrimaryOwner(); ownerErr != nil || owner != memberID {
		t.Fatalf("PrimaryOwner after transfer = %v, %v; want %v", owner, ownerErr, memberID)
	}

	// Former owner (now ADMIN) can leave freely.
	if _, leaveErr := tenant.Leave(founder); leaveErr != nil {
		t.Fatalf("former owner Leave failed: %v", leaveErr)
	}

	extra := public.NewUserID()
	if _, _, addErr := tenant.AddMember(extra, public.RoleMember, now.Add(3*time.Minute+30*time.Second)); addErr != nil {
		t.Fatalf("AddMember extra failed: %v", addErr)
	}

	// Schedule deletion, restore within grace, then schedule again and finalize after grace.
	schedEvt, err := tenant.ScheduleDeletion(7*24*time.Hour, now.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("ScheduleDeletion failed: %v", err)
	}
	if tenant.Record.Status != public.TenantPendingDeletion || !tenant.CanRestore(public.RoleOwner) || tenant.CanRestore(public.RoleAdmin) {
		t.Fatalf("unexpected scheduled deletion state: %+v", tenant.Record)
	}
	// Cannot add member or Leave while PENDING_DELETION.
	_, _, err = tenant.AddMember(founder, public.RoleMember, now.Add(5*time.Minute))
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeTenantNotFound)
	_, err = tenant.Leave(memberID)
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeTenantNotFound)
	// Sole owner erasing account on a PENDING_DELETION tenant expedites deletion instead of deadlocking.
	pendingCopy := domain.RehydrateTenant(tenant.Record, []public.TenantMember{
		{TenantID: tenantID, UserID: memberID, Role: public.RoleOwner},
		{TenantID: tenantID, UserID: extra, Role: public.RoleMember},
	})
	if _, expedite, detachErr := pendingCopy.DetachOnAccountErasure(memberID); detachErr != nil || !expedite {
		t.Fatalf("expected sole-owner DetachOnAccountErasure on PENDING_DELETION to expedite deletion, got expedite=%v err=%v", expedite, detachErr)
	}
	if _, expedite, detachErr := tenant.DetachOnAccountErasure(extra); detachErr != nil || expedite {
		t.Fatalf("ordinary member DetachOnAccountErasure on pending-deletion tenant failed: expedite=%v err=%v", expedite, detachErr)
	}

	restoredEvt, err := tenant.Restore(now.Add(24 * time.Hour))
	if err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	if tenant.Record.Status != public.TenantActive || tenant.Record.DeleteAfter != nil || restoredEvt.TenantID != tenantID.UUID() {
		t.Fatalf("unexpected restored state: %+v", tenant.Record)
	}

	_, err = tenant.ScheduleDeletion(24*time.Hour, now.Add(25*time.Hour))
	if err != nil {
		t.Fatalf("second ScheduleDeletion failed: %v", err)
	}
	// Restore fails once deadline passed.
	_, err = tenant.Restore(now.Add(50 * time.Hour))
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTenantRestoreUnavailable)
	if !tenant.IsPurgeDue(now.Add(50 * time.Hour)) {
		t.Fatal("expected IsPurgeDue=true after deadline")
	}
	delEvt, err := tenant.FinalizeDeletion(schedEvt.DeleteAfter.Add(time.Minute))
	if err != nil || tenant.Record.Status != public.TenantDeleted || delEvt.TenantID != tenantID.UUID() {
		t.Fatalf("FinalizeDeletion failed: %+v, %v", tenant.Record, err)
	}

	// Suspend and Unsuspend transitions + invalid state & active-owner guards.
	suspTenant, _, err := domain.NewTenant(public.NewTenantID(), "susp-co", "Susp Co", founder, now)
	if err != nil {
		t.Fatalf("NewTenant failed: %v", err)
	}
	_ = apperrtest.RequireError(t, suspTenant.Unsuspend(now), apperr.KindPrecondition, public.CodeTenantInvalidState)
	if err := suspTenant.Suspend(now.Add(time.Minute)); err != nil || suspTenant.Record.Status != public.TenantActive || !suspTenant.Record.IsSuspended() || suspTenant.IsVisible() || !suspTenant.IsReadableInLifeline() {
		t.Fatalf("Suspend failed: status=%s suspended=%v visible=%v lifeline=%v err=%v", suspTenant.Record.Status, suspTenant.Record.IsSuspended(), suspTenant.IsVisible(), suspTenant.IsReadableInLifeline(), err)
	}
	_ = apperrtest.RequireError(t, suspTenant.Suspend(now.Add(2*time.Minute)), apperr.KindPrecondition, public.CodeTenantInvalidState)
	// Sole owner on a suspended tenant can detach cleanly during GDPR account erasure (no deadlock).
	suspCopy := domain.RehydrateTenant(suspTenant.Record, []public.TenantMember{{TenantID: suspTenant.Record.ID, UserID: founder, Role: public.RoleOwner, UserStatus: public.UserActive}})
	if _, expedite, detachErr := suspCopy.DetachOnAccountErasure(founder); detachErr != nil || expedite {
		t.Fatalf("expected sole-owner DetachOnAccountErasure on suspended tenant to succeed without expedite, got expedite=%v err=%v", expedite, detachErr)
	}
	// A suspended tenant with 0 active owners cannot be unsuspended (prevents 0-owner ghost tenants).
	_ = apperrtest.RequireError(t, suspCopy.Unsuspend(now.Add(3*time.Minute)), apperr.KindPrecondition, public.CodeTenantNoActiveOwner)
	suspSuspendedOwner := domain.RehydrateTenant(suspTenant.Record, []public.TenantMember{{TenantID: suspTenant.Record.ID, UserID: founder, Role: public.RoleOwner, UserStatus: public.UserSuspended}})
	_ = apperrtest.RequireError(t, suspSuspendedOwner.Unsuspend(now.Add(3*time.Minute)), apperr.KindPrecondition, public.CodeTenantNoActiveOwner)
	if err := suspTenant.Unsuspend(now.Add(3 * time.Minute)); err != nil || suspTenant.Record.Status != public.TenantActive || suspTenant.Record.IsSuspended() || !suspTenant.IsVisible() {
		t.Fatalf("Unsuspend failed: status=%s suspended=%v visible=%v err=%v", suspTenant.Record.Status, suspTenant.Record.IsSuspended(), suspTenant.IsVisible(), err)
	}
	// Orthogonal suspension is also allowed while PENDING_DELETION (preserving Status and DeleteAfter).
	if _, schedErr := suspTenant.ScheduleDeletion(24*time.Hour, now.Add(4*time.Minute)); schedErr != nil {
		t.Fatalf("ScheduleDeletion failed: %v", schedErr)
	}
	if err := suspTenant.Suspend(now.Add(5 * time.Minute)); err != nil || suspTenant.Record.Status != public.TenantPendingDeletion || !suspTenant.Record.IsSuspended() || suspTenant.CanRestore(public.RoleOwner) {
		t.Fatalf("Suspend on PENDING_DELETION failed: status=%s suspended=%v err=%v", suspTenant.Record.Status, suspTenant.Record.IsSuspended(), err)
	}
	if err := suspTenant.Unsuspend(now.Add(6 * time.Minute)); err != nil || suspTenant.Record.Status != public.TenantPendingDeletion || suspTenant.Record.IsSuspended() || !suspTenant.CanRestore(public.RoleOwner) {
		t.Fatalf("Unsuspend on PENDING_DELETION failed: status=%s suspended=%v err=%v", suspTenant.Record.Status, suspTenant.Record.IsSuspended(), err)
	}
	_ = apperrtest.RequireError(t, tenant.Suspend(now), apperr.KindNotFound, public.CodeTenantNotFound)
}

func TestDeriveSlugBaseAndGenerateTenantSlug(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "standard english", input: "Acme Corp, LLC!", want: "acme-corp-llc"},
		{name: "diacritics NFKD", input: "Café & Über Lab", want: "cafe-uber-lab"},
		{name: "apostrophes dropped", input: "Alice's Tenant’s Hub", want: "alices-tenants-hub"},
		{name: "single letter", input: "A", want: "a"},
		{name: "fullwidth latin", input: "Ａｃｍｅ ２０２６", want: "acme-2026"},
		{name: "mixed latin and cjk", input: "Memoh 团队", want: "memoh"},
		{name: "cjk only fallback", input: "个人空间", want: "tenant"},
		{name: "punctuation only fallback", input: " ---___!!! ", want: "tenant"},
		{name: "long name truncated cleanly", input: strings.Repeat("a", 39) + " bbb", want: strings.Repeat("a", 39)},
		{name: "long continuous word truncated", input: strings.Repeat("x", 60), want: strings.Repeat("x", 40)},
	}

	suffixPattern := regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{6}$`)
	for _, tc := range cases {
		if got := domain.DeriveSlugBase(tc.input); got != tc.want {
			t.Fatalf("%s: DeriveSlugBase(%q) = %q, want %q", tc.name, tc.input, got, tc.want)
		}

		slug, err := domain.GenerateTenantSlug(tc.input)
		if err != nil {
			t.Fatalf("%s: GenerateTenantSlug(%q) error: %v", tc.name, tc.input, err)
		}
		prefix := tc.want + "-"
		if !strings.HasPrefix(slug, prefix) {
			t.Fatalf("%s: GenerateTenantSlug(%q) = %q, want prefix %q", tc.name, tc.input, slug, prefix)
		}
		suffix := strings.TrimPrefix(slug, prefix)
		if !suffixPattern.MatchString(suffix) {
			t.Fatalf("%s: GenerateTenantSlug(%q) suffix %q did not match Crockford Base32 pattern", tc.name, tc.input, suffix)
		}
		if norm, normErr := domain.NormalizeSlug(slug); normErr != nil || norm != slug {
			t.Fatalf("%s: NormalizeSlug(%q) = (%q, %v)", tc.name, slug, norm, normErr)
		}
	}

	first, err := domain.GenerateTenantSlug("Acme")
	if err != nil {
		t.Fatalf("GenerateTenantSlug first: %v", err)
	}
	second, err := domain.GenerateTenantSlug("Acme")
	if err != nil {
		t.Fatalf("GenerateTenantSlug second: %v", err)
	}
	if first == second {
		t.Fatalf("expected distinct random suffixes across calls, both returned %q", first)
	}
}

func TestResolveDefaultMembership(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	uid := public.NewUserID()

	activeA := public.Membership{
		Tenant: public.Tenant{ID: public.NewTenantID(), Status: public.TenantActive},
		Member: public.TenantMember{UserID: uid, Role: public.RoleOwner},
	}
	activeB := public.Membership{
		Tenant: public.Tenant{ID: public.NewTenantID(), Status: public.TenantActive},
		Member: public.TenantMember{UserID: uid, Role: public.RoleMember},
	}
	suspendedTenant := public.Membership{
		Tenant: public.Tenant{ID: public.NewTenantID(), Status: public.TenantActive, SuspendedAt: new(now)},
		Member: public.TenantMember{UserID: uid, Role: public.RoleOwner},
	}
	pendingOwner := public.Membership{
		Tenant: public.Tenant{ID: public.NewTenantID(), Status: public.TenantPendingDeletion, DeleteAfter: new(now.Add(24 * time.Hour))},
		Member: public.TenantMember{UserID: uid, Role: public.RoleOwner},
	}
	pendingMember := public.Membership{
		Tenant: public.Tenant{ID: public.NewTenantID(), Status: public.TenantPendingDeletion, DeleteAfter: new(now.Add(24 * time.Hour))},
		Member: public.TenantMember{UserID: uid, Role: public.RoleMember},
	}
	deletedTenant := public.Membership{
		Tenant: public.Tenant{ID: public.NewTenantID(), Status: public.TenantDeleted},
		Member: public.TenantMember{UserID: uid, Role: public.RoleOwner},
	}

	// 1. Healthy ACTIVE tenant wins over earlier suspended or PENDING_DELETION tenants.
	if got, ok := domain.ResolveDefaultMembership([]public.Membership{suspendedTenant, pendingOwner, pendingMember, activeB, activeA}); !ok || got.Tenant.ID != activeB.Tenant.ID {
		t.Fatalf("expected healthy activeB over suspended/pending, got (%v, %v)", got.Tenant.ID, ok)
	}

	// 2. Suspended ACTIVE lifeline wins over PENDING_DELETION when no healthy ACTIVE tenant exists.
	if got, ok := domain.ResolveDefaultMembership([]public.Membership{deletedTenant, pendingOwner, suspendedTenant}); !ok || got.Tenant.ID != suspendedTenant.Tenant.ID {
		t.Fatalf("expected suspended lifeline fallback over pending deletion, got (%v, %v)", got.Tenant.ID, ok)
	}

	// 3. Owner-restorable PENDING_DELETION is selected when no ACTIVE tenant exists; non-owner PENDING_DELETION is skipped.
	if got, ok := domain.ResolveDefaultMembership([]public.Membership{deletedTenant, pendingMember, pendingOwner}); !ok || got.Tenant.ID != pendingOwner.Tenant.ID {
		t.Fatalf("expected owner-restorable fallback when no active tenant exists, got (%v, %v)", got.Tenant.ID, ok)
	}

	// 4. Empty or wholly non-selectable list yields false.
	if _, ok := domain.ResolveDefaultMembership([]public.Membership{deletedTenant, pendingMember}); ok {
		t.Fatal("expected false when no selectable tenant exists")
	}
	if _, ok := domain.ResolveDefaultMembership(nil); ok {
		t.Fatal("expected false for empty tenant slice")
	}
}
