package jobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestPlanClaimedDispatchesSkipMissedAndCatchUp(t *testing.T) {
	t.Parallel()

	cronDaily, err := parseCronSchedule("0 8 * * *")
	if err != nil {
		t.Fatalf("parse cron: %v", err)
	}

	const schedQ = "scheduler"
	s := &periodicScheduler{
		entriesByID: map[string]periodicScheduleEntry{
			"skip.interval": {
				id:              "skip.interval",
				kind:            PeriodicKindFanout,
				queue:           schedQ,
				scheduleSpec:    formatIntervalScheduleSpec(5 * time.Minute),
				interval:        5 * time.Minute,
				schedule:        river.PeriodicInterval(5 * time.Minute),
				missedRunPolicy: MissedRunSkip,
				buildScheduled: func(logicalRunAt *time.Time) (JobArgs, *river.InsertOpts) {
					return fanoutScanJobArgs{ScannerID: "skip.interval", LogicalRunAt: logicalRunAt}, &river.InsertOpts{Queue: schedQ}
				},
				buildManual: func() (JobArgs, *river.InsertOpts) {
					return fanoutScanJobArgs{ScannerID: "skip.interval"}, &river.InsertOpts{Queue: schedQ, UniqueOpts: activeStateUniqueOpts()}
				},
			},
			"catchup.daily": {
				id:              "catchup.daily",
				kind:            PeriodicKindTicker,
				queue:           schedQ,
				scheduleSpec:    formatCronScheduleSpec("0 8 * * *"),
				schedule:        cronDaily,
				missedRunPolicy: MissedRunCatchUp,
				maxCatchUp:      2,
				buildScheduled: func(logicalRunAt *time.Time) (JobArgs, *river.InsertOpts) {
					return periodicTickerJobArgs{TickerID: "catchup.daily", LogicalRunAt: logicalRunAt}, &river.InsertOpts{Queue: schedQ}
				},
				buildManual: func() (JobArgs, *river.InsertOpts) {
					return periodicTickerJobArgs{TickerID: "catchup.daily"}, &river.InsertOpts{Queue: schedQ, UniqueOpts: activeStateUniqueOpts()}
				},
			},
		},
	}

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	pausedAt := now.Add(-time.Hour)
	trigAt := now.Add(-10 * time.Second)

	claimed := []claimedScheduleRow{
		{
			id:        "skip.interval",
			nextRunAt: now.Add(-18 * time.Minute),
		},
		{
			id:        "catchup.daily",
			nextRunAt: time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC),
		},
		{
			id:                 "skip.interval",
			nextRunAt:          now.Add(-time.Hour),
			pausedAt:           &pausedAt,
			triggerRequestedAt: &trigAt,
		},
	}

	params, dispatches, updates, hasMore := s.planClaimedDispatches(claimed, now)
	if !hasMore {
		t.Fatal("expected hasMore=true because catchup.daily had 4 overdue ticks and maxCatchUp=2")
	}
	if len(params) != 4 || len(dispatches) != 4 {
		t.Fatalf("len(insertParams)=%d len(dispatches)=%d, want 4 (1 skip + 2 catchup + 1 manual)", len(params), len(dispatches))
	}
	wantTriggers := []string{periodicTriggerScheduled, periodicTriggerCatchUp, periodicTriggerCatchUp, periodicTriggerManual}
	for i, want := range wantTriggers {
		if dispatches[i].trigger != want {
			t.Fatalf("dispatches[%d].trigger = %q, want %q", i, dispatches[i].trigger, want)
		}
	}
	if len(updates) != 3 {
		t.Fatalf("len(updates) = %d, want 3", len(updates))
	}

	skipUpd := updates[0]
	wantSkipNext := now.Add(2 * time.Minute)
	if !skipUpd.nextRunAt.Equal(wantSkipNext) {
		t.Fatalf("skip nextRunAt = %v, want %v", skipUpd.nextRunAt, wantSkipNext)
	}
	if args, ok := params[0].Args.(fanoutScanJobArgs); !ok || args.LogicalRunAt != nil {
		t.Fatalf("skip args = %#v, want LogicalRunAt=nil", params[0].Args)
	}

	cuUpd := updates[1]
	wantCuNext := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	if !cuUpd.nextRunAt.Equal(wantCuNext) {
		t.Fatalf("catchup nextRunAt = %v, want %v", cuUpd.nextRunAt, wantCuNext)
	}
	cuArgs0, ok0 := params[1].Args.(periodicTickerJobArgs)
	cuArgs1, ok1 := params[2].Args.(periodicTickerJobArgs)
	if !ok0 || !ok1 || cuArgs0.LogicalRunAt == nil || cuArgs1.LogicalRunAt == nil {
		t.Fatalf("expected non-nil LogicalRunAt on catchup args: %#v, %#v", params[1].Args, params[2].Args)
	}
	if !cuArgs0.LogicalRunAt.Equal(time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)) ||
		!cuArgs1.LogicalRunAt.Equal(time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("catchup logical times = [%v, %v], want Dec 11 & Dec 12 08:00", *cuArgs0.LogicalRunAt, *cuArgs1.LogicalRunAt)
	}

	manUpd := updates[2]
	if !manUpd.clearTrigger || !manUpd.nextRunAt.Equal(now.Add(-time.Hour)) {
		t.Fatalf("manual paused update = %+v, want clearTrigger=true and unchanged nextRunAt", manUpd)
	}
	if params[3].InsertOpts == nil || params[3].InsertOpts.UniqueOpts.ByPeriod != 0 || len(params[3].InsertOpts.UniqueOpts.ByState) == 0 {
		t.Fatalf("manual trigger InsertOpts = %+v, want active-state uniqueness without ByPeriod", params[3].InsertOpts)
	}
}

func TestPeriodicRegistrationRejectsInvalidMissedRunPolicyAndCatchUpLimits(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)
	RegisterPeriodicTicker(reg, TickerSpec{
		ID:                "bad.policy.ticker",
		Interval:          time.Minute,
		Timeout:           10 * time.Second,
		MissedRunPolicy:   MissedRunPolicy("invalid"),
		MaxCatchUpPerTick: 500,
		Run:               func(context.Context, time.Time) error { return nil },
	})
	err := reg.Validate(5 * time.Minute)
	if err == nil || !strings.Contains(err.Error(), "missed_run_policy") || !strings.Contains(err.Error(), "max_catch_up_per_tick") {
		t.Fatalf("expected missed_run_policy and max_catch_up_per_tick errors, got: %v", err)
	}
}

func TestBuildRiverConfigLeavesRiverMemoryPeriodicJobsEmpty(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)
	RegisterPeriodicTicker(reg, TickerSpec{
		ID:              "durable.ticker",
		Interval:        time.Minute,
		Timeout:         15 * time.Second,
		MissedRunPolicy: MissedRunCatchUp,
		Run:             func(context.Context, time.Time) error { return nil },
	})

	riverCfg, err := buildRiverConfig(reg, DefaultWorkerConfig())
	if err != nil {
		t.Fatalf("buildRiverConfig failed: %v", err)
	}
	if len(riverCfg.PeriodicJobs) != 0 {
		t.Fatalf("expected riverCfg.PeriodicJobs to be empty (durable PG scheduler owns periodic dispatch), got %d", len(riverCfg.PeriodicJobs))
	}
	entries := reg.snapshotPeriodicEntries()
	if len(entries) != 1 || entries[0].id != "durable.ticker" || entries[0].missedRunPolicy != MissedRunCatchUp || entries[0].maxCatchUp != defaultMaxCatchUpPerTick {
		t.Fatalf("unexpected durable periodic entries: %+v", entries)
	}
}

func TestIsolatedTickerRequiresLeaderAndNoCatalog(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	reg.DefineQueue("scan", 1)
	failure := errors.New("discovery failed")
	RegisterIsolatedTicker(reg, "test.scan", "scan", time.Second, 5*time.Second, func(_ context.Context, pos *int) (bool, error) {
		if *pos == 7 {
			return false, nil
		}
		return false, failure
	})
	cfg := DefaultWorkerConfig()
	cfg.Schema, cfg.PeriodicSchedulerDisabled, cfg.LeaderElectionDisabled = "private_jobs", true, false
	rc, err := buildRiverConfig(reg, cfg)
	if err != nil || len(rc.PeriodicJobs) != 1 || len(reg.snapshotPeriodicEntries()) != 0 {
		t.Fatalf("isolated periodic registration: %+v %v", rc, err)
	}
	for _, mutate := range []func(*WorkerConfig){
		func(c *WorkerConfig) { c.Schema = "public" },
		func(c *WorkerConfig) { c.LeaderElectionDisabled = true },
		func(c *WorkerConfig) { c.PeriodicSchedulerDisabled = false },
		func(c *WorkerConfig) { c.PeriodicSchema = "public" },
	} {
		bad := cfg
		mutate(&bad)
		if _, err := buildRiverConfig(reg, bad); err == nil || !strings.Contains(err.Error(), "isolated tickers") {
			t.Fatalf("accepted unsafe config: %v", err)
		}
	}
	resume := reg.tickerRunners["test.scan"].resume
	if err := resume(t.Context(), nil); !errors.Is(err, failure) || IsSnooze(err) {
		t.Fatalf("first read: %v", err)
	}
	if err := resume(t.Context(), []byte("7")); err != nil {
		t.Fatal(err)
	}
	if err := resume(t.Context(), []byte("invalid")); err == nil || !strings.Contains(err.Error(), "decode ticker cursor") {
		t.Fatalf("invalid output: %v", err)
	}
	if err := reg.RunPeriodic(t.Context(), "test.scan"); err == nil {
		t.Fatal("isolated ticker ran without River")
	}
	RegisterPeriodicTicker(reg, TickerSpec{ID: "shared", Queue: "scan", Interval: time.Minute, Timeout: time.Second, Run: func(context.Context, time.Time) error { return nil }})
	if _, err := buildRiverConfig(reg, cfg); err == nil || !strings.Contains(err.Error(), "isolated tickers") {
		t.Fatalf("mixed catalog: %v", err)
	}
}

func TestResolveExecutionClockPrefersLogicalRunAtForCatchUp(t *testing.T) {
	t.Parallel()

	wall := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	logical := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

	if got := resolveExecutionClock(func() time.Time { return wall }, nil); !got.Equal(wall) {
		t.Fatalf("without logicalRunAt got %v, want %v", got, wall)
	}
	if got := resolveExecutionClock(func() time.Time { return wall }, &logical); !got.Equal(logical) {
		t.Fatalf("with logicalRunAt got %v, want %v", got, logical)
	}
}

func TestPeriodicSchedulerSafeTickOnceRecoversPanicAndLogsStack(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	// pool is nil while sortedIDs is non-empty, forcing a nil-pointer panic inside tickOnce.
	s := &periodicScheduler{
		sortedIDs: []string{"panicking.schedule"},
		logger:    telemetry.NewLogger(&logBuf, slog.LevelInfo),
	}

	processed, hasMore, err := s.safeTickOnce(t.Context())
	if processed != 0 || hasMore || err != nil {
		t.Fatalf("safeTickOnce after panic = (%d, %v, %v), want (0, false, nil)", processed, hasMore, err)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, `"msg":"jobs_periodic_scheduler_tick_panicked"`) ||
		!strings.Contains(logged, `"panic":`) ||
		!strings.Contains(logged, `"stack":`) {
		t.Fatalf("expected structured panic log with panic and stack attrs, got: %s", logged)
	}
}

func TestBuildPeriodicSQLDecouplesPeriodicAndRiverSchemas(t *testing.T) {
	t.Parallel()

	pSchema, rSchema, err := resolvePeriodicSchemas(WithPeriodicSchema("public"), WithRiverSchema("billing_jobs"))
	if err != nil || pSchema != "public" || rSchema != "billing_jobs" {
		t.Fatalf("resolvePeriodicSchemas = (%q, %q, %v), want (public, billing_jobs, nil)", pSchema, rSchema, err)
	}
	if _, _, err := resolvePeriodicSchemas(WithPeriodicSchema("bad-schema")); err == nil {
		t.Fatal("expected invalid periodic_schema to fail")
	}
	if _, _, err := resolvePeriodicSchemas(WithRiverSchema("bad-schema")); err == nil {
		t.Fatal("expected invalid river_schema to fail")
	}

	q := buildPeriodicSQL("ops_meta", "billing_jobs")
	if !strings.Contains(q.listSchedules, `FROM "ops_meta"."sys_periodic_schedules" s`) ||
		!strings.Contains(q.listSchedules, `LEFT JOIN "billing_jobs"."river_job" j`) ||
		!strings.Contains(q.listSchedules, `LEFT JOIN "billing_jobs"."river_queue" q ON q.name = s.queue`) {
		t.Fatalf("unexpected decoupled listSchedules SQL:\n%s", q.listSchedules)
	}
	if !strings.Contains(q.getSchedule, `FROM "ops_meta"."sys_periodic_schedules" s`) ||
		!strings.Contains(q.getSchedule, `LEFT JOIN "billing_jobs"."river_job" j`) ||
		!strings.Contains(q.getSchedule, `LEFT JOIN "billing_jobs"."river_queue" q ON q.name = s.queue`) {
		t.Fatalf("unexpected decoupled getSchedule SQL:\n%s", q.getSchedule)
	}
	if !strings.Contains(q.listRuns, `FROM "billing_jobs"."river_job"`) ||
		!strings.Contains(q.listRuns, `WHERE kind = $1`) ||
		!strings.Contains(q.listRuns, `AND args @> $2::jsonb`) {
		t.Fatalf("unexpected decoupled listRuns SQL:\n%s", q.listRuns)
	}
}

func TestPeriodicJobRunHelpers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   int
		want int
	}{
		{-5, 20},
		{0, 20},
		{1, 1},
		{35, 35},
		{50, 50},
		{120, 50},
	} {
		if got := normalizePeriodicRunLimit(tc.in); got != tc.want {
			t.Fatalf("normalizePeriodicRunLimit(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}

	for _, tc := range []struct {
		kind     PeriodicKind
		wantKind string
		wantKey  string
	}{
		{PeriodicKindFanout, fanoutScanJobKind, "scanner_id"},
		{PeriodicKindCleanup, periodicCleanupJobKind, "cleanup_id"},
		{PeriodicKindTicker, periodicTickerJobKind, "ticker_id"},
	} {
		gotKind, gotKey, err := periodicKindToRiverFilter(tc.kind)
		if err != nil || gotKind != tc.wantKind || gotKey != tc.wantKey {
			t.Fatalf("periodicKindToRiverFilter(%q) = (%q, %q, %v), want (%q, %q, nil)", tc.kind, gotKind, gotKey, err, tc.wantKind, tc.wantKey)
		}
	}
	if _, _, err := periodicKindToRiverFilter(PeriodicKind("bogus")); err == nil {
		t.Fatal("expected unsupported periodic kind to fail")
	}

	if got := parseOptionalLogicalRunAt(""); got != nil {
		t.Fatalf("parseOptionalLogicalRunAt empty = %v, want nil", got)
	}
	if got := parseOptionalLogicalRunAt("not-a-time"); got != nil {
		t.Fatalf("parseOptionalLogicalRunAt invalid = %v, want nil", got)
	}
	gotNano := parseOptionalLogicalRunAt("2026-12-11T10:00:00.123456+02:00")
	wantNano := time.Date(2026, 12, 11, 8, 0, 0, 123456000, time.UTC)
	if gotNano == nil || !gotNano.Equal(wantNano) || gotNano.Location() != time.UTC {
		t.Fatalf("parseOptionalLogicalRunAt nano = %v, want %v UTC", gotNano, wantNano)
	}

	if errs, err := parsePeriodicJobErrors(nil); err != nil || errs != nil {
		t.Fatalf("parsePeriodicJobErrors(nil) = (%+v, %v), want (nil, nil)", errs, err)
	}
	parsed, err := parsePeriodicJobErrors([][]byte{
		[]byte(`{"at":"2026-12-11T10:00:00+02:00","attempt":1,"error":"transient boom","trace":"goroutine 1"}`),
	})
	if err != nil || len(parsed) != 1 || parsed[0].Attempt != 1 || parsed[0].Error != "transient boom" ||
		parsed[0].Trace != "goroutine 1" || !parsed[0].At.Equal(time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("parsePeriodicJobErrors valid = (%+v, %v)", parsed, err)
	}
	if _, err := parsePeriodicJobErrors([][]byte{[]byte(`{invalid`)}); err == nil {
		t.Fatal("expected invalid JSON in parsePeriodicJobErrors to fail")
	}

	if _, _, err := ListPeriodicJobRuns(t.Context(), nil, "test.id", 10); err == nil {
		t.Fatal("expected ListPeriodicJobRuns with nil reader to fail")
	}
}
