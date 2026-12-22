package httpkit_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestParseActOnBehalfOfHeaderRejectsControlAndFormatRunes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		value string
	}{
		{name: "nul_control", value: "lark:ou_1\x00bad"},
		{name: "del_control", value: "lark:ou_1\x7fbad"},
		{name: "c1_control", value: "lark:ou_1\u0085bad"},
		{name: "rtl_override", value: "lark:ou_\u202Egnp.exe"},
		{name: "ltr_override", value: "lark:ou_\u202Dadmin"},
		{name: "rtl_isolate", value: "lark:ou_\u2067admin\u2069"},
		{name: "zero_width_space_joiner", value: "lark:ou\u200D_admin"},
		{name: "zero_width_non_joiner", value: "lark:ou\u200C_admin"},
		{name: "rtl_mark", value: "lark:ou_\u200Fadmin"},
		{name: "byte_order_mark", value: "\uFEFFlark:ou_admin"},
		{name: "soft_hyphen", value: "lark:ou\u00AD_admin"},
		{name: "line_separator", value: "lark:ou_1\u2028admin"},
		{name: "paragraph_separator", value: "lark:ou_1\u2029admin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/staff", nil)
			req.Header.Set(httpkit.HeaderActOnBehalfOf, tc.value)
			got, err := httpkit.ParseActOnBehalfOfHeader(req)
			if got != "" {
				t.Fatalf("ParseActOnBehalfOfHeader(%q) returned value %q, want empty", tc.value, got)
			}
			_ = apperrtest.RequireCode(t, err, httpkit.CodeInvalidActOnBehalfOfHeader)
			_ = apperrtest.RequireViolation(t, err, httpkit.HeaderActOnBehalfOf, apperr.ViolationInvalidCharacters)
		})
	}
}

func TestParseActOnBehalfOfHeaderAcceptsPrintableUnicode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		value string
		want  string
	}{
		{name: "ascii", value: "lark:ou_operator_1", want: "lark:ou_operator_1"},
		{name: "trimmed", value: "  telegram:42  ", want: "telegram:42"},
		{name: "latin_accent", value: "lark:op\u00e9rateur", want: "lark:op\u00e9rateur"},
		{name: "email", value: "ops@example.com", want: "ops@example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/staff", nil)
			req.Header.Set(httpkit.HeaderActOnBehalfOf, tc.value)
			got, err := httpkit.ParseActOnBehalfOfHeader(req)
			if err != nil {
				t.Fatalf("ParseActOnBehalfOfHeader(%q) error = %v", tc.value, err)
			}
			if got != tc.want {
				t.Fatalf("ParseActOnBehalfOfHeader(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func TestWithRequestMetaProjectsClientMeta(t *testing.T) {
	t.Parallel()

	ctx := httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{
		RequestID: "req_123",
		ClientIP:  "203.0.113.42",
		UserAgent: "Browser/1.0",
	})
	want := authctx.ClientMeta{ClientIP: "203.0.113.42", UserAgent: "Browser/1.0"}
	if got := authctx.ClientMetaFromContext(ctx); got != want {
		t.Fatalf("ClientMetaFromContext() = %+v, want %+v", got, want)
	}

	emptyCtx := httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{RequestID: "req_empty"})
	if got := authctx.ClientMetaFromContext(emptyCtx); got != (authctx.ClientMeta{}) {
		t.Fatalf("WithRequestMeta without client fields attached %+v, want zero", got)
	}

	clearedCtx := httpkit.WithRequestMeta(ctx, httpkit.RequestMeta{RequestID: "req_cleared"})
	if got := authctx.ClientMetaFromContext(clearedCtx); got != (authctx.ClientMeta{}) {
		t.Fatalf("WithRequestMeta with empty client fields kept stale ClientMeta %+v, want zero", got)
	}
}

func TestEdgeMiddlewareProjectsClientMetaAndInternalEdgeDoesNotLeak(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)

	var edgeMeta httpkit.RequestMeta
	var edgeClient authctx.ClientMeta
	edgeCfg := httpkit.DefaultEdgeConfig()
	edgeCfg.TrustedProxyCIDRs = []string{"10.0.0.0/8"}
	edgeHandler := httpkit.EdgeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		edgeMeta = httpkit.RequestMetaFromContext(r.Context())
		edgeClient = authctx.ClientMetaFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}), edgeCfg, nil, logger)

	edgeReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.test/v1/account", nil)
	edgeReq.RemoteAddr = "10.1.2.3:54321"
	edgeReq.Header.Set(httpkit.HeaderForwardedFor, "198.51.100.77, 10.1.2.4")
	edgeReq.Header.Set(httpkit.HeaderUserAgent, "EdgeClient/2.0")
	edgeHandler.ServeHTTP(httptest.NewRecorder(), edgeReq)

	if edgeMeta.ClientIP != "198.51.100.77" || edgeMeta.UserAgent != "EdgeClient/2.0" {
		t.Fatalf("edge RequestMeta = %+v, want ip=198.51.100.77 ua=EdgeClient/2.0", edgeMeta)
	}
	wantClient := authctx.ClientMeta{ClientIP: "198.51.100.77", UserAgent: "EdgeClient/2.0"}
	if edgeClient != wantClient {
		t.Fatalf("edge ClientMeta = %+v, want %+v", edgeClient, wantClient)
	}

	var internalMeta httpkit.RequestMeta
	var internalClient authctx.ClientMeta
	internalHandler := httpkit.InternalEdgeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalMeta = httpkit.RequestMetaFromContext(r.Context())
		internalClient = authctx.ClientMetaFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}), logger)

	preSeededCtx := authctx.WithClientMeta(t.Context(), authctx.ClientMeta{
		ClientIP:  "198.51.100.77",
		UserAgent: "PreExistingClient/1.0",
	})
	internalReq := httptest.NewRequestWithContext(preSeededCtx, http.MethodPost, "http://127.0.0.1:19090/internal.v1.Svc/Call", nil)
	internalReq.RemoteAddr = "10.9.8.7:41234"
	internalReq.Header.Set(httpkit.HeaderUserAgent, "Go-http-client/2.0")
	internalHandler.ServeHTTP(httptest.NewRecorder(), internalReq)

	if internalMeta.ClientIP != "10.9.8.7" || internalMeta.UserAgent != "Go-http-client/2.0" {
		t.Fatalf("internal RequestMeta = %+v, want peer ip and ua recorded in RequestMeta", internalMeta)
	}
	if internalClient != (authctx.ClientMeta{}) {
		t.Fatalf("InternalEdgeMiddleware leaked internal or pre-existing ClientMeta: %+v", internalClient)
	}
}

func TestEdgeMiddlewareTruncatesMultiByteHeadersSafely(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	var gotMeta httpkit.RequestMeta
	var gotClient authctx.ClientMeta
	handler := httpkit.EdgeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMeta = httpkit.RequestMetaFromContext(r.Context())
		gotClient = authctx.ClientMetaFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}), httpkit.DefaultEdgeConfig(), nil, logger)

	// 255 ASCII bytes + 3-byte UTF-8 rune ("中") exceeds 256 bytes and must truncate at 255 bytes cleanly.
	longUA := strings.Repeat("u", 255) + "中文"
	// 254 ASCII bytes + 4-byte UTF-8 rune ("🚀") exceeds 256 bytes and must truncate at 254 bytes cleanly.
	longAL := strings.Repeat("a", 254) + "🚀-US"

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.test/v1/ping", nil)
	req.RemoteAddr = "203.0.113.10:12345"
	req.Header.Set(httpkit.HeaderUserAgent, longUA)
	req.Header.Set(httpkit.HeaderAcceptLanguage, longAL)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if gotMeta.UserAgent != strings.Repeat("u", 255) || !utf8.ValidString(gotMeta.UserAgent) || len(gotMeta.UserAgent) > 256 {
		t.Fatalf("UserAgent = %q (len=%d, valid=%v), want 255 ASCII bytes", gotMeta.UserAgent, len(gotMeta.UserAgent), utf8.ValidString(gotMeta.UserAgent))
	}
	if gotClient.UserAgent != gotMeta.UserAgent {
		t.Fatalf("ClientMeta.UserAgent = %q, want %q", gotClient.UserAgent, gotMeta.UserAgent)
	}
	if gotMeta.AcceptLanguage != strings.Repeat("a", 254) || !utf8.ValidString(gotMeta.AcceptLanguage) || len(gotMeta.AcceptLanguage) > 256 {
		t.Fatalf("AcceptLanguage = %q (len=%d, valid=%v), want 254 ASCII bytes", gotMeta.AcceptLanguage, len(gotMeta.AcceptLanguage), utf8.ValidString(gotMeta.AcceptLanguage))
	}
}
