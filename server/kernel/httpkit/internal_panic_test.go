package httpkit_test

import (
	"bytes"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestInternalEdgeMiddleware_PanicTelemetryReportsInternalPlane(t *testing.T) {
	sink := telemetrytest.SetupErrorSink(t)
	reader := sdkmetric.NewManualReader()
	prevMP := otel.GetMeterProvider()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(mp)
	defer func() {
		otel.SetMeterProvider(prevMP)
		_ = mp.Shutdown(t.Context())
	}()

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	h := httpkit.InternalEdgeMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		httpkit.RecordRoute(r.Context(), r.Method, "/memoh.internal.v1.Test/Boom")
		panic("boom-internal")
	}), logger)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:19090/memoh.internal.v1.Test/Boom", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	// 1. WideEvent JSON log includes plane="internal".
	var logLine map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(logBuf.String())), &logLine); err != nil {
		t.Fatalf("unmarshal WideEvent log: %v (%s)", err, logBuf.String())
	}
	if logLine["plane"] != "internal" {
		t.Fatalf("WideEvent plane = %v, want \"internal\" (log=%s)", logLine["plane"], logBuf.String())
	}

	// 2. Error tracking (Sentry sink) receives auth.plane="internal" even on pre-auth panics.
	captured := sink.Events()
	if len(captured) != 1 {
		t.Fatalf("captured error events = %d, want 1", len(captured))
	}
	if captured[0].Tags["auth.plane"] != "internal" {
		t.Fatalf("captured panic tags = %+v, want auth.plane=internal", captured[0].Tags)
	}

	// 3. http.server.panics OTel counter carries plane="internal".
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	foundInternal := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "http.server.panics" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				if v, exists := dp.Attributes.Value(attribute.Key("plane")); exists && v.AsString() == "internal" && dp.Value >= 1 {
					foundInternal = true
				}
			}
		}
	}
	if !foundInternal {
		t.Fatal("expected http.server.panics datapoint with plane=internal")
	}
}
