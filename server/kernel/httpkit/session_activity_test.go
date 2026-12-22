package httpkit_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

type stubSessionActivityAuthenticator struct {
	authCalls   atomic.Int32
	recordCalls atomic.Int32
	outcome     httpkit.SessionActivityOutcome
	recordErr   error
	ac          authctx.AuthContext
}

type writeHeaderSnapshot struct {
	code         int
	setCookies   []string
	cacheControl []string
}

type spyFlushResponseWriter struct {
	header      http.Header
	snapshots   []writeHeaderSnapshot
	flushed     bool
	flushSawHdr bool
}

func (w *spyFlushResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *spyFlushResponseWriter) WriteHeader(code int) {
	w.snapshots = append(w.snapshots, writeHeaderSnapshot{
		code:         code,
		setCookies:   append([]string(nil), w.Header().Values(httpkit.HeaderSetCookie)...),
		cacheControl: append([]string(nil), w.Header().Values(httpkit.HeaderCacheControl)...),
	})
}

func (w *spyFlushResponseWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func (w *spyFlushResponseWriter) Flush() {
	w.flushed = true
	w.flushSawHdr = len(w.snapshots) > 0 && len(w.Header().Values(httpkit.HeaderSetCookie)) > 0
}

func (s *stubSessionActivityAuthenticator) Authenticate(r *http.Request) (httpkit.AuthResult, error) {
	s.authCalls.Add(1)
	if r.Header.Get(httpkit.HeaderCookie) == "" && r.Header.Get(httpkit.HeaderAuthorization) == "" {
		return httpkit.AuthResult{Context: authctx.AuthContext{Plane: authctx.PlaneAnonymous}}, nil
	}
	return httpkit.AuthResult{
		Context: s.ac,
		Activity: func(context.Context) (httpkit.SessionActivityOutcome, error) {
			s.recordCalls.Add(1)
			return s.outcome, s.recordErr
		},
	}, nil
}

func newCustomerActivityAuth(cookies []*http.Cookie, renewed bool, recErr error) *stubSessionActivityAuthenticator {
	return &stubSessionActivityAuthenticator{
		ac: authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			ActorID:        uuid.NewV7(),
			TenantID:       uuid.NewV7(),
			Permissions:    []authctx.Permission{"demo:read"},
		},
		outcome: httpkit.SessionActivityOutcome{
			Cookies: cookies,
			Renewed: renewed,
		},
		recordErr: recErr,
	}
}

func TestEdgeCORSAllowsSessionActivityHeader(t *testing.T) {
	t.Parallel()

	rt := httpkit.NewRouter()
	rt.RegisterRawHTTP(
		httpkit.RawRouteSpec{OperationID: "ping", Method: http.MethodGet, Path: "/v1/ping"},
		authctx.Public,
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
	)
	handler := httpkit.EdgeMiddleware(rt, httpkit.EdgeConfig{TrustedOrigins: []string{"https://app.example.com"}}, nil, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/v1/ping", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	allowHeaders := rec.Header().Get("Access-Control-Allow-Headers")
	if !hasHeaderToken(allowHeaders, httpkit.HeaderSessionActivity) {
		t.Fatalf("expected %s in Access-Control-Allow-Headers, got %q", httpkit.HeaderSessionActivity, allowHeaders)
	}
}

func TestSessionActivityRawHTTPFlushSemanticsAndGuards(t *testing.T) {
	t.Parallel()

	const cookieName = "__Host-sid"
	refreshedCookie := &http.Cookie{
		Name:     cookieName,
		Value:    "renewed_token",
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}

	t.Run("write_without_write_header_and_empty_200_and_once_guard", func(t *testing.T) {
		t.Parallel()

		authn := newCustomerActivityAuth([]*http.Cookie{refreshedCookie}, true, nil)
		rt := httpkit.NewRouter()
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "writeDirect", Method: http.MethodGet, Path: "/v1/write-direct"},
			"demo:read",
			func(w http.ResponseWriter, r *http.Request) {
				// Re-arming inside handler must be a no-op because the activity callback was popped off ctx.
				httpkit.ArmSessionActivity(r.Context())
				_, _ = w.Write([]byte("ok"))
			},
		)
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "emptyOK", Method: http.MethodGet, Path: "/v1/empty-ok"},
			"demo:read",
			func(http.ResponseWriter, *http.Request) {},
		)
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "flushDirect", Method: http.MethodGet, Path: "/v1/flush-direct"},
			"demo:read",
			func(w http.ResponseWriter, _ *http.Request) {
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			},
		)
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "earlyHints", Method: http.MethodGet, Path: "/v1/early-hints"},
			"demo:read",
			func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Add("Link", "</app.css>; rel=preload; as=style")
				w.WriteHeader(http.StatusEarlyHints)
				w.Header().Del("Link")
				w.WriteHeader(http.StatusOK)
			},
		)

		var logBuf bytes.Buffer
		logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
		handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, logger)

		for _, path := range []string{"/v1/write-direct", "/v1/empty-ok", "/v1/flush-direct"} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			req.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("%s status = %d, want 200", path, rec.Code)
			}
			cookies := rec.Result().Cookies()
			if len(cookies) != 1 || cookies[0].Name != cookieName || cookies[0].Value != "renewed_token" {
				t.Fatalf("%s cookies = %+v, want single refreshed cookie", path, cookies)
			}
			if got := rec.Header().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
				t.Fatalf("%s Cache-Control = %q, want %q", path, got, httpkit.CacheControlNoStore)
			}
		}
		if got := authn.recordCalls.Load(); got != 3 {
			t.Fatalf("activity calls = %d, want 3", got)
		}
		if !strings.Contains(logBuf.String(), `"session_renewed":true`) {
			t.Fatalf("expected session_renewed=true in WideEvent log, got: %s", logBuf.String())
		}

		// Verify 103 Early Hints does not commit cookies or invoke activity until final 200,
		// and Flush() before WriteHeader/Write commits 200 with cookies before flushing.
		spyHints := &spyFlushResponseWriter{}
		reqHints := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/early-hints", nil)
		reqHints.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
		handler.ServeHTTP(spyHints, reqHints)
		if len(spyHints.snapshots) != 2 ||
			spyHints.snapshots[0].code != http.StatusEarlyHints || len(spyHints.snapshots[0].setCookies) != 0 ||
			spyHints.snapshots[1].code != http.StatusOK || len(spyHints.snapshots[1].setCookies) != 1 {
			t.Fatalf("unexpected 103->200 header snapshots: %+v", spyHints.snapshots)
		}

		// Verify real net/http server round-trip with 103 Early Hints followed by 200 OK.
		ts := httptest.NewTestServer(t, handler)
		ts.Start()
		httpReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/v1/early-hints", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		httpReq.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
		resp, err := ts.Client().Do(httpReq)
		if err != nil {
			t.Fatalf("GET /v1/early-hints: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("real HTTP /v1/early-hints status = %d, want 200", resp.StatusCode)
		}
		if cookies := resp.Cookies(); len(cookies) != 1 || cookies[0].Name != cookieName || cookies[0].Value != "renewed_token" {
			t.Fatalf("real HTTP /v1/early-hints cookies = %+v, want renewed_token", cookies)
		}
		if got := resp.Header.Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
			t.Fatalf("real HTTP /v1/early-hints Cache-Control = %q, want %q", got, httpkit.CacheControlNoStore)
		}

		spyFlush := &spyFlushResponseWriter{}
		reqFlush := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/flush-direct", nil)
		reqFlush.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
		handler.ServeHTTP(spyFlush, reqFlush)
		if !spyFlush.flushed || !spyFlush.flushSawHdr || len(spyFlush.snapshots) != 1 || spyFlush.snapshots[0].code != http.StatusOK {
			t.Fatalf("unexpected Flush-before-WriteHeader behavior: flushed=%v flushSawHdr=%v snapshots=%+v", spyFlush.flushed, spyFlush.flushSawHdr, spyFlush.snapshots)
		}
		if got := authn.recordCalls.Load(); got != 6 {
			t.Fatalf("activity calls after spy and real HTTP checks = %d, want 6", got)
		}
	})

	t.Run("status_code_gating_and_panic_suppression", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name      string
			status    int
			wantFlush bool
		}{
			{name: "ok_200", status: http.StatusOK, wantFlush: true},
			{name: "no_content_204", status: http.StatusNoContent, wantFlush: true},
			{name: "redirect_302", status: http.StatusFound, wantFlush: true},
			{name: "bad_request_400", status: http.StatusBadRequest, wantFlush: true},
			{name: "not_found_404", status: http.StatusNotFound, wantFlush: true},
			{name: "unprocessable_422", status: http.StatusUnprocessableEntity, wantFlush: true},
			{name: "rate_limited_429", status: http.StatusTooManyRequests, wantFlush: true},
			{name: "unauthorized_401", status: http.StatusUnauthorized, wantFlush: false},
			{name: "forbidden_403", status: http.StatusForbidden, wantFlush: false},
			{name: "internal_500", status: http.StatusInternalServerError, wantFlush: false},
			{name: "unavailable_503", status: http.StatusServiceUnavailable, wantFlush: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				authn := newCustomerActivityAuth([]*http.Cookie{refreshedCookie}, true, nil)
				rt := httpkit.NewRouter()
				rt.RegisterRawHTTP(
					httpkit.RawRouteSpec{OperationID: tc.name, Method: http.MethodGet, Path: "/v1/status"},
					"demo:read",
					func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(tc.status)
					},
				)
				handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, nil)

				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/status", nil)
				req.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				if rec.Code != tc.status {
					t.Fatalf("status = %d, want %d", rec.Code, tc.status)
				}
				gotCookies := len(rec.Result().Cookies())
				if tc.wantFlush {
					if gotCookies != 1 {
						t.Fatalf("status %d: expected 1 refreshed cookie, got %d", tc.status, gotCookies)
					}
					if got := authn.recordCalls.Load(); got != 1 {
						t.Fatalf("status %d: activity calls = %d, want 1", tc.status, got)
					}
				} else {
					if gotCookies != 0 {
						t.Fatalf("status %d: expected 0 cookies, got %d", tc.status, gotCookies)
					}
					if got := authn.recordCalls.Load(); got != 0 {
						t.Fatalf("status %d: activity callback must not run on ineligible response, got %d calls", tc.status, got)
					}
				}
			})
		}

		// Recovered panic (500) must neither invoke activity callback nor emit cookies.
		panicAuth := newCustomerActivityAuth([]*http.Cookie{refreshedCookie}, true, nil)
		panicRT := httpkit.NewRouter()
		panicRT.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "panicRoute", Method: http.MethodGet, Path: "/v1/panic"},
			"demo:read",
			func(http.ResponseWriter, *http.Request) { panic("boom") },
		)
		panicHandler := httpkit.EdgeMiddleware(panicRT, httpkit.DefaultEdgeConfig(), panicAuth, nil)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/panic", nil)
		req.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
		rec := httptest.NewRecorder()
		panicHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError || len(rec.Result().Cookies()) != 0 || panicAuth.recordCalls.Load() != 0 {
			t.Fatalf("panic status=%d cookies=%v recordCalls=%d, want 500, zero cookies, zero activity calls", rec.Code, rec.Result().Cookies(), panicAuth.recordCalls.Load())
		}
	})

	t.Run("cache_control_public_and_no_store_merging", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name            string
			initialCC       []string
			wantCookieCount int
			wantCC          string
		}{
			{
				name:            "public_suppresses_cookie",
				initialCC:       []string{"public, max-age=3600"},
				wantCookieCount: 0,
				wantCC:          "public, max-age=3600",
			},
			{
				name:            "public_uppercase_multi_header_suppresses_cookie",
				initialCC:       []string{"max-age=60", "PUBLIC"},
				wantCookieCount: 0,
				wantCC:          "max-age=60",
			},
			{
				name:            "private_appends_no_store",
				initialCC:       []string{"private, max-age=60"},
				wantCookieCount: 1,
				wantCC:          "private, max-age=60, no-store",
			},
			{
				name:            "existing_no_store_not_duplicated",
				initialCC:       []string{"no-cache, no-store, must-revalidate"},
				wantCookieCount: 1,
				wantCC:          "no-cache, no-store, must-revalidate",
			},
			{
				name:            "prefix_collision_public_token_does_not_suppress",
				initialCC:       []string{"public-custom, my-no-store"},
				wantCookieCount: 1,
				wantCC:          "public-custom, my-no-store, no-store",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				authn := newCustomerActivityAuth([]*http.Cookie{refreshedCookie}, true, nil)
				rt := httpkit.NewRouter()
				rt.RegisterRawHTTP(
					httpkit.RawRouteSpec{OperationID: tc.name, Method: http.MethodGet, Path: "/v1/cc"},
					"demo:read",
					func(w http.ResponseWriter, _ *http.Request) {
						for _, val := range tc.initialCC {
							w.Header().Add(httpkit.HeaderCacheControl, val)
						}
						w.WriteHeader(http.StatusOK)
					},
				)
				handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, nil)

				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/cc", nil)
				req.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				if len(rec.Result().Cookies()) != tc.wantCookieCount {
					t.Fatalf("cookies len = %d, want %d", len(rec.Result().Cookies()), tc.wantCookieCount)
				}
				if gotCalls := int(authn.recordCalls.Load()); gotCalls != tc.wantCookieCount {
					t.Fatalf("activity calls = %d, want %d", gotCalls, tc.wantCookieCount)
				}
				if got := rec.Header().Get(httpkit.HeaderCacheControl); got != tc.wantCC {
					t.Fatalf("Cache-Control = %q, want %q", got, tc.wantCC)
				}
			})
		}
	})

	t.Run("does_not_clobber_same_name_set_cookie", func(t *testing.T) {
		t.Parallel()

		authn := newCustomerActivityAuth([]*http.Cookie{refreshedCookie}, true, nil)
		rt := httpkit.NewRouter()
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "clearCookie", Method: http.MethodPost, Path: "/v1/clear"},
			"demo:read",
			func(w http.ResponseWriter, _ *http.Request) {
				http.SetCookie(w, &http.Cookie{
					Name:     cookieName,
					Value:    "",
					Path:     "/",
					MaxAge:   -1,
					HttpOnly: true,
					Secure:   true,
					SameSite: http.SameSiteLaxMode,
				})
				w.WriteHeader(http.StatusOK)
			},
		)
		handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, nil)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/clear", nil)
		req.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		cookies := rec.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Name != cookieName || cookies[0].Value != "" || cookies[0].MaxAge != -1 {
			t.Fatalf("handler Set-Cookie was clobbered: got %+v", cookies)
		}
		if got := rec.Header().Get(httpkit.HeaderCacheControl); got != "" {
			t.Fatalf("expected no extra Cache-Control when no staged cookie was written, got %q", got)
		}
	})

	t.Run("touch_without_renewal_omits_wide_event_flag_and_cookies", func(t *testing.T) {
		t.Parallel()

		authn := newCustomerActivityAuth(nil, false, nil)
		rt := httpkit.NewRouter()
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "touchOnly", Method: http.MethodGet, Path: "/v1/touch"},
			"demo:read",
			func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
		)
		var logBuf bytes.Buffer
		logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
		handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, logger)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/touch", nil)
		req.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || authn.recordCalls.Load() != 1 {
			t.Fatalf("status=%d calls=%d, want 200 and 1", rec.Code, authn.recordCalls.Load())
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Fatalf("expected 0 cookies when not renewed, got %+v", rec.Result().Cookies())
		}
		if strings.Contains(logBuf.String(), "session_renewed") {
			t.Fatalf("did not expect session_renewed in WideEvent log when Renewed=false: %s", logBuf.String())
		}
	})

	t.Run("discard_after_arm_prevents_commit_even_on_200", func(t *testing.T) {
		t.Parallel()

		authn := newCustomerActivityAuth([]*http.Cookie{refreshedCookie}, true, nil)
		rt := httpkit.NewRouter()
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "disarmPostArm", Method: http.MethodGet, Path: "/v1/disarm"},
			"demo:read",
			func(w http.ResponseWriter, r *http.Request) {
				// RegisterRawHTTP already called ArmSessionActivity; calling DiscardSessionActivity must disarm it.
				httpkit.DiscardSessionActivity(r.Context())
				w.WriteHeader(http.StatusOK)
			},
		)
		handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, nil)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/disarm", nil)
		req.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || authn.recordCalls.Load() != 0 || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("disarm status=%d calls=%d cookies=%v, want 200, 0, 0", rec.Code, authn.recordCalls.Load(), rec.Result().Cookies())
		}
	})

	t.Run("recorder_error_is_best_effort", func(t *testing.T) {
		t.Parallel()

		authn := newCustomerActivityAuth([]*http.Cookie{refreshedCookie}, true, errors.New("transient store failure"))
		rt := httpkit.NewRouter()
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "bestEffort", Method: http.MethodGet, Path: "/v1/ok"},
			"demo:read",
			func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
		)
		var logBuf bytes.Buffer
		logger := telemetry.NewLogger(&logBuf, slog.LevelWarn)
		handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, logger)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/ok", nil)
		req.Header.Set(httpkit.HeaderCookie, cookieName+"=orig")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 despite recorder error", rec.Code)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Fatalf("expected 0 cookies on recorder error, got %+v", rec.Result().Cookies())
		}
		if !strings.Contains(logBuf.String(), "session_activity_record_failed") {
			t.Fatalf("expected warning log on recorder failure, got: %s", logBuf.String())
		}
	})
}

func TestSessionActivityOptOutsAndIsolation(t *testing.T) {
	t.Parallel()

	refreshedCookie := &http.Cookie{
		Name:     "__Host-sid",
		Value:    "renewed",
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}

	t.Run("passive_header_and_route_exclusions_and_denied_requests", func(t *testing.T) {
		t.Parallel()

		authn := newCustomerActivityAuth([]*http.Cookie{refreshedCookie}, true, nil)
		rt := httpkit.NewRouter()
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "normal", Method: http.MethodGet, Path: "/v1/normal"},
			"demo:read",
			func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
		)
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "skipRoute", Method: http.MethodGet, Path: "/v1/skip", SkipSessionRenewal: true},
			"demo:read",
			func(w http.ResponseWriter, r *http.Request) {
				// Even if a handler calls ArmSessionActivity explicitly, skipped routes drop the callback first.
				httpkit.ArmSessionActivity(r.Context())
				w.WriteHeader(http.StatusOK)
			},
		)
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "forbiddenRoute", Method: http.MethodGet, Path: "/v1/forbidden"},
			"demo:admin",
			func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
		)
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "publicRoute", Method: http.MethodGet, Path: "/v1/public"},
			authctx.Public,
			func(w http.ResponseWriter, r *http.Request) {
				httpkit.ArmSessionActivity(r.Context())
				w.WriteHeader(http.StatusOK)
			},
		)
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "skipCookieAsset", Method: http.MethodGet, Path: "/v1/asset", SkipCookieAuth: true, PublicCacheable: true},
			authctx.Public,
			func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
		)
		rt.RegisterRedirect(
			httpkit.RedirectSpec{OperationID: "redir", Method: http.MethodGet, Path: "/v1/redir"},
			"demo:read",
			func(ctx context.Context, _ *http.Request) (httpkit.RedirectResult, error) {
				httpkit.ArmSessionActivity(ctx)
				return httpkit.RedirectResult{Location: "/done"}, nil
			},
		)

		handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, nil)

		cases := []struct {
			name       string
			path       string
			headers    map[string][]string
			wantStatus int
		}{
			{
				name:       "passive_header_exact",
				path:       "/v1/normal",
				headers:    map[string][]string{httpkit.HeaderCookie: {"__Host-sid=orig"}, httpkit.HeaderSessionActivity: {"passive"}},
				wantStatus: http.StatusOK,
			},
			{
				name:       "passive_header_mixed_case_whitespace",
				path:       "/v1/normal",
				headers:    map[string][]string{httpkit.HeaderCookie: {"__Host-sid=orig"}, httpkit.HeaderSessionActivity: {"  PaSsIvE  "}},
				wantStatus: http.StatusOK,
			},
			{
				name:       "passive_header_multi_value",
				path:       "/v1/normal",
				headers:    map[string][]string{httpkit.HeaderCookie: {"__Host-sid=orig"}, httpkit.HeaderSessionActivity: {"active", "passive"}},
				wantStatus: http.StatusOK,
			},
			{
				name:       "passive_header_comma_folded",
				path:       "/v1/normal",
				headers:    map[string][]string{httpkit.HeaderCookie: {"__Host-sid=orig"}, httpkit.HeaderSessionActivity: {"active, passive"}},
				wantStatus: http.StatusOK,
			},
			{
				name:       "skip_session_renewal_route",
				path:       "/v1/skip",
				headers:    map[string][]string{httpkit.HeaderCookie: {"__Host-sid=orig"}},
				wantStatus: http.StatusOK,
			},
			{
				name:       "unauthorized_request",
				path:       "/v1/normal",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "forbidden_request",
				path:       "/v1/forbidden",
				headers:    map[string][]string{httpkit.HeaderCookie: {"__Host-sid=orig"}},
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "public_route_with_cookie",
				path:       "/v1/public",
				headers:    map[string][]string{httpkit.HeaderCookie: {"__Host-sid=orig"}},
				wantStatus: http.StatusOK,
			},
			{
				name:       "skip_cookie_public_cacheable_with_bearer",
				path:       "/v1/asset",
				headers:    map[string][]string{httpkit.HeaderAuthorization: {"Bearer pat_tok"}},
				wantStatus: http.StatusOK,
			},
			{
				name:       "redirect_route",
				path:       "/v1/redir",
				headers:    map[string][]string{httpkit.HeaderCookie: {"__Host-sid=orig"}},
				wantStatus: http.StatusFound,
			},
		}

		for _, tc := range cases {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			for k, vals := range tc.headers {
				for _, v := range vals {
					req.Header.Add(k, v)
				}
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s status = %d, want %d", tc.name, rec.Code, tc.wantStatus)
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Fatalf("%s emitted unexpected Set-Cookie: %+v", tc.name, rec.Result().Cookies())
			}
		}

		if got := authn.recordCalls.Load(); got != 0 {
			t.Fatalf("expected 0 RecordActivity calls across all excluded cases, got %d", got)
		}
	})

	t.Run("webhook_skips_cookie_auth_discards_activity_and_never_emits_set_cookie", func(t *testing.T) {
		t.Parallel()

		authn := newCustomerActivityAuth([]*http.Cookie{refreshedCookie}, true, nil)
		rt := httpkit.NewRouter()
		var handlerCalls atomic.Int32
		var observedCookieHeader string
		rt.RegisterWebhook(
			httpkit.WebhookSpec{
				OperationID: "handleDemoWebhook",
				Provider:    "demo",
				Path:        "/webhooks/demo",
			},
			httpkit.SignatureVerifierFunc(func(*http.Request, []byte) error { return nil }),
			func(ctx context.Context, headers http.Header, _ []byte) error {
				handlerCalls.Add(1)
				observedCookieHeader = headers.Get(httpkit.HeaderCookie)
				// Calling ArmSessionActivity inside a webhook handler must be a guaranteed no-op.
				httpkit.ArmSessionActivity(ctx)
				return nil
			},
		)

		handler := httpkit.EdgeMiddleware(rt, httpkit.DefaultEdgeConfig(), authn, nil)

		// 1. Webhook carrying a browser session Cookie must skip Authenticator entirely.
		cookieReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/demo", strings.NewReader(`{"event":"ping"}`))
		cookieReq.Header.Set(httpkit.HeaderCookie, "__Host-sid=raw_browser_session_token")
		cookieRec := httptest.NewRecorder()
		handler.ServeHTTP(cookieRec, cookieReq)

		if cookieRec.Code != http.StatusOK {
			t.Fatalf("webhook cookie request status = %d, want 200; body=%s", cookieRec.Code, cookieRec.Body.String())
		}
		if got := authn.authCalls.Load(); got != 0 {
			t.Fatalf("webhook cookie request must bypass Authenticator completely, got %d Authenticate calls", got)
		}
		if got := authn.recordCalls.Load(); got != 0 {
			t.Fatalf("webhook cookie request must never run session activity, got %d calls", got)
		}
		if observedCookieHeader != "" {
			t.Fatalf("webhook handler observed unscrubbed Cookie header %q", observedCookieHeader)
		}
		if len(cookieRec.Result().Cookies()) != 0 {
			t.Fatalf("webhook cookie request emitted unexpected Set-Cookie: %+v", cookieRec.Result().Cookies())
		}

		// 2. Webhook carrying both Cookie and explicit Bearer must still discard any Activity callback and emit no Set-Cookie.
		bearerReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/demo", strings.NewReader(`{"event":"ping"}`))
		bearerReq.Header.Set(httpkit.HeaderCookie, "__Host-sid=raw_browser_session_token")
		bearerReq.Header.Set(httpkit.HeaderAuthorization, "Bearer pat_tok")
		bearerRec := httptest.NewRecorder()
		handler.ServeHTTP(bearerRec, bearerReq)

		if bearerRec.Code != http.StatusOK {
			t.Fatalf("webhook bearer request status = %d, want 200; body=%s", bearerRec.Code, bearerRec.Body.String())
		}
		if got := authn.recordCalls.Load(); got != 0 {
			t.Fatalf("webhook bearer request must never invoke session activity, got %d calls", got)
		}
		if len(bearerRec.Result().Cookies()) != 0 {
			t.Fatalf("webhook bearer request emitted unexpected Set-Cookie: %+v", bearerRec.Result().Cookies())
		}
		if got := handlerCalls.Load(); got != 2 {
			t.Fatalf("webhook handler calls = %d, want 2", got)
		}
	})

	t.Run("internal_edge_middleware_never_records_session_activity", func(t *testing.T) {
		t.Parallel()

		internalHandler := httpkit.InternalEdgeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpkit.ArmSessionActivity(r.Context())
			w.WriteHeader(http.StatusOK)
		}), nil)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/memoh.iam.authz.v1.AccessService/ResolveAccess", nil)
		req.Header.Set(httpkit.HeaderCookie, "__Host-sid=orig")
		rec := httptest.NewRecorder()
		internalHandler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("InternalEdgeMiddleware status=%d cookies=%v, want 200 and zero cookies", rec.Code, rec.Result().Cookies())
		}
	})

	t.Run("skip_session_renewal_on_public_raw_route_panics", func(t *testing.T) {
		t.Parallel()

		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic when registering SkipSessionRenewal on authctx.Public route")
			}
		}()
		rt := httpkit.NewRouter()
		rt.RegisterRawHTTP(
			httpkit.RawRouteSpec{OperationID: "badSkip", Method: http.MethodGet, Path: "/v1/bad", SkipSessionRenewal: true},
			authctx.Public,
			func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
		)
	})
}
