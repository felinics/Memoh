package telemetry_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/slogtest"
	"time"

	otelruntime "go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestWideEventEmitIncludesFlagsAndTraceCorrelation(t *testing.T) {
	t.Parallel()

	p := telemetrytest.NewProviders(t)

	// Verify WideEvent.Emit injects trace_id and span_id even on a plain slog JSONHandler,
	// and avoids duplicate keys when used with telemetry.NewLogger.
	var plainBuf bytes.Buffer
	plainLogger := slog.New(slog.NewJSONHandler(&plainBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	var telBuf bytes.Buffer
	telLogger := telemetry.NewLogger(&telBuf, slog.LevelInfo)

	spanCtx, span := p.TracerProvider.Tracer("test").Start(t.Context(), "GET /api/v1/tenants")
	defer span.End()

	ctx, we := telemetry.NewWideEvent(spanCtx)
	we.Set("route", "GET /api/v1/tenants")
	telemetry.WideEventFromContext(ctx).RecordFlag("new_planner", true)
	we.Emit(ctx, plainLogger, "http_request", 200, 12*time.Millisecond)
	we.Emit(ctx, telLogger, "http_request", 200, 12*time.Millisecond)

	wantTraceID := span.SpanContext().TraceID().String()
	wantSpanID := span.SpanContext().SpanID().String()

	for name, out := range map[string]string{"plain": plainBuf.String(), "telemetry": telBuf.String()} {
		if got := strings.Count(out, `"trace_id"`); got != 1 {
			t.Fatalf("%s logger trace_id key count = %d, want 1 in: %s", name, got, out)
		}
		if got := strings.Count(out, `"span_id"`); got != 1 {
			t.Fatalf("%s logger span_id key count = %d, want 1 in: %s", name, got, out)
		}
		var parsed struct {
			Flags struct {
				NewPlanner bool `json:"new_planner"`
			} `json:"flags"`
			HTTPStatus int    `json:"http_status"`
			TraceID    string `json:"trace_id"`
			SpanID     string `json:"span_id"`
		}
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("unmarshal %s JSON log: %v", name, err)
		}
		if !parsed.Flags.NewPlanner || parsed.HTTPStatus != http.StatusOK {
			t.Fatalf("%s logger unexpected wide event output: %s", name, out)
		}
		if parsed.TraceID != wantTraceID || parsed.SpanID != wantSpanID {
			t.Fatalf("%s logger trace correlation = (%s, %s), want (%s, %s)", name, parsed.TraceID, parsed.SpanID, wantTraceID, wantSpanID)
		}
	}
}

func TestWideEventStreamingErrorPromotesLogLevelAndStampsRootSpan(t *testing.T) {
	t.Parallel()

	p := telemetrytest.NewProviders(t)

	var buf bytes.Buffer
	logger := telemetry.NewLogger(&buf, slog.LevelInfo)

	spanCtx, span := p.TracerProvider.Tracer("test").Start(t.Context(), "POST /stream")
	ctx, we := telemetry.NewWideEvent(spanCtx)
	we.SetRootSpan(span)
	we.SetAuth("customer", "usr_1", "tnt_1")
	we.SetError("stream.internal", "internal", http.StatusInternalServerError)
	we.Emit(ctx, logger, "http_request", http.StatusOK, 15*time.Millisecond)
	span.End()

	var logged struct {
		Level           string `json:"level"`
		HTTPStatus      int    `json:"http_status"`
		ErrorHTTPStatus int    `json:"error_http_status"`
		ErrorCode       string `json:"error_code"`
		Plane           string `json:"plane"`
		ActorID         string `json:"actor_id"`
		TenantID        string `json:"tenant_id"`
	}
	if err := json.Unmarshal(buf.Bytes(), &logged); err != nil {
		t.Fatalf("unmarshal wide event JSON: %v (%s)", err, buf.String())
	}
	if logged.Level != "ERROR" || logged.HTTPStatus != http.StatusOK || logged.ErrorHTTPStatus != http.StatusInternalServerError {
		t.Fatalf("unexpected streaming error log record: %+v", logged)
	}
	if logged.ErrorCode != "stream.internal" || logged.Plane != "customer" || logged.ActorID != "usr_1" || logged.TenantID != "tnt_1" {
		t.Fatalf("unexpected correlation fields on wide event: %+v", logged)
	}

	spans := p.Spans()
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
	gotAttrs := make(map[string]string, len(spans[0].Attributes))
	for _, kv := range spans[0].Attributes {
		gotAttrs[string(kv.Key)] = kv.Value.AsString()
	}
	if gotAttrs["auth.plane"] != "customer" || gotAttrs["actor.id"] != "usr_1" || gotAttrs["tenant.id"] != "tnt_1" {
		t.Fatalf("expected correlation attributes stamped on root span, got %+v", gotAttrs)
	}
}

func TestAllowlistExporterStripsDisallowedAttributes(t *testing.T) {
	t.Parallel()

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(telemetry.NewAllowlistExporter(memExp)),
	)
	t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })

	_, span := tp.Tracer("test").Start(
		t.Context(),
		"http.handle",
		trace.WithAttributes(
			attribute.String("http.request.method", "POST"),
			attribute.String("db.system", "postgresql"),
			attribute.String("blob.operation", "presign_put"),
			attribute.String("blob.bucket", "assets-prod"),
			attribute.String("tenant.id", "01950000-0000-7000-8000-000000000001"),
			attribute.String("apperr.code", "iam.invalid_input"),
			attribute.String("apperr.kind", "invalid_input"),
			attribute.Bool("apperr.retryable", false),
			attribute.String("user.email", "alice@example.com"),
		),
	)
	span.SetAttributes(
		attribute.String("feature_flag.key", "exp.fast_path"),
		attribute.String("secret_token", "sk_live_12345"),
		attribute.String("raw_body", `{"password":"hunter2"}`),
	)
	span.AddEvent("flag_checked", trace.WithAttributes(
		attribute.String("feature_flag.key", "exp.fast_path"),
		attribute.String("user.email", "alice@example.com"),
		attribute.String("api_key", "secret-key"),
	))
	span.End()

	spans := memExp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("exported spans = %d, want 1", len(spans))
	}

	gotAttrs := make(map[string]string, len(spans[0].Attributes))
	for _, kv := range spans[0].Attributes {
		gotAttrs[string(kv.Key)] = kv.Value.AsString()
	}

	for _, wantKey := range []string{"http.request.method", "db.system", "blob.operation", "blob.bucket", "tenant.id", "feature_flag.key", "apperr.code", "apperr.kind"} {
		if _, ok := gotAttrs[wantKey]; !ok {
			t.Fatalf("expected allowlisted attribute %q to be preserved, got %v", wantKey, gotAttrs)
		}
	}
	for _, forbiddenKey := range []string{"user.email", "secret_token", "raw_body"} {
		if val, leaked := gotAttrs[forbiddenKey]; leaked {
			t.Fatalf("PII/secret attribute %q leaked with value %q", forbiddenKey, val)
		}
	}

	if len(spans[0].Events) != 1 {
		t.Fatalf("exported span events = %d, want 1", len(spans[0].Events))
	}
	evAttrs := make(map[string]string, len(spans[0].Events[0].Attributes))
	for _, kv := range spans[0].Events[0].Attributes {
		evAttrs[string(kv.Key)] = kv.Value.AsString()
	}
	if evAttrs["feature_flag.key"] != "exp.fast_path" {
		t.Fatalf("expected allowlisted event attribute feature_flag.key, got %v", evAttrs)
	}
	for _, forbiddenKey := range []string{"user.email", "api_key"} {
		if val, leaked := evAttrs[forbiddenKey]; leaked {
			t.Fatalf("disallowed event attribute %q leaked with value %q", forbiddenKey, val)
		}
	}
}

func TestAllowlistExporterSanitizesSecretURLsQueriesAndParameterizedRoutes(t *testing.T) {
	t.Parallel()

	tokenPattern := regexp.MustCompile(`/token/[^/?#]+`)
	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(telemetry.NewAllowlistExporter(
			memExp,
			telemetry.WithAllowlistAttrPrefixes("iam.", "notifications.", "ext.", "partner."),
			telemetry.WithAllowlistPathRedactors(telemetry.PathRedactor{
				Pattern:     tokenPattern,
				Replacement: "/token/[REDACTED]",
			}),
		)),
	)
	t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })

	_, clientSpan := tp.Tracer("test").Start(
		t.Context(),
		"outbound.call",
		trace.WithAttributes(
			attribute.String("url.full", "https://api.example.com/token/12345:SECRET/send?code=secret&state=xyz"),
			attribute.String("url.path", "/token/12345:SECRET/send"),
			attribute.String("url.query", "code=secret&state=xyz"),
			attribute.String("network.peer.address", "198.51.100.10"),
			attribute.Int("network.peer.port", 443),
			attribute.String("pgx.sql_state", "40001"),
			attribute.Int64("pgx.rows_affected", 3),
			attribute.String("user.name", "role_app_tenant"),
			attribute.String("iam.method", "passkey"),
			attribute.String("notifications.provider", "webhook-provider"),
			attribute.String("events.type", "iam.tenant.created.v1"),
			attribute.String("ratelimit.bucket", "otp"),
			attribute.String("ext.provider", "acme"),
			attribute.String("partner.method", "dispatch"),
			attribute.String("unregistered.secret", "must_drop"),
		),
	)
	clientSpan.End()

	_, webhookSpan := tp.Tracer("test").Start(
		t.Context(),
		"POST /webhooks/ext/inbound/{route_key}",
		trace.WithAttributes(
			attribute.String("http.route", "/webhooks/ext/inbound/{route_key}"),
			attribute.String("url.path", "/webhooks/ext/inbound/rk_secret"),
		),
	)
	webhookSpan.End()

	spans := memExp.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("exported spans = %d, want 2", len(spans))
	}

	clientAttrs := make(map[string]string, len(spans[0].Attributes))
	for _, kv := range spans[0].Attributes {
		clientAttrs[string(kv.Key)] = kv.Value.String()
	}

	wantFull := "https://api.example.com/token/[REDACTED]/send?code=REDACTED&state=REDACTED"
	if clientAttrs["url.full"] != wantFull {
		t.Fatalf("url.full = %q, want %q", clientAttrs["url.full"], wantFull)
	}
	if clientAttrs["url.path"] != "/token/[REDACTED]/send" {
		t.Fatalf("url.path = %q, want /token/[REDACTED]/send", clientAttrs["url.path"])
	}
	if clientAttrs["url.query"] != "code=REDACTED&state=REDACTED" {
		t.Fatalf("url.query = %q, want code=REDACTED&state=REDACTED", clientAttrs["url.query"])
	}
	for _, kv := range spans[0].Attributes {
		val := kv.Value.String()
		if strings.Contains(val, "12345:SECRET") || strings.Contains(val, "secret") || strings.Contains(val, "xyz") {
			t.Fatalf("secret leaked in attribute %s=%q", kv.Key, val)
		}
	}
	for _, strippedKey := range []string{"user.name", "unregistered.secret"} {
		if _, leaked := clientAttrs[strippedKey]; leaked {
			t.Fatalf("expected %s to remain stripped, got %q", strippedKey, clientAttrs[strippedKey])
		}
	}
	for _, wantKey := range []string{
		"network.peer.address", "network.peer.port", "pgx.sql_state", "pgx.rows_affected",
		"iam.method", "notifications.provider", "events.type", "ratelimit.bucket",
		"ext.provider", "partner.method",
	} {
		if _, ok := clientAttrs[wantKey]; !ok {
			t.Fatalf("expected attribute %q to pass allowlist, got %v", wantKey, clientAttrs)
		}
	}

	webhookAttrs := make(map[string]string, len(spans[1].Attributes))
	for _, kv := range spans[1].Attributes {
		webhookAttrs[string(kv.Key)] = kv.Value.AsString()
	}
	if webhookAttrs["url.path"] != "/webhooks/ext/inbound/{route_key}" {
		t.Fatalf("webhook url.path = %q, want /webhooks/ext/inbound/{route_key}", webhookAttrs["url.path"])
	}

	// Default allowlist without injected options must drop domain-specific prefixes (iam., notifications., ext.).
	defaultExp := tracetest.NewInMemoryExporter()
	defaultTP := sdktrace.NewTracerProvider(sdktrace.WithSyncer(telemetry.NewAllowlistExporter(defaultExp)))
	t.Cleanup(func() { _ = defaultTP.Shutdown(t.Context()) })
	_, defaultSpan := defaultTP.Tracer("test").Start(
		t.Context(),
		"default.check",
		trace.WithAttributes(
			attribute.String("events.type", "demo.v1"),
			attribute.String("iam.method", "passkey"),
			attribute.String("notifications.provider", "smtp"),
			attribute.String("ext.provider", "acme"),
		),
	)
	defaultSpan.End()
	defaultSpans := defaultExp.GetSpans()
	if len(defaultSpans) != 1 {
		t.Fatalf("default exported spans = %d, want 1", len(defaultSpans))
	}
	var sawEventsType bool
	for _, kv := range defaultSpans[0].Attributes {
		switch kv.Key {
		case "events.type":
			sawEventsType = true
		case "iam.method", "notifications.provider", "ext.provider":
			t.Fatalf("expected neutral kernel allowlist to drop %s without explicit WithAllowlistAttrPrefixes, got %v", kv.Key, defaultSpans[0].Attributes)
		}
	}
	if !sawEventsType {
		t.Fatalf("expected kernel prefix events.type to pass default allowlist, got %v", defaultSpans[0].Attributes)
	}
}

func TestTraceLogHandlerInjectsTraceAndSpanIDs(t *testing.T) {
	t.Parallel()

	p := telemetrytest.NewProviders(t)

	var buf bytes.Buffer
	cfg := telemetry.DefaultConfig("edge-api")
	cfg.LogFormat = "json"
	logger := telemetry.NewLoggerFromConfig(&buf, cfg)

	// Logging without an active span must not emit empty trace_id/span_id fields.
	logger.InfoContext(t.Context(), "outside_span")
	firstLine := strings.TrimSpace(buf.String())
	if strings.Contains(firstLine, `"trace_id"`) || strings.Contains(firstLine, `"span_id"`) {
		t.Fatalf("expected no trace_id/span_id outside active span, got: %s", firstLine)
	}

	buf.Reset()
	spanCtx, span := p.TracerProvider.Tracer("test").Start(t.Context(), "inside_op")
	logger.With(slog.String("component", "router")).InfoContext(spanCtx, "inside_span")
	span.End()

	var record map[string]any
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatalf("unmarshal slog JSON output: %v (raw: %s)", err, buf.String())
	}
	if record["trace_id"] != span.SpanContext().TraceID().String() {
		t.Fatalf("trace_id = %v, want %s", record["trace_id"], span.SpanContext().TraceID().String())
	}
	if record["span_id"] != span.SpanContext().SpanID().String() {
		t.Fatalf("span_id = %v, want %s", record["span_id"], span.SpanContext().SpanID().String())
	}
	if record["service_name"] != "edge-api" || record["component"] != "router" {
		t.Fatalf("missing base/child slog attributes: %v", record)
	}
	if id, _ := record["service_instance_id"].(string); id == "" {
		t.Fatalf("expected non-empty service_instance_id in log record: %v", record)
	}
}

func TestSetupShutdownLifecycleAndTraceContextOnlyPropagator(t *testing.T) {
	memExp := tracetest.NewInMemoryExporter()
	metricReader := sdkmetric.NewManualReader()

	cfg := telemetry.DefaultConfig("edge-api")
	cfg.Environment = "staging"
	cfg.InstanceID = "cell-us-east-1a-01"
	cfg.TraceSampleRatio = 1.0

	rt, err := telemetry.Setup(
		t.Context(),
		cfg,
		telemetry.WithSpanExporter(memExp),
		telemetry.WithMetricReader(metricReader),
	)
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	if !rt.Enabled() || rt.TracerProvider() == nil || rt.MeterProvider() == nil {
		t.Fatal("expected TracerProvider and MeterProvider to be initialized when exporters/readers are provided")
	}

	// Verify global propagator injects W3C traceparent and strictly ignores W3C baggage.
	member, err := baggage.NewMember("tenant_secret", "sensitive")
	if err != nil {
		t.Fatalf("baggage.NewMember: %v", err)
	}
	bag, err := baggage.New(member)
	if err != nil {
		t.Fatalf("baggage.New: %v", err)
	}
	ctx := baggage.ContextWithBaggage(t.Context(), bag)
	ctx, span := otel.Tracer("test").Start(ctx, "propagate_check")
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	span.End()

	if carrier.Get("traceparent") == "" {
		t.Fatalf("expected traceparent to be injected, got carrier=%v", carrier)
	}
	if leaked := carrier.Get("baggage"); leaked != "" {
		t.Fatalf("expected baggage propagation to be disabled, but got baggage=%q", leaked)
	}

	if err := rt.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
}

func TestSuppressTracingDropsRootAndChildSpans(t *testing.T) {
	memExp := tracetest.NewInMemoryExporter()
	cfg := telemetry.DefaultConfig("edge-api")
	cfg.TraceSampleRatio = 1.0

	rt, err := telemetry.Setup(t.Context(), cfg, telemetry.WithSpanExporter(memExp))
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.WithoutCancel(t.Context())) })

	if telemetry.IsTracingSuppressed(t.Context()) {
		t.Fatal("expected plain context not to have tracing suppressed")
	}

	suppressedCtx := telemetry.SuppressTracing(t.Context())
	if !telemetry.IsTracingSuppressed(suppressedCtx) {
		t.Fatal("expected SuppressTracing context to report IsTracingSuppressed=true")
	}

	// Simulate /readyz probe calling downstream Postgres & Redis instrumentation on suppressedCtx.
	dbCtx, dbSpan := otel.Tracer("otelpgx").Start(suppressedCtx, "db.ping")
	_, redisSpan := otel.Tracer("redisotel").Start(dbCtx, "redis.ping")
	redisSpan.End()
	dbSpan.End()

	if got := len(memExp.GetSpans()); got != 0 {
		t.Fatalf("expected 0 spans under SuppressTracing context, got %d", got)
	}

	// Non-suppressed request still samples cleanly.
	_, okSpan := otel.Tracer("test").Start(t.Context(), "normal.op")
	okSpan.End()
	if got := len(memExp.GetSpans()); got != 1 {
		t.Fatalf("expected 1 span on normal context, got %d", got)
	}
}

func TestZeroCostOffModeAndOTELSDKDisabled(t *testing.T) {
	cfg := telemetry.DefaultConfig("edge-api")
	rt, err := telemetry.Setup(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Setup(off-mode) failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.WithoutCancel(t.Context())) })

	tp, mp := rt.TracerProvider(), rt.MeterProvider()
	if rt.Enabled() || tp == nil || mp != nil {
		t.Fatalf("expected export-free local trace off-mode when OTLPEndpoint is empty, got Enabled=%v tp=%T mp=%T", rt.Enabled(), tp, mp)
	}
	rootCtx, localSpan := otel.Tracer("test").Start(t.Context(), "local_off_mode_op")
	if localSpan.IsRecording() {
		t.Fatal("expected non-recording NeverSample span in export-free off-mode")
	}
	rootSC := localSpan.SpanContext()
	if !rootSC.IsValid() || rootSC.IsSampled() {
		t.Fatalf("expected valid unsampled W3C SpanContext in off-mode, got valid=%v sampled=%v trace_id=%s", rootSC.IsValid(), rootSC.IsSampled(), rootSC.TraceID())
	}
	rootCarrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(rootCtx, rootCarrier)
	wantRootTP := "00-" + rootSC.TraceID().String() + "-" + rootSC.SpanID().String() + "-00"
	if rootCarrier.Get("traceparent") != wantRootTP {
		t.Fatalf("expected W3C traceparent %q in off-mode, got %q", wantRootTP, rootCarrier.Get("traceparent"))
	}
	localSpan.End()

	// Verify incoming W3C traceparent preserves TraceID across hops and strips baggage in off-mode.
	const upstreamTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const upstreamTP = "00-" + upstreamTraceID + "-00f067aa0ba902b7-01"
	inCtx := otel.GetTextMapPropagator().Extract(t.Context(), propagation.MapCarrier{
		"traceparent": upstreamTP,
		"baggage":     "secret=1",
	})
	childCtx, childSpan := otel.Tracer("test").Start(inCtx, "forwarded_op")
	outCarrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(childCtx, outCarrier)
	childSC := childSpan.SpanContext()
	childSpan.End()

	if childSC.TraceID().String() != upstreamTraceID || !childSC.SpanID().IsValid() || childSC.IsSampled() {
		t.Fatalf("expected child span to preserve upstream TraceID %s unsampled, got trace=%s span=%s sampled=%v", upstreamTraceID, childSC.TraceID(), childSC.SpanID(), childSC.IsSampled())
	}
	wantChildTP := "00-" + upstreamTraceID + "-" + childSC.SpanID().String() + "-00"
	if outCarrier.Get("traceparent") != wantChildTP {
		t.Fatalf("expected W3C traceparent %q to propagate in off-mode, got %q", wantChildTP, outCarrier.Get("traceparent"))
	}
	if outCarrier.Get("baggage") != "" {
		t.Fatalf("expected baggage to remain stripped in off-mode, got %q", outCarrier.Get("baggage"))
	}

	// Verify metrics-only mode also installs export-free local NeverSample TracerProvider.
	metricsRT, err := telemetry.Setup(t.Context(), cfg, telemetry.WithMetricReader(sdkmetric.NewManualReader()))
	if err != nil {
		t.Fatalf("Setup(metrics-only) failed: %v", err)
	}
	t.Cleanup(func() { _ = metricsRT.Shutdown(context.WithoutCancel(t.Context())) })
	if !metricsRT.Enabled() || metricsRT.TracerProvider() == nil || metricsRT.MeterProvider() == nil {
		t.Fatalf("expected metrics-only mode to keep local TracerProvider and active MeterProvider, got Enabled=%v tp=%T mp=%T", metricsRT.Enabled(), metricsRT.TracerProvider(), metricsRT.MeterProvider())
	}
	_, metricsOnlySpan := metricsRT.TracerProvider().Tracer("test").Start(t.Context(), "metrics_only_op")
	if metricsOnlySpan.IsRecording() || !metricsOnlySpan.SpanContext().IsValid() {
		t.Fatalf("expected valid non-recording span in metrics-only mode, got recording=%v valid=%v", metricsOnlySpan.IsRecording(), metricsOnlySpan.SpanContext().IsValid())
	}
	metricsOnlySpan.End()

	t.Setenv("OTEL_SDK_DISABLED", "true")
	memExp := tracetest.NewInMemoryExporter()
	withEndpoint := telemetry.DefaultConfig("edge-api")
	withEndpoint.OTLPEndpoint = "127.0.0.1:4318"
	withEndpoint.OTLPInsecure = true

	disabledRT, err := telemetry.Setup(t.Context(), withEndpoint, telemetry.WithSpanExporter(memExp))
	if err != nil {
		t.Fatalf("Setup(OTEL_SDK_DISABLED=true) failed: %v", err)
	}
	if disabledRT.Enabled() || disabledRT.TracerProvider() != nil || disabledRT.MeterProvider() != nil || disabledRT.OTLPURL() != "" {
		t.Fatalf("expected OTEL_SDK_DISABLED=true to force noop off-mode, got Enabled=%v OTLPURL=%q", disabledRT.Enabled(), disabledRT.OTLPURL())
	}
	_, dropped := otel.Tracer("test").Start(t.Context(), "disabled_op")
	if dropped.SpanContext().IsValid() {
		t.Fatalf("expected invalid noop SpanContext when OTEL_SDK_DISABLED=true, got %s", dropped.SpanContext().TraceID())
	}
	dropped.End()
	if len(memExp.GetSpans()) != 0 {
		t.Fatalf("expected 0 spans when OTEL_SDK_DISABLED=true, got %d", len(memExp.GetSpans()))
	}
}

func TestStandardOTelEnvOverridesAndMetricsExporterNone(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "overridden-service")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "0.75")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")

	base := telemetry.DefaultConfig("initial-service")
	effective, disabled := telemetry.ApplyStandardOTelEnv(base)
	if disabled {
		t.Fatal("expected disabled=false")
	}
	if effective.ServiceName != "overridden-service" {
		t.Fatalf("ServiceName = %q, want overridden-service", effective.ServiceName)
	}
	if effective.OTLPEndpoint != "http://127.0.0.1:4318" || !effective.OTLPInsecure {
		t.Fatalf("unexpected effective OTLP config: endpoint=%q insecure=%v", effective.OTLPEndpoint, effective.OTLPInsecure)
	}
	if effective.TraceSampleRatio != 0.75 {
		t.Fatalf("TraceSampleRatio = %v, want 0.75", effective.TraceSampleRatio)
	}

	var logBuf bytes.Buffer
	rt, err := telemetry.SetupWithWriter(t.Context(), &logBuf, base)
	if err != nil {
		t.Fatalf("SetupWithWriter with env overrides failed: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 50*time.Millisecond)
		defer cancel()
		_ = rt.Shutdown(shutCtx)
	})

	if rt.TracerProvider() == nil {
		t.Fatal("expected TracerProvider enabled when OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is set")
	}
	if rt.MeterProvider() != nil {
		t.Fatal("expected MeterProvider nil when OTEL_METRICS_EXPORTER=none")
	}
	rt.Logger().InfoContext(t.Context(), "env_check")
	if !strings.Contains(logBuf.String(), `"service_name":"overridden-service"`) {
		t.Fatalf("expected overridden service_name in logs, got: %s", logBuf.String())
	}

	// Verify OTEL_EXPORTER_OTLP_ENDPOINT + OTEL_EXPORTER_OTLP_INSECURE fallback when TRACES_ENDPOINT is unset.
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "collector.internal:4318")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
	eff2, _ := telemetry.ApplyStandardOTelEnv(telemetry.DefaultConfig("svc"))
	if eff2.OTLPEndpoint != "collector.internal:4318" || !eff2.OTLPInsecure {
		t.Fatalf("expected OTEL_EXPORTER_OTLP_ENDPOINT + INSECURE override, got %+v", eff2)
	}
}

func TestStartLinkedRootSpanAlwaysStartsFreshTraceWithLinks(t *testing.T) {
	t.Parallel()

	p := telemetrytest.NewProviders(t)
	tracer := p.TracerProvider.Tracer("test")

	ambientCtx, ambientSpan := tracer.Start(t.Context(), "ambient.parent")
	_, remoteSpan := tracer.Start(t.Context(), "remote.producer")
	remoteSC := remoteSpan.SpanContext()
	remoteSpan.End()
	ambientSpan.End()
	p.ResetSpans()

	_, rootSpan := telemetry.StartLinkedRootSpan(
		ambientCtx,
		tracer,
		"async.consumer",
		remoteSC,
		trace.WithSpanKind(trace.SpanKindConsumer),
	)
	rootSpan.End()

	spans := p.Spans()
	if len(spans) != 1 {
		t.Fatalf("exported spans = %d, want 1", len(spans))
	}
	got := spans[0]
	if got.Parent.IsValid() {
		t.Fatalf("expected fresh root span with no Parent, got Parent=%v", got.Parent)
	}
	if got.SpanContext.TraceID() == ambientSpan.SpanContext().TraceID() || got.SpanContext.TraceID() == remoteSC.TraceID() {
		t.Fatalf("expected fresh TraceID distinct from ambient and remote producer, got %s", got.SpanContext.TraceID())
	}
	if len(got.Links) != 2 {
		t.Fatalf("expected 2 SpanLinks (remoteParent + ambient), got %d", len(got.Links))
	}
}

func TestExtendedLatencyBucketsAndGoRuntimeMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader(sdkmetric.WithProducer(otelruntime.NewProducer()))
	memExp := tracetest.NewInMemoryExporter()
	cfg := telemetry.DefaultConfig("edge-api")
	cfg.TraceSampleRatio = 1.0

	customBounds := []float64{0.1, 1.0, 10.0}
	rt, err := telemetry.Setup(
		t.Context(),
		cfg,
		telemetry.WithSpanExporter(memExp),
		telemetry.WithMetricReader(reader),
		telemetry.WithExtraExtendedLatencyInstruments("domain.ext.request.duration"),
		telemetry.WithExtraSLALatencyInstruments("domain.sla.resolution.duration"),
		telemetry.WithHistogramViews(customBounds, "domain.custom.queue.duration"),
		telemetry.WithExtraTraceAttrPrefixes("ext."),
		telemetry.WithPathRedactionPattern(regexp.MustCompile(`/token/[^/?#]+`), "/token/[REDACTED]"),
	)
	if err != nil {
		t.Fatalf("Setup with options failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.WithoutCancel(t.Context())) })

	// Verify Setup wired injected trace allowlist prefixes and path redactors.
	_, span := otel.Tracer("test").Start(
		t.Context(),
		"ext.call",
		trace.WithAttributes(
			attribute.String("ext.provider", "acme"),
			attribute.String("url.full", "https://api.example.com/token/secret-999/items?key=val"),
			attribute.String("dropped.key", "nope"),
		),
	)
	span.End()
	exported := memExp.GetSpans()
	if len(exported) != 1 {
		t.Fatalf("exported spans = %d, want 1", len(exported))
	}
	spanAttrs := make(map[string]string, len(exported[0].Attributes))
	for _, kv := range exported[0].Attributes {
		spanAttrs[string(kv.Key)] = kv.Value.AsString()
	}
	if spanAttrs["ext.provider"] != "acme" {
		t.Fatalf("expected injected ext.provider attribute, got %v", spanAttrs)
	}
	if spanAttrs["url.full"] != "https://api.example.com/token/[REDACTED]/items?key=REDACTED" {
		t.Fatalf("url.full = %q, want redacted token path and query", spanAttrs["url.full"])
	}
	if _, leaked := spanAttrs["dropped.key"]; leaked {
		t.Fatalf("unexpected non-allowlisted attribute dropped.key in %v", spanAttrs)
	}

	meter := otel.Meter("test")
	targetInstruments := []string{
		"http.server.request.duration",
		"http.client.request.duration",
		"rpc.server.duration",
		"rpc.client.duration",
		"messaging.process.duration",
		"blob.operation.duration",
		"events.subscriber.duration",
		"domain.ext.request.duration",
	}
	slaInstruments := []string{
		"domain.sla.resolution.duration",
	}
	customInstrument := "domain.custom.queue.duration"
	for _, name := range targetInstruments {
		hist, hErr := meter.Float64Histogram(name)
		if hErr != nil {
			t.Fatalf("create histogram %s: %v", name, hErr)
		}
		hist.Record(t.Context(), 180.0)
	}
	for _, name := range slaInstruments {
		hist, hErr := meter.Float64Histogram(name)
		if hErr != nil {
			t.Fatalf("create SLA histogram %s: %v", name, hErr)
		}
		hist.Record(t.Context(), 3600.0)
	}
	customHist, hErr := meter.Float64Histogram(customInstrument)
	if hErr != nil {
		t.Fatalf("create custom histogram %s: %v", customInstrument, hErr)
	}
	customHist.Record(t.Context(), 2.5)
	dbHist, hErr := meter.Float64Histogram("db.client.operation.duration")
	if hErr != nil {
		t.Fatalf("create db histogram: %v", hErr)
	}
	dbHist.Record(t.Context(), 12.0)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect metrics: %v", err)
	}

	seenExtended := make(map[string]bool)
	seenSLA := make(map[string]bool)
	var sawCustom, sawDBDuration, sawGoroutineMetric, sawScheduleDuration bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "go.goroutine.count":
				sawGoroutineMetric = true
			case "go.schedule.duration":
				sawScheduleDuration = true
			case "db.client.operation.duration":
				histData, ok := m.Data.(metricdata.Histogram[float64])
				if !ok || len(histData.DataPoints) == 0 {
					t.Fatalf("expected Histogram data points for %s, got %T", m.Name, m.Data)
				}
				if !slices.Equal(histData.DataPoints[0].Bounds, telemetry.DBOperationDurationBuckets) {
					t.Fatalf("%s bounds = %v, want %v", m.Name, histData.DataPoints[0].Bounds, telemetry.DBOperationDurationBuckets)
				}
				sawDBDuration = true
			case customInstrument:
				histData, ok := m.Data.(metricdata.Histogram[float64])
				if !ok || len(histData.DataPoints) == 0 {
					t.Fatalf("expected Histogram data points for %s, got %T", m.Name, m.Data)
				}
				if !slices.Equal(histData.DataPoints[0].Bounds, customBounds) {
					t.Fatalf("%s bounds = %v, want %v", m.Name, histData.DataPoints[0].Bounds, customBounds)
				}
				sawCustom = true
			}
			if slices.Contains(targetInstruments, m.Name) {
				histData, ok := m.Data.(metricdata.Histogram[float64])
				if !ok || len(histData.DataPoints) == 0 {
					t.Fatalf("expected Histogram data points for %s, got %T", m.Name, m.Data)
				}
				if !slices.Equal(histData.DataPoints[0].Bounds, telemetry.ExtendedLatencyBuckets) {
					t.Fatalf("%s bounds = %v, want %v", m.Name, histData.DataPoints[0].Bounds, telemetry.ExtendedLatencyBuckets)
				}
				seenExtended[m.Name] = true
			}
			if slices.Contains(slaInstruments, m.Name) {
				histData, ok := m.Data.(metricdata.Histogram[float64])
				if !ok || len(histData.DataPoints) == 0 {
					t.Fatalf("expected Histogram data points for %s, got %T", m.Name, m.Data)
				}
				if !slices.Equal(histData.DataPoints[0].Bounds, telemetry.SLADurationBuckets) {
					t.Fatalf("%s bounds = %v, want %v", m.Name, histData.DataPoints[0].Bounds, telemetry.SLADurationBuckets)
				}
				seenSLA[m.Name] = true
			}
		}
	}

	for _, name := range targetInstruments {
		if !seenExtended[name] {
			t.Errorf("missing extended 300s histogram view on %s", name)
		}
	}
	for _, name := range slaInstruments {
		if !seenSLA[name] {
			t.Errorf("missing SLA histogram view on %s", name)
		}
	}
	if !sawCustom {
		t.Errorf("missing custom histogram view on %s", customInstrument)
	}
	if !sawDBDuration {
		t.Error("missing DB 15s histogram view on db.client.operation.duration")
	}
	if !sawGoroutineMetric || !sawScheduleDuration {
		t.Fatalf("expected go.goroutine.count (%v) and go.schedule.duration (%v)", sawGoroutineMetric, sawScheduleDuration)
	}
}

func TestConfigValidateAndNewLoggerFromConfig(t *testing.T) {
	cfg := telemetry.DefaultConfig("edge-api")
	cfg.LogLevel = "debug"
	cfg.LogFormat = "text"
	cfg.AddSource = true
	cfg.OTLPEndpoint = "127.0.0.1:4318"
	cfg.OTLPInsecure = true
	cfg.TraceSampleRatio = 1.0

	rt, err := telemetry.NewRuntime(nil, cfg)
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	t.Cleanup(func() {
		// Short timeout since 127.0.0.1:4318 has no collector listening in unit tests.
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 50*time.Millisecond)
		defer cancel()
		_ = rt.Shutdown(shutCtx)
	})
	if rt.OTLPURL() != "http://127.0.0.1:4318" {
		t.Fatalf("OTLPURL = %q, want http://127.0.0.1:4318", rt.OTLPURL())
	}

	var buf bytes.Buffer
	cfg.InstanceID = "inst-01"
	cfg.SentryRelease = "v2.1.0"
	logger := telemetry.NewLoggerFromConfig(&buf, cfg)
	logger.DebugContext(t.Context(), "bootstrapped")
	logged := buf.String()
	if !strings.Contains(logged, "service_name=edge-api") ||
		!strings.Contains(logged, "service_instance_id=inst-01") ||
		!strings.Contains(logged, "service_version=v2.1.0") ||
		!strings.Contains(logged, "telemetry_otlp_endpoint=http://127.0.0.1:4318") ||
		!strings.Contains(logged, "source=") ||
		!strings.Contains(logged, "bootstrapped") {
		t.Fatalf("expected text format with snake_case service metadata and source, got: %s", logged)
	}

	badRatio := telemetry.DefaultConfig("edge-api")
	badRatio.TraceSampleRatio = 1.5
	if err := badRatio.Validate(); err == nil {
		t.Fatal("expected Validate to reject trace_sample_ratio > 1")
	}

	badInsecure := telemetry.DefaultConfig("edge-api")
	badInsecure.OTLPInsecure = true
	if err := badInsecure.Validate(); err == nil {
		t.Fatal("expected Validate to reject otlp_insecure without otlp_endpoint")
	}
}

func TestSetupOmitsImplicitLocalDeploymentEnvironment(t *testing.T) {
	t.Setenv("OTEL_DEPLOYMENT_ENVIRONMENT", "")

	memExp := tracetest.NewInMemoryExporter()
	cfg := telemetry.DefaultConfig("edge-api")
	cfg.TraceSampleRatio = 1.0
	rt, err := telemetry.Setup(t.Context(), cfg, telemetry.WithSpanExporter(memExp))
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.WithoutCancel(t.Context())) })

	_, sp := otel.Tracer("test").Start(t.Context(), "env.check")
	sp.End()

	spans := memExp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
	for _, kv := range spans[0].Resource.Attributes() {
		if kv.Key == "deployment.environment.name" {
			t.Fatalf("expected deployment.environment.name to be omitted when Environment is unset, got %q", kv.Value.AsString())
		}
	}
}

func TestTraceLogHandlerCompliance(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	handler := telemetry.NewLogger(&buf, slog.LevelDebug).Handler()

	results := func() []map[string]any {
		var ms []map[string]any
		for line := range bytes.SplitSeq(bytes.TrimSpace(buf.Bytes()), []byte{'\n'}) {
			if len(line) == 0 {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal(line, &m); err != nil {
				t.Fatalf("unmarshal slogtest line %q: %v", line, err)
			}
			ms = append(ms, m)
		}
		return ms
	}

	if err := slogtest.TestHandler(handler, results); err != nil {
		t.Fatalf("slogtest.TestHandler(traceLogHandler) failed: %v", err)
	}
}

func TestTraceLogHandlerInjectsWideEventAttrsWithoutDuplication(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := telemetry.NewLogger(&buf, slog.LevelInfo)

	ctx, we := telemetry.NewWideEvent(t.Context())
	we.Set("request_id", "req-42")
	we.SetAuth("customer", "usr_123", "tnt_456")
	we.SetCredentialKind("pat")

	// 1. Auto-inject all WideEvent correlation attrs on normal InfoContext logs.
	logger.InfoContext(ctx, "domain_action", slog.String("step", "validate"))
	line1 := strings.TrimSpace(buf.String())
	var rec1 map[string]any
	if err := json.Unmarshal([]byte(line1), &rec1); err != nil {
		t.Fatalf("unmarshal auto-injected record: %v (%s)", err, line1)
	}
	for k, want := range map[string]string{
		"request_id":      "req-42",
		"plane":           "customer",
		"actor_id":        "usr_123",
		"tenant_id":       "tnt_456",
		"credential_kind": "pat",
		"step":            "validate",
	} {
		if rec1[k] != want {
			t.Fatalf("record[%q] = %v, want %q (line=%s)", k, rec1[k], want, line1)
		}
	}

	// 2. Explicit attrs on the record or via With(...) must NOT be duplicated.
	buf.Reset()
	logger.With(slog.String("tenant_id", "explicit-tenant")).InfoContext(
		ctx,
		"domain_override",
		slog.String("actor_id", "explicit-actor"),
		slog.String("credential_kind", "session"),
	)
	line2 := strings.TrimSpace(buf.String())
	for _, key := range []string{"request_id", "plane", "actor_id", "tenant_id", "credential_kind"} {
		if got := strings.Count(line2, `"`+key+`"`); got != 1 {
			t.Fatalf("key %q appeared %d times (want 1) in: %s", key, got, line2)
		}
	}
	var rec2 map[string]any
	if err := json.Unmarshal([]byte(line2), &rec2); err != nil {
		t.Fatalf("unmarshal override record: %v (%s)", err, line2)
	}
	if rec2["tenant_id"] != "explicit-tenant" || rec2["actor_id"] != "explicit-actor" || rec2["credential_kind"] != "session" {
		t.Fatalf("explicit attrs were not preserved: %v", rec2)
	}

	// 3. WideEvent.Emit itself must emit credential_kind without duplicating any correlation key.
	buf.Reset()
	we.Emit(ctx, logger, "http_request", http.StatusOK, 5*time.Millisecond)
	line3 := strings.TrimSpace(buf.String())
	for _, key := range []string{"request_id", "plane", "actor_id", "tenant_id", "credential_kind"} {
		if got := strings.Count(line3, `"`+key+`"`); got != 1 {
			t.Fatalf("WideEvent.Emit key %q appeared %d times (want 1) in: %s", key, got, line3)
		}
	}
	var rec3 map[string]any
	if err := json.Unmarshal([]byte(line3), &rec3); err != nil {
		t.Fatalf("unmarshal wide event emit record: %v (%s)", err, line3)
	}
	if rec3["credential_kind"] != "pat" {
		t.Fatalf("WideEvent.Emit credential_kind = %v, want pat", rec3["credential_kind"])
	}
}

func TestRecordAdminReadTargetPopulatesWideEventSafely(t *testing.T) {
	t.Parallel()

	// No-op when no WideEvent is bound.
	telemetry.RecordAdminReadTarget(t.Context(), "TENANT", "tnt_1", "tnt_1")

	ctx, we := telemetry.NewWideEvent(t.Context())
	telemetry.RecordAdminReadTarget(ctx, "TENANT", "tnt_123", "tnt_123")
	attrs, _ := we.Snapshot()
	if attrs["admin_target_type"] != "TENANT" || attrs["admin_target_id"] != "tnt_123" || attrs["admin_target_tenant_id"] != "tnt_123" {
		t.Fatalf("unexpected admin target attrs: %+v", attrs)
	}

	ctx2, we2 := telemetry.NewWideEvent(t.Context())
	telemetry.RecordAdminReadTarget(ctx2, "USER", "*", "")
	attrs2, _ := we2.Snapshot()
	if attrs2["admin_target_type"] != "USER" || attrs2["admin_target_id"] != "*" {
		t.Fatalf("unexpected wildcard admin target attrs: %+v", attrs2)
	}
	if _, exists := attrs2["admin_target_tenant_id"]; exists {
		t.Fatalf("empty targetTenantID must not populate admin_target_tenant_id: %+v", attrs2)
	}
}
