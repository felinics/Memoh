package jobs_test

import (
	"context"
	"slices"
	"testing"
	"time"
	"uuid"

	iamjobs "github.com/felinics/memoh/v2/server/domains/iam/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

type stubPurger struct {
	purged  []public.TeamID
	expired []ports.ExpiredPendingDeletionTeam
}

type stubCleaner struct {
	batches []int
	counts  []int64
}

func (s *stubPurger) PurgeExpiredTeam(_ context.Context, teamID public.TeamID) error {
	s.purged = append(s.purged, teamID)
	return nil
}

func (s *stubPurger) ScanExpiredPendingDeletionTeams(
	_ context.Context,
	now time.Time,
	cursor ports.TeamPurgeCursor,
	limit int,
) ([]public.TeamID, ports.TeamPurgeCursor, bool, error) {
	if limit <= 0 {
		return nil, ports.TeamPurgeCursor{}, false, nil
	}
	var matched []ports.ExpiredPendingDeletionTeam
	for _, row := range s.expired {
		if row.DeleteAfter.After(now) {
			continue
		}
		if cursor.TeamID != uuid.Nil() {
			if row.DeleteAfter.Before(cursor.DeleteAfter) {
				continue
			}
			if row.DeleteAfter.Equal(cursor.DeleteAfter) && row.TeamID.UUID().String() <= cursor.TeamID.String() {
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
	ids := make([]public.TeamID, len(matched))
	for i, row := range matched {
		ids[i] = row.TeamID
	}
	var next ports.TeamPurgeCursor
	if len(matched) > 0 {
		last := matched[len(matched)-1]
		next = ports.TeamPurgeCursor{
			DeleteAfter: last.DeleteAfter,
			TeamID:      last.TeamID.UUID(),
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
	overdueTeam := public.NewTeamID()
	futureTeam := public.NewTeamID()

	reg := kerneljobs.NewRegistry()
	enq := jobstest.NewFakeEnqueuer(reg)
	purger := &stubPurger{
		expired: []ports.ExpiredPendingDeletionTeam{
			{TeamID: overdueTeam, DeleteAfter: now.Add(-time.Minute)},
			{TeamID: futureTeam, DeleteAfter: now.Add(time.Hour)},
		},
	}
	cleaner := &stubCleaner{counts: []int64{100, 100, 12}}

	iamjobs.Register(reg, purger, cleaner, iamjobs.Options{
		Enqueuer:             enq,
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
	defaults, ok := reg.TaskDefaults(ports.TeamPurgeJobKind)
	if !ok {
		t.Fatalf("expected %q to be registered", ports.TeamPurgeJobKind)
	}
	if defaults.Queue != kerneljobs.QueueDefault || defaults.MaxAttempts != ports.TeamPurgeMaxAttempts {
		t.Fatalf("TaskDefaults = %+v, want queue=%q maxAttempts=%d", defaults, kerneljobs.QueueDefault, ports.TeamPurgeMaxAttempts)
	}
	if defaults.Unique == nil || !defaults.Unique.ByArgs || !defaults.Unique.ByQueue || defaults.Unique.ByPeriod != ports.TeamPurgeUniquePeriod {
		t.Fatalf("expected TeamPurgeJobArgs InsertPolicy Unique{ByArgs, ByQueue, ByPeriod=%s}, got %+v", ports.TeamPurgeUniquePeriod, defaults.Unique)
	}
	if !slices.Contains(defaults.Unique.ByState, kerneljobs.JobStateDiscarded) || !slices.Contains(defaults.Unique.ByState, kerneljobs.JobStateCancelled) {
		t.Fatalf("expected TeamPurgeJobArgs Unique.ByState to include Discarded and Cancelled, got %v", defaults.Unique.ByState)
	}

	// Execute Type 3 periodic sweeper and drain resulting purge tasks in-memory.
	if !slices.Contains(reg.PeriodicIDs(), ports.TeamPurgeSweeperID) {
		t.Fatalf("expected periodic ID %q in %v", ports.TeamPurgeSweeperID, reg.PeriodicIDs())
	}
	if err := reg.RunPeriodic(t.Context(), ports.TeamPurgeSweeperID); err != nil {
		t.Fatalf("RunPeriodic(%q) failed: %v", ports.TeamPurgeSweeperID, err)
	}
	if got := len(enq.Enqueued()); got != 1 {
		t.Fatalf("sweeper enqueued %d jobs, want 1 overdue team", got)
	}
	// Re-running sweeper deduplicates the same overdue team via InsertPolicy UniqueOpts.
	if err := reg.RunPeriodic(t.Context(), ports.TeamPurgeSweeperID); err != nil {
		t.Fatalf("second RunPeriodic(%q) failed: %v", ports.TeamPurgeSweeperID, err)
	}
	if got := len(enq.Enqueued()); got != 1 {
		t.Fatalf("sweeper re-run enqueued %d jobs, want 1 (deduplicated)", got)
	}
	executed, err := jobstest.Drain(t.Context(), reg, enq, 10)
	if err != nil || executed != 1 {
		t.Fatalf("Drain = (%d, %v), want (1, nil)", executed, err)
	}
	if len(purger.purged) != 1 || purger.purged[0] != overdueTeam {
		t.Fatalf("purged teams = %v, want [%s]", purger.purged, overdueTeam)
	}

	// Execute direct team purge task in-memory and verify ScopedJobArgs LogScope.
	directTeam := public.NewTeamID()
	purgeArgs := ports.TeamPurgeJobArgs{TeamID: directTeam.UUID()}
	if gotTeam, gotUser := purgeArgs.LogScope(); gotTeam != directTeam.UUID().String() || gotUser != "" {
		t.Fatalf("TeamPurgeJobArgs.LogScope() = (%q, %q), want (%q, \"\")", gotTeam, gotUser, directTeam.UUID().String())
	}
	if gotTeam, gotUser := (ports.TeamPurgeJobArgs{}).LogScope(); gotTeam != "" || gotUser != "" {
		t.Fatalf("zero TeamPurgeJobArgs.LogScope() = (%q, %q), want (\"\", \"\")", gotTeam, gotUser)
	}
	if err := reg.Execute(t.Context(), purgeArgs, kerneljobs.ExecMeta{}); err != nil {
		t.Fatalf("Execute(TeamPurgeJobArgs) failed: %v", err)
	}
	if spec := iamjobs.BuildTeamPurgeSweeperSpec(purger, iamjobs.Options{}); spec.Queue != app.QueueScheduler {
		t.Fatalf("BuildTeamPurgeSweeperSpec().Queue = %q, want %q", spec.Queue, app.QueueScheduler)
	}
	if len(purger.purged) != 2 || purger.purged[1] != directTeam {
		t.Fatalf("purged teams = %v, want second entry %s", purger.purged, directTeam)
	}

	// Execute Type 2 periodic cleanup on maintenance queue until drained (< BatchLimit).
	if !slices.Contains(reg.PeriodicIDs(), ports.CleanupJobID) {
		t.Fatalf("expected periodic ID %q in %v", ports.CleanupJobID, reg.PeriodicIDs())
	}
	if err := reg.RunPeriodic(t.Context(), ports.CleanupJobID); err != nil {
		t.Fatalf("RunPeriodic(%q) failed: %v", ports.CleanupJobID, err)
	}
	if len(cleaner.batches) != 3 {
		t.Fatalf("expected 3 cleanup batch calls (100, 100, 12), got %d: %v", len(cleaner.batches), cleaner.batches)
	}
}

func TestTeamPurgeSweeperFanoutContractAndFailClosedEnqueuer(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	purger := &stubPurger{}

	jobstest.AssertFanoutContract(t, jobstest.FanoutContract[ports.TeamPurgeCursor, public.TeamID, ports.TeamPurgeJobArgs]{
		BuildSpec: func(enq kerneljobs.Enqueuer, pageSize, maxEmit int) kerneljobs.FanoutSpec[ports.TeamPurgeCursor, public.TeamID, ports.TeamPurgeJobArgs] {
			return iamjobs.BuildTeamPurgeSweeperSpec(purger, iamjobs.Options{
				Enqueuer:             enq,
				PurgeSweeperPageSize: pageSize,
				PurgeSweeperMaxEmit:  maxEmit,
				Now:                  func() time.Time { return now },
			})
		},
		SeedItems: func(_ *testing.T, count int) {
			rows := make([]ports.ExpiredPendingDeletionTeam, count)
			for i := range count {
				rows[i] = ports.ExpiredPendingDeletionTeam{
					TeamID:      public.TeamIDFromUUID(uuid.NewV7()),
					DeleteAfter: now.Add(-time.Duration(count-i) * time.Minute),
				}
			}
			purger.expired = rows
		},
	})

	// Offline registration without Enqueuer still validates wiring, and fails closed if sweeper executes with overdue items.
	offlineReg := kerneljobs.NewRegistry()
	offlinePurger := &stubPurger{
		expired: []ports.ExpiredPendingDeletionTeam{
			{TeamID: public.NewTeamID(), DeleteAfter: now.Add(-time.Minute)},
		},
	}
	iamjobs.Register(offlineReg, offlinePurger, nil, iamjobs.Options{
		Now: func() time.Time { return now },
	})
	if err := offlineReg.Validate(5 * time.Minute); err != nil {
		t.Fatalf("offline Registry.Validate failed: %v", err)
	}
	if err := offlineReg.RunPeriodic(t.Context(), ports.TeamPurgeSweeperID); err == nil {
		t.Fatal("expected sweeper with nil Enqueuer to fail closed when overdue teams exist")
	}
}
