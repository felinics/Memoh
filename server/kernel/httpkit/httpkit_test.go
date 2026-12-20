package httpkit_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type hmacVerifier struct {
	secret []byte
}

func (v hmacVerifier) Verify(r *http.Request, rawBody []byte) error {
	gotHex := strings.TrimSpace(r.Header.Get("X-Webhook-Signature"))
	if gotHex == "" {
		return errors.New("missing X-Webhook-Signature header")
	}
	gotSig, err := hex.DecodeString(gotHex)
	if err != nil {
		return errors.New("malformed hex signature")
	}
	mac := hmac.New(sha256.New, v.secret)
	_, _ = mac.Write(rawBody)
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return errors.New("hmac digest mismatch for secret key")
	}
	return nil
}

func signBody(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestRegisterProbesLivenessReadinessAndDraining(t *testing.T) {
	t.Parallel()

	var depHealthy bool
	rt := httpkit.NewRouter()
	rt.RegisterProbes(
		httpkit.ReadinessCheck{
			Name: "postgres",
			Check: func(context.Context) error {
				if !depHealthy {
					return errors.New("connection refused")
				}
				return nil
			},
		},
		httpkit.ReadinessCheck{
			Name: "redis",
			Check: func(context.Context) error {
				return nil
			},
		},
	)

	type probeResponse struct {
		Status string   `json:"status"`
		Failed []string `json:"failed"`
	}
	callProbe := func(path string) (int, probeResponse) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		var body probeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %s response: %v", path, err)
		}
		return rec.Code, body
	}

	code, body := callProbe("/healthz")
	if code != http.StatusOK || body.Status != "ok" || len(body.Failed) != 0 {
		t.Fatalf("/healthz = (%d, %+v), want 200 ok", code, body)
	}
	code, body = callProbe("/readyz")
	if code != http.StatusServiceUnavailable || body.Status != "not_ready" || !slices.Equal(body.Failed, []string{"postgres"}) {
		t.Fatalf("/readyz unhealthy = (%d, %+v), want 503 with postgres", code, body)
	}

	depHealthy = true
	code, body = callProbe("/readyz")
	if code != http.StatusOK || body.Status != "ready" || len(body.Failed) != 0 {
		t.Fatalf("/readyz healthy = (%d, %+v), want 200 ready", code, body)
	}

	rt.SetDraining(true)
	if !rt.Draining() {
		t.Fatal("expected Draining() == true")
	}
	code, body = callProbe("/readyz")
	if code != http.StatusServiceUnavailable || body.Status != "not_ready" || !slices.Equal(body.Failed, []string{"draining"}) {
		t.Fatalf("/readyz draining = (%d, %+v), want 503 draining", code, body)
	}
	code, _ = callProbe("/healthz")
	if code != http.StatusOK {
		t.Fatalf("/healthz during drain = %d, want 200", code)
	}

	rt.SetDraining(false)
	code, _ = callProbe("/readyz")
	if code != http.StatusOK {
		t.Fatalf("/readyz after undrain = %d, want 200", code)
	}
}

func TestRegisterWebhookMandatoryVerifierBodyLimitAndAttribution(t *testing.T) {
	t.Parallel()

	// Nil SignatureVerifier MUST panic at registration time so unverified webhooks cannot exist.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected RegisterWebhook with nil verifier to panic")
			}
		}()
		badRouter := httpkit.NewRouter()
		badRouter.RegisterWebhook(httpkit.WebhookSpec{
			Provider: "stripe",
			Path:     "/webhooks/stripe",
		}, nil, func(context.Context, http.Header, []byte) error { return nil })
	}()

	secret := []byte("whsec_test_secret_key")
	var receivedBody []byte

	rt := httpkit.NewRouter()
	rt.RegisterWebhook(
		httpkit.WebhookSpec{
			OperationID:  "handleStripeWebhook",
			Provider:     "stripe",
			Path:         "/webhooks/stripe",
			MaxBodyBytes: 64,
		},
		hmacVerifier{secret: secret},
		func(_ context.Context, _ http.Header, rawBody []byte) error {
			receivedBody = slices.Clone(rawBody)
			if bytes.Contains(rawBody, []byte("trigger_conflict")) {
				return apperr.Wrap(errors.New("pgx: unique violation 23505"), apperr.KindConflict, "webhook.duplicate_event", "event already processed")
			}
			return nil
		},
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
	)

	largePayload := []byte(strings.Repeat("x", 128))
	reqOversize := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/stripe", bytes.NewReader(largePayload))
	reqOversize.Header.Set("X-Webhook-Signature", signBody(secret, largePayload))
	recOversize := httptest.NewRecorder()
	handler.ServeHTTP(recOversize, reqOversize)
	if recOversize.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized webhook status = %d, want 413; body=%s", recOversize.Code, recOversize.Body.String())
	}

	validPayload := []byte(`{"id":"evt_123","type":"payment_intent.succeeded"}`)
	reqBadSig := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/stripe", bytes.NewReader(validPayload))
	reqBadSig.Header.Set("X-Webhook-Signature", "deadbeef")
	recBadSig := httptest.NewRecorder()
	handler.ServeHTTP(recBadSig, reqBadSig)
	if recBadSig.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature status = %d, want 401; body=%s", recBadSig.Code, recBadSig.Body.String())
	}
	if strings.Contains(recBadSig.Body.String(), "malformed") || strings.Contains(recBadSig.Body.String(), "secret") {
		t.Fatalf("verifier internal error leaked in response: %s", recBadSig.Body.String())
	}

	reqOK := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/stripe", bytes.NewReader(validPayload))
	reqOK.Header.Set("X-Webhook-Signature", signBody(secret, validPayload))
	recOK := httptest.NewRecorder()
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("valid webhook status = %d, want 200; body=%s", recOK.Code, recOK.Body.String())
	}
	if !bytes.Equal(receivedBody, validPayload) {
		t.Fatalf("receivedBody = %q, want %q", receivedBody, validPayload)
	}
	if !slices.ContainsFunc(readRequestLogs(t, logBuf.String()), func(record requestLog) bool {
		return record.Status == http.StatusOK && record.Webhook == "stripe"
	}) {
		t.Fatalf("expected webhook_provider in WideEvent logs, got: %s", logBuf.String())
	}

	spans := prov.Spans()
	var sawProviderAttr bool
	for _, sp := range spans {
		for _, attr := range sp.Attributes {
			if string(attr.Key) == "webhook.provider" && attr.Value.AsString() == "stripe" {
				sawProviderAttr = true
			}
		}
	}
	if !sawProviderAttr {
		t.Fatalf("expected webhook.provider=stripe attribute on OTel span, got %d spans", len(spans))
	}

	dupPayload := []byte(`{"id":"trigger_conflict"}`)
	reqDup := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/stripe", bytes.NewReader(dupPayload))
	reqDup.Header.Set("X-Webhook-Signature", signBody(secret, dupPayload))
	recDup := httptest.NewRecorder()
	handler.ServeHTTP(recDup, reqDup)
	if recDup.Code != http.StatusConflict {
		t.Fatalf("duplicate webhook status = %d, want 409", recDup.Code)
	}
	if strings.Contains(recDup.Body.String(), "23505") {
		t.Fatalf("SQL error leaked in Problem JSON: %s", recDup.Body.String())
	}
}

func TestWebhookConcurrencyLimitRejectsBeforeVerification(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan time.Time, 1), make(chan struct{})
		router := httpkit.NewRouter()
		router.RegisterWebhook(httpkit.WebhookSpec{Provider: "test", Path: "/webhooks/test", MaxInFlight: 1},
			httpkit.SignatureVerifierFunc(func(r *http.Request, _ []byte) error {
				select {
				case entered <- httpkit.WebhookReceiptTime(r.Context()):
				default:
				}
				return nil
			}), func(ctx context.Context, _ http.Header, _ []byte) error {
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil
			})
		start := time.Now()
		done := make(chan struct{})
		defer func() { close(release); <-done }()
		go func() {
			defer close(done)
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/test", strings.NewReader(`{}`)))
		}()
		synctest.Wait()
		select {
		case received := <-entered:
			if received.IsZero() || received.Before(start) || received.After(time.Now()) {
				t.Fatalf("invalid gateway receipt time %v", received)
			}
		default:
			t.Fatal("first webhook did not enter verification")
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/test", strings.NewReader(`{}`)))
		if recorder.Code != http.StatusTooManyRequests || recorder.Header().Get("Retry-After") != "5" {
			t.Fatalf("overloaded webhook = %d, Retry-After %s", recorder.Code, recorder.Header().Get("Retry-After"))
		}
		var busyProblem httpkit.ProblemDetail
		if err := json.Unmarshal(recorder.Body.Bytes(), &busyProblem); err != nil || busyProblem.Code != "webhook.busy" || busyProblem.RetryAfterMs != 5000 {
			t.Fatalf("expected canonical ProblemDetail for overloaded webhook, got %+v (%v)", busyProblem, err)
		}
		select {
		case <-entered:
			t.Fatal("overloaded webhook reached signature verification")
		default:
		}
	})
}

func TestRegisterRedirectOpenRedirectProtectionAndCookieHardening(t *testing.T) {
	t.Parallel()

	rt := httpkit.NewRouter()
	rt.RegisterRedirect(
		httpkit.RedirectSpec{
			OperationID:            "oidcCallback",
			Method:                 http.MethodGet,
			Path:                   "/auth/oidc/callback",
			AllowedRedirectOrigins: []string{"https://console.example.com"},
		},
		authctx.Public,
		func(_ context.Context, r *http.Request) (httpkit.RedirectResult, error) {
			return httpkit.RedirectResult{
				Location: r.URL.Query().Get("next"),
				Status:   http.StatusFound,
				Cookies: []*http.Cookie{
					{
						Name:     "session_id",
						Value:    "opaque_sid_value",
						Secure:   true,
						HttpOnly: true,
						SameSite: http.SameSiteLaxMode,
					},
				},
			}, nil
		},
	)

	blockedTargets := []string{
		"",
		"//evil.com/phish",
		"///evil.com",
		`/\evil.com`,
		`\/evil.com`,
		`/app\evil.com`,
		"https://evil.com/callback",
		"http://console.example.com/downgrade",
		"https://attacker@console.example.com/callback",
		"javascript:alert(1)",
	}
	for _, bad := range blockedTargets {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/auth/oidc/callback", nil)
		q := req.URL.Query()
		q.Set("next", bad)
		req.URL.RawQuery = q.Encode()

		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("target %q returned status %d, want 400", bad, rec.Code)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Fatalf("target %q must not set cookies when redirect is rejected", bad)
		}
	}

	allowedTargets := []string{
		"/app/overview?welcome=1",
		"https://console.example.com/tenants/select",
	}
	for _, good := range allowedTargets {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/auth/oidc/callback", nil)
		q := req.URL.Query()
		q.Set("next", good)
		req.URL.RawQuery = q.Encode()

		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		resp := rec.Result()
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusFound {
			t.Fatalf("allowed target %q status = %d, want 302", good, resp.StatusCode)
		}
		if gotLoc := resp.Header.Get("Location"); gotLoc != good {
			t.Fatalf("Location = %q, want %q", gotLoc, good)
		}
		cookies := resp.Cookies()
		if len(cookies) != 1 {
			t.Fatalf("expected 1 cookie on allowed redirect, got %d", len(cookies))
		}
		ck := cookies[0]
		if !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/" {
			t.Fatalf("cookie security defaults not enforced: %+v", ck)
		}
	}
}

func TestRawHTTPAndRedirectEnforceUnifiedStaffAuthorization(t *testing.T) {
	t.Parallel()

	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "staffWriteRaw", Method: http.MethodPost, Path: "/admin/export"},
		authctx.StaffWrite,
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
	)
	rt.RegisterRedirect(
		httpkit.RedirectSpec{OperationID: "staffReadRedirect", Method: http.MethodGet, Path: "/admin/handoff"},
		authctx.StaffReadOnly,
		func(context.Context, *http.Request) (httpkit.RedirectResult, error) {
			return httpkit.RedirectResult{Location: "/admin/done", Status: http.StatusFound}, nil
		},
	)

	send := func(method, target string, ac *authctx.AuthContext) int {
		req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
		if ac != nil {
			req = req.WithContext(authctx.WithContext(req.Context(), *ac))
		}
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		return rec.Code
	}

	customerAC := &authctx.AuthContext{
		Plane:       authctx.PlaneCustomer,
		ActorID:     uuid.NewV7(),
		TenantID:    uuid.NewV7(),
		Permissions: []authctx.Permission{authctx.StaffReadOnly, authctx.StaffWrite},
	}
	staffNoPerms := &authctx.AuthContext{
		Plane:     authctx.PlaneStaff,
		ActorID:   uuid.NewV7(),
		StaffRole: "READONLY",
	}
	staffReadOnly := &authctx.AuthContext{
		Plane:       authctx.PlaneStaff,
		ActorID:     uuid.NewV7(),
		StaffRole:   "READONLY",
		Permissions: []authctx.Permission{authctx.StaffReadOnly},
	}
	staffWrite := &authctx.AuthContext{
		Plane:       authctx.PlaneStaff,
		ActorID:     uuid.NewV7(),
		StaffRole:   "SUPERADMIN",
		Permissions: []authctx.Permission{authctx.StaffReadOnly, authctx.StaffWrite},
	}

	// RegisterRawHTTP with StaffWrite rejects anonymous, customer, and read-only staff, and permits StaffWrite.
	if code := send(http.MethodPost, "/admin/export", nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous /admin/export = %d, want 401", code)
	}
	if code := send(http.MethodPost, "/admin/export", customerAC); code != http.StatusForbidden {
		t.Fatalf("customer /admin/export = %d, want 403", code)
	}
	if code := send(http.MethodPost, "/admin/export", staffReadOnly); code != http.StatusForbidden {
		t.Fatalf("readonly staff /admin/export = %d, want 403", code)
	}
	if code := send(http.MethodPost, "/admin/export", staffWrite); code != http.StatusAccepted {
		t.Fatalf("write staff /admin/export = %d, want 202", code)
	}

	// RegisterRedirect with StaffReadOnly: rejects staff lacking staff:read (no bypass!) and allows staff carrying staff:read.
	if code := send(http.MethodGet, "/admin/handoff", staffNoPerms); code != http.StatusForbidden {
		t.Fatalf("staff without perm /admin/handoff = %d, want 403", code)
	}
	if code := send(http.MethodGet, "/admin/handoff", staffReadOnly); code != http.StatusFound {
		t.Fatalf("staff with staff:read /admin/handoff = %d, want 302", code)
	}
}

func TestRegisterWebhookRateLimitCheckAndInternalVerifyError(t *testing.T) {
	t.Parallel()

	verifyCalled := false
	rt := httpkit.NewRouter()
	rt.RegisterWebhook(
		httpkit.WebhookSpec{
			Provider: "email",
			Path:     "/webhooks/rl",
			RateLimitCheck: func(context.Context, *http.Request) error {
				return apperr.New(apperr.KindRateLimited, "webhook.rate_limited", "too many requests").WithRetryAfter(3 * time.Second)
			},
		},
		httpkit.SignatureVerifierFunc(func(*http.Request, []byte) error {
			verifyCalled = true
			return nil
		}),
		func(context.Context, http.Header, []byte) error { return nil },
	)

	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/rl", strings.NewReader("{}")))
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get(httpkit.HeaderRetryAfter) != "3" {
		t.Fatalf("rate-limited webhook = (%d, Retry-After=%q), want 429 with Retry-After=3", rec.Code, rec.Header().Get(httpkit.HeaderRetryAfter))
	}
	if verifyCalled {
		t.Fatal("expected RateLimitCheck rejection before SignatureVerifier")
	}

	rt.RegisterWebhook(
		httpkit.WebhookSpec{Provider: "email", Path: "/webhooks/misconfigured"},
		httpkit.SignatureVerifierFunc(func(*http.Request, []byte) error {
			return apperr.New(apperr.KindInternal, "webhook.not_configured", "webhook secret is not configured")
		}),
		func(context.Context, http.Header, []byte) error { return nil },
	)

	misRec := httptest.NewRecorder()
	rt.ServeHTTP(misRec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/misconfigured", strings.NewReader("{}")))
	if misRec.Code != http.StatusInternalServerError {
		t.Fatalf("misconfigured webhook verifier status = %d, want 500", misRec.Code)
	}
}

func TestRawHTTPAndRedirectScrubParameterizedPathInWideEvent(t *testing.T) {
	t.Parallel()

	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{
			OperationID: "unsubscribeByToken",
			Method:      http.MethodPost,
			Path:        "/webhooks/v1/unsubscribe/{token}",
		},
		authctx.Public,
		func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("token") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		},
	)
	rt.RegisterRedirect(
		httpkit.RedirectSpec{
			OperationID: "magicLinkRedirect",
			Method:      http.MethodGet,
			Path:        "/auth/magic/{token}",
		},
		authctx.Public,
		func(_ context.Context, _ *http.Request) (httpkit.RedirectResult, error) {
			return httpkit.RedirectResult{Location: "/app/welcome", Status: http.StatusFound}, nil
		},
	)

	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	edge := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), nil, logger)

	rawReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/v1/unsubscribe/tok_secret_raw_999", nil)
	rawRec := httptest.NewRecorder()
	edge.ServeHTTP(rawRec, rawReq)
	if rawRec.Code != http.StatusNoContent {
		t.Fatalf("raw parameterized route status = %d, want 204", rawRec.Code)
	}

	redirReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/auth/magic/tok_secret_redir_888", nil)
	redirRec := httptest.NewRecorder()
	edge.ServeHTTP(redirRec, redirReq)
	if redirRec.Code != http.StatusFound {
		t.Fatalf("redirect parameterized route status = %d, want 302", redirRec.Code)
	}

	logs := logBuf.String()
	for _, secret := range []string{"tok_secret_raw_999", "tok_secret_redir_888"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("secret path parameter %q leaked into WideEvent logs: %s", secret, logs)
		}
	}
	records := readRequestLogs(t, logs)
	if !slices.ContainsFunc(records, func(rec requestLog) bool {
		return rec.Path == "/webhooks/v1/unsubscribe/{token}" && rec.Route == "/webhooks/v1/unsubscribe/{token}"
	}) {
		t.Fatalf("expected scrubbed RegisterRawHTTP path in WideEvent logs, got: %s", logs)
	}
	if !slices.ContainsFunc(records, func(rec requestLog) bool {
		return rec.Path == "/auth/magic/{token}" && rec.Route == "/auth/magic/{token}"
	}) {
		t.Fatalf("expected scrubbed RegisterRedirect path in WideEvent logs, got: %s", logs)
	}
}

func TestWebhookPathValueAndVerifiedObjectCarrier(t *testing.T) {
	t.Parallel()

	type verifiedBinding struct {
		RouteKey string
		TenantID string
	}
	type secondaryMarker struct {
		Version int
	}

	// Outside a webhook context, helpers must gracefully no-op / return zero values.
	if got := httpkit.WebhookPathValue(t.Context(), "route_key"); got != "" {
		t.Fatalf("WebhookPathValue outside webhook = %q, want empty", got)
	}
	httpkit.SetWebhookVerified(t.Context(), verifiedBinding{RouteKey: "ignored"})
	if got, ok := httpkit.WebhookVerified[verifiedBinding](t.Context()); ok || got != (verifiedBinding{}) {
		t.Fatalf("WebhookVerified outside webhook = (%+v, %v), want (zero, false)", got, ok)
	}

	var (
		rlRouteKey       string
		rlToken          string
		verifierRouteKey string
		verifierToken    string
		handlerRouteKey  string
		handlerToken     string
		handlerBinding   verifiedBinding
		handlerBindingOK bool
		handlerMarker    secondaryMarker
		handlerMarkerOK  bool
		missingFound     bool
	)

	rt := httpkit.NewRouter()
	rt.RegisterWebhook(
		httpkit.WebhookSpec{
			OperationID: "handleCarrierWebhook",
			Provider:    "carrier",
			Path:        "/webhooks/v1/inbound/{route_key}/{token}",
			RateLimitCheck: func(ctx context.Context, _ *http.Request) error {
				rlRouteKey = httpkit.WebhookPathValue(ctx, "route_key")
				rlToken = httpkit.WebhookPathValue(ctx, "token")
				return nil
			},
		},
		httpkit.SignatureVerifierFunc(func(r *http.Request, _ []byte) error {
			verifierRouteKey = httpkit.WebhookPathValue(r.Context(), "route_key")
			verifierToken = httpkit.WebhookPathValue(r.Context(), "token")
			httpkit.SetWebhookVerified(r.Context(), verifiedBinding{
				RouteKey: verifierRouteKey,
				TenantID: "tenant_42",
			})
			httpkit.SetWebhookVerified(r.Context(), secondaryMarker{Version: 2})
			return nil
		}),
		func(ctx context.Context, _ http.Header, _ []byte) error {
			handlerRouteKey = httpkit.WebhookPathValue(ctx, "route_key")
			handlerToken = httpkit.WebhookPathValue(ctx, "token")
			handlerBinding, handlerBindingOK = httpkit.WebhookVerified[verifiedBinding](ctx)
			handlerMarker, handlerMarkerOK = httpkit.WebhookVerified[secondaryMarker](ctx)
			_, missingFound = httpkit.WebhookVerified[string](ctx)
			return nil
		},
	)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/v1/inbound/rk_alpha/tok_beta", strings.NewReader(`{"ok":true}`))
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("carrier webhook status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	if rlRouteKey != "rk_alpha" || rlToken != "tok_beta" {
		t.Fatalf("RateLimitCheck path values = (%q, %q), want (rk_alpha, tok_beta)", rlRouteKey, rlToken)
	}
	if verifierRouteKey != "rk_alpha" || verifierToken != "tok_beta" {
		t.Fatalf("SignatureVerifier path values = (%q, %q), want (rk_alpha, tok_beta)", verifierRouteKey, verifierToken)
	}
	if handlerRouteKey != "rk_alpha" || handlerToken != "tok_beta" {
		t.Fatalf("WebhookHandler path values = (%q, %q), want (rk_alpha, tok_beta)", handlerRouteKey, handlerToken)
	}
	if !handlerBindingOK || handlerBinding != (verifiedBinding{RouteKey: "rk_alpha", TenantID: "tenant_42"}) {
		t.Fatalf("WebhookVerified[verifiedBinding] = (%+v, %v), want ({rk_alpha tenant_42}, true)", handlerBinding, handlerBindingOK)
	}
	if !handlerMarkerOK || handlerMarker.Version != 2 {
		t.Fatalf("WebhookVerified[secondaryMarker] = (%+v, %v), want ({2}, true)", handlerMarker, handlerMarkerOK)
	}
	if missingFound {
		t.Fatal("expected unset type lookup via WebhookVerified[string] to return false")
	}
}

func TestRegisterRedirectMaxBodyBytesEnforcesLimitAndReturns413(t *testing.T) {
	t.Parallel()

	rt := httpkit.NewRouter()
	rt.RegisterRedirect(
		httpkit.RedirectSpec{
			OperationID:  "postCallbackRawRead",
			Method:       http.MethodPost,
			Path:         "/auth/callback/raw",
			MaxBodyBytes: 32,
		},
		authctx.Public,
		func(_ context.Context, r *http.Request) (httpkit.RedirectResult, error) {
			if _, err := io.ReadAll(r.Body); err != nil {
				return httpkit.RedirectResult{}, err
			}
			return httpkit.RedirectResult{Location: "/app/done"}, nil
		},
	)
	rt.RegisterRedirect(
		httpkit.RedirectSpec{
			OperationID:  "postCallbackFormRead",
			Method:       http.MethodPost,
			Path:         "/auth/callback/form",
			MaxBodyBytes: 32,
		},
		authctx.Public,
		func(_ context.Context, r *http.Request) (httpkit.RedirectResult, error) {
			if err := r.ParseForm(); err != nil {
				return httpkit.RedirectResult{}, err
			}
			return httpkit.RedirectResult{Location: "/app/done"}, nil
		},
	)

	// Within limit succeeds with 303 See Other.
	okReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/auth/callback/form", strings.NewReader("code=abc123"))
	okReq.Header.Set(httpkit.HeaderContentType, httpkit.MediaTypeFormURLEncoded)
	okRec := httptest.NewRecorder()
	rt.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusSeeOther || okRec.Header().Get(httpkit.HeaderLocation) != "/app/done" {
		t.Fatalf("within-limit POST redirect = (%d, %q), want (303, /app/done)", okRec.Code, okRec.Header().Get(httpkit.HeaderLocation))
	}

	// Exceeding limit returns 413 Payload Too Large for both raw body reads and ParseForm.
	oversized := "code=" + strings.Repeat("a", 64)
	for _, target := range []string{"/auth/callback/raw", "/auth/callback/form"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(oversized))
		req.Header.Set(httpkit.HeaderContentType, httpkit.MediaTypeFormURLEncoded)
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized POST redirect %s status = %d, want 413; body=%s", target, rec.Code, rec.Body.String())
		}
		var pd httpkit.ProblemDetail
		if err := json.Unmarshal(rec.Body.Bytes(), &pd); err != nil || pd.Code != apperr.CodePayloadTooLarge {
			t.Fatalf("oversized POST redirect %s ProblemDetail = (%+v, %v), want code %q", target, pd, err, apperr.CodePayloadTooLarge)
		}
	}
}

func TestParseOrigin(t *testing.T) {
	t.Parallel()

	valid := []struct {
		raw  string
		want string
	}{
		{raw: "https://app.example.com", want: "https://app.example.com"},
		{raw: "  HTTPS://App.Example.COM:8443/  ", want: "https://app.example.com:8443"},
		{raw: "http://localhost:3000", want: "http://localhost:3000"},
		{raw: "http://[::1]:8080/", want: "http://[::1]:8080"},
	}
	for _, tc := range valid {
		got, err := httpkit.ParseOrigin(tc.raw)
		if err != nil {
			t.Errorf("ParseOrigin(%q) failed: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseOrigin(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"ftp://example.com",
		"https://",
		"https://:443",
		"https://user:pass@example.com",
		"https://example.com/path",
		"https://example.com?a=1",
		"https://example.com?",
		"https://example.com#frag",
		"not-a-url",
	}
	for _, raw := range invalid {
		if got, err := httpkit.ParseOrigin(raw); err == nil {
			t.Errorf("ParseOrigin(%q) = %q, want error", raw, got)
		}
	}
}
