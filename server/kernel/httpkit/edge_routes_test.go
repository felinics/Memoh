package httpkit_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestLowCardinalityRouteNamingLabelerAndQueryScrubbing(t *testing.T) {
	t.Parallel()

	secret := []byte("whsec_low_card")
	rt := httpkit.NewRouter()
	rt.RegisterWebhook(
		httpkit.WebhookSpec{
			OperationID: "handleGithubWebhook",
			Provider:    "github",
			Path:        "/webhooks/v1/github",
		},
		hmacVerifier{secret: secret},
		func(context.Context, http.Header, []byte) error { return nil },
	)
	rt.MountConnectProcedures(
		"/iam.v1.IAMService/",
		[]string{"/iam.v1.IAMService/GetCurrentTenant"},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/iam.v1.IAMService/GetCurrentTenant" {
				http.NotFound(w, r)
				return
			}
			httpkit.WriteJSON(w, http.StatusOK, map[string]string{"ok": "true"})
		}),
	)

	prov := telemetrytest.NewProviders(t)

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	handler := httpkit.EdgeMiddleware(
		rt,
		httpkit.DefaultEdgeConfig(),
		nil,
		logger,
		otelhttp.WithTracerProvider(prov.TracerProvider),
		otelhttp.WithMeterProvider(prov.MeterProvider),
	)

	req404Get := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/wp-admin/random-12345?secret_token=query_leak_1", nil)
	rec404Get := httptest.NewRecorder()
	handler.ServeHTTP(rec404Get, req404Get)
	if rec404Get.Code != http.StatusNotFound {
		t.Fatalf("scanner GET status = %d, want 404", rec404Get.Code)
	}

	req404Connect := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/iam.v1.IAMService/FuzzUnknownMethod999?api_key=query_leak_2", strings.NewReader(`{}`))
	rec404Connect := httptest.NewRecorder()
	handler.ServeHTTP(rec404Connect, req404Connect)
	if rec404Connect.Code != http.StatusNotFound {
		t.Fatalf("scanner Connect POST status = %d, want 404", rec404Connect.Code)
	}

	body := []byte(`{"event":"push"}`)
	reqWebhook := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/v1/github?token=query_leak_3", bytes.NewReader(body))
	reqWebhook.Header.Set("X-Webhook-Signature", signBody(secret, body))
	recWebhook := httptest.NewRecorder()
	handler.ServeHTTP(recWebhook, reqWebhook)
	if recWebhook.Code != http.StatusOK {
		t.Fatalf("webhook status = %d, want 200", recWebhook.Code)
	}

	reqRPC := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/iam.v1.IAMService/GetCurrentTenant?code=query_leak_4", strings.NewReader(`{}`))
	recRPC := httptest.NewRecorder()
	handler.ServeHTTP(recRPC, reqRPC)
	if recRPC.Code != http.StatusOK {
		t.Fatalf("RPC status = %d, want 200", recRPC.Code)
	}

	// Verify query string secrets NEVER appear in WideEvent logs.
	logs := logBuf.String()
	for _, secretQuery := range []string{"query_leak_1", "query_leak_2", "query_leak_3", "query_leak_4"} {
		if strings.Contains(logs, secretQuery) {
			t.Fatalf("raw query string %q leaked into WideEvent logs: %s", secretQuery, logs)
		}
	}
	records := readRequestLogs(t, logs)
	for _, route := range []string{"/webhooks/v1/github", "/iam.v1.IAMService/GetCurrentTenant"} {
		if !slices.ContainsFunc(records, func(record requestLog) bool { return record.Route == route }) {
			t.Fatalf("expected http_route %s on matched WideEvents, got: %s", route, logs)
		}
	}

	spans := prov.Spans()
	if len(spans) != 4 {
		t.Fatalf("exported spans = %d, want 4", len(spans))
	}

	spanRouteByName := make(map[string]string, len(spans))
	for _, sp := range spans {
		var routeVal string
		for _, kv := range sp.Attributes {
			if string(kv.Key) == "http.route" {
				routeVal = kv.Value.AsString()
			}
		}
		spanRouteByName[sp.Name] = routeVal
	}

	if route, ok := spanRouteByName["HTTP GET"]; !ok || route != "" {
		t.Fatalf("expected unmatched GET 404 span 'HTTP GET' with empty http.route, got spans=%v", spanRouteByName)
	}
	if route, ok := spanRouteByName["HTTP POST"]; !ok || route != "" {
		t.Fatalf("expected unmatched Connect 404 span 'HTTP POST' with empty http.route, got spans=%v", spanRouteByName)
	}
	if spanRouteByName["POST /webhooks/v1/github"] != "/webhooks/v1/github" {
		t.Fatalf("expected matched webhook span 'POST /webhooks/v1/github' with http.route, got %v", spanRouteByName)
	}
	if spanRouteByName["POST /iam.v1.IAMService/GetCurrentTenant"] != "/iam.v1.IAMService/GetCurrentTenant" {
		t.Fatalf("expected matched Connect span 'POST /iam.v1.IAMService/GetCurrentTenant' with http.route, got %v", spanRouteByName)
	}

	// Verify http.server.request.duration metric attributes carry http.route ONLY for matched routes, never scanner paths.
	var metricRoutes []string
	if m, ok := prov.FindMetric(t, "http.server.request.duration"); ok {
		if hist, ok := m.Data.(metricdata.Histogram[float64]); ok {
			for _, dp := range hist.DataPoints {
				if val, exists := dp.Attributes.Value(attribute.Key("http.route")); exists {
					metricRoutes = append(metricRoutes, val.AsString())
				}
			}
		}
	}
	slices.Sort(metricRoutes)
	wantRoutes := []string{"/iam.v1.IAMService/GetCurrentTenant", "/webhooks/v1/github"}
	if !slices.Equal(metricRoutes, wantRoutes) {
		t.Fatalf("http.server.request.duration http.route values = %v, want %v", metricRoutes, wantRoutes)
	}
}

func TestRegisterProbesSuppressesTracingAndWebhookMasksParameterizedPath(t *testing.T) {
	t.Parallel()

	var probeChecksSuppressed []bool
	rt := httpkit.NewRouter()
	rt.RegisterProbes(httpkit.ReadinessCheck{
		Name: "db",
		Check: func(ctx context.Context) error {
			probeChecksSuppressed = append(probeChecksSuppressed, telemetry.IsTracingSuppressed(ctx))
			return nil
		},
	})

	secret := []byte("whsec_param_mask")
	rt.RegisterWebhook(
		httpkit.WebhookSpec{
			OperationID: "handleTelegramWebhook",
			Provider:    "telegram",
			Path:        "/webhooks/support/telegram/{route_key}",
		},
		hmacVerifier{secret: secret},
		func(context.Context, http.Header, []byte) error { return nil },
	)

	// Standalone probe server without EdgeMiddleware must still suppress tracing on /readyz.
	for _, probePath := range []string{httpkit.HealthzPath, httpkit.LivezPath, httpkit.ReadyzPath} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, probePath, nil)
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("probe %s status = %d, want 200", probePath, rec.Code)
		}
	}
	if len(probeChecksSuppressed) != 1 || !probeChecksSuppressed[0] {
		t.Fatalf("expected /readyz readiness check to receive SuppressTracing context, got %v", probeChecksSuppressed)
	}

	// Parameterized webhook path must mask raw secret param in WideEvent "path" logs.
	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	edge := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), nil, logger)

	body := []byte(`{"update_id":1}`)
	reqWebhook := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/support/telegram/rk_secret_123", bytes.NewReader(body))
	reqWebhook.Header.Set("X-Webhook-Signature", signBody(secret, body))
	recWebhook := httptest.NewRecorder()
	edge.ServeHTTP(recWebhook, reqWebhook)
	if recWebhook.Code != http.StatusOK {
		t.Fatalf("webhook status = %d, want 200", recWebhook.Code)
	}

	logs := logBuf.String()
	if strings.Contains(logs, "rk_secret_123") {
		t.Fatalf("secret route_key leaked into WideEvent logs: %s", logs)
	}
	if !strings.Contains(logs, "/webhooks/support/telegram/{route_key}") {
		t.Fatalf("expected masked route pattern in WideEvent logs, got: %s", logs)
	}
}
