package clikit_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
)

type originTransport func(*http.Request) (*http.Response, error)

type stubTokenProvider struct {
	mu       sync.Mutex
	rejected []string
	leases   []clikit.AccessLease
	errAt    int
	err      error
	calls    int
}

func (f originTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (p *stubTokenProvider) Token(_ context.Context, rejectedLeaseID string) (clikit.AccessLease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if rejectedLeaseID != "" {
		p.rejected = append(p.rejected, rejectedLeaseID)
	}
	if p.err != nil && p.calls == p.errAt {
		return clikit.AccessLease{}, p.err
	}
	idx := min(p.calls-1, len(p.leases)-1)
	return p.leases[idx], nil
}

func (p *stubTokenProvider) snapshot() (int, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, slices.Clone(p.rejected)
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

func TestRPCAccessTokenProviderRetryPolicy(t *testing.T) {
	t.Parallel()

	readOnlyMethod := func(proc string) bool {
		return strings.HasSuffix(proc, "/GetItem") || strings.HasSuffix(proc, "/ListItems")
	}

	t.Run("read_only_401_refreshes_once_with_rejected_lease_and_replays_body", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		var seenAuth, seenBodies []string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			seenAuth = append(seenAuth, r.Header.Get("Authorization"))
			seenBodies = append(seenBodies, string(raw))
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("X-Request-ID", "req-after-retry")
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		prov := &stubTokenProvider{
			leases: []clikit.AccessLease{
				{AccessToken: "tok_1", LeaseID: "lease_1"},
				{AccessToken: "tok_2", LeaseID: "lease_2"},
			},
		}
		rpc, err := clikit.NewRPC(clikit.ClientConfig{
			BaseURL:        srv.URL + "/api",
			TokenProvider:  prov,
			MethodReadOnly: readOnlyMethod,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Use io.NopCloser so req.GetBody is nil, exercising body buffering replay.
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			srv.URL+"/api/memoh.demo.v1.DemoService/GetItem",
			io.NopCloser(strings.NewReader(`{"id":"1"}`)),
		)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := rpc.HTTPClient().Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || attempts.Load() != 2 {
			t.Fatalf("status=%d attempts=%d, want 200 and 2", resp.StatusCode, attempts.Load())
		}
		calls, rejected := prov.snapshot()
		if calls != 2 || !slices.Equal(rejected, []string{"lease_1"}) {
			t.Fatalf("provider calls=%d rejected=%v, want 2 and [lease_1]", calls, rejected)
		}
		if !slices.Equal(seenAuth, []string{"Bearer tok_1", "Bearer tok_2"}) {
			t.Fatalf("seenAuth=%v", seenAuth)
		}
		if !slices.Equal(seenBodies, []string{`{"id":"1"}`, `{"id":"1"}`}) {
			t.Fatalf("seenBodies=%v", seenBodies)
		}
		if rpc.LastResponse().RequestID != "req-after-retry" || rpc.LastResponse().Status != http.StatusOK {
			t.Fatalf("unexpected LastResponse: %+v", rpc.LastResponse())
		}
	})

	t.Run("read_only_persistent_401_retries_at_most_once", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)

		prov := &stubTokenProvider{
			leases: []clikit.AccessLease{
				{AccessToken: "tok_1", LeaseID: "lease_1"},
				{AccessToken: "tok_2", LeaseID: "lease_2"},
				{AccessToken: "tok_3", LeaseID: "lease_3"},
			},
		}
		rpc, err := clikit.NewRPC(clikit.ClientConfig{
			BaseURL:        srv.URL,
			TokenProvider:  prov,
			MethodReadOnly: readOnlyMethod,
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/memoh.demo.v1.DemoService/ListItems", bytes.NewReader([]byte(`{}`)))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rpc.HTTPClient().Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || attempts.Load() != 2 {
			t.Fatalf("status=%d attempts=%d, want 401 and 2", resp.StatusCode, attempts.Load())
		}
		calls, rejected := prov.snapshot()
		if calls != 2 || !slices.Equal(rejected, []string{"lease_1"}) {
			t.Fatalf("provider calls=%d rejected=%v, want 2 and [lease_1]", calls, rejected)
		}
	})

	noRetryCases := []struct {
		name       string
		path       string
		body       string
		statusCode int
		readOnly   *bool
	}{
		{
			name:       "write_401_never_retries_and_never_refreshes",
			path:       "/memoh.demo.v1.DemoService/SubmitControl",
			body:       `{"x":1}`,
			statusCode: http.StatusUnauthorized,
		},
		{
			name:       "read_only_403_never_retries_and_never_refreshes",
			path:       "/memoh.demo.v1.DemoService/GetItem",
			body:       `{}`,
			statusCode: http.StatusForbidden,
		},
		{
			name:       "context_WithReadOnly_false_suppresses_retry",
			path:       "/memoh.demo.v1.DemoService/GetItem",
			body:       `{}`,
			statusCode: http.StatusUnauthorized,
			readOnly:   new(false),
		},
	}
	for _, tc := range noRetryCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.WriteHeader(tc.statusCode)
			}))
			t.Cleanup(srv.Close)

			prov := &stubTokenProvider{
				leases: []clikit.AccessLease{
					{AccessToken: "tok_1", LeaseID: "lease_1"},
					{AccessToken: "tok_2", LeaseID: "lease_2"},
				},
			}
			rpc, err := clikit.NewRPC(clikit.ClientConfig{
				BaseURL:        srv.URL,
				TokenProvider:  prov,
				MethodReadOnly: readOnlyMethod,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if tc.readOnly != nil {
				ctx = clikit.WithReadOnly(ctx, *tc.readOnly)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+tc.path, bytes.NewReader([]byte(tc.body)))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := rpc.HTTPClient().Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.statusCode || attempts.Load() != 1 {
				t.Fatalf("status=%d attempts=%d, want %d and 1", resp.StatusCode, attempts.Load(), tc.statusCode)
			}
			calls, rejected := prov.snapshot()
			if calls != 1 || len(rejected) != 0 {
				t.Fatalf("unexpected token refresh: calls=%d rejected=%v", calls, rejected)
			}
		})
	}
}
