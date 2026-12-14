package jobs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"

	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

//go:noinline
func triggerPeriodicPanicForStackTest() {
	panic("periodic ticker panic boom")
}

func TestPeriodicExecutionAndCleanupOTelMetrics(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)
	reg := NewRegistry()
	reg.SetMeterProvider(prov.MeterProvider)
	reg.DefineQueue(QueueDefault, 4)
	reg.DefineQueue("work_exec", 4)

	RegisterTask(reg, TaskSpec[workItemArgs]{
		Timeout:  30 * time.Second,
		Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "metrics.fanout"},
		Handle:   func(context.Context, Job[workItemArgs]) error { return nil },
	})

	enq := &inMemBatchEnqueuer{}
	fanoutFail := false
	RegisterFanoutScanner(reg, FanoutSpec[int, string, workItemArgs]{
		ID:       "metrics.fanout",
		Interval: time.Minute,
		Timeout:  20 * time.Second,
		PageSize: 2,
		MaxEmit:  5,
		Enqueuer: enq,
		ScanPage: func(_ context.Context, _ time.Time, cursor, _ int) ([]string, int, bool, error) {
			if fanoutFail {
				return nil, cursor, false, errors.New("scan db error")
			}
			if cursor > 0 {
				return nil, cursor, false, nil
			}
			return []string{"x1"}, 1, false, nil
		},
		BuildJob: func(item string) (workItemArgs, *InsertOpts) {
			return workItemArgs{ItemID: item}, nil
		},
	})

	// Cleanup #1: converges (3 + 3 + 1 = 7 rows deleted, zero budget hit).
	remaining := int64(7)
	RegisterPeriodicCleanup(reg, CleanupSpec{
		ID:         "metrics.cleanup_converge",
		Interval:   time.Minute,
		Timeout:    20 * time.Second,
		BatchLimit: 3,
		MaxBatches: 5,
		DeleteBatch: func(_ context.Context, _ time.Time, limit int) (int64, error) {
			del := min(remaining, int64(limit))
			remaining -= del
			return del, nil
		},
	})

	// Cleanup #2: hits MaxBatches cap (2 * 2 = 4 rows deleted, budget_hit=1).
	RegisterPeriodicCleanup(reg, CleanupSpec{
		ID:         "metrics.cleanup_capped",
		Interval:   time.Minute,
		Timeout:    20 * time.Second,
		BatchLimit: 2,
		MaxBatches: 2,
		DeleteBatch: func(_ context.Context, _ time.Time, limit int) (int64, error) {
			return int64(limit), nil
		},
	})

	// Cleanup #3: deletes 3 rows in batch 1, then errors in batch 2 -> deleted=3, budget_hit=0, runs{failed}=1.
	cleanupFailCalls := 0
	RegisterPeriodicCleanup(reg, CleanupSpec{
		ID:         "metrics.cleanup_fail",
		Interval:   time.Minute,
		Timeout:    20 * time.Second,
		BatchLimit: 3,
		MaxBatches: 5,
		DeleteBatch: func(context.Context, time.Time, int) (int64, error) {
			cleanupFailCalls++
			if cleanupFailCalls == 1 {
				return 3, nil
			}
			return 0, errors.New("cleanup batch failure")
		},
	})

	// Ticker: completed + failed + panicked.
	tickerMode := "ok"
	RegisterPeriodicTicker(reg, TickerSpec{
		ID:       "metrics.ticker",
		Interval: time.Minute,
		Timeout:  20 * time.Second,
		Run: func(context.Context, time.Time) error {
			switch tickerMode {
			case "fail":
				return errors.New("ticker transient err")
			case "panic":
				triggerPeriodicPanicForStackTest()
			}
			return nil
		},
	})

	if err := reg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Execute fanout (1 completed, 1 failed).
	if err := reg.RunPeriodic(t.Context(), "metrics.fanout"); err != nil {
		t.Fatalf("RunPeriodic(fanout ok): %v", err)
	}
	fanoutFail = true
	if err := reg.RunPeriodic(t.Context(), "metrics.fanout"); err == nil {
		t.Fatal("expected fanout error")
	}

	// Execute all 3 cleanups.
	if err := reg.RunPeriodic(t.Context(), "metrics.cleanup_converge"); err != nil {
		t.Fatalf("RunPeriodic(cleanup_converge): %v", err)
	}
	if err := reg.RunPeriodic(t.Context(), "metrics.cleanup_capped"); err != nil {
		t.Fatalf("RunPeriodic(cleanup_capped): %v", err)
	}
	if err := reg.RunPeriodic(t.Context(), "metrics.cleanup_fail"); err == nil {
		t.Fatal("expected cleanup_fail error")
	}

	// Execute ticker completed, failed, and panicked inside otelWorkerMiddleware to verify stack preservation!
	if err := reg.RunPeriodic(t.Context(), "metrics.ticker"); err != nil {
		t.Fatalf("RunPeriodic(ticker ok): %v", err)
	}
	tickerMode = "fail"
	if err := reg.RunPeriodic(t.Context(), "metrics.ticker"); err == nil {
		t.Fatal("expected ticker fail error")
	}
	tickerMode = "panic"
	mw := newOTelWorkerMiddleware(prov.MeterProvider, prov.TracerProvider, nil)
	worker := &tickerDispatcherWorker{reg: reg}
	jobRow := &rivertype.JobRow{ID: 700, Kind: periodicTickerJobKind, Queue: QueueDefault, Attempt: 1, MaxAttempts: 3}
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = mw.Work(t.Context(), jobRow, func(innerCtx context.Context) error {
			return worker.Work(innerCtx, &river.Job[periodicTickerJobArgs]{
				JobRow: jobRow,
				Args:   periodicTickerJobArgs{TickerID: "metrics.ticker"},
			})
		})
	}()
	if recovered != "periodic ticker panic boom" {
		t.Fatalf("recovered panic = %v, want original panic value", recovered)
	}

	// Verify metric metadata (units).
	if m, ok := prov.FindMetric(t, metricPeriodicDuration); !ok || m.Unit != metricUnitSeconds {
		t.Fatalf("%s metric = (present=%v, unit=%q), want unit %q", metricPeriodicDuration, ok, m.Unit, metricUnitSeconds)
	}
	if m, ok := prov.FindMetric(t, metricPeriodicRuns); !ok || m.Unit != metricUnitRun {
		t.Fatalf("%s metric = (present=%v, unit=%q), want unit %q", metricPeriodicRuns, ok, m.Unit, metricUnitRun)
	}
	if m, ok := prov.FindMetric(t, metricCleanupDeleted); !ok || m.Unit != metricUnitRow {
		t.Fatalf("%s metric = (present=%v, unit=%q), want unit %q", metricCleanupDeleted, ok, m.Unit, metricUnitRow)
	}
	if m, ok := prov.FindMetric(t, metricCleanupBudgetHit); !ok || m.Unit != metricUnitHit {
		t.Fatalf("%s metric = (present=%v, unit=%q), want unit %q", metricCleanupBudgetHit, ok, m.Unit, metricUnitHit)
	}

	// Verify total duration observations (2 fanout + 3 cleanup + 3 ticker = 8).
	if got := prov.HistogramCount(t, metricPeriodicDuration); got != 8 {
		t.Fatalf("jobs.periodic.duration count = %d, want 8", got)
	}

	// Verify exact jobs.periodic.runs counters by periodic_id / periodic_kind / outcome.
	for _, tc := range []struct {
		id      string
		kind    PeriodicKind
		outcome string
		want    int64
	}{
		{"metrics.fanout", PeriodicKindFanout, periodicOutcomeCompleted, 1},
		{"metrics.fanout", PeriodicKindFanout, periodicOutcomeFailed, 1},
		{"metrics.cleanup_converge", PeriodicKindCleanup, periodicOutcomeCompleted, 1},
		{"metrics.cleanup_capped", PeriodicKindCleanup, periodicOutcomeCompleted, 1},
		{"metrics.cleanup_fail", PeriodicKindCleanup, periodicOutcomeFailed, 1},
		{"metrics.ticker", PeriodicKindTicker, periodicOutcomeCompleted, 1},
		{"metrics.ticker", PeriodicKindTicker, periodicOutcomeFailed, 1},
		{"metrics.ticker", PeriodicKindTicker, periodicOutcomePanicked, 1},
	} {
		got := prov.CounterInt64(
			t,
			metricPeriodicRuns,
			attribute.String(attrPeriodicID, tc.id),
			attribute.String(attrPeriodicKind, string(tc.kind)),
			attribute.String(attrOutcome, tc.outcome),
		)
		if got != tc.want {
			t.Fatalf("jobs.periodic.runs{%s,%s,%s} = %d, want %d", tc.id, tc.kind, tc.outcome, got, tc.want)
		}
	}

	// Verify cleanup deleted & budget_hit metrics.
	if got := prov.CounterInt64(t, metricCleanupDeleted, attribute.String(attrCleanupID, "metrics.cleanup_converge")); got != 7 {
		t.Fatalf("cleanup_converge deleted = %d, want 7", got)
	}
	if got := prov.CounterInt64(t, metricCleanupBudgetHit, attribute.String(attrCleanupID, "metrics.cleanup_converge")); got != 0 {
		t.Fatalf("cleanup_converge budget_hit = %d, want 0", got)
	}
	if got := prov.CounterInt64(t, metricCleanupDeleted, attribute.String(attrCleanupID, "metrics.cleanup_capped")); got != 4 {
		t.Fatalf("cleanup_capped deleted = %d, want 4", got)
	}
	if got := prov.CounterInt64(t, metricCleanupBudgetHit, attribute.String(attrCleanupID, "metrics.cleanup_capped")); got != 1 {
		t.Fatalf("cleanup_capped budget_hit = %d, want 1", got)
	}
	if got := prov.CounterInt64(t, metricCleanupDeleted, attribute.String(attrCleanupID, "metrics.cleanup_fail")); got != 3 {
		t.Fatalf("cleanup_fail partial deleted = %d, want 3", got)
	}
	if got := prov.CounterInt64(t, metricCleanupBudgetHit, attribute.String(attrCleanupID, "metrics.cleanup_fail")); got != 0 {
		t.Fatalf("cleanup_fail budget_hit = %d, want 0", got)
	}

	// Verify original business panic frame is preserved in OTel span stacktrace (zero recover/re-panic).
	spans := prov.Spans()
	if len(spans) != 1 || len(spans[0].Events) == 0 {
		t.Fatalf("expected 1 panicked span with exception event, got %+v", spans)
	}
	var stackTrace string
	for _, ev := range spans[0].Events {
		for _, kv := range ev.Attributes {
			if kv.Key == semconv.ExceptionStacktraceKey {
				stackTrace = kv.Value.AsString()
			}
		}
	}
	if !strings.Contains(stackTrace, "triggerPeriodicPanicForStackTest") {
		t.Fatalf("expected original periodic panic frame preserved in stacktrace, got:\n%s", stackTrace)
	}
}

func TestPeriodicDispatchedMetricsUnitAndDeduplicationSkip(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)
	rec := newPeriodicMetricsRecorder()
	rec.setMeterProvider(prov.MeterProvider)
	s := &periodicScheduler{metrics: rec}

	dispatches := []plannedDispatchEntry{
		{periodicID: "s.sched", periodicKind: PeriodicKindFanout, trigger: periodicTriggerScheduled},
		{periodicID: "s.catchup", periodicKind: PeriodicKindTicker, trigger: periodicTriggerCatchUp},
		{periodicID: "s.catchup", periodicKind: PeriodicKindTicker, trigger: periodicTriggerCatchUp},
		{periodicID: "s.manual", periodicKind: PeriodicKindCleanup, trigger: periodicTriggerManual},
		{periodicID: "s.dup", periodicKind: PeriodicKindFanout, trigger: periodicTriggerScheduled},
	}
	results := []*rivertype.JobInsertResult{
		{Job: &rivertype.JobRow{ID: 1}},
		{Job: &rivertype.JobRow{ID: 2}},
		{Job: &rivertype.JobRow{ID: 3}},
		{Job: &rivertype.JobRow{ID: 4}},
		{Job: &rivertype.JobRow{ID: 1}, UniqueSkippedAsDuplicate: true},
	}
	s.recordDispatchedMetrics(t.Context(), dispatches, results)

	if m, ok := prov.FindMetric(t, metricPeriodicDispatched); !ok || m.Unit != metricUnitJob {
		t.Fatalf("%s metric = (present=%v, unit=%q), want unit %q", metricPeriodicDispatched, ok, m.Unit, metricUnitJob)
	}
	for _, tc := range []struct {
		id      string
		kind    PeriodicKind
		trigger string
		want    int64
	}{
		{"s.sched", PeriodicKindFanout, periodicTriggerScheduled, 1},
		{"s.catchup", PeriodicKindTicker, periodicTriggerCatchUp, 2},
		{"s.manual", PeriodicKindCleanup, periodicTriggerManual, 1},
		{"s.dup", PeriodicKindFanout, periodicTriggerScheduled, 0},
	} {
		got := prov.CounterInt64(
			t,
			metricPeriodicDispatched,
			attribute.String(attrPeriodicID, tc.id),
			attribute.String(attrPeriodicKind, string(tc.kind)),
			attribute.String(attrTrigger, tc.trigger),
		)
		if got != tc.want {
			t.Fatalf("jobs.periodic.dispatched{%s,%s,%s} = %d, want %d", tc.id, tc.kind, tc.trigger, got, tc.want)
		}
	}
}
