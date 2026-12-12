package telemetrytest_test

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type sampleLogValuer struct {
	name string
	code int
}

func (v sampleLogValuer) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("name", v.name),
		slog.Int("code", v.code),
	)
}

func TestProvidersMetricsQueriesAndFiltering(t *testing.T) {
	t.Parallel()

	p := telemetrytest.NewProviders(t)
	meter := p.MeterProvider.Meter("telemetrytest.metrics")

	if p.HasMetric(t, "jobs.processed") {
		t.Fatal("expected HasMetric to be false before recording")
	}
	if _, ok := p.FindMetric(t, "jobs.processed"); ok {
		t.Fatal("expected FindMetric to return ok=false before recording")
	}
	if got := p.CounterInt64(t, "jobs.processed"); got != 0 {
		t.Fatalf("absent CounterInt64 = %d, want 0", got)
	}
	if got := p.GaugeInt64(t, "queue.depth"); got != 0 {
		t.Fatalf("absent GaugeInt64 = %d, want 0", got)
	}
	if got := p.GaugeFloat64(t, "cpu.ratio"); got != 0 {
		t.Fatalf("absent GaugeFloat64 = %v, want 0", got)
	}
	if got := p.HistogramCount(t, "request.duration"); got != 0 {
		t.Fatalf("absent HistogramCount = %d, want 0", got)
	}

	counter, err := meter.Int64Counter("jobs.processed")
	if err != nil {
		t.Fatalf("Int64Counter: %v", err)
	}
	counter.Add(t.Context(), 3, metric.WithAttributes(
		attribute.String("queue", "critical"),
		attribute.String("outcome", "ok"),
	))
	counter.Add(t.Context(), 2, metric.WithAttributes(
		attribute.String("queue", "critical"),
		attribute.String("outcome", "err"),
	))
	counter.Add(t.Context(), 5, metric.WithAttributes(
		attribute.String("queue", "default"),
		attribute.String("outcome", "ok"),
	))

	gaugeInt, err := meter.Int64Gauge("queue.depth")
	if err != nil {
		t.Fatalf("Int64Gauge: %v", err)
	}
	gaugeInt.Record(t.Context(), 7, metric.WithAttributes(attribute.String("queue", "critical")))
	gaugeInt.Record(t.Context(), 11, metric.WithAttributes(attribute.String("queue", "default")))

	gaugeFloat, err := meter.Float64Gauge("cpu.ratio")
	if err != nil {
		t.Fatalf("Float64Gauge: %v", err)
	}
	gaugeFloat.Record(t.Context(), 0.25, metric.WithAttributes(attribute.String("node", "a")))
	gaugeFloat.Record(t.Context(), 0.5, metric.WithAttributes(attribute.String("node", "b")))

	histFloat, err := meter.Float64Histogram("request.duration")
	if err != nil {
		t.Fatalf("Float64Histogram: %v", err)
	}
	histFloat.Record(t.Context(), 0.12, metric.WithAttributes(attribute.String("method", "GET")))
	histFloat.Record(t.Context(), 0.34, metric.WithAttributes(attribute.String("method", "GET")))
	histFloat.Record(t.Context(), 0.56, metric.WithAttributes(attribute.String("method", "POST")))

	histInt, err := meter.Int64Histogram("payload.bytes")
	if err != nil {
		t.Fatalf("Int64Histogram: %v", err)
	}
	histInt.Record(t.Context(), 128, metric.WithAttributes(attribute.String("kind", "json")))
	histInt.Record(t.Context(), 512, metric.WithAttributes(attribute.String("kind", "bin")))

	rm := p.CollectMetrics(t)
	if len(rm.ScopeMetrics) == 0 {
		t.Fatal("expected CollectMetrics to return at least one scope")
	}
	if !p.HasMetric(t, "jobs.processed") {
		t.Fatal("expected HasMetric(jobs.processed) = true")
	}
	m, ok := p.FindMetric(t, "jobs.processed")
	if !ok || m.Name != "jobs.processed" {
		t.Fatalf("FindMetric(jobs.processed) = (%+v, %v), want found", m, ok)
	}

	if got := p.CounterInt64(t, "jobs.processed"); got != 10 {
		t.Fatalf("CounterInt64(all) = %d, want 10", got)
	}
	if got := p.CounterInt64(t, "jobs.processed", attribute.String("queue", "critical")); got != 5 {
		t.Fatalf("CounterInt64(queue=critical) = %d, want 5", got)
	}
	if got := p.CounterInt64(t, "jobs.processed", attribute.String("queue", "critical"), attribute.String("outcome", "ok")); got != 3 {
		t.Fatalf("CounterInt64(queue=critical,outcome=ok) = %d, want 3", got)
	}
	if got := p.CounterInt64(t, "jobs.processed", attribute.String("queue", "missing")); got != 0 {
		t.Fatalf("CounterInt64(queue=missing) = %d, want 0", got)
	}

	if got := p.GaugeInt64(t, "queue.depth"); got != 18 {
		t.Fatalf("GaugeInt64(all) = %d, want 18", got)
	}
	if got := p.GaugeInt64(t, "queue.depth", attribute.String("queue", "default")); got != 11 {
		t.Fatalf("GaugeInt64(queue=default) = %d, want 11", got)
	}

	if got := p.GaugeFloat64(t, "cpu.ratio"); got != 0.75 {
		t.Fatalf("GaugeFloat64(all) = %v, want 0.75", got)
	}
	if got := p.GaugeFloat64(t, "cpu.ratio", attribute.String("node", "a")); got != 0.25 {
		t.Fatalf("GaugeFloat64(node=a) = %v, want 0.25", got)
	}

	if got := p.HistogramCount(t, "request.duration"); got != 3 {
		t.Fatalf("HistogramCount(float, all) = %d, want 3", got)
	}
	if got := p.HistogramCount(t, "request.duration", attribute.String("method", "GET")); got != 2 {
		t.Fatalf("HistogramCount(float, method=GET) = %d, want 2", got)
	}
	if got := p.HistogramCount(t, "payload.bytes"); got != 2 {
		t.Fatalf("HistogramCount(int, all) = %d, want 2", got)
	}
	if got := p.HistogramCount(t, "payload.bytes", attribute.String("kind", "bin")); got != 1 {
		t.Fatalf("HistogramCount(int, kind=bin) = %d, want 1", got)
	}
}

func TestProvidersSpansAndInstallGlobalRestoration(t *testing.T) {
	origTP := otel.GetTracerProvider()
	origMP := otel.GetMeterProvider()

	t.Run("install_global_and_capture", func(t *testing.T) {
		p := telemetrytest.NewProviders(t)
		p.InstallGlobal(t)

		if otel.GetTracerProvider() != p.TracerProvider {
			t.Fatal("expected global TracerProvider to be replaced")
		}
		if otel.GetMeterProvider() != p.MeterProvider {
			t.Fatal("expected global MeterProvider to be replaced")
		}

		_, span := otel.Tracer("global.test").Start(t.Context(), "op.one")
		span.End()

		if spans := p.Spans(); len(spans) != 1 || spans[0].Name != "op.one" {
			t.Fatalf("Spans() = %+v, want 1 span named op.one", spans)
		}

		p.ResetSpans()
		if spans := p.Spans(); len(spans) != 0 {
			t.Fatalf("Spans() after ResetSpans = %d, want 0", len(spans))
		}

		ctr, err := otel.Meter("global.test").Int64Counter("global.hits")
		if err != nil {
			t.Fatalf("Int64Counter: %v", err)
		}
		ctr.Add(t.Context(), 4)
		if got := p.CounterInt64(t, "global.hits"); got != 4 {
			t.Fatalf("CounterInt64(global.hits) = %d, want 4", got)
		}
	})

	if otel.GetTracerProvider() != origTP {
		t.Fatal("expected global TracerProvider to be restored after subtest cleanup")
	}
	if otel.GetMeterProvider() != origMP {
		t.Fatal("expected global MeterProvider to be restored after subtest cleanup")
	}
}

func TestErrorSinkUnitAndConcurrency(t *testing.T) {
	t.Parallel()

	sink := telemetrytest.NewErrorSink()
	if sink.Len() != 0 {
		t.Fatalf("initial Len() = %d, want 0", sink.Len())
	}

	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			sink.SendErrorEvent(telemetry.ErrorEventSummary{
				Level:       "error",
				Message:     "boom",
				Tags:        map[string]string{"k": "v"},
				Fingerprint: []string{"fp"},
				Frames:      []telemetry.ErrorFrameSummary{{Module: "example.com/app", Function: "run", InApp: true}},
			})
		}()
	}
	wg.Wait()

	if sink.Len() != workers {
		t.Fatalf("Len() = %d, want %d", sink.Len(), workers)
	}

	snapshot := sink.Events()
	if len(snapshot) != workers {
		t.Fatalf("len(Events()) = %d, want %d", len(snapshot), workers)
	}
	// Mutate snapshot to verify defensive cloning.
	snapshot[0].Tags["k"] = "mutated"
	snapshot[0].Fingerprint[0] = "mutated"
	snapshot[0].Frames[0].Module = "mutated"

	second := sink.Events()
	if second[0].Tags["k"] != "v" || second[0].Fingerprint[0] != "fp" || len(second[0].Frames) != 1 || second[0].Frames[0].Module != "example.com/app" {
		t.Fatalf("Events() did not defensively clone stored maps/slices: %+v", second[0])
	}

	sink.Reset()
	if sink.Len() != 0 || len(sink.Events()) != 0 {
		t.Fatalf("expected empty sink after Reset, got len=%d", sink.Len())
	}
}

func TestSetupErrorSinkCapturesPreservesGlobalsAndCleansUp(t *testing.T) {
	var leakedSink *telemetrytest.ErrorSink

	t.Run("active_sink", func(t *testing.T) {
		p := telemetrytest.NewProviders(t)
		p.InstallGlobal(t)

		sink := telemetrytest.SetupErrorSink(t)
		leakedSink = sink

		// SetupErrorSink must not clobber already-installed global OTel providers.
		if otel.GetTracerProvider() != p.TracerProvider {
			t.Fatal("expected SetupErrorSink to preserve global TracerProvider")
		}
		if otel.GetMeterProvider() != p.MeterProvider {
			t.Fatal("expected SetupErrorSink to preserve global MeterProvider")
		}

		telemetry.CaptureRequestError(t.Context(), telemetry.RequestErrorReport{
			Code:       "demo.internal",
			Kind:       apperr.KindInternal,
			HTTPStatus: http.StatusInternalServerError,
			Message:    "internal error",
			Cause:      errors.New("db failed"),
			Route:      "/api/v1/items",
			Method:     http.MethodGet,
		})
		telemetry.CapturePanic(t.Context(), telemetry.PanicReport{
			Panic:     "unexpected crash",
			Component: "worker",
		})

		if sink.Len() != 2 {
			t.Fatalf("sink.Len() = %d, want 2", sink.Len())
		}
		evs := sink.Events()
		if evs[0].Tags["apperr.code"] != "demo.internal" || evs[0].Level != "error" {
			t.Fatalf("unexpected first error event: %+v", evs[0])
		}
		if evs[1].Level != "fatal" || evs[1].Tags["component"] != "worker" {
			t.Fatalf("unexpected second panic event: %+v", evs[1])
		}
	})

	// After subtest cleanup, further captures must not deliver into the torn-down sink.
	before := leakedSink.Len()
	telemetry.CaptureRequestError(t.Context(), telemetry.RequestErrorReport{
		Code:       "demo.after_cleanup",
		Kind:       apperr.KindInternal,
		HTTPStatus: http.StatusInternalServerError,
		Cause:      errors.New("late error"),
	})
	if leakedSink.Len() != before {
		t.Fatalf("expected cleaned-up sink not to receive late events: before=%d after=%d", before, leakedSink.Len())
	}
}

func TestLogCaptureGroupsAttrsLevelsAndConcurrency(t *testing.T) {
	t.Parallel()

	capLogs := telemetrytest.NewLogCapture()
	base := capLogs.Logger()

	// No-op WithGroup("") and empty WithAttrs must preserve behavior.
	same := base.WithGroup("").With()
	same.DebugContext(t.Context(), "boot_debug", slog.String("phase", "init"))

	child := base.
		With(slog.String("service_name", "edge")).
		WithGroup("http").
		With(slog.String("method", "POST")).
		WithGroup("auth")

	child.InfoContext(
		t.Context(),
		"request_handled",
		slog.Int("status_code", http.StatusOK),
		slog.Group("principal", slog.String("role", "member")),
		slog.Group("", slog.String("inlined_key", "yes")),
		slog.Group("empty_group"),
		slog.Any("target", sampleLogValuer{name: "alpha", code: 7}),
	)

	// Override a pre-attached attribute with a record-level attribute.
	base.With(slog.String("state", "old")).WarnContext(t.Context(), "state_changed", slog.String("state", "new"))
	base.ErrorContext(t.Context(), "fatal_step", slog.String("reason", "timeout"))

	// Interop with telemetry.WideEvent.Emit.
	ctx, we := telemetry.NewWideEvent(t.Context())
	we.Set("request_id", "req-99")
	we.Emit(ctx, base, "http_request", http.StatusOK, 5*time.Millisecond)

	if !capLogs.HasMessage("boot_debug") || !capLogs.HasMessage("request_handled") || !capLogs.HasMessage("http_request") {
		t.Fatalf("HasMessage failed on recorded messages: %+v", capLogs.Records())
	}
	if capLogs.HasMessage("never_logged") {
		t.Fatal("HasMessage returned true for absent message")
	}

	if got := capLogs.CountLevel(slog.LevelDebug); got != 1 {
		t.Fatalf("CountLevel(Debug) = %d, want 1", got)
	}
	if got := capLogs.CountLevel(slog.LevelInfo); got != 2 {
		t.Fatalf("CountLevel(Info) = %d, want 2", got)
	}
	if got := capLogs.CountLevel(slog.LevelWarn); got != 1 {
		t.Fatalf("CountLevel(Warn) = %d, want 1", got)
	}
	if got := capLogs.CountLevel(slog.LevelError); got != 1 {
		t.Fatalf("CountLevel(Error) = %d, want 1", got)
	}

	recs := capLogs.Records()
	if len(recs) != 5 {
		t.Fatalf("len(Records()) = %d, want 5", len(recs))
	}

	wantGrouped := map[string]any{
		"service_name":             "edge",
		"http.method":              "POST",
		"http.auth.status_code":    int64(http.StatusOK),
		"http.auth.principal.role": "member",
		"http.auth.inlined_key":    "yes",
		"http.auth.target.name":    "alpha",
		"http.auth.target.code":    int64(7),
	}
	gotGrouped := recs[1].Attrs
	for k, want := range wantGrouped {
		if gotGrouped[k] != want {
			t.Errorf("record[1].Attrs[%q] = %#v, want %#v (all=%#v)", k, gotGrouped[k], want, gotGrouped)
		}
	}
	if _, exists := gotGrouped["http.auth.empty_group"]; exists {
		t.Fatalf("expected empty_group to be omitted, got %#v", gotGrouped)
	}
	if recs[2].Attrs["state"] != "new" {
		t.Fatalf("expected record attr to override WithAttr, got %#v", recs[2].Attrs)
	}
	if recs[4].Attrs["request_id"] != "req-99" {
		t.Fatalf("expected WideEvent.Emit attrs to be captured, got %#v", recs[4].Attrs)
	}

	// Verify Records() returns a defensive copy of Attrs.
	recs[0].Attrs["phase"] = "mutated"
	if capLogs.Records()[0].Attrs["phase"] != "init" {
		t.Fatal("Records() did not defensively clone record Attrs")
	}

	capLogs.Reset()
	if len(capLogs.Records()) != 0 || capLogs.CountLevel(slog.LevelInfo) != 0 {
		t.Fatalf("expected empty LogCapture after Reset, got %+v", capLogs.Records())
	}

	// Verify concurrent logging across derived loggers under -race.
	const writers = 8
	var wg sync.WaitGroup
	wg.Add(writers)
	for i := range writers {
		derived := base.WithGroup("worker").With(slog.Int("worker_id", i))
		go func(l *slog.Logger) {
			defer wg.Done()
			l.InfoContext(t.Context(), "tick", slog.Bool("ok", true))
		}(derived)
	}
	wg.Wait()

	if got := capLogs.CountLevel(slog.LevelInfo); got != writers {
		t.Fatalf("concurrent Info count = %d, want %d", got, writers)
	}
}
