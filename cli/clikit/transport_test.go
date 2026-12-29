package clikit_test

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestNewTransportPolicyAndLoopbackProxy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		url       string
		wantProxy bool
	}{
		{"https://api.memoh.example", true},
		{"HTTPS://API.MEMOH.EXAMPLE", true},
		{"", true},
		{"http://memoh-api.internal:18080", true},
		{"http://localhost:18080", false},
		{"HTTP://LOCALHOST:18080", false},
		{"http://api.localhost:18080", false},
		{"http://127.0.0.1:18080", false},
		{"http://[::1]:18080", false},
	} {
		tr, ok := clikit.NewTransport(tc.url).(*http.Transport)
		if !ok {
			t.Fatalf("NewTransport(%q): expected *http.Transport", tc.url)
		}
		if (tr.Proxy != nil) != tc.wantProxy {
			t.Errorf("NewTransport(%q) Proxy != nil: got %t, want %t", tc.url, tr.Proxy != nil, tc.wantProxy)
		}
		if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS13 || tr.TLSClientConfig.CurvePreferences != nil || tr.TLSClientConfig.InsecureSkipVerify {
			t.Errorf("NewTransport(%q) TLSClientConfig = %+v, want TLS 1.3 with Go default PQC curves", tc.url, tr.TLSClientConfig)
		}
	}
}

func TestNewRPCDefaultTransportNegotiatesPQCTLS13AndRejectsTLS12(t *testing.T) {
	pqcSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || !kcrypto.IsPQCCurve(r.TLS.CurveID) {
			t.Errorf("expected TLS 1.3 with PQC KEM, got %+v", r.TLS)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(pqcSrv.Close)

	classicalSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || r.TLS.CurveID != tls.X25519 {
			t.Errorf("expected classical TLS 1.3 X25519 fallback, got %+v", r.TLS)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	classicalSrv.TLS = &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	}
	classicalSrv.StartTLS()
	t.Cleanup(classicalSrv.Close)

	tls12Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	tls12Srv.TLS = &tls.Config{ //nolint:gosec // G402: synthetic TLS 1.2 server fixture verifying TLS 1.3 rejection.
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS12,
	}
	tls12Srv.StartTLS()
	t.Cleanup(tls12Srv.Close)

	roots := x509.NewCertPool()
	roots.AddCert(pqcSrv.Certificate())
	roots.AddCert(classicalSrv.Certificate())
	roots.AddCert(tls12Srv.Certificate())

	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", http.DefaultTransport)
	}
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	stub := base.Clone()
	stub.TLSClientConfig = &tls.Config{
		RootCAs:            roots,
		MinVersion:         tls.VersionTLS12,
		CurvePreferences:   []tls.CurveID{tls.CurveP256},
		InsecureSkipVerify: true, //nolint:gosec // Synthetic test fixture verifying NewTransport clears InsecureSkipVerify.
	}
	http.DefaultTransport = stub

	hardened, ok := clikit.NewTransport(pqcSrv.URL).(*http.Transport)
	if !ok || hardened.TLSClientConfig.InsecureSkipVerify || hardened.TLSClientConfig.CurvePreferences != nil || hardened.TLSClientConfig.MinVersion != tls.VersionTLS13 {
		t.Fatalf("NewTransport did not harden base transport: %+v", hardened)
	}

	for _, endpoint := range []string{pqcSrv.URL, classicalSrv.URL} {
		rpc, err := clikit.NewRPC(clikit.ClientConfig{BaseURL: endpoint})
		if err != nil {
			t.Fatalf("NewRPC(%q): %v", endpoint, err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+"/ping", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rpc.HTTPClient().Do(req)
		if err != nil {
			t.Fatalf("request to %q failed: %v", endpoint, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("request to %q status = %d, want 204", endpoint, resp.StatusCode)
		}
	}

	rpc12, err := clikit.NewRPC(clikit.ClientConfig{BaseURL: tls12Srv.URL})
	if err != nil {
		t.Fatalf("NewRPC(tls12): %v", err)
	}
	req12, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tls12Srv.URL+"/ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, doErr := rpc12.HTTPClient().Do(req12); doErr == nil {
		_ = resp.Body.Close()
		t.Fatal("expected NewRPC default transport to reject TLS 1.2 peer")
	}
}
