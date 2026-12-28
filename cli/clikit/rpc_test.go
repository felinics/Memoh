package clikit_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
)

type originTransport func(*http.Request) (*http.Response, error)

func (f originTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRPCBindsCredentialsToIDNAHost(t *testing.T) {
	t.Parallel()
	const base = "https://" + dottedHost
	const alternate = "https://" + plainHost
	var calls int
	transport := originTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Hostname() != dottedASCII || req.Header.Get("Authorization") != "Bearer test-only" {
			t.Error("credentials sent outside the configured IDNA origin")
		}
		resp := &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody, Request: req}
		if req.URL.Path == "/redirect" {
			resp.StatusCode = http.StatusTemporaryRedirect
			resp.Header.Set("Location", alternate+"/other")
		}
		return resp, nil
	})
	rpc, err := clikit.NewRPC(clikit.ClientConfig{BaseURL: base, Token: "test-only", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	request := func(endpoint string) *http.Request {
		t.Helper()
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		return req
	}
	const equivalent = "https://" + dottedASCII
	resp, err := rpc.HTTPClient().Do(request(equivalent + "/same"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	requireOriginRefusal(t, rpc, request(alternate+"/direct"))
	override := request(equivalent + "/override")
	override.Host = plainHost
	requireOriginRefusal(t, rpc, override)
	requireOriginRefusal(t, rpc, request(equivalent+"/redirect"))
	if calls != 2 {
		t.Fatalf("expected only the same-origin request and redirect source, got %d sends", calls)
	}
}

func TestRPCBindsUnderscoreServiceHost(t *testing.T) {
	t.Parallel()
	var calls int
	transport := originTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Host != "memoh_api" || req.Header.Get("Authorization") != "Bearer test-only" {
			t.Fatal("unexpected destination or credentials")
		}
		resp := &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody, Request: req}
		if req.URL.Path == "/redirect" {
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", "http://memoh-api/other")
		}
		return resp, nil
	})
	rpc, err := clikit.NewRPC(clikit.ClientConfig{BaseURL: "http://MEMOH_API:80", Token: "test-only", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/same", "/override", "/redirect"} {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://memoh_api"+path, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if path == "/override" {
			req.Host = "memoh_api:8080"
		}
		if path != "/same" {
			requireOriginRefusal(t, rpc, req)
			continue
		}
		resp, sendErr := rpc.HTTPClient().Do(req)
		if sendErr != nil {
			t.Fatal(sendErr)
		}
		_ = resp.Body.Close()
	}
	if calls != 2 {
		t.Fatalf("expected only two same-origin requests, got %d", calls)
	}
}

func TestRPCWithCallerHTTPPolicy(t *testing.T) {
	t.Parallel()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/start" {
			t.Error("followed redirect")
		}
		if r.Header.Get("Authorization") != "Bearer test-only" || r.UserAgent() != "test-client/42" || r.Header.Get("X-Tenant") != "tenant" {
			t.Error("incorrect request headers")
		}
		w.Header().Set("X-Request-ID", "request")
		w.Header().Set("X-Trace-Id", "trace")
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	srv.Start()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var recorded clikit.ResponseMeta
	cfg := clikit.ClientConfig{
		BaseURL: srv.URL, Token: "test-only", UserAgent: "test-client/42",
		Headers:          map[string]string{"X-Tenant": "tenant"},
		HTTPClient:       client,
		ResponseRecorder: func(meta clikit.ResponseMeta) { recorded = meta },
	}
	rpc, err := clikit.NewRPC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Headers["X-Tenant"] = "changed"
	if client.Transport != nil || rpc.HTTPClient().Timeout != 0 || rpc.HTTPClient().CheckRedirect == nil {
		t.Fatal("caller HTTP policy not preserved")
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "transport-default")
	resp, err := rpc.HTTPClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	want := clikit.ResponseMeta{RequestID: "request", TraceID: "trace", Status: http.StatusTemporaryRedirect}
	if rpc.LastResponse() != want || recorded != want || req.UserAgent() != "transport-default" || req.Header.Get("Authorization") != "" {
		t.Fatal("incorrect metadata or original request mutated")
	}
	standard, err := clikit.NewRPC(clikit.ClientConfig{BaseURL: srv.URL})
	if err != nil || standard.HTTPClient().Timeout != time.Minute || standard.HTTPClient().CheckRedirect != nil {
		t.Fatalf("default RPC policy changed: %v", err)
	}
}

func TestRPCRejectsCrossOriginBeforeSending(t *testing.T) {
	t.Parallel()
	var redirected, reached atomic.Int32
	target := httptest.NewTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached.Add(1)
	}))
	target.Start()
	source := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		if r.Header.Get("X-Original") == "" || r.Header.Get("Authorization") == "" {
			t.Error("request did not carry the original headers")
		}
		http.Redirect(w, r, target.URL+"/other?next=hidden-query", http.StatusTemporaryRedirect)
	}))
	source.Start()
	for _, tc := range []struct {
		name   string
		client *http.Client
	}{
		{"default", nil},
		{"supplied", &http.Client{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, cfg := range []clikit.ClientConfig{
				{Token: "private-token"},
				{Headers: map[string]string{"X-Tenant": "private-tenant"}},
				{},
			} {
				cfg.BaseURL, cfg.HTTPClient = source.URL, tc.client
				rpc, err := clikit.NewRPC(cfg)
				if err != nil {
					t.Fatal(err)
				}
				for _, endpoint := range []string{source.URL + "/redirect", target.URL + "/direct"} {
					req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
					if reqErr != nil {
						t.Fatal(reqErr)
					}
					req.Header.Set("X-Original", "private-header")
					req.Header.Set("Authorization", "Bearer private-original")
					requireOriginRefusal(t, rpc, req)
				}
			}
		})
	}
	if redirected.Load() != 6 || reached.Load() != 0 {
		t.Fatalf("expected six source redirects and no cross-port requests, got %d and %d", redirected.Load(), reached.Load())
	}
}

func requireOriginRefusal(t *testing.T, rpc *clikit.RPC, req *http.Request) {
	t.Helper()
	resp, err := rpc.HTTPClient().Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	denied, ok := errors.AsType[*clikit.ConfigError](err)
	if !ok || denied.Message != "refusing cross-origin RPC request" || strings.Contains(err.Error(), "private-") {
		t.Fatal("expected an explicit, redacted origin refusal")
	}
	if report := clikit.NewErrorReport(err, rpc.LastResponse()); report.Message != denied.Message || report.ExitCode != clikit.ExitConfig {
		t.Fatal("the CLI diagnostic must not expose the rejected URL")
	}
}

func TestRPCRejectsDowngradeAndHostOverride(t *testing.T) {
	t.Parallel()
	target := httptest.NewTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("downgraded request reached the target")
	}))
	target.Start()
	source := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/redirect" {
			t.Error("request with an unrelated Host reached the source")
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	source.StartTLS()
	rpc, err := clikit.NewRPC(clikit.ClientConfig{BaseURL: source.URL, Token: "private-token", HTTPClient: source.Client()})
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{source.URL + "/redirect", strings.Replace(source.URL, "https:", "http:", 1), source.URL + "/override"} {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if req.URL.Path == "/override" {
			req.Host = "other.example.test"
		}
		requireOriginRefusal(t, rpc, req)
	}
}

func TestRPCSameOriginRedirectPolicy(t *testing.T) {
	t.Parallel()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/finish?cursor=next", http.StatusFound)
			return
		}
		if r.RequestURI != "/finish?cursor=next" || r.Header.Get("Authorization") != "Bearer test-only" || r.Header.Get("X-Tenant") != "tenant" {
			t.Error("same-origin redirect lost headers or query")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Start()
	for _, client := range []*http.Client{nil, {}} {
		rpc, err := clikit.NewRPC(clikit.ClientConfig{
			BaseURL: srv.URL + "/api/", Token: "test-only", Headers: map[string]string{"X-Tenant": "tenant"}, HTTPClient: client,
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/start", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rpc.HTTPClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatal("same-origin redirect refused")
		}
	}
}

func TestRPCValidatesBaseWithAndWithoutHTTPClient(t *testing.T) {
	t.Parallel()
	for _, client := range []*http.Client{nil, {}} {
		for _, base := range []string{"https://private-value@example.test", "http://example.test:0", "https://example.test?private-value", "private-value"} {
			rpc, err := clikit.NewRPC(clikit.ClientConfig{BaseURL: base, HTTPClient: client})
			if rpc != nil || clikit.ExitCode(err) != clikit.ExitConfig || strings.Contains(err.Error(), "private-value") {
				t.Fatal("invalid base URL accepted or exposed")
			}
		}
	}
}
