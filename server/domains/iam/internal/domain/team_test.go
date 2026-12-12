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

func TestTeamAggregateLifecycleAndInvariants(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	teamID := public.NewTeamID()
	founder := public.NewUserID()
	memberID := public.NewUserID()

	team, createdEvt, err := domain.NewTeam(teamID, "Acme-Labs", "Acme Labs", founder, now)
	if err != nil {
		t.Fatalf("NewTeam failed: %v", err)
	}
	if team.Record.Slug != "acme-labs" || createdEvt.OwnerUserID != founder.UUID() {
		t.Fatalf("unexpected team/event: %+v / %+v", team.Record, createdEvt)
	}
	if owner, ownerErr := team.PrimaryOwner(); ownerErr != nil || owner != founder {
		t.Fatalf("PrimaryOwner = %v, %v; want %v", owner, ownerErr, founder)
	}

	// UpdateProfile validates display_name and slug and updates visible teams.
	blankName := "   "
	_ = apperrtest.RequireError(t, team.UpdateProfile(&blankName, nil, now.Add(10*time.Second)), apperr.KindInvalidInput, public.CodeInvalidInput)
	badSlug := "-bad-slug-"
	_ = apperrtest.RequireError(t, team.UpdateProfile(nil, &badSlug, now.Add(10*time.Second)), apperr.KindInvalidInput, public.CodeInvalidInput)
	newName := "  Acme Platform  "
	newSlug := "Acme-Platform"
	if updErr := team.UpdateProfile(&newName, &newSlug, now.Add(20*time.Second)); updErr != nil {
		t.Fatalf("UpdateProfile failed: %v", updErr)
	}
	if team.Record.DisplayName != "Acme Platform" || team.Record.Slug != "acme-platform" {
		t.Fatalf("unexpected updated team profile: %+v", team.Record)
	}

	// Forbids direct OWNER assignment in AddMember.
	_, _, err = team.AddMember(memberID, public.RoleOwner, now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// Add ordinary member succeeds.
	added, addedEvt, err := team.AddMember(memberID, public.RoleMember, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("AddMember failed: %v", err)
	}
	if added.Role != public.RoleMember || addedEvt.UserID != memberID.UUID() {
		t.Fatalf("unexpected added member/event: %+v / %+v", added, addedEvt)
	}

	// Duplicate member rejected.
	_, _, err = team.AddMember(memberID, public.RoleAdmin, now.Add(2*time.Minute))
	_ = apperrtest.RequireError(t, err, apperr.KindConflict, public.CodeMemberAlreadyExists)

	// Sole-owner invariant: founder cannot leave or be demoted via ChangeMemberRole or RemoveMember.
	_, err = team.Leave(founder)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeLastOwner)
	_, err = team.ChangeMemberRole(founder, public.RoleAdmin)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeLastOwner)
	_, err = team.RemoveMember(founder)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeLastOwner)

	// Promote member to ADMIN, then transfer ownership.
	changed, err := team.ChangeMemberRole(memberID, public.RoleAdmin)
	if err != nil || changed.Role != public.RoleAdmin {
		t.Fatalf("ChangeMemberRole failed: %+v, %v", changed, err)
	}

	// Non-owner cannot transfer ownership.
	if badDemoted, badPromoted, badEvt, transferErr := team.TransferOwnership(memberID, founder, now.Add(3*time.Minute)); badDemoted != (public.TeamMember{}) || badPromoted != (public.TeamMember{}) || badEvt != (public.TeamOwnershipTransferredV1{}) {
		t.Fatalf("expected zero values on failed TransferOwnership, got %+v %+v %+v", badDemoted, badPromoted, badEvt)
	} else {
		_ = apperrtest.RequireError(t, transferErr, apperr.KindPermissionDenied, public.CodeTeamForbidden)
	}

	demoted, promoted, txEvt, err := team.TransferOwnership(founder, memberID, now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("TransferOwnership failed: %v", err)
	}
	if demoted.Role != public.RoleAdmin || promoted.Role != public.RoleOwner || txEvt.ToOwnerUserID != memberID.UUID() {
		t.Fatalf("unexpected transfer result: demoted=%+v promoted=%+v evt=%+v", demoted, promoted, txEvt)
	}
	if owner, ownerErr := team.PrimaryOwner(); ownerErr != nil || owner != memberID {
		t.Fatalf("PrimaryOwner after transfer = %v, %v; want %v", owner, ownerErr, memberID)
	}

	// Former owner (now ADMIN) can leave freely.
	if _, leaveErr := team.Leave(founder); leaveErr != nil {
		t.Fatalf("former owner Leave failed: %v", leaveErr)
	}

	extra := public.NewUserID()
	if _, _, addErr := team.AddMember(extra, public.RoleMember, now.Add(3*time.Minute+30*time.Second)); addErr != nil {
		t.Fatalf("AddMember extra failed: %v", addErr)
	}

	// Schedule deletion, restore within grace, then schedule again and finalize after grace.
	schedEvt, err := team.ScheduleDeletion(7*24*time.Hour, now.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("ScheduleDeletion failed: %v", err)
	}
	if team.Record.Status != public.TeamPendingDeletion || !team.CanRestore(public.RoleOwner) || team.CanRestore(public.RoleAdmin) {
		t.Fatalf("unexpected scheduled deletion state: %+v", team.Record)
	}
	// Cannot add member or Leave while PENDING_DELETION.
	_, _, err = team.AddMember(founder, public.RoleMember, now.Add(5*time.Minute))
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeTeamNotFound)
	_, err = team.Leave(memberID)
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeTeamNotFound)
	// Sole owner erasing account on a PENDING_DELETION team expedites deletion instead of deadlocking.
	pendingCopy := domain.RehydrateTeam(team.Record, []public.TeamMember{
		{TeamID: teamID, UserID: memberID, Role: public.RoleOwner},
		{TeamID: teamID, UserID: extra, Role: public.RoleMember},
	})
	if _, expedite, detachErr := pendingCopy.DetachOnAccountErasure(memberID); detachErr != nil || !expedite {
		t.Fatalf("expected sole-owner DetachOnAccountErasure on PENDING_DELETION to expedite deletion, got expedite=%v err=%v", expedite, detachErr)
	}
	if _, expedite, detachErr := team.DetachOnAccountErasure(extra); detachErr != nil || expedite {
		t.Fatalf("ordinary member DetachOnAccountErasure on pending-deletion team failed: expedite=%v err=%v", expedite, detachErr)
	}

	restoredEvt, err := team.Restore(now.Add(24 * time.Hour))
	if err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	if team.Record.Status != public.TeamActive || team.Record.DeleteAfter != nil || restoredEvt.TeamID != teamID.UUID() {
		t.Fatalf("unexpected restored state: %+v", team.Record)
	}

	_, err = team.ScheduleDeletion(24*time.Hour, now.Add(25*time.Hour))
	if err != nil {
		t.Fatalf("second ScheduleDeletion failed: %v", err)
	}
	// Restore fails once deadline passed.
	_, err = team.Restore(now.Add(50 * time.Hour))
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTeamRestoreUnavailable)
	if !team.IsPurgeDue(now.Add(50 * time.Hour)) {
		t.Fatal("expected IsPurgeDue=true after deadline")
	}
	delEvt, err := team.FinalizeDeletion(schedEvt.DeleteAfter.Add(time.Minute))
	if err != nil || team.Record.Status != public.TeamDeleted || delEvt.TeamID != teamID.UUID() {
		t.Fatalf("FinalizeDeletion failed: %+v, %v", team.Record, err)
	}

	// Suspend and Unsuspend transitions + invalid state & active-owner guards.
	suspTeam, _, err := domain.NewTeam(public.NewTeamID(), "susp-co", "Susp Co", founder, now)
	if err != nil {
		t.Fatalf("NewTeam failed: %v", err)
	}
	_ = apperrtest.RequireError(t, suspTeam.Unsuspend(now), apperr.KindPrecondition, public.CodeTeamInvalidState)
	if err := suspTeam.Suspend(now.Add(time.Minute)); err != nil || suspTeam.Record.Status != public.TeamActive || !suspTeam.Record.IsSuspended() || suspTeam.IsVisible() || !suspTeam.IsReadableInLifeline() {
		t.Fatalf("Suspend failed: status=%s suspended=%v visible=%v lifeline=%v err=%v", suspTeam.Record.Status, suspTeam.Record.IsSuspended(), suspTeam.IsVisible(), suspTeam.IsReadableInLifeline(), err)
	}
	_ = apperrtest.RequireError(t, suspTeam.Suspend(now.Add(2*time.Minute)), apperr.KindPrecondition, public.CodeTeamInvalidState)
	// Sole owner on a suspended team can detach cleanly during GDPR account erasure (no deadlock).
	suspCopy := domain.RehydrateTeam(suspTeam.Record, []public.TeamMember{{TeamID: suspTeam.Record.ID, UserID: founder, Role: public.RoleOwner, UserStatus: public.UserActive}})
	if _, expedite, detachErr := suspCopy.DetachOnAccountErasure(founder); detachErr != nil || expedite {
		t.Fatalf("expected sole-owner DetachOnAccountErasure on suspended team to succeed without expedite, got expedite=%v err=%v", expedite, detachErr)
	}
	// A suspended team with 0 active owners cannot be unsuspended (prevents 0-owner ghost teams).
	_ = apperrtest.RequireError(t, suspCopy.Unsuspend(now.Add(3*time.Minute)), apperr.KindPrecondition, public.CodeTeamNoActiveOwner)
	suspSuspendedOwner := domain.RehydrateTeam(suspTeam.Record, []public.TeamMember{{TeamID: suspTeam.Record.ID, UserID: founder, Role: public.RoleOwner, UserStatus: public.UserSuspended}})
	_ = apperrtest.RequireError(t, suspSuspendedOwner.Unsuspend(now.Add(3*time.Minute)), apperr.KindPrecondition, public.CodeTeamNoActiveOwner)
	if err := suspTeam.Unsuspend(now.Add(3 * time.Minute)); err != nil || suspTeam.Record.Status != public.TeamActive || suspTeam.Record.IsSuspended() || !suspTeam.IsVisible() {
		t.Fatalf("Unsuspend failed: status=%s suspended=%v visible=%v err=%v", suspTeam.Record.Status, suspTeam.Record.IsSuspended(), suspTeam.IsVisible(), err)
	}
	// Orthogonal suspension is also allowed while PENDING_DELETION (preserving Status and DeleteAfter).
	if _, schedErr := suspTeam.ScheduleDeletion(24*time.Hour, now.Add(4*time.Minute)); schedErr != nil {
		t.Fatalf("ScheduleDeletion failed: %v", schedErr)
	}
	if err := suspTeam.Suspend(now.Add(5 * time.Minute)); err != nil || suspTeam.Record.Status != public.TeamPendingDeletion || !suspTeam.Record.IsSuspended() || suspTeam.CanRestore(public.RoleOwner) {
		t.Fatalf("Suspend on PENDING_DELETION failed: status=%s suspended=%v err=%v", suspTeam.Record.Status, suspTeam.Record.IsSuspended(), err)
	}
	if err := suspTeam.Unsuspend(now.Add(6 * time.Minute)); err != nil || suspTeam.Record.Status != public.TeamPendingDeletion || suspTeam.Record.IsSuspended() || !suspTeam.CanRestore(public.RoleOwner) {
		t.Fatalf("Unsuspend on PENDING_DELETION failed: status=%s suspended=%v err=%v", suspTeam.Record.Status, suspTeam.Record.IsSuspended(), err)
	}
	_ = apperrtest.RequireError(t, team.Suspend(now), apperr.KindNotFound, public.CodeTeamNotFound)
}

func TestDeriveSlugBaseAndGenerateTeamSlug(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "standard english", input: "Acme Corp, LLC!", want: "acme-corp-llc"},
		{name: "diacritics NFKD", input: "Café & Über Lab", want: "cafe-uber-lab"},
		{name: "apostrophes dropped", input: "Alice's Team’s Hub", want: "alices-teams-hub"},
		{name: "single letter", input: "A", want: "a"},
		{name: "fullwidth latin", input: "Ａｃｍｅ ２０２６", want: "acme-2026"},
		{name: "mixed latin and cjk", input: "Memoh 团队", want: "memoh"},
		{name: "cjk only fallback", input: "个人空间", want: "team"},
		{name: "punctuation only fallback", input: " ---___!!! ", want: "team"},
		{name: "long name truncated cleanly", input: strings.Repeat("a", 39) + " bbb", want: strings.Repeat("a", 39)},
		{name: "long continuous word truncated", input: strings.Repeat("x", 60), want: strings.Repeat("x", 40)},
	}

	suffixPattern := regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{6}$`)
	for _, tc := range cases {
		if got := domain.DeriveSlugBase(tc.input); got != tc.want {
			t.Fatalf("%s: DeriveSlugBase(%q) = %q, want %q", tc.name, tc.input, got, tc.want)
		}

		slug, err := domain.GenerateTeamSlug(tc.input)
		if err != nil {
			t.Fatalf("%s: GenerateTeamSlug(%q) error: %v", tc.name, tc.input, err)
		}
		prefix := tc.want + "-"
		if !strings.HasPrefix(slug, prefix) {
			t.Fatalf("%s: GenerateTeamSlug(%q) = %q, want prefix %q", tc.name, tc.input, slug, prefix)
		}
		suffix := strings.TrimPrefix(slug, prefix)
		if !suffixPattern.MatchString(suffix) {
			t.Fatalf("%s: GenerateTeamSlug(%q) suffix %q did not match Crockford Base32 pattern", tc.name, tc.input, suffix)
		}
		if norm, normErr := domain.NormalizeSlug(slug); normErr != nil || norm != slug {
			t.Fatalf("%s: NormalizeSlug(%q) = (%q, %v)", tc.name, slug, norm, normErr)
		}
	}

	first, err := domain.GenerateTeamSlug("Acme")
	if err != nil {
		t.Fatalf("GenerateTeamSlug first: %v", err)
	}
	second, err := domain.GenerateTeamSlug("Acme")
	if err != nil {
		t.Fatalf("GenerateTeamSlug second: %v", err)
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
		Team:   public.Team{ID: public.NewTeamID(), Status: public.TeamActive},
		Member: public.TeamMember{UserID: uid, Role: public.RoleOwner},
	}
	activeB := public.Membership{
		Team:   public.Team{ID: public.NewTeamID(), Status: public.TeamActive},
		Member: public.TeamMember{UserID: uid, Role: public.RoleMember},
	}
	suspendedTeam := public.Membership{
		Team:   public.Team{ID: public.NewTeamID(), Status: public.TeamActive, SuspendedAt: new(now)},
		Member: public.TeamMember{UserID: uid, Role: public.RoleOwner},
	}
	pendingOwner := public.Membership{
		Team:   public.Team{ID: public.NewTeamID(), Status: public.TeamPendingDeletion, DeleteAfter: new(now.Add(24 * time.Hour))},
		Member: public.TeamMember{UserID: uid, Role: public.RoleOwner},
	}
	pendingMember := public.Membership{
		Team:   public.Team{ID: public.NewTeamID(), Status: public.TeamPendingDeletion, DeleteAfter: new(now.Add(24 * time.Hour))},
		Member: public.TeamMember{UserID: uid, Role: public.RoleMember},
	}
	deletedTeam := public.Membership{
		Team:   public.Team{ID: public.NewTeamID(), Status: public.TeamDeleted},
		Member: public.TeamMember{UserID: uid, Role: public.RoleOwner},
	}

	// 1. Valid preferred team wins over earlier active team.
	if got, ok := domain.ResolveDefaultMembership(&activeB.Team.ID, []public.Membership{activeA, activeB}); !ok || got.Team.ID != activeB.Team.ID {
		t.Fatalf("expected preferred activeB, got (%v, %v)", got.Team.ID, ok)
	}

	// 2. Preferred suspended lifeline or owner-restorable team is honored when explicitly stored.
	if got, ok := domain.ResolveDefaultMembership(&suspendedTeam.Team.ID, []public.Membership{activeA, suspendedTeam}); !ok || got.Team.ID != suspendedTeam.Team.ID {
		t.Fatalf("expected preferred suspended lifeline team, got (%v, %v)", got.Team.ID, ok)
	}
	if got, ok := domain.ResolveDefaultMembership(&pendingOwner.Team.ID, []public.Membership{activeA, pendingOwner}); !ok || got.Team.ID != pendingOwner.Team.ID {
		t.Fatalf("expected preferred owner-restorable team, got (%v, %v)", got.Team.ID, ok)
	}

	// 3. Non-selectable preferred team (member on PENDING_DELETION or DELETED) falls back to healthy ACTIVE team first.
	if got, ok := domain.ResolveDefaultMembership(&pendingMember.Team.ID, []public.Membership{suspendedTeam, pendingOwner, activeB, pendingMember}); !ok || got.Team.ID != activeB.Team.ID {
		t.Fatalf("expected healthy activeB fallback over suspended/pending, got (%v, %v)", got.Team.ID, ok)
	}
	if got, ok := domain.ResolveDefaultMembership(&deletedTeam.Team.ID, []public.Membership{pendingOwner, suspendedTeam, deletedTeam}); !ok || got.Team.ID != suspendedTeam.Team.ID {
		t.Fatalf("expected suspended lifeline fallback over pending deletion, got (%v, %v)", got.Team.ID, ok)
	}
	if got, ok := domain.ResolveDefaultMembership(nil, []public.Membership{deletedTeam, pendingMember, pendingOwner}); !ok || got.Team.ID != pendingOwner.Team.ID {
		t.Fatalf("expected owner-restorable fallback when no active team exists, got (%v, %v)", got.Team.ID, ok)
	}

	// 4. Empty or wholly non-selectable list yields false.
	if _, ok := domain.ResolveDefaultMembership(&deletedTeam.Team.ID, []public.Membership{deletedTeam, pendingMember}); ok {
		t.Fatal("expected false when no selectable team exists")
	}
}
