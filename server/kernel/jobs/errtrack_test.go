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
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestWorkerMiddlewareSnoozePanicErrorFilteringAndPreMiddlewareHandler(t *testing.T) {
	sink := telemetrytest.SetupErrorSink(t)
	prov := telemetrytest.NewProviders(t)

	reg := NewRegistry()
	reg.DefineQueue("critical", 2)
	cfg := DefaultWorkerConfig()
	var logs bytes.Buffer
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	cfg.MeterProvider = prov.MeterProvider
	cfg.TracerProvider = prov.TracerProvider

	riverCfg, err := buildRiverConfig(reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfig failed: %v", err)
	}
	if riverCfg.ErrorHandler == nil {
		t.Fatal("expected riverCfg.ErrorHandler to be wired")
	}
	mw, ok := riverCfg.Middleware[0].(rivertype.WorkerMiddleware)
	if !ok {
		t.Fatalf("expected rivertype.WorkerMiddleware, got %T", riverCfg.Middleware[0])
	}

	// 1. JobSnoozeError -> outcome "snoozed", ZERO errorCounter, ZERO span errors, ZERO Sentry events.
	_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 1, Kind: "k.snooze", Queue: "critical", Attempt: 1, MaxAttempts: 5}, func(context.Context) error {
		return river.JobSnooze(30 * time.Second)
	})
	if line := logs.String(); !strings.Contains(line, "outcome=snoozed") || !strings.Contains(line, "level=INFO") || strings.Contains(line, "error=") {
		t.Fatalf("ordinary snooze logged as an error: %s", line)
	}
	logs.Reset()

	// 2. Transient retry (non-KindInternal on Attempt 1 < MaxAttempts) -> ZERO Sentry events.
	_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 2, Kind: "k.dep", Queue: "critical", Attempt: 1, MaxAttempts: 5}, func(context.Context) error {
		return apperr.Wrap(errors.New("503 upstream"), apperr.KindDependency, "dep.unavail", "upstream down")
	})
	if line := logs.String(); !strings.Contains(line, "level=WARN") || !strings.Contains(line, "error=") {
		t.Fatalf("transient failure lost its warning: %s", line)
	}

	// 3. Shutdown context.Canceled -> ZERO Sentry events.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_ = mw.Work(canceledCtx, &rivertype.JobRow{ID: 3, Kind: "k.canceled", Queue: "critical", Attempt: 5, MaxAttempts: 5}, func(ctx context.Context) error {
		return ctx.Err()
	})

	// 4. Normal JobCancel -> ZERO Sentry events.
	_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 4, Kind: "k.cancel", Queue: "critical", Attempt: 1, MaxAttempts: 5}, func(context.Context) error {
		return river.JobCancel(errors.New("cancelled"))
	})

	wantReqID := telemetry.NewRequestID().String()
	reqMeta := []byte(`{"request_id":"` + wantReqID + `"}`)

	// 5. KindInternal on Attempt == 1 -> 1 Sentry event (WillRetry=true) with propagated request.id tag.
	_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 5, Kind: "k.internal", Queue: "critical", Attempt: 1, MaxAttempts: 5, Metadata: reqMeta}, func(ctx context.Context) error {
		telemetry.SetDiagnosticTags(ctx, map[string]string{
			"events.consumer": "billing.sync",
			"events.type":     "iam.tenant.created.v1",
			"events.id":       "evt-123",
		})
		return apperr.Wrap(errors.New("unexpected nil"), apperr.KindInternal, "job.bug", "internal bug")
	})

	// 6. Discarded job (Attempt >= MaxAttempts) -> 1 Sentry event.
	_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 6, Kind: "k.discard", Queue: "critical", Attempt: 5, MaxAttempts: 5, Metadata: reqMeta}, func(context.Context) error {
		return errors.New("exhausted retries")
	})

	// 7. Panicking job -> captures PCs + 1 fatal Sentry panic event + re-panics.
	var panickedVal any
	func() {
		defer func() { panickedVal = recover() }()
		_ = mw.Work(t.Context(), &rivertype.JobRow{ID: 7, Kind: "k.panic", Queue: "critical", Attempt: 1, MaxAttempts: 5, Metadata: reqMeta}, func(context.Context) error {
			panic("worker panic")
		})
	}()
	if panickedVal != "worker panic" {
		t.Fatalf("expected panic re-panicked, got %v", panickedVal)
	}

	// 8. Pre-middleware ErrorHandler: captures UnknownJobKindError & decode failure ONLY, ignores normal error & panic.
	_ = riverCfg.ErrorHandler.HandleError(t.Context(), &rivertype.JobRow{ID: 8, Kind: "k.unknown", Queue: "critical", Attempt: 1, MaxAttempts: 5, Metadata: reqMeta}, &rivertype.UnknownJobKindError{Kind: "k.unknown"})
	_ = riverCfg.ErrorHandler.HandleError(t.Context(), &rivertype.JobRow{ID: 9, Kind: "k.decode", Queue: "critical", Attempt: 1, MaxAttempts: 5}, errors.New("job row couldn't be decoded: bad json"))
	_ = riverCfg.ErrorHandler.HandleError(t.Context(), &rivertype.JobRow{ID: 10, Kind: "k.normal", Queue: "critical", Attempt: 5, MaxAttempts: 5}, errors.New("already handled by middleware"))
	_ = riverCfg.ErrorHandler.HandlePanic(t.Context(), &rivertype.JobRow{ID: 11, Kind: "k.panic", Queue: "critical", Attempt: 1, MaxAttempts: 5}, "worker panic", "trace")

	events := sink.Events()
	if len(events) != 5 {
		t.Fatalf("captured Sentry events = %d, want 5 (internal attempt 1, discarded, panic, unknown kind, decode err); got %+v", len(events), events)
	}
	if events[0].Tags["events.consumer"] != "billing.sync" || events[0].Tags["events.id"] != "evt-123" || events[0].Tags["river.will_retry"] != "true" || events[0].Tags["request.id"] != wantReqID {
		t.Fatalf("unexpected tags on internal subscriber job event[0]: %+v", events[0].Tags)
	}
	if events[1].Mechanism != "memoh.river" || !events[1].Handled || events[1].Tags["request.id"] != wantReqID {
		t.Fatalf("unexpected discarded job event[1]: %+v", events[1])
	}
	if events[2].Level != "fatal" || events[2].Mechanism != "memoh.panic" || events[2].Handled || events[2].Tags["request.id"] != wantReqID {
		t.Fatalf("unexpected job panic event[2]: %+v", events[2])
	}
	if events[3].Tags["river.job_kind"] != "k.unknown" || events[3].Tags["request.id"] != wantReqID || events[4].Tags["river.job_kind"] != "k.decode" {
		t.Fatalf("unexpected pre-middleware ErrorHandler events: [3]=%+v [4]=%+v", events[3], events[4])
	}

	if got := prov.CounterInt64(t, metricRiverJobOutcomes, attribute.String("outcome", "snoozed")); got != 1 {
		t.Fatalf("messaging.river.job.outcomes{outcome=snoozed} = %d, want 1", got)
	}
	if got := prov.CounterInt64(t, metricMessagingProcessErrors, attribute.String(attrRiverJobKind, "k.snooze")); got != 0 {
		t.Fatalf("snoozed job must not increment messaging.process.errors, got %d", got)
	}
	spans := prov.Spans()
	if len(spans) != 7 {
		t.Fatalf("spans = %d, want 7", len(spans))
	}
	if len(spans[0].Events) != 0 {
		t.Fatalf("expected snoozed span to have 0 exception events, got %+v", spans[0].Events)
	}
}
