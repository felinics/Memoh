package httpkit_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"uuid"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type requestLog struct {
	Path           string `json:"path"`
	Route          string `json:"http_route"`
	Level          string `json:"level"`
	Status         int    `json:"http_status"`
	TraceID        string `json:"trace_id"`
	SpanID         string `json:"span_id"`
	Webhook        string `json:"webhook_provider"`
	CredentialKind string `json:"credential_kind"`
	ErrorCode      string `json:"error_code"`
	ErrorKind      string `json:"error_kind"`
}

type stubAuthenticator struct {
	byToken map[string]authctx.AuthContext
}

func (s *stubAuthenticator) Authenticate(r *http.Request) (httpkit.AuthResult, error) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" {
		return httpkit.AuthResult{Context: authctx.AuthContext{Plane: authctx.PlaneAnonymous}}, nil
	}
	ac, ok := s.byToken[tok]
	if !ok {
		return httpkit.AuthResult{}, apperr.New(apperr.KindUnauthenticated, "auth.invalid_token", "invalid token")
	}
	return httpkit.AuthResult{Context: ac}, nil
}

func readRequestLogs(t *testing.T, output string) []requestLog {
	t.Helper()
	dec := jsontext.NewDecoder(strings.NewReader(output))
	var records []requestLog
	for {
		var record requestLog
		if err := json.UnmarshalDecode(dec, &record); errors.Is(err, io.EOF) {
			return records
		} else if err != nil {
			t.Fatalf("decode request log: %v", err)
		}
		records = append(records, record)
	}
}

func hasHeaderToken(header, want string) bool {
	for token := range strings.SplitSeq(header, ",") {
		if strings.EqualFold(strings.TrimSpace(token), want) {
			return true
		}
	}
	return false
}

func TestRegisterRawHTTPMountConnectAndEdgeMiddlewareTelemetry(t *testing.T) {
	t.Parallel()

	const permStream authctx.Permission = "llm:stream"

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	authn := &stubAuthenticator{
		byToken: map[string]authctx.AuthContext{
			"tok_stream": {
				Plane:       authctx.PlaneCustomer,
				ActorID:     actorID,
				TenantID:    tenantID,
				Permissions: []authctx.Permission{permStream},
			},
			"tok_other": {
				Plane:       authctx.PlaneCustomer,
				ActorID:     actorID,
				TenantID:    tenantID,
				Permissions: []authctx.Permission{"other:perm"},
			},
			"tok_staff": {
				Plane:     authctx.PlaneStaff,
				ActorID:   uuid.NewV7(),
				StaffRole: "SUPPORT",
			},
		},
	}

	rt := httpkit.NewRouter()
	rt.MountConnectProcedures("/iam.v1.IAMService/", []string{"/iam.v1.IAMService/Login"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpkit.WriteJSON(w, http.StatusOK, map[string]string{
			"mounted":            r.URL.Path,
			"seen_cookie":        r.Header.Get("Cookie"),
			"seen_authorization": r.Header.Get("Authorization"),
		})
	}))

	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID: "streamCompletions",
			Method:      http.MethodPost,
			Path:        "/v1/chat/completions",
		},
		permStream,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: chunk-1\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Ensure credentials were scrubbed prior to raw handler execution.
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Errorf("raw handler observed unscrubbed credentials")
			}
		},
	)

	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID: "failUnexpected",
			Method:      http.MethodGet,
			Path:        "/v1/internal-fail",
		},
		authctx.Public,
		func(w http.ResponseWriter, r *http.Request) {
			httpkit.WriteError(r.Context(), w, errors.New("pgx: dial tcp 10.24.0.19:5432: connection refused"))
		},
	)

	if gotPrefixes := rt.ConnectPrefixes(); len(gotPrefixes) != 1 || gotPrefixes[0] != "/iam.v1.IAMService/" {
		t.Fatalf("ConnectPrefixes = %v, want [/iam.v1.IAMService/]", gotPrefixes)
	}
	if gotRoutes := rt.Routes(); len(gotRoutes) != 2 {
		t.Fatalf("Routes len = %d, want 2", len(gotRoutes))
	}

	prov := telemetrytest.NewProviders(t)

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	edgeCfg := httpkit.EdgeConfig{TrustedOrigins: []string{"https://console.example.com"}}
	if err := edgeCfg.Validate(); err != nil {
		t.Fatalf("edgeCfg.Validate: %v", err)
	}

	handler := httpkit.EdgeMiddleware(
		rt,
		edgeCfg,
		authn,
		logger,
		otelhttp.WithTracerProvider(prov.TracerProvider),
		otelhttp.WithPropagators(propagation.TraceContext{}),
	)

	for _, tc := range []struct {
		name   string
		token  string
		expect int
	}{
		{name: "anonymous", token: "", expect: http.StatusUnauthorized},
		{name: "missing_perm", token: "tok_other", expect: http.StatusForbidden},
		{name: "wrong_plane", token: "tok_staff", expect: http.StatusForbidden},
		{name: "authorized", token: "tok_stream", expect: http.StatusOK},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		req.Header.Set("Cookie", "__Host-sid=super_secret_cookie")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.expect {
			t.Fatalf("%s status = %d, want %d; body=%s", tc.name, rec.Code, tc.expect, rec.Body.String())
		}
	}

	// External trace context can link to, but cannot name, the server trace.
	const spoofedTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const spoofedSpanID = "00f067aa0ba902b7"
	reqMount := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/iam.v1.IAMService/GetCurrentTenant", strings.NewReader(`{}`))
	reqMount.Header.Set("Traceparent", "00-"+spoofedTraceID+"-"+spoofedSpanID+"-01")
	reqMount.Header.Set("Authorization", "Bearer tok_stream")
	reqMount.Header.Set("Cookie", "__Host-sid=secret_val")

	recMount := httptest.NewRecorder()
	handler.ServeHTTP(recMount, reqMount)
	if recMount.Code != http.StatusOK {
		t.Fatalf("mounted Connect status = %d, want 200", recMount.Code)
	}
	gotTraceHeader := recMount.Header().Get("X-Trace-Id")
	if gotTraceHeader == "" || gotTraceHeader == spoofedTraceID {
		t.Fatalf("X-Trace-Id = %q, want fresh non-spoofed trace ID (!= %s)", gotTraceHeader, spoofedTraceID)
	}
	if strings.Contains(recMount.Body.String(), "secret_val") || strings.Contains(recMount.Body.String(), "tok_stream") {
		t.Fatalf("credentials leaked past EdgeMiddleware: %s", recMount.Body.String())
	}
	if !slices.ContainsFunc(readRequestLogs(t, logBuf.String()), func(record requestLog) bool {
		return record.TraceID == gotTraceHeader && record.SpanID != ""
	}) {
		t.Fatalf("expected trace_id and span_id in WideEvent log, got: %s", logBuf.String())
	}

	var linkedExternalTrace bool
	for _, sp := range prov.Spans() {
		if sp.SpanContext.TraceID().String() == gotTraceHeader {
			for _, lnk := range sp.Links {
				if lnk.SpanContext.TraceID().String() == spoofedTraceID {
					linkedExternalTrace = true
				}
			}
		}
	}
	if !linkedExternalTrace {
		t.Fatal("expected external spoofed traceparent to be recorded as a Span Link on new root span")
	}

	reqFail := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/internal-fail", nil)
	recFail := httptest.NewRecorder()
	handler.ServeHTTP(recFail, reqFail)
	if recFail.Code != http.StatusInternalServerError {
		t.Fatalf("internal-fail status = %d, want 500", recFail.Code)
	}
	if strings.Contains(recFail.Body.String(), "10.24.0.19") {
		t.Fatalf("internal host IP leaked in error response: %s", recFail.Body.String())
	}
	var problem httpkit.ProblemDetail
	if err := json.Unmarshal(recFail.Body.Bytes(), &problem); err != nil {
		t.Fatalf("unmarshal ProblemDetail: %v", err)
	}
	if problem.Code != "internal_error" || problem.TraceID == "" {
		t.Fatalf("unexpected ProblemDetail: %+v", problem)
	}

	preflight := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/iam.v1.IAMService/GetCurrentTenant", nil)
	preflight.Header.Set("Origin", "https://console.example.com")
	preflight.Header.Set("Access-Control-Request-Method", http.MethodPost)
	recPre := httptest.NewRecorder()
	handler.ServeHTTP(recPre, preflight)
	if recPre.Code != http.StatusNoContent {
		t.Fatalf("CORS preflight status = %d, want 204", recPre.Code)
	}
	if !hasHeaderToken(recPre.Header().Get("Access-Control-Allow-Headers"), "Connect-Protocol-Version") {
		t.Fatalf("expected Connect-Protocol-Version in CORS Allow-Headers: %q", recPre.Header().Get("Access-Control-Allow-Headers"))
	}

	csrfReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/internal-fail", nil)
	csrfReq.Header.Set("Origin", "https://evil.example.org")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	recCSRF := httptest.NewRecorder()
	handler.ServeHTTP(recCSRF, csrfReq)
	if recCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF rejection, got %d", recCSRF.Code)
	}
}

func TestEdgeMiddlewareSuppressesProbesAndWebSocketsWhileLoggingFailingReadyz(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(prov.SpanExporter),
		sdktrace.WithSampler(telemetry.NewSuppressionSampler(sdktrace.AlwaysSample())),
	)
	t.Cleanup(func() { _ = tp.Shutdown(context.WithoutCancel(t.Context())) })

	var readyHealthy bool
	readyHealthy = true

	rt := httpkit.NewRouter()
	rt.RegisterProbes(httpkit.ReadinessCheck{
		Name: "postgres",
		Check: func(ctx context.Context) error {
			// Child tracer call simulating otelpgx / redisotel inside /readyz!
			_, childSpan := tp.Tracer("otelpgx").Start(ctx, "db.ping")
			defer childSpan.End()
			if !readyHealthy {
				return errors.New("db unavailable")
			}
			return nil
		},
	})
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID: "customStatus",
			Method:      http.MethodGet,
			Path:        "/v1/status",
		},
		authctx.Public,
		func(w http.ResponseWriter, _ *http.Request) {
			httpkit.WriteJSON(w, http.StatusOK, map[string]string{"ok": "true"})
		},
	)
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID: "tunnelStream",
			Method:      http.MethodGet,
			Path:        "/v1/tunnel/connect",
		},
		authctx.Public,
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusSwitchingProtocols)
		},
	)

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	handler := httpkit.EdgeMiddleware(
		rt,
		httpkit.DefaultEdgeConfig(),
		nil,
		logger,
		otelhttp.WithTracerProvider(tp),
		otelhttp.WithMeterProvider(prov.MeterProvider),
	)

	// Probe suppression includes spans started by downstream dependencies on probe paths only.
	for _, tc := range []struct {
		name     string
		path     string
		wantCode int
	}{
		{name: "healthz", path: "/healthz", wantCode: http.StatusOK},
		{name: "livez", path: "/livez", wantCode: http.StatusOK},
		{name: "readyz_ok", path: "/readyz", wantCode: http.StatusOK},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("%s status = %d, want %d", tc.name, rec.Code, tc.wantCode)
		}
	}

	if gotSpans := len(prov.Spans()); gotSpans != 0 {
		t.Fatalf("expected 0 spans for healthy probes (including child DB tracer in /readyz), got %d", gotSpans)
	}
	if strings.TrimSpace(logBuf.String()) != "" {
		t.Fatalf("expected 0 log lines on passing 200 probes, got: %s", logBuf.String())
	}

	// WebSocket upgrade produces 0 HTTP server spans and 0 HTTP duration metric points.
	wsReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/tunnel/connect", nil)
	wsReq.Header.Set("Connection", "Upgrade")
	wsReq.Header.Set("Upgrade", "websocket")
	wsRec := httptest.NewRecorder()
	handler.ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusSwitchingProtocols {
		t.Fatalf("websocket upgrade status = %d, want 101", wsRec.Code)
	}
	if gotSpans := len(prov.Spans()); gotSpans != 0 {
		t.Fatalf("expected 0 HTTP spans on WebSocket upgrade, got %d", gotSpans)
	}

	if got := prov.HistogramCount(t, "http.server.request.duration"); got != 0 {
		t.Fatalf("expected 0 http.server.request.duration data points for probes/WS, got %d", got)
	}

	// A spoofed kube-probe/ User-Agent on a non-probe API route MUST NOT suppress spans or access logs.
	logBuf.Reset()
	spoofReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/status", nil)
	spoofReq.Header.Set("User-Agent", "kube-probe/1.32")
	spoofRec := httptest.NewRecorder()
	handler.ServeHTTP(spoofRec, spoofReq)
	if spoofRec.Code != http.StatusOK {
		t.Fatalf("spoofed kube-probe API route status = %d, want 200", spoofRec.Code)
	}
	if gotSpans := len(prov.Spans()); gotSpans != 1 {
		t.Fatalf("expected 1 span for non-probe API route with kube-probe UA, got %d", gotSpans)
	}
	spoofLogs := readRequestLogs(t, logBuf.String())
	if len(spoofLogs) != 1 || spoofLogs[0].Route != "/v1/status" || spoofLogs[0].Status != http.StatusOK {
		t.Fatalf("expected WideEvent access log for non-probe API route with kube-probe UA, got %+v (raw: %s)", spoofLogs, logBuf.String())
	}

	// A failing readiness probe stays untraced but remains visible in logs.
	logBuf.Reset()
	readyHealthy = false
	failReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil)
	failRec := httptest.NewRecorder()
	handler.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failing /readyz status = %d, want 503", failRec.Code)
	}
	if gotSpans := len(prov.Spans()); gotSpans != 1 {
		t.Fatalf("expected no additional spans on failing /readyz, got %d total", gotSpans)
	}
	if !slices.ContainsFunc(readRequestLogs(t, logBuf.String()), func(record requestLog) bool {
		return record.Level == slog.LevelError.String() && record.Status == http.StatusServiceUnavailable && record.Route == "/readyz"
	}) {
		t.Fatalf("expected ERROR WideEvent log on 503 /readyz, got: %s", logBuf.String())
	}
}

func TestEdgeMiddlewareRequestMetaAndTenantCORSHeader(t *testing.T) {
	t.Parallel()

	var gotAuthMeta, gotHandlerMeta httpkit.RequestMeta
	var gotLocale string
	var gotLocaleOK bool
	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID: "inspectMeta",
		Method:      http.MethodGet,
		Path:        "/v1/meta",
	}, authctx.Public, func(w http.ResponseWriter, r *http.Request) {
		gotHandlerMeta = httpkit.RequestMetaFromContext(r.Context())
		gotLocale, gotLocaleOK = i18n.LocaleFromContext(r.Context())
		httpkit.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	handler := httpkit.EdgeMiddleware(
		rt,
		httpkit.EdgeConfig{TrustedOrigins: []string{"http://localhost:3000"}},
		httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
			gotAuthMeta = httpkit.RequestMetaFromContext(r.Context())
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		}),
		nil,
	)

	optReq := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/v1/meta", nil)
	optReq.Header.Set("Origin", "http://localhost:3000")
	optReq.Header.Set("Access-Control-Request-Method", "POST")
	optRec := httptest.NewRecorder()
	handler.ServeHTTP(optRec, optReq)
	if optRec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", optRec.Code)
	}
	if !hasHeaderToken(optRec.Header().Get("Access-Control-Allow-Headers"), "X-Memoh-Tenant-ID") {
		t.Fatalf("expected X-Memoh-Tenant-ID in Access-Control-Allow-Headers, got %q", optRec.Header().Get("Access-Control-Allow-Headers"))
	}
	if !hasHeaderToken(optRec.Header().Get("Access-Control-Allow-Headers"), "Accept-Language") {
		t.Fatalf("expected Accept-Language in Access-Control-Allow-Headers, got %q", optRec.Header().Get("Access-Control-Allow-Headers"))
	}
	if !hasHeaderToken(optRec.Header().Get("Access-Control-Allow-Headers"), httpkit.HeaderCaptchaProvider) {
		t.Fatalf("expected %s in Access-Control-Allow-Headers, got %q", httpkit.HeaderCaptchaProvider, optRec.Header().Get("Access-Control-Allow-Headers"))
	}
	if !hasHeaderToken(optRec.Header().Get("Access-Control-Allow-Headers"), httpkit.HeaderCaptchaToken) {
		t.Fatalf("expected %s in Access-Control-Allow-Headers, got %q", httpkit.HeaderCaptchaToken, optRec.Header().Get("Access-Control-Allow-Headers"))
	}
	if hasHeaderToken(optRec.Header().Get("Access-Control-Allow-Headers"), "Idempotency-Key") {
		t.Fatalf("Access-Control-Allow-Headers must not advertise dead Idempotency-Key header, got %q", optRec.Header().Get("Access-Control-Allow-Headers"))
	}
	if hasHeaderToken(optRec.Header().Get("Access-Control-Allow-Headers"), "X-Request-Id") {
		t.Fatalf("Access-Control-Allow-Headers must not advertise client-supplied X-Request-Id header, got %q", optRec.Header().Get("Access-Control-Allow-Headers"))
	}
	if !hasHeaderToken(optRec.Header().Get("Access-Control-Expose-Headers"), "X-Request-Id") ||
		!hasHeaderToken(optRec.Header().Get("Access-Control-Expose-Headers"), "X-Trace-Id") {
		t.Fatalf("Access-Control-Expose-Headers must expose X-Request-Id and X-Trace-Id, got %q", optRec.Header().Get("Access-Control-Expose-Headers"))
	}

	getReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:18080/v1/meta", nil)
	getReq.Host = "localhost:18080"
	getReq.RemoteAddr = "203.0.113.42:54321"
	getReq.Header.Set("User-Agent", strings.Repeat("U", 400))
	getReq.Header.Set("Accept-Language", "zh-TW,zh;q=0.9,en;q=0.8")
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/meta status = %d, want 200", getRec.Code)
	}
	if gotHandlerMeta.ClientIP != "203.0.113.42" || gotHandlerMeta.Host != "localhost" || len(gotHandlerMeta.UserAgent) != 256 || gotHandlerMeta.LocalPlainHTTP {
		t.Fatalf("unexpected non-loopback RequestMeta (spoofed Host: localhost must not enable LocalPlainHTTP): %+v", gotHandlerMeta)
	}
	if _, err := telemetry.ParseRequestID(gotHandlerMeta.RequestID); err != nil {
		t.Fatalf("expected valid req_ RequestMeta.RequestID, got %q: %v", gotHandlerMeta.RequestID, err)
	}
	if gotHandlerMeta.AcceptLanguage != "zh-TW,zh;q=0.9,en;q=0.8" {
		t.Fatalf("AcceptLanguage = %q", gotHandlerMeta.AcceptLanguage)
	}
	if !gotLocaleOK || gotLocale != i18n.LocaleZhHK {
		t.Fatalf("LocaleFromContext = (%q, %v), want (%q, true)", gotLocale, gotLocaleOK, i18n.LocaleZhHK)
	}
	if gotAuthMeta != gotHandlerMeta {
		t.Fatalf("expected Authenticator RequestMeta %+v to match handler %+v", gotAuthMeta, gotHandlerMeta)
	}

	loopbackReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:18080/v1/meta", nil)
	loopbackReq.Host = "localhost:18080"
	loopbackReq.RemoteAddr = "127.0.0.1:54321"
	loopbackRec := httptest.NewRecorder()
	handler.ServeHTTP(loopbackRec, loopbackReq)
	if loopbackRec.Code != http.StatusOK || gotHandlerMeta.LocalPlainHTTP {
		t.Fatalf("expected default EdgeConfig (AllowLocalPlainHTTP=false) to keep LocalPlainHTTP=false on loopback, got %+v", gotHandlerMeta)
	}

	devHandler := httpkit.EdgeMiddleware(
		rt,
		httpkit.EdgeConfig{
			TrustedOrigins:      []string{"http://localhost:3000"},
			AllowLocalPlainHTTP: true,
		},
		nil,
		nil,
	)
	devLoopbackRec := httptest.NewRecorder()
	devHandler.ServeHTTP(devLoopbackRec, loopbackReq)
	if devLoopbackRec.Code != http.StatusOK || !gotHandlerMeta.LocalPlainHTTP {
		t.Fatalf("expected AllowLocalPlainHTTP=true loopback plain HTTP RequestMeta.LocalPlainHTTP=true, got %+v", gotHandlerMeta)
	}
}

func TestEdgeConfigValidateEnvAndRedirectCookieGuard(t *testing.T) {
	t.Parallel()

	devCfg := httpkit.DefaultEdgeConfig()
	devCfg.AllowLocalPlainHTTP = true
	if err := devCfg.ValidateEnv(true); err != nil {
		t.Fatalf("EdgeConfig{AllowLocalPlainHTTP: true}.ValidateEnv(true) failed: %v", err)
	}
	if err := devCfg.ValidateEnv(false); err == nil {
		t.Fatal("expected EdgeConfig{AllowLocalPlainHTTP: true}.ValidateEnv(false) to fail")
	}
	if err := devCfg.ValidateEnvWithTransport(false, true); err != nil {
		t.Fatalf("EdgeConfig{AllowLocalPlainHTTP: true}.ValidateEnvWithTransport(false, true) failed: %v", err)
	}
	if err := httpkit.DefaultEdgeConfig().ValidateEnv(false); err != nil {
		t.Fatalf("DefaultEdgeConfig().ValidateEnv(false) failed: %v", err)
	}

	makeRedirectEdge := func(cfg httpkit.EdgeConfig) http.Handler {
		return makeRedirectCookieTestEdge(cfg, nil)
	}

	// Default (AllowLocalPlainHTTP=false): loopback plain HTTP sidecar proxy NEVER downgrades Secure cookies.
	prodEdge := makeRedirectEdge(httpkit.DefaultEdgeConfig())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:18080/auth/done", nil)
	req.Host = "localhost:18080"
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	prodEdge.ServeHTTP(rec, req)
	for _, ck := range rec.Result().Cookies() {
		if !ck.Secure {
			t.Fatalf("cookie %q downgraded Secure=false with AllowLocalPlainHTTP=false", ck.Name)
		}
	}

	// Explicit AllowLocalPlainHTTP=true: plain cookie may downgrade on direct loopback, but __Host-, __Secure-, SameSite=None stay Secure.
	devEdge := makeRedirectEdge(httpkit.EdgeConfig{AllowLocalPlainHTTP: true})
	devRec := httptest.NewRecorder()
	devEdge.ServeHTTP(devRec, req)
	gotSecure := make(map[string]bool)
	for _, ck := range devRec.Result().Cookies() {
		gotSecure[ck.Name] = ck.Secure
	}
	if gotSecure["sid"] || !gotSecure["__Host-sid"] || !gotSecure["__Secure-sid"] || !gotSecure["cross"] {
		t.Fatalf("unexpected dev loopback cookie Secure flags: %+v", gotSecure)
	}

	// Even with AllowLocalPlainHTTP=true, a trusted loopback proxy forwarding an external client keeps Secure=true.
	proxyDevEdge := makeRedirectEdge(httpkit.EdgeConfig{
		AllowLocalPlainHTTP: true,
		TrustedProxyCIDRs:   []string{"127.0.0.1/32"},
	})
	proxyReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:18080/auth/done", nil)
	proxyReq.Host = "localhost:18080"
	proxyReq.RemoteAddr = "127.0.0.1:54321"
	proxyReq.Header.Set(httpkit.HeaderForwardedFor, "203.0.113.88")
	proxyRec := httptest.NewRecorder()
	proxyDevEdge.ServeHTTP(proxyRec, proxyReq)
	for _, ck := range proxyRec.Result().Cookies() {
		if !ck.Secure {
			t.Fatalf("cookie %q downgraded Secure=false for proxied external client", ck.Name)
		}
	}

	// AllowPrivateNetworkPlainHTTP permits RFC1918/Docker plain HTTP downgrade while preserving HTTPS proxy upgrade
	// and rejecting public internet peers.
	privateEdge := makeRedirectEdge(httpkit.EdgeConfig{
		AllowPrivateNetworkPlainHTTP: true,
		TrustedProxyCIDRs:            []string{"172.18.0.0/16"},
	})
	lanReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://192.168.1.50:18080/auth/done", nil)
	lanReq.Host = "192.168.1.50:18080"
	lanReq.RemoteAddr = "192.168.1.100:54321"
	lanRec := httptest.NewRecorder()
	privateEdge.ServeHTTP(lanRec, lanReq)
	lanSecure := make(map[string]bool)
	for _, ck := range lanRec.Result().Cookies() {
		lanSecure[ck.Name] = ck.Secure
	}
	if lanSecure["sid"] || !lanSecure["__Host-sid"] || !lanSecure["__Secure-sid"] || !lanSecure["cross"] {
		t.Fatalf("unexpected private-network LAN cookie Secure flags: %+v", lanSecure)
	}

	// X-Forwarded-Proto: https upgrades Secure cookies back to true even on private network.
	httpsProxyReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://memoh.lan/auth/done", nil)
	httpsProxyReq.Host = "memoh.lan"
	httpsProxyReq.RemoteAddr = "172.18.0.1:54321"
	httpsProxyReq.Header.Set(httpkit.HeaderForwardedProto, "https")
	httpsProxyRec := httptest.NewRecorder()
	privateEdge.ServeHTTP(httpsProxyRec, httpsProxyReq)
	for _, ck := range httpsProxyRec.Result().Cookies() {
		if !ck.Secure {
			t.Fatalf("cookie %q downgraded Secure=false despite X-Forwarded-Proto: https", ck.Name)
		}
	}

	// Public internet client forwarded via trusted private proxy must keep Secure=true.
	pubClientReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://memoh.example/auth/done", nil)
	pubClientReq.Host = "memoh.example"
	pubClientReq.RemoteAddr = "172.18.0.1:54321"
	pubClientReq.Header.Set(httpkit.HeaderForwardedFor, "203.0.113.42")
	pubClientRec := httptest.NewRecorder()
	privateEdge.ServeHTTP(pubClientRec, pubClientReq)
	for _, ck := range pubClientRec.Result().Cookies() {
		if !ck.Secure {
			t.Fatalf("cookie %q downgraded Secure=false for proxied public internet client", ck.Name)
		}
	}
}

func makeRedirectCookieTestEdge(cfg httpkit.EdgeConfig, onMeta func(httpkit.RequestMeta)) http.Handler {
	rt := httpkit.NewRouter()
	rt.RegisterRedirect(
		httpkit.RedirectSpec{OperationID: "loginDone", Method: http.MethodGet, Path: "/auth/done"},
		authctx.Public,
		func(ctx context.Context, _ *http.Request) (httpkit.RedirectResult, error) {
			if onMeta != nil {
				onMeta(httpkit.RequestMetaFromContext(ctx))
			}
			return httpkit.RedirectResult{
				Location: "/app",
				Cookies: []*http.Cookie{
					{Name: "sid", Value: "plain", Secure: false, HttpOnly: true, SameSite: http.SameSiteLaxMode},        //nolint:gosec // G124: test verifies loopback plain-HTTP downgrade guard.
					{Name: "__Host-sid", Value: "host", Secure: false, HttpOnly: true, SameSite: http.SameSiteLaxMode},  //nolint:gosec // G124: test verifies __Host- prefix forces Secure=true.
					{Name: "__Secure-sid", Value: "sec", Secure: false, HttpOnly: true, SameSite: http.SameSiteLaxMode}, //nolint:gosec // G124: test verifies __Secure- prefix forces Secure=true.
					{Name: "cross", Value: "none", Secure: false, HttpOnly: true, SameSite: http.SameSiteNoneMode},      //nolint:gosec // G124: test verifies SameSite=None forces Secure=true.
				},
			}, nil
		},
	)
	return httpkit.EdgeMiddleware(rt, cfg, nil, nil)
}

func TestPrivateNetworkPlainHTTPRejectsPublicHostFQDNs(t *testing.T) {
	t.Parallel()

	var observedMeta httpkit.RequestMeta
	// Default private_network deployment: TrustedProxyCIDRs empty, reverse proxy sits on Docker bridge 172.18.0.2.
	handler := makeRedirectCookieTestEdge(
		httpkit.EdgeConfig{AllowPrivateNetworkPlainHTTP: true},
		func(meta httpkit.RequestMeta) { observedMeta = meta },
	)

	for _, tc := range []struct {
		name           string
		host           string
		forwardedHost  string
		wantLocalPlain bool
	}{
		{name: "public_fqdn_behind_docker_proxy", host: "memoh.example.com", wantLocalPlain: false},
		{name: "public_fqdn_with_port", host: "memoh.example.com:8080", wantLocalPlain: false},
		{name: "public_fqdn_in_x_forwarded_host", host: "memoh:18080", forwardedHost: "memoh.example.com", wantLocalPlain: false},
		{name: "public_lookalike_local_subdomain", host: "memoh.local.example.com", wantLocalPlain: false},
		{name: "public_ip_literal", host: "203.0.113.10:18080", wantLocalPlain: false},
		{name: "public_ipv6_literal", host: "[2001:db8::1]:18080", wantLocalPlain: false},
		{name: "unspecified_ip", host: "0.0.0.0:18080", wantLocalPlain: false},
		{name: "decimal_ip_obfuscation", host: "134744072", wantLocalPlain: false},
		{name: "hex_ip_obfuscation", host: "0x08080808", wantLocalPlain: false},
		{name: "empty_host", host: "", wantLocalPlain: false},
		{name: "loopback_ipv4", host: "127.0.0.1:18080", wantLocalPlain: true},
		{name: "loopback_ipv6", host: "[::1]:18080", wantLocalPlain: true},
		{name: "rfc1918_192", host: "192.168.1.50:18080", wantLocalPlain: true},
		{name: "rfc1918_10", host: "10.0.0.5:18080", wantLocalPlain: true},
		{name: "ula_ipv6", host: "[fd00::10]:18080", wantLocalPlain: true},
		{name: "link_local_ipv4", host: "169.254.1.10:18080", wantLocalPlain: true},
		{name: "single_label_lan_host", host: "nas:18080", wantLocalPlain: true},
		{name: "localhost_subdomain", host: "app.localhost:18080", wantLocalPlain: true},
		{name: "dot_local", host: "memoh.local:18080", wantLocalPlain: true},
		{name: "dot_lan", host: "memoh.lan", wantLocalPlain: true},
		{name: "dot_home_arpa", host: "memoh.home.arpa", wantLocalPlain: true},
		{name: "dot_internal", host: "memoh.internal", wantLocalPlain: true},
		{name: "private_x_forwarded_host", host: "memoh:18080", forwardedHost: "memoh.lan:8080", wantLocalPlain: true},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://172.18.0.10:18080/auth/done", nil)
		req.Host = tc.host
		req.RemoteAddr = "172.18.0.2:41234"
		if tc.forwardedHost != "" {
			req.Header.Set(httpkit.HeaderForwardedHost, tc.forwardedHost)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("%s: status = %d, want 302", tc.name, rec.Code)
		}
		if observedMeta.LocalPlainHTTP != tc.wantLocalPlain {
			t.Fatalf("%s: LocalPlainHTTP = %v, want %v", tc.name, observedMeta.LocalPlainHTTP, tc.wantLocalPlain)
		}
		for _, ck := range rec.Result().Cookies() {
			wantSecure := !tc.wantLocalPlain || ck.Name != "sid"
			if ck.Secure != wantSecure {
				t.Fatalf("%s: cookie %q Secure = %v, want %v", tc.name, ck.Name, ck.Secure, wantSecure)
			}
		}
	}
}

func TestEdgeMiddlewareStampsSpanCorrelationAndInternalEdgeLogsWideEvent(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	authn := &stubAuthenticator{
		byToken: map[string]authctx.AuthContext{
			"tok_cust": {
				Plane:       authctx.PlaneCustomer,
				ActorID:     actorID,
				TenantID:    tenantID,
				Permissions: []authctx.Permission{"iam:tenant:read"},
			},
		},
	}

	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "ping", Method: http.MethodGet, Path: "/ping"},
		"iam:tenant:read",
		func(w http.ResponseWriter, _ *http.Request) {
			httpkit.WriteJSON(w, http.StatusOK, map[string]string{"ok": "1"})
		},
	)

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	edge := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, logger, otelhttp.WithTracerProvider(prov.TracerProvider))

	// Untrusted direct client X-Request-Id is ignored and replaced by a server-minted req_ TypeID.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:18080/ping", nil)
	req.RemoteAddr = "203.0.113.10:50000"
	req.Header.Set("Authorization", "Bearer tok_cust")
	req.Header.Set(httpkit.HeaderRequestID, "spoofed-client-req-123")
	rec := httptest.NewRecorder()
	edge.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /ping status = %d, want 200", rec.Code)
	}
	gotUntrustedReqID := rec.Header().Get(httpkit.HeaderRequestID)
	if _, err := telemetry.ParseRequestID(gotUntrustedReqID); err != nil || gotUntrustedReqID == "spoofed-client-req-123" {
		t.Fatalf("untrusted X-Request-Id must be replaced with valid req_ TypeID, got %q (err=%v)", gotUntrustedReqID, err)
	}

	spans := prov.Spans()
	if len(spans) != 1 {
		t.Fatalf("expected 1 edge span, got %d", len(spans))
	}
	attrs := make(map[string]string, len(spans[0].Attributes))
	for _, kv := range spans[0].Attributes {
		if kv.Value.Type() == attribute.STRING {
			attrs[string(kv.Key)] = kv.Value.AsString()
		}
	}
	if attrs["request.id"] != gotUntrustedReqID ||
		attrs["upstream.request.id"] != "" ||
		attrs["auth.plane"] != "customer" ||
		attrs["actor.id"] != actorID.String() ||
		attrs["tenant.id"] != tenantID.String() {
		t.Fatalf("unexpected correlation attributes on root span: %+v", attrs)
	}

	// Trusted proxy sending a non-req_ Envoy UUID mints authoritative req_ AND preserves upstream_request_id.
	proxyCfg := httpkit.DefaultEdgeConfig()
	proxyCfg.TrustedProxyCIDRs = []string{"10.0.0.0/8"}
	var proxyLogBuf bytes.Buffer
	proxyLogger := telemetry.NewLogger(&proxyLogBuf, slog.LevelInfo)
	var gotProxyMeta httpkit.RequestMeta
	var gotProxyCtxReqID string
	proxyRT := httpkit.NewRouter()
	proxyRT.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "proxy_ping", Method: http.MethodGet, Path: "/proxy-ping"},
		"iam:tenant:read",
		func(w http.ResponseWriter, r *http.Request) {
			gotProxyMeta = httpkit.RequestMetaFromContext(r.Context())
			gotProxyCtxReqID = telemetry.RequestIDFromContext(r.Context())
			httpkit.WriteJSON(w, http.StatusOK, map[string]string{"ok": "1"})
		},
	)
	proxyEdge := httpkit.EdgeMiddleware(proxyRT, proxyCfg, authn, proxyLogger, otelhttp.WithTracerProvider(prov.TracerProvider))

	const envoyUUID = "550e8400-e29b-41d4-a716-446655440000"
	proxyReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:18080/proxy-ping", nil)
	proxyReq.RemoteAddr = "10.0.0.5:443"
	proxyReq.Header.Set("Authorization", "Bearer tok_cust")
	proxyReq.Header.Set(httpkit.HeaderRequestID, envoyUUID)
	proxyRec := httptest.NewRecorder()
	proxyEdge.ServeHTTP(proxyRec, proxyReq)
	if proxyRec.Code != http.StatusOK {
		t.Fatalf("trusted proxy GET /proxy-ping status = %d, want 200", proxyRec.Code)
	}
	mintedProxyReqID := proxyRec.Header().Get(httpkit.HeaderRequestID)
	if _, err := telemetry.ParseRequestID(mintedProxyReqID); err != nil {
		t.Fatalf("expected valid req_ TypeID on trusted proxy non-req_ input, got %q: %v", mintedProxyReqID, err)
	}
	if gotProxyMeta.RequestID != mintedProxyReqID || gotProxyCtxReqID != mintedProxyReqID || gotProxyMeta.UpstreamRequestID != envoyUUID {
		t.Fatalf("unexpected trusted proxy meta: meta=%+v ctxReqID=%q", gotProxyMeta, gotProxyCtxReqID)
	}
	if !strings.Contains(proxyLogBuf.String(), `"upstream_request_id":"`+envoyUUID+`"`) {
		t.Fatalf("expected upstream_request_id in trusted proxy WideEvent log, got: %s", proxyLogBuf.String())
	}
	spans = prov.Spans()
	if len(spans) != 2 {
		t.Fatalf("expected 2 edge spans, got %d", len(spans))
	}
	proxySpanAttrs := make(map[string]string, len(spans[1].Attributes))
	for _, kv := range spans[1].Attributes {
		if kv.Value.Type() == attribute.STRING {
			proxySpanAttrs[string(kv.Key)] = kv.Value.AsString()
		}
	}
	if proxySpanAttrs[telemetry.AttrRequestID] != mintedProxyReqID || proxySpanAttrs[telemetry.AttrUpstreamRequestID] != envoyUUID {
		t.Fatalf("unexpected trusted proxy span attributes: %+v", proxySpanAttrs)
	}

	// Trusted proxy sending a valid req_ TypeID adopts it verbatim with empty UpstreamRequestID.
	adoptID := telemetry.NewRequestID().String()
	adoptReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:18080/proxy-ping", nil)
	adoptReq.RemoteAddr = "10.0.0.5:443"
	adoptReq.Header.Set("Authorization", "Bearer tok_cust")
	adoptReq.Header.Set(httpkit.HeaderRequestID, adoptID)
	adoptRec := httptest.NewRecorder()
	proxyEdge.ServeHTTP(adoptRec, adoptReq)
	if adoptRec.Header().Get(httpkit.HeaderRequestID) != adoptID || gotProxyMeta.RequestID != adoptID || gotProxyMeta.UpstreamRequestID != "" {
		t.Fatalf("trusted proxy valid req_ must be adopted verbatim: hdr=%q meta=%+v", adoptRec.Header().Get(httpkit.HeaderRequestID), gotProxyMeta)
	}

	// Trusted proxy sending a malformed or all-zero req_ value must mint a fresh req_ and drop it from UpstreamRequestID.
	for _, badReqID := range []string{"req_00000000000000000000000000", "req_invalid", "REQ_bad"} {
		badReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:18080/proxy-ping", nil)
		badReq.RemoteAddr = "10.0.0.5:443"
		badReq.Header.Set("Authorization", "Bearer tok_cust")
		badReq.Header.Set(httpkit.HeaderRequestID, badReqID)
		badRec := httptest.NewRecorder()
		proxyEdge.ServeHTTP(badRec, badReq)
		minted := badRec.Header().Get(httpkit.HeaderRequestID)
		if _, parseErr := telemetry.ParseRequestID(minted); parseErr != nil || minted == badReqID || gotProxyMeta.UpstreamRequestID != "" {
			t.Fatalf("trusted proxy malformed %q must mint fresh req_ with empty UpstreamRequestID: hdr=%q meta=%+v err=%v", badReqID, minted, gotProxyMeta, parseErr)
		}
	}

	// InternalEdgeMiddleware adopts valid req_ TypeID, mints req_ + preserves UpstreamRequestID on non-req_,
	// and emits canonical WideEvent logs without creating extra spans.
	beforeInternalSpans := len(prov.Spans())
	var intBuf bytes.Buffer
	intLogger := telemetry.NewLogger(&intBuf, slog.LevelInfo)
	var gotIntMeta httpkit.RequestMeta
	var gotIntCtxReqID string
	intHandler := httpkit.InternalEdgeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIntMeta = httpkit.RequestMetaFromContext(r.Context())
		gotIntCtxReqID = telemetry.RequestIDFromContext(r.Context())
		httpkit.RecordRoute(r.Context(), r.Method, "/iam.v1.InternalIAMService/ResolveAccess")
		w.WriteHeader(http.StatusOK)
	}), intLogger)

	validIntReqID := telemetry.NewRequestID().String()
	intReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost:19090/iam.v1.InternalIAMService/ResolveAccess", nil)
	intReq.Header.Set(httpkit.HeaderRequestID, validIntReqID)
	intRec := httptest.NewRecorder()
	intHandler.ServeHTTP(intRec, intReq)
	if intRec.Code != http.StatusOK || intRec.Header().Get(httpkit.HeaderRequestID) != validIntReqID || gotIntCtxReqID != validIntReqID || gotIntMeta.UpstreamRequestID != "" {
		t.Fatalf("unexpected internal edge response on valid req_: code=%d hdr=%q ctx=%q meta=%+v", intRec.Code, intRec.Header().Get(httpkit.HeaderRequestID), gotIntCtxReqID, gotIntMeta)
	}

	nonReqInt := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost:19090/iam.v1.InternalIAMService/ResolveAccess", nil)
	nonReqInt.Header.Set(httpkit.HeaderRequestID, "legacy-worker-456")
	nonReqRec := httptest.NewRecorder()
	intHandler.ServeHTTP(nonReqRec, nonReqInt)
	mintedIntID := nonReqRec.Header().Get(httpkit.HeaderRequestID)
	if _, err := telemetry.ParseRequestID(mintedIntID); err != nil || gotIntMeta.UpstreamRequestID != "legacy-worker-456" {
		t.Fatalf("internal edge non-req_ must mint req_ and record upstream: hdr=%q meta=%+v err=%v", mintedIntID, gotIntMeta, err)
	}
	if len(prov.Spans()) != beforeInternalSpans {
		t.Fatalf("InternalEdgeMiddleware must not create extra spans, got %d (before=%d)", len(prov.Spans()), beforeInternalSpans)
	}
	logs := readRequestLogs(t, intBuf.String())
	if len(logs) != 2 || logs[0].Route != "/iam.v1.InternalIAMService/ResolveAccess" || logs[0].Status != http.StatusOK {
		t.Fatalf("unexpected internal edge wide event logs: %+v", logs)
	}
}

func TestEdgeConfigTrustedProxyCIDRsAndClientIP(t *testing.T) {
	t.Parallel()

	validCfg := httpkit.EdgeConfig{
		TrustedProxyCIDRs: []string{"10.0.0.0/8", "172.16.0.0/12", "fd00::/8"},
	}
	if err := validCfg.Validate(); err != nil {
		t.Fatalf("expected valid TrustedProxyCIDRs to pass Validate, got %v", err)
	}

	for _, badCIDRs := range [][]string{
		{""},
		{"   "},
		{"10.0.0.1"},
		{"not-a-cidr"},
		{"10.0.0.0/8", "999.0.0.1/24"},
	} {
		badCfg := httpkit.EdgeConfig{TrustedProxyCIDRs: badCIDRs}
		if err := badCfg.Validate(); err == nil {
			t.Fatalf("expected Validate error for TrustedProxyCIDRs=%v", badCIDRs)
		}
	}

	inspectHandler := func(cidrs []string) (http.Handler, *httpkit.RequestMeta) {
		var captured httpkit.RequestMeta
		rt := httpkit.NewRouter()
		rt.RegisterRawHTTP(httpkit.RawRouteSpec{
			OperationID: "inspectIP",
			Method:      http.MethodGet,
			Path:        "/v1/ip",
		}, authctx.Public, func(w http.ResponseWriter, r *http.Request) {
			captured = httpkit.RequestMetaFromContext(r.Context())
			httpkit.WriteJSON(w, http.StatusOK, map[string]string{"ip": captured.ClientIP})
		})
		h := httpkit.EdgeMiddleware(rt, httpkit.EdgeConfig{TrustedProxyCIDRs: cidrs}, nil, nil)
		return h, &captured
	}

	trustedHandler, gotTrusted := inspectHandler([]string{"10.0.0.0/8", "172.16.0.0/12", "fd00::/8"})
	for _, tc := range []struct {
		name       string
		remoteAddr string
		host       string
		xffHeaders []string
		wantIP     string
		wantLocal  bool
	}{
		{
			name:       "right_to_left_strips_trusted_hops_and_ignores_spoofed_left",
			remoteAddr: "10.0.0.1:443",
			host:       "api.example.com",
			xffHeaders: []string{"198.51.100.1, 203.0.113.5, 172.16.0.10"},
			wantIP:     "203.0.113.5",
		},
		{
			name:       "multiple_xff_headers_parsed_in_order_right_to_left",
			remoteAddr: "10.0.0.1:443",
			host:       "api.example.com",
			xffHeaders: []string{"198.51.100.1", "203.0.113.9, 10.0.0.2"},
			wantIP:     "203.0.113.9",
		},
		{
			name:       "ipv4_mapped_ipv6_peer_matches_ipv4_cidr",
			remoteAddr: "[::ffff:10.0.0.5]:443",
			host:       "api.example.com",
			xffHeaders: []string{"203.0.113.42, 172.16.1.2"},
			wantIP:     "203.0.113.42",
		},
		{
			name:       "ipv6_client_via_trusted_ipv6_proxy",
			remoteAddr: "[fd00::1]:443",
			host:       "api.example.com",
			xffHeaders: []string{"2001:db8::99, fd00::2"},
			wantIP:     "2001:db8::99",
		},
		{
			name:       "malformed_hop_fails_closed_to_peer_ip",
			remoteAddr: "10.0.0.1:443",
			host:       "api.example.com",
			xffHeaders: []string{"203.0.113.5, bogus-hop, 10.0.0.2"},
			wantIP:     "10.0.0.1",
		},
		{
			name:       "all_trusted_hops_fall_back_to_peer_ip",
			remoteAddr: "10.0.0.1:443",
			host:       "api.example.com",
			xffHeaders: []string{"10.0.0.9, 172.16.0.2"},
			wantIP:     "10.0.0.1",
		},
		{
			name:       "untrusted_peer_ignores_spoofed_xff_and_never_fakes_local_plain_http",
			remoteAddr: "198.51.100.77:54321",
			host:       "localhost:18080",
			xffHeaders: []string{"127.0.0.1"},
			wantIP:     "198.51.100.77",
			wantLocal:  false,
		},
		{
			name:       "trusted_non_loopback_proxy_cannot_enable_local_plain_http_via_loopback_xff",
			remoteAddr: "10.0.0.1:443",
			host:       "localhost:18080",
			xffHeaders: []string{"127.0.0.1"},
			wantIP:     "127.0.0.1",
			wantLocal:  false,
		},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+tc.host+"/v1/ip", nil)
		req.Host = tc.host
		req.RemoteAddr = tc.remoteAddr
		for _, h := range tc.xffHeaders {
			req.Header.Add(httpkit.HeaderForwardedFor, h)
		}
		rec := httptest.NewRecorder()
		trustedHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", tc.name, rec.Code)
		}
		if gotTrusted.ClientIP != tc.wantIP || gotTrusted.LocalPlainHTTP != tc.wantLocal {
			t.Fatalf("%s meta = (ClientIP=%q, LocalPlainHTTP=%v), want (%q, %v)",
				tc.name, gotTrusted.ClientIP, gotTrusted.LocalPlainHTTP, tc.wantIP, tc.wantLocal)
		}
	}

	// Empty TrustedProxyCIDRs ignores X-Forwarded-For even for RFC1918 peers.
	noProxyHandler, gotNoProxy := inspectHandler(nil)
	reqNoProxy := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.example.com/v1/ip", nil)
	reqNoProxy.RemoteAddr = "10.0.0.1:54321"
	reqNoProxy.Header.Set(httpkit.HeaderForwardedFor, "203.0.113.55")
	recNoProxy := httptest.NewRecorder()
	noProxyHandler.ServeHTTP(recNoProxy, reqNoProxy)
	if recNoProxy.Code != http.StatusOK || gotNoProxy.ClientIP != "10.0.0.1" {
		t.Fatalf("empty TrustedProxyCIDRs must ignore XFF: code=%d ClientIP=%q", recNoProxy.Code, gotNoProxy.ClientIP)
	}

	// Trusted loopback reverse proxy forwarding an external client must NOT mark LocalPlainHTTP=true.
	loopProxyHandler, gotLoopProxy := inspectHandler([]string{"127.0.0.1/32"})
	reqLoopProxy := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:18080/v1/ip", nil)
	reqLoopProxy.Host = "localhost:18080"
	reqLoopProxy.RemoteAddr = "127.0.0.1:54321"
	reqLoopProxy.Header.Set(httpkit.HeaderForwardedFor, "203.0.113.88")
	recLoopProxy := httptest.NewRecorder()
	loopProxyHandler.ServeHTTP(recLoopProxy, reqLoopProxy)
	if recLoopProxy.Code != http.StatusOK || gotLoopProxy.ClientIP != "203.0.113.88" || gotLoopProxy.LocalPlainHTTP {
		t.Fatalf("loopback trusted proxy forwarding external client: code=%d meta=%+v", recLoopProxy.Code, *gotLoopProxy)
	}
}

func TestEdgeMiddlewareRecordsCredentialKindAndJSONEncodeError(t *testing.T) {
	t.Parallel()

	authn := &stubAuthenticator{
		byToken: map[string]authctx.AuthContext{
			"tok_pat": {
				Plane:          authctx.PlaneCustomer,
				ActorID:        uuid.NewV7(),
				TenantID:       uuid.NewV7(),
				CredentialKind: authctx.CredentialPAT,
				Permissions:    []authctx.Permission{"demo:read"},
			},
		},
	}

	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "okAuth", Method: http.MethodGet, Path: "/v1/ok"},
		"demo:read",
		func(w http.ResponseWriter, _ *http.Request) {
			httpkit.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		},
	)
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "badJSON", Method: http.MethodGet, Path: "/v1/bad-json"},
		authctx.Public,
		func(w http.ResponseWriter, _ *http.Request) {
			httpkit.WriteJSON(w, http.StatusOK, map[string]any{"bad": make(chan int)})
		},
	)

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, logger)

	reqOK := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/ok", nil)
	reqOK.Header.Set("Authorization", "Bearer tok_pat")
	recOK := httptest.NewRecorder()
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("GET /v1/ok status = %d, want 200", recOK.Code)
	}

	reqBad := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/bad-json", nil)
	recBad := httptest.NewRecorder()
	handler.ServeHTTP(recBad, reqBad)

	logs := readRequestLogs(t, logBuf.String())
	if !slices.ContainsFunc(logs, func(r requestLog) bool {
		return r.Route == "/v1/ok" && r.CredentialKind == string(authctx.CredentialPAT)
	}) {
		t.Fatalf("expected credential_kind=pat in WideEvent logs, got %+v (raw: %s)", logs, logBuf.String())
	}
	if !slices.ContainsFunc(logs, func(r requestLog) bool {
		return r.Route == "/v1/bad-json" && r.Level == slog.LevelError.String() &&
			r.ErrorCode == apperr.CodeInternalError && r.ErrorKind == "internal"
	}) || !strings.Contains(logBuf.String(), "chan int") || !strings.Contains(logBuf.String(), "marshal") {
		t.Fatalf("expected ERROR WideEvent with %s on WriteJSON error, got %+v (raw: %s)", apperr.CodeInternalError, logs, logBuf.String())
	}
}

func TestParseActOnBehalfOfHeaderAndStaffWideEventStamping(t *testing.T) {
	t.Parallel()

	reqEmpty := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/staff", nil)
	val, err := httpkit.ParseActOnBehalfOfHeader(reqEmpty)
	if err != nil || val != "" {
		t.Fatalf("empty header = (%q, %v), want (\"\", nil)", val, err)
	}

	reqDup := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/staff", nil)
	reqDup.Header.Add(httpkit.HeaderActOnBehalfOf, "lark:ou_1")
	reqDup.Header.Add(httpkit.HeaderActOnBehalfOf, "lark:ou_2")
	if _, dupErr := httpkit.ParseActOnBehalfOfHeader(reqDup); dupErr == nil {
		t.Fatalf("expected duplicate header rejection")
	}

	reqLong := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/staff", nil)
	reqLong.Header.Set(httpkit.HeaderActOnBehalfOf, strings.Repeat("a", 129))
	if _, longErr := httpkit.ParseActOnBehalfOfHeader(reqLong); longErr == nil {
		t.Fatalf("expected >128 byte header rejection")
	}

	reqCtrl := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/staff", nil)
	reqCtrl.Header.Set(httpkit.HeaderActOnBehalfOf, "lark:ou_1\x00bad")
	if _, ctrlErr := httpkit.ParseActOnBehalfOfHeader(reqCtrl); ctrlErr == nil {
		t.Fatalf("expected control-character header rejection")
	}

	staffID := uuid.NewV7()
	authn := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		obo, parseErr := httpkit.ParseActOnBehalfOfHeader(r)
		if parseErr != nil {
			return authctx.AuthContext{}, parseErr
		}
		return authctx.AuthContext{
			Plane:          authctx.PlaneStaff,
			CredentialKind: authctx.CredentialStaffServiceKey,
			CredentialID:   staffID.String(),
			ActorID:        staffID,
			StaffRole:      "SERVICE_KEY",
			ActOnBehalfOf:  obo,
			Permissions:    []authctx.Permission{authctx.StaffReadOnly},
		}, nil
	})
	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "staffProbe", Method: http.MethodGet, Path: "/v1/staff"},
		authctx.StaffReadOnly,
		func(w http.ResponseWriter, _ *http.Request) {
			httpkit.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		},
	)
	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, logger)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/staff", nil)
	req.Header.Set("Authorization", "Bearer tok_sk")
	req.Header.Set(httpkit.HeaderActOnBehalfOf, "  lark:ou_triage_1  ")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/staff status = %d, want 200", rec.Code)
	}
	if !strings.Contains(logBuf.String(), `"act_on_behalf_of":"lark:ou_triage_1"`) ||
		!strings.Contains(logBuf.String(), `"credential_kind":"staff_service_key"`) {
		t.Fatalf("expected act_on_behalf_of and credential_kind in WideEvent log, got: %s", logBuf.String())
	}
}

func TestEdgeMiddlewareRequestMetaHostResolution(t *testing.T) {
	t.Parallel()

	var gotMeta httpkit.RequestMeta
	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "hostProbe", Method: http.MethodGet, Path: "/v1/host"},
		authctx.Public,
		func(w http.ResponseWriter, r *http.Request) {
			gotMeta = httpkit.RequestMetaFromContext(r.Context())
			httpkit.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		},
	)

	cfg := httpkit.DefaultEdgeConfig()
	cfg.TrustedProxyCIDRs = []string{"10.0.0.0/8"}
	handler := httpkit.EdgeMiddleware(rt, cfg, nil, nil)

	// Untrusted peer cannot spoof X-Forwarded-Host; r.Host port is stripped and lowercased.
	untrustedReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://APP.Example.COM:443/v1/host", nil)
	untrustedReq.Host = "APP.Example.COM:443"
	untrustedReq.RemoteAddr = "198.51.100.10:50000"
	untrustedReq.Header.Set(httpkit.HeaderForwardedHost, "spoofed.evil.test")
	untrustedRec := httptest.NewRecorder()
	handler.ServeHTTP(untrustedRec, untrustedReq)
	if untrustedRec.Code != http.StatusOK || gotMeta.Host != "app.example.com" {
		t.Fatalf("untrusted host resolution: status=%d host=%q, want 200 app.example.com", untrustedRec.Code, gotMeta.Host)
	}

	// Trusted proxy X-Forwarded-Host selects rightmost valid forwarded host without port.
	proxyReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://internal-svc:18080/v1/host", nil)
	proxyReq.Host = "internal-svc:18080"
	proxyReq.RemoteAddr = "10.1.2.3:50000"
	proxyReq.Header.Set(httpkit.HeaderForwardedHost, "attacker.invalid, Cloud.Example.ORG:443")
	proxyRec := httptest.NewRecorder()
	handler.ServeHTTP(proxyRec, proxyReq)
	if proxyRec.Code != http.StatusOK || gotMeta.Host != "cloud.example.org" {
		t.Fatalf("trusted proxy host resolution: status=%d host=%q, want 200 cloud.example.org", proxyRec.Code, gotMeta.Host)
	}

	// Malformed rightmost X-Forwarded-Host hop MUST fail closed to r.Host rather than trusting client-supplied prefix entries.
	for _, tc := range []struct {
		name    string
		headers []string
	}{
		{name: "malformed trailing hop in single header", headers: []string{"spoofed.evil.test, bad/host"}},
		{name: "malformed second header", headers: []string{"spoofed.evil.test", "bad/host"}},
		{name: "malformed trailing port", headers: []string{"spoofed.evil.test, cloud.example.org:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			badReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://app.memoh.ai:18080/v1/host", nil)
			badReq.Host = "app.memoh.ai:18080"
			badReq.RemoteAddr = "10.1.2.3:50000"
			for _, h := range tc.headers {
				badReq.Header.Add(httpkit.HeaderForwardedHost, h)
			}
			badRec := httptest.NewRecorder()
			handler.ServeHTTP(badRec, badReq)
			if badRec.Code != http.StatusOK || gotMeta.Host != "app.memoh.ai" {
				t.Fatalf("%s: status=%d host=%q, want 200 app.memoh.ai", tc.name, badRec.Code, gotMeta.Host)
			}
		})
	}
}

func TestEdgeMiddlewareSkipCookieAuth(t *testing.T) {
	t.Parallel()

	var authCalls int
	var seenCookie, seenAuth string
	authn := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		authCalls++
		if r.Header.Get("Authorization") == "Bearer valid-tok" {
			return authctx.AuthContext{Plane: authctx.PlaneCustomer, ActorID: uuid.NewV7()}, nil
		}
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, "auth.invalid_token", "invalid token")
	})

	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID:    "publicAsset",
			Method:         http.MethodGet,
			Path:           "/public/asset/{id}",
			SkipCookieAuth: true,
		},
		authctx.Public,
		func(w http.ResponseWriter, r *http.Request) {
			seenCookie = r.Header.Get("Cookie")
			seenAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		},
	)
	handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, nil)

	// Cookie-only request bypasses Authenticator completely and still scrubs Cookie header.
	cookieReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/public/asset/123", nil)
	cookieReq.Header.Set("Cookie", "__Host-memoh_sid=session-token")
	cookieRec := httptest.NewRecorder()
	handler.ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusOK || authCalls != 0 {
		t.Fatalf("SkipCookieAuth cookie request: status=%d authCalls=%d, want 200 and 0", cookieRec.Code, authCalls)
	}
	if seenCookie != "" || seenAuth != "" {
		t.Fatalf("SkipCookieAuth must still scrub credential headers, saw cookie=%q auth=%q", seenCookie, seenAuth)
	}

	// Explicit invalid Authorization header MUST still invoke Authenticator and reject with 401.
	badBearerReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/public/asset/123", nil)
	badBearerReq.Header.Set("Authorization", "Bearer bad-tok")
	badBearerRec := httptest.NewRecorder()
	handler.ServeHTTP(badBearerRec, badBearerReq)
	if badBearerRec.Code != http.StatusUnauthorized || authCalls != 1 {
		t.Fatalf("SkipCookieAuth invalid bearer: status=%d authCalls=%d, want 401 and 1", badBearerRec.Code, authCalls)
	}

	// Explicit valid Authorization header passes and scrubs headers.
	goodBearerReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/public/asset/123", nil)
	goodBearerReq.Header.Set("Authorization", "Bearer valid-tok")
	goodBearerRec := httptest.NewRecorder()
	handler.ServeHTTP(goodBearerRec, goodBearerReq)
	if goodBearerRec.Code != http.StatusOK || authCalls != 2 || seenAuth != "" {
		t.Fatalf("SkipCookieAuth valid bearer: status=%d authCalls=%d seenAuth=%q, want 200, 2, empty", goodBearerRec.Code, authCalls, seenAuth)
	}

	// Registering SkipCookieAuth on a non-public route panics at startup.
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic when registering SkipCookieAuth on non-public route")
		}
	}()
	badRouter := httpkit.NewRouter()
	badRouter.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID:    "privateAsset",
			Method:         http.MethodGet,
			Path:           "/private/asset",
			SkipCookieAuth: true,
		},
		authctx.SelfRead,
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
	)
}

func TestEdgeMiddlewarePublicCacheable(t *testing.T) {
	t.Parallel()

	var authCalls int
	authn := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		authCalls++
		if r.Header.Get("Authorization") == "Bearer valid-tok" {
			return authctx.AuthContext{Plane: authctx.PlaneCustomer, ActorID: uuid.NewV7()}, nil
		}
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, "auth.invalid_token", "invalid token")
	})

	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID:     "publicCacheableAsset",
			Method:          http.MethodGet,
			Path:            "/cdn/asset/{id}",
			SkipCookieAuth:  true,
			PublicCacheable: true,
		},
		authctx.Public,
		func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Errorf("expected credential headers scrubbed on PublicCacheable route")
			}
			w.Header().Set(httpkit.HeaderCacheControl, "public, max-age=31536000, immutable")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte("png-bytes"))
			}
		},
	)
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID:     "publicCacheablePanic",
			Method:          http.MethodGet,
			Path:            "/cdn/panic",
			SkipCookieAuth:  true,
			PublicCacheable: true,
		},
		authctx.Public,
		func(_ http.ResponseWriter, _ *http.Request) {
			panic("simulated avatar handler panic")
		},
	)
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID: "regularPublicRoute",
			Method:      http.MethodGet,
			Path:        "/api/public",
		},
		authctx.Public,
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		},
	)

	cfg := httpkit.DefaultEdgeConfig()
	cfg.TrustedOrigins = []string{"https://app.memoh.example"}
	handler := httpkit.EdgeMiddleware(rt, cfg, authn, nil)

	// GET and HEAD on PublicCacheable emit zero Vary: Origin, zero ACAO, zero ACAC, zero Set-Cookie,
	// even when TrustedOrigins is configured and Origin + Cookie headers are sent.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, origin := range []string{"https://app.memoh.example", "https://untrusted.example", ""} {
			req := httptest.NewRequestWithContext(t.Context(), method, "/cdn/asset/42", nil)
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			req.Header.Set("Cookie", "__Host-memoh_sid=session-token")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("%s origin=%q status = %d, want 200", method, origin, rec.Code)
			}
			for _, forbidden := range []string{
				"Vary",
				"Access-Control-Allow-Origin",
				"Access-Control-Allow-Credentials",
				"Access-Control-Expose-Headers",
				"Set-Cookie",
			} {
				if vals := rec.Header().Values(forbidden); len(vals) > 0 {
					t.Errorf("%s origin=%q emitted forbidden CDN header %s=%v", method, origin, forbidden, vals)
				}
			}
		}
	}
	if authCalls != 0 {
		t.Fatalf("expected PublicCacheable cookie-only GET/HEAD to skip Authenticator, got %d calls", authCalls)
	}

	// Non-PublicCacheable routes on the same router retain normal credentialed CORS and Vary: Origin.
	regularReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/public", nil)
	regularReq.Header.Set("Origin", "https://app.memoh.example")
	regularRec := httptest.NewRecorder()
	handler.ServeHTTP(regularRec, regularReq)
	if regularRec.Code != http.StatusOK {
		t.Fatalf("regular route status = %d, want 200", regularRec.Code)
	}
	if got := regularRec.Header().Get("Vary"); got != "Origin" {
		t.Fatalf("regular route Vary = %q, want Origin", got)
	}
	if got := regularRec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.memoh.example" {
		t.Fatalf("regular route ACAO = %q, want https://app.memoh.example", got)
	}
	if got := regularRec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("regular route ACAC = %q, want true", got)
	}

	// Explicit invalid Bearer header on PublicCacheable route still rejects with 401 and Cache-Control: no-store,
	// including when Connect-Protocol-Version: 1 forces WriteConnectError framing.
	for _, connectHeader := range []string{"", "1"} {
		badBearerReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/cdn/asset/42", nil)
		badBearerReq.Header.Set("Origin", "https://app.memoh.example")
		badBearerReq.Header.Set("Authorization", "Bearer bad-tok")
		if connectHeader != "" {
			badBearerReq.Header.Set(httpkit.HeaderConnectProtocolVersion, connectHeader)
		}
		badBearerRec := httptest.NewRecorder()
		handler.ServeHTTP(badBearerRec, badBearerReq)
		if badBearerRec.Code != http.StatusUnauthorized {
			t.Fatalf("invalid bearer (connect=%q) status = %d, want 401", connectHeader, badBearerRec.Code)
		}
		if got := badBearerRec.Header().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
			t.Fatalf("401 (connect=%q) Cache-Control = %q, want %q", connectHeader, got, httpkit.CacheControlNoStore)
		}
	}

	// Unmatched 404 routes also emit Cache-Control: no-store to guard against CDN negative caching,
	// even when Connect-Protocol-Version: 1 is present.
	for _, connectHeader := range []string{"", "1"} {
		missReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/cdn/does-not-exist", nil)
		if connectHeader != "" {
			missReq.Header.Set(httpkit.HeaderConnectProtocolVersion, connectHeader)
		}
		missRec := httptest.NewRecorder()
		handler.ServeHTTP(missRec, missReq)
		if missRec.Code != http.StatusNotFound {
			t.Fatalf("unmatched route (connect=%q) status = %d, want 404", connectHeader, missRec.Code)
		}
		if got := missRec.Header().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
			t.Fatalf("404 (connect=%q) Cache-Control = %q, want %q", connectHeader, got, httpkit.CacheControlNoStore)
		}
	}

	// Recovered panics emit Cache-Control: no-store for both Problem JSON and Connect error framing.
	for _, connectHeader := range []string{"", "1"} {
		panicReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/cdn/panic", nil)
		if connectHeader != "" {
			panicReq.Header.Set(httpkit.HeaderConnectProtocolVersion, connectHeader)
		}
		panicRec := httptest.NewRecorder()
		handler.ServeHTTP(panicRec, panicReq)
		if panicRec.Code != http.StatusInternalServerError {
			t.Fatalf("recovered panic (connect=%q) status = %d, want 500", connectHeader, panicRec.Code)
		}
		if got := panicRec.Header().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
			t.Fatalf("500 (connect=%q) Cache-Control = %q, want %q", connectHeader, got, httpkit.CacheControlNoStore)
		}
	}

	// Invalid PublicCacheable registrations must panic fast at startup.
	panicCases := []struct {
		name string
		spec httpkit.RawRouteSpec
		perm authctx.Permission
	}{
		{
			name: "missing_skip_cookie_auth",
			spec: httpkit.RawRouteSpec{Method: http.MethodGet, Path: "/bad/1", PublicCacheable: true},
			perm: authctx.Public,
		},
		{
			name: "non_public_permission",
			spec: httpkit.RawRouteSpec{Method: http.MethodGet, Path: "/bad/2", SkipCookieAuth: true, PublicCacheable: true},
			perm: authctx.SelfRead,
		},
		{
			name: "post_method",
			spec: httpkit.RawRouteSpec{Method: http.MethodPost, Path: "/bad/3", SkipCookieAuth: true, PublicCacheable: true},
			perm: authctx.Public,
		},
		{
			name: "head_only_method",
			spec: httpkit.RawRouteSpec{Method: http.MethodHead, Path: "/bad/4", SkipCookieAuth: true, PublicCacheable: true},
			perm: authctx.Public,
		},
	}
	for _, tc := range panicCases {
		t.Run("panic_"+tc.name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for invalid PublicCacheable spec %s", tc.name)
				}
			}()
			r := httpkit.NewRouter()
			r.RegisterRawHTTP(tc.spec, tc.perm, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
		})
	}
}
