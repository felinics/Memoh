package jobs

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type (
	workItemArgs struct {
		ItemID string `json:"item_id"`
	}

	zeroPolicyArgs struct {
		ID string `json:"id"`
	}

	undeclaredQueueArgs struct {
		ID string `json:"id"`
	}

	emptyQueueArgs struct {
		ID string `json:"id"`
	}

	unregisteredTargetArgs struct {
		ID string `json:"id"`
	}

	sweeperNoUniqueArgs struct {
		ID string `json:"id"`
	}

	sweeperNoPeriodArgs struct {
		ID string `json:"id"`
	}

	sweeperNoDiscardedArgs struct {
		ID string `json:"id"`
	}

	sweeperNoCancelledArgs struct {
		ID string `json:"id"`
	}

	inMemBatchEnqueuer struct {
		items  []BatchItem
		seen   map[string]int64
		nextID int64
		failAt int
		calls  int
	}
)

func (workItemArgs) Kind() string           { return "test.work_item" }
func (zeroPolicyArgs) Kind() string         { return "test.zero_policy" }
func (undeclaredQueueArgs) Kind() string    { return "test.undeclared_queue" }
func (emptyQueueArgs) Kind() string         { return "test.empty_queue" }
func (unregisteredTargetArgs) Kind() string { return "test.unregistered_target" }
func (sweeperNoUniqueArgs) Kind() string    { return "test.sweeper_no_unique" }
func (sweeperNoPeriodArgs) Kind() string    { return "test.sweeper_no_period" }
func (sweeperNoDiscardedArgs) Kind() string { return "test.sweeper_no_discarded" }
func (sweeperNoCancelledArgs) Kind() string { return "test.sweeper_no_cancelled" }

func (workItemArgs) InsertPolicy() InsertOpts {
	return InsertOpts{
		Queue:       "work_exec",
		MaxAttempts: 3,
		Unique: &UniqueOpts{
			ByArgs:   true,
			ByPeriod: time.Hour,
			ByState:  SweeperCooldownUniqueStates(),
		},
	}
}

func (zeroPolicyArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: "zero_q", MaxAttempts: 0}
}

func (undeclaredQueueArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: "not_defined_queue", MaxAttempts: 3}
}

func (emptyQueueArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: "", MaxAttempts: 3}
}

func (unregisteredTargetArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 3}
}

func (sweeperNoUniqueArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: "work_exec", MaxAttempts: 3}
}

func (sweeperNoPeriodArgs) InsertPolicy() InsertOpts {
	return InsertOpts{
		Queue:       "work_exec",
		MaxAttempts: 3,
		Unique:      &UniqueOpts{ByArgs: true, ByState: SweeperCooldownUniqueStates()},
	}
}

func (sweeperNoDiscardedArgs) InsertPolicy() InsertOpts {
	return InsertOpts{
		Queue:       "work_exec",
		MaxAttempts: 3,
		Unique: &UniqueOpts{
			ByArgs:   true,
			ByPeriod: time.Hour,
			ByState:  []JobState{JobStateAvailable, JobStateRunning, JobStateRetryable, JobStateCancelled},
		},
	}
}

func (sweeperNoCancelledArgs) InsertPolicy() InsertOpts {
	return InsertOpts{
		Queue:       "work_exec",
		MaxAttempts: 3,
		Unique: &UniqueOpts{
			ByArgs:   true,
			ByPeriod: time.Hour,
			ByState:  []JobState{JobStateAvailable, JobStateRunning, JobStateRetryable, JobStateDiscarded},
		},
	}
}

func (e *inMemBatchEnqueuer) Insert(context.Context, JobArgs, *InsertOpts) (InsertResult, error) {
	e.nextID++
	return InsertResult{JobID: e.nextID}, nil
}

func (e *inMemBatchEnqueuer) InsertTx(context.Context, db.WriteTx, JobArgs, *InsertOpts) (InsertResult, error) {
	e.nextID++
	return InsertResult{JobID: e.nextID}, nil
}

func (e *inMemBatchEnqueuer) InsertMany(_ context.Context, items []BatchItem) (BatchResult, error) {
	e.calls++
	if e.failAt > 0 && e.calls == e.failAt {
		return BatchResult{}, errors.New("synthetic batch insert error")
	}
	if e.seen == nil {
		e.seen = make(map[string]int64)
	}
	res := BatchResult{Results: make([]InsertResult, len(items))}
	for i, it := range items {
		rawBytes, err := json.Marshal(it.Args)
		if err != nil {
			return BatchResult{}, err
		}
		key := it.Args.Kind() + "|" + string(rawBytes)
		if it.Opts != nil && it.Opts.Unique != nil && it.Opts.Unique.ByArgs {
			if existingID, dup := e.seen[key]; dup {
				res.Deduplicated++
				res.Results[i] = InsertResult{JobID: existingID, Deduplicated: true}
				continue
			}
		}
		e.nextID++
		id := e.nextID
		e.seen[key] = id
		e.items = append(e.items, it)
		res.Inserted++
		res.Results[i] = InsertResult{JobID: id}
	}
	return res, nil
}

func (e *inMemBatchEnqueuer) InsertManyTx(ctx context.Context, _ db.WriteTx, items []BatchItem) (BatchResult, error) {
	return e.InsertMany(ctx, items)
}

func TestRegisterTaskOnDiscardSemantics(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	reg.DefineQueue("work_exec", 4)

	var (
		discardCalls   int
		discardCtxOK   bool
		discardHasDL   bool
		discardLastErr error
		discardJobID   int64
	)

	var handlerErr error
	RegisterTask(reg, TaskSpec[workItemArgs]{
		Timeout:  30 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(_ context.Context, _ Job[workItemArgs]) error {
			return handlerErr
		},
		OnDiscard: func(ctx context.Context, job Job[workItemArgs], lastErr error) error {
			discardCalls++
			discardCtxOK = ctx.Err() == nil
			_, discardHasDL = ctx.Deadline()
			discardLastErr = lastErr
			discardJobID = job.ID
			return nil
		},
	})

	if err := reg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}

	// 1. Transient error on attempt 1 of 3 must NOT trigger OnDiscard.
	handlerErr = errors.New("transient 503")
	if err := reg.Execute(t.Context(), workItemArgs{ItemID: "1"}, ExecMeta{ID: 10, Attempt: 1, MaxAttempts: 3}); err == nil {
		t.Fatal("expected error from attempt 1")
	}
	if discardCalls != 0 {
		t.Fatalf("OnDiscard called on retryable attempt 1: %d", discardCalls)
	}

	// 2. Snooze even on final attempt must NOT trigger OnDiscard.
	handlerErr = Snooze(10 * time.Second)
	if err := reg.Execute(t.Context(), workItemArgs{ItemID: "1"}, ExecMeta{ID: 10, Attempt: 3, MaxAttempts: 3}); !IsSnooze(err) {
		t.Fatalf("expected snooze error, got %v", err)
	}
	if discardCalls != 0 {
		t.Fatalf("OnDiscard called on Snooze: %d", discardCalls)
	}

	// 3. Cancel on attempt 1 MUST trigger OnDiscard with detached non-canceled 5s context even if parent ctx is canceled.
	canceledCtx, cancelParent := context.WithCancel(t.Context())
	cancelParent()
	permErr := errors.New("invalid tax id")
	handlerErr = Cancel(permErr)
	err := reg.Execute(canceledCtx, workItemArgs{ItemID: "2"}, ExecMeta{ID: 20, Attempt: 1, MaxAttempts: 3})
	if !IsCancel(err) || !errors.Is(err, permErr) {
		t.Fatalf("expected Cancel(permErr), got %v", err)
	}
	if discardCalls != 1 || !discardCtxOK || !discardHasDL || discardJobID != 20 || !errors.Is(discardLastErr, permErr) {
		t.Fatalf("unexpected OnDiscard state on Cancel: calls=%d ctxOK=%v hasDL=%v id=%d err=%v",
			discardCalls, discardCtxOK, discardHasDL, discardJobID, discardLastErr)
	}

	// 4. Exhausted attempts (Attempt >= MaxAttempts) MUST trigger OnDiscard even on expired ctx.
	exhaustErr := errors.New("downstream unreachable")
	handlerErr = exhaustErr
	err = reg.Execute(canceledCtx, workItemArgs{ItemID: "3"}, ExecMeta{ID: 30, Attempt: 3, MaxAttempts: 3})
	if !errors.Is(err, exhaustErr) {
		t.Fatalf("expected exhaustErr, got %v", err)
	}
	if discardCalls != 2 || !discardCtxOK || !discardHasDL || discardJobID != 30 {
		t.Fatalf("unexpected OnDiscard state on exhaustion: calls=%d ctxOK=%v hasDL=%v id=%d",
			discardCalls, discardCtxOK, discardHasDL, discardJobID)
	}
}

func TestFanoutScannerPaginationBudgetAndOTelMetrics(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)

	var logBuf bytes.Buffer
	reg := NewRegistry()
	reg.SetMeterProvider(prov.MeterProvider)
	reg.SetLogger(telemetry.NewLogger(&logBuf, slog.LevelInfo))
	reg.DefineQueue(QueueDefault, 2)
	q := reg.DefineQueue("work_exec", 4)
	RegisterTask(reg, TaskSpec[workItemArgs]{
		Timeout:  30 * time.Second,
		Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.scan_items"},
		Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
	})

	allItems := []string{"a", "b", "c", "d", "e", "f"}
	enq := &inMemBatchEnqueuer{}
	RegisterFanoutScanner(reg, FanoutSpec[int, string, workItemArgs]{
		ID:       "test.scan_items",
		Interval: time.Minute,
		Timeout:  20 * time.Second,
		PageSize: 2,
		MaxEmit:  5,
		Enqueuer: enq,
		ScanPage: func(_ context.Context, _ time.Time, cursor, limit int) ([]string, int, bool, error) {
			if cursor >= len(allItems) {
				return nil, cursor, false, nil
			}
			end := min(cursor+limit, len(allItems))
			return allItems[cursor:end], end, end < len(allItems), nil
		},
		BuildJob: func(item string) (workItemArgs, *InsertOpts) {
			return workItemArgs{ItemID: item}, &InsertOpts{
				Queue:  q.Name(),
				Unique: &UniqueOpts{ByArgs: true},
			}
		},
	})

	if err := reg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}

	// Run 1: scans 5 of 6 items (2+2+1), emits 5, hits MaxEmit budget (hasMore=true).
	if err := reg.RunPeriodic(t.Context(), "test.scan_items"); err != nil {
		t.Fatalf("RunPeriodic #1 failed: %v", err)
	}
	if len(enq.items) != 5 {
		t.Fatalf("emitted count = %d, want 5", len(enq.items))
	}

	// Run 2: skips deduplicated a..e without starving item f, emitting f (total 6).
	if err := reg.RunPeriodic(t.Context(), "test.scan_items"); err != nil {
		t.Fatalf("RunPeriodic #2 failed: %v", err)
	}
	if len(enq.items) != 6 {
		t.Fatalf("emitted count after run #2 = %d, want 6", len(enq.items))
	}

	// Run 3: all 6 items deduplicated cleanly with zero new emissions and no budget hit.
	if err := reg.RunPeriodic(t.Context(), "test.scan_items"); err != nil {
		t.Fatalf("RunPeriodic #3 failed: %v", err)
	}
	if len(enq.items) != 6 {
		t.Fatalf("emitted count after dedup run #3 = %d, want 6", len(enq.items))
	}

	scannerAttr := attribute.String(attrScannerID, "test.scan_items")
	scanned := prov.CounterInt64(t, "jobs.fanout.scanned", scannerAttr)
	emitted := prov.CounterInt64(t, "jobs.fanout.emitted", scannerAttr)
	dedup := prov.CounterInt64(t, "jobs.fanout.deduplicated", scannerAttr)
	budgetHit := prov.CounterInt64(t, "jobs.fanout.budget_hit", scannerAttr)
	if scanned != 17 || emitted != 6 || dedup != 11 || budgetHit != 1 {
		t.Fatalf("unexpected fanout metrics: scanned=%d emitted=%d dedup=%d budgetHit=%d", scanned, emitted, dedup, budgetHit)
	}
	if !strings.Contains(logBuf.String(), `"level":"WARN"`) || !strings.Contains(logBuf.String(), `"msg":"jobs_fanout_budget_hit"`) {
		t.Fatalf("expected WARN jobs_fanout_budget_hit log, got: %s", logBuf.String())
	}
}

func TestFanoutScannerMaxEmitCountsEmittedAndCapsMaxScanned(t *testing.T) {
	t.Parallel()

	t.Run("deduplicated_head_does_not_starve_tail", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		reg.DefineQueue("custom_sched", 2)
		reg.DefineQueue("work_exec", 4)
		RegisterTask(reg, TaskSpec[workItemArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.head_of_line"},
			Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
		})

		enq := &inMemBatchEnqueuer{}
		allItems := []string{"d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8", "n1", "n2", "n3", "n4"}
		for _, dup := range allItems[:8] {
			_, _ = enq.InsertMany(t.Context(), []BatchItem{{
				Args: workItemArgs{ItemID: dup},
				Opts: &InsertOpts{Unique: &UniqueOpts{ByArgs: true}},
			}})
		}
		initialCount := len(enq.items)

		RegisterFanoutScanner(reg, FanoutSpec[int, string, workItemArgs]{
			ID:       "test.head_of_line",
			Queue:    "custom_sched",
			Interval: time.Minute,
			Timeout:  20 * time.Second,
			PageSize: 3,
			MaxEmit:  3,
			Enqueuer: enq,
			ScanPage: func(_ context.Context, _ time.Time, cursor, limit int) ([]string, int, bool, error) {
				if cursor >= len(allItems) {
					return nil, cursor, false, nil
				}
				end := min(cursor+limit, len(allItems))
				return allItems[cursor:end], end, end < len(allItems), nil
			},
			BuildJob: func(item string) (workItemArgs, *InsertOpts) {
				return workItemArgs{ItemID: item}, &InsertOpts{Unique: &UniqueOpts{ByArgs: true}}
			},
		})
		if err := reg.Validate(10 * time.Minute); err != nil {
			t.Fatalf("Validate failed: %v", err)
		}
		entries := reg.snapshotPeriodicEntries()
		if len(entries) != 1 || entries[0].queue != "custom_sched" {
			t.Fatalf("expected custom_sched queue on fanout periodic entry, got %+v", entries)
		}
		if err := reg.RunPeriodic(t.Context(), "test.head_of_line"); err != nil {
			t.Fatalf("RunPeriodic failed: %v", err)
		}
		if gotNew := len(enq.items) - initialCount; gotNew != 3 {
			t.Fatalf("newly emitted = %d, want exact MaxEmit 3", gotNew)
		}
	})

	t.Run("all_skipped_rows_stop_at_max_scanned_safety_cap", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		reg.DefineQueue(QueueDefault, 2)
		reg.DefineQueue("work_exec", 4)
		RegisterTask(reg, TaskSpec[workItemArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.scan_cap"},
			Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
		})

		enq := &inMemBatchEnqueuer{}
		_, _ = enq.InsertMany(t.Context(), []BatchItem{{
			Args: workItemArgs{ItemID: "always-dup"},
			Opts: &InsertOpts{Unique: &UniqueOpts{ByArgs: true}},
		}})

		var totalScanned int
		RegisterFanoutScanner(reg, FanoutSpec[int, string, workItemArgs]{
			ID:       "test.scan_cap",
			Interval: time.Minute,
			Timeout:  20 * time.Second,
			PageSize: 50,
			MaxEmit:  5, // maxScanned = max(5*10, 1000) = 1000
			Enqueuer: enq,
			ScanPage: func(_ context.Context, _ time.Time, cursor, limit int) ([]string, int, bool, error) {
				items := make([]string, limit)
				for i := range items {
					items[i] = "always-dup"
				}
				totalScanned += len(items)
				return items, cursor + len(items), true, nil
			},
			BuildJob: func(item string) (workItemArgs, *InsertOpts) {
				return workItemArgs{ItemID: item}, &InsertOpts{Unique: &UniqueOpts{ByArgs: true}}
			},
		})
		if err := reg.RunPeriodic(t.Context(), "test.scan_cap"); err != nil {
			t.Fatalf("RunPeriodic failed: %v", err)
		}
		if totalScanned != minFanoutMaxScanned {
			t.Fatalf("totalScanned = %d, want bounded safety cap %d", totalScanned, minFanoutMaxScanned)
		}
	})
}

func TestPeriodicCleanupAndTickerPrimitives(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)
	reg.DefineQueue("custom_maint", 2)

	remaining := int64(7)
	var cleanupCalls int
	RegisterPeriodicCleanup(reg, CleanupSpec{
		ID:         "test.cleanup_expired",
		Queue:      "custom_maint",
		Interval:   5 * time.Minute,
		Timeout:    45 * time.Second,
		BatchLimit: 3,
		MaxBatches: 5,
		DeleteBatch: func(_ context.Context, _ time.Time, limit int) (int64, error) {
			cleanupCalls++
			del := min(remaining, int64(limit))
			remaining -= del
			return del, nil
		},
	})

	var tickCount int
	var lastTickTime time.Time
	fixedNow := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	RegisterPeriodicTicker(reg, TickerSpec{
		ID:         "test.daily_summary",
		Schedule:   "0 8 * * *",
		Timeout:    30 * time.Second,
		RunOnStart: false,
		Now:        func() time.Time { return fixedNow },
		Run: func(_ context.Context, now time.Time) error {
			tickCount++
			lastTickTime = now
			return nil
		},
	})

	if err := reg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	if !slices.Equal(reg.PeriodicIDs(), []string{"test.cleanup_expired", "test.daily_summary"}) {
		t.Fatalf("PeriodicIDs() = %v", reg.PeriodicIDs())
	}
	entries := reg.snapshotPeriodicEntries()
	if entries[0].queue != "custom_maint" || entries[1].queue != QueueDefault {
		t.Fatalf("unexpected periodic queues: cleanup=%q ticker=%q", entries[0].queue, entries[1].queue)
	}

	if err := reg.RunPeriodic(t.Context(), "test.cleanup_expired"); err != nil {
		t.Fatalf("RunPeriodic(cleanup) failed: %v", err)
	}
	if remaining != 0 || cleanupCalls != 3 {
		t.Fatalf("cleanup state: remaining=%d calls=%d, want 0 and 3", remaining, cleanupCalls)
	}

	if err := reg.RunPeriodic(t.Context(), "test.daily_summary"); err != nil {
		t.Fatalf("RunPeriodic(ticker) failed: %v", err)
	}
	if tickCount != 1 || !lastTickTime.Equal(fixedNow) {
		t.Fatalf("ticker state: count=%d time=%v, want 1 and %v", tickCount, lastTickTime, fixedNow)
	}

	var cleanupLogBuf bytes.Buffer
	reg.SetLogger(telemetry.NewLogger(&cleanupLogBuf, slog.LevelInfo))
	RegisterPeriodicCleanup(reg, CleanupSpec{
		ID:         "test.cleanup_capped",
		Interval:   5 * time.Minute,
		Timeout:    45 * time.Second,
		BatchLimit: 2,
		MaxBatches: 2,
		DeleteBatch: func(_ context.Context, _ time.Time, limit int) (int64, error) {
			return int64(limit), nil
		},
	})
	if err := reg.RunPeriodic(t.Context(), "test.cleanup_capped"); err != nil {
		t.Fatalf("RunPeriodic(cleanup_capped) failed: %v", err)
	}
	if !strings.Contains(cleanupLogBuf.String(), `"level":"WARN"`) || !strings.Contains(cleanupLogBuf.String(), `"msg":"jobs_cleanup_budget_hit"`) {
		t.Fatalf("expected WARN jobs_cleanup_budget_hit log, got: %s", cleanupLogBuf.String())
	}
}

func TestCronScheduleParsingAndNext(t *testing.T) {
	t.Parallel()

	daily, err := parseCronSchedule("0 8 * * *")
	if err != nil {
		t.Fatalf("parse daily cron: %v", err)
	}
	got := daily.Next(time.Date(2026, 6, 10, 7, 59, 30, 0, time.UTC))
	want := time.Date(2026, 6, 10, 8, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("daily Next(07:59:30) = %v, want %v", got, want)
	}
	got2 := daily.Next(want)
	want2 := time.Date(2026, 6, 11, 8, 0, 0, 0, time.UTC)
	if !got2.Equal(want2) {
		t.Fatalf("daily Next(08:00:00) = %v, want %v", got2, want2)
	}
	if period := deriveScheduleUniquePeriod(daily); period != time.Minute {
		t.Fatalf("daily derived ByPeriod = %v, want 1m", period)
	}

	irregular, err := parseCronSchedule("0 9,15,16 * * *")
	if err != nil {
		t.Fatalf("parse irregular cron: %v", err)
	}
	t09 := irregular.Next(time.Date(2026, 6, 10, 8, 59, 0, 0, time.UTC))
	t15 := irregular.Next(t09)
	t16 := irregular.Next(t15)
	tNext09 := irregular.Next(t16)
	if !t09.Equal(time.Date(2026, 6, 10, 9, 0, 0, 0, time.UTC)) ||
		!t15.Equal(time.Date(2026, 6, 10, 15, 0, 0, 0, time.UTC)) ||
		!t16.Equal(time.Date(2026, 6, 10, 16, 0, 0, 0, time.UTC)) ||
		!tNext09.Equal(time.Date(2026, 6, 11, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("irregular cron Next progression = [%v, %v, %v, %v]", t09, t15, t16, tNext09)
	}
	irregPeriod := deriveScheduleUniquePeriod(irregular)
	if irregPeriod != time.Minute {
		t.Fatalf("irregular cron derived ByPeriod = %v, want 1m", irregPeriod)
	}
	if t15.Truncate(irregPeriod).Equal(t16.Truncate(irregPeriod)) {
		t.Fatalf("irregular cron 15:00 and 16:00 collided in same %v UTC bucket", irregPeriod)
	}
	_, cronSpec, cronIntv, cronUnique, errs := resolveTickerSchedule("test.irregular_cron", TickerSpec{
		Schedule: "0 9,15,16 * * *",
		Timeout:  2 * time.Minute,
	})
	if len(errs) != 0 || cronSpec != "cron 0 9,15,16 * * *" || cronIntv != 0 || !cronUnique.ByArgs || cronUnique.ByPeriod != time.Minute || len(cronUnique.ByState) != 0 {
		t.Fatalf("irregular cron resolveTickerSchedule = (%q, %v, %+v, %v), want cron spec + ByArgs=true ByPeriod=1m ByState=nil", cronSpec, cronIntv, cronUnique, errs)
	}
	_, explicitSpec, explicitIntv, explicitUnique, errs := resolveTickerSchedule("test.explicit_cron_period", TickerSpec{
		Schedule: "0 8 * * *",
		Interval: 30 * time.Minute,
		Timeout:  2 * time.Minute,
	})
	if len(errs) != 0 || explicitSpec != "cron 0 8 * * *" || explicitIntv != 0 || !explicitUnique.ByArgs || explicitUnique.ByPeriod != 30*time.Minute || len(explicitUnique.ByState) != 0 {
		t.Fatalf("explicit cron Interval override = (%q, %v, %+v, %v), want ByArgs=true ByPeriod=30m ByState=nil", explicitSpec, explicitIntv, explicitUnique, errs)
	}

	weekday, err := parseCronSchedule("30 9 * * 1-5")
	if err != nil {
		t.Fatalf("parse weekday cron: %v", err)
	}
	gotMon := weekday.Next(time.Date(2026, 6, 12, 9, 30, 0, 0, time.UTC))
	wantMon := time.Date(2026, 6, 15, 9, 30, 0, 0, time.UTC)
	if !gotMon.Equal(wantMon) {
		t.Fatalf("weekday Next = %v, want %v", gotMon, wantMon)
	}

	for _, bad := range []string{"* * *", "60 * * * *", "0 24 * * *", "0 8 * * */0", "0 8 5-2 * *"} {
		if _, err := parseCronSchedule(bad); err == nil {
			t.Fatalf("expected parseCronSchedule(%q) to fail", bad)
		}
	}
}

func TestPeriodicUniqueOptsOverlapPrevention(t *testing.T) {
	t.Parallel()

	wantActiveStates := []rivertype.JobState{
		rivertype.JobStateAvailable,
		rivertype.JobStatePending,
		rivertype.JobStateRunning,
		rivertype.JobStateRetryable,
		rivertype.JobStateScheduled,
	}

	assertActiveMode := func(t *testing.T, label string, u river.UniqueOpts) {
		t.Helper()
		if !u.ByArgs || u.ByPeriod != 0 || !slices.Equal(u.ByState, wantActiveStates) {
			t.Fatalf("%s = {ByArgs:%v ByPeriod:%v ByState:%v}, want active-state uniqueness (ByArgs=true ByPeriod=0 ByState=%v)",
				label, u.ByArgs, u.ByPeriod, u.ByState, wantActiveStates)
		}
		if slices.Contains(u.ByState, rivertype.JobStateCompleted) {
			t.Fatalf("%s active-state uniqueness must exclude completed state", label)
		}
	}

	assertPeriodMode := func(t *testing.T, label string, u river.UniqueOpts, wantPeriod time.Duration) {
		t.Helper()
		if !u.ByArgs || u.ByPeriod != wantPeriod || len(u.ByState) != 0 {
			t.Fatalf("%s = {ByArgs:%v ByPeriod:%v ByState:%v}, want period uniqueness (ByArgs=true ByPeriod=%v ByState=nil)",
				label, u.ByArgs, u.ByPeriod, u.ByState, wantPeriod)
		}
	}

	_, fastSpec, fastIntv, tickerFast, errs := resolveTickerSchedule("ticker.fast", TickerSpec{
		Interval: time.Minute,
		Timeout:  20 * time.Second,
	})
	if len(errs) != 0 || fastSpec != "every 1m0s" || fastIntv != time.Minute {
		t.Fatalf("resolveTickerSchedule(fast) = (%q, %v, %v)", fastSpec, fastIntv, errs)
	}
	assertPeriodMode(t, "ticker(timeout<interval)", tickerFast, time.Minute)

	_, eqSpec, eqIntv, tickerEqual, errs := resolveTickerSchedule("ticker.equal", TickerSpec{
		Interval: 10 * time.Second,
		Timeout:  10 * time.Second,
	})
	if len(errs) != 0 || eqSpec == "" || eqIntv != 10*time.Second {
		t.Fatalf("resolveTickerSchedule(equal) = (%q, %v, %v)", eqSpec, eqIntv, errs)
	}
	assertActiveMode(t, "ticker(timeout==interval)", tickerEqual)

	_, slowSpec, slowIntv, tickerSlow, errs := resolveTickerSchedule("ticker.slow", TickerSpec{
		Interval: 10 * time.Second,
		Timeout:  2 * time.Minute,
	})
	if len(errs) != 0 || slowSpec == "" || slowIntv != 10*time.Second {
		t.Fatalf("resolveTickerSchedule(slow) = (%q, %v, %v)", slowSpec, slowIntv, errs)
	}
	assertActiveMode(t, "ticker(timeout>interval)", tickerSlow)

	_, nextSpec, nextIntv, nextTicker, errs := resolveTickerSchedule("ticker.next", TickerSpec{
		Next:    func(cur time.Time) time.Time { return cur.Add(2 * time.Minute) },
		Timeout: 3 * time.Minute,
	})
	if len(errs) != 0 || nextSpec != scheduleSpecCustom || nextIntv != 0 {
		t.Fatalf("resolveTickerSchedule(next) = (%q, %v, %v)", nextSpec, nextIntv, errs)
	}
	assertPeriodMode(t, "ticker(custom Next)", nextTicker, 2*time.Minute)

	fanoutFast := fanoutInsertOpts("scheduler", 30*time.Second, 5*time.Minute)
	if fanoutFast.Queue != "scheduler" || fanoutFast.MaxAttempts != periodicMaxAttempts {
		t.Fatalf("fanoutFast unexpected queue/attempts: %+v", fanoutFast)
	}
	assertPeriodMode(t, "fanout(timeout<interval)", fanoutFast.UniqueOpts, 5*time.Minute)

	fanoutSlow := fanoutInsertOpts("scheduler", 2*time.Minute, 10*time.Second)
	assertActiveMode(t, "fanout(timeout>interval)", fanoutSlow.UniqueOpts)
	fanoutEq := fanoutInsertOpts("scheduler", time.Minute, time.Minute)
	assertActiveMode(t, "fanout(timeout==interval)", fanoutEq.UniqueOpts)

	cleanupFast := cleanupInsertOpts("maintenance", 2*time.Minute, time.Hour)
	if cleanupFast.Queue != "maintenance" || cleanupFast.MaxAttempts != periodicMaxAttempts {
		t.Fatalf("cleanupFast unexpected queue/attempts: %+v", cleanupFast)
	}
	assertPeriodMode(t, "cleanup(timeout<interval)", cleanupFast.UniqueOpts, time.Hour)

	cleanupSlow := cleanupInsertOpts("maintenance", 2*time.Minute, 30*time.Second)
	assertActiveMode(t, "cleanup(timeout>interval)", cleanupSlow.UniqueOpts)
	cleanupEq := cleanupInsertOpts("maintenance", 2*time.Minute, 2*time.Minute)
	assertActiveMode(t, "cleanup(timeout==interval)", cleanupEq.UniqueOpts)

	cloned := cloneRiverUniqueOpts(tickerSlow)
	cloned.ByState[0] = rivertype.JobStateCompleted
	if tickerSlow.ByState[0] != rivertype.JobStateAvailable {
		t.Fatal("cloneRiverUniqueOpts aliased caller ByState slice")
	}
}

func TestRegistryValidateCatchesMisconfigurations(t *testing.T) {
	t.Parallel()

	t.Run("undeclared_and_zero_worker_queue_and_timeout_exceeding_rescue", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		reg.DefineQueue("zero_q", 0)
		RegisterTask(reg, TaskSpec[zeroPolicyArgs]{
			Timeout:  10 * time.Minute,
			Recovery: Recovery{},
			Handle:   nil,
		})
		err := reg.Validate(10 * time.Minute)
		if err == nil {
			t.Fatal("expected Validate to reject zero-worker queue, timeout >= rescue, maxAttempts <= 0, missing recovery, nil Handle")
		}
		for _, sub := range []string{"maxWorkers > 0", "rescue_stuck_jobs_after", "MaxAttempts", "Recovery.Kind", "Handle"} {
			if !strings.Contains(err.Error(), sub) {
				t.Fatalf("expected Validate error to contain %q, got: %v", sub, err)
			}
		}

		regQueue := NewRegistry()
		RegisterTask(regQueue, TaskSpec[undeclaredQueueArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[undeclaredQueueArgs]) error { return nil },
		})
		RegisterTask(regQueue, TaskSpec[emptyQueueArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "test"},
			Handle:   func(context.Context, Job[emptyQueueArgs]) error { return nil },
		})
		qErr := regQueue.Validate(10 * time.Minute)
		if qErr == nil || !strings.Contains(qErr.Error(), "undeclared") || !strings.Contains(qErr.Error(), "must reference a declared Queue") {
			t.Fatalf("expected Validate to reject undeclared and empty InsertPolicy().Queue, got: %v", qErr)
		}
	})

	t.Run("recovery_policy_validation", func(t *testing.T) {
		t.Parallel()

		reg1 := NewRegistry()
		reg1.DefineQueue("work_exec", 4)
		RegisterTask(reg1, TaskSpec[workItemArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoverySweeper},
			Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
		})
		if err := reg1.Validate(10 * time.Minute); err == nil || !strings.Contains(err.Error(), "Recovery.ScannerID") {
			t.Fatalf("expected missing ScannerID error, got: %v", err)
		}

		reg2 := NewRegistry()
		reg2.DefineQueue("work_exec", 4)
		RegisterTask(reg2, TaskSpec[workItemArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "does.not.exist"},
			Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
		})
		if err := reg2.Validate(10 * time.Minute); err == nil || !strings.Contains(err.Error(), "not a registered periodic job") {
			t.Fatalf("expected unregistered ScannerID error, got: %v", err)
		}

		reg3 := NewRegistry()
		reg3.DefineQueue("work_exec", 4)
		RegisterTask(reg3, TaskSpec[workItemArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryOnDiscard},
			Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
		})
		if err := reg3.Validate(10 * time.Minute); err == nil || !strings.Contains(err.Error(), "non-nil OnDiscard") {
			t.Fatalf("expected missing OnDiscard error, got: %v", err)
		}

		reg4 := NewRegistry()
		reg4.DefineQueue("work_exec", 4)
		RegisterTask(reg4, TaskSpec[workItemArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "   "},
			Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
		})
		if err := reg4.Validate(10 * time.Minute); err == nil || !strings.Contains(err.Error(), "Recovery.Reason") {
			t.Fatalf("expected missing Reason error, got: %v", err)
		}

		// RecoverySweeper tasks must enforce ByArgs + ByPeriod > 0 + Discarded & Cancelled cooldown states.
		for _, tc := range []struct {
			name    string
			wire    func(*Registry)
			wantSub string
		}{
			{
				name: "missing_unique",
				wire: func(r *Registry) {
					RegisterTask(r, TaskSpec[sweeperNoUniqueArgs]{
						Timeout:  30 * time.Second,
						Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.sweeper"},
						Handle:   func(context.Context, Job[sweeperNoUniqueArgs]) error { return nil },
					})
				},
				wantSub: "ByArgs=true and ByPeriod > 0",
			},
			{
				name: "missing_period",
				wire: func(r *Registry) {
					RegisterTask(r, TaskSpec[sweeperNoPeriodArgs]{
						Timeout:  30 * time.Second,
						Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.sweeper"},
						Handle:   func(context.Context, Job[sweeperNoPeriodArgs]) error { return nil },
					})
				},
				wantSub: "ByArgs=true and ByPeriod > 0",
			},
			{
				name: "missing_discarded_state",
				wire: func(r *Registry) {
					RegisterTask(r, TaskSpec[sweeperNoDiscardedArgs]{
						Timeout:  30 * time.Second,
						Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.sweeper"},
						Handle:   func(context.Context, Job[sweeperNoDiscardedArgs]) error { return nil },
					})
				},
				wantSub: "JobStateDiscarded and JobStateCancelled",
			},
			{
				name: "missing_cancelled_state",
				wire: func(r *Registry) {
					RegisterTask(r, TaskSpec[sweeperNoCancelledArgs]{
						Timeout:  30 * time.Second,
						Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.sweeper"},
						Handle:   func(context.Context, Job[sweeperNoCancelledArgs]) error { return nil },
					})
				},
				wantSub: "JobStateDiscarded and JobStateCancelled",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				r := NewRegistry()
				r.DefineQueue(QueueDefault, 2)
				r.DefineQueue("work_exec", 4)
				RegisterPeriodicTicker(r, TickerSpec{
					ID:       "test.sweeper",
					Interval: time.Minute,
					Timeout:  10 * time.Second,
					Run:      func(context.Context, time.Time) error { return nil },
				})
				tc.wire(r)
				if err := r.Validate(10 * time.Minute); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("Validate err = %v, want substring %q", err, tc.wantSub)
				}
			})
		}
	})

	t.Run("duplicate_kind_and_duplicate_periodic_id_and_unregistered_fanout_target", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		reg.DefineQueue(QueueDefault, 2)
		reg.DefineQueue("work_exec", 4)
		RegisterTask(reg, TaskSpec[workItemArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "unit test work item"},
			Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
		})
		RegisterTask(reg, TaskSpec[workItemArgs]{
			Timeout:  30 * time.Second,
			Recovery: Recovery{Kind: RecoveryDisposable, Reason: "duplicate"},
			Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
		})
		RegisterFanoutScanner(reg, FanoutSpec[int, int, unregisteredTargetArgs]{
			ID:       "dup.id",
			Interval: time.Minute,
			Timeout:  20 * time.Second,
			PageSize: 10,
			MaxEmit:  50,
			Enqueuer: &inMemBatchEnqueuer{},
			ScanPage: func(context.Context, time.Time, int, int) ([]int, int, bool, error) { return nil, 0, false, nil },
			BuildJob: func(int) (unregisteredTargetArgs, *InsertOpts) { return unregisteredTargetArgs{}, nil },
		})
		RegisterPeriodicCleanup(reg, CleanupSpec{
			ID:          "dup.id",
			Interval:    time.Minute,
			Timeout:     20 * time.Second,
			BatchLimit:  0,
			MaxBatches:  0,
			DeleteBatch: func(context.Context, time.Time, int) (int64, error) { return 0, nil },
		})
		RegisterPeriodicTicker(reg, TickerSpec{
			ID:       "bad.ticker",
			Schedule: "not a cron",
			Timeout:  10 * time.Second,
			Run:      func(context.Context, time.Time) error { return nil },
		})

		err := reg.Validate(5 * time.Minute)
		if err == nil {
			t.Fatal("expected Validate to catch duplicate kind, duplicate periodic ID, unregistered target, invalid cleanup, bad cron")
		}
		for _, sub := range []string{"duplicate task kind", "unregistered target task kind", "duplicate periodic job ID", "BatchLimit", "MaxBatches", "invalid Schedule"} {
			if !strings.Contains(err.Error(), sub) {
				t.Fatalf("expected Validate error to contain %q, got: %v", sub, err)
			}
		}
	})
}
