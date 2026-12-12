package httpkit_test

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type fakeSQLStateError struct {
	code string
}

func (e fakeSQLStateError) Error() string    { return "lock not available (" + e.code + ")" }
func (e fakeSQLStateError) SQLState() string { return e.code }

func TestEdgeMiddlewarePanicRecoveryAndAbortPassthrough(t *testing.T) {
	sink := telemetrytest.SetupErrorSink(t)
	prov := telemetrytest.NewProviders(t)
	prov.InstallGlobal(t)

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)

	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "panicBeforeHeader", Method: http.MethodGet, Path: "/panic-before-header"},
		authctx.Public,
		func(http.ResponseWriter, *http.Request) {
			panic("boom before header")
		},
	)
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "panicAfterHeader", Method: http.MethodGet, Path: "/panic-after-header"},
		authctx.Public,
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial-stream"))
			panic("boom after header")
		},
	)
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "abortRoute", Method: http.MethodGet, Path: "/abort"},
		authctx.Public,
		func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		},
	)

	handler := httpkit.EdgeMiddleware(
		rt,
		httpkit.DefaultEdgeConfig(),
		nil,
		logger,
		otelhttp.WithTracerProvider(prov.TracerProvider),
	)

	// 1. Panic before headers: sanitized 500 JSON + 1 fatal Sentry event + panic metric + exception stacktrace.
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/panic-before-header", nil)
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusInternalServerError {
		t.Fatalf("panic before header status = %d, want 500", rec1.Code)
	}
	var problem httpkit.ProblemDetail
	if err := json.Unmarshal(rec1.Body.Bytes(), &problem); err != nil {
		t.Fatalf("unmarshal ProblemDetail: %v (%s)", err, rec1.Body.String())
	}
	if problem.Code != apperr.CodeInternalError || strings.Contains(problem.Detail, "boom before header") {
		t.Fatalf("unexpected sanitized problem payload: %+v", problem)
	}

	// 2. Panic after headers flushed: preserves 200 partial stream, emits WideEvent, records 1 fatal Sentry event.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/panic-after-header", nil)
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || rec2.Body.String() != "partial-stream" {
		t.Fatalf("panic after header altered response: code=%d body=%q", rec2.Code, rec2.Body.String())
	}

	// 3. http.ErrAbortHandler must re-panic and emit ZERO Sentry events.
	var rePanicked any
	func() {
		defer func() { rePanicked = recover() }()
		rec3 := httptest.NewRecorder()
		req3 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/abort", nil)
		handler.ServeHTTP(rec3, req3)
	}()
	if !httpkit.IsAbortHandlerPanic(rePanicked) {
		t.Fatalf("expected http.ErrAbortHandler passthrough, got %v", rePanicked)
	}

	events := sink.Events()
	if len(events) != 2 {
		t.Fatalf("captured Sentry events = %d, want 2 (abort must not be captured)", len(events))
	}
	for i, ev := range events {
		if ev.Level != "fatal" || ev.Mechanism != "memoh.panic" || ev.Handled {
			t.Fatalf("event[%d] unexpected: %+v", i, ev)
		}
		if ev.TraceID == "" {
			t.Fatalf("event[%d] missing trace_id correlation", i)
		}
	}

	logs := readRequestLogs(t, logBuf.String())
	if len(logs) != 2 || logs[0].Level != "ERROR" || logs[1].Level != "ERROR" {
		t.Fatalf("expected 2 ERROR WideEvent logs after panics, got %+v", logs)
	}

	if got := prov.CounterInt64(t, "http.server.panics"); got != 2 {
		t.Fatalf("http.server.panics total = %d, want 2", got)
	}
	assertSpanExceptionStacktrace(t, prov.Spans())
}

func TestRecordErrorTelemetryDeduplicatesAndAttachesOriginStacktrace(t *testing.T) {
	sink := telemetrytest.SetupErrorSink(t)
	prov := telemetrytest.NewProviders(t)

	spanCtx, span := prov.TracerProvider.Tracer("test").Start(t.Context(), "POST /rpc")
	ctx, _ := telemetry.NewWideEvent(spanCtx)

	cause := errors.New("db connection refused")
	appErr := apperr.Wrap(cause, apperr.KindInternal, "iam.store_failed", "store failed")
	env := apperr.Resolve(appErr, "req-1", span.SpanContext().TraceID().String())

	httpkit.RecordErrorTelemetry(ctx, env, appErr)
	httpkit.RecordErrorTelemetry(ctx, env, nil)
	span.End()

	events := sink.Events()
	if len(events) != 1 {
		t.Fatalf("captured events = %d, want 1 (deduplicated)", len(events))
	}
	if events[0].Tags["apperr.code"] != "iam.store_failed" {
		t.Fatalf("unexpected tags: %+v", events[0].Tags)
	}
	assertSpanExceptionStacktrace(t, prov.Spans())
}

func TestRecordErrorTelemetryRecordsSQLStateOnWideEventAndSpan(t *testing.T) {
	prov := telemetrytest.NewProviders(t)

	spanCtx, span := prov.TracerProvider.Tracer("test").Start(t.Context(), "POST /rpc")
	ctx, we := telemetry.NewWideEvent(spanCtx)

	appErr := apperr.Wrap(fakeSQLStateError{code: "55P03"}, apperr.KindDependency, "store.lock_timeout", "busy")
	env := apperr.Resolve(appErr, "req-lock", span.SpanContext().TraceID().String())
	httpkit.RecordErrorTelemetry(ctx, env, appErr)
	span.End()

	attrs, _ := we.Snapshot()
	if attrs["sql_state"] != "55P03" {
		t.Fatalf("WideEvent sql_state = %v, want 55P03 (all=%v)", attrs["sql_state"], attrs)
	}
	spans := prov.Spans()
	if len(spans) == 0 {
		t.Fatal("expected recorded span")
	}
	var sawSQLState bool
	for _, kv := range spans[0].Attributes {
		if kv.Key == "pgx.sql_state" && kv.Value.AsString() == "55P03" {
			sawSQLState = true
		}
	}
	if !sawSQLState {
		t.Fatalf("expected pgx.sql_state=55P03 on root span, got %+v", spans[0].Attributes)
	}
}

func TestWriteConnectErrorAppliesOverrideStatusBeforeTelemetryAndReadsTelemetryRequestID(t *testing.T) {
	sink := telemetrytest.SetupErrorSink(t)
	prov := telemetrytest.NewProviders(t)

	wantReqID := telemetry.NewRequestID().String()
	spanCtx, span := prov.TracerProvider.Tracer("test").Start(telemetry.WithRequestID(t.Context(), wantReqID), "POST /rpc")
	ctx, we := telemetry.NewWideEvent(spanCtx)

	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/memoh.demo.v1.DemoService/Upload", nil)
	req.Header.Set(httpkit.HeaderContentType, httpkit.MediaTypeJSON)
	req.Header.Set(httpkit.HeaderConnectProtocolVersion, "1")
	rec := httptest.NewRecorder()

	httpkit.WriteConnectError(
		ctx,
		rec,
		req,
		apperr.New(apperr.KindResourceExhausted, apperr.CodePayloadTooLarge, "request body exceeds size limit"),
		http.StatusRequestEntityTooLarge,
	)
	span.End()

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("HTTP status = %d, want 413", rec.Code)
	}
	var weBuf bytes.Buffer
	we.Emit(ctx, telemetry.NewLogger(&weBuf, slog.LevelInfo), "http_request", http.StatusOK, time.Millisecond)
	var emitted map[string]any
	if err := json.Unmarshal(weBuf.Bytes(), &emitted); err != nil {
		t.Fatalf("unmarshal WideEvent: %v (%s)", err, weBuf.String())
	}
	if emitted["error_http_status"] != float64(http.StatusRequestEntityTooLarge) {
		t.Fatalf("WideEvent error_http_status = %v, want 413 (log=%s)", emitted["error_http_status"], weBuf.String())
	}

	// ResolveAndRecordError should read telemetry.RequestIDFromContext even when RequestMeta is absent,
	// and forward it to error tracking on 5xx errors.
	internalCtx := telemetry.WithRequestID(t.Context(), wantReqID)
	env := httpkit.ResolveAndRecordError(internalCtx, apperr.New(apperr.KindInternal, apperr.CodeInternalError, "boom"))
	if env.RequestID != wantReqID {
		t.Fatalf("ResolveAndRecordError RequestID = %q, want %q", env.RequestID, wantReqID)
	}
	events := sink.Events()
	if len(events) != 1 || events[0].Tags[telemetry.AttrRequestID] != wantReqID {
		t.Fatalf("expected error tracking capture with %s=%q, got %+v", telemetry.AttrRequestID, wantReqID, events)
	}
}

func assertSpanExceptionStacktrace(t *testing.T, spans tracetest.SpanStubs) {
	t.Helper()
	if len(spans) == 0 {
		t.Fatal("expected recorded spans")
	}
	for _, ev := range spans[0].Events {
		if ev.Name != "exception" {
			continue
		}
		for _, kv := range ev.Attributes {
			if kv.Key == semconv.ExceptionStacktraceKey && kv.Value.AsString() != "" {
				return
			}
		}
	}
	t.Fatalf("expected exception event with %s attribute on span[0]", semconv.ExceptionStacktraceKey)
}
