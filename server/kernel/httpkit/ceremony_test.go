package httpkit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestCrossSiteRedirectCeremonyIsolation(t *testing.T) {
	t.Parallel()
	router := httpkit.NewRouter()
	calls := 0
	router.RegisterRedirect(httpkit.RedirectSpec{Method: http.MethodPost, Path: "/finish", AllowCrossSitePost: true, CeremonyCookies: []string{"binding"}}, authctx.Public,
		func(ctx context.Context, r *http.Request) (httpkit.RedirectResult, error) {
			calls++
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Fatal("raw credential headers reached redirect handler")
			}
			if v, ok := httpkit.CeremonyCookie(ctx, "binding"); !ok || v != "proof" {
				t.Fatalf("ceremony cookie = %q, %t", v, ok)
			}
			if _, ok := httpkit.CeremonyCookie(ctx, "session"); ok {
				t.Fatal("session cookie escaped ceremony allowlist")
			}
			return httpkit.RedirectResult{Location: "/ok", Cookies: []*http.Cookie{{Name: "new_binding", Value: "proof", Secure: true, HttpOnly: true, SameSite: http.SameSiteNoneMode}}}, nil //nolint:gosec // Test verifies cross-site ceremony preserves Secure+HttpOnly+SameSite=None.
		})
	router.RegisterRawHTTP(httpkit.RawRouteSpec{Method: http.MethodPost, Path: "/other"}, authctx.Public, func(w http.ResponseWriter, r *http.Request) {
		if _, ok := httpkit.CeremonyCookie(r.Context(), "binding"); ok {
			t.Fatal("ceremony cookie escaped its route")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if got := router.CrossSitePostPatterns(); !slices.Equal(got, []string{"POST /finish"}) {
		t.Fatalf("bypass patterns = %v", got)
	}
	edge := httpkit.EdgeMiddleware(router, httpkit.DefaultEdgeConfig(), nil, nil)
	request := func(method, path, site string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, "http://localhost"+path, nil)
		req.Header.Set("Cookie", "session=private; binding=proof")
		req.Header.Set("Authorization", "Bearer private")
		req.Header.Set("Sec-Fetch-Site", site)
		rec := httptest.NewRecorder()
		edge.ServeHTTP(rec, req)
		return rec
	}
	res := request(http.MethodPost, "/finish", "cross-site").Result()
	defer func() { _ = res.Body.Close() }()
	cookies := res.Cookies()
	if res.StatusCode != http.StatusSeeOther || len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteNoneMode {
		t.Fatalf("callback response failed to preserve Secure SameSite=None: status=%d", res.StatusCode)
	}
	for _, path := range []string{"/other", "/finish/", "/finish/extra"} {
		if got := request(http.MethodPost, path, "cross-site").Code; got != http.StatusForbidden {
			t.Errorf("cross-site POST %s: status=%d", path, got)
		}
	}
	if got := request(http.MethodPost, "/other", "same-origin").Code; got != http.StatusNoContent || calls != 1 {
		t.Fatalf("unrelated route status=%d, callback calls=%d", got, calls)
	}
}
