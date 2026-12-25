package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	upstreamconnect "github.com/felinics/memoh/v2/cli/memohd/internal/upstream/connect"
)

func TestCredentialDoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	t.Cleanup(other.Close)
	var authorized atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer secret" {
			authorized.Add(1)
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)

	dialer := upstreamconnect.NewDialer(newClient(config{server: srv.URL, token: "secret"}), "wrk_a")
	if _, err := dialer.Identify(t.Context()); err == nil {
		t.Error("Identify succeeded through a redirect")
	}
	if _, err := dialer.Dial(t.Context(), "instance"); err == nil {
		t.Error("Dial succeeded through a redirect")
	}
	if authorized.Load() != 2 || redirected.Load() {
		t.Fatalf("authorized requests = %d, redirect followed = %t, want 2 and false", authorized.Load(), redirected.Load())
	}
}

func TestTrafficToThisMachineDoesNotUseAProxy(t *testing.T) {
	for server, wantProxy := range map[string]bool{"http://localhost:1": false, "https://example.com": true} {
		transport, ok := newTransport(server).(*http.Transport)
		if !ok || (transport.Proxy != nil) != wantProxy {
			t.Errorf("transport for %s uses a proxy: want %t", server, wantProxy)
		}
	}
}
