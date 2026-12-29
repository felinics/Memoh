package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

type tlsProbeAuthServer struct {
	iamv1connect.UnimplementedAuthServiceHandler
}

func (tlsProbeAuthServer) LoginWithPassword(context.Context, *iamv1.LoginWithPasswordRequest) (*iamv1.LoginWithPasswordResponse, error) {
	return &iamv1.LoginWithPasswordResponse{}, nil
}

func TestCookieConnectClientNegotiatesPQCTLS13AndRejectsTLS12(t *testing.T) {
	rpc := connect.NewServer()
	iamv1connect.RegisterAuthServiceHandler(rpc, tlsProbeAuthServer{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)

	var pqcHits atomic.Int32
	pqcSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || !kcrypto.IsPQCCurve(r.TLS.CurveID) {
			t.Errorf("cookie auth request did not negotiate TLS 1.3 with PQC KEM: %+v", r.TLS)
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

	rt := runtime.New(runtime.Config{})
	conn, err := newCookieConnectClient(rt, pqcSrv.URL)
	if err != nil {
		t.Fatalf("newCookieConnectClient(pqc): %v", err)
	}
	if _, loginErr := iamv1connect.NewAuthServiceClient(conn).LoginWithPassword(t.Context(), &iamv1.LoginWithPasswordRequest{}); loginErr != nil {
		t.Fatalf("LoginWithPassword over PQC TLS 1.3 failed: %v", loginErr)
	}
	if pqcHits.Load() != 1 {
		t.Fatalf("expected 1 PQC TLS 1.3 auth request, got %d", pqcHits.Load())
	}

	conn12, err := newCookieConnectClient(rt, tls12Srv.URL)
	if err != nil {
		t.Fatalf("newCookieConnectClient(tls12): %v", err)
	}
	if _, loginErr := iamv1connect.NewAuthServiceClient(conn12).LoginWithPassword(t.Context(), &iamv1.LoginWithPasswordRequest{}); loginErr == nil {
		t.Fatal("expected cookie auth client to reject TLS 1.2 peer")
	}
}
