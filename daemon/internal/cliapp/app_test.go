package cliapp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

type tlsInspectLinkServer struct {
	linkv1connect.UnimplementedLinkServiceHandler
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler
}

type staticTicketRemote struct {
	token string
}

func (r staticTicketRemote) StartNativeLogin(context.Context, string, string, string) (ownerauth.StartLoginResult, error) {
	return ownerauth.StartLoginResult{DeviceCode: "d", UserCode: "u", VerificationURI: "https://example.test", IntervalSeconds: 1, ExpiresIn: time.Minute}, nil
}

func (r staticTicketRemote) PollNativeLogin(context.Context, string, string, string) (ownerauth.PollLoginResult, error) {
	return ownerauth.PollLoginResult{Status: ownerauth.PollStatusApproved, GrantToken: "grant", SessionID: "ses_1", UserID: "usr_1", TeamID: "tnt_1", ContextGeneration: 1, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (r staticTicketRemote) IssueNativeTicket(_ context.Context, req ownerauth.IssueTicketParams) (ownerauth.IssuedTicket, error) {
	return ownerauth.IssuedTicket{
		AccessToken:       r.token,
		TicketID:          "tkt_1",
		TeamID:            req.TeamID,
		ContextGeneration: req.ExpectedContextGeneration,
		ExpiresAt:         time.Now().Add(5 * time.Minute),
	}, nil
}

func (r staticTicketRemote) SwitchNativeTeam(context.Context, ownerauth.SwitchTeamParams) (ownerauth.SwitchedTeam, error) {
	return ownerauth.SwitchedTeam{}, nil
}

func (r staticTicketRemote) RevokeNativeSession(context.Context, string, string, string) error {
	return nil
}

func newTestOwnerLinkClient(t *testing.T, serverURL, token string) *connectrpc.Client {
	t.Helper()
	serviceDir := filepath.Join(t.TempDir(), "service")
	if err := os.MkdirAll(serviceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	svc, err := ownerauth.NewService(ownerauth.Config{
		ServiceDir:    serviceDir,
		Remote:        staticTicketRemote{token: token},
		DefaultServer: serverURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	begin, err := svc.Login(t.Context(), owneripcLoginBegin(serverURL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Login(t.Context(), owneripcLoginPoll(begin.TransactionID)); err != nil {
		t.Fatal(err)
	}
	return newOwnerLinkClient(serverURL, svc, "wcr_test_1", nil)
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

	dialer := upstreamconnect.NewDialer(newTestOwnerLinkClient(t, srv.URL, "secret"), "wrk_a")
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

func (tlsInspectLinkServer) RedeemWorkspaceEnrollment(_ context.Context, req *workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
	return &workspacev1.RedeemWorkspaceEnrollmentResponse{
		WorkspaceId: testWorkspace,
		TenantId:    "tnt_pqc",
		OwnerScope:  req.GetOwnerScope(),
		AttemptId:   req.GetAttemptId(),
	}, nil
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

	dialer := upstreamconnect.NewDialer(newTestOwnerLinkClient(t, pqcSrv.URL, "secret"), "wrk_pqc")
	if _, err := dialer.Identify(t.Context()); err != nil {
		t.Fatalf("Identify over PQC TLS 1.3 failed: %v", err)
	}
	// Dial exercises the WebSocket upgrade handshake over HTTPS; the server closes after receiving Hello.
	_, _ = dialer.Dial(t.Context(), "inst_1")

	pairClient := newPairingClient(pqcSrv.URL, newTransport)
	if _, err := pairClient.RedeemWorkspaceEnrollment(t.Context(), &workspacev1.RedeemWorkspaceEnrollmentRequest{}); err != nil {
		t.Fatalf("RedeemWorkspaceEnrollment over PQC TLS 1.3 failed: %v", err)
	}
	if pqcHits.Load() < 3 {
		t.Fatalf("expected at least 3 PQC TLS 1.3 requests (Identify, WebSocket Connect, RedeemWorkspaceEnrollment), got %d", pqcHits.Load())
	}

	dialer12 := upstreamconnect.NewDialer(newTestOwnerLinkClient(t, tls12Srv.URL, "secret"), "wrk_pqc")
	if _, err := dialer12.Identify(t.Context()); err == nil {
		t.Fatal("expected daemon Identify to reject TLS 1.2 peer")
	}
	if _, err := dialer12.Dial(t.Context(), "inst_1"); err == nil {
		t.Fatal("expected daemon WebSocket Dial to reject TLS 1.2 peer")
	}
	pair12 := newPairingClient(tls12Srv.URL, newTransport)
	if _, err := pair12.RedeemWorkspaceEnrollment(t.Context(), &workspacev1.RedeemWorkspaceEnrollmentRequest{}); err == nil {
		t.Fatal("expected daemon pairing client to reject TLS 1.2 peer")
	}
}

func owneripcLoginBegin(server string) owneripc.LoginRequest {
	return owneripc.LoginRequest{Action: owneripc.LoginActionBegin, Server: server}
}

func owneripcLoginPoll(txID string) owneripc.LoginRequest {
	return owneripc.LoginRequest{Action: owneripc.LoginActionPoll, TransactionID: txID}
}

func seedTestOwnerLinkBinding(t *testing.T, serviceDir, serverURL, workspaceID, credID string) {
	t.Helper()
	if err := os.MkdirAll(serviceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	svc, err := ownerauth.NewService(ownerauth.Config{
		ServiceDir:    serviceDir,
		Remote:        staticTicketRemote{token: "tok_test_link"},
		DefaultServer: serverURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()
	begin, err := svc.Login(t.Context(), owneripcLoginBegin(serverURL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Login(t.Context(), owneripcLoginPoll(begin.TransactionID)); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetLinkBinding(ownerauth.LinkBinding{
		WorkspaceID:   workspaceID,
		CredentialID:  credID,
		APIBase:       serverURL,
		ConnectorBase: serverURL,
		LinkTenantID:  "tnt_test",
	}); err != nil {
		t.Fatal(err)
	}
}
