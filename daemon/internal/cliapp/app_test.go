package cliapp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

type tlsInspectLinkServer struct {
	linkv1connect.UnimplementedLinkServiceHandler
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler
}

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
	for server, wantProxy := range map[string]bool{
		"http://localhost:1":  false,
		"https://example.com": true,
		"HTTPS://EXAMPLE.COM": true,
	} {
		transport, ok := newTransport(server).(*http.Transport)
		if !ok || (transport.Proxy != nil) != wantProxy {
			t.Errorf("transport for %s uses a proxy: want %t", server, wantProxy)
		}
	}
}

func TestHTTPSTransportEnforcesTLS13(t *testing.T) {
	for _, server := range []string{"https://example.com", "HTTPS://EXAMPLE.COM"} {
		transport, ok := newTransport(server).(*http.Transport)
		if !ok {
			t.Fatalf("expected *http.Transport for %s, got %T", server, newTransport(server))
		}
		if transport.TLSClientConfig == nil || transport.TLSClientConfig.MinVersion != tls.VersionTLS13 || transport.TLSClientConfig.CurvePreferences != nil || transport.TLSClientConfig.InsecureSkipVerify {
			t.Fatalf("TLSClientConfig for %s = %+v, want TLS 1.3 with Go default PQC curves", server, transport.TLSClientConfig)
		}
	}
}

func (tlsInspectLinkServer) GetIdentity(_ context.Context, _ *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	return &linkv1.GetIdentityResponse{
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL,
		Identity: &linkv1.Identity{
			WorkspaceId:    "wrk_pqc",
			TenantId:       "tnt_pqc",
			InstallationId: "inst_pqc",
		},
	}, nil
}

func (tlsInspectLinkServer) Connect(_ context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	_, _ = stream.Receive()
	return connectrpc.NewError(connectrpc.CodeAborted, "tls probe complete")
}

func (tlsInspectLinkServer) RedeemConnectToken(_ context.Context, _ *workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
	return &workspacev1.RedeemConnectTokenResponse{WorkspaceId: testWorkspace}, nil
}

func TestDaemonHTTPSClientNegotiatesPQCTLS13AndRejectsTLS12(t *testing.T) {
	rpc := connectrpc.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, tlsInspectLinkServer{})
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, tlsInspectLinkServer{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, connecthttp.WithWebSocket())

	var pqcHits atomic.Int32
	pqcSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || !kcrypto.IsPQCCurve(r.TLS.CurveID) {
			t.Errorf("request %s did not negotiate TLS 1.3 with PQC KEM: %+v", r.URL.Path, r.TLS)
			http.Error(w, "pqc tls 1.3 required", http.StatusBadRequest)
			return
		}
		pqcHits.Add(1)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(pqcSrv.Close)

	tls12Srv := httptest.NewUnstartedServer(mux)
	tls12Srv.TLS = &tls.Config{ //nolint:gosec // G402: synthetic TLS 1.2 server fixture verifying TLS 1.3 rejection.
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS12,
	}
	tls12Srv.StartTLS()
	t.Cleanup(tls12Srv.Close)

	roots := x509.NewCertPool()
	roots.AddCert(pqcSrv.Certificate())
	roots.AddCert(tls12Srv.Certificate())

	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", http.DefaultTransport)
	}
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	stub := base.Clone()
	stub.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	http.DefaultTransport = stub

	dialer := upstreamconnect.NewDialer(newClient(config{server: pqcSrv.URL, token: "secret"}), "wrk_pqc")
	if _, err := dialer.Identify(t.Context()); err != nil {
		t.Fatalf("Identify over PQC TLS 1.3 failed: %v", err)
	}
	// Dial exercises the WebSocket upgrade handshake over HTTPS; the server closes after receiving Hello.
	_, _ = dialer.Dial(t.Context(), "inst_1")

	pairClient := newPairingClient(pqcSrv.URL, newTransport)
	if _, err := pairClient.RedeemConnectToken(t.Context(), &workspacev1.RedeemConnectTokenRequest{}); err != nil {
		t.Fatalf("RedeemConnectToken over PQC TLS 1.3 failed: %v", err)
	}
	if pqcHits.Load() < 3 {
		t.Fatalf("expected at least 3 PQC TLS 1.3 requests (Identify, WebSocket Connect, RedeemConnectToken), got %d", pqcHits.Load())
	}

	dialer12 := upstreamconnect.NewDialer(newClient(config{server: tls12Srv.URL, token: "secret"}), "wrk_pqc")
	if _, err := dialer12.Identify(t.Context()); err == nil {
		t.Fatal("expected daemon Identify to reject TLS 1.2 peer")
	}
	if _, err := dialer12.Dial(t.Context(), "inst_1"); err == nil {
		t.Fatal("expected daemon WebSocket Dial to reject TLS 1.2 peer")
	}
	pair12 := newPairingClient(tls12Srv.URL, newTransport)
	if _, err := pair12.RedeemConnectToken(t.Context(), &workspacev1.RedeemConnectTokenRequest{}); err == nil {
		t.Fatal("expected daemon pairing client to reject TLS 1.2 peer")
	}
}
