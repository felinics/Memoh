package telemetry_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/getsentry/sentry-go"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type memorySentryTransport struct {
	mu      sync.Mutex
	events  []*sentry.Event
	flushed bool
	flushCh chan struct{}
}

type stubErrorReporter struct {
	mu       sync.Mutex
	requests []telemetry.RequestErrorReport
	panics   []telemetry.PanicReport
	jobErrs  []telemetry.JobErrorReport
	jobPanic []telemetry.JobPanicReport
	fatals   []error
	flushed  bool
	closed   bool
}

func (m *memorySentryTransport) Configure(sentry.ClientOptions) {}

func (m *memorySentryTransport) SendEvent(ev *sentry.Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev)
}

func (m *memorySentryTransport) Flush(timeout time.Duration) bool {
	m.mu.Lock()
	m.flushed = true
	m.mu.Unlock()
	if m.flushCh != nil {
		select {
		case <-m.flushCh:
			return true
		case <-time.After(timeout):
			return false
		}
	}
	return true
}

func (m *memorySentryTransport) FlushWithContext(ctx context.Context) bool {
	if deadline, ok := ctx.Deadline(); ok {
		return m.Flush(time.Until(deadline))
	}
	return m.Flush(time.Second)
}

func (m *memorySentryTransport) Close() {}

func (m *memorySentryTransport) snapshot() []*sentry.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*sentry.Event, len(m.events))
	copy(out, m.events)
	return out
}

func TestSentryConfigEnvValidationAndNoOTLPSetup(t *testing.T) {
	t.Setenv("SENTRY_DSN", "https://publickey@sentry.example.com/42")
	t.Setenv("SENTRY_CLIENT_DSN", "https://clientkey@sentry.example.com/43")
	t.Setenv("SENTRY_CLIENT_TUNNEL", "/_/t")
	t.Setenv("SENTRY_ENVIRONMENT", "staging")
	t.Setenv("SENTRY_RELEASE", "v2.0.1-test")
	t.Setenv("SENTRY_CLIENT_REPLAY_SESSION_SAMPLE_RATE", "0.15")
	t.Setenv("SENTRY_CLIENT_REPLAY_ON_ERROR_SAMPLE_RATE", "0.85")

	cfg := telemetry.DefaultConfig("api")
	if cfg.SentrySampleRate != 1.0 {
		t.Fatalf("DefaultConfig SentrySampleRate = %v, want 1.0", cfg.SentrySampleRate)
	}
	if cfg.ClientReplaySessionSampleRate != 0 || cfg.ClientReplayOnErrorSampleRate != 0 {
		t.Fatalf("DefaultConfig replay rates = (%v, %v), want (0, 0)", cfg.ClientReplaySessionSampleRate, cfg.ClientReplayOnErrorSampleRate)
	}
	eff, _ := telemetry.ApplyStandardOTelEnv(cfg)
	if eff.SentryDSN.ExposeSecret() != "https://publickey@sentry.example.com/42" {
		t.Fatalf("SentryDSN = %q", eff.SentryDSN.ExposeSecret())
	}
	if eff.ClientSentryDSN != "https://clientkey@sentry.example.com/43" {
		t.Fatalf("ClientSentryDSN = %q", eff.ClientSentryDSN)
	}
	if eff.ClientSentryTunnel != "/_/t" {
		t.Fatalf("ClientSentryTunnel = %q, want /_/t", eff.ClientSentryTunnel)
	}
	if eff.SentryEnvironment != "staging" || eff.SentryRelease != "v2.0.1-test" {
		t.Fatalf("unexpected sentry env/release: env=%q rel=%q", eff.SentryEnvironment, eff.SentryRelease)
	}
	if eff.ClientReplaySessionSampleRate != 0.15 || eff.ClientReplayOnErrorSampleRate != 0.85 {
		t.Fatalf("unexpected client replay rates: session=%v on_error=%v", eff.ClientReplaySessionSampleRate, eff.ClientReplayOnErrorSampleRate)
	}

	// Invalid replay env values are safely ignored without corrupting default 0.
	t.Setenv("SENTRY_CLIENT_REPLAY_SESSION_SAMPLE_RATE", "1.5")
	t.Setenv("SENTRY_CLIENT_REPLAY_ON_ERROR_SAMPLE_RATE", "not-a-float")
	effInvalidReplay, _ := telemetry.ApplyStandardOTelEnv(cfg)
	if effInvalidReplay.ClientReplaySessionSampleRate != 0 || effInvalidReplay.ClientReplayOnErrorSampleRate != 0 {
		t.Fatalf("expected invalid replay env values ignored, got (%v, %v)", effInvalidReplay.ClientReplaySessionSampleRate, effInvalidReplay.ClientReplayOnErrorSampleRate)
	}

	badDSN := telemetry.DefaultConfig("api")
	badDSN.SentryDSN = config.NewSecret("not-a-valid-dsn")
	if err := badDSN.Validate(); err == nil {
		t.Fatal("expected Validate error on invalid SentryDSN")
	}

	badClientDSN := telemetry.DefaultConfig("api")
	badClientDSN.ClientSentryDSN = "ftp://public@example.com/1"
	if err := badClientDSN.Validate(); err == nil {
		t.Fatal("expected Validate error on invalid ClientSentryDSN")
	}
	if err := telemetry.ValidateSentryDSN(""); err != nil {
		t.Fatalf("ValidateSentryDSN(empty) failed: %v", err)
	}
	if err := telemetry.ValidateSentryDSN("https://public@sentry.example.com/1"); err != nil {
		t.Fatalf("ValidateSentryDSN(valid) failed: %v", err)
	}
	if err := telemetry.ValidateSentryDSN("not-a-dsn"); err == nil {
		t.Fatal("expected ValidateSentryDSN(invalid) error")
	}

	badClientTunnel := telemetry.DefaultConfig("api")
	badClientTunnel.ClientSentryTunnel = "//evil.example/t"
	if err := badClientTunnel.Validate(); err == nil || !strings.Contains(err.Error(), "client_sentry_tunnel") {
		t.Fatalf("expected Validate error on invalid ClientSentryTunnel, got %v", err)
	}
	goodClientTunnel := telemetry.DefaultConfig("api")
	goodClientTunnel.ClientSentryTunnel = "https://tunnel.example.com/envelope"
	if err := goodClientTunnel.Validate(); err != nil {
		t.Fatalf("expected Validate to accept valid ClientSentryTunnel, got %v", err)
	}

	badRate := telemetry.DefaultConfig("api")
	badRate.SentrySampleRate = 1.5
	if err := badRate.Validate(); err == nil {
		t.Fatal("expected Validate error on SentrySampleRate > 1")
	}

	for _, invalidRate := range []float64{-0.01, 1.01, math.NaN(), math.Inf(1)} {
		badSessionReplay := telemetry.DefaultConfig("api")
		badSessionReplay.ClientReplaySessionSampleRate = invalidRate
		if err := badSessionReplay.Validate(); err == nil {
			t.Fatalf("expected Validate error on ClientReplaySessionSampleRate=%v", invalidRate)
		}

		badErrorReplay := telemetry.DefaultConfig("api")
		badErrorReplay.ClientReplayOnErrorSampleRate = invalidRate
		if err := badErrorReplay.Validate(); err == nil {
			t.Fatalf("expected Validate error on ClientReplayOnErrorSampleRate=%v", invalidRate)
		}
	}

	// Verify SetupWithWriter initializes Sentry even when OTLPEndpoint == "" and OTEL_SDK_DISABLED=true.
	t.Setenv("OTEL_SDK_DISABLED", "true")
	tr := &memorySentryTransport{}
	rt, err := telemetry.SetupWithWriter(t.Context(), t.Output(), telemetry.DefaultConfig("api"), telemetry.WithSentryTransport(tr))
	if err != nil {
		t.Fatalf("SetupWithWriter failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(t.Context()) })
	if rt.Enabled() {
		t.Fatal("expected OTel Enabled()=false when OTEL_SDK_DISABLED=true")
	}
	if !rt.ErrorTrackingEnabled() {
		t.Fatal("expected ErrorTrackingEnabled()=true even without OTLP / with OTEL_SDK_DISABLED=true")
	}

	// Invalid SENTRY_CLIENT_TUNNEL env override fails SetupWithWriter closed.
	t.Setenv("SENTRY_CLIENT_TUNNEL", "http://insecure.example/t")
	if _, err := telemetry.SetupWithWriter(t.Context(), t.Output(), telemetry.DefaultConfig("api")); err == nil || !strings.Contains(err.Error(), "client_sentry_tunnel") {
		t.Fatalf("expected SetupWithWriter to reject invalid SENTRY_CLIENT_TUNNEL, got %v", err)
	}
}

func TestValidateSentryTunnel(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ""},
		{name: "whitespace only", raw: "   \t\n "},
		{name: "root path", raw: "/"},
		{name: "short relative path", raw: "/_/t"},
		{name: "trimmed relative path", raw: "  /_/t  "},
		{name: "nested relative path", raw: "/api/v1/sentry-tunnel"},
		{name: "https url", raw: "https://tunnel.example.com/envelope"},
		{name: "https url with port", raw: "https://tunnel.example.com:8443/sentry/t"},
		{name: "https url max port", raw: "https://tunnel.example.com:65535/t"},
		{name: "https ipv4 url", raw: "https://127.0.0.1/t"},
		{name: "https ipv6 url", raw: "https://[2001:db8::1]/t"},
		{name: "https ipv6 url with port", raw: "https://[2001:db8::1]:8443/t"},
		{name: "uppercase https scheme", raw: "HTTPS://tunnel.example.com/t"},
		{name: "relative valid percent escape", raw: "/api/v1%2Ftunnel"},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if err := telemetry.ValidateSentryTunnel(tc.raw); err != nil {
				t.Fatalf("ValidateSentryTunnel(%q) unexpected error: %v", tc.raw, err)
			}
		})
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{name: "protocol relative", raw: "//evil.example/t"},
		{name: "triple slash relative", raw: "///evil.example/t"},
		{name: "relative backslash", raw: `/\evil.example/t`},
		{name: "relative embedded scheme", raw: "/foo://bar"},
		{name: "relative query", raw: "/_/t?a=1"},
		{name: "relative empty query", raw: "/_/t?"},
		{name: "relative fragment", raw: "/_/t#frag"},
		{name: "relative empty fragment", raw: "/_/t#"},
		{name: "relative internal space", raw: "/_/t bad"},
		{name: "relative nul control char", raw: "/_/t\x00"},
		{name: "relative newline control char", raw: "/_/t\nfoo"},
		{name: "relative malformed percent escape", raw: "/%ZZ"},
		{name: "relative truncated percent escape", raw: "/%2"},
		{name: "relative bare path without slash", raw: "tunnel/path"},
		{name: "plaintext http url", raw: "http://remote.example/t"},
		{name: "plaintext localhost http", raw: "http://localhost:8080/t"},
		{name: "javascript scheme", raw: "javascript:alert(1)"},
		{name: "data scheme", raw: "data:text/plain,abc"},
		{name: "https with user and pass", raw: "https://user:pass@t.example/x"},
		{name: "https with user only", raw: "https://user@t.example/x"},
		{name: "https with empty userinfo", raw: "https://@t.example/x"},
		{name: "https empty host", raw: "https:///t"},
		{name: "https port without host", raw: "https://:443/t"},
		{name: "https port zero", raw: "https://tunnel.example.com:0/t"},
		{name: "https port overflow 65536", raw: "https://tunnel.example.com:65536/t"},
		{name: "https port overflow 99999", raw: "https://tunnel.example.com:99999/t"},
		{name: "https empty trailing port colon", raw: "https://tunnel.example.com:/t"},
		{name: "https non-numeric port", raw: "https://tunnel.example.com:abc/t"},
		{name: "https host angle brackets", raw: "https://evil.com<script>/t"},
		{name: "https host quote", raw: `https://evil"com/t`},
		{name: "https host braces", raw: "https://evil{com}/t"},
		{name: "https host pipe", raw: "https://evil|com/t"},
		{name: "https host percent", raw: "https://evil%20com/t"},
		{name: "https host leading hyphen", raw: "https://-bad.example/t"},
		{name: "https host empty label", raw: "https://foo..bar/t"},
		{name: "https invalid ipv4 host", raw: "https://999.999.999.999/t"},
		{name: "https invalid ipv6 host", raw: "https://[invalid]/t"},
		{name: "https ipv6 port overflow", raw: "https://[2001:db8::1]:99999/t"},
		{name: "https malformed percent escape in path", raw: "https://tunnel.example.com/%ZZ"},
		{name: "https opaque without slashes", raw: "https:t.example/x"},
		{name: "https query", raw: "https://t.example/x?a=1"},
		{name: "https fragment", raw: "https://t.example/x#frag"},
		{name: "https backslash", raw: `https://t.example\x`},
		{name: "https internal space", raw: "https://t.example/x y"},
		{name: "https control char", raw: "https://t.example/\x7f"},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if err := telemetry.ValidateSentryTunnel(tc.raw); err == nil {
				t.Fatalf("ValidateSentryTunnel(%q) = nil, want error", tc.raw)
			}
		})
	}
}

func TestErrTrackFrameOrderingInAppTraceCorrelationAndScrubbing(t *testing.T) {
	tr := &memorySentryTransport{}
	cfg := telemetry.DefaultConfig("api")
	cfg.Environment = "prod"
	cfg.SentryRelease = "rel-123"
	rt, err := telemetry.SetupWithWriter(
		t.Context(),
		t.Output(),
		cfg,
		telemetry.WithSentryTransport(tr),
		telemetry.WithPathRedactionPattern(regexp.MustCompile(`/token/[^/?#\s"'<>]+`), "/token/[REDACTED]"),
	)
	if err != nil {
		t.Fatalf("SetupWithWriter failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(t.Context()) })

	prov := telemetrytest.NewProviders(t)
	spanCtx, span := prov.TracerProvider.Tracer("test").Start(t.Context(), "POST /rpc")
	defer span.End()

	ctx, we := telemetry.NewWideEvent(spanCtx)
	we.SetRootSpan(span)

	actorID := uuid.NewV7()
	tenantID := uuid.NewV7()
	ctx = authctx.WithContext(ctx, authctx.AuthContext{
		Plane:    authctx.PlaneCustomer,
		ActorID:  actorID,
		TenantID: tenantID,
	})

	originErr := originHelperForSentryTest()
	telemetry.CaptureRequestError(ctx, telemetry.RequestErrorReport{
		Code:          "ext.provider_failed",
		Kind:          apperr.KindInternal,
		HTTPStatus:    http.StatusInternalServerError,
		Message:       "internal server error",
		InternalError: originErr.Unwrap().Error(),
		Cause:         originErr,
		Route:         "/webhooks/ext/provider",
		Method:        http.MethodPost,
		RequestID:     "req-xyz",
		Op:            "http.server",
		URL:           "https://api.example.com/token/123456:ABC-SECRET/send?token=secret&chat_id=1",
		QueryString:   "token=secret&code=abc",
	})

	events := tr.snapshot()
	if len(events) != 1 {
		t.Fatalf("captured events = %d, want 1", len(events))
	}
	ev := events[0]
	if ev.Level != sentry.LevelError {
		t.Fatalf("Level = %q, want error", ev.Level)
	}
	if ev.Environment != "prod" || ev.Release != "rel-123" {
		t.Fatalf("env/release = (%q, %q)", ev.Environment, ev.Release)
	}
	if ev.User.ID != actorID.String() || ev.User.Email != "" || ev.User.IPAddress != "" || ev.User.Username != "" {
		t.Fatalf("unexpected User payload (must only have UUID ID): %+v", ev.User)
	}
	if ev.Request == nil || ev.Request.Headers != nil || ev.Request.Cookies != "" || ev.Request.Data != "" {
		t.Fatalf("expected request headers/cookies/data stripped: %+v", ev.Request)
	}
	if strings.Contains(ev.Request.URL, "123456:ABC-SECRET") || !strings.Contains(ev.Request.URL, "/token/[REDACTED]/send") {
		t.Fatalf("expected path token scrubbed in Request.URL, got %q", ev.Request.URL)
	}
	if strings.Contains(ev.Request.URL, "token=secret") || !strings.Contains(ev.Request.URL, "token=REDACTED") {
		t.Fatalf("expected query string scrubbed in Request.URL, got %q", ev.Request.URL)
	}
	if ev.Request.QueryString != "token=REDACTED&code=REDACTED" {
		t.Fatalf("QueryString = %q, want redacted", ev.Request.QueryString)
	}
	if strings.Contains(ev.Message, "123456:ABC-SECRET") || !strings.Contains(ev.Message, "/token/[REDACTED]/send") {
		t.Fatalf("expected path token scrubbed in Message, got %q", ev.Message)
	}
	if strings.Contains(ev.Message, "top-secret-jwt") || !strings.Contains(ev.Message, "Bearer [REDACTED]") {
		t.Fatalf("expected Bearer token scrubbed in Message, got %q", ev.Message)
	}
	if !strings.Contains(ev.Message, "/token/[REDACTED] failed") {
		t.Fatalf("expected /token path without trailing slash scrubbed without eating prose, got %q", ev.Message)
	}
	if len(ev.Exception) != 1 {
		t.Fatalf("Exception len = %d, want 1", len(ev.Exception))
	}
	ex := ev.Exception[0]
	if ex.Mechanism == nil || ex.Mechanism.Type != "memoh.apperr" || ex.Mechanism.Handled == nil || !*ex.Mechanism.Handled {
		t.Fatalf("unexpected mechanism: %+v", ex.Mechanism)
	}
	if strings.Contains(ex.Value, "123456:ABC-SECRET") || strings.Contains(ex.Value, "top-secret-jwt") {
		t.Fatalf("expected path and bearer tokens scrubbed in Exception.Value, got %q", ex.Value)
	}
	if ex.Stacktrace == nil || len(ex.Stacktrace.Frames) < 2 {
		t.Fatalf("expected stacktrace with >= 2 frames, got %+v", ex.Stacktrace)
	}
	// Oldest -> newest: last frame MUST be the exact origin function.
	last := ex.Stacktrace.Frames[len(ex.Stacktrace.Frames)-1]
	if !strings.HasSuffix(last.Function, "originHelperForSentryTest") {
		t.Fatalf("last frame Function = %q, want originHelperForSentryTest (oldest->newest)", last.Function)
	}
	if !last.InApp {
		t.Fatalf("expected InApp=true for first-party frame %+v", last)
	}
	for _, f := range ex.Stacktrace.Frames {
		if !strings.HasPrefix(f.Module, "github.com/felinics/memoh/v2") && f.InApp {
			t.Fatalf("non-first-party frame marked InApp=true: %+v", f)
		}
	}

	wantTraceID := span.SpanContext().TraceID().String()
	if ev.Tags["trace_id"] != wantTraceID {
		t.Fatalf("Tags[trace_id] = %q, want %q", ev.Tags["trace_id"], wantTraceID)
	}
	tcMap, ok := ev.Contexts["trace"]
	if !ok {
		t.Fatal("missing event.Contexts[trace]")
	}
	if gotTID, ok := tcMap["trace_id"].(sentry.TraceID); !ok || gotTID.String() != wantTraceID {
		t.Fatalf("Contexts[trace][trace_id] = %#v, want %q", tcMap["trace_id"], wantTraceID)
	}
	if fieldsCtx, ok := ev.Contexts["apperr_fields"]; !ok || fieldsCtx["api_token"] != "[REDACTED]" || fieldsCtx["safe_key"] != "Bearer [REDACTED]" {
		t.Fatalf("unexpected scrubbed apperr_fields: %#v", ev.Contexts["apperr_fields"])
	}
}

func TestErrTrackFilteringAndDependencyToggle(t *testing.T) {
	tr := &memorySentryTransport{}
	cfg := telemetry.DefaultConfig("api")
	cfg.SentryCaptureDependencyErrors = false
	rt, err := telemetry.SetupWithWriter(t.Context(), t.Output(), cfg, telemetry.WithSentryTransport(tr))
	if err != nil {
		t.Fatalf("SetupWithWriter failed: %v", err)
	}

	// Suppressed: 4xx, 499, 504, dependency when flag false, ErrAbortHandler.
	suppressed := []telemetry.RequestErrorReport{
		{Code: "iam.invalid", Kind: apperr.KindInvalidInput, HTTPStatus: http.StatusBadRequest},
		{Code: "iam.not_found", Kind: apperr.KindNotFound, HTTPStatus: http.StatusNotFound},
		{Code: "rpc.canceled", Kind: apperr.KindCanceled, HTTPStatus: apperr.StatusClientClosedRequest, Cause: context.Canceled},
		{Code: "rpc.deadline_exceeded", Kind: apperr.KindTimeout, HTTPStatus: http.StatusGatewayTimeout, Cause: context.DeadlineExceeded},
		{Code: "storage.unavailable", Kind: apperr.KindDependency, HTTPStatus: http.StatusServiceUnavailable, Cause: errors.New("s3 down")},
		{Code: "internal_error", Kind: apperr.KindInternal, HTTPStatus: http.StatusInternalServerError, Cause: http.ErrAbortHandler},
	}
	for _, rpt := range suppressed {
		telemetry.CaptureRequestError(t.Context(), rpt)
	}
	telemetry.CapturePanic(t.Context(), telemetry.PanicReport{Panic: http.ErrAbortHandler})
	if got := len(tr.snapshot()); got != 0 {
		t.Fatalf("expected 0 captured events for suppressed errors, got %d", got)
	}
	_ = rt.Shutdown(t.Context())

	// Enable dependency error capture.
	tr2 := &memorySentryTransport{}
	cfg2 := telemetry.DefaultConfig("api")
	cfg2.SentryCaptureDependencyErrors = true
	rt2, err := telemetry.SetupWithWriter(t.Context(), t.Output(), cfg2, telemetry.WithSentryTransport(tr2))
	if err != nil {
		t.Fatalf("SetupWithWriter 2 failed: %v", err)
	}
	t.Cleanup(func() { _ = rt2.Shutdown(t.Context()) })

	telemetry.CaptureRequestError(t.Context(), telemetry.RequestErrorReport{
		Code:       "storage.unavailable",
		Kind:       apperr.KindDependency,
		HTTPStatus: http.StatusServiceUnavailable,
		Cause:      errors.New("s3 503"),
	})
	if got := len(tr2.snapshot()); got != 1 {
		t.Fatalf("expected 1 captured event when SentryCaptureDependencyErrors=true, got %d", got)
	}
}

func TestWideEventDeduplicationRecoverGoroutineAndBoundedShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var nilWE *telemetry.WideEvent
		if !nilWE.TryMarkErrorRecorded() {
			t.Fatal("expected nil WideEvent TryMarkErrorRecorded() to return true")
		}
		_, we := telemetry.NewWideEvent(t.Context())
		if !we.TryMarkErrorRecorded() {
			t.Fatal("expected first TryMarkErrorRecorded() to return true")
		}
		if we.TryMarkErrorRecorded() {
			t.Fatal("expected second TryMarkErrorRecorded() to return false")
		}

		// Verify RecoverGoroutine recovers a background panic and emits a fatal Sentry event.
		blockingFlush := make(chan struct{})
		tr := &memorySentryTransport{flushCh: blockingFlush}
		rt, err := telemetry.SetupWithWriter(t.Context(), t.Output(), telemetry.DefaultConfig("worker"), telemetry.WithSentryTransport(tr))
		if err != nil {
			t.Fatalf("SetupWithWriter failed: %v", err)
		}

		var logBuf bytes.Buffer
		workerLogger := telemetry.NewLogger(&logBuf, 0)
		close(blockingFlush) // Allow immediate flush for recovery test, test bounded flush below.
		func() {
			defer telemetry.RecoverGoroutine(t.Context(), workerLogger, "worker.test_loop")
			panic("boom in worker")
		}()
		rt.CaptureFatalError(t.Context(), context.Canceled) // Ignored
		rt.CaptureFatalError(t.Context(), errors.New("fatal startup failure"))

		events := tr.snapshot()
		if len(events) != 2 {
			t.Fatalf("captured events = %d, want 2 (1 recovered panic + 1 fatal error)", len(events))
		}
		if events[0].Level != sentry.LevelFatal || events[0].Exception[0].Mechanism.Type != "memoh.panic" {
			t.Fatalf("unexpected recovered panic event: %+v", events[0])
		}
		if events[1].Level != sentry.LevelFatal || events[1].Exception[0].Mechanism.Type != "memoh.fatal" {
			t.Fatalf("unexpected fatal error event: %+v", events[1])
		}
		_ = rt.Shutdown(t.Context())

		// Verify Shutdown caps Flush at <= 2s (and respects shorter context deadlines).
		neverClose := make(chan struct{})
		trSlow := &memorySentryTransport{flushCh: neverClose}
		rtSlow, err := telemetry.SetupWithWriter(t.Context(), t.Output(), telemetry.DefaultConfig("api"), telemetry.WithSentryTransport(trSlow))
		if err != nil {
			t.Fatalf("SetupWithWriter slow failed: %v", err)
		}
		shutCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancel()
		start := time.Now()
		_ = rtSlow.Shutdown(shutCtx)
		if elapsed := time.Since(start); elapsed != 40*time.Millisecond {
			t.Fatalf("Shutdown did not respect context deadline: took %v, want 40ms", elapsed)
		}
	})
}

func originHelperForSentryTest() *apperr.Error {
	cause := errors.New(`Get "https://api.example.com/token/123456:ABC-SECRET/send?token=secret" /token/123456:ABC-SECRET failed with Bearer top-secret-jwt: timeout`)
	return apperr.Wrap(cause, apperr.KindInternal, "ext.provider_failed", "upstream failed").
		WithField("api_token", "raw-secret").
		WithField("safe_key", "Bearer inline-jwt")
}

func (s *stubErrorReporter) Enabled() bool { return true }

func (s *stubErrorReporter) CaptureRequestError(_ context.Context, r telemetry.RequestErrorReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r)
}

func (s *stubErrorReporter) CapturePanic(_ context.Context, r telemetry.PanicReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.panics = append(s.panics, r)
}

func (s *stubErrorReporter) CaptureJobError(_ context.Context, r telemetry.JobErrorReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobErrs = append(s.jobErrs, r)
}

func (s *stubErrorReporter) CaptureJobPanic(_ context.Context, r telemetry.JobPanicReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobPanic = append(s.jobPanic, r)
}

func (s *stubErrorReporter) CaptureFatalError(_ context.Context, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fatals = append(s.fatals, err)
}

func (s *stubErrorReporter) Flush(time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushed = true
}

func (s *stubErrorReporter) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

func TestWithErrorReporterInjectsNeutralDriver(t *testing.T) {
	reporter := &stubErrorReporter{}
	rt, err := telemetry.SetupWithWriter(
		t.Context(),
		t.Output(),
		telemetry.DefaultConfig("api"),
		telemetry.WithErrorReporter(reporter),
	)
	if err != nil {
		t.Fatalf("SetupWithWriter(WithErrorReporter) failed: %v", err)
	}
	if !rt.ErrorTrackingEnabled() {
		t.Fatal("expected ErrorTrackingEnabled()=true with custom ErrorReporter")
	}

	telemetry.CaptureRequestError(t.Context(), telemetry.RequestErrorReport{
		Code:       "demo.failed",
		Kind:       apperr.KindInternal,
		HTTPStatus: http.StatusInternalServerError,
	})
	telemetry.CapturePanic(t.Context(), telemetry.PanicReport{Panic: "boom"})
	telemetry.CaptureJobError(t.Context(), telemetry.JobErrorReport{JobKind: "demo.job", Err: errors.New("job err")})
	telemetry.CaptureJobPanic(t.Context(), telemetry.JobPanicReport{JobKind: "demo.job", Panic: "job boom"})
	rt.CaptureFatalError(t.Context(), errors.New("fatal boom"))

	if err := rt.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	if len(reporter.requests) != 1 || len(reporter.panics) != 1 || len(reporter.jobErrs) != 1 || len(reporter.jobPanic) != 1 || len(reporter.fatals) != 1 {
		t.Fatalf("unexpected capture counts: req=%d panic=%d jobErr=%d jobPanic=%d fatal=%d",
			len(reporter.requests), len(reporter.panics), len(reporter.jobErrs), len(reporter.jobPanic), len(reporter.fatals))
	}
	if !reporter.flushed || !reporter.closed {
		t.Fatalf("expected Flush and Close on Shutdown, got flushed=%v closed=%v", reporter.flushed, reporter.closed)
	}
}

func TestSentryEnvironmentDoesNotFallbackToLocal(t *testing.T) {
	t.Setenv("SENTRY_ENVIRONMENT", "")
	t.Setenv("OTEL_DEPLOYMENT_ENVIRONMENT", "")

	tr := &memorySentryTransport{}
	cfg := telemetry.DefaultConfig("api")
	rt, err := telemetry.SetupWithWriter(t.Context(), t.Output(), cfg, telemetry.WithSentryTransport(tr))
	if err != nil {
		t.Fatalf("SetupWithWriter failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.WithoutCancel(t.Context())) })

	telemetry.CaptureRequestError(t.Context(), telemetry.RequestErrorReport{
		Code:       "demo.failed",
		Kind:       apperr.KindInternal,
		HTTPStatus: http.StatusInternalServerError,
	})
	evs := tr.snapshot()
	if len(evs) != 1 {
		t.Fatalf("expected 1 captured Sentry event, got %d", len(evs))
	}
	if evs[0].Environment != "" {
		t.Fatalf("expected empty Sentry Environment when unset, got %q", evs[0].Environment)
	}
}

func TestIsFirstPartyPackageAndPrefixNormalization(t *testing.T) {
	t.Parallel()

	prefixes := telemetry.NormalizeFirstPartyPrefixes(
		"  example.com/acme/app///  ",
		"github.com/felinics/memoh/v2/",
		"example.com/acme/app",
		"",
		"   ",
		"///",
	)
	wantPrefixes := []string{
		"github.com/felinics/memoh/v2",
		"example.com/acme/app",
	}
	if !slices.Equal(prefixes, wantPrefixes) {
		t.Fatalf("NormalizeFirstPartyPrefixes = %v, want %v", prefixes, wantPrefixes)
	}

	cases := []struct {
		name   string
		module string
		want   bool
	}{
		{
			name:   "default module root",
			module: "github.com/felinics/memoh/v2",
			want:   true,
		},
		{
			name:   "default subpackage",
			module: "github.com/felinics/memoh/v2/server/kernel/telemetry",
			want:   true,
		},
		{
			name:   "custom module root",
			module: "example.com/acme/app",
			want:   true,
		},
		{
			name:   "custom module business subpackage",
			module: "example.com/acme/app/domains/orders/internal/service",
			want:   true,
		},
		{
			name:   "default leaf sqlcgen excluded",
			module: "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen",
			want:   false,
		},
		{
			name:   "custom leaf sqlcgen excluded",
			module: "example.com/acme/app/domains/orders/internal/store/sqlcgen",
			want:   false,
		},
		{
			name:   "nested sqlcgen subpackage excluded",
			module: "example.com/acme/app/domains/orders/internal/store/sqlcgen/sub",
			want:   false,
		},
		{
			name:   "default api gen intermediate path excluded",
			module: "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1",
			want:   false,
		},
		{
			name:   "custom api gen intermediate path excluded",
			module: "example.com/acme/app/api/gen/go/orders/v1",
			want:   false,
		},
		{
			name:   "leaf gen package excluded",
			module: "example.com/acme/app/api/gen",
			want:   false,
		},
		{
			name:   "same prefix non-subpath default excluded",
			module: "github.com/felinics/memoh/v2-ext",
			want:   false,
		},
		{
			name:   "same prefix non-subpath default child excluded",
			module: "github.com/felinics/memoh/v2-ext/pkg",
			want:   false,
		},
		{
			name:   "same prefix non-subpath custom excluded",
			module: "example.com/acme/app-plugin/pkg",
			want:   false,
		},
		{
			name:   "non-generated package containing gen prefix kept",
			module: "example.com/acme/app/domains/genomics",
			want:   true,
		},
		{
			name:   "non-generated package containing sqlcgen prefix kept",
			module: "example.com/acme/app/domains/sqlcgenerator",
			want:   true,
		},
		{
			name:   "third-party package excluded",
			module: "github.com/getsentry/sentry-go",
			want:   false,
		},
		{
			name:   "stdlib package excluded",
			module: "net/http",
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := telemetry.IsFirstPartyPackage(tc.module, prefixes); got != tc.want {
				t.Fatalf("IsFirstPartyPackage(%q) = %v, want %v", tc.module, got, tc.want)
			}
		})
	}
}

func TestWithExtraFirstPartyModulePrefixesMarksMatchingRuntimeFramesInApp(t *testing.T) {
	trWithExtra := &memorySentryTransport{}
	rtWithExtra, err := telemetry.SetupWithWriter(
		t.Context(),
		t.Output(),
		telemetry.DefaultConfig("api"),
		telemetry.WithSentryTransport(trWithExtra),
		telemetry.WithExtraFirstPartyModulePrefixes("  testing/  ", "", "///"),
	)
	if err != nil {
		t.Fatalf("SetupWithWriter with extra prefixes failed: %v", err)
	}

	telemetry.CaptureRequestError(t.Context(), telemetry.RequestErrorReport{
		Code:       "demo.failed",
		Kind:       apperr.KindInternal,
		HTTPStatus: http.StatusInternalServerError,
		Cause:      apperr.New(apperr.KindInternal, "demo.failed", "boom"),
	})
	_ = rtWithExtra.Shutdown(t.Context())

	evs := trWithExtra.snapshot()
	if len(evs) != 1 || len(evs[0].Exception) != 1 || evs[0].Exception[0].Stacktrace == nil {
		t.Fatalf("expected 1 event with stacktrace, got %+v", evs)
	}
	var sawTestingInApp, sawDefaultInApp bool
	for _, f := range evs[0].Exception[0].Stacktrace.Frames {
		if f.Module == "testing" && f.InApp {
			sawTestingInApp = true
		}
		if strings.HasPrefix(f.Module, "github.com/felinics/memoh/v2/") && f.InApp {
			sawDefaultInApp = true
		}
		if f.Module == "runtime" && f.InApp {
			t.Fatalf("expected runtime frame to remain InApp=false: %+v", f)
		}
	}
	if !sawTestingInApp || !sawDefaultInApp {
		t.Fatalf("expected both extra prefix (testing) and default prefix frames marked InApp=true; sawTesting=%v sawDefault=%v frames=%+v",
			sawTestingInApp, sawDefaultInApp, evs[0].Exception[0].Stacktrace.Frames)
	}

	// Verify extra prefixes are isolated per tracker instance rather than mutating global state.
	trDefault := &memorySentryTransport{}
	rtDefault, err := telemetry.SetupWithWriter(
		t.Context(),
		t.Output(),
		telemetry.DefaultConfig("api"),
		telemetry.WithSentryTransport(trDefault),
	)
	if err != nil {
		t.Fatalf("SetupWithWriter default failed: %v", err)
	}
	t.Cleanup(func() { _ = rtDefault.Shutdown(context.WithoutCancel(t.Context())) })

	telemetry.CaptureRequestError(t.Context(), telemetry.RequestErrorReport{
		Code:       "demo.failed",
		Kind:       apperr.KindInternal,
		HTTPStatus: http.StatusInternalServerError,
		Cause:      apperr.New(apperr.KindInternal, "demo.failed", "boom"),
	})

	defaultEvs := trDefault.snapshot()
	if len(defaultEvs) != 1 || len(defaultEvs[0].Exception) != 1 || defaultEvs[0].Exception[0].Stacktrace == nil {
		t.Fatalf("expected 1 default event with stacktrace, got %+v", defaultEvs)
	}
	for _, f := range defaultEvs[0].Exception[0].Stacktrace.Frames {
		if f.Module == "testing" && f.InApp {
			t.Fatalf("expected testing frame to be InApp=false without extra prefix: %+v", f)
		}
	}
}
