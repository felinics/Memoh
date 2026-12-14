package jobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestDurablePeriodicSchedulerPostgres18EndToEndAndRoleGrants(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(migCtx context.Context, cfg db.MigrateConfig) error {
			if err := db.MigrateUp(migCtx, cfg, migrations.FS, "."); err != nil {
				return err
			}
			return MigrateWithConfig(migCtx, cfg, MigrateOptions{
				LockNamespace: "memoh.migrate.river",
				WorkerRoles:   []string{"role_worker"},
				EnqueuerRoles: []string{"role_app_tenant", "role_admin_rw"},
				ReadOnlyRoles: []string{"role_admin_ro", "role_admin_rw", "role_system_ro"},
			})
		},
	})
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	var (
		mu          sync.Mutex
		skipRuns    []time.Time
		catchUpRuns []time.Time
		clockMu     sync.Mutex
		currentNow  = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		currentNow = ts
		clockMu.Unlock()
	}

	reg := NewRegistry()
	reg.DefineQueue("scheduler", 2)
	RegisterPeriodicTicker(reg, TickerSpec{
		ID:              "test.skip_ticker",
		Queue:           "scheduler",
		Interval:        5 * time.Minute,
		Timeout:         30 * time.Second,
		RunOnStart:      false,
		MissedRunPolicy: MissedRunSkip,
		Now:             nowFn,
		Run: func(_ context.Context, ts time.Time) error {
			mu.Lock()
			skipRuns = append(skipRuns, ts)
			mu.Unlock()
			return nil
		},
	})
	RegisterPeriodicTicker(reg, TickerSpec{
		ID:                "test.catchup_daily",
		Queue:             "scheduler",
		Schedule:          "0 8 * * *",
		Interval:          24 * time.Hour,
		Timeout:           30 * time.Second,
		RunOnStart:        false,
		MissedRunPolicy:   MissedRunCatchUp,
		MaxCatchUpPerTick: 2,
		Now:               nowFn,
		Run: func(_ context.Context, ts time.Time) error {
			mu.Lock()
			catchUpRuns = append(catchUpRuns, ts)
			mu.Unlock()
			return nil
		},
	})

	prov := telemetrytest.NewProviders(t)
	cfg := DefaultWorkerConfig()
	cfg.FetchPollInterval = 25 * time.Millisecond
	cfg.FetchCooldown = 10 * time.Millisecond
	cfg.DrainTimeout = 5 * time.Second
	cfg.MeterProvider = prov.MeterProvider
	cfg.TracerProvider = prov.TracerProvider
	client, err := NewWorkerClient(pools.Worker, reg, cfg)
	if err != nil {
		t.Fatalf("NewWorkerClient: %v", err)
	}
	client.scheduler.nowFn = nowFn

	// 1. Initial Sync registers rows and preserves next_run_at across repeated restarts.
	if syncErr := client.scheduler.Sync(ctx); syncErr != nil {
		t.Fatalf("scheduler.Sync: %v", syncErr)
	}
	list, err := ListPeriodicSchedules(ctx, pools.AdminRO)
	if err != nil {
		t.Fatalf("ListPeriodicSchedules(role_admin_ro): %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListPeriodicSchedules len = %d, want 2", len(list))
	}
	initialCatchUpNext := list[0].NextRunAt
	if list[0].ID != "test.catchup_daily" || !initialCatchUpNext.Equal(time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("unexpected initial catchup schedule: %+v", list[0])
	}

	// Simulate worker restart 3 hours later: Sync must preserve persisted next_run_at.
	setNow(time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC))
	if syncErr := client.scheduler.Sync(ctx); syncErr != nil {
		t.Fatalf("second scheduler.Sync: %v", syncErr)
	}
	afterRestart, err := GetPeriodicSchedule(ctx, pools.AdminRO, "test.catchup_daily")
	if err != nil {
		t.Fatalf("GetPeriodicSchedule: %v", err)
	}
	if !afterRestart.NextRunAt.Equal(initialCatchUpNext) {
		t.Fatalf("restart Sync reset next_run_at to %v, want preserved %v", afterRestart.NextRunAt, initialCatchUpNext)
	}

	// 2. Role isolation: role_admin_rw can pause/resume and trigger, but cannot mutate next_run_at or DELETE.
	if pauseErr := pools.AdminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		rec, pErr := SetPeriodicSchedulePausedTx(txCtx, tx, "test.skip_ticker", true, nowFn())
		if pErr != nil {
			return pErr
		}
		if rec.PausedAt == nil {
			t.Fatal("expected PausedAt to be set")
		}
		return nil
	}); pauseErr != nil {
		t.Fatalf("SetPeriodicSchedulePausedTx(pause): %v", pauseErr)
	}

	adminRWConn, err := pgx.Connect(ctx, td.AdminRW)
	if err != nil {
		t.Fatalf("connect role_admin_rw: %v", err)
	}
	t.Cleanup(func() { _ = adminRWConn.Close(context.WithoutCancel(ctx)) })
	_, badUpdErr := adminRWConn.Exec(ctx, `UPDATE public.sys_periodic_schedules SET next_run_at = now() WHERE id = 'test.skip_ticker'`)
	dbtest.AssertSQLState(t, badUpdErr, pgerrcode.InsufficientPrivilege)
	_, badDelErr := adminRWConn.Exec(ctx, `DELETE FROM public.sys_periodic_schedules WHERE id = 'test.skip_ticker'`)
	dbtest.AssertSQLState(t, badDelErr, pgerrcode.InsufficientPrivilege)

	appConn, err := pgx.Connect(ctx, td.App)
	if err != nil {
		t.Fatalf("connect role_app_tenant: %v", err)
	}
	t.Cleanup(func() { _ = appConn.Close(context.WithoutCancel(ctx)) })
	_, appPauseErr := appConn.Exec(ctx, `UPDATE public.sys_periodic_schedules SET paused_at = now() WHERE id = 'test.skip_ticker'`)
	dbtest.AssertSQLState(t, appPauseErr, pgerrcode.InsufficientPrivilege)
	_, appDelErr := appConn.Exec(ctx, `DELETE FROM public.sys_periodic_schedules WHERE id = 'test.skip_ticker'`)
	dbtest.AssertSQLState(t, appDelErr, pgerrcode.InsufficientPrivilege)

	// 3. Jump ahead 3 days (Dec 13 09:00):
	setNow(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	if startErr := client.river.Start(ctx); startErr != nil {
		t.Fatalf("river.Start: %v", startErr)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	})

	n1, err := client.scheduler.TickOnce(ctx)
	if err != nil {
		t.Fatalf("TickOnce #1: %v", err)
	}
	if n1 != 2 {
		t.Fatalf("TickOnce #1 enqueued %d jobs, want 2 (catchup capped at MaxCatchUpPerTick=2; skip paused)", n1)
	}
	n2, err := client.scheduler.TickOnce(ctx)
	if err != nil {
		t.Fatalf("TickOnce #2: %v", err)
	}
	if n2 != 1 {
		t.Fatalf("TickOnce #2 enqueued %d jobs, want 1 (final missed Dec 13 08:00 tick)", n2)
	}
	if waitErr := client.WaitUntilIdle(ctx, 5*time.Second); waitErr != nil {
		t.Fatalf("WaitUntilIdle after catchup: %v", waitErr)
	}

	mu.Lock()
	gotCatchUp := slices.Clone(catchUpRuns)
	gotSkip := slices.Clone(skipRuns)
	mu.Unlock()
	slices.SortFunc(gotCatchUp, func(a, b time.Time) int { return a.Compare(b) })
	wantCatchUp := []time.Time{
		time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC),
	}
	if !slices.EqualFunc(gotCatchUp, wantCatchUp, time.Time.Equal) {
		t.Fatalf("catchUpRuns = %v, want %v", gotCatchUp, wantCatchUp)
	}
	if len(gotSkip) != 0 {
		t.Fatalf("expected paused skip_ticker to have 0 runs, got %v", gotSkip)
	}

	// Verify live River job enrichment via LEFT JOIN public.river_job.
	cuRec, err := GetPeriodicSchedule(ctx, pools.AdminRO, "test.catchup_daily")
	if err != nil {
		t.Fatalf("GetPeriodicSchedule(catchup): %v", err)
	}
	if cuRec.LastEnqueuedJobID == nil || cuRec.LastJobState != JobStateCompleted || cuRec.LastJobFinalizedAt == nil {
		t.Fatalf("expected completed River job enrichment, got: %+v", cuRec)
	}
	if !cuRec.NextRunAt.Equal(time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("catchup NextRunAt = %v, want Dec 14 08:00", cuRec.NextRunAt)
	}

	// 4. Manual trigger on paused schedule executes once without shifting next_run_at and clears trigger_requested_at.
	pausedBefore, err := GetPeriodicSchedule(ctx, pools.AdminRO, "test.skip_ticker")
	if err != nil {
		t.Fatalf("GetPeriodicSchedule(skip): %v", err)
	}
	if trigErr := pools.AdminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, tErr := RequestPeriodicScheduleTriggerTx(txCtx, tx, "test.skip_ticker", nowFn())
		return tErr
	}); trigErr != nil {
		t.Fatalf("RequestPeriodicScheduleTriggerTx: %v", trigErr)
	}
	n3, err := client.scheduler.TickOnce(ctx)
	if err != nil {
		t.Fatalf("TickOnce manual trigger: %v", err)
	}
	if n3 != 1 {
		t.Fatalf("TickOnce manual trigger enqueued %d jobs, want 1", n3)
	}
	if waitErr := client.WaitUntilIdle(ctx, 5*time.Second); waitErr != nil {
		t.Fatalf("WaitUntilIdle after manual trigger: %v", waitErr)
	}
	pausedAfter, err := GetPeriodicSchedule(ctx, pools.AdminRO, "test.skip_ticker")
	if err != nil {
		t.Fatalf("GetPeriodicSchedule(skip after manual): %v", err)
	}
	if pausedAfter.TriggerRequestedAt != nil || !pausedAfter.NextRunAt.Equal(pausedBefore.NextRunAt) || pausedAfter.PausedAt == nil {
		t.Fatalf("manual trigger altered schedule cursor or pause state: before=%+v after=%+v", pausedBefore, pausedAfter)
	}
	mu.Lock()
	skipCount := len(skipRuns)
	mu.Unlock()
	if skipCount != 1 {
		t.Fatalf("expected 1 manual run for paused skip_ticker, got %d", skipCount)
	}

	// 5. Real PG18 EXPLAIN check with role_worker on seeded schedules verifying both partial indexes are chosen.
	if seedErr := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		pgTx := raw.UnwrapGlobalTx(tx)
		for i := range 1500 {
			futureNext := nowFn().Add(time.Duration(i+10) * time.Minute)
			var pausedVal *time.Time
			if i%5 == 0 {
				p := nowFn().Add(-time.Minute)
				pausedVal = &p
			}
			if _, eErr := pgTx.Exec(
				txCtx,
				`INSERT INTO public.sys_periodic_schedules (id, kind, queue, schedule_spec, missed_run_policy, next_run_at, paused_at, updated_at)
				 VALUES ($1, 'ticker', 'scheduler', 'every 5m0s', 'skip', $2, $3, $4)`,
				fmt.Sprintf("seed.schedule.%04d", i), futureNext, pausedVal, nowFn(),
			); eErr != nil {
				return eErr
			}
		}
		return nil
	}); seedErr != nil {
		t.Fatalf("seed schedules for EXPLAIN: %v", seedErr)
	}
	migConn, err := pgx.Connect(ctx, td.Migrator)
	if err != nil {
		t.Fatalf("connect migrator for VACUUM ANALYZE: %v", err)
	}
	if _, vacErr := migConn.Exec(ctx, `VACUUM ANALYZE public.sys_periodic_schedules`); vacErr != nil {
		_ = migConn.Close(ctx)
		t.Fatalf("VACUUM ANALYZE: %v", vacErr)
	}
	_ = migConn.Close(ctx)

	var planLines []string
	claimSQL := buildPeriodicSQL(defaultSchemaName, defaultSchemaName).claimDueOrTriggered
	if explainErr := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		rows, qErr := raw.UnwrapGlobalTx(tx).Query(
			txCtx,
			"EXPLAIN (FORMAT TEXT) "+claimSQL,
			[]string{"test.catchup_daily", "test.skip_ticker"},
			nowFn(),
			periodicClaimBatchLimit,
		)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if sErr := rows.Scan(&line); sErr != nil {
				return sErr
			}
			planLines = append(planLines, line)
		}
		return rows.Err()
	}); explainErr != nil {
		t.Fatalf("EXPLAIN claimDueOrTriggered: %v", explainErr)
	}
	plan := strings.Join(planLines, "\n")
	if strings.Contains(plan, "Seq Scan on sys_periodic_schedules") {
		t.Fatalf("expected index scan on sys_periodic_schedules, got Seq Scan:\n%s", plan)
	}
	if !strings.Contains(plan, "idx_sys_periodic_schedules_due") || !strings.Contains(plan, "idx_sys_periodic_schedules_triggered") {
		t.Fatalf("expected both partial indexes in EXPLAIN plan:\n%s", plan)
	}

	// 6. Atomic rollback: when InsertManyTx fails inside TickOnce, neither river_job nor sys_periodic_schedules advances.
	beforeRollback, err := GetPeriodicSchedule(ctx, pools.AdminRO, "test.catchup_daily")
	if err != nil {
		t.Fatalf("GetPeriodicSchedule before rollback probe: %v", err)
	}
	if trigErr := pools.AdminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, rErr := RequestPeriodicScheduleTriggerTx(txCtx, tx, "test.catchup_daily", nowFn())
		return rErr
	}); trigErr != nil {
		t.Fatalf("RequestPeriodicScheduleTriggerTx for rollback probe: %v", trigErr)
	}
	failingEntry := client.scheduler.entriesByID["test.catchup_daily"]
	failingEntry.buildManual = func() (JobArgs, *river.InsertOpts) {
		return periodicTickerJobArgs{TickerID: "test.catchup_daily"}, &river.InsertOpts{
			Queue: "invalid queue name with spaces",
		}
	}
	client.scheduler.entriesByID["test.catchup_daily"] = failingEntry
	if _, tickErr := client.scheduler.TickOnce(ctx); tickErr == nil {
		t.Fatal("expected TickOnce to fail on invalid manual queue name")
	}
	afterRollback, err := GetPeriodicSchedule(ctx, pools.AdminRO, "test.catchup_daily")
	if err != nil {
		t.Fatalf("GetPeriodicSchedule after rollback probe: %v", err)
	}
	if afterRollback.TriggerRequestedAt == nil || !afterRollback.NextRunAt.Equal(beforeRollback.NextRunAt) {
		t.Fatalf("failed TickOnce did not roll back schedule state: before=%+v after=%+v", beforeRollback, afterRollback)
	}

	// Verify event-driven periodic metrics: 3 committed catch_up dispatches, 1 manual dispatch,
	// 0 emission for the rolled-back manual trigger on test.catchup_daily, and matching completed runs.
	if got := prov.CounterInt64(
		t,
		metricPeriodicDispatched,
		attribute.String(attrPeriodicID, "test.catchup_daily"),
		attribute.String(attrPeriodicKind, string(PeriodicKindTicker)),
		attribute.String(attrTrigger, periodicTriggerCatchUp),
	); got != 3 {
		t.Fatalf("catchup dispatched metric = %d, want 3", got)
	}
	if got := prov.CounterInt64(
		t,
		metricPeriodicDispatched,
		attribute.String(attrPeriodicID, "test.catchup_daily"),
		attribute.String(attrPeriodicKind, string(PeriodicKindTicker)),
		attribute.String(attrTrigger, periodicTriggerManual),
	); got != 0 {
		t.Fatalf("rolled-back manual trigger must emit 0 dispatched metrics, got %d", got)
	}
	if got := prov.CounterInt64(
		t,
		metricPeriodicDispatched,
		attribute.String(attrPeriodicID, "test.skip_ticker"),
		attribute.String(attrPeriodicKind, string(PeriodicKindTicker)),
		attribute.String(attrTrigger, periodicTriggerManual),
	); got != 1 {
		t.Fatalf("skip_ticker manual dispatched metric = %d, want 1", got)
	}
	if got := prov.CounterInt64(
		t,
		metricPeriodicRuns,
		attribute.String(attrPeriodicID, "test.catchup_daily"),
		attribute.String(attrPeriodicKind, string(PeriodicKindTicker)),
		attribute.String(attrOutcome, periodicOutcomeCompleted),
	); got != 3 {
		t.Fatalf("catchup completed runs metric = %d, want 3", got)
	}
	if got := prov.CounterInt64(
		t,
		metricPeriodicRuns,
		attribute.String(attrPeriodicID, "test.skip_ticker"),
		attribute.String(attrPeriodicKind, string(PeriodicKindTicker)),
		attribute.String(attrOutcome, periodicOutcomeCompleted),
	); got != 1 {
		t.Fatalf("skip_ticker completed runs metric = %d, want 1", got)
	}
}

func TestPeriodicJobEnrichmentRunHistoryAndExplainPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(migCtx context.Context, cfg db.MigrateConfig) error {
			if err := db.MigrateUp(migCtx, cfg, migrations.FS, "."); err != nil {
				return err
			}
			return MigrateWithConfig(migCtx, cfg, MigrateOptions{
				LockNamespace: "memoh.migrate.river",
				WorkerRoles:   []string{"role_worker"},
				EnqueuerRoles: []string{"role_app_tenant", "role_admin_rw"},
				ReadOnlyRoles: []string{"role_admin_ro", "role_admin_rw", "role_system_ro"},
			})
		},
	})
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	var (
		clockMu      sync.Mutex
		currentNow   = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
		failAttempts atomic.Int32
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		currentNow = ts
		clockMu.Unlock()
	}

	enq, err := NewEnqueuer(pools.App)
	if err != nil {
		t.Fatalf("NewEnqueuer: %v", err)
	}

	reg := NewRegistry()
	reg.DefineQueue("scheduler", 2)
	reg.DefineQueue(QueueDefault, 2)
	RegisterTask(reg, TaskSpec[pgUniqueJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.unrun_fanout"},
		Handle:   func(context.Context, Job[pgUniqueJobArgs]) error { return nil },
	})
	RegisterFanoutScanner(reg, FanoutSpec[int, string, pgUniqueJobArgs]{
		ID:         "test.unrun_fanout",
		Queue:      "scheduler",
		Interval:   24 * time.Hour,
		Timeout:    15 * time.Second,
		PageSize:   10,
		MaxEmit:    10,
		RunOnStart: new(false),
		Enqueuer:   enq,
		Now:        nowFn,
		ScanPage:   func(context.Context, time.Time, int, int) ([]string, int, bool, error) { return nil, 0, false, nil },
		BuildJob:   func(item string) (pgUniqueJobArgs, *InsertOpts) { return pgUniqueJobArgs{Key: item}, nil },
	})
	RegisterPeriodicTicker(reg, TickerSpec{
		ID:                "test.history_ticker",
		Queue:             "scheduler",
		Schedule:          "0 8 * * *",
		Interval:          24 * time.Hour,
		Timeout:           30 * time.Second,
		RunOnStart:        false,
		MissedRunPolicy:   MissedRunCatchUp,
		MaxCatchUpPerTick: 5,
		Now:               nowFn,
		Run:               func(context.Context, time.Time) error { return nil },
	})
	RegisterPeriodicTicker(reg, TickerSpec{
		ID:              "test.failing_ticker",
		Queue:           "scheduler",
		Interval:        24 * time.Hour,
		Timeout:         30 * time.Second,
		RunOnStart:      false,
		MissedRunPolicy: MissedRunSkip,
		Now:             nowFn,
		Run: func(context.Context, time.Time) error {
			if failAttempts.Add(1) == 1 {
				return errors.New("transient first failure")
			}
			return Cancel(errors.New("terminal second failure"))
		},
	})

	cfg := DefaultWorkerConfig()
	cfg.FetchPollInterval = 25 * time.Millisecond
	cfg.FetchCooldown = 10 * time.Millisecond
	cfg.DrainTimeout = 5 * time.Second
	client, err := NewWorkerClient(pools.Worker, reg, cfg)
	if err != nil {
		t.Fatalf("NewWorkerClient: %v", err)
	}
	client.scheduler.nowFn = nowFn
	if syncErr := client.scheduler.Sync(ctx); syncErr != nil {
		t.Fatalf("scheduler.Sync: %v", syncErr)
	}

	if startErr := client.river.Start(ctx); startErr != nil {
		t.Fatalf("river.Start: %v", startErr)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	})

	// Wait until River's queue maintainer writes the scheduler queue row into river_queue.
	queueDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(queueDeadline) {
		if _, qErr := client.GetQueue(ctx, "scheduler"); qErr == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 1. Verify unrun schedule enrichment (NULL river_job join -> empty LastJobError, non-nil QueueUpdatedAt).
	unrunRec, unrunRuns, err := ListPeriodicJobRuns(ctx, pools.AdminRO, "test.unrun_fanout", 0)
	if err != nil {
		t.Fatalf("ListPeriodicJobRuns(unrun_fanout): %v", err)
	}
	if unrunRec.LastEnqueuedJobID != nil || unrunRec.LastJobAttemptedAt != nil || unrunRec.LastJobError != "" ||
		unrunRec.QueuePausedAt != nil || unrunRec.QueueUpdatedAt == nil || len(unrunRuns) != 0 {
		t.Fatalf("unexpected unrun schedule state: rec=%+v runs=%+v", unrunRec, unrunRuns)
	}

	// 2. Dispatch 3 catch-up runs for test.history_ticker and 1 failing run (2 attempts) for test.failing_ticker.
	setNow(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	if _, tickErr := client.scheduler.TickOnce(ctx); tickErr != nil {
		t.Fatalf("TickOnce(catchup + failing): %v", tickErr)
	}
	// Pause test.unrun_fanout before ticking? It already ran once with Dec 13; wait for worker to process.
	failDeadline := time.Now().Add(8 * time.Second)
	var (
		failJobID int64
		lastRec   PeriodicScheduleRecord
		lastErr   error
	)
	for time.Now().Before(failDeadline) {
		lastRec, lastErr = GetPeriodicSchedule(ctx, pools.AdminRO, "test.failing_ticker")
		if lastErr == nil && lastRec.LastEnqueuedJobID != nil && lastRec.LastJobState == JobStateRetryable && lastRec.LastJobAttempt == 1 {
			failJobID = *lastRec.LastEnqueuedJobID
			break
		}
		if lastErr == nil && lastRec.LastEnqueuedJobID != nil && lastRec.LastJobState == JobStateCancelled && lastRec.LastJobAttempt == 2 {
			failJobID = *lastRec.LastEnqueuedJobID
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if failJobID == 0 {
		t.Fatalf("timed out waiting for test.failing_ticker: lastRec=%+v lastErr=%v", lastRec, lastErr)
	}
	// Trigger immediate second attempt via RetryJob if still retryable so attempt 2 cancels with "terminal second failure".
	if lastRec.LastJobState == JobStateRetryable {
		if _, retryErr := client.RetryJob(ctx, failJobID); retryErr != nil {
			t.Fatalf("RetryJob(failing_ticker): %v", retryErr)
		}
	}
	if waitErr := client.WaitUntilIdle(ctx, 8*time.Second); waitErr != nil {
		t.Fatalf("WaitUntilIdle: %v", waitErr)
	}

	// 3. Verify enrichment on completed schedule (empty '{}' errors -> "") and failed schedule (latest error message).
	histRec, histRuns, err := ListPeriodicJobRuns(ctx, pools.AdminRO, "test.history_ticker", 0)
	if err != nil {
		t.Fatalf("ListPeriodicJobRuns(history_ticker): %v", err)
	}
	if histRec.LastJobState != JobStateCompleted || histRec.LastJobAttemptedAt == nil || histRec.LastJobFinalizedAt == nil ||
		histRec.LastJobError != "" || histRec.QueueUpdatedAt == nil || histRec.QueuePausedAt != nil {
		t.Fatalf("unexpected history_ticker schedule enrichment: %+v", histRec)
	}
	if len(histRuns) != 3 {
		t.Fatalf("history_ticker run count = %d, want 3", len(histRuns))
	}
	wantLogical := []time.Time{
		time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC),
	}
	for i, run := range histRuns {
		if i > 0 && run.JobID >= histRuns[i-1].JobID {
			t.Fatalf("runs not ordered by id DESC: runs[%d].JobID=%d >= runs[%d].JobID=%d", i, run.JobID, i-1, histRuns[i-1].JobID)
		}
		if run.State != JobStateCompleted || run.Attempt != 1 || run.MaxAttempts != periodicMaxAttempts ||
			run.AttemptedAt == nil || run.FinalizedAt == nil || len(run.AttemptedBy) == 0 || len(run.Errors) != 0 {
			t.Fatalf("unexpected history_ticker run[%d]: %+v", i, run)
		}
		if run.LogicalRunAt == nil || !run.LogicalRunAt.Equal(wantLogical[i]) {
			t.Fatalf("run[%d].LogicalRunAt = %v, want %v", i, run.LogicalRunAt, wantLogical[i])
		}
	}
	// Verify explicit limit bounds returned runs.
	_, cappedRuns, err := ListPeriodicJobRuns(ctx, pools.AdminRO, "test.history_ticker", 2)
	if err != nil || len(cappedRuns) != 2 || cappedRuns[0].JobID != histRuns[0].JobID || cappedRuns[1].JobID != histRuns[1].JobID {
		t.Fatalf("ListPeriodicJobRuns(limit=2) = (%+v, %v), want top 2 runs", cappedRuns, err)
	}

	failRec, failRuns, err := ListPeriodicJobRuns(ctx, pools.AdminRO, "test.failing_ticker", 10)
	if err != nil {
		t.Fatalf("ListPeriodicJobRuns(failing_ticker): %v", err)
	}
	if failRec.LastJobState != JobStateCancelled || failRec.LastJobAttempt != 2 ||
		failRec.LastJobAttemptedAt == nil || failRec.LastJobFinalizedAt == nil ||
		!strings.Contains(failRec.LastJobError, "terminal second failure") {
		t.Fatalf("unexpected failing_ticker enrichment: %+v", failRec)
	}
	if len(failRuns) != 1 || len(failRuns[0].Errors) != 2 {
		t.Fatalf("expected 1 failing run with 2 attempt errors, got: %+v", failRuns)
	}
	if failRuns[0].Errors[0].Attempt != 1 || !strings.Contains(failRuns[0].Errors[0].Error, "transient first failure") ||
		failRuns[0].Errors[1].Attempt != 2 || !strings.Contains(failRuns[0].Errors[1].Error, "terminal second failure") {
		t.Fatalf("unexpected failing run errors: %+v", failRuns[0].Errors)
	}

	// Verify fanout schedule run history matches via args @> {"scanner_id": ...}.
	_, fanoutRuns, err := ListPeriodicJobRuns(ctx, pools.AdminRO, "test.unrun_fanout", 10)
	if err != nil || len(fanoutRuns) != 1 || fanoutRuns[0].State != JobStateCompleted {
		t.Fatalf("ListPeriodicJobRuns(unrun_fanout after tick) = (%+v, %v), want 1 completed run", fanoutRuns, err)
	}

	// Verify ErrPeriodicScheduleNotFound for unknown schedule ID.
	if _, _, nfErr := ListPeriodicJobRuns(ctx, pools.AdminRO, "test.does_not_exist", 20); !errors.Is(nfErr, ErrPeriodicScheduleNotFound) {
		t.Fatalf("ListPeriodicJobRuns unknown err = %v, want ErrPeriodicScheduleNotFound", nfErr)
	}

	// 4. Pause queue -> QueuePausedAt surfaces on GetPeriodicSchedule, ListPeriodicSchedules (role_admin_ro),
	//    AND SetPeriodicSchedulePausedTx / RequestPeriodicScheduleTriggerTx (role_admin_rw).
	if pErr := client.PauseQueue(ctx, "scheduler"); pErr != nil {
		t.Fatalf("PauseQueue(scheduler): %v", pErr)
	}
	pausedList, err := ListPeriodicSchedules(ctx, pools.AdminRO)
	if err != nil || len(pausedList) != 3 {
		t.Fatalf("ListPeriodicSchedules(paused queue) = (%d, %v), want 3", len(pausedList), err)
	}
	for _, rec := range pausedList {
		if rec.QueuePausedAt == nil || rec.QueueUpdatedAt == nil {
			t.Fatalf("expected QueuePausedAt & QueueUpdatedAt populated for %s while queue paused: %+v", rec.ID, rec)
		}
	}
	if rwErr := pools.AdminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		pRec, pErr := SetPeriodicSchedulePausedTx(txCtx, tx, "test.history_ticker", true, nowFn())
		if pErr != nil {
			return pErr
		}
		if pRec.PausedAt == nil || pRec.QueuePausedAt == nil || pRec.QueueUpdatedAt == nil {
			return fmt.Errorf("SetPeriodicSchedulePausedTx missing queue enrichment: %+v", pRec)
		}
		tRec, tErr := RequestPeriodicScheduleTriggerTx(txCtx, tx, "test.history_ticker", nowFn())
		if tErr != nil {
			return tErr
		}
		if tRec.TriggerRequestedAt == nil || tRec.QueuePausedAt == nil {
			return fmt.Errorf("RequestPeriodicScheduleTriggerTx missing queue enrichment: %+v", tRec)
		}
		return nil
	}); rwErr != nil {
		t.Fatalf("role_admin_rw periodic mutations with river_queue join: %v", rwErr)
	}
	if rErr := client.ResumeQueue(ctx, "scheduler"); rErr != nil {
		t.Fatalf("ResumeQueue(scheduler): %v", rErr)
	}
	resumedRec, err := GetPeriodicSchedule(ctx, pools.AdminRO, "test.history_ticker")
	if err != nil || resumedRec.QueuePausedAt != nil || resumedRec.QueueUpdatedAt == nil {
		t.Fatalf("expected QueuePausedAt cleared after ResumeQueue, got: (%+v, %v)", resumedRec, err)
	}

	// 5. Real PG18 EXPLAIN as role_admin_ro over 1,600+ mixed river_job rows verifying river_job_args_index (GIN)
	//    is selected with zero Seq Scan.
	if seedErr := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		pgTx := raw.UnwrapGlobalTx(tx)
		for i := range 1600 {
			kind := periodicTickerJobKind
			argsJSON := fmt.Sprintf(`{"ticker_id":"seed.ticker.%04d"}`, i)
			switch {
			case i >= 1400:
				kind = periodicCleanupJobKind
				argsJSON = fmt.Sprintf(`{"cleanup_id":"seed.cleanup.%04d"}`, i)
			case i >= 1200:
				kind = fanoutScanJobKind
				argsJSON = fmt.Sprintf(`{"scanner_id":"seed.fanout.%04d"}`, i)
			}
			if _, iErr := pgTx.Exec(
				txCtx,
				`INSERT INTO public.river_job (state, attempt, max_attempts, kind, queue, priority, args, metadata, created_at, scheduled_at, finalized_at)
				 VALUES ('completed', 1, 3, $1, 'scheduler', 1, $2::jsonb, '{}'::jsonb, $3, $3, $3)`,
				kind,
				argsJSON,
				nowFn().Add(-time.Duration(i+1)*time.Minute),
			); iErr != nil {
				return iErr
			}
		}
		return nil
	}); seedErr != nil {
		t.Fatalf("seed river_job rows for EXPLAIN: %v", seedErr)
	}
	migConn, err := pgx.Connect(ctx, td.Migrator)
	if err != nil {
		t.Fatalf("connect migrator for VACUUM ANALYZE river_job: %v", err)
	}
	if _, vacErr := migConn.Exec(ctx, `VACUUM ANALYZE public.river_job`); vacErr != nil {
		_ = migConn.Close(ctx)
		t.Fatalf("VACUUM ANALYZE public.river_job: %v", vacErr)
	}
	_ = migConn.Close(ctx)

	listRunsSQL := buildPeriodicSQL(defaultSchemaName, defaultSchemaName).listRuns
	rows, err := raw.UnwrapGlobalReader(pools.AdminRO).Query(
		ctx,
		"EXPLAIN (FORMAT TEXT) "+listRunsSQL,
		periodicTickerJobKind,
		`{"ticker_id":"test.history_ticker"}`,
		defaultPeriodicRunHistoryLimit,
	)
	if err != nil {
		t.Fatalf("EXPLAIN listRuns as role_admin_ro: %v", err)
	}
	var planLines []string
	for rows.Next() {
		var line string
		if sErr := rows.Scan(&line); sErr != nil {
			rows.Close()
			t.Fatalf("scan EXPLAIN line: %v", sErr)
		}
		planLines = append(planLines, line)
	}
	rows.Close()
	if rErr := rows.Err(); rErr != nil {
		t.Fatalf("iterate EXPLAIN lines: %v", rErr)
	}
	plan := strings.Join(planLines, "\n")
	t.Logf("EXPLAIN listRuns as role_admin_ro:\n%s", plan)
	if strings.Contains(plan, "Seq Scan on river_job") {
		t.Fatalf("expected GIN index scan on river_job, got Seq Scan:\n%s", plan)
	}
	if !strings.Contains(plan, "river_job_args_index") {
		t.Fatalf("expected river_job_args_index in EXPLAIN plan:\n%s", plan)
	}
	// Confirm ListPeriodicJobRuns still isolates exact 3 runs for test.history_ticker among 1,600+ seeded rows.
	_, postSeedRuns, err := ListPeriodicJobRuns(ctx, pools.AdminRO, "test.history_ticker", 50)
	if err != nil || len(postSeedRuns) != 3 {
		t.Fatalf("ListPeriodicJobRuns after seeding = (%d, %v), want 3", len(postSeedRuns), err)
	}
}
