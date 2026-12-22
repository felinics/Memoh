package tenant_test

import (
	"context"
	"image/color"
	"slices"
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
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type failingAvatarTenantRepo struct {
	*iamtest.TenantRepo
	failAvatarUpdate bool
}

func (r *failingAvatarTenantRepo) UpdateTenantAvatar(ctx context.Context, tx db.Tx, tenantID public.TenantID, avatarObjectKey string, updatedAt time.Time) (public.Tenant, error) {
	if r.failAvatarUpdate {
		return public.Tenant{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "simulated tenant db failure")
	}
	return r.TenantRepo.UpdateTenantAvatar(ctx, tx, tenantID, avatarObjectKey, updatedAt)
}

func TestTenantAvatarRBACOverwriteRollbackAndPurgeCleanup(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)
	owner := iamtest.NewTestUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner@example.com", "owner@example.com" })
	admin := iamtest.NewTestUser(func(u *public.User) { u.Email, u.EmailNormalized = "admin@example.com", "admin@example.com" })
	member := iamtest.NewTestUser(func(u *public.User) { u.Email, u.EmailNormalized = "member@example.com", "member@example.com" })
	tid := public.NewTenantID()

	st := iamtest.NewMemStore()
	st.Users.Seed(owner, admin, member)
	st.Tenants.SeedTenant(public.Tenant{
		ID:          tid,
		Slug:        "acme",
		DisplayName: "Acme",
		CreatedBy:   owner.ID,
		Status:      public.TenantActive,
		CreatedAt:   now,
	})
	st.Tenants.SeedMember(public.TenantMember{TenantID: tid, UserID: owner.ID, Role: public.RoleOwner, JoinedAt: now})
	st.Tenants.SeedMember(public.TenantMember{TenantID: tid, UserID: admin.ID, Role: public.RoleAdmin, JoinedAt: now})
	st.Tenants.SeedMember(public.TenantMember{TenantID: tid, UserID: member.ID, Role: public.RoleMember, JoinedAt: now})

	tenantRepo := &failingAvatarTenantRepo{TenantRepo: st.Tenants}
	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	enq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{TenantDeletionGrace: 7 * 24 * time.Hour}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{AuthAction: 20})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	// 1. Disabled when Avatars == nil.
	disabledSvc := tenant.New(tenant.Deps{
		Tx: tx, Users: st.Users, Tenants: tenantRepo, TenantMembers: tenantRepo, TenantPurge: tenantRepo,
		Events: pub, Jobs: enq, Flags: flags.NewStore(nil, nil), Sessions: sessions, Security: security, Rates: rates, Clock: clock, Settings: settings,
	})
	samplePNG := iamtest.SamplePNG(48, 48, color.RGBA{R: 15, G: 100, B: 200, A: 255})
	if _, disErr := disabledSvc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{
		TenantID:  tid,
		ActorID:   owner.ID,
		ImageData: samplePNG,
	}); disErr == nil {
		t.Fatal("expected UploadTenantAvatar to fail when avatars disabled")
	} else {
		_ = apperrtest.RequireCode(t, disErr, public.CodeAvatarUploadDisabled)
	}
	if _, disErr := disabledSvc.DeleteTenantAvatar(t.Context(), public.TenantActor{TenantID: tid, ActorID: owner.ID}); disErr == nil {
		t.Fatal("expected DeleteTenantAvatar to fail when avatars disabled")
	} else {
		_ = apperrtest.RequireCode(t, disErr, public.CodeAvatarUploadDisabled)
	}

	// 2. Enabled with FakeAvatarStore.
	avatars := iamtest.NewFakeAvatarStore()
	svc := tenant.New(tenant.Deps{
		Tx: tx, Users: st.Users, Tenants: tenantRepo, TenantMembers: tenantRepo, TenantPurge: tenantRepo,
		Events: pub, Jobs: enq, Flags: flags.NewStore(nil, nil), Sessions: sessions, Security: security, Rates: rates,
		Avatars: avatars, Clock: clock, Settings: settings,
	})

	// MEMBER cannot upload or delete, zero S3 puts are performed, and repeated unauthorized attempts
	// must NOT consume the tenant's avatar rate-limit quota for OWNER.
	for range 25 {
		if _, memErr := svc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{
			TenantID:  tid,
			ActorID:   member.ID,
			ImageData: samplePNG,
		}); memErr == nil {
			t.Fatal("expected MEMBER UploadTenantAvatar to fail")
		} else {
			_ = apperrtest.RequireCode(t, memErr, public.CodeTenantForbidden)
		}
		if _, memErr := svc.DeleteTenantAvatar(t.Context(), public.TenantActor{TenantID: tid, ActorID: member.ID}); memErr == nil {
			t.Fatal("expected MEMBER DeleteTenantAvatar to fail")
		} else {
			_ = apperrtest.RequireCode(t, memErr, public.CodeTenantForbidden)
		}
	}
	if puts := avatars.Puts(); len(puts) != 0 {
		t.Fatalf("MEMBER must not write to S3, got puts=%v", puts)
	}

	// OWNER uploads first avatar.
	up1, err := svc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{
		TenantID:    tid,
		ActorID:     owner.ID,
		ImageData:   samplePNG,
		ContentType: "image/png",
	})
	if err != nil {
		t.Fatalf("OWNER UploadTenantAvatar failed: %v", err)
	}
	key1 := up1.AvatarObjectKey
	if !strings.HasPrefix(key1, "tenants/"+tid.String()+"/") || !avatars.Has(key1) {
		t.Fatalf("unexpected tenant avatar key %q (stored=%v)", key1, avatars.Has(key1))
	}

	// ADMIN overwrites avatar -> old key1 is deleted.
	samplePNG2 := iamtest.SamplePNG(48, 48, color.RGBA{R: 200, G: 50, B: 50, A: 255})
	up2, err := svc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{
		TenantID:  tid,
		ActorID:   admin.ID,
		ImageData: samplePNG2,
	})
	if err != nil {
		t.Fatalf("ADMIN UploadTenantAvatar failed: %v", err)
	}
	key2 := up2.AvatarObjectKey
	if key2 == key1 || !avatars.Has(key2) || avatars.Has(key1) {
		t.Fatalf("expected ADMIN overwrite to replace %q with %q (has1=%v has2=%v)", key1, key2, avatars.Has(key1), avatars.Has(key2))
	}
	if delJobs := enqueuedTenantAvatarDeleteKeys(enq); !slices.Contains(delJobs, key1) {
		t.Fatalf("expected transactional AvatarDeleteJobArgs for overwritten tenant key %q, got %v", key1, delJobs)
	}

	// DB failure rolls back and deletes newly uploaded object without removing key2.
	tenantRepo.failAvatarUpdate = true
	if _, failErr := svc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{
		TenantID:  tid,
		ActorID:   owner.ID,
		ImageData: samplePNG,
	}); failErr == nil {
		t.Fatal("expected DB failure to abort UploadTenantAvatar")
	}
	tenantRepo.failAvatarUpdate = false
	if keys := avatars.Keys(); len(keys) != 1 || keys[0] != key2 {
		t.Fatalf("expected zero orphan tenant avatar objects after DB failure, got %v", keys)
	}

	// ADMIN deletes tenant avatar.
	cleared, err := svc.DeleteTenantAvatar(t.Context(), public.TenantActor{TenantID: tid, ActorID: admin.ID})
	if err != nil || cleared.AvatarObjectKey != "" || avatars.Has(key2) {
		t.Fatalf("DeleteTenantAvatar failed: tenant=%+v has2=%v err=%v", cleared, avatars.Has(key2), err)
	}
	if delJobs := enqueuedTenantAvatarDeleteKeys(enq); !slices.Contains(delJobs, key2) {
		t.Fatalf("expected transactional AvatarDeleteJobArgs for deleted tenant key %q, got %v", key2, delJobs)
	}

	// PurgeExpiredTenant removes the tenant's avatar object from S3 post-commit.
	up3, err := svc.UploadTenantAvatar(t.Context(), public.UploadTenantAvatarInput{
		TenantID:  tid,
		ActorID:   owner.ID,
		ImageData: samplePNG,
	})
	if err != nil {
		t.Fatalf("re-upload tenant avatar failed: %v", err)
	}
	key3 := up3.AvatarObjectKey

	pastDeleteAfter := now.Add(-time.Minute)
	st.Tenants.SeedTenant(public.Tenant{
		ID:              tid,
		Slug:            "acme",
		DisplayName:     "Acme",
		AvatarObjectKey: key3,
		CreatedBy:       owner.ID,
		Status:          public.TenantPendingDeletion,
		DeleteAfter:     &pastDeleteAfter,
		CreatedAt:       now.Add(-24 * time.Hour),
	})
	if err := svc.PurgeExpiredTenant(t.Context(), tid); err != nil {
		t.Fatalf("PurgeExpiredTenant failed: %v", err)
	}
	if avatars.Has(key3) {
		t.Fatalf("expected PurgeExpiredTenant to delete S3 avatar %q", key3)
	}
	if delJobs := enqueuedTenantAvatarDeleteKeys(enq); !slices.Contains(delJobs, key3) {
		t.Fatalf("expected PurgeExpiredTenant to enqueue durable AvatarDeleteJobArgs for %q, got %v", key3, delJobs)
	}
	purged, _ := st.Tenants.Get(tid)
	if purged.Status != public.TenantDeleted || purged.AvatarObjectKey != "" {
		t.Fatalf("expected DELETED tenant with empty avatar_object_key, got %+v", purged)
	}
}

func enqueuedTenantAvatarDeleteKeys(enq *jobstest.FakeEnqueuer) []string {
	var out []string
	for _, item := range enq.Enqueued() {
		if args, ok := item.Args.(ports.AvatarDeleteJobArgs); ok {
			out = append(out, args.ObjectKey)
		}
	}
	return out
}
