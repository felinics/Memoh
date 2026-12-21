package tenant_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestSingleTenantTenancyPolicyGuardsAndManualInviteAccept(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	enq := &jobstest.FakeEnqueuer{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{
		TenancyMode:         public.TenancyModeSingle,
		SingleTenantName:    "Memoh",
		SingleTenantSlug:    "default",
		TenantDeletionGrace: 7 * 24 * time.Hour,
		InvitationTTL:       7 * 24 * time.Hour,
	}
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 30, PublicPerEmail: 5, AuthAction: 10, Invite: 30,
	})
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	// Nil mailer enables explicit MANUAL_LINK invitations.
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	owner := public.User{
		ID: public.NewUserID(), Email: "owner@example.com", EmailNormalized: "owner@example.com",
		DisplayName: "Owner", Status: public.UserActive, Locale: "en-US", CreatedAt: now, UpdatedAt: now,
	}
	invitee := public.User{
		ID: public.NewUserID(), Email: "invitee@example.com", EmailNormalized: "invitee@example.com",
		DisplayName: "Invitee", Status: public.UserActive, Locale: "en-US", CreatedAt: now, UpdatedAt: now,
	}
	joiner := public.User{
		ID: public.NewUserID(), Email: "joiner@example.com", EmailNormalized: "joiner@example.com",
		DisplayName: "Joiner", Status: public.UserActive, Locale: "en-US", CreatedAt: now, UpdatedAt: now,
	}
	st.Users.Seed(owner, invitee, joiner)

	defaultTenantID := public.NewTenantID()
	st.Tenants.SeedTenant(public.Tenant{
		ID: defaultTenantID, Slug: "default", DisplayName: "Memoh",
		CreatedBy: owner.ID, Status: public.TenantActive, CreatedAt: now, UpdatedAt: now,
	})
	st.Tenants.SeedMember(public.TenantMember{
		TenantID: defaultTenantID, UserID: owner.ID, Role: public.RoleOwner, JoinedAt: now,
	})

	svc := tenant.New(tenant.Deps{
		Tx: tx, Users: st.Users, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants, Invitations: st.Invitations,
		Events: pub, Jobs: enq, Flags: flags.NewStore(nil, nil), Sessions: sessions, Security: security,
		Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})

	ownerSess := iamtest.NewTestSession(owner.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(24 * time.Hour)
	})
	st.Sessions.Seed(ownerSess)

	ctx := t.Context()
	ownerCtx := authctx.WithContext(ctx, authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        owner.ID.UUID(),
		TenantID:       defaultTenantID.UUID(),
		SessionID:      public.FormatSessionID(ownerSess.ID),
		Permissions:    public.PermissionsForRole(public.RoleOwner),
	})

	// 1. All 4 multi-tenant mutations fail cleanly with CodeSingleTenantMode at service entry.
	_, err := svc.CreateTenant(ownerCtx, public.CreateTenantInput{OwnerID: owner.ID, Slug: "second", DisplayName: "Second"})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	_, err = svc.ScheduleTenantDeletion(ownerCtx, public.TenantActor{TenantID: defaultTenantID, ActorID: owner.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	_, err = svc.RestoreTenant(ownerCtx, public.TenantActor{TenantID: defaultTenantID, ActorID: owner.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	err = svc.LeaveTenant(ownerCtx, public.TenantActor{TenantID: defaultTenantID, ActorID: owner.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	// 1b. UpdateTenant allows renaming display_name (and idempotent same-slug updates) in single_tenant mode,
	// while rejecting any attempt to change slug with CodeSingleTenantMode without mutating the stored record.
	renamed, err := svc.UpdateTenant(ownerCtx, public.UpdateTenantInput{
		TenantID:    defaultTenantID,
		ActorID:     owner.ID,
		DisplayName: new("Acme Self-Hosted"),
	})
	if err != nil {
		t.Fatalf("UpdateTenant(rename in single_tenant) failed: %v", err)
	}
	if renamed.DisplayName != "Acme Self-Hosted" || renamed.Slug != "default" {
		t.Fatalf("UpdateTenant(rename) = %+v, want DisplayName=Acme Self-Hosted Slug=default", renamed)
	}

	sameSlugRenamed, err := svc.UpdateTenant(ownerCtx, public.UpdateTenantInput{
		TenantID:    defaultTenantID,
		ActorID:     owner.ID,
		DisplayName: new("Acme Lab"),
		Slug:        new("  DEFAULT  "),
	})
	if err != nil {
		t.Fatalf("UpdateTenant(same slug in single_tenant) failed: %v", err)
	}
	if sameSlugRenamed.DisplayName != "Acme Lab" || sameSlugRenamed.Slug != "default" {
		t.Fatalf("UpdateTenant(same slug) = %+v, want DisplayName=Acme Lab Slug=default", sameSlugRenamed)
	}

	_, err = svc.UpdateTenant(ownerCtx, public.UpdateTenantInput{
		TenantID:    defaultTenantID,
		ActorID:     owner.ID,
		DisplayName: new("Should Not Persist"),
		Slug:        new("custom-slug"),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	storedTenant, _, getErr := svc.GetCurrentTenant(ownerCtx, defaultTenantID)
	if getErr != nil {
		t.Fatalf("GetCurrentTenant after rejected slug update failed: %v", getErr)
	}
	if storedTenant.DisplayName != "Acme Lab" || storedTenant.Slug != "default" {
		t.Fatalf("rejected slug change mutated tenant: %+v", storedTenant)
	}

	// 2. Manual link invitation issuance, preview, and acceptance join the default tenant cleanly.
	issued, err := svc.CreateInvitation(ownerCtx, public.CreateTenantInvitationInput{
		TenantID: defaultTenantID,
		ActorID:  owner.ID,
		Email:    invitee.Email,
		Role:     public.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation(manual) failed: %v", err)
	}
	if issued.DeliveryMode != public.InvitationDeliveryModeManualLink {
		t.Fatalf("DeliveryMode = %q, want MANUAL_LINK", issued.DeliveryMode)
	}
	rawToken, ok := strings.CutPrefix(issued.ManualInvitePath, settings.TenantInvitePathPrefixOrDefault())
	if !ok || rawToken == "" {
		t.Fatalf("unexpected ManualInvitePath = %q", issued.ManualInvitePath)
	}
	preview, err := svc.InspectTenantInvitation(ctx, public.InspectTenantInvitationInput{Token: rawToken, ClientIP: "198.51.100.1"})
	if err != nil || preview.TenantSlug != "default" || preview.Status != public.TenantInvitationPending {
		t.Fatalf("InspectTenantInvitation(manual) = (%+v, %v)", preview, err)
	}
	joined, err := svc.AcceptTenantInvitation(ctx, public.RespondTenantInvitationInput{UserID: invitee.ID, Token: rawToken})
	if err != nil || joined.Tenant.ID != defaultTenantID || joined.Member.Role != public.RoleMember {
		t.Fatalf("AcceptTenantInvitation(manual) = (%+v, %v)", joined, err)
	}

	// Non-admin member cannot rename or probe slug changes (permission check runs first).
	memberCtx := authctx.WithContext(ctx, authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        invitee.ID.UUID(),
		TenantID:       defaultTenantID.UUID(),
		Permissions:    public.PermissionsForRole(public.RoleMember),
	})
	_, err = svc.UpdateTenant(memberCtx, public.UpdateTenantInput{
		TenantID: defaultTenantID,
		ActorID:  invitee.ID,
		Slug:     new("custom-slug"),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	// 3. AddMemberToExistingTenantTx enrolls a user as MEMBER and is idempotent on repeat calls.
	var added public.Membership
	if txErr := tx.WithinTenantTx(ctx, defaultTenantID.UUID(), nil, func(txCtx context.Context, tenantTx db.Tx) error {
		var addErr error
		added, addErr = svc.AddMemberToExistingTenantTx(txCtx, tenantTx, defaultTenantID, joiner.ID, public.RoleMember, now)
		if addErr != nil {
			return addErr
		}
		_, addErr = svc.AddMemberToExistingTenantTx(txCtx, tenantTx, defaultTenantID, joiner.ID, public.RoleMember, now)
		return addErr
	}); txErr != nil {
		t.Fatalf("AddMemberToExistingTenantTx failed: %v", txErr)
	}
	if added.Tenant.ID != defaultTenantID || added.Member.UserID != joiner.ID || added.Member.Role != public.RoleMember {
		t.Fatalf("unexpected AddMemberToExistingTenantTx membership: %+v", added)
	}
}

func TestSingleTenantScanExpiredPendingDeletionTenantsSkipsWithoutCrossRead(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()

	singleSvc := tenant.New(tenant.Deps{
		TenantPurge: st.Tenants,
		Settings:    shared.CustomerSettings{TenancyMode: public.TenancyModeSingle},
	})
	ids, _, hasMore, err := singleSvc.ScanExpiredPendingDeletionTenants(t.Context(), now, ports.TenantPurgeCursor{}, 10)
	if err != nil || len(ids) != 0 || hasMore {
		t.Fatalf("single-tenant ScanExpiredPendingDeletionTenants without crossRead = (ids=%d, hasMore=%v, err=%v), want empty nil", len(ids), hasMore, err)
	}

	multiSvc := tenant.New(tenant.Deps{
		TenantPurge: st.Tenants,
		Settings:    shared.CustomerSettings{TenancyMode: public.TenancyModeMulti},
	})
	multiIDs, _, multiMore, multiErr := multiSvc.ScanExpiredPendingDeletionTenants(t.Context(), now, ports.TenantPurgeCursor{}, 10)
	if multiErr == nil || !strings.Contains(multiErr.Error(), "not configured") || len(multiIDs) != 0 || multiMore {
		t.Fatalf("multi-tenant ScanExpiredPendingDeletionTenants without crossRead = (ids=%d, hasMore=%v, err=%v), want not configured", len(multiIDs), multiMore, multiErr)
	}
}
