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

func TestRegisterCeremonyCookiesConnectProcedureIsolation(t *testing.T) {
	t.Parallel()
	router := httpkit.NewRouter()
	const (
		procAllowed = "/example.v1.Service/GetContext"
		procOther   = "/example.v1.Service/Other"
	)
	var seenAllowed, seenOther string
	var seenAllowedOK, seenOtherOK bool
	router.MountConnectProcedures("/example.v1.Service/", []string{procAllowed, procOther}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Error("raw Cookie header reached ConnectRPC handler")
		}
		if _, ok := httpkit.CeremonyCookie(r.Context(), "session"); ok {
			t.Error("non-allowlisted session cookie leaked into ceremony context")
		}
		v, ok := httpkit.CeremonyCookie(r.Context(), "ticket")
		if r.URL.Path == procAllowed {
			seenAllowed, seenAllowedOK = v, ok
		} else {
			seenOther, seenOtherOK = v, ok
		}
		w.WriteHeader(http.StatusOK)
	}))
	router.RegisterCeremonyCookies(http.MethodPost, procAllowed, "ticket")

	edge := httpkit.EdgeMiddleware(router, httpkit.DefaultEdgeConfig(), nil, nil)
	send := func(path, cookieHeader string) int {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost"+path, nil)
		req.Header.Set("Cookie", cookieHeader)
		rec := httptest.NewRecorder()
		edge.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := send(procAllowed, "session=secret; ticket=valid-123"); code != http.StatusOK || !seenAllowedOK || seenAllowed != "valid-123" {
		t.Fatalf("allowed procedure: code=%d ok=%t val=%q", code, seenAllowedOK, seenAllowed)
	}
	if code := send(procOther, "session=secret; ticket=valid-123"); code != http.StatusOK || seenOtherOK || seenOther != "" {
		t.Fatalf("sibling procedure leaked ceremony cookie: code=%d ok=%t val=%q", code, seenOtherOK, seenOther)
	}
	// Duplicate cookie names must be ignored rather than binding ambiguously.
	seenAllowed, seenAllowedOK = "", false
	if code := send(procAllowed, "ticket=one; ticket=two"); code != http.StatusOK || seenAllowedOK {
		t.Fatalf("duplicate ceremony cookie was accepted: code=%d ok=%t val=%q", code, seenAllowedOK, seenAllowed)
	}
}

func TestRegisterCeremonyCookiesRejectsNonExactPath(t *testing.T) {
	t.Parallel()
	router := httpkit.NewRouter()
	for _, bad := range []string{"", "no-slash", "/prefix/", "/items/{id}"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("expected panic for invalid path %q", bad)
				}
			}()
			router.RegisterCeremonyCookies(http.MethodPost, bad, "ticket")
		}()
	}
}
