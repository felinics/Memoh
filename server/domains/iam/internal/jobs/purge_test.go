package jobs_test

import (
	"context"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	iamjobs "github.com/felinics/memoh/v2/server/domains/iam/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

type stubPurger struct {
	purged  []public.TenantID
	expired []domain.ExpiredPendingDeletionTenant
}

type stubCleaner struct {
	batches []int
	counts  []int64
}

type stubAvatarDeleter struct {
	deleted []string
	err     error
}

func (s *stubAvatarDeleter) Delete(_ context.Context, key string) error {
	s.deleted = append(s.deleted, key)
	return s.err
}

func (s *stubPurger) PurgeExpiredTenant(_ context.Context, tenantID public.TenantID) error {
	s.purged = append(s.purged, tenantID)
	return nil
}

func (s *stubPurger) ScanExpiredPendingDeletionTenants(
	_ context.Context,
	now time.Time,
	cursor domain.TenantPurgeCursor,
	limit int,
) ([]public.TenantID, domain.TenantPurgeCursor, bool, error) {
	if limit <= 0 {
		return nil, domain.TenantPurgeCursor{}, false, nil
	}
	var matched []domain.ExpiredPendingDeletionTenant
	for _, row := range s.expired {
		if row.DeleteAfter.After(now) {
			continue
		}
		if cursor.TenantID != uuid.Nil() {
			if row.DeleteAfter.Before(cursor.DeleteAfter) {
				continue
			}
			if row.DeleteAfter.Equal(cursor.DeleteAfter) && row.TenantID.UUID().String() <= cursor.TenantID.String() {
				continue
			}
		}
		matched = append(matched, row)
		if len(matched) > limit {
			break
		}
	}
	hasMore := len(matched) > limit
	if hasMore {
		matched = matched[:limit]
	}
	ids := make([]public.TenantID, len(matched))
	for i, row := range matched {
		ids[i] = row.TenantID
	}
	var next domain.TenantPurgeCursor
	if len(matched) > 0 {
		last := matched[len(matched)-1]
		next = domain.TenantPurgeCursor{
			DeleteAfter: last.DeleteAfter,
			TenantID:    last.TenantID.UUID(),
		}
	}
	return ids, next, hasMore, nil
}

func (s *stubCleaner) PurgeExpiredOperationalStateBatch(_ context.Context, _ time.Time, limit int) (int64, error) {
	idx := len(s.batches)
	s.batches = append(s.batches, limit)
	if idx < len(s.counts) {
		return s.counts[idx], nil
	}
	return 0, nil
}

func TestRegisterValidatesAndExecutesTasksSweeperAndCleanup(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	overdueTenant := public.NewTenantID()
	futureTenant := public.NewTenantID()

	reg := kerneljobs.NewRegistry()
	enq := jobstest.NewFakeEnqueuer(reg)
	purger := &stubPurger{
		expired: []domain.ExpiredPendingDeletionTenant{
			{TenantID: overdueTenant, DeleteAfter: now.Add(-time.Minute)},
			{TenantID: futureTenant, DeleteAfter: now.Add(time.Hour)},
		},
	}
	cleaner := &stubCleaner{counts: []int64{100, 100, 12}}
	avatars := &stubAvatarDeleter{}

	iamjobs.Register(reg, purger, cleaner, iamjobs.Options{
		Enqueuer:             enq,
		Avatars:              avatars,
		PurgeSweeperInterval: 10 * time.Minute,
		PurgeSweeperTimeout:  15 * time.Second,
		PurgeSweeperPageSize: 10,
		PurgeSweeperMaxEmit:  50,
		CleanupInterval:      30 * time.Minute,
		CleanupTimeout:       15 * time.Second,
		CleanupBatchLimit:    100,
		CleanupMaxBatches:    5,
		Now:                  func() time.Time { return now },
	})

	if err := reg.Validate(5 * time.Minute); err != nil {
		t.Fatalf("Registry.Validate failed: %v", err)
	}

	// Verify policy-on-type TaskDefaults (MaxAttempts == 4 on default queue with Unique dedup).
	defaults, ok := reg.TaskDefaults(shared.TenantPurgeJobKind)
	if !ok {
		t.Fatalf("expected %q to be registered", shared.TenantPurgeJobKind)
	}
	if defaults.Queue != kerneljobs.QueueDefault || defaults.MaxAttempts != shared.TenantPurgeMaxAttempts {
		t.Fatalf("TaskDefaults = %+v, want queue=%q maxAttempts=%d", defaults, kerneljobs.QueueDefault, shared.TenantPurgeMaxAttempts)
	}
	if defaults.Unique == nil || !defaults.Unique.ByArgs || !defaults.Unique.ByQueue || defaults.Unique.ByPeriod != shared.TenantPurgeUniquePeriod {
		t.Fatalf("expected TenantPurgeJobArgs InsertPolicy Unique{ByArgs, ByQueue, ByPeriod=%s}, got %+v", shared.TenantPurgeUniquePeriod, defaults.Unique)
	}
	if !slices.Contains(defaults.Unique.ByState, kerneljobs.JobStateDiscarded) || !slices.Contains(defaults.Unique.ByState, kerneljobs.JobStateCancelled) {
		t.Fatalf("expected TenantPurgeJobArgs Unique.ByState to include Discarded and Cancelled, got %v", defaults.Unique.ByState)
	}

	// Execute Type 3 periodic sweeper and drain resulting purge tasks in-memory.
	if !slices.Contains(reg.PeriodicIDs(), shared.TenantPurgeSweeperID) {
		t.Fatalf("expected periodic ID %q in %v", shared.TenantPurgeSweeperID, reg.PeriodicIDs())
	}
	if err := reg.RunPeriodic(t.Context(), shared.TenantPurgeSweeperID); err != nil {
		t.Fatalf("RunPeriodic(%q) failed: %v", shared.TenantPurgeSweeperID, err)
	}
	if got := len(enq.Enqueued()); got != 1 {
		t.Fatalf("sweeper enqueued %d jobs, want 1 overdue tenant", got)
	}
	// Re-running sweeper deduplicates the same overdue tenant via InsertPolicy UniqueOpts.
	if err := reg.RunPeriodic(t.Context(), shared.TenantPurgeSweeperID); err != nil {
		t.Fatalf("second RunPeriodic(%q) failed: %v", shared.TenantPurgeSweeperID, err)
	}
	if got := len(enq.Enqueued()); got != 1 {
		t.Fatalf("sweeper re-run enqueued %d jobs, want 1 (deduplicated)", got)
	}
	executed, err := jobstest.Drain(t.Context(), reg, enq, 10)
	if err != nil || executed != 1 {
		t.Fatalf("Drain = (%d, %v), want (1, nil)", executed, err)
	}
	if len(purger.purged) != 1 || purger.purged[0] != overdueTenant {
		t.Fatalf("purged tenants = %v, want [%s]", purger.purged, overdueTenant)
	}

	// Execute direct tenant purge task in-memory and verify ScopedJobArgs LogScope.
	directTenant := public.NewTenantID()
	purgeArgs := shared.TenantPurgeJobArgs{TenantID: directTenant.UUID()}
	if gotTenant, gotUser := purgeArgs.LogScope(); gotTenant != directTenant.UUID().String() || gotUser != "" {
		t.Fatalf("TenantPurgeJobArgs.LogScope() = (%q, %q), want (%q, \"\")", gotTenant, gotUser, directTenant.UUID().String())
	}
	if gotTenant, gotUser := (shared.TenantPurgeJobArgs{}).LogScope(); gotTenant != "" || gotUser != "" {
		t.Fatalf("zero TenantPurgeJobArgs.LogScope() = (%q, %q), want (\"\", \"\")", gotTenant, gotUser)
	}
	if err := reg.Execute(t.Context(), purgeArgs, kerneljobs.ExecMeta{}); err != nil {
		t.Fatalf("Execute(TenantPurgeJobArgs) failed: %v", err)
	}
	if spec := iamjobs.BuildTenantPurgeSweeperSpec(purger, iamjobs.Options{}); spec.Queue != app.QueueScheduler {
		t.Fatalf("BuildTenantPurgeSweeperSpec().Queue = %q, want %q", spec.Queue, app.QueueScheduler)
	}
	if len(purger.purged) != 2 || purger.purged[1] != directTenant {
		t.Fatalf("purged tenants = %v, want second entry %s", purger.purged, directTenant)
	}

	// Execute Type 2 periodic cleanup on maintenance queue until drained (< BatchLimit).
	if !slices.Contains(reg.PeriodicIDs(), shared.CleanupJobID) {
		t.Fatalf("expected periodic ID %q in %v", shared.CleanupJobID, reg.PeriodicIDs())
	}
	if err := reg.RunPeriodic(t.Context(), shared.CleanupJobID); err != nil {
		t.Fatalf("RunPeriodic(%q) failed: %v", shared.CleanupJobID, err)
	}
	if len(cleaner.batches) != 3 {
		t.Fatalf("expected 3 cleanup batch calls (100, 100, 12), got %d: %v", len(cleaner.batches), cleaner.batches)
	}

	// Verify durable avatar delete job registration, TaskDefaults, and execution.
	avatarDefaults, ok := reg.TaskDefaults(shared.AvatarDeleteJobKind)
	if !ok {
		t.Fatalf("expected %q to be registered", shared.AvatarDeleteJobKind)
	}
	if avatarDefaults.Queue != kerneljobs.QueueDefault || avatarDefaults.MaxAttempts != shared.AvatarDeleteMaxAttempts {
		t.Fatalf("avatar delete TaskDefaults = %+v, want queue=%q maxAttempts=%d", avatarDefaults, kerneljobs.QueueDefault, shared.AvatarDeleteMaxAttempts)
	}
	if avatarDefaults.Unique == nil || !avatarDefaults.Unique.ByArgs || avatarDefaults.Unique.ByPeriod != shared.AvatarDeleteUniquePeriod {
		t.Fatalf("unexpected avatar delete Unique policy: %+v", avatarDefaults.Unique)
	}
	avatarKey := "users/" + public.NewUserID().String() + "/" + uuid.NewV7().String() + ".webp"
	if err := reg.Execute(t.Context(), shared.AvatarDeleteJobArgs{ObjectKey: avatarKey}, kerneljobs.ExecMeta{}); err != nil {
		t.Fatalf("Execute(AvatarDeleteJobArgs) failed: %v", err)
	}
	if len(avatars.deleted) != 1 || avatars.deleted[0] != avatarKey {
		t.Fatalf("avatar delete calls = %v, want [%s]", avatars.deleted, avatarKey)
	}
}

func TestTenantPurgeSweeperFanoutContractAndFailClosedEnqueuer(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	purger := &stubPurger{}

	jobstest.AssertFanoutContract(t, jobstest.FanoutContract[domain.TenantPurgeCursor, public.TenantID, shared.TenantPurgeJobArgs]{
		BuildSpec: func(enq kerneljobs.Enqueuer, pageSize, maxEmit int) kerneljobs.FanoutSpec[domain.TenantPurgeCursor, public.TenantID, shared.TenantPurgeJobArgs] {
			return iamjobs.BuildTenantPurgeSweeperSpec(purger, iamjobs.Options{
				Enqueuer:             enq,
				PurgeSweeperPageSize: pageSize,
				PurgeSweeperMaxEmit:  maxEmit,
				Now:                  func() time.Time { return now },
			})
		},
		SeedItems: func(_ *testing.T, count int) {
			rows := make([]domain.ExpiredPendingDeletionTenant, count)
			for i := range count {
				rows[i] = domain.ExpiredPendingDeletionTenant{
					TenantID:    public.TenantIDFromUUID(uuid.NewV7()),
					DeleteAfter: now.Add(-time.Duration(count-i) * time.Minute),
				}
			}
			purger.expired = rows
		},
	})

	// Offline registration without Enqueuer still validates wiring, and fails closed if sweeper executes with overdue items.
	offlineReg := kerneljobs.NewRegistry()
	offlinePurger := &stubPurger{
		expired: []domain.ExpiredPendingDeletionTenant{
			{TenantID: public.NewTenantID(), DeleteAfter: now.Add(-time.Minute)},
		},
	}
	iamjobs.Register(offlineReg, offlinePurger, nil, iamjobs.Options{
		Now: func() time.Time { return now },
	})
	if err := offlineReg.Validate(5 * time.Minute); err != nil {
		t.Fatalf("offline Registry.Validate failed: %v", err)
	}
	if err := offlineReg.RunPeriodic(t.Context(), shared.TenantPurgeSweeperID); err == nil {
		t.Fatal("expected sweeper with nil Enqueuer to fail closed when overdue tenants exist")
	}
	if err := offlineReg.Execute(t.Context(), shared.AvatarDeleteJobArgs{ObjectKey: "users/usr_1/file.webp"}, kerneljobs.ExecMeta{}); err == nil {
		t.Fatal("expected AvatarDeleteJobArgs to fail closed when Avatars deleter is not configured")
	}
}
