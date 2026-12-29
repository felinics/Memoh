package integration_test

import (
	"bytes"
	"context"
	"image/color"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func TestTenantAvatarRBACOverwriteRollbackAndPurgeCleanupPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t, withAvatars(), withRateSettings(shared.RateLimitSettings{AuthAction: 20}))
	now := h.currentNow()

	owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner@example.com", "owner@example.com" })
	admin := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "admin@example.com", "admin@example.com" })
	member := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "member@example.com", "member@example.com" })
	tenantRec := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "acme"; tm.DisplayName = "Acme" })
	tid := tenantRec.ID
	h.seedMember(tid, owner.ID, public.RoleOwner, now)
	h.seedMember(tid, admin.ID, public.RoleAdmin, now)
	h.seedMember(tid, member.ID, public.RoleMember, now)

	samplePNG := iamtest.SamplePNG(48, 48, color.RGBA{R: 15, G: 100, B: 200, A: 255})
	samplePNG2 := iamtest.SamplePNG(48, 48, color.RGBA{R: 200, G: 50, B: 50, A: 255})

	// 1. MEMBER cannot upload or delete, zero S3 puts occur, and unauthorized attempts don't burn tenant rate quota.
	for range 25 {
		_, memErr := h.tenantSvc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{TenantID: tid, ActorID: member.ID, ImageData: samplePNG})
		_ = apperrtest.RequireCode(t, memErr, public.CodeTenantForbidden)
		_, memErr = h.tenantSvc.DeleteTenantAvatar(t.Context(), public.TenantActor{TenantID: tid, ActorID: member.ID})
		_ = apperrtest.RequireCode(t, memErr, public.CodeTenantForbidden)
	}
	if len(h.avatars.Puts()) != 0 {
		t.Fatalf("MEMBER must not write to S3, got puts=%v", h.avatars.Puts())
	}

	// 2. OWNER uploads first avatar; ADMIN overwrites -> old key stays readable during grace window and delayed delete job is enqueued.
	up1, err := h.tenantSvc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{
		TenantID: tid, ActorID: owner.ID, ImageData: samplePNG, ContentType: "image/png",
	})
	okResult(t, err)
	key1 := up1.AvatarObjectKey
	if !strings.HasPrefix(key1, "tenants/"+tid.String()+"/") || !h.avatars.Has(key1) {
		t.Fatalf("unexpected tenant avatar key %q", key1)
	}

	up2, err := h.tenantSvc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{
		TenantID: tid, ActorID: admin.ID, ImageData: samplePNG2,
	})
	okResult(t, err)
	key2 := up2.AvatarObjectKey
	if key2 == key1 || !h.avatars.Has(key2) || !h.avatars.Has(key1) {
		t.Fatalf("ADMIN overwrite must store %q while keeping %q readable during grace window", key2, key1)
	}
	replaceJob, ok := h.enqueuedAvatarDeleteJob(key1)
	if !ok || replaceJob.Opts == nil || !replaceJob.Opts.ScheduledAt.Equal(now.Add(shared.AvatarReplaceDeleteDelay)) {
		t.Fatalf("expected delayed delete job for %q at %v, got ok=%v opts=%+v", key1, now.Add(shared.AvatarReplaceDeleteDelay), ok, replaceJob.Opts)
	}

	// 3. Post-S3 PG tx failure via ctx cancel in SetAfterPutFunc cleans up new blob without removing key1 (grace) or key2 (active).
	failCtx, cancel := context.WithCancel(t.Context())
	h.avatars.SetAfterPutFunc(func(string) { cancel() })
	_, failErr := h.tenantSvc.UploadTenantAvatar(failCtx, public.UploadTenantAvatarInput{
		TenantID: tid, ActorID: owner.ID, ImageData: samplePNG,
	})
	h.avatars.SetAfterPutFunc(nil)
	if failErr == nil {
		t.Fatal("expected canceled PG tx to abort UploadTenantAvatar")
	}
	if keys := h.avatars.Keys(); len(keys) != 2 || !h.avatars.Has(key1) || !h.avatars.Has(key2) {
		t.Fatalf("expected zero orphan tenant avatar objects after DB failure (only grace %q and active %q), got %v", key1, key2, keys)
	}

	// 4. ADMIN deletes tenant avatar immediately (both best-effort delete and immediate durable job).
	cleared, err := h.tenantSvc.DeleteTenantAvatar(t.Context(), public.TenantActor{TenantID: tid, ActorID: admin.ID})
	if err != nil || cleared.AvatarObjectKey != "" || h.avatars.Has(key2) {
		t.Fatalf("DeleteTenantAvatar failed: %+v err=%v", cleared, err)
	}
	delJob2, ok := h.enqueuedAvatarDeleteJob(key2)
	if !ok || (delJob2.Opts != nil && !delJob2.Opts.ScheduledAt.IsZero()) {
		t.Fatalf("expected immediate delete job for %q, got ok=%v opts=%+v", key2, ok, delJob2.Opts)
	}

	// 5. PurgeExpiredTenant removes tenant avatar immediately post-commit and enqueues immediate durable delete job.
	up3, err := h.tenantSvc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{TenantID: tid, ActorID: owner.ID, ImageData: samplePNG})
	okResult(t, err)
	key3 := up3.AvatarObjectKey
	tenantRec.Status = public.TenantPendingDeletion
	tenantRec.DeleteAfter = new(now.Add(-time.Minute))
	tenantRec.AvatarObjectKey = key3
	h.updateTenantRow(tenantRec)

	okResult(t, h.tenantSvc.PurgeExpiredTenant(t.Context(), tid))
	if h.avatars.Has(key3) {
		t.Fatalf("expected PurgeExpiredTenant to delete %q immediately", key3)
	}
	delJob3, ok := h.enqueuedAvatarDeleteJob(key3)
	if !ok || (delJob3.Opts != nil && !delJob3.Opts.ScheduledAt.IsZero()) {
		t.Fatalf("expected immediate delete job for %q, got ok=%v opts=%+v", key3, ok, delJob3.Opts)
	}
	purged := h.getTenant(tid)
	if purged.Status != public.TenantDeleted || purged.AvatarObjectKey != "" {
		t.Fatalf("expected DELETED tenant with empty avatar_object_key, got %+v", purged)
	}

	// 6. Executing queued delete jobs reclaims the delayed replacement object key1 cleanly.
	h.drainAvatarDeleteJobs()
	if len(h.avatars.Keys()) != 0 {
		t.Fatalf("expected all tenant avatar objects reclaimed after draining delete jobs, got %v", h.avatars.Keys())
	}
}

func TestTenantSingleTenantPolicyGuardsAndManualInviteAcceptPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) {
		s.TenancyMode = public.TenancyModeSingle
	}))
	now := h.currentNow()
	owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner@example.com", "owner@example.com" })
	invitee := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "invitee@example.com", "invitee@example.com" })
	joiner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "joiner@example.com", "joiner@example.com" })
	defaultTenant := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "default"; tm.DisplayName = "Memoh" })
	h.seedMember(defaultTenant.ID, owner.ID, public.RoleOwner, now)
	ownerSess, _ := h.seedSession(owner.ID)

	ctx := t.Context()
	ownerCtx := authctx.WithContext(ctx, authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
		ActorID: owner.ID.UUID(), TenantID: defaultTenant.ID.UUID(),
		SessionID: public.FormatSessionID(ownerSess.ID), Permissions: public.PermissionsForRole(public.RoleOwner),
	})

	// 1. UpdateTenant allows renaming display_name and idempotent same-slug, rejects slug change without mutating row.
	renamed, err := h.tenantSvc.UpdateTenant(ownerCtx, public.UpdateTenantInput{
		TenantID: defaultTenant.ID, ActorID: owner.ID, DisplayName: new("Acme Self-Hosted"),
	})
	if err != nil || renamed.DisplayName != "Acme Self-Hosted" || renamed.Slug != "default" {
		t.Fatalf("UpdateTenant(rename) = (%+v, %v)", renamed, err)
	}
	sameSlug, err := h.tenantSvc.UpdateTenant(ownerCtx, public.UpdateTenantInput{
		TenantID: defaultTenant.ID, ActorID: owner.ID, DisplayName: new("Acme Lab"), Slug: new("  DEFAULT  "),
	})
	if err != nil || sameSlug.DisplayName != "Acme Lab" || sameSlug.Slug != "default" {
		t.Fatalf("UpdateTenant(same slug) = (%+v, %v)", sameSlug, err)
	}
	_, err = h.tenantSvc.UpdateTenant(ownerCtx, public.UpdateTenantInput{
		TenantID: defaultTenant.ID, ActorID: owner.ID, DisplayName: new("Should Not Persist"), Slug: new("custom-slug"),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)
	if stored := h.getTenant(defaultTenant.ID); stored.DisplayName != "Acme Lab" || stored.Slug != "default" {
		t.Fatalf("rejected slug change mutated tenant: %+v", stored)
	}

	// 2. Manual link invitation issuance, preview, and acceptance join the default tenant cleanly.
	issued, err := h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{
		TenantID: defaultTenant.ID, ActorID: owner.ID, Email: invitee.Email, Role: public.RoleMember,
	})
	if err != nil || issued.DeliveryMode != public.InvitationDeliveryModeManualLink {
		t.Fatalf("CreateInvitation(manual) = (%+v, %v)", issued, err)
	}
	rawToken, ok := strings.CutPrefix(issued.ManualInvitePath, h.settings.TenantInvitePathPrefixOrDefault())
	if !ok || rawToken == "" {
		t.Fatalf("unexpected ManualInvitePath = %q", issued.ManualInvitePath)
	}
	preview, err := h.tenantSvc.InspectTenantInvitation(ctx, public.InspectTenantInvitationInput{Token: rawToken, ClientIP: "198.51.100.1"})
	if err != nil || preview.TenantSlug != "default" || preview.Status != public.TenantInvitationPending {
		t.Fatalf("InspectTenantInvitation(manual) = (%+v, %v)", preview, err)
	}
	joined, err := h.tenantSvc.AcceptTenantInvitation(ctx, public.RespondTenantInvitationInput{UserID: invitee.ID, Token: rawToken})
	if err != nil || joined.Tenant.ID != defaultTenant.ID || joined.Member.Role != public.RoleMember {
		t.Fatalf("AcceptTenantInvitation(manual) = (%+v, %v)", joined, err)
	}

	// Non-admin member cannot rename or probe slug changes (permission check runs first).
	memberCtx := authctx.WithContext(ctx, authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
		ActorID: invitee.ID.UUID(), TenantID: defaultTenant.ID.UUID(), Permissions: public.PermissionsForRole(public.RoleMember),
	})
	_, err = h.tenantSvc.UpdateTenant(memberCtx, public.UpdateTenantInput{
		TenantID: defaultTenant.ID, ActorID: invitee.ID, Slug: new("custom-slug"),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	// 3. AddMemberToExistingTenantTx enrolls user as MEMBER and is idempotent on repeat calls.
	var added public.Membership
	okResult(t, h.appPool.WithinTenantTx(ctx, defaultTenant.ID.UUID(), nil, func(txCtx context.Context, tenantTx db.Tx) error {
		var addErr error
		added, addErr = h.tenantSvc.AddMemberToExistingTenantTx(txCtx, tenantTx, defaultTenant.ID, joiner.ID, public.RoleMember, now)
		if addErr != nil {
			return addErr
		}
		_, addErr = h.tenantSvc.AddMemberToExistingTenantTx(txCtx, tenantTx, defaultTenant.ID, joiner.ID, public.RoleMember, now)
		return addErr
	}))
	if added.Tenant.ID != defaultTenant.ID || added.Member.UserID != joiner.ID || added.Member.Role != public.RoleMember {
		t.Fatalf("unexpected AddMemberToExistingTenantTx membership: %+v", added)
	}
}

func TestTenantSPIMiddlewarePATScopePaginationBatchReadAndQuotaPG(t *testing.T) {
	t.Parallel()

	var (
		createScopeSeen      bool
		createOwnedTenantIDs []public.TenantID
		transferScopeSeen    bool
		transferToOwnerIDs   []public.TenantID
		deleteReaderSeen     bool
	)
	mw := iamspi.TenantAdmissionMiddlewares{
		CreateTenant: []iamspi.CreateTenantMiddleware{
			func(ctx context.Context, scope db.ScopedReader, _ public.UserID, ownedTenantIDs []public.TenantID, next func(context.Context) error) error {
				createScopeSeen = scope != nil
				createOwnedTenantIDs = slices.Clone(ownedTenantIDs)
				return next(ctx)
			},
		},
		TransferOwnership: []iamspi.TransferOwnershipMiddleware{
			func(ctx context.Context, scope db.ScopedReader, _ public.TenantID, _, _ public.UserID, toOwnerTenantIDs []public.TenantID, next func(context.Context) error) error {
				transferScopeSeen = scope != nil
				transferToOwnerIDs = slices.Clone(toOwnerTenantIDs)
				return next(ctx)
			},
		},
		DeleteTenant: []iamspi.DeleteTenantMiddleware{
			func(ctx context.Context, r db.Reader, _ public.TenantID, _ public.UserID, next func(context.Context) error) error {
				deleteReaderSeen = r != nil
				return next(ctx)
			},
		},
	}

	h := newIAMServiceHarness(t, withMailer(), withTenantMiddlewares(mw))
	now := h.currentNow()
	owner := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "owner@example.com", "owner@example.com", "Owner"
	})
	member := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "member@example.com", "member@example.com", "Member"
	})

	created, err := h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: owner.ID, Slug: "alpha-tenant", DisplayName: "Alpha Tenant"})
	okResult(t, err)
	if !createScopeSeen || len(createOwnedTenantIDs) != 0 {
		t.Fatalf("CreateTenantMiddleware seen=%v ids=%v", createScopeSeen, createOwnedTenantIDs)
	}
	h.seedMember(created.Tenant.ID, member.ID, public.RoleAdmin, now.Add(time.Minute))

	// Machine PAT held by OWNER without PermInvitationManage rejected on CreateInvitation.
	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialPAT,
		ActorID: owner.ID.UUID(), TenantID: created.Tenant.ID.UUID(), Permissions: []authctx.Permission{public.PermTenantRead},
	})
	_, err = h.tenantSvc.CreateInvitation(patCtx, public.CreateTenantInvitationInput{
		TenantID: created.Tenant.ID, ActorID: owner.ID, Email: "newbie@example.com", Role: public.RoleMember,
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindPermissionDenied)

	// Bidirectional pagination on ListTenantMembers.
	page1, err := h.tenantSvc.ListTenantMembers(t.Context(), public.ListTenantMembersInput{TenantID: created.Tenant.ID, ActorID: owner.ID, PageSize: 1})
	if err != nil || len(page1.Items) != 1 || page1.NextPageToken == "" || page1.PrevPageToken != "" {
		t.Fatalf("ListTenantMembers page1 = (%+v, %v)", page1, err)
	}
	page2, err := h.tenantSvc.ListTenantMembers(t.Context(), public.ListTenantMembersInput{TenantID: created.Tenant.ID, ActorID: owner.ID, PageSize: 1, PageToken: page1.NextPageToken})
	if err != nil || len(page2.Items) != 1 || page2.NextPageToken != "" || page2.PrevPageToken == "" {
		t.Fatalf("ListTenantMembers page2 = (%+v, %v)", page2, err)
	}
	back1, err := h.tenantSvc.ListTenantMembers(t.Context(), public.ListTenantMembersInput{TenantID: created.Tenant.ID, ActorID: owner.ID, PageSize: 1, PageToken: page2.PrevPageToken})
	if err != nil || len(back1.Items) != 1 || back1.Items[0].UserID != page1.Items[0].UserID || back1.PrevPageToken != "" || back1.NextPageToken == "" {
		t.Fatalf("ListTenantMembers prev->page1 = (%+v, %v)", back1, err)
	}
	_, err = h.tenantSvc.ListTenantMembers(t.Context(), public.ListTenantMembersInput{TenantID: created.Tenant.ID, ActorID: owner.ID, PageToken: "not-a-valid-cursor"})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)

	// Batch ListTenantsByIDsGlobal deduplicates and drops zero IDs.
	batch, err := h.tenantSvc.ListTenantsByIDsGlobal(t.Context(), []public.TenantID{created.Tenant.ID, {}, created.Tenant.ID})
	if err != nil || len(batch) != 1 || batch[created.Tenant.ID].Slug != "alpha-tenant" {
		t.Fatalf("ListTenantsByIDsGlobal = (%+v, %v)", batch, err)
	}

	// Customer session with empty SessionID fails closed on step-up actions.
	emptySessCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
		ActorID: owner.ID.UUID(), TenantID: created.Tenant.ID.UUID(), Permissions: public.PermissionsForRole(public.RoleOwner),
	})
	_, emptyErr := h.tenantSvc.TransferOwnership(emptySessCtx, public.TenantMemberInput{TenantID: created.Tenant.ID, ActorID: owner.ID, UserID: member.ID})
	_ = apperrtest.RequireCode(t, emptyErr, public.CodeTenantForbidden)
	_, emptyErr = h.tenantSvc.ScheduleTenantDeletion(emptySessCtx, public.TenantActor{TenantID: created.Tenant.ID, ActorID: owner.ID})
	_ = apperrtest.RequireCode(t, emptyErr, public.CodeTenantForbidden)

	// TransferOwnership + ScheduleTenantDeletion + ListMyTenants(PENDING_DELETION) + second CreateTenant ownedTenantIDs.
	_, err = h.tenantSvc.TransferOwnership(t.Context(), public.TenantMemberInput{TenantID: created.Tenant.ID, ActorID: owner.ID, UserID: member.ID})
	okResult(t, err)
	if !transferScopeSeen || len(transferToOwnerIDs) != 0 {
		t.Fatalf("TransferOwnershipMiddleware seen=%v ids=%v", transferScopeSeen, transferToOwnerIDs)
	}
	_, err = h.tenantSvc.ScheduleTenantDeletion(t.Context(), public.TenantActor{TenantID: created.Tenant.ID, ActorID: member.ID})
	okResult(t, err)
	if !deleteReaderSeen {
		t.Fatal("expected DeleteTenantMiddleware reader")
	}
	pending, err := h.tenantSvc.ListMyTenants(t.Context(), public.ListMyTenantsInput{ActorID: member.ID, Statuses: []public.TenantStatus{public.TenantPendingDeletion}})
	if err != nil || len(pending.Items) != 1 || pending.Items[0].Tenant.Status != public.TenantPendingDeletion {
		t.Fatalf("ListMyTenants(PENDING_DELETION) = (%+v, %v)", pending, err)
	}
	_, err = h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: member.ID, Slug: "beta-tenant", DisplayName: "Beta Tenant"})
	okResult(t, err)
	if len(createOwnedTenantIDs) != 1 || createOwnedTenantIDs[0] != created.Tenant.ID {
		t.Fatalf("expected CreateTenantMiddleware ownedTenantIDs=[%s], got %v", created.Tenant.ID, createOwnedTenantIDs)
	}

	// TransferOwnership enforces MaxTenantsPerUser quota.
	hQuota := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) { s.MaxTenantsPerUser = 1 }))
	ownerA := hQuota.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner-a@example.com", "owner-a@example.com" })
	ownerB := hQuota.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner-b@example.com", "owner-b@example.com" })
	tenantA, err := hQuota.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: ownerA.ID, Slug: "quota-tenant-a", DisplayName: "Quota A"})
	okResult(t, err)
	_, err = hQuota.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: ownerB.ID, Slug: "quota-tenant-b", DisplayName: "Quota B"})
	okResult(t, err)
	hQuota.seedMember(tenantA.Tenant.ID, ownerB.ID, public.RoleAdmin, hQuota.currentNow())
	_, err = hQuota.tenantSvc.TransferOwnership(t.Context(), public.TenantMemberInput{TenantID: tenantA.Tenant.ID, ActorID: ownerA.ID, UserID: ownerB.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)
	if hQuota.memberRole(tenantA.Tenant.ID, ownerA.ID) != public.RoleOwner || hQuota.memberRole(tenantA.Tenant.ID, ownerB.ID) != public.RoleAdmin {
		t.Fatal("roles mutated on rejected quota TransferOwnership")
	}
}

func TestTenantInvitationsPolicyAuditGuardsAndManualLinkPG(t *testing.T) {
	t.Parallel()

	t.Run("dedup_resend_registered_locale_manual_link_and_negative_limit", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withMailer(), withSettings(func(s *shared.CustomerSettings) {
			s.InvitationTTL = 24 * time.Hour
		}))
		now := h.currentNow()
		owner := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized, u.DisplayName = "owner@example.com", "owner@example.com", "Owner"
		})
		registered := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized, u.DisplayName, u.Locale = "registered@example.com", "registered@example.com", "Registered", "ja-JP"
		})
		created, err := h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: owner.ID, Slug: "gamma", DisplayName: "Gamma"})
		okResult(t, err)
		tid := created.Tenant.ID
		ownerSess, _ := h.seedSession(owner.ID, func(s *public.Session) {
			s.ExpiresAt = now.Add(24 * time.Hour)
		})
		ownerCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
			Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
			ActorID: owner.ID.UUID(), TenantID: tid.UUID(), SessionID: public.FormatSessionID(ownerSess.ID), Permissions: public.PermissionsForRole(public.RoleOwner),
		})

		// 1. GetCurrentTenant role for session vs Tenant API key.
		gotT, gotRole, err := h.tenantSvc.GetCurrentTenant(ownerCtx, tid)
		if err != nil || gotT.ID != tid || gotRole != public.RoleOwner {
			t.Fatalf("GetCurrentTenant(session) = (%+v, %q, %v)", gotT, gotRole, err)
		}
		_, apiKeyRole, err := h.tenantSvc.GetCurrentTenant(authctxtest.WithMachine(t.Context(), uuid.Nil(), tid.UUID(), authctx.CredentialTenantAPIKey, public.PermTenantRead), tid)
		if err != nil || apiKeyRole != "" {
			t.Fatalf("GetCurrentTenant(api_key) role = %q err=%v", apiKeyRole, err)
		}

		// 2. Duplicate PENDING invite returns Conflict; Resend rotates digest & extends expiry.
		issued1, err := h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: "Guest@Example.com", Role: public.RoleMember})
		if err != nil || issued1.DeliveryMode != public.InvitationDeliveryModeEmail || issued1.ManualInvitePath != "" {
			t.Fatalf("CreateInvitation = (%+v, %v)", issued1, err)
		}
		origDigest := h.invitationDigest(issued1.Invitation.ID)
		_, dupErr := h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: "guest@example.com", Role: public.RoleAdmin})
		_ = apperrtest.RequireError(t, dupErr, apperr.KindConflict, public.CodeTenantInvitationAlreadyPending)

		h.advance(2 * time.Hour)
		resentIssued, err := h.tenantSvc.ResendInvitation(ownerCtx, public.ResendTenantInvitationInput{TenantID: tid, ActorID: owner.ID, InvitationID: issued1.Invitation.ID})
		okResult(t, err)
		if !resentIssued.Invitation.ExpiresAt.After(issued1.Invitation.ExpiresAt) || bytes.Equal(origDigest, h.invitationDigest(issued1.Invitation.ID)) {
			t.Fatal("ResendInvitation did not rotate token digest and extend expiry")
		}
		enqueued := h.fakeMailer.TenantInvitations()
		if len(enqueued) != 2 || enqueued[0].DedupKey == enqueued[1].DedupKey || enqueued[0].RecipientUserID != nil || h.enq.InsertTxCalls != 2 {
			t.Fatalf("unexpected invitation mail enqueue state: len=%d insertTx=%d", len(enqueued), h.enq.InsertTxCalls)
		}

		// 3. Registered invitee forwards RecipientUserID + user's locale.
		_, err = h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: "REGISTERED@example.com", Role: public.RoleMember})
		okResult(t, err)
		lastMail := h.fakeMailer.TenantInvitations()[2]
		if lastMail.RecipientUserID == nil || *lastMail.RecipientUserID != registered.ID.UUID() || lastMail.Locale != "ja-JP" {
			t.Fatalf("unexpected registered invitee mail: %+v", lastMail)
		}

		// 4. Revoked invite rejects Resend and allows fresh invite; negative page_size rejected.
		_, err = h.tenantSvc.RevokeInvitation(ownerCtx, public.RevokeTenantInvitationInput{TenantID: tid, ActorID: owner.ID, InvitationID: issued1.Invitation.ID})
		okResult(t, err)
		_, err = h.tenantSvc.ResendInvitation(ownerCtx, public.ResendTenantInvitationInput{TenantID: tid, ActorID: owner.ID, InvitationID: issued1.Invitation.ID})
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTenantInvitationNotPending)
		_, err = h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: "guest@example.com", Role: public.RoleMember})
		okResult(t, err)
		_, err = h.tenantSvc.ListTenantMembers(ownerCtx, public.ListTenantMembersInput{TenantID: tid, ActorID: owner.ID, PageSize: -1})
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)
		_, err = h.tenantSvc.ListInvitations(ownerCtx, public.ListTenantInvitationsInput{TenantID: tid, ActorID: owner.ID, PageSize: -5})
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)

		// 5. Without OutboundMailer wired, CreateInvitation and ResendInvitation emit MANUAL_LINK and rotate digest.
		noMailSvc := tenant.New(tenant.Deps{
			Tx: h.appPool, Store: h.store, Events: h.pub, Jobs: h.enq,
			Sessions: h.sessions, Security: h.security, Rates: h.rates, Policy: h.policy, Clock: h.clock, Settings: h.settings,
		})
		jobsBefore := h.enq.InsertTxCalls
		manual1, err := noMailSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: "nomail-guest@example.com", Role: public.RoleMember})
		if err != nil || manual1.DeliveryMode != public.InvitationDeliveryModeManualLink || manual1.ManualInvitePath == "" {
			t.Fatalf("manual CreateInvitation = (%+v, %v)", manual1, err)
		}
		md1 := h.invitationDigest(manual1.Invitation.ID)
		h.advance(2 * time.Hour)
		manual2, err := noMailSvc.ResendInvitation(ownerCtx, public.ResendTenantInvitationInput{TenantID: tid, ActorID: owner.ID, InvitationID: manual1.Invitation.ID})
		if err != nil || manual2.ManualInvitePath == manual1.ManualInvitePath || bytes.Equal(md1, h.invitationDigest(manual1.Invitation.ID)) || h.enq.InsertTxCalls != jobsBefore {
			t.Fatalf("manual ResendInvitation failed: %+v err=%v", manual2, err)
		}
		_ = now
	})

	t.Run("allow_tenant_invite_signup_policy_and_session_actor_guards", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withAdmissionHook(), withSettings(func(s *shared.CustomerSettings) {
			s.Admission = public.AdmissionPolicy{OpenSignup: false, WaitlistEnabled: false, AllowTenantInviteSignup: false}
		}))
		now := h.currentNow()
		owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner@example.com", "owner@example.com" })
		existing := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "existing@example.com", "existing@example.com" })
		suspended := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "suspended@example.com", "suspended@example.com"
			u.Status = public.UserSuspended
		})
		other := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "other@example.com", "other@example.com" })
		created, err := h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: owner.ID, Slug: "policy-tenant", DisplayName: "Policy Tenant"})
		okResult(t, err)
		tid := created.Tenant.ID

		liveSess, _ := h.seedSession(owner.ID)
		revokedSess, _ := h.seedSession(owner.ID, func(s *public.Session) { s.RevokedAt = new(now.Add(-time.Second)) })
		expiredSess, _ := h.seedSession(owner.ID, func(s *public.Session) { s.CreatedAt = now.Add(-2 * time.Hour); s.ExpiresAt = now.Add(-time.Second) })
		otherSess, _ := h.seedSession(other.ID)
		sessCtx := func(sessionID string) context.Context {
			return authctx.WithContext(t.Context(), authctx.AuthContext{
				Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
				ActorID: owner.ID.UUID(), TenantID: tid.UUID(), SessionID: sessionID, Permissions: public.PermissionsForRole(public.RoleOwner),
			})
		}
		ownerCtx := sessCtx(public.FormatSessionID(liveSess.ID))

		// Policy checks: unregistered & suspended rejected; active registered allowed; runtime override toggles.
		_, err = h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: "brandnew@example.com", Role: public.RoleMember})
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTenantInviteSignupDisabled)
		_, err = h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: suspended.Email, Role: public.RoleMember})
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTenantInviteSignupDisabled)
		issued, err := h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: strings.ToUpper(existing.Email), Role: public.RoleMember})
		okResult(t, err)

		h.admission.SetPolicyOverride(&public.AdmissionPolicy{AllowTenantInviteSignup: true})
		unregIssued, err := h.tenantSvc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: "brandnew@example.com", Role: public.RoleMember})
		okResult(t, err)

		h.admission.SetPolicyOverride(&public.AdmissionPolicy{AllowTenantInviteSignup: false})
		_, err = h.tenantSvc.ResendInvitation(ownerCtx, public.ResendTenantInvitationInput{TenantID: tid, ActorID: owner.ID, InvitationID: unregIssued.Invitation.ID})
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTenantInviteSignupDisabled)
		_, err = h.tenantSvc.ResendInvitation(ownerCtx, public.ResendTenantInvitationInput{TenantID: tid, ActorID: owner.ID, InvitationID: issued.Invitation.ID})
		okResult(t, err)

		// Bad browser sessions fail closed on CreateInvitation & ResendInvitation.
		h.admission.SetPolicyOverride(&public.AdmissionPolicy{AllowTenantInviteSignup: true})
		for _, badSessID := range []string{
			public.FormatSessionID(revokedSess.ID), public.FormatSessionID(expiredSess.ID),
			public.FormatSessionID(otherSess.ID), liveSess.ID.String(), "",
		} {
			ctx := sessCtx(badSessID)
			_, err = h.tenantSvc.CreateInvitation(ctx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: "blocked@example.com", Role: public.RoleMember})
			_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)
			_, err = h.tenantSvc.ResendInvitation(ctx, public.ResendTenantInvitationInput{TenantID: tid, ActorID: owner.ID, InvitationID: issued.Invitation.ID})
			_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)
		}

		// Suspended actor fails closed for session, PAT, and direct callers.
		h.setUserStatus(owner.ID, public.UserSuspended)
		patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
			Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialPAT,
			ActorID: owner.ID.UUID(), TenantID: tid.UUID(), Permissions: public.PermissionsForRole(public.RoleOwner),
		})
		for _, ctx := range []context.Context{ownerCtx, patCtx, t.Context()} {
			_, err = h.tenantSvc.CreateInvitation(ctx, public.CreateTenantInvitationInput{TenantID: tid, ActorID: owner.ID, Email: "after-susp@example.com", Role: public.RoleMember})
			_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)
			_, err = h.tenantSvc.ResendInvitation(ctx, public.ResendTenantInvitationInput{TenantID: tid, ActorID: owner.ID, InvitationID: issued.Invitation.ID})
			_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)
		}
	})

	t.Run("update_tenant_audit_machine_vs_customer", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t)
		owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner@acme.test", "owner@acme.test" })
		created, err := h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: owner.ID, Slug: "delta", DisplayName: "Delta"})
		okResult(t, err)
		tid := created.Tenant.ID

		patID := uuid.NewV7()
		patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
			Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialPAT,
			CredentialID: public.FormatPersonalAccessTokenID(patID), ActorID: owner.ID.UUID(), TenantID: tid.UUID(),
			Permissions: []authctx.Permission{public.PermTenantWrite},
		})
		_, err = h.tenantSvc.UpdateTenant(patCtx, public.UpdateTenantInput{TenantID: tid, ActorID: owner.ID, DisplayName: new("Delta Renamed")})
		okResult(t, err)

		sessCtx := authctxtest.WithCustomer(t.Context(), owner.ID.UUID(), tid.UUID(), public.PermTenantWrite)
		_, err = h.tenantSvc.UpdateTenant(sessCtx, public.UpdateTenantInput{TenantID: tid, ActorID: owner.ID, DisplayName: new("Delta Final")})
		okResult(t, err)

		var audits []public.TenantAuditRecordedV1
		for _, env := range h.pub.Snapshot() {
			if env.Type == public.EventTenantAuditRecordedV1 {
				evt, ok := env.Data.(public.TenantAuditRecordedV1)
				if !ok {
					t.Fatalf("unexpected tenant audit payload type: %T", env.Data)
				}
				audits = append(audits, evt)
			}
		}
		if len(audits) != 2 ||
			audits[0].ActorType != string(authctx.PlaneMachine) || audits[0].ActorID != patID || audits[0].Metadata["owner_user_id"] != owner.ID.String() ||
			audits[1].ActorType != shared.SecurityActorCustomer || audits[1].ActorID != owner.ID.UUID() || audits[1].Metadata["credential_kind"] != nil {
			t.Fatalf("unexpected UpdateTenant audits: %+v", audits)
		}
	})
}

func TestTenantMembershipPredicatesListsPaginationAndAutoSlugRetryPG(t *testing.T) {
	t.Parallel()

	t.Run("is_tenant_member_and_lifecycle_predicates", func(t *testing.T) {
		t.Parallel()
		const extra authctx.Permission = "ext:resource:use"
		contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
			TenantRoles: map[string][]authctx.Permission{string(public.RoleMember): {extra}},
		})
		h := newIAMServiceHarness(t, withPermContributors(contrib))
		now := h.currentNow()

		owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "m-owner@example.com", "m-owner@example.com" })
		coOwner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "m-coowner@example.com", "m-coowner@example.com" })
		admin := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "m-admin@example.com", "m-admin@example.com" })
		member := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "m-member@example.com", "m-member@example.com" })
		suspUser := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "m-susp@example.com", "m-susp@example.com"
			u.Status = public.UserSuspended
		})
		erasedUser := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "m-erased@example.com", "m-erased@example.com"
			u.Status = public.UserDeletedTombstone
		})
		outsider := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "m-out@example.com", "m-out@example.com" })

		activeT := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "active-tm" })
		suspT := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "susp-tm"; tm.SuspendedAt = new(now) })
		pendingT := h.seedTenant(owner.ID, func(tm *public.Tenant) {
			tm.Slug = "del-pending-tm"
			tm.Status = public.TenantPendingDeletion
			tm.DeleteAfter = new(now.Add(7 * 24 * time.Hour))
		})
		activeDeadlineT := h.seedTenant(owner.ID, func(tm *public.Tenant) {
			tm.Slug = "deadline-tm"
			tm.Status = public.TenantActive
			tm.DeleteAfter = new(now.Add(7 * 24 * time.Hour))
		})
		deletedT := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "deleted-tm"; tm.Status = public.TenantDeleted })
		missingT := public.NewTenantID()

		h.seedMember(activeT.ID, owner.ID, public.RoleOwner, now)
		h.seedMember(activeT.ID, coOwner.ID, public.RoleOwner, now)
		h.seedMember(activeT.ID, admin.ID, public.RoleAdmin, now)
		h.seedMember(activeT.ID, member.ID, public.RoleMember, now)
		h.seedMember(activeT.ID, suspUser.ID, public.RoleMember, now)
		h.seedMember(activeT.ID, erasedUser.ID, public.RoleMember, now)
		h.seedMember(suspT.ID, member.ID, public.RoleMember, now)
		h.seedMember(pendingT.ID, owner.ID, public.RoleOwner, now)
		h.seedMember(deletedT.ID, owner.ID, public.RoleOwner, now)

		workerTenantSvc := tenant.New(tenant.Deps{Tx: h.workerPool, Store: h.store})
		all := []public.UserID{owner.ID, member.ID, member.ID, {}, suspUser.ID, erasedUser.ID, outsider.ID}
		for _, poolCase := range []struct {
			role string
			svc  *tenant.Service
		}{
			{"app_tenant", h.tenantSvc},
			{"worker", workerTenantSvc},
		} {
			for _, tc := range []struct {
				name     string
				tenantID public.TenantID
				want     []public.UserID
			}{
				{"active", activeT.ID, []public.UserID{owner.ID, member.ID}},
				{"suspended", suspT.ID, []public.UserID{member.ID}},
				{"pending_deletion", pendingT.ID, nil},
				{"deleted", deletedT.ID, nil},
				{"missing", missingT, nil},
			} {
				got, err := poolCase.svc.FilterActiveTenantMembers(t.Context(), tc.tenantID, all)
				if err != nil || len(got) != len(tc.want) {
					t.Errorf("FilterActiveTenantMembers(%s/%s) = (%v, %v), want %v", poolCase.role, tc.name, got, err, tc.want)
				}
				for _, id := range tc.want {
					if _, ok := got[id]; !ok {
						t.Errorf("FilterActiveTenantMembers(%s/%s) misses %s", poolCase.role, tc.name, id)
					}
				}
			}
		}

		for _, tc := range []struct {
			name        string
			tenantID    public.TenantID
			userID      public.UserID
			wantMember  bool
			required    authctx.Permission
			wantAllowed bool
		}{
			{"owner_active", activeT.ID, owner.ID, true, public.PermTenantDelete, true},
			{"coowner_active", activeT.ID, coOwner.ID, true, public.PermTenantRead, true},
			{"admin_active", activeT.ID, admin.ID, true, public.PermTenantWrite, true},
			{"member_active", activeT.ID, member.ID, true, public.PermTenantRead, true},
			{"member_extension", activeT.ID, member.ID, true, extra, true},
			{"owner_without_extension", activeT.ID, owner.ID, true, extra, false},
			{"member_without_write", activeT.ID, member.ID, true, public.PermTenantWrite, false},
			{"empty_permission", activeT.ID, owner.ID, true, "", false},
			{"suspended_member", activeT.ID, suspUser.ID, false, public.PermTenantRead, false},
			{"outsider", activeT.ID, outsider.ID, false, public.PermTenantRead, false},
			{"missing_tenant", missingT, owner.ID, false, public.PermTenantRead, false},
			{"suspended_tenant", suspT.ID, member.ID, false, public.PermTenantRead, false},
			{"pending_deletion_tenant", pendingT.ID, owner.ID, false, public.PermTenantRead, false},
			{"deleted_tenant", deletedT.ID, owner.ID, false, public.PermTenantRead, false},
		} {
			got, err := h.tenantSvc.IsTenantMember(t.Context(), tc.tenantID, tc.userID)
			if err != nil || got != tc.wantMember {
				t.Errorf("IsTenantMember(%s) = (%v, %v), want (%v, nil)", tc.name, got, err, tc.wantMember)
			}
			actor := public.TenantActor{TenantID: tc.tenantID, ActorID: tc.userID}
			okResult(t, h.appPool.WithinTenantRead(t.Context(), tc.tenantID.UUID(), func(ctx context.Context, r db.Reader) error {
				allowed, readErr := h.tenantSvc.HasMemberPermissionTx(ctx, r, actor, tc.required)
				if allowed != tc.wantAllowed {
					t.Errorf("HasMemberPermissionTx(%s) = %v, want %v", tc.name, allowed, tc.wantAllowed)
				}
				return readErr
			}))
			okResult(t, h.appPool.WithinTenantTx(t.Context(), tc.tenantID.UUID(), nil, func(ctx context.Context, tx db.Tx) error {
				allowed, lockErr := h.tenantSvc.LockMemberForPermissionTx(ctx, tx, actor, tc.required)
				if allowed != tc.wantAllowed {
					t.Errorf("LockMemberForPermissionTx(%s) = %v, want %v", tc.name, allowed, tc.wantAllowed)
				}
				return lockErr
			}))
		}

		for _, tc := range []struct {
			name        string
			tenantID    public.TenantID
			wantActive  bool
			wantDeleted bool
		}{
			{"active", activeT.ID, true, false},
			{"reversibly_suspended", suspT.ID, false, false},
			{"pending_deletion", pendingT.ID, false, true},
			{"active_with_delete_after", activeDeadlineT.ID, false, true},
			{"deleted", deletedT.ID, false, true},
			{"missing", missingT, false, true},
		} {
			okResult(t, h.appPool.WithinTenantTx(t.Context(), tc.tenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
				state, err := h.tenantSvc.GetTenantLifecycleStateTx(txCtx, tx, tc.tenantID)
				if err != nil {
					t.Errorf("GetTenantLifecycleStateTx(%s) error: %v", tc.name, err)
					return nil
				}
				gotActive := state.Found && state.Status == public.TenantActive && !state.Suspended && state.DeleteAfter == nil
				if gotActive != tc.wantActive {
					t.Errorf("GetTenantLifecycleStateTx(%s) active=%v (state=%+v), want %v", tc.name, gotActive, state, tc.wantActive)
				}
				gotDeleted := !state.Found || state.Status == public.TenantPendingDeletion || state.Status == public.TenantDeleted || state.DeleteAfter != nil
				if gotDeleted != tc.wantDeleted {
					t.Errorf("GetTenantLifecycleStateTx(%s) pendingDeletionOrDeleted=%v (state=%+v), want %v", tc.name, gotDeleted, state, tc.wantDeleted)
				}
				return nil
			}))
		}
	})

	t.Run("list_my_tenants_pagination_and_auth_before_cursor", func(t *testing.T) {
		t.Parallel()
		h := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) { s.MaxTenantsPerUser = 10 }))
		owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "pager@example.com", "pager@example.com" })
		other := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "other@example.com", "other@example.com" })
		suspended := h.seedUser(func(u *public.User) {
			u.Email, u.EmailNormalized = "susp@example.com", "susp@example.com"
			u.Status = public.UserSuspended
		})

		created := make([]public.Membership, 0, 3)
		for _, spec := range []struct{ slug, name string }{
			{"tenant-one", "Tenant One"},
			{"tenant-two", "Tenant Two"},
			{"tenant-three", "Tenant Three"},
		} {
			h.advance(time.Minute)
			m, err := h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: owner.ID, Slug: spec.slug, DisplayName: spec.name})
			okResult(t, err)
			created = append(created, m)
		}
		h.advance(time.Minute)
		hidden := h.seedTenant(other.ID, func(tm *public.Tenant) {
			tm.Slug = "hidden-del"
			tm.Status = public.TenantPendingDeletion
			tm.DeleteAfter = new(h.currentNow().Add(24 * time.Hour))
		})
		h.seedMember(hidden.ID, owner.ID, public.RoleMember, h.currentNow())

		p1, err := h.tenantSvc.ListMyTenants(t.Context(), public.ListMyTenantsInput{ActorID: owner.ID, PageSize: 2})
		if err != nil || len(p1.Items) != 2 || p1.NextPageToken == "" || p1.PrevPageToken != "" ||
			p1.Items[0].Tenant.ID != created[0].Tenant.ID || p1.Items[1].Tenant.ID != created[1].Tenant.ID {
			t.Fatalf("ListMyTenants page 1 = (%+v, %v)", p1, err)
		}
		p2, err := h.tenantSvc.ListMyTenants(t.Context(), public.ListMyTenantsInput{ActorID: owner.ID, PageSize: 2, PageToken: p1.NextPageToken})
		if err != nil || len(p2.Items) != 1 || p2.NextPageToken != "" || p2.PrevPageToken == "" || p2.Items[0].Tenant.ID != created[2].Tenant.ID {
			t.Fatalf("ListMyTenants page 2 = (%+v, %v)", p2, err)
		}
		backP1, err := h.tenantSvc.ListMyTenants(t.Context(), public.ListMyTenantsInput{ActorID: owner.ID, PageSize: 2, PageToken: p2.PrevPageToken})
		if err != nil || len(backP1.Items) != 2 || backP1.PrevPageToken != "" || backP1.NextPageToken == "" ||
			backP1.Items[0].Tenant.ID != created[0].Tenant.ID || backP1.Items[1].Tenant.ID != created[1].Tenant.ID {
			t.Fatalf("ListMyTenants prev->page1 = (%+v, %v)", backP1, err)
		}

		// Auth before opening cursor: non-member & suspended user get PermissionDenied rather than InvalidPageToken.
		_, err = h.tenantSvc.ListTenantMembers(t.Context(), public.ListTenantMembersInput{ActorID: owner.ID, PageToken: "tampered"})
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		_, err = h.tenantSvc.ListInvitations(t.Context(), public.ListTenantInvitationsInput{ActorID: owner.ID, PageToken: "tampered"})
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		_, err = h.tenantSvc.ListTenantMembers(t.Context(), public.ListTenantMembersInput{TenantID: created[0].Tenant.ID, ActorID: other.ID, PageToken: "tampered"})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)
		_, err = h.tenantSvc.ListInvitations(t.Context(), public.ListTenantInvitationsInput{TenantID: created[0].Tenant.ID, ActorID: other.ID, PageToken: "tampered"})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)
		_, err = h.tenantSvc.ListMyTenants(t.Context(), public.ListMyTenantsInput{ActorID: suspended.ID, PageToken: "tampered"})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)
	})

	t.Run("create_tenant_auto_slug_and_pg18_unique_collision_retry", func(t *testing.T) {
		t.Parallel()
		var attempt atomic.Int32
		scripted := []string{"retry-co-aaaaaa", "retry-co-bbbbbb", "retry-co-cccccc"}
		var useScripted atomic.Bool
		h := newIAMServiceHarness(t,
			withSettings(func(s *shared.CustomerSettings) { s.MaxTenantsPerUser = 20 }),
			withGenerateSlug(func(displayName string) (string, error) {
				if useScripted.Load() {
					idx := int(attempt.Add(1)) - 1
					if idx < len(scripted) {
						return scripted[idx], nil
					}
				}
				return domain.GenerateTenantSlug(displayName)
			}),
		)
		owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "slug-owner@example.com", "slug-owner@example.com" })

		// Auto-generated slugs from DisplayName (including single-letter & CJK fallback).
		suffixPattern := regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{6}$`)
		for _, spec := range []struct{ displayName, wantPrefix string }{
			{"Acme Labs", "acme-labs-"},
			{"A", "a-"},
			{"\u4e2a\u4eba\u7a7a\u95f4", "tenant-"},
		} {
			created, createErr := h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: owner.ID, DisplayName: spec.displayName})
			okResult(t, createErr)
			suffix := strings.TrimPrefix(created.Tenant.Slug, spec.wantPrefix)
			if !strings.HasPrefix(created.Tenant.Slug, spec.wantPrefix) || !suffixPattern.MatchString(suffix) {
				t.Fatalf("CreateTenant(%q) slug = %q, want %s<6-char-base32>", spec.displayName, created.Tenant.Slug, spec.wantPrefix)
			}
		}

		// Pre-seed two colliding slugs in PG18 so real 23505 drives 2 retries and succeeds on 3rd candidate.
		h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "retry-co-aaaaaa" })
		h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "retry-co-bbbbbb" })
		useScripted.Store(true)
		retried, err := h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: owner.ID, DisplayName: "Retry Co"})
		okResult(t, err)
		if attempt.Load() != 3 || retried.Tenant.Slug != "retry-co-cccccc" {
			t.Fatalf("auto-slug retry = (attempts=%d, slug=%q), want (3, retry-co-cccccc)", attempt.Load(), retried.Tenant.Slug)
		}

		// Explicit taken slug fails with CodeTenantSlugTaken without retrying.
		h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "taken-explicit" })
		_, err = h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: owner.ID, Slug: "taken-explicit", DisplayName: "Explicit Tenant"})
		_ = apperrtest.RequireError(t, err, apperr.KindConflict, public.CodeTenantSlugTaken)
	})
}
