package identity_test

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type failingAvatarUserRepo struct {
	*iamtest.UserRepo
	failAvatarUpdate bool
	failInsertUser   bool
}

type avatarSignupHarness struct {
	st          *iamtest.MemStore
	userRepo    *failingAvatarUserRepo
	avatars     *iamtest.FakeAvatarStore
	tenantSvc   *tenant.Service
	identitySvc *identity.Service
}

type serialGlobalTransactor struct {
	mu sync.Mutex
	dbtest.FakeGlobalTransactor
}

func (r *failingAvatarUserRepo) UpdateUserAvatar(ctx context.Context, exec db.GlobalExec, userID public.UserID, avatarObjectKey string, updatedAt time.Time) (public.User, error) {
	if r.failAvatarUpdate {
		return public.User{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "simulated db failure")
	}
	return r.UserRepo.UpdateUserAvatar(ctx, exec, userID, avatarObjectKey, updatedAt)
}

func (r *failingAvatarUserRepo) InsertUser(ctx context.Context, tx db.Tx, user public.User) (public.User, error) {
	if r.failInsertUser {
		return public.User{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "simulated insert failure")
	}
	return r.UserRepo.InsertUser(ctx, tx, user)
}

func TestUploadDeleteMyAvatarAndAccountDeletionCleanup(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "ada@example.com", "ada@example.com"
	})
	sess := iamtest.NewTestSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = now.Add(time.Hour)
		s.StepUpVerifiedAt = &now
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.Seed(sess)
	userRepo := &failingAvatarUserRepo{UserRepo: st.Users}

	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		TenancyMode:  public.TenancyModeMulti,
		Admission:    public.AdmissionPolicy{OpenSignup: true},
		StepUpWindow: 5 * time.Minute,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{AuthAction: 20})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	// 1. Disabled when Avatars == nil.
	disabledSvc := identity.New(identity.Deps{
		Tx: tx, Users: userRepo, Security: security, Rates: rates, Clock: clock, Settings: settings,
	})
	if _, disErr := disabledSvc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{
		UserID:    user.ID,
		ImageData: iamtest.SamplePNG(32, 32, color.RGBA{R: 10, G: 20, B: 30, A: 255}),
	}); disErr == nil {
		t.Fatal("expected UploadMyAvatar to fail when avatars disabled")
	} else {
		_ = apperrtest.RequireCode(t, disErr, public.CodeAvatarUploadDisabled)
	}
	if _, disErr := disabledSvc.DeleteMyAvatar(t.Context(), user.ID); disErr == nil {
		t.Fatal("expected DeleteMyAvatar to fail when avatars disabled")
	} else {
		_ = apperrtest.RequireCode(t, disErr, public.CodeAvatarUploadDisabled)
	}

	// 2. Enabled with FakeAvatarStore and transactional job enqueuer.
	avatars := iamtest.NewFakeAvatarStore()
	enq := &jobstest.FakeEnqueuer{}
	tenantSvc := tenant.New(tenant.Deps{
		Tx: tx, Users: userRepo, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants,
		Events: pub, Jobs: enq, Sessions: sessions, Security: security, Rates: rates, Avatars: avatars, Clock: clock, Settings: settings,
	})
	svc := identity.New(identity.Deps{
		Tx: tx, Users: userRepo, Tenants: st.Tenants, TenantMembers: st.Tenants,
		SessionRepo: st.Sessions, OTP: st.OTP, EmailChanges: st.EmailChanges, Maintenance: st.Maintenance,
		Events: pub, Jobs: enq, TenantSvc: tenantSvc, Sessions: sessions, Security: security, Rates: rates,
		Avatars: avatars, Clock: clock, Settings: settings,
	})

	png1 := iamtest.SamplePNG(64, 64, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	updated1, err := svc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{
		UserID:      user.ID,
		ImageData:   png1,
		ContentType: "image/png",
	})
	if err != nil {
		t.Fatalf("UploadMyAvatar(1) failed: %v", err)
	}
	key1 := updated1.AvatarObjectKey
	if !strings.HasPrefix(key1, "users/"+user.ID.String()+"/") || !avatars.Has(key1) {
		t.Fatalf("unexpected first avatar key %q (stored=%v)", key1, avatars.Has(key1))
	}

	// 3. Overwrite uploads new key and deletes old key.
	png2 := iamtest.SamplePNG(64, 64, color.RGBA{R: 0, G: 255, B: 0, A: 255})
	updated2, err := svc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{
		UserID:    user.ID,
		ImageData: png2,
	})
	if err != nil {
		t.Fatalf("UploadMyAvatar(2) failed: %v", err)
	}
	key2 := updated2.AvatarObjectKey
	if key2 == key1 || !avatars.Has(key2) || avatars.Has(key1) {
		t.Fatalf("expected overwrite to replace %q with %q (has1=%v has2=%v)", key1, key2, avatars.Has(key1), avatars.Has(key2))
	}
	if got := enqueuedAvatarDeleteKeys(enq); !slices.Contains(got, key1) {
		t.Fatalf("expected transactional AvatarDeleteJobArgs for overwritten key %q, got %v", key1, got)
	}

	// 4. DB failure during upload rolls back and deletes the newly uploaded object, preserving key2.
	enqBeforeFail := len(enqueuedAvatarDeleteKeys(enq))
	userRepo.failAvatarUpdate = true
	if _, failErr := svc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{
		UserID:    user.ID,
		ImageData: png1,
	}); failErr == nil {
		t.Fatal("expected DB failure to abort UploadMyAvatar")
	}
	userRepo.failAvatarUpdate = false
	if keys := avatars.Keys(); len(keys) != 1 || keys[0] != key2 {
		t.Fatalf("expected zero orphaned avatar objects after DB failure, got keys=%v", keys)
	}
	if got := len(enqueuedAvatarDeleteKeys(enq)); got != enqBeforeFail {
		t.Fatalf("expected failed DB update not to enqueue delete job for previous key2, got count %d->%d", enqBeforeFail, got)
	}

	// 5. DeleteMyAvatar clears DB, enqueues durable delete job, and deletes key2; repeated delete is idempotent.
	cleared, err := svc.DeleteMyAvatar(t.Context(), user.ID)
	if err != nil || cleared.AvatarObjectKey != "" || avatars.Has(key2) {
		t.Fatalf("DeleteMyAvatar failed: user=%+v has2=%v err=%v", cleared, avatars.Has(key2), err)
	}
	if got := enqueuedAvatarDeleteKeys(enq); !slices.Contains(got, key2) {
		t.Fatalf("expected transactional AvatarDeleteJobArgs for deleted key %q, got %v", key2, got)
	}
	clearedAgain, err := svc.DeleteMyAvatar(t.Context(), user.ID)
	if err != nil || clearedAgain.AvatarObjectKey != "" {
		t.Fatalf("second DeleteMyAvatar should be idempotent, got (%+v, %v)", clearedAgain, err)
	}

	// 6. DeleteMyAccount deletes BOTH the user's avatar and any expedited-deleted PENDING_DELETION tenant's avatar.
	reUploaded, err := svc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{
		UserID:    user.ID,
		ImageData: png1,
	})
	if err != nil {
		t.Fatalf("re-upload avatar failed: %v", err)
	}
	userAvatarKey := reUploaded.AvatarObjectKey

	pendingTenantID := public.NewTenantID()
	tenantAvatarKey, err := avatars.NewTenantKey(pendingTenantID)
	if err != nil {
		t.Fatalf("NewTenantKey: %v", err)
	}
	avatars.SeedObject(tenantAvatarKey, png2)
	deleteAfter := now.Add(7 * 24 * time.Hour)
	st.Tenants.SeedTenant(public.Tenant{
		ID:              pendingTenantID,
		Slug:            "expiring-team",
		DisplayName:     "Expiring Team",
		AvatarObjectKey: tenantAvatarKey,
		CreatedBy:       user.ID,
		Status:          public.TenantPendingDeletion,
		DeleteAfter:     &deleteAfter,
		CreatedAt:       now,
	})
	st.Tenants.SeedMember(public.TenantMember{
		TenantID: pendingTenantID,
		UserID:   user.ID,
		Role:     public.RoleOwner,
		JoinedAt: now,
	})

	if err := svc.DeleteMyAccount(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}); err != nil {
		t.Fatalf("DeleteMyAccount failed: %v", err)
	}
	if avatars.Has(userAvatarKey) || avatars.Has(tenantAvatarKey) {
		t.Fatalf("expected DeleteMyAccount to delete user and expedited tenant avatars, remaining keys=%v", avatars.Keys())
	}
	delJobs := enqueuedAvatarDeleteKeys(enq)
	if !slices.Contains(delJobs, userAvatarKey) || !slices.Contains(delJobs, tenantAvatarKey) {
		t.Fatalf("expected DeleteMyAccount to enqueue durable delete jobs for user=%q and tenant=%q, got %v", userAvatarKey, tenantAvatarKey, delJobs)
	}
	storedUser, _ := st.Users.Get(user.ID)
	if storedUser.AvatarObjectKey != "" {
		t.Fatalf("expected tombstoned user avatar_object_key to be cleared, got %q", storedUser.AvatarObjectKey)
	}
}

func (s *serialGlobalTransactor) WithinGlobalTx(ctx context.Context, opts *db.TxOptions, fn func(context.Context, db.GlobalTx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.FakeGlobalTransactor.WithinGlobalTx(ctx, opts, fn)
}

func TestUploadMyAvatarConcurrentOverwriteZeroOrphansRace(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "race@example.com", "race@example.com"
	})
	st := iamtest.NewMemStore()
	st.Users.Seed(user)

	globalTx := &serialGlobalTransactor{}
	enq := &jobstest.FakeEnqueuer{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{TenancyMode: public.TenancyModeMulti}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{AuthAction: 100})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)
	avatars := iamtest.NewFakeAvatarStore()

	svc := identity.New(identity.Deps{
		Users: st.Users, Events: pub, Jobs: enq, Sessions: sessions, Security: security, Rates: rates,
		Avatars: avatars, Clock: clock, Settings: settings,
	})

	samplePNG := iamtest.SamplePNG(32, 32, color.RGBA{R: 50, G: 100, B: 150, A: 255})
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			_, err := svc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{
				UserID:    user.ID,
				ImageData: samplePNG,
			})
			if err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent UploadMyAvatar failed: %v", err)
	}

	finalUser, ok := st.Users.Get(user.ID)
	if !ok || finalUser.AvatarObjectKey == "" {
		t.Fatalf("expected final user to have active avatar key, got %+v", finalUser)
	}
	if keys := avatars.Keys(); len(keys) != 1 || keys[0] != finalUser.AvatarObjectKey {
		t.Fatalf("expected exactly 1 live avatar object matching DB (%q), got %v", finalUser.AvatarObjectKey, keys)
	}
	delJobs := enqueuedAvatarDeleteKeys(enq)
	if len(delJobs) != workers-1 {
		t.Fatalf("expected %d transactional delete jobs for superseded avatars, got %d (%v)", workers-1, len(delJobs), delJobs)
	}
	if slices.Contains(delJobs, finalUser.AvatarObjectKey) {
		t.Fatalf("active avatar key %q must never be enqueued for deletion", finalUser.AvatarObjectKey)
	}
}

func enqueuedAvatarDeleteKeys(enq *jobstest.FakeEnqueuer) []string {
	var out []string
	for _, item := range enq.Enqueued() {
		if args, ok := item.Args.(ports.AvatarDeleteJobArgs); ok {
			out = append(out, args.ObjectKey)
		}
	}
	return out
}

func TestSignupAvatarIngestCreatePersonalIndependentCopyAndBoundaries(t *testing.T) {
	t.Parallel()

	samplePNG := iamtest.SamplePNG(48, 48, color.RGBA{R: 40, G: 120, B: 220, A: 255})

	// 1. Multi-tenant CREATE_PERSONAL creates independent copies for user and personal tenant.
	t.Run("create_personal_independent_copy", func(t *testing.T) {
		t.Parallel()
		h := newAvatarSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true})
		sanitized, err := h.avatars.Process(t.Context(), samplePNG, "image/png")
		if err != nil {
			t.Fatalf("Process: %v", err)
		}
		h.avatars.SetFetchFunc(func(_ context.Context, rawURL string) ([]byte, error) {
			if rawURL != "https://cdn.idp.example/alice.png" {
				return nil, errors.New("unexpected url")
			}
			return sanitized, nil
		})

		res, err := h.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName:    "Alice",
			SuggestedAvatarURL: "https://cdn.idp.example/alice.png",
			AuthMethod:         "oauth_google",
			Client:             public.LoginClient{ClientIP: "198.51.100.1"},
			Validate:           noopSignupValidate,
			Bind:               noopSignupBind,
		}, identity.LoginDecision{
			Email:  "alice@example.com",
			Locale: "en-US",
		})
		if err != nil {
			t.Fatalf("ProvisionVerifiedUser(CREATE_PERSONAL) failed: %v", err)
		}
		userKey := res.User.AvatarObjectKey
		if !strings.HasPrefix(userKey, "users/"+res.User.ID.String()+"/") {
			t.Fatalf("expected user avatar key, got %q", userKey)
		}
		allTenants := h.st.Tenants.AllTenants()
		if len(allTenants) != 1 {
			t.Fatalf("expected 1 personal tenant, got %d", len(allTenants))
		}
		personalTenant := allTenants[0]
		tenantKey := personalTenant.AvatarObjectKey
		if !strings.HasPrefix(tenantKey, "tenants/"+personalTenant.ID.String()+"/") {
			t.Fatalf("expected personal tenant avatar key, got %q", tenantKey)
		}
		if tenantKey == userKey {
			t.Fatalf("personal tenant must have an independent object key, both got %q", userKey)
		}
		userBytes, okU := h.avatars.GetBytes(userKey)
		tenantBytes, okT := h.avatars.GetBytes(tenantKey)
		if !okU || !okT || !bytes.Equal(userBytes, tenantBytes) {
			t.Fatalf("expected both independent S3 objects with identical PNG bytes (okU=%v okT=%v)", okU, okT)
		}

		// Deleting user's avatar MUST NOT affect the personal tenant's avatar in DB or S3.
		if _, delErr := h.identitySvc.DeleteMyAvatar(t.Context(), res.User.ID); delErr != nil {
			t.Fatalf("DeleteMyAvatar failed: %v", delErr)
		}
		if h.avatars.Has(userKey) {
			t.Fatalf("expected user avatar key %q to be deleted", userKey)
		}
		if !h.avatars.Has(tenantKey) {
			t.Fatalf("deleting user avatar must not remove independent tenant avatar %q", tenantKey)
		}
		reloadedTenant, ok := h.st.Tenants.Get(personalTenant.ID)
		if !ok || reloadedTenant.AvatarObjectKey != tenantKey {
			t.Fatalf("expected tenant DB avatar_object_key=%q to stay intact, got %+v", tenantKey, reloadedTenant)
		}

		// Manual CreateTenant MUST NOT copy the user's avatar.
		if _, upErr := h.identitySvc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{
			UserID:    res.User.ID,
			ImageData: samplePNG,
		}); upErr != nil {
			t.Fatalf("UploadMyAvatar failed: %v", upErr)
		}
		created, err := h.tenantSvc.CreateTenant(t.Context(), public.CreateTenantInput{
			OwnerID:     res.User.ID,
			Slug:        "second-team",
			DisplayName: "Second Team",
		})
		if err != nil {
			t.Fatalf("CreateTenant failed: %v", err)
		}
		if created.Tenant.AvatarObjectKey != "" {
			t.Fatalf("manual CreateTenant must NOT copy user avatar, got %q", created.Tenant.AvatarObjectKey)
		}
	})

	// 2. Single-tenant BOOTSTRAP_INSTANCE and JOIN_DEFAULT_TENANT never copy user avatar to the shared tenant.
	t.Run("bootstrap_instance_and_join_default_no_tenant_copy", func(t *testing.T) {
		t.Parallel()
		h := newAvatarSignupHarness(t, public.TenancyModeSingle, public.AdmissionPolicy{OpenSignup: true})
		sanitized, err := h.avatars.Process(t.Context(), samplePNG, "image/png")
		if err != nil {
			t.Fatalf("Process: %v", err)
		}
		h.avatars.SetFetchFunc(func(_ context.Context, _ string) ([]byte, error) {
			return sanitized, nil
		})

		first, err := h.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName:    "Founder",
			SuggestedAvatarURL: "https://cdn.idp.example/founder.png",
			AuthMethod:         "oauth_github",
			Client:             public.LoginClient{ClientIP: "198.51.100.2"},
			Validate:           noopSignupValidate,
			Bind:               noopSignupBind,
		}, identity.LoginDecision{
			Email:                 "founder@example.com",
			Locale:                "en-US",
			SingleTenantBootstrap: true,
		})
		if err != nil {
			t.Fatalf("ProvisionVerifiedUser(BOOTSTRAP_INSTANCE) failed: %v", err)
		}
		if first.User.AvatarObjectKey == "" {
			t.Fatal("expected founder user to receive ingested avatar")
		}
		allTenants := h.st.Tenants.AllTenants()
		if len(allTenants) != 1 || allTenants[0].AvatarObjectKey != "" {
			t.Fatalf("BOOTSTRAP_INSTANCE must NOT copy user avatar to shared default tenant, got %+v", allTenants)
		}

		second, err := h.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName:    "Member",
			SuggestedAvatarURL: "https://cdn.idp.example/member.png",
			AuthMethod:         "oauth_github",
			Client:             public.LoginClient{ClientIP: "198.51.100.3"},
			Validate:           noopSignupValidate,
			Bind:               noopSignupBind,
		}, identity.LoginDecision{
			Email:                    "member@example.com",
			Locale:                   "en-US",
			SingleTenantJoinTenantID: allTenants[0].ID,
		})
		if err != nil {
			t.Fatalf("ProvisionVerifiedUser(JOIN_DEFAULT_TENANT) failed: %v", err)
		}
		if second.User.AvatarObjectKey == "" {
			t.Fatal("expected second user to receive ingested avatar")
		}
		reloadedDefault, _ := h.st.Tenants.Get(allTenants[0].ID)
		if reloadedDefault.AvatarObjectKey != "" {
			t.Fatalf("JOIN_DEFAULT_TENANT must NOT touch shared default tenant avatar, got %q", reloadedDefault.AvatarObjectKey)
		}
	})

	// 3. Ingest failure (SSRF / timeout / SVG) never fails signup.
	t.Run("ingest_failure_never_fails_signup", func(t *testing.T) {
		t.Parallel()
		h := newAvatarSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true})
		h.avatars.SetFetchFunc(func(_ context.Context, _ string) ([]byte, error) {
			return nil, errors.New("simulated ssrf or svg rejection")
		})

		res, err := h.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName:    "Resilient",
			SuggestedAvatarURL: "https://cdn.idp.example/evil.svg",
			AuthMethod:         "oauth_oidc",
			Client:             public.LoginClient{ClientIP: "198.51.100.4"},
			Validate:           noopSignupValidate,
			Bind:               noopSignupBind,
		}, identity.LoginDecision{
			Email:  "resilient@example.com",
			Locale: "en-US",
		})
		if err != nil {
			t.Fatalf("avatar ingest error must NEVER fail signup, got %v", err)
		}
		if res.User.AvatarObjectKey != "" || len(h.avatars.Keys()) != 0 {
			t.Fatalf("expected empty avatar after failed ingest, userKey=%q keys=%v", res.User.AvatarObjectKey, h.avatars.Keys())
		}
	})

	// 4. DB failure during signup cleans up pre-uploaded user and tenant S3 objects (zero orphans).
	t.Run("signup_db_failure_cleans_up_preuploaded_blobs", func(t *testing.T) {
		t.Parallel()
		h := newAvatarSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true})
		sanitized, err := h.avatars.Process(t.Context(), samplePNG, "image/png")
		if err != nil {
			t.Fatalf("Process: %v", err)
		}
		h.avatars.SetFetchFunc(func(_ context.Context, _ string) ([]byte, error) {
			return sanitized, nil
		})
		h.userRepo.failInsertUser = true

		if _, provErr := h.identitySvc.ProvisionVerifiedUser(t.Context(), identity.VerifiedSignup{
			UserDisplayName:    "Rollback",
			SuggestedAvatarURL: "https://cdn.idp.example/rollback.png",
			AuthMethod:         "oauth_google",
			Client:             public.LoginClient{ClientIP: "198.51.100.5"},
			Validate:           noopSignupValidate,
			Bind:               noopSignupBind,
		}, identity.LoginDecision{
			Email:  "rollback@example.com",
			Locale: "en-US",
		}); provErr == nil {
			t.Fatal("expected signup to fail on simulated DB error")
		}
		if keys := h.avatars.Keys(); len(keys) != 0 {
			t.Fatalf("expected zero orphaned avatar blobs after signup DB failure, got %v", keys)
		}
		if puts := h.avatars.Puts(); len(puts) != 2 {
			t.Fatalf("expected 2 pre-tx puts (user + personal tenant) before rollback cleanup, got %d (%v)", len(puts), puts)
		}
	})

	// 5. Pending signup ticket carries SuggestedAvatarURL internally without exposing it in GetPendingSignup.
	t.Run("pending_signup_ticket_threads_avatar_without_exposing_raw_url", func(t *testing.T) {
		t.Parallel()
		h := newAvatarSignupHarness(t, public.TenancyModeMulti, public.AdmissionPolicy{OpenSignup: true})
		sanitized, err := h.avatars.Process(t.Context(), samplePNG, "image/png")
		if err != nil {
			t.Fatalf("Process: %v", err)
		}
		h.avatars.SetFetchFunc(func(_ context.Context, rawURL string) ([]byte, error) {
			if rawURL != "https://avatars.githubusercontent.com/u/999" {
				return nil, errors.New("unexpected avatar url: " + rawURL)
			}
			return sanitized, nil
		})

		ticketRes, err := h.identitySvc.IssueSignupTicket(t.Context(), identity.IssueSignupTicketInput{
			Email:                "octo@example.com",
			AuthMethod:           "OAUTH",
			SuggestedDisplayName: "Octo",
			ReturnTo:             "/dashboard",
			Client:               public.LoginClient{ClientIP: "198.51.100.6"},
			PendingOAuth: &domain.PendingOAuthSignupRecord{
				Provider:           "github",
				Subject:            "999",
				ProviderEmail:      "octo@example.com",
				EmailVerified:      true,
				SuggestedAvatarURL: "https://avatars.githubusercontent.com/u/999",
			},
		})
		if err != nil {
			t.Fatalf("IssueSignupTicket failed: %v", err)
		}

		// GetPendingSignup succeeds and public.PendingSignup carries no external avatar URL.
		preview, err := h.identitySvc.GetPendingSignup(t.Context(), ticketRes.SignupTicket, "198.51.100.6")
		if err != nil || preview.Email != "octo@example.com" || preview.TenantMode != public.SignupTenantModeCreatePersonal {
			t.Fatalf("unexpected GetPendingSignup = (%+v, %v)", preview, err)
		}

		completed, consumed, err := h.identitySvc.CompleteSignup(t.Context(), public.CompleteSignupInput{
			SignupTicket: ticketRes.SignupTicket,
			Client:       public.LoginClient{ClientIP: "198.51.100.6"},
		})
		if err != nil || !consumed {
			t.Fatalf("CompleteSignup failed: consumed=%v err=%v", consumed, err)
		}
		if completed.User.AvatarObjectKey == "" {
			t.Fatal("expected CompleteSignup to ingest SuggestedAvatarURL for user")
		}
		allTenants := h.st.Tenants.AllTenants()
		if len(allTenants) != 1 || allTenants[0].AvatarObjectKey == "" || allTenants[0].AvatarObjectKey == completed.User.AvatarObjectKey {
			t.Fatalf("expected CompleteSignup CREATE_PERSONAL to create independent tenant avatar, got %+v", allTenants)
		}
	})
}

func noopSignupValidate(context.Context, db.Tx, string) error {
	return nil
}

func noopSignupBind(context.Context, db.Tx, public.User) error {
	return nil
}

func newAvatarSignupHarness(
	t *testing.T,
	tenancy public.TenancyMode,
	admissionPolicy public.AdmissionPolicy,
) *avatarSignupHarness {
	t.Helper()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	st.Ceremonies = iamtest.NewCeremonyRepo(func() time.Time { return now })
	userRepo := &failingAvatarUserRepo{UserRepo: st.Users}
	avatars := iamtest.NewFakeAvatarStore()

	tx := &dbtest.FakeTenantTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	enq := &jobstest.FakeEnqueuer{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{
		TenancyMode:               tenancy,
		SingleTenantName:          "Memoh",
		SingleTenantSlug:          "default",
		Admission:                 admissionPolicy,
		RequireSignupConfirmation: true,
		SignupTicketTTL:           15 * time.Minute,
		SessionTTL:                24 * time.Hour,
		InvitationTTL:             7 * 24 * time.Hour,
		StepUpWindow:              5 * time.Minute,
	}
	admission := iamtest.NewFakeSignupAdmissionHook()
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 100, PublicPerEmail: 20, AuthAction: 20, Invite: 30,
	})
	mailer := shared.NewOutboundMailer(nil, enq, nil)
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, mailer, rates, clock, settings)

	tenantSvc := tenant.New(tenant.Deps{
		Tx: tx, Users: userRepo, Tenants: st.Tenants, TenantMembers: st.Tenants, TenantPurge: st.Tenants, Invitations: st.Invitations,
		SignupAdmission: admission, Events: pub, Jobs: enq, Flags: flags.NewStore(nil, nil),
		Sessions: sessions, Security: security, Mailer: mailer, Rates: rates, Policy: policy, Avatars: avatars, Clock: clock, Settings: settings,
	})
	identitySvc := identity.New(identity.Deps{
		Tx: tx, Users: userRepo, LegalAcceptances: st.LegalAcceptances, Passwords: st.Passwords,
		InstanceState: st.InstanceState, Tenants: st.Tenants, TenantMembers: st.Tenants,
		SessionRepo: st.Sessions, OTP: st.OTP, OAuth: st.OAuth, Ceremonies: st.Ceremonies,
		EmailChanges: st.EmailChanges, Maintenance: st.Maintenance,
		Events: pub, SignupAdmission: admission,
		TenantSvc: tenantSvc, Sessions: sessions, Security: security,
		Mailer: mailer, Rates: rates, Policy: policy, Avatars: avatars, Clock: clock, Settings: settings,
	})
	return &avatarSignupHarness{
		st:          st,
		userRepo:    userRepo,
		avatars:     avatars,
		tenantSvc:   tenantSvc,
		identitySvc: identitySvc,
	}
}
