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
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

const testDomainEventsQueue = "domain_events"

type (
	sampleJobArgs struct {
		EventID string `json:"event_id"`
	}

	scopedSampleJobArgs struct {
		TenantID string `json:"tenant_id"`
		UserID   string `json:"user_id"`
	}

	panicDiscardArgs struct {
		Label string `json:"label"`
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
		Queue:       testDomainEventsQueue,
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

func (scopedSampleJobArgs) Kind() string { return "test.scoped_job" }

func (scopedSampleJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: testDomainEventsQueue, MaxAttempts: 3}
}

func (a scopedSampleJobArgs) LogScope() (string, string) {
	return a.TenantID, a.UserID
}

func (panicDiscardArgs) Kind() string { return "test.panic_discard" }

func (panicDiscardArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 2}
}

//go:noinline
func triggerBusinessPanicForStackTest() {
	panic("business boom for stack preservation")
}

func TestWorkerConfigValidateAndRiverWiring(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	if len(reg.Queues()) != 0 {
		t.Fatalf("NewRegistry() must start with 0 queues, got %v", reg.Queues())
	}
	reg.DefineQueue(QueueDefault, 24)
	reg.DefineQueue(testDomainEventsQueue, 12)
	qCustom := reg.DefineQueueWithConfig("custom_events", QueueConfig{
		MaxWorkers:        6,
		FetchPollInterval: 100 * time.Millisecond,
		FetchCooldown:     20 * time.Millisecond,
	})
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
	cfg.Schema = "custom_river"
	cfg.LeaderElectionDisabled = true
	cfg.FetchOnlyKnownKinds = true
	cfg.QueueWorkers = map[string]int{testDomainEventsQueue: 32}
	cfg.QueuePolling = map[string]QueuePollingConfig{
		testDomainEventsQueue: {
			FetchPollInterval: 75 * time.Millisecond,
			FetchCooldown:     10 * time.Millisecond,
		},
	}
	cfg.FetchPollInterval = 500 * time.Millisecond
	cfg.FetchCooldown = 150 * time.Millisecond
	cfg.JobTimeout = 2 * time.Minute
	cfg.RescueStuckJobsAfter = 5 * time.Minute
	cfg.DrainTimeout = 25 * time.Second
	cfg.CancelledJobRetentionPeriod = 12 * time.Hour
	cfg.DiscardedJobRetentionPeriod = 48 * time.Hour

	riverCfg, periodicSchema, err := buildRiverConfigWithSchemas(reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfigWithSchemas failed: %v", err)
	}
	if periodicSchema != defaultSchemaName {
		t.Fatalf("periodicSchema with 0 periodic entries = %q, want %q", periodicSchema, defaultSchemaName)
	}
	if !riverCfg.PollOnly {
		t.Fatal("expected PollOnly=true for transaction-pooling compatibility")
	}
	if riverCfg.Schema != "custom_river" || !riverCfg.LeaderElectionDisabled || !riverCfg.FetchOnlyKnownKinds {
		t.Fatalf("unexpected River isolation flags: schema=%q leaderDisabled=%v fetchKnown=%v",
			riverCfg.Schema, riverCfg.LeaderElectionDisabled, riverCfg.FetchOnlyKnownKinds)
	}
	if len(riverCfg.Middleware) != 1 {
		t.Fatalf("expected 1 OTel worker middleware in riverCfg.Middleware, got %d", len(riverCfg.Middleware))
	}
	if riverCfg.Queues[QueueDefault].MaxWorkers != 24 {
		t.Fatalf("default queue MaxWorkers = %d, want 24", riverCfg.Queues[QueueDefault].MaxWorkers)
	}
	if qc := riverCfg.Queues["custom_events"]; qc.MaxWorkers != 6 || qc.FetchPollInterval != 100*time.Millisecond || qc.FetchCooldown != 20*time.Millisecond {
		t.Fatalf("unexpected custom_events QueueConfig: %+v", qc)
	}
	if qc := riverCfg.Queues[testDomainEventsQueue]; qc.MaxWorkers != 32 || qc.FetchPollInterval != 75*time.Millisecond || qc.FetchCooldown != 10*time.Millisecond {
		t.Fatalf("unexpected domain_events overridden QueueConfig: %+v", qc)
	}
	if riverCfg.FetchPollInterval != 500*time.Millisecond ||
		riverCfg.FetchCooldown != 150*time.Millisecond ||
		riverCfg.JobTimeout != 2*time.Minute ||
		riverCfg.RescueStuckJobsAfter != 5*time.Minute ||
		riverCfg.SoftStopTimeout != 25*time.Second ||
		riverCfg.CompletedJobRetentionPeriod != defaultCompletedJobRetentionPeriod ||
		riverCfg.CancelledJobRetentionPeriod != 12*time.Hour ||
		riverCfg.DiscardedJobRetentionPeriod != 48*time.Hour {
		t.Fatalf("unexpected river.Config timing/retention fields: %+v", riverCfg)
	}

	// Zero retention defaults to 24h; -1 disables pruning; other negative values are rejected.
	zeroRetention := cfg
	zeroRetention.CompletedJobRetentionPeriod = 0
	if zeroCfg, zErr := buildRiverConfig(reg, zeroRetention); zErr != nil || zeroCfg.CompletedJobRetentionPeriod != defaultCompletedJobRetentionPeriod {
		t.Fatalf("zero CompletedJobRetentionPeriod = (%+v, %v), want default 24h", zeroCfg, zErr)
	}
	disabledRetention := cfg
	disabledRetention.CompletedJobRetentionPeriod = -1
	disabledRetention.CancelledJobRetentionPeriod = -1
	disabledRetention.DiscardedJobRetentionPeriod = -1
	if disCfg, dErr := buildRiverConfig(reg, disabledRetention); dErr != nil ||
		disCfg.CompletedJobRetentionPeriod != -1 ||
		disCfg.CancelledJobRetentionPeriod != -1 ||
		disCfg.DiscardedJobRetentionPeriod != -1 {
		t.Fatalf("-1 retention values = (%+v, %v), want all -1", disCfg, dErr)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*WorkerConfig)
	}{
		{"negative_completed_retention", func(c *WorkerConfig) { c.CompletedJobRetentionPeriod = -5 * time.Second }},
		{"negative_cancelled_retention", func(c *WorkerConfig) { c.CancelledJobRetentionPeriod = -2 * time.Second }},
		{"negative_discarded_retention", func(c *WorkerConfig) { c.DiscardedJobRetentionPeriod = -2 * time.Second }},
		{"rescue_lte_timeout", func(c *WorkerConfig) { c.RescueStuckJobsAfter = c.JobTimeout }},
		{"invalid_schema", func(c *WorkerConfig) { c.Schema = "Bad-Schema!" }},
		{"invalid_periodic_schema", func(c *WorkerConfig) { c.PeriodicSchema = "123invalid" }},
		{"negative_queue_poll_interval", func(c *WorkerConfig) {
			c.QueuePolling = map[string]QueuePollingConfig{QueueDefault: {FetchPollInterval: -time.Second}}
		}},
		{"negative_queue_poll_cooldown", func(c *WorkerConfig) {
			c.QueuePolling = map[string]QueuePollingConfig{QueueDefault: {FetchCooldown: -time.Millisecond}}
		}},
	} {
		bad := cfg
		tc.mutate(&bad)
		if err := bad.Validate(); err == nil {
			t.Fatalf("%s: expected Validate to fail", tc.name)
		}
	}

	// Unregistered queue overrides must fail fast.
	badWorkers := cfg
	badWorkers.QueueWorkers = map[string]int{"typo_queue": 4}
	if _, err := buildRiverConfig(reg, badWorkers); err == nil {
		t.Fatal("expected buildRiverConfig to reject unregistered queue in queue_workers")
	}
	badPolling := cfg
	badPolling.QueuePolling = map[string]QueuePollingConfig{"typo_queue": {FetchPollInterval: time.Second}}
	if _, err := buildRiverConfig(reg, badPolling); err == nil {
		t.Fatal("expected buildRiverConfig to reject unregistered queue in queue_polling")
	}
}

func TestRegistryDefineQueueIfAbsentPreservesExistingConfigAndReturnsValidHandle(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()

	// 1. Absent queue is inserted and returns valid handle.
	qDefault := reg.DefineQueueIfAbsent(QueueDefault, 8)
	if qDefault.IsZero() || qDefault.Name() != QueueDefault {
		t.Fatalf("DefineQueueIfAbsent(absent) handle = %+v, want non-zero %q", qDefault, QueueDefault)
	}
	if got := reg.QueueConfigs()[QueueDefault]; got.MaxWorkers != 8 {
		t.Fatalf("QueueConfigs()[default] = %+v, want MaxWorkers=8", got)
	}

	// 2. Pre-existing custom QueueConfig is preserved and still returns valid non-zero handle.
	customCfg := QueueConfig{
		MaxWorkers:        16,
		FetchPollInterval: 50 * time.Millisecond,
		FetchCooldown:     5 * time.Millisecond,
	}
	qCustom := reg.DefineQueueWithConfig("priority", customCfg)
	if qCustom.IsZero() || qCustom.Name() != "priority" {
		t.Fatalf("DefineQueueWithConfig handle = %+v", qCustom)
	}
	qAgain := reg.DefineQueueIfAbsent("priority", 2)
	if qAgain.IsZero() || qAgain.Name() != "priority" {
		t.Fatalf("DefineQueueIfAbsent(existing) handle = %+v, want non-zero %q", qAgain, "priority")
	}
	qAgainCfg := reg.DefineQueueWithConfigIfAbsent("priority", QueueConfig{MaxWorkers: 1, FetchPollInterval: time.Second})
	if qAgainCfg.IsZero() || qAgainCfg.Name() != "priority" {
		t.Fatalf("DefineQueueWithConfigIfAbsent(existing) handle = %+v, want non-zero %q", qAgainCfg, "priority")
	}
	if got := reg.QueueConfigs()["priority"]; got != customCfg {
		t.Fatalf("existing QueueConfig was overwritten: got %+v, want preserved %+v", got, customCfg)
	}

	// 3. Blank name records registration error and returns zero handle.
	qBlank := reg.DefineQueueIfAbsent("   ", 4)
	if !qBlank.IsZero() {
		t.Fatalf("expected zero handle for blank queue name, got %+v", qBlank)
	}
	if err := reg.Validate(10 * time.Minute); err == nil || !strings.Contains(err.Error(), "queue name must not be empty") {
		t.Fatalf("expected blank queue validation error, got: %v", err)
	}
}

func TestBuildRiverConfigPeriodicSchemaFailFast(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 4)
	RegisterPeriodicTicker(reg, TickerSpec{
		ID:       "test.schema_ticker",
		Interval: time.Minute,
		Timeout:  10 * time.Second,
		Run:      func(context.Context, time.Time) error { return nil },
	})

	// 1. Default/public schema allows empty PeriodicSchema (defaults to "public").
	pubCfg := DefaultWorkerConfig()
	_, pSchema, err := buildRiverConfigWithSchemas(reg, pubCfg)
	if err != nil || pSchema != defaultSchemaName {
		t.Fatalf("public schema periodic config = (%q, %v), want (public, nil)", pSchema, err)
	}

	// 2. Non-public Schema with registered periodic jobs and empty PeriodicSchema MUST fail fast.
	isoMissing := DefaultWorkerConfig()
	isoMissing.Schema = "isolated_river"
	if _, missingErr := buildRiverConfig(reg, isoMissing); missingErr == nil || !strings.Contains(missingErr.Error(), "periodic_schema") {
		t.Fatalf("expected fail-fast periodic_schema error for non-public Schema with periodic jobs, got: %v", missingErr)
	}

	// 3. Explicit PeriodicSchema succeeds and preserves decoupled schema pairing.
	isoExplicit := DefaultWorkerConfig()
	isoExplicit.Schema = "isolated_river"
	isoExplicit.PeriodicSchema = "public"
	rCfg, pSchema, err := buildRiverConfigWithSchemas(reg, isoExplicit)
	if err != nil || rCfg.Schema != "isolated_river" || pSchema != "public" {
		t.Fatalf("explicit periodic_schema = (river=%v periodic=%q err=%v), want (isolated_river, public, nil)", rCfg, pSchema, err)
	}

	// 4. PeriodicSchedulerDisabled bypasses periodic_schema enforcement for queue-only workers.
	isoDisabled := DefaultWorkerConfig()
	isoDisabled.Schema = "isolated_river"
	isoDisabled.PeriodicSchedulerDisabled = true
	rCfg, pSchema, err = buildRiverConfigWithSchemas(reg, isoDisabled)
	if err != nil || rCfg.Schema != "isolated_river" || pSchema != defaultSchemaName {
		t.Fatalf("disabled periodic scheduler = (river=%v periodic=%q err=%v), want (isolated_river, public, nil)", rCfg, pSchema, err)
	}
}

func TestOTelWorkerMiddlewareLinksMetadataTraceAndRecordsMetricsAndErrors(t *testing.T) {
	prov := telemetrytest.NewProviders(t)
	prov.InstallGlobal(t)

	reg := NewRegistry()
	reg.DefineQueue(testDomainEventsQueue, 4)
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

	wantReqID := telemetry.NewRequestID().String()
	prodCtx, prodSpan := prov.TracerProvider.Tracer("producer").Start(telemetry.WithRequestID(t.Context(), wantReqID), "publish_event")
	tsState, err := trace.ParseTraceState("vendor=val1")
	if err != nil {
		t.Fatalf("ParseTraceState: %v", err)
	}
	prodCtx = trace.ContextWithSpanContext(prodCtx, prodSpan.SpanContext().WithTraceState(tsState))
	client := &Client{}
	rOpts, _ := client.buildRiverInsertOpts(prodCtx, sampleJobArgs{}, nil)
	prodSpan.End()
	prov.ResetSpans()

	if rOpts == nil || len(rOpts.Metadata) == 0 {
		t.Fatalf("expected automatic trace Metadata on River InsertOpts, got %+v", rOpts)
	}
	if !strings.Contains(string(rOpts.Metadata), `"request_id":"`+wantReqID+`"`) {
		t.Fatalf("expected request_id %q in River Metadata, got %s", wantReqID, rOpts.Metadata)
	}
	if rOpts.Queue != testDomainEventsQueue || rOpts.MaxAttempts != 5 || len(rOpts.Tags) != 1 || rOpts.Tags[0] != "traced" || !rOpts.UniqueOpts.ByArgs || rOpts.UniqueOpts.ByPeriod != time.Minute || !rOpts.UniqueOpts.ByQueue || len(rOpts.UniqueOpts.ByState) != 4 {
		t.Fatalf("expected InsertPolicy defaults propagated into river.InsertOpts without registry, got %+v", rOpts)
	}

	encodedArgs, err := json.Marshal(sampleJobArgs{EventID: "evt-1"})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	jobRow := &rivertype.JobRow{
		ID:          42,
		Kind:        "test.traced_job",
		Queue:       testDomainEventsQueue,
		EncodedArgs: encodedArgs,
		Metadata:    rOpts.Metadata,
	}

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
		attrs["messaging.destination.name"] != testDomainEventsQueue ||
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

func TestFinalAttemptPanicOnDiscardAndOriginalStackPreservation(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)
	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)

	var (
		discardCalls   int
		discardLabel   string
		discardErrText string
		discardHasDL   bool
		panicInDiscard bool
	)
	RegisterTask(reg, TaskSpec[panicDiscardArgs]{
		Timeout:  30 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(context.Context, Job[panicDiscardArgs]) error {
			triggerBusinessPanicForStackTest()
			return nil
		},
		OnDiscard: func(ctx context.Context, job Job[panicDiscardArgs], lastErr error) error {
			discardCalls++
			discardLabel = job.Args.Label
			discardErrText = lastErr.Error()
			_, discardHasDL = ctx.Deadline()
			if panicInDiscard {
				panic("on_discard nested panic")
			}
			return nil
		},
	})

	cfg := DefaultWorkerConfig()
	cfg.MeterProvider = prov.MeterProvider
	cfg.TracerProvider = prov.TracerProvider
	riverCfg, err := buildRiverConfig(reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfig failed: %v", err)
	}
	mw, ok := riverCfg.Middleware[0].(rivertype.WorkerMiddleware)
	if !ok {
		t.Fatalf("expected rivertype.WorkerMiddleware, got %T", riverCfg.Middleware[0])
	}

	// 1. Real River worker path: taskWorker.Work unwinds directly through otelWorkerMiddleware,
	// preserving the original triggerBusinessPanicForStackTest frame in the OTel exception stacktrace!
	w := &taskWorker[panicDiscardArgs]{
		timeout:     30 * time.Second,
		maxAttempts: 2,
		handle: func(context.Context, Job[panicDiscardArgs]) error {
			triggerBusinessPanicForStackTest()
			return nil
		},
	}
	encoded, err := json.Marshal(panicDiscardArgs{Label: "final-order"})
	if err != nil {
		t.Fatalf("marshal panic args: %v", err)
	}
	finalRow := &rivertype.JobRow{
		ID:          88,
		Kind:        panicDiscardArgs{}.Kind(),
		Queue:       QueueDefault,
		Attempt:     2,
		MaxAttempts: 2,
		EncodedArgs: encoded,
	}
	rjob := &river.Job[panicDiscardArgs]{
		JobRow: finalRow,
		Args:   panicDiscardArgs{Label: "final-order"},
	}

	var rec any
	func() {
		defer func() { rec = recover() }()
		_ = mw.Work(t.Context(), finalRow, func(innerCtx context.Context) error {
			return w.Work(innerCtx, rjob)
		})
	}()
	if rec != "business boom for stack preservation" {
		t.Fatalf("recovered panic = %v, want original panic value", rec)
	}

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
	if !strings.Contains(stackTrace, "triggerBusinessPanicForStackTest") {
		t.Fatalf("expected original business panic frame in OTel exception stacktrace, got:\n%s", stackTrace)
	}

	// 2. riverErrorHandler.HandlePanic skips non-final attempt and invokes OnDiscard on final attempt.
	nonFinalRow := *finalRow
	nonFinalRow.Attempt = 1
	_ = riverCfg.ErrorHandler.HandlePanic(t.Context(), &nonFinalRow, rec, stackTrace)
	if discardCalls != 0 {
		t.Fatalf("non-final attempt HandlePanic must not call OnDiscard, got %d", discardCalls)
	}
	_ = riverCfg.ErrorHandler.HandlePanic(t.Context(), finalRow, rec, stackTrace)
	if discardCalls != 1 || discardLabel != "final-order" || !discardHasDL || !strings.Contains(discardErrText, "business boom") {
		t.Fatalf("unexpected HandlePanic OnDiscard state: calls=%d label=%q hasDL=%v err=%q",
			discardCalls, discardLabel, discardHasDL, discardErrText)
	}

	// 3. In-memory Registry.Execute invokes OnDiscard on final-attempt panic and preserves original panic even if OnDiscard panics.
	panicInDiscard = true
	var memRec any
	func() {
		defer func() { memRec = recover() }()
		_ = reg.Execute(t.Context(), panicDiscardArgs{Label: "in-mem"}, ExecMeta{ID: 99, Attempt: 2, MaxAttempts: 2})
	}()
	if memRec != "business boom for stack preservation" {
		t.Fatalf("in-memory panic masked by OnDiscard panic: got %v", memRec)
	}
	if discardCalls != 2 || discardLabel != "in-mem" {
		t.Fatalf("expected in-memory final-attempt panic to invoke OnDiscard: calls=%d label=%q", discardCalls, discardLabel)
	}
}

func TestTaskSpecNextRetryBridge(t *testing.T) {
	t.Parallel()

	fixedRetryAt := time.Date(2026, 12, 20, 12, 34, 56, 0, time.UTC)
	wCustom := &taskWorker[sampleJobArgs]{
		nextRetry: func(job Job[sampleJobArgs]) time.Time {
			return fixedRetryAt.Add(time.Duration(job.Attempt) * time.Minute)
		},
	}
	wDefault := &taskWorker[sampleJobArgs]{}

	rjob := &river.Job[sampleJobArgs]{
		JobRow: &rivertype.JobRow{ID: 12, Kind: sampleJobArgs{}.Kind(), Queue: testDomainEventsQueue, Attempt: 2, MaxAttempts: 5},
		Args:   sampleJobArgs{EventID: "e1"},
	}
	if got := wCustom.NextRetry(rjob); !got.Equal(fixedRetryAt.Add(2 * time.Minute)) {
		t.Fatalf("wCustom.NextRetry = %v, want %v", got, fixedRetryAt.Add(2*time.Minute))
	}
	if got := wDefault.NextRetry(rjob); !got.IsZero() {
		t.Fatalf("wDefault.NextRetry = %v, want zero time.Time", got)
	}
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

	base := mergeTaskInsertOpts(sampleJobArgs{}, nil)
	if base.Queue != testDomainEventsQueue || base.MaxAttempts != 5 || len(base.Tags) != 1 || base.Tags[0] != "traced" || base.Unique == nil || !base.Unique.ByArgs {
		t.Fatalf("unexpected base InsertPolicy merge: %+v", base)
	}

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
	if err := MigrateWithConfig(t.Context(), invalidCfg, MigrateOptions{}); err == nil {
		t.Fatal("expected MigrateWithConfig to reject empty DSN")
	}

	cfg := db.DefaultMigrateConfig()
	cfg.DSN = config.NewSecret("postgres://role_migrator:pw@127.0.0.1:5432/app?sslmode=disable")
	cfg.ConnectTimeout = 7 * time.Second
	cfg.LockTimeout = 9 * time.Second
	cfg.StatementTimeout = 2 * time.Minute
	cfg.TLSAllowTLS12 = true

	// Invalid schema or role identifiers must fail fast before opening any DB pool.
	for _, badOpts := range []MigrateOptions{
		{Schema: "Bad-Schema"},
		{WorkerRoles: []string{"role_ok", "bad role!"}},
		{EnqueuerRoles: []string{"123_starts_digit"}},
		{ReadOnlyRoles: []string{""}},
	} {
		if err := badOpts.Validate(); err == nil {
			t.Fatalf("expected MigrateOptions.Validate to reject %+v", badOpts)
		}
		if err := MigrateWithConfig(t.Context(), cfg, badOpts); err == nil {
			t.Fatalf("expected MigrateWithConfig to reject invalid MigrateOptions %+v", badOpts)
		}
	}
	if err := (MigrateOptions{}).Validate(); err != nil {
		t.Fatalf("expected default MigrateOptions.Validate() = nil, got %v", err)
	}

	// Default schema + lock namespace resolution.
	vDefault, err := validateMigrateOptions(MigrateOptions{})
	if err != nil {
		t.Fatalf("validateMigrateOptions(empty): %v", err)
	}
	if vDefault.schema != defaultSchemaName || vDefault.lockKey != "river.migrate.public" || vDefault.hasGrants {
		t.Fatalf("unexpected default validatedMigrateOptions: %+v", vDefault)
	}
	vCustom, err := validateMigrateOptions(MigrateOptions{
		Schema:        "billing_jobs",
		LockNamespace: "memoh.migrate.river",
		WorkerRoles:   []string{"role_worker"},
		EnqueuerRoles: []string{"role_app_tenant"},
		ReadOnlyRoles: []string{"role_admin_ro"},
	})
	if err != nil {
		t.Fatalf("validateMigrateOptions(custom): %v", err)
	}
	if vCustom.schema != "billing_jobs" || vCustom.lockKey != "memoh.migrate.river.billing_jobs" || !vCustom.hasGrants || len(vCustom.allRoles) != 3 {
		t.Fatalf("unexpected custom validatedMigrateOptions: %+v", vCustom)
	}

	poolCfg := buildMigratorPoolConfig(cfg)
	if poolCfg.MaxConns != 1 || poolCfg.MinConns != 0 || poolCfg.PoolName != "migrator" || !poolCfg.DisablePoolStats {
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
	reg.DefineQueue(testDomainEventsQueue, 2)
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
	jobRow := &rivertype.JobRow{ID: 77, Kind: "k.lock", Queue: testDomainEventsQueue, Attempt: 1, MaxAttempts: 3}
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

func TestOTelWorkerMiddlewareUsesScopedJobArgsAndDiagnosticTagsWithoutPeekingRawJSON(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)
	var logBuf bytes.Buffer
	mw := newOTelWorkerMiddleware(prov.MeterProvider, prov.TracerProvider, telemetry.NewLogger(&logBuf, slog.LevelInfo))

	tenantA := uuid.NewV7()
	tenantB := uuid.NewV7()
	userB := uuid.NewV7()
	tenantC := uuid.NewV7()
	userC := uuid.NewV7()

	scopedWorker := &taskWorker[scopedSampleJobArgs]{
		timeout:     10 * time.Second,
		maxAttempts: 3,
		handle:      func(context.Context, Job[scopedSampleJobArgs]) error { return nil },
	}

	cases := []struct {
		name         string
		job          *rivertype.JobRow
		work         func(context.Context) error
		wantTenantID string
		wantUserID   string
	}{
		{
			name: "raw_encoded_args_json_is_never_peeked",
			job: &rivertype.JobRow{
				ID:          101,
				Kind:        "k.unscoped_raw_json",
				Queue:       testDomainEventsQueue,
				Attempt:     1,
				MaxAttempts: 3,
				EncodedArgs: []byte(`{"tenant_id":"` + tenantA.String() + `","scope_tenant_id":"` + tenantA.String() + `","user_id":"` + userB.String() + `"}`),
			},
			work:         func(context.Context) error { return nil },
			wantTenantID: "",
			wantUserID:   "",
		},
		{
			name: "scoped_job_args_populates_tenant_and_user_via_task_worker",
			job: &rivertype.JobRow{
				ID:          102,
				Kind:        "test.scoped_job",
				Queue:       testDomainEventsQueue,
				Attempt:     1,
				MaxAttempts: 3,
			},
			work: func(ctx context.Context) error {
				return scopedWorker.Work(ctx, &river.Job[scopedSampleJobArgs]{
					JobRow: &rivertype.JobRow{ID: 102, Kind: "test.scoped_job", Queue: testDomainEventsQueue, Attempt: 1, MaxAttempts: 3},
					Args:   scopedSampleJobArgs{TenantID: tenantB.String(), UserID: userB.String()},
				})
			},
			wantTenantID: tenantB.String(),
			wantUserID:   userB.String(),
		},
		{
			name: "diagnostic_tag_fallback",
			job: &rivertype.JobRow{
				ID:          103,
				Kind:        "k.webhook_tags",
				Queue:       testDomainEventsQueue,
				Attempt:     1,
				MaxAttempts: 3,
			},
			work: func(ctx context.Context) error {
				telemetry.SetDiagnosticTags(ctx, map[string]string{
					"tenant_id": tenantC.String(),
					"user_id":   userC.String(),
				})
				return nil
			},
			wantTenantID: tenantC.String(),
			wantUserID:   userC.String(),
		},
		{
			name: "invalid_and_nil_uuids_ignored",
			job: &rivertype.JobRow{
				ID:          104,
				Kind:        "k.invalid_ids",
				Queue:       testDomainEventsQueue,
				Attempt:     1,
				MaxAttempts: 3,
			},
			work: func(ctx context.Context) error {
				telemetry.SetDiagnosticTags(ctx, map[string]string{
					"tenant_id": "00000000-0000-0000-0000-000000000000",
					"user_id":   "not-a-uuid",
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
		if rec.TenantID != tc.wantTenantID || rec.UserID != tc.wantUserID {
			t.Fatalf("%s: log scope = (tenant=%q user=%q), want (tenant=%q user=%q)", tc.name, rec.TenantID, rec.UserID, tc.wantTenantID, tc.wantUserID)
		}
		var gotSpanTenant string
		for _, kv := range spans[i].Attributes {
			if kv.Key == telemetry.AttrTenantID {
				gotSpanTenant = kv.Value.AsString()
			}
		}
		if gotSpanTenant != tc.wantTenantID {
			t.Fatalf("%s: span tenant.id = %q, want %q", tc.name, gotSpanTenant, tc.wantTenantID)
		}
	}
}

func decodeJobScopeLogs(t *testing.T, raw string) map[string]struct {
	JobKind  string `json:"job_kind"`
	TenantID string `json:"tenant_id"`
	UserID   string `json:"user_id"`
} {
	t.Helper()
	type recType struct {
		Msg      string `json:"msg"`
		JobKind  string `json:"job_kind"`
		TenantID string `json:"tenant_id"`
		UserID   string `json:"user_id"`
	}
	out := make(map[string]struct {
		JobKind  string `json:"job_kind"`
		TenantID string `json:"tenant_id"`
		UserID   string `json:"user_id"`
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
				JobKind  string `json:"job_kind"`
				TenantID string `json:"tenant_id"`
				UserID   string `json:"user_id"`
			}{JobKind: rec.JobKind, TenantID: rec.TenantID, UserID: rec.UserID}
		}
	}
	if len(out) == 0 {
		return out
	}
	return out
}

func TestFinalAttemptErrorOnDiscardRoutedThroughErrorHandler(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)

	var (
		discardCalls   int
		discardLabel   string
		discardLastErr error
	)
	RegisterTask(reg, TaskSpec[panicDiscardArgs]{
		Timeout:  30 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(context.Context, Job[panicDiscardArgs]) error {
			return context.Canceled
		},
		OnDiscard: func(ctx context.Context, job Job[panicDiscardArgs], lastErr error) error {
			if ctx.Err() != nil {
				t.Errorf("OnDiscard must receive detached non-canceled context, got %v", ctx.Err())
			}
			discardCalls++
			discardLabel = job.Args.Label
			discardLastErr = lastErr
			return nil
		},
	})

	riverCfg, err := buildRiverConfig(reg, DefaultWorkerConfig())
	if err != nil {
		t.Fatalf("buildRiverConfig: %v", err)
	}

	encoded, err := json.Marshal(panicDiscardArgs{Label: "soft-stop-guard"})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	finalRow := &rivertype.JobRow{
		ID:          42,
		Kind:        panicDiscardArgs{}.Kind(),
		Queue:       QueueDefault,
		Attempt:     2,
		MaxAttempts: 2,
		EncodedArgs: encoded,
	}

	// 1. taskWorker.Work MUST NOT fire OnDiscard on non-cancel final-attempt errors (including context.Canceled),
	//    leaving final-attempt discard invocation to riverErrorHandler.HandleError which River skips on soft-stop.
	w := &taskWorker[panicDiscardArgs]{
		timeout:     30 * time.Second,
		maxAttempts: 2,
		handle:      func(context.Context, Job[panicDiscardArgs]) error { return context.Canceled },
		onDiscard: func(context.Context, Job[panicDiscardArgs], error) error {
			discardCalls++
			return nil
		},
	}
	workErr := w.Work(t.Context(), &river.Job[panicDiscardArgs]{
		JobRow: finalRow,
		Args:   panicDiscardArgs{Label: "soft-stop-guard"},
	})
	if !errors.Is(workErr, context.Canceled) {
		t.Fatalf("Work err = %v, want context.Canceled", workErr)
	}
	if discardCalls != 0 {
		t.Fatalf("taskWorker.Work fired OnDiscard prematurely on non-cancel error: calls=%d", discardCalls)
	}

	// 2. riverErrorHandler.HandleError skips non-final attempt and invokes OnDiscard once on final attempt.
	nonFinalRow := *finalRow
	nonFinalRow.Attempt = 1
	_ = riverCfg.ErrorHandler.HandleError(t.Context(), &nonFinalRow, errors.New("transient"))
	if discardCalls != 0 {
		t.Fatalf("HandleError must not call OnDiscard on non-final attempt: calls=%d", discardCalls)
	}

	finalErr := errors.New("permanent upstream failure")
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_ = riverCfg.ErrorHandler.HandleError(canceledCtx, finalRow, finalErr)
	if discardCalls != 1 || discardLabel != "soft-stop-guard" || !errors.Is(discardLastErr, finalErr) {
		t.Fatalf("HandleError final attempt OnDiscard = (calls=%d, label=%q, err=%v)", discardCalls, discardLabel, discardLastErr)
	}

	// 3. Ordinary Snooze without remote cancellation must NOT invoke OnDiscard.
	var snoozeDiscardCalls int
	var snoozeDiscardErr error
	wSnooze := &taskWorker[panicDiscardArgs]{
		timeout:     30 * time.Second,
		maxAttempts: 2,
		handle: func(context.Context, Job[panicDiscardArgs]) error {
			return Snooze(time.Minute)
		},
		onDiscard: func(ctx context.Context, _ Job[panicDiscardArgs], lastErr error) error {
			if ctx.Err() != nil {
				t.Errorf("OnDiscard must receive detached non-canceled context, got %v", ctx.Err())
			}
			snoozeDiscardCalls++
			snoozeDiscardErr = lastErr
			return nil
		},
	}
	if err := wSnooze.Work(t.Context(), &river.Job[panicDiscardArgs]{
		JobRow: &nonFinalRow,
		Args:   panicDiscardArgs{Label: "ordinary-snooze"},
	}); !IsSnooze(err) {
		t.Fatalf("ordinary snooze Work err = %v, want Snooze", err)
	}
	if snoozeDiscardCalls != 0 {
		t.Fatalf("ordinary snooze must not invoke OnDiscard: calls=%d", snoozeDiscardCalls)
	}

	// 4. Remote cancellation where Handle returns Snooze MUST invoke OnDiscard with ErrJobCancelledRemotely
	//    because River overwrites any non-nil error with ErrJobCancelledRemotely and skips HandleError.
	remoteCtx, cancelRemote := context.WithCancelCause(t.Context())
	cancelRemote(rivertype.ErrJobCancelledRemotely)
	_ = wSnooze.Work(remoteCtx, &river.Job[panicDiscardArgs]{
		JobRow: &nonFinalRow,
		Args:   panicDiscardArgs{Label: "remote-cancel-snooze"},
	})
	if snoozeDiscardCalls != 1 || !errors.Is(snoozeDiscardErr, rivertype.ErrJobCancelledRemotely) {
		t.Fatalf("remote-cancel + snooze OnDiscard = (calls=%d, err=%v), want (1, ErrJobCancelledRemotely)", snoozeDiscardCalls, snoozeDiscardErr)
	}
}

func TestDiscardReconcilerLeaseCoversFullBatchAndMetadataHelpers(t *testing.T) {
	t.Parallel()

	worstCaseBatch := time.Duration(defaultDiscardReconcileBatchSize) * (defaultDiscardTimeout + discardMetadataUpdateTimeout)
	if defaultDiscardReconcileLease < worstCaseBatch {
		t.Fatalf("defaultDiscardReconcileLease (%s) must be >= batchSize*(defaultDiscardTimeout+discardMetadataUpdateTimeout) (%s)",
			defaultDiscardReconcileLease, worstCaseBatch)
	}

	if hasDiscardReconcileMetadata(nil) || hasDiscardReconcileMetadata([]byte(`{}`)) || hasDiscardReconcileMetadata([]byte(`{"request_id":"req_1"}`)) {
		t.Fatal("expected hasDiscardReconcileMetadata = false when no discard keys are present")
	}
	for _, key := range []string{
		metadataKeyOnDiscardDone,
		metadataKeyOnDiscardPending,
		metadataKeyOnDiscardAt,
		metadataKeyOnDiscardAttempts,
		metadataKeyOnDiscardLeaseUntil,
	} {
		raw := []byte(`{"` + key + `":true}`)
		if !hasDiscardReconcileMetadata(raw) {
			t.Fatalf("expected hasDiscardReconcileMetadata(%s) = true", raw)
		}
	}

	gotRemoteErr := extractLastAttemptError(nil, []byte(`{"cancel_attempted_at":"2026-12-18T00:00:00Z"}`))
	if !errors.Is(gotRemoteErr, rivertype.ErrJobCancelledRemotely) {
		t.Fatalf("extractLastAttemptError(nil, cancel_attempted_at) = %v, want ErrJobCancelledRemotely", gotRemoteErr)
	}
	gotExplicitErr := extractLastAttemptError(
		[]rivertype.AttemptError{{Attempt: 1, Error: "upstream timeout"}},
		[]byte(`{"cancel_attempted_at":"2026-12-18T00:00:00Z"}`),
	)
	if gotExplicitErr == nil || gotExplicitErr.Error() != "upstream timeout" {
		t.Fatalf("extractLastAttemptError with attempt error = %v, want upstream timeout", gotExplicitErr)
	}
}

func TestClientStopContextPreservesExpiredDeadlineAndDetachesCancel(t *testing.T) {
	t.Parallel()

	c := &Client{drainTimeout: 15 * time.Second}

	t.Run("preserves_expired_deadline_without_refreshing", func(t *testing.T) {
		t.Parallel()
		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		stopCtx, stopCancel := c.stopContext(expiredCtx)
		defer stopCancel()

		if !errors.Is(stopCtx.Err(), context.DeadlineExceeded) {
			t.Fatalf("stopContext(expiredCtx).Err() = %v, want context.DeadlineExceeded", stopCtx.Err())
		}
	})

	t.Run("preserves_active_deadline", func(t *testing.T) {
		t.Parallel()
		activeCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		wantDeadline, _ := activeCtx.Deadline()

		stopCtx, stopCancel := c.stopContext(activeCtx)
		defer stopCancel()

		gotDeadline, ok := stopCtx.Deadline()
		if !ok || !gotDeadline.Equal(wantDeadline) {
			t.Fatalf("stopContext(activeCtx) deadline = (%v, %v), want %v", gotDeadline, ok, wantDeadline)
		}
	})

	t.Run("detaches_sigterm_cancel_and_applies_drain_timeout", func(t *testing.T) {
		t.Parallel()
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		stopCtx, stopCancel := c.stopContext(canceledCtx)
		defer stopCancel()

		if stopCtx.Err() != nil {
			t.Fatalf("stopContext(canceledCtx).Err() = %v, want nil", stopCtx.Err())
		}
		if deadline, ok := stopCtx.Deadline(); !ok || time.Until(deadline) <= 0 {
			t.Fatalf("expected positive drain deadline, got (%v, %v)", deadline, ok)
		}
	})
}
