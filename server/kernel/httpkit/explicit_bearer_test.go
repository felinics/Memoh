package httpkit_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestExplicitBearerAndMiddleware(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		headers     []string
		wantToken   string
		wantPresent bool
	}{
		{name: "absent", wantToken: "", wantPresent: false},
		{name: "non_bearer_scheme", headers: []string{"Basic dXNlcjpwYXNz"}, wantToken: "", wantPresent: false},
		{name: "valid_bearer", headers: []string{"Bearer tok_123"}, wantToken: "tok_123", wantPresent: true},
		{name: "case_insensitive_bearer", headers: []string{"bearer   tok_abc  "}, wantToken: "tok_abc", wantPresent: true},
		{name: "empty_bearer", headers: []string{"Bearer"}, wantToken: "", wantPresent: true},
		{name: "extra_tokens_rejected_as_explicit", headers: []string{"Bearer a b"}, wantToken: "", wantPresent: true},
		{name: "duplicate_auth_headers_explicit", headers: []string{"Bearer a", "Bearer b"}, wantToken: "", wantPresent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
			for _, h := range tc.headers {
				req.Header.Add(httpkit.HeaderAuthorization, h)
			}
			gotToken, gotPresent := httpkit.ExplicitBearer(req)
			if gotToken != tc.wantToken || gotPresent != tc.wantPresent {
				t.Fatalf("ExplicitBearer = (%q, %v), want (%q, %v)", gotToken, gotPresent, tc.wantToken, tc.wantPresent)
			}

			var observed bool
			handler := httpkit.WithExplicitBearer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				observed = httpkit.HasExplicitBearer(r.Context())
				w.WriteHeader(http.StatusOK)
			}))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if observed != tc.wantPresent {
				t.Fatalf("HasExplicitBearer = %v, want %v", observed, tc.wantPresent)
			}
		})
	}
}
