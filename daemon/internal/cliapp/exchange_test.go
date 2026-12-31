package cliapp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	connectrpc "connectrpc.com/connect/v2"
)

func TestTrustedExchangeStaysOnTheConfiguredOrigin(t *testing.T) {
	t.Parallel()
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("credential reached another origin")
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.Close || r.ProtoMajor != 1 {
			t.Error("expected a single nonpersistent HTTP/1 POST")
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	client := exchangeClient(origin.URL, newTransport)
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, origin.URL}, {http.MethodPost, other.URL}, {http.MethodPost, origin.URL},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, tc.target, strings.NewReader("fixture"))
		if err != nil {
			t.Fatal(err)
		}
		if tc.method != http.MethodPost || tc.target != origin.URL {
			body, writer := io.Pipe()
			_ = writer.Close()
			req.Body = body
			if unexpected, rejected := client.Do(req); rejected == nil {
				_ = unexpected.Body.Close()
				t.Fatal("unexpected exchange accepted")
			}
			if _, readErr := body.Read(make([]byte, 1)); !errors.Is(readErr, io.ErrClosedPipe) {
				t.Fatal("rejection did not close request body", readErr)
			}
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTemporaryRedirect {
			t.Fatalf("unexpected exchange: %s %s returned %d", tc.method, tc.target, resp.StatusCode)
		}
	}
}

func TestExchangeClientNegotiatesHTTP1OnlyOverDualProtocolTLS(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.ProtoMajor != 1 {
			t.Errorf("negotiated HTTP/%d.%d, want HTTP/1.1", r.ProtoMajor, r.ProtoMinor)
		}
		if r.TLS == nil {
			t.Errorf("expected TLS connection")
		} else if r.TLS.NegotiatedProtocol == "h2" {
			t.Errorf("negotiated ALPN %q, must not negotiate h2 for HTTP/1.1-only exchange", r.TLS.NegotiatedProtocol)
		}
		w.WriteHeader(http.StatusOK)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	rawTransport, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected transport type %T", srv.Client().Transport)
	}
	baseTransport := rawTransport.Clone()
	if baseTransport.TLSClientConfig == nil {
		baseTransport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		baseTransport.TLSClientConfig = baseTransport.TLSClientConfig.Clone()
	}
	// Simulate a cloned transport whose TLSClientConfig already carries h2 in NextProtos.
	baseTransport.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}

	client := exchangeClient(srv.URL, func(string) http.RoundTripper { return baseTransport })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("exchangeClient.Do over dual-protocol TLS failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
	// Verify the caller's original transport TLS config was not mutated.
	if len(baseTransport.TLSClientConfig.NextProtos) != 2 || baseTransport.TLSClientConfig.NextProtos[0] != "h2" {
		t.Fatalf("baseTransport.TLSClientConfig.NextProtos mutated: %v", baseTransport.TLSClientConfig.NextProtos)
	}
}

func TestFormatPairingRPCErrorClassifiesStageCategoryAndOutcomeWithoutSecrets(t *testing.T) {
	t.Parallel()
	secret := "mc_enr_live_SECRETTOKENVALUE1234567890ABCDEF"
	cases := []struct {
		name         string
		err          error
		wantStage    string
		wantCategory string
		wantOutcome  string
		wantRefused  bool
	}{
		{
			name:         "unauthenticated code rejection",
			err:          connectrpc.NewError(connectrpc.CodeUnauthenticated, "raw "+secret),
			wantStage:    "redeem_rpc",
			wantCategory: "rejected",
			wantOutcome:  "rejected",
			wantRefused:  true,
		},
		{
			name:         "permission denied rpc rejection",
			err:          connectrpc.NewError(connectrpc.CodePermissionDenied, "raw "+secret),
			wantStage:    "redeem_rpc",
			wantCategory: "permission_denied",
			wantOutcome:  "rejected",
		},
		{
			name:         "unavailable uncertain outcome",
			err:          connectrpc.NewError(connectrpc.CodeUnavailable, "upstream "+secret),
			wantStage:    "redeem_rpc",
			wantCategory: "unavailable",
			wantOutcome:  "unknown",
		},
		{
			name:         "timeout uncertain outcome",
			err:          context.DeadlineExceeded,
			wantStage:    "redeem_transport",
			wantCategory: "timeout",
			wantOutcome:  "unknown",
		},
		{
			name:         "dns transport failure",
			err:          &net.DNSError{Err: "no such host " + secret, Name: "example.invalid"},
			wantStage:    "redeem_transport",
			wantCategory: "dns",
			wantOutcome:  "unknown",
		},
		{
			name:         "tls certificate failure",
			err:          x509.UnknownAuthorityError{},
			wantStage:    "redeem_transport",
			wantCategory: "tls",
			wantOutcome:  "unknown",
		},
		{
			name:         "dial connect failure",
			err:          &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused " + secret)},
			wantStage:    "redeem_transport",
			wantCategory: "connect",
			wantOutcome:  "unknown",
		},
		{
			name:         "unexpected eof",
			err:          io.ErrUnexpectedEOF,
			wantStage:    "redeem_transport",
			wantCategory: "eof",
			wantOutcome:  "unknown",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatPairingRPCError("connect workspace", tc.err)
			if errors.Is(got, errEnrollmentRefused) != tc.wantRefused {
				t.Fatalf("errors.Is(errEnrollmentRefused) = %v, want %v", errors.Is(got, errEnrollmentRefused), tc.wantRefused)
			}
			msg := got.Error()
			if strings.Contains(msg, secret) || strings.Contains(msg, "mc_enr_") {
				t.Fatalf("formatted pairing error leaked secret: %q", msg)
			}
			wantTag := "[stage=" + tc.wantStage + " category=" + tc.wantCategory + " outcome=" + tc.wantOutcome + "]"
			if !strings.Contains(msg, wantTag) {
				t.Fatalf("formatted pairing error %q missing tag %q", msg, wantTag)
			}
		})
	}
}
