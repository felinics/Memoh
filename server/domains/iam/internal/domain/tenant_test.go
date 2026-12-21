package domain_test

import (
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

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

	// NewTenant and UpdateProfile reject oversized, control-char, and invalid UTF-8 display names.
	_, _, badLenErr := domain.NewTenant(tenantID, "too-long", strings.Repeat("a", 256), founder, now)
	_ = apperrtest.RequireError(t, badLenErr, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, _, badCtrlErr := domain.NewTenant(tenantID, "bad-ctrl", "Acme\nLabs", founder, now)
	_ = apperrtest.RequireError(t, badCtrlErr, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, _, badUTF8Err := domain.NewTenant(tenantID, "bad-utf8", "Acme\xffLabs", founder, now)
	_ = apperrtest.RequireError(t, badUTF8Err, apperr.KindInvalidInput, public.CodeInvalidInput)
	badUTF8Name := "Acme\xffLabs"
	_ = apperrtest.RequireError(t, tenant.UpdateProfile(&badUTF8Name, nil, now.Add(10*time.Second)), apperr.KindInvalidInput, public.CodeInvalidInput)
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

func TestDerivePersonalTenantDisplayName(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	founder := public.NewUserID()

	cases := []struct {
		name            string
		userDisplayName string
		userEmail       string
		fallback        string
		want            string
		wantSlugPrefix  string
	}{
		{
			name:            "ascii display name",
			userDisplayName: "  Alice Lovelace  ",
			userEmail:       "alice@example.com",
			fallback:        "Personal Team",
			want:            "Alice Lovelace's Team",
			wantSlugPrefix:  "alice-lovelaces-team-",
		},
		{
			name:            "diacritic display name keeps readable ascii slug",
			userDisplayName: "Renée",
			userEmail:       "renee@example.com",
			fallback:        "Personal Team",
			want:            "Renée's Team",
			wantSlugPrefix:  "renees-team-",
		},
		{
			name:            "cjk display name falls back to ascii email local part for slug",
			userDisplayName: "张三",
			userEmail:       "zhangsan@example.com",
			fallback:        "Personal Team",
			want:            "张三's Team",
			wantSlugPrefix:  "zhangsan-",
		},
		{
			name:            "japanese display name falls back to ascii email local part for slug",
			userDisplayName: "田中太郎",
			userEmail:       "tanaka@example.com",
			fallback:        "Personal Team",
			want:            "田中太郎's Team",
			wantSlugPrefix:  "tanaka-",
		},
		{
			name:            "cjk display name with non-ascii email falls back to personal-team slug",
			userDisplayName: "张三",
			userEmail:       "用户@example.com",
			fallback:        "Personal Team",
			want:            "张三's Team",
			wantSlugPrefix:  "personal-team-",
		},
		{
			name:            "cjk display name with non-ascii email and non-ascii fallback avoids s-team slug",
			userDisplayName: "张三",
			userEmail:       "用户@example.com",
			fallback:        "个人团队",
			want:            "张三's Team",
			wantSlugPrefix:  "personal-team-",
		},
		{
			name:            "114-rune ascii display name capped to 120 runes total",
			userDisplayName: strings.Repeat("a", 114),
			userEmail:       "a@example.com",
			fallback:        "Personal Team",
			want:            strings.Repeat("a", 113) + "'s Team",
			wantSlugPrefix:  strings.Repeat("a", 40) + "-",
		},
		{
			name:            "max length ascii display name capped to 120 runes",
			userDisplayName: strings.Repeat("a", 255),
			userEmail:       "a@example.com",
			fallback:        "Personal Team",
			want:            strings.Repeat("a", 113) + "'s Team",
			wantSlugPrefix:  strings.Repeat("a", 40) + "-",
		},
		{
			name:            "max length cjk display name truncated on utf8 byte boundary",
			userDisplayName: strings.Repeat("张", 85), // 255 bytes -> 82 runes (246 bytes) + 7 bytes = 253 bytes
			userEmail:       "z@example.com",
			fallback:        "Personal Team",
			want:            strings.Repeat("张", 82) + "'s Team",
			wantSlugPrefix:  "z-",
		},
		{
			name:            "mixed ascii and cjk hits exact 255 byte cap",
			userDisplayName: "ab" + strings.Repeat("张", 85), // 2 + 82*3 = 248 bytes + 7 bytes = 255 bytes
			userEmail:       "z@example.com",
			fallback:        "Personal Team",
			want:            "ab" + strings.Repeat("张", 82) + "'s Team",
			wantSlugPrefix:  "ab-s-team-",
		},
		{
			name:            "4-byte emoji display name truncated cleanly and uses email slug",
			userDisplayName: strings.Repeat("🚀", 64), // 256 bytes -> 62 emojis (248 bytes) + 7 bytes = 255 bytes
			userEmail:       "rocket@example.com",
			fallback:        "Personal Team",
			want:            strings.Repeat("🚀", 62) + "'s Team",
			wantSlugPrefix:  "rocket-",
		},
		{
			name:            "trailing spaces before rune truncation cut are trimmed",
			userDisplayName: strings.Repeat("a", 110) + "          tail",
			userEmail:       "a@example.com",
			fallback:        "Personal Team",
			want:            strings.Repeat("a", 110) + "'s Team",
			wantSlugPrefix:  strings.Repeat("a", 40) + "-",
		},
		{
			name:            "blank display name falls back to email local part",
			userDisplayName: "   ",
			userEmail:       "alex.chen+work@example.com",
			fallback:        "Personal Team",
			want:            "alex.chen+work's Team",
			wantSlugPrefix:  "alex-chen-works-team-",
		},
		{
			name:            "blank display name with non-ascii email avoids s-team slug",
			userDisplayName: "",
			userEmail:       "用户@example.com",
			fallback:        "Personal Team",
			want:            "用户's Team",
			wantSlugPrefix:  "personal-team-",
		},
		{
			name:            "bidi override in display name falls back to email local part",
			userDisplayName: "Acme\u202e(spoof)",
			userEmail:       "alice@example.com",
			fallback:        "Personal Team",
			want:            "alice's Team",
			wantSlugPrefix:  "alices-team-",
		},
		{
			name:            "zero-width space only display name falls back to email local part",
			userDisplayName: "\u200b",
			userEmail:       "bob@example.com",
			fallback:        "Personal Team",
			want:            "bob's Team",
			wantSlugPrefix:  "bobs-team-",
		},
		{
			name:            "compound zwj emoji display name is preserved",
			userDisplayName: "Team 👨‍👩‍👧‍👦",
			userEmail:       "family@example.com",
			fallback:        "Personal Team",
			want:            "Team 👨‍👩‍👧‍👦's Team",
			wantSlugPrefix:  "team-s-team-",
		},
		{
			name:            "control char in display name falls back to email local part",
			userDisplayName: "Alice\nBad",
			userEmail:       "alice@example.com",
			fallback:        "Personal Team",
			want:            "alice's Team",
			wantSlugPrefix:  "alices-team-",
		},
		{
			name:            "invalid utf8 in display name falls back to email local part",
			userDisplayName: "\xff\xfe",
			userEmail:       "bob@example.com",
			fallback:        "Personal Team",
			want:            "bob's Team",
			wantSlugPrefix:  "bobs-team-",
		},
		{
			name:            "oversized email local part capped to 120 runes",
			userDisplayName: "",
			userEmail:       strings.Repeat("m", 250) + "@example.com",
			fallback:        "Personal Team",
			want:            strings.Repeat("m", 113) + "'s Team",
			wantSlugPrefix:  strings.Repeat("m", 40) + "-",
		},
		{
			name:            "missing at-sign falls back to custom fallback",
			userDisplayName: "",
			userEmail:       "not-an-email",
			fallback:        "Workspace",
			want:            "Workspace",
			wantSlugPrefix:  "workspace-",
		},
		{
			name:            "empty local part falls back to configured fallback",
			userDisplayName: "",
			userEmail:       "@example.com",
			fallback:        "Personal Team",
			want:            "Personal Team",
			wantSlugPrefix:  "personal-team-",
		},
		{
			name:            "missing domain falls back to configured fallback",
			userDisplayName: "",
			userEmail:       "alice@",
			fallback:        "Personal Team",
			want:            "Personal Team",
			wantSlugPrefix:  "personal-team-",
		},
		{
			name:            "whitespace in email falls back to configured fallback",
			userDisplayName: "",
			userEmail:       "bad email@example.com",
			fallback:        "Personal Team",
			want:            "Personal Team",
			wantSlugPrefix:  "personal-team-",
		},
		{
			name:            "control char in email local part falls back to configured fallback",
			userDisplayName: "",
			userEmail:       "bad\x00user@example.com",
			fallback:        "Personal Team",
			want:            "Personal Team",
			wantSlugPrefix:  "personal-team-",
		},
		{
			name:            "empty or invalid fallback uses Personal Team",
			userDisplayName: "",
			userEmail:       "",
			fallback:        "Bad\nFallback",
			want:            "Personal Team",
			wantSlugPrefix:  "personal-team-",
		},
		{
			name:            "oversized ascii fallback capped to 120 runes",
			userDisplayName: "",
			userEmail:       "",
			fallback:        strings.Repeat("w", 150),
			want:            strings.Repeat("w", 120),
			wantSlugPrefix:  strings.Repeat("w", 40) + "-",
		},
		{
			name:            "oversized cjk fallback is bounded cleanly on utf8 byte boundary",
			userDisplayName: "",
			userEmail:       "",
			fallback:        strings.Repeat("团", 90), // 270 bytes -> 85 runes = 255 bytes
			want:            strings.Repeat("团", 85),
			wantSlugPrefix:  "personal-team-",
		},
	}

	suffixPattern := regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{6}$`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := domain.DerivePersonalTenantDisplayName(tc.userDisplayName, tc.userEmail, tc.fallback)
			if got != tc.want {
				t.Fatalf("DerivePersonalTenantDisplayName(%q, %q, %q) = %q (len=%d runes=%d), want %q (len=%d runes=%d)",
					tc.userDisplayName, tc.userEmail, tc.fallback, got, len(got), utf8.RuneCountInString(got),
					tc.want, len(tc.want), utf8.RuneCountInString(tc.want))
			}
			if !utf8.ValidString(got) || len(got) == 0 || len(got) > 255 || utf8.RuneCountInString(got) > 120 || strings.ContainsFunc(got, unicode.IsControl) {
				t.Fatalf("derived display name violates invariants: %q (len=%d runes=%d validUTF8=%v)",
					got, len(got), utf8.RuneCountInString(got), utf8.ValidString(got))
			}
			if validated, valErr := domain.ValidateDisplayName(got, "display_name"); valErr != nil || validated != got {
				t.Fatalf("ValidateDisplayName(%q) = (%q, %v)", got, validated, valErr)
			}
			slug, slugErr := domain.GeneratePersonalTenantSlug(tc.userDisplayName, tc.userEmail, tc.fallback)
			if slugErr != nil {
				t.Fatalf("GeneratePersonalTenantSlug error: %v", slugErr)
			}
			if strings.HasPrefix(slug, "s-team-") {
				t.Fatalf("GeneratePersonalTenantSlug produced orphaned s-team slug: %q", slug)
			}
			if !strings.HasPrefix(slug, tc.wantSlugPrefix) {
				t.Fatalf("GeneratePersonalTenantSlug = %q, want prefix %q", slug, tc.wantSlugPrefix)
			}
			suffix := strings.TrimPrefix(slug, tc.wantSlugPrefix)
			if !suffixPattern.MatchString(suffix) {
				t.Fatalf("GeneratePersonalTenantSlug suffix %q did not match Crockford Base32 pattern (slug=%q)", suffix, slug)
			}
			tenant, _, tenantErr := domain.NewTenant(public.NewTenantID(), slug, got, founder, now)
			if tenantErr != nil {
				t.Fatalf("NewTenant(slug=%q, displayName=%q) error: %v", slug, got, tenantErr)
			}
			if tenant.Record.DisplayName != got || tenant.Record.Slug != slug {
				t.Fatalf("unexpected tenant record: %+v", tenant.Record)
			}
		})
	}
}

func TestValidateDisplayNameSecurityAndBounds(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "trims surrounding whitespace", input: "  Acme Labs  ", want: "Acme Labs"},
		{name: "exact 120 ascii runes", input: strings.Repeat("a", 120), want: strings.Repeat("a", 120)},
		{name: "exact 85 cjk runes (255 bytes)", input: strings.Repeat("团", 85), want: strings.Repeat("团", 85)},
		{name: "compound zwj family emoji", input: "Team 👨‍👩‍👧‍👦", want: "Team 👨‍👩‍👧‍👦"},
		{name: "variation selector emoji", input: "Memoh ❤️", want: "Memoh ❤️"},
		{name: "zwj plus variation selector emoji", input: "Pride 🏳️‍🌈", want: "Pride 🏳️‍🌈"},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := domain.ValidateDisplayName(tc.input, "display_name")
			if err != nil || got != tc.want {
				t.Fatalf("ValidateDisplayName(%q) = (%q, %v), want (%q, nil)", tc.input, got, err, tc.want)
			}
		})
	}

	invalidCharCases := []struct {
		name  string
		input string
	}{
		{name: "invalid utf8", input: "Acme\xffLabs"},
		{name: "c0 control newline", input: "Acme\nLabs"},
		{name: "c0 nul", input: "Acme\x00Labs"},
		{name: "c1 control", input: "Acme\u0085Labs"},
		{name: "line separator Zl", input: "Acme\u2028Labs"},
		{name: "paragraph separator Zp", input: "Acme\u2029Labs"},
		{name: "bidi RLO override", input: "Acme\u202e(@fake)"},
		{name: "bidi LRO override", input: "Acme\u202dLabs"},
		{name: "bidi LRE embed", input: "Acme\u202aLabs"},
		{name: "bidi RLE embed", input: "Acme\u202bLabs"},
		{name: "bidi PDF pop", input: "Acme\u202cLabs"},
		{name: "bidi LRI isolate", input: "Acme\u2066Labs"},
		{name: "bidi RLI isolate", input: "Acme\u2067Labs"},
		{name: "bidi FSI isolate", input: "Acme\u2068Labs"},
		{name: "bidi PDI isolate", input: "Acme\u2069Labs"},
		{name: "bidi LRM mark", input: "Acme\u200eLabs"},
		{name: "bidi RLM mark", input: "Acme\u200fLabs"},
		{name: "bidi ALM mark", input: "Acme\u061cLabs"},
		{name: "zero width space only", input: "\u200b"},
		{name: "embedded zero width space", input: "Acme\u200bLabs"},
		{name: "zero width non-joiner", input: "Acme\u200cLabs"},
		{name: "word joiner", input: "Acme\u2060Labs"},
		{name: "byte order mark", input: "\ufeffAcme"},
		{name: "soft hyphen", input: "Ac\u00adme"},
		{name: "combining grapheme joiner", input: "Ac\u034fme"},
		{name: "invisible tag char", input: "Acme\U000E0061"},
		{name: "bare zwj only", input: "\u200d"},
		{name: "whitespace plus zwj and vs16 only", input: " \u200d\ufe0f "},
		{name: "braille pattern blank only", input: "\u2800"},
		{name: "hangul filler only", input: "\u3164"},
	}
	for _, tc := range invalidCharCases {
		t.Run("invalid_chars/"+tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := domain.ValidateDisplayName(tc.input, "display_name")
			_ = apperrtest.RequireViolation(t, err, "display_name", apperr.ViolationInvalidCharacters)
		})
	}

	t.Run("exceeds_120_runes", func(t *testing.T) {
		t.Parallel()
		_, err := domain.ValidateDisplayName(strings.Repeat("a", 121), "display_name")
		_ = apperrtest.RequireViolationWithParam(t, err, "display_name", apperr.ViolationMaxLength, "max", "120")
	})

	t.Run("exceeds_255_utf8_bytes_within_120_runes", func(t *testing.T) {
		t.Parallel()
		// 90 CJK runes = 270 UTF-8 bytes (> 255 bytes while <= 120 runes).
		_, err := domain.ValidateDisplayName(strings.Repeat("团", 90), "display_name")
		_ = apperrtest.RequireViolationWithParam(t, err, "display_name", apperr.ViolationMaxLength, "max_bytes", "255")
	})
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
