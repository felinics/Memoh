package jobs

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type (
	sampleJobArgs struct {
		EventID string `json:"event_id"`
	}

	stubSQLStateError struct {
		code string
	}
)

func (e stubSQLStateError) Error() string    { return "pg error " + e.code }
func (e stubSQLStateError) SQLState() string { return e.code }

func (sampleJobArgs) Kind() string { return "test.traced_job" }

func (sampleJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{
		Queue:       QueueDomainEvents,
		MaxAttempts: 5,
		Tags:        []string{"traced"},
		Unique: &UniqueOpts{
			ByArgs:   true,
			ByPeriod: time.Minute,
			ByQueue:  true,
			ByState:  []JobState{JobStateAvailable, JobStatePending, JobStateRunning, JobStateScheduled},
		},
	}
}

func TestWorkerConfigValidateAndRiverWiring(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	if got := reg.Queues()[QueueDomainEvents]; got != 12 {
		t.Fatalf("default domain_events queue workers = %d, want 12", got)
	}
	qCustom := reg.DefineQueue("custom_events", 6)
	RegisterTask(reg, TaskSpec[sampleJobArgs]{
		Timeout:  30 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "unit test traced job"},
		Handle:   func(context.Context, Job[sampleJobArgs]) error { return nil },
	})
	if qCustom.Name() != "custom_events" || qCustom.IsZero() {
		t.Fatalf("unexpected custom Queue handle: %+v", qCustom)
	}

	cfg := DefaultWorkerConfig()
	if cfg.CompletedJobRetentionPeriod != defaultCompletedJobRetentionPeriod {
		t.Fatalf("DefaultWorkerConfig CompletedJobRetentionPeriod = %v, want %v", cfg.CompletedJobRetentionPeriod, defaultCompletedJobRetentionPeriod)
	}
	cfg.DefaultQueueWorkers = 24
	cfg.QueueWorkers = map[string]int{QueueDomainEvents: 32}
	cfg.FetchPollInterval = 500 * time.Millisecond
	cfg.FetchCooldown = 150 * time.Millisecond
	cfg.JobTimeout = 2 * time.Minute
	cfg.RescueStuckJobsAfter = 5 * time.Minute
	cfg.DrainTimeout = 25 * time.Second

	riverCfg, err := buildRiverConfig(reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfig failed: %v", err)
	}
	if !riverCfg.PollOnly {
		t.Fatal("expected PollOnly=true for transaction-pooling compatibility")
	}
	if len(riverCfg.Middleware) != 1 {
		t.Fatalf("expected 1 OTel worker middleware in riverCfg.Middleware, got %d", len(riverCfg.Middleware))
	}
	if riverCfg.Queues[QueueDefault].MaxWorkers != 24 {
		t.Fatalf("default queue MaxWorkers = %d, want 24", riverCfg.Queues[QueueDefault].MaxWorkers)
	}
	if riverCfg.Queues[QueueScheduler].MaxWorkers != defaultSchedulerQueueWorkers {
		t.Fatalf("scheduler queue MaxWorkers = %d, want %d", riverCfg.Queues[QueueScheduler].MaxWorkers, defaultSchedulerQueueWorkers)
	}
	if riverCfg.Queues[QueueMaintenance].MaxWorkers != defaultMaintenanceQueueWorkers {
		t.Fatalf("maintenance queue MaxWorkers = %d, want %d", riverCfg.Queues[QueueMaintenance].MaxWorkers, defaultMaintenanceQueueWorkers)
	}
	if riverCfg.Queues["custom_events"].MaxWorkers != 6 {
		t.Fatalf("custom_events MaxWorkers = %d, want 6", riverCfg.Queues["custom_events"].MaxWorkers)
	}
	if riverCfg.Queues[QueueDomainEvents].MaxWorkers != 32 {
		t.Fatalf("overridden domain_events MaxWorkers = %d, want 32", riverCfg.Queues[QueueDomainEvents].MaxWorkers)
	}
	if riverCfg.FetchPollInterval != 500*time.Millisecond ||
		riverCfg.FetchCooldown != 150*time.Millisecond ||
		riverCfg.JobTimeout != 2*time.Minute ||
		riverCfg.RescueStuckJobsAfter != 5*time.Minute ||
		riverCfg.SoftStopTimeout != 25*time.Second ||
		riverCfg.CompletedJobRetentionPeriod != defaultCompletedJobRetentionPeriod {
		t.Fatalf("unexpected river.Config timing fields: %+v", riverCfg)
	}

	// Zero retention defaults to 24h; -1 disables pruning; other negative values are rejected.
	zeroRetention := cfg
	zeroRetention.CompletedJobRetentionPeriod = 0
	if zeroCfg, zErr := buildRiverConfig(reg, zeroRetention); zErr != nil || zeroCfg.CompletedJobRetentionPeriod != defaultCompletedJobRetentionPeriod {
		t.Fatalf("zero CompletedJobRetentionPeriod = (%+v, %v), want default 24h", zeroCfg, zErr)
	}
	disabledRetention := cfg
	disabledRetention.CompletedJobRetentionPeriod = -1
	if disCfg, dErr := buildRiverConfig(reg, disabledRetention); dErr != nil || disCfg.CompletedJobRetentionPeriod != -1 {
		t.Fatalf("-1 CompletedJobRetentionPeriod = (%+v, %v), want -1", disCfg, dErr)
	}
	badRetention := cfg
	badRetention.CompletedJobRetentionPeriod = -5 * time.Second
	if err := badRetention.Validate(); err == nil {
		t.Fatal("expected Validate to reject negative completed_job_retention_period != -1")
	}

	// Rescue must not restart a job within its execution window.
	badRescue := cfg
	badRescue.RescueStuckJobsAfter = badRescue.JobTimeout
	if err := badRescue.Validate(); err == nil {
		t.Fatal("expected Validate to fail when rescue_stuck_jobs_after <= job_timeout")
	}

	// Unregistered queue override must fail fast.
	badOverride := cfg
	badOverride.QueueWorkers = map[string]int{"typo_queue": 4}
	if _, err := buildRiverConfig(reg, badOverride); err == nil {
		t.Fatal("expected buildRiverConfig to reject unregistered queue in queue_workers")
	}
}

func TestOTelWorkerMiddlewareLinksMetadataTraceAndRecordsMetricsAndErrors(t *testing.T) {
	prov := telemetrytest.NewProviders(t)
	prov.InstallGlobal(t)

	reg := NewRegistry()
	reg.DefineQueue(QueueDomainEvents, 4)
	RegisterTask(reg, TaskSpec[sampleJobArgs]{
		Timeout:  30 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "unit test OTel worker middleware"},
		Handle:   func(context.Context, Job[sampleJobArgs]) error { return nil },
	})

	var logBuf bytes.Buffer
	cfg := DefaultWorkerConfig()
	cfg.Logger = telemetry.NewLogger(&logBuf, slog.LevelInfo)
	riverCfg, err := buildRiverConfig(reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfig failed: %v", err)
	}
	mw, ok := riverCfg.Middleware[0].(rivertype.WorkerMiddleware)
	if !ok {
		t.Fatalf("expected rivertype.WorkerMiddleware, got %T", riverCfg.Middleware[0])
	}

	// Capture an upstream producer traceparent + tracestate + request_id automatically into River Metadata (never EncodedArgs)
	// and apply InsertPolicy() automatically with ZERO registry attached to Client.
	wantReqID := telemetry.NewRequestID().String()
	prodCtx, prodSpan := prov.TracerProvider.Tracer("producer").Start(telemetry.WithRequestID(t.Context(), wantReqID), "publish_event")
	tsState, err := trace.ParseTraceState("vendor=val1")
	if err != nil {
		t.Fatalf("ParseTraceState: %v", err)
	}
	prodCtx = trace.ContextWithSpanContext(prodCtx, prodSpan.SpanContext().WithTraceState(tsState))
	client := &Client{}
	rOpts := client.buildRiverInsertOpts(prodCtx, sampleJobArgs{}, nil)
	prodSpan.End()
	prov.ResetSpans()

	if rOpts == nil || len(rOpts.Metadata) == 0 {
		t.Fatalf("expected automatic trace Metadata on River InsertOpts, got %+v", rOpts)
	}
	if !strings.Contains(string(rOpts.Metadata), `"request_id":"`+wantReqID+`"`) {
		t.Fatalf("expected request_id %q in River Metadata, got %s", wantReqID, rOpts.Metadata)
	}
	if rOpts.Queue != QueueDomainEvents || rOpts.MaxAttempts != 5 || len(rOpts.Tags) != 1 || rOpts.Tags[0] != "traced" || !rOpts.UniqueOpts.ByArgs || rOpts.UniqueOpts.ByPeriod != time.Minute || !rOpts.UniqueOpts.ByQueue || len(rOpts.UniqueOpts.ByState) != 4 {
		t.Fatalf("expected InsertPolicy defaults propagated into river.InsertOpts without registry, got %+v", rOpts)
	}

	encodedArgs, err := json.Marshal(sampleJobArgs{EventID: "evt-1"})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	jobRow := &rivertype.JobRow{
		ID:          42,
		Kind:        "test.traced_job",
		Queue:       QueueDomainEvents,
		EncodedArgs: encodedArgs,
		Metadata:    rOpts.Metadata,
	}

	// The worker starts a separate trace linked to both the producer (via Metadata) and the ambient span.
	ambientCtx, ambientSpan := prov.TracerProvider.Tracer("worker_runner").Start(t.Context(), "ambient_poll")
	ambientTraceID := ambientSpan.SpanContext().TraceID()

	var innerSawValidSpan bool
	var innerReqID string
	if err := mw.Work(ambientCtx, jobRow, func(innerCtx context.Context) error {
		innerSawValidSpan = trace.SpanFromContext(innerCtx).SpanContext().IsValid()
		innerReqID = telemetry.RequestIDFromContext(innerCtx)
		return nil
	}); err != nil {
		t.Fatalf("mw.Work(success) unexpected error: %v", err)
	}
	ambientSpan.End()
	if !innerSawValidSpan {
		t.Fatal("expected doInner to receive active consumer span on ctx")
	}
	if innerReqID != wantReqID {
		t.Fatalf("doInner RequestIDFromContext = %q, want %q", innerReqID, wantReqID)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, `"request_id":"`+wantReqID+`"`) ||
		!strings.Contains(logged, `"linked_trace_id":"`+prodSpan.SpanContext().TraceID().String()+`"`) {
		t.Fatalf("expected request_id and linked_trace_id in river_job_executed log, got: %s", logged)
	}

	boom := errors.New("downstream timeout")
	if err := mw.Work(t.Context(), jobRow, func(context.Context) error {
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("mw.Work(failure) err = %v, want %v", err, boom)
	}

	spans := prov.Spans()
	if len(spans) != 3 {
		t.Fatalf("exported spans = %d, want 3 (ok consumer + ambient + failed consumer)", len(spans))
	}

	okSpan := spans[0]
	if okSpan.Name != "river.work/test.traced_job" {
		t.Fatalf("span name = %q, want river.work/test.traced_job", okSpan.Name)
	}
	if okSpan.SpanKind != trace.SpanKindConsumer {
		t.Fatalf("span kind = %v, want SpanKindConsumer", okSpan.SpanKind)
	}
	if okSpan.Parent.IsValid() {
		t.Fatalf("expected consumer span to be a fresh root span (no parent), got Parent=%v", okSpan.Parent)
	}
	if okSpan.SpanContext.TraceID() == ambientTraceID || okSpan.SpanContext.TraceID() == prodSpan.SpanContext().TraceID() {
		t.Fatalf("expected fresh consumer TraceID distinct from ambient (%s) and producer (%s), got %s", ambientTraceID, prodSpan.SpanContext().TraceID(), okSpan.SpanContext.TraceID())
	}
	var linkedProducer, linkedAmbient bool
	for _, lnk := range okSpan.Links {
		if lnk.SpanContext.TraceID() == prodSpan.SpanContext().TraceID() {
			linkedProducer = true
			if lnk.SpanContext.TraceState().Get("vendor") != "val1" {
				t.Fatalf("expected tracestate vendor=val1 preserved in link, got %v", lnk.SpanContext.TraceState())
			}
		}
		if lnk.SpanContext.TraceID() == ambientTraceID {
			linkedAmbient = true
		}
	}
	if !linkedProducer || !linkedAmbient {
		t.Fatalf("expected span links to producer (%v) and ambient (%v), got links=%+v", linkedProducer, linkedAmbient, okSpan.Links)
	}
	attrs := make(map[attribute.Key]string, len(okSpan.Attributes))
	for _, kv := range okSpan.Attributes {
		attrs[kv.Key] = kv.Value.AsString()
	}
	if attrs["messaging.system.name"] != "river" ||
		attrs["messaging.destination.name"] != QueueDomainEvents ||
		attrs["messaging.operation.name"] != "process" ||
		attrs[telemetry.AttrRequestID] != wantReqID {
		t.Fatalf("unexpected messaging attributes: %v", attrs)
	}

	errSpan := spans[2]
	if errSpan.Status.Code != codes.Error {
		t.Fatalf("failed job span Status.Code = %v, want codes.Error", errSpan.Status.Code)
	}
	if len(errSpan.Events) == 0 {
		t.Fatal("expected span.RecordError exception event on failed job span")
	}

	foundDuration := prov.HasMetric(t, "messaging.process.duration")
	foundErrors := prov.HasMetric(t, "messaging.process.errors")
	if !foundDuration || !foundErrors {
		t.Fatalf("expected both messaging.process.duration (%v) and messaging.process.errors (%v) metrics", foundDuration, foundErrors)
	}
}

func TestOTelWorkerMiddlewareOutcomesAndPanicRecovery(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)

	var logBuf bytes.Buffer
	reg := NewRegistry()
	reg.DefineQueue("critical", 2)
	cfg := DefaultWorkerConfig()
	cfg.MeterProvider = prov.MeterProvider
	cfg.TracerProvider = prov.TracerProvider
	cfg.Logger = telemetry.NewLogger(&logBuf, slog.LevelInfo)

	riverCfg, err := buildRiverConfig(reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfig failed: %v", err)
	}
	mw, ok := riverCfg.Middleware[0].(rivertype.WorkerMiddleware)
	if !ok {
		t.Fatalf("expected rivertype.WorkerMiddleware, got %T", riverCfg.Middleware[0])
	}

	// 1. completed
	if err := mw.Work(t.Context(), &rivertype.JobRow{ID: 1, Kind: "k.ok", Queue: "critical", Attempt: 1, MaxAttempts: 3}, func(context.Context) error {
		return nil
	}); err != nil {
		t.Fatalf("completed work error = %v", err)
	}

	// 2. retried
	_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 2, Kind: "k.retry", Queue: "critical", Attempt: 1, MaxAttempts: 3}, func(context.Context) error {
		return errors.New("transient")
	})

	// 3. discarded
	_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 3, Kind: "k.discard", Queue: "critical", Attempt: 3, MaxAttempts: 3}, func(context.Context) error {
		return errors.New("permanent")
	})

	// 4. cancelled
	_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 4, Kind: "k.cancel", Queue: "critical", Attempt: 1, MaxAttempts: 3}, func(context.Context) error {
		return Cancel(errors.New("abort"))
	})

	// 5. panicked (must record span error + metrics + re-panic)
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 5, Kind: "k.panic", Queue: "critical", Attempt: 1, MaxAttempts: 3}, func(context.Context) error {
			panic("nil pointer boom")
		})
	}()
	if recovered != "nil pointer boom" {
		t.Fatalf("expected panic to be re-panicked, got %v", recovered)
	}

	spans := prov.Spans()
	if len(spans) != 5 {
		t.Fatalf("exported spans = %d, want 5", len(spans))
	}
	panicSpan := spans[4]
	if panicSpan.Status.Code != codes.Error || len(panicSpan.Events) == 0 {
		t.Fatalf("expected panicked span to record error status and exception event, got status=%v events=%+v", panicSpan.Status, panicSpan.Events)
	}

	if outcomesMetric, ok := prov.FindMetric(t, "messaging.river.job.outcomes"); !ok || outcomesMetric.Unit != "{job}" {
		t.Fatalf("messaging.river.job.outcomes = (present=%v, unit=%q), want present with unit {job}", ok, outcomesMetric.Unit)
	}
	if durationCount := prov.HistogramCount(t, "messaging.process.duration"); durationCount != 5 {
		t.Fatalf("expected 5 duration observations (including panic), got %d", durationCount)
	}
	for _, tc := range []struct {
		kind    string
		outcome string
	}{
		{"k.ok", "completed"},
		{"k.retry", "retried"},
		{"k.discard", "discarded"},
		{"k.cancel", "cancelled"},
		{"k.panic", "panicked"},
	} {
		if got := prov.CounterInt64(
			t,
			"messaging.river.job.outcomes",
			attribute.String("messaging.river.job.kind", tc.kind),
			attribute.String("outcome", tc.outcome),
		); got != 1 {
			t.Fatalf("expected outcome[%s/%s]=1, got %d", tc.kind, tc.outcome, got)
		}
	}

	assertRiverJobExecutedLogs(t, logBuf.String())
}

func assertRiverJobExecutedLogs(t *testing.T, raw string) {
	t.Helper()
	type jobLog struct {
		Level      string  `json:"level"`
		Msg        string  `json:"msg"`
		JobKind    string  `json:"job_kind"`
		JobID      int64   `json:"job_id"`
		Queue      string  `json:"queue"`
		Attempt    int     `json:"attempt"`
		DurationMs float64 `json:"duration_ms"`
		Outcome    string  `json:"outcome"`
		TraceID    string  `json:"trace_id"`
		SpanID     string  `json:"span_id"`
		Error      string  `json:"error"`
	}
	dec := jsontext.NewDecoder(strings.NewReader(raw))
	byKind := make(map[string]jobLog)
	for {
		var rec jobLog
		if err := json.UnmarshalDecode(dec, &rec); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("decode river_job_executed log: %v", err)
		}
		if rec.Msg == "river_job_executed" {
			byKind[rec.JobKind] = rec
		}
	}
	wantLevels := map[string]struct {
		level   string
		outcome string
		hasErr  bool
	}{
		"k.ok":      {level: "INFO", outcome: "completed", hasErr: false},
		"k.retry":   {level: "WARN", outcome: "retried", hasErr: true},
		"k.discard": {level: "ERROR", outcome: "discarded", hasErr: true},
		"k.cancel":  {level: "WARN", outcome: "cancelled", hasErr: true},
		"k.panic":   {level: "ERROR", outcome: "panicked", hasErr: true},
	}
	for kind, want := range wantLevels {
		got, ok := byKind[kind]
		if !ok {
			t.Fatalf("missing river_job_executed log for %s (raw: %s)", kind, raw)
		}
		if got.Level != want.level || got.Outcome != want.outcome || got.Queue != "critical" || got.JobID <= 0 || got.TraceID == "" || got.SpanID == "" {
			t.Fatalf("unexpected river_job_executed log for %s: %+v", kind, got)
		}
		if want.hasErr && got.Error == "" {
			t.Fatalf("expected non-empty error field for %s: %+v", kind, got)
		}
	}
}

func TestControlFlowHelpers(t *testing.T) {
	t.Parallel()

	if IsSnooze(nil) || IsCancel(nil) {
		t.Fatal("nil error must not match Snooze or Cancel")
	}
	sn := Snooze(15 * time.Second)
	if !IsSnooze(sn) || IsCancel(sn) {
		t.Fatalf("Snooze(15s) unexpected classification: isSnooze=%v isCancel=%v", IsSnooze(sn), IsCancel(sn))
	}
	if !IsSnooze(Snooze(-5 * time.Second)) {
		t.Fatal("negative Snooze duration must clamp to 0 without panicking")
	}

	rootErr := errors.New("bad request")
	cn := Cancel(rootErr)
	if !IsCancel(cn) || IsSnooze(cn) || !errors.Is(cn, rootErr) {
		t.Fatalf("Cancel(rootErr) unexpected classification: isCancel=%v isSnooze=%v wraps=%v", IsCancel(cn), IsSnooze(cn), errors.Is(cn, rootErr))
	}
	if !IsCancel(Cancel(nil)) {
		t.Fatal("Cancel(nil) must still produce a valid cancel error")
	}
	if !IsCancel(river.JobCancel(rootErr)) {
		t.Fatal("IsCancel must recognize raw river.JobCancel errors")
	}
}

func TestMergeTaskInsertOptsPolicyAndOverrides(t *testing.T) {
	t.Parallel()

	// Base policy comes straight from JobArgs.InsertPolicy() with zero Registry.
	base := mergeTaskInsertOpts(sampleJobArgs{}, nil)
	if base.Queue != QueueDomainEvents || base.MaxAttempts != 5 || len(base.Tags) != 1 || base.Tags[0] != "traced" || base.Unique == nil || !base.Unique.ByArgs {
		t.Fatalf("unexpected base InsertPolicy merge: %+v", base)
	}

	// Non-zero caller overrides take precedence while preserving unspecified policy fields.
	sched := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	over := mergeTaskInsertOpts(sampleJobArgs{}, &InsertOpts{
		Queue:       "override_q",
		Priority:    2,
		MaxAttempts: 9,
		ScheduledAt: sched,
		Tags:        []string{"urgent", "retry"},
		Unique:      &UniqueOpts{ByQueue: true},
	})
	if over.Queue != "override_q" || over.Priority != 2 || over.MaxAttempts != 9 || !over.ScheduledAt.Equal(sched) {
		t.Fatalf("unexpected overridden fields: %+v", over)
	}
	if len(over.Tags) != 2 || over.Tags[0] != "urgent" || over.Tags[1] != "retry" {
		t.Fatalf("unexpected overridden Tags: %v", over.Tags)
	}
	if over.Unique == nil || !over.Unique.ByQueue || over.Unique.ByArgs {
		t.Fatalf("unexpected overridden Unique: %+v", over.Unique)
	}
}

func TestMigrateWithConfigValidationAndPoolConfig(t *testing.T) {
	t.Parallel()

	invalidCfg := db.DefaultMigrateConfig()
	if err := MigrateWithConfig(t.Context(), invalidCfg); err == nil {
		t.Fatal("expected MigrateWithConfig to reject empty DSN")
	}

	cfg := db.DefaultMigrateConfig()
	cfg.DSN = config.NewSecret("postgres://role_migrator:pw@127.0.0.1:5432/app?sslmode=disable")
	cfg.ConnectTimeout = 7 * time.Second
	cfg.LockTimeout = 9 * time.Second
	cfg.StatementTimeout = 2 * time.Minute
	cfg.TLSAllowTLS12 = true

	poolCfg := buildMigratorPoolConfig(cfg)
	if poolCfg.MaxConns != 2 || poolCfg.MinConns != 0 || poolCfg.PoolName != "migrator" || !poolCfg.DisablePoolStats {
		t.Fatalf("unexpected migrator pool bounds: max=%d min=%d name=%q disableStats=%v",
			poolCfg.MaxConns, poolCfg.MinConns, poolCfg.PoolName, poolCfg.DisablePoolStats)
	}
	if poolCfg.DSN.ExposeSecret() != cfg.DSN.ExposeSecret() ||
		poolCfg.ConnectTimeout != cfg.ConnectTimeout ||
		poolCfg.LockTimeout != cfg.LockTimeout ||
		poolCfg.StatementTimeout != cfg.StatementTimeout ||
		!poolCfg.TLSAllowTLS12 {
		t.Fatalf("buildMigratorPoolConfig did not propagate MigrateConfig fields: %+v", poolCfg)
	}
	if err := poolCfg.Validate(); err != nil {
		t.Fatalf("buildMigratorPoolConfig().Validate() failed: %v", err)
	}
}

func TestBuildRiverConfigInheritsRegistryLoggerAndLogsSQLState(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)
	var logBuf bytes.Buffer
	reg := NewRegistry()
	reg.SetLogger(telemetry.NewLogger(&logBuf, slog.LevelInfo))
	reg.DefineQueue(QueueDomainEvents, 2)
	RegisterTask(reg, TaskSpec[sampleJobArgs]{
		Timeout:  5 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "unit test inherited logger"},
		Handle:   func(context.Context, Job[sampleJobArgs]) error { return nil },
	})

	cfg := DefaultWorkerConfig()
	cfg.MeterProvider = prov.MeterProvider
	cfg.TracerProvider = prov.TracerProvider
	// Leave cfg.Logger nil to verify fallback to reg.SetLogger(...).
	riverCfg, err := buildRiverConfig(reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfig failed: %v", err)
	}
	mw, ok := riverCfg.Middleware[0].(*otelWorkerMiddleware)
	if !ok {
		t.Fatalf("unexpected middleware type %T", riverCfg.Middleware[0])
	}

	lockErr := stubSQLStateError{code: "55P03"}
	jobRow := &rivertype.JobRow{ID: 77, Kind: "k.lock", Queue: QueueDomainEvents, Attempt: 1, MaxAttempts: 3}
	if workErr := mw.Work(t.Context(), jobRow, func(context.Context) error { return lockErr }); !errors.Is(workErr, lockErr) {
		t.Fatalf("Work err = %v, want %v", workErr, lockErr)
	}

	if !strings.Contains(logBuf.String(), `"msg":"river_job_executed"`) || !strings.Contains(logBuf.String(), `"sql_state":"55P03"`) {
		t.Fatalf("expected river_job_executed log with sql_state=55P03 via inherited registry logger, got: %s", logBuf.String())
	}
	spans := prov.Spans()
	if len(spans) == 0 {
		t.Fatal("expected job consumer span")
	}
	var sawSpanSQLState bool
	for _, kv := range spans[0].Attributes {
		if kv.Key == "pgx.sql_state" && kv.Value.AsString() == "55P03" {
			sawSpanSQLState = true
		}
	}
	if !sawSpanSQLState {
		t.Fatalf("expected pgx.sql_state=55P03 on job span, got %+v", spans[0].Attributes)
	}
}

func TestOTelWorkerMiddlewareExtractsJobScopeTeamAndUserID(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)
	var logBuf bytes.Buffer
	mw := newOTelWorkerMiddleware(prov.MeterProvider, prov.TracerProvider, telemetry.NewLogger(&logBuf, slog.LevelInfo))

	teamA := uuid.NewV7()
	teamB := uuid.NewV7()
	userB := uuid.NewV7()
	teamC := uuid.NewV7()
	userC := uuid.NewV7()

	cases := []struct {
		name       string
		job        *rivertype.JobRow
		work       func(context.Context) error
		wantTeamID string
		wantUserID string
	}{
		{
			name: "encoded_team_id",
			job: &rivertype.JobRow{
				ID:          101,
				Kind:        "k.team_args",
				Queue:       QueueDomainEvents,
				Attempt:     1,
				MaxAttempts: 3,
				EncodedArgs: []byte(`{"team_id":"` + teamA.String() + `"}`),
			},
			work:       func(context.Context) error { return nil },
			wantTeamID: teamA.String(),
		},
		{
			name: "encoded_scope_team_and_recipient_user",
			job: &rivertype.JobRow{
				ID:          102,
				Kind:        "k.email_args",
				Queue:       QueueDomainEvents,
				Attempt:     1,
				MaxAttempts: 3,
				EncodedArgs: []byte(`{"scope_team_id":"` + teamB.String() + `","recipient_user_id":"` + userB.String() + `"}`),
			},
			work:       func(context.Context) error { return nil },
			wantTeamID: teamB.String(),
			wantUserID: userB.String(),
		},
		{
			name: "diagnostic_tag_fallback",
			job: &rivertype.JobRow{
				ID:          103,
				Kind:        "k.webhook_tags",
				Queue:       QueueDomainEvents,
				Attempt:     1,
				MaxAttempts: 3,
				EncodedArgs: []byte(`{"inbox_id":"` + uuid.NewV7().String() + `"}`),
			},
			work: func(ctx context.Context) error {
				telemetry.SetDiagnosticTags(ctx, map[string]string{
					"team_id": teamC.String(),
					"user_id": userC.String(),
				})
				return nil
			},
			wantTeamID: teamC.String(),
			wantUserID: userC.String(),
		},
		{
			name: "invalid_and_nil_uuids_ignored",
			job: &rivertype.JobRow{
				ID:          104,
				Kind:        "k.invalid_ids",
				Queue:       QueueDomainEvents,
				Attempt:     1,
				MaxAttempts: 3,
				EncodedArgs: []byte(`{"team_id":"00000000-0000-0000-0000-000000000000","user_id":"not-a-uuid"}`),
			},
			work: func(ctx context.Context) error {
				telemetry.SetDiagnosticTags(ctx, map[string]string{
					"team_id": "tm_not_raw_uuid",
				})
				return nil
			},
		},
	}

	for _, tc := range cases {
		if err := mw.Work(t.Context(), tc.job, tc.work); err != nil {
			t.Fatalf("%s: Work error = %v", tc.name, err)
		}
	}

	logsByKind := decodeJobScopeLogs(t, logBuf.String())
	spans := prov.Spans()
	if len(spans) != len(cases) {
		t.Fatalf("spans = %d, want %d", len(spans), len(cases))
	}
	for i, tc := range cases {
		rec, ok := logsByKind[tc.job.Kind]
		if !ok {
			t.Fatalf("%s: missing river_job_executed log", tc.name)
		}
		if rec.TeamID != tc.wantTeamID || rec.UserID != tc.wantUserID {
			t.Fatalf("%s: log scope = (team=%q user=%q), want (team=%q user=%q)", tc.name, rec.TeamID, rec.UserID, tc.wantTeamID, tc.wantUserID)
		}
		var gotSpanTenant string
		for _, kv := range spans[i].Attributes {
			if kv.Key == telemetry.AttrTenantID {
				gotSpanTenant = kv.Value.AsString()
			}
		}
		if gotSpanTenant != tc.wantTeamID {
			t.Fatalf("%s: span tenant.id = %q, want %q", tc.name, gotSpanTenant, tc.wantTeamID)
		}
	}
}

func decodeJobScopeLogs(t *testing.T, raw string) map[string]struct {
	JobKind string `json:"job_kind"`
	TeamID  string `json:"team_id"`
	UserID  string `json:"user_id"`
} {
	t.Helper()
	type recType struct {
		Msg     string `json:"msg"`
		JobKind string `json:"job_kind"`
		TeamID  string `json:"team_id"`
		UserID  string `json:"user_id"`
	}
	out := make(map[string]struct {
		JobKind string `json:"job_kind"`
		TeamID  string `json:"team_id"`
		UserID  string `json:"user_id"`
	})
	dec := jsontext.NewDecoder(strings.NewReader(raw))
	for {
		var rec recType
		if err := json.UnmarshalDecode(dec, &rec); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("decode log: %v", err)
		}
		if rec.Msg == "river_job_executed" {
			out[rec.JobKind] = struct {
				JobKind string `json:"job_kind"`
				TeamID  string `json:"team_id"`
				UserID  string `json:"user_id"`
			}{JobKind: rec.JobKind, TeamID: rec.TeamID, UserID: rec.UserID}
		}
	}
	return out
}
