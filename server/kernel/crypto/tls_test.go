package crypto_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestInternalTLSConfigPolicy(t *testing.T) {
	t.Parallel()

	cfg := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{ServerName: "db.internal"})
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("InternalTLSConfig MinVersion = %#x, want TLS 1.3 (%#x)", cfg.MinVersion, tls.VersionTLS13)
	}
	if cfg.ServerName != "db.internal" {
		t.Fatalf("InternalTLSConfig ServerName = %q, want db.internal", cfg.ServerName)
	}
	if cfg.CurvePreferences != nil {
		t.Fatalf("InternalTLSConfig CurvePreferences = %v, want nil (Go defaults)", cfg.CurvePreferences)
	}

	tls12 := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{AllowTLS12: true})
	if tls12.MinVersion != tls.VersionTLS12 {
		t.Fatalf("InternalTLSConfig(AllowTLS12) MinVersion = %#x, want TLS 1.2", tls12.MinVersion)
	}
	if tls12.CurvePreferences != nil {
		t.Fatalf("InternalTLSConfig(AllowTLS12) CurvePreferences = %v, want nil", tls12.CurvePreferences)
	}
}

func TestOutboundTLSConfigPolicy(t *testing.T) {
	t.Parallel()

	strict := kcrypto.OutboundTLSConfig(kcrypto.TLSOptions{ServerName: "api.example.com"})
	if strict.MinVersion != tls.VersionTLS13 {
		t.Fatalf("OutboundTLSConfig MinVersion = %#x, want TLS 1.3", strict.MinVersion)
	}
	if strict.ServerName != "api.example.com" {
		t.Fatalf("OutboundTLSConfig ServerName = %q, want api.example.com", strict.ServerName)
	}
	if strict.CurvePreferences != nil {
		t.Fatalf("OutboundTLSConfig CurvePreferences = %v, want nil (Go defaults)", strict.CurvePreferences)
	}

	compat := kcrypto.OutboundTLSConfig(kcrypto.TLSOptions{
		AllowTLS12: true,
	})
	if compat.MinVersion != tls.VersionTLS12 {
		t.Fatalf("compat OutboundTLSConfig MinVersion = %#x, want TLS 1.2", compat.MinVersion)
	}
	if compat.CurvePreferences != nil {
		t.Fatalf("compat OutboundTLSConfig CurvePreferences = %v, want nil (Go defaults)", compat.CurvePreferences)
	}
}

func TestApplyInternalTLSPreservesBaseFieldsAndDoesNotMutate(t *testing.T) {
	t.Parallel()

	if got := kcrypto.ApplyInternalTLS(nil, kcrypto.TLSOptions{ServerName: "nil-base.local"}); got.MinVersion != tls.VersionTLS13 || got.ServerName != "nil-base.local" || got.CurvePreferences != nil {
		t.Fatalf("ApplyInternalTLS(nil) = %+v", got)
	}

	roots := x509.NewCertPool()
	cert := tls.Certificate{Certificate: [][]byte{{1, 2, 3}}}
	base := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		RootCAs:            roots,
		ServerName:         "pg.internal",
		InsecureSkipVerify: true, //nolint:gosec // Synthetic unit test fixture verifying field preservation.
		Certificates:       []tls.Certificate{cert},
		CurvePreferences:   []tls.CurveID{tls.CurveP256},
	}

	applied := kcrypto.ApplyInternalTLS(base, kcrypto.TLSOptions{})
	if applied == base {
		t.Fatal("ApplyInternalTLS must return a cloned *tls.Config")
	}
	if base.MinVersion != tls.VersionTLS12 || !slices.Equal(base.CurvePreferences, []tls.CurveID{tls.CurveP256}) {
		t.Fatalf("ApplyInternalTLS mutated caller base config: %+v", base)
	}
	if applied.MinVersion != tls.VersionTLS13 {
		t.Fatalf("applied MinVersion = %#x, want TLS 1.3", applied.MinVersion)
	}
	if applied.CurvePreferences != nil {
		t.Fatalf("applied CurvePreferences = %v, want nil (Go defaults)", applied.CurvePreferences)
	}
	if applied.RootCAs != roots || applied.ServerName != "pg.internal" || !applied.InsecureSkipVerify || len(applied.Certificates) != 1 {
		t.Fatalf("ApplyInternalTLS did not preserve base TLS fields: %+v", applied)
	}

	overridden := kcrypto.ApplyInternalTLS(base, kcrypto.TLSOptions{AllowTLS12: true, ServerName: "override.internal"})
	if overridden.MinVersion != tls.VersionTLS12 || overridden.ServerName != "override.internal" || overridden.CurvePreferences != nil {
		t.Fatalf("ApplyInternalTLS override failed: %+v", overridden)
	}
}

func TestInternalTLSHandshakeNegotiatesPQCKEM(t *testing.T) {
	t.Parallel()

	priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, priv.Public(), priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)

	serverCfg := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{})
	serverCfg.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}

	lc := net.ListenConfig{}
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	tlsLn := tls.NewListener(ln, serverCfg)
	t.Cleanup(func() { _ = tlsLn.Close() })

	done := make(chan error, 1)
	go func() {
		conn, acceptErr := tlsLn.Accept()
		if acceptErr != nil {
			done <- acceptErr
			return
		}
		defer func() { _ = conn.Close() }()
		tlsConn, ok := conn.(*tls.Conn)
		if !ok {
			done <- nil
			return
		}
		done <- tlsConn.HandshakeContext(t.Context())
	}()

	clientCfg := kcrypto.ApplyInternalTLS(&tls.Config{RootCAs: roots, ServerName: "localhost"}, kcrypto.TLSOptions{})
	dialer := tls.Dialer{Config: clientCfg}
	conn, err := dialer.DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer func() { _ = conn.Close() }()

	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		t.Fatalf("expected *tls.Conn, got %T", conn)
	}
	state := tlsConn.ConnectionState()
	if state.Version != tls.VersionTLS13 {
		t.Fatalf("negotiated TLS version = %#x, want TLS 1.3", state.Version)
	}
	if !kcrypto.IsPQCCurve(state.CurveID) {
		t.Fatalf("negotiated CurveID = %v, want a hybrid or pure PQC KEM", state.CurveID)
	}
	if srvErr := <-done; srvErr != nil {
		t.Fatalf("server handshake error: %v", srvErr)
	}
}

func TestApplyOutboundTLSPreservesBaseFieldsAndHardensPolicy(t *testing.T) {
	t.Parallel()

	if got := kcrypto.ApplyOutboundTLS(nil, kcrypto.TLSOptions{ServerName: "nil-base.example"}); got.MinVersion != tls.VersionTLS13 || got.ServerName != "nil-base.example" || got.CurvePreferences != nil || got.InsecureSkipVerify {
		t.Fatalf("ApplyOutboundTLS(nil) = %+v", got)
	}

	roots := x509.NewCertPool()
	cert := tls.Certificate{Certificate: [][]byte{{1, 2, 3}}}
	base := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		RootCAs:            roots,
		ServerName:         "api.example.com",
		InsecureSkipVerify: true, //nolint:gosec // Synthetic unit test fixture verifying InsecureSkipVerify is cleared.
		Certificates:       []tls.Certificate{cert},
		CurvePreferences:   []tls.CurveID{tls.CurveP256},
	}

	applied := kcrypto.ApplyOutboundTLS(base, kcrypto.TLSOptions{})
	if applied == base {
		t.Fatal("ApplyOutboundTLS must return a cloned *tls.Config")
	}
	if base.MinVersion != tls.VersionTLS12 || !base.InsecureSkipVerify || !slices.Equal(base.CurvePreferences, []tls.CurveID{tls.CurveP256}) {
		t.Fatalf("ApplyOutboundTLS mutated caller base config: %+v", base)
	}
	if applied.MinVersion != tls.VersionTLS13 || applied.CurvePreferences != nil || applied.InsecureSkipVerify {
		t.Fatalf("ApplyOutboundTLS did not harden TLS config: %+v", applied)
	}
	if applied.RootCAs != roots || applied.ServerName != "api.example.com" || len(applied.Certificates) != 1 {
		t.Fatalf("ApplyOutboundTLS did not preserve base TLS fields: %+v", applied)
	}

	overridden := kcrypto.ApplyOutboundTLS(base, kcrypto.TLSOptions{AllowTLS12: true, ServerName: "override.example.com"})
	if overridden.MinVersion != tls.VersionTLS12 || overridden.ServerName != "override.example.com" || overridden.CurvePreferences != nil || overridden.InsecureSkipVerify {
		t.Fatalf("ApplyOutboundTLS override failed: %+v", overridden)
	}
}

func TestIsPQCCurve(t *testing.T) {
	t.Parallel()

	for _, id := range []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024, tls.MLKEM1024} {
		if !kcrypto.IsPQCCurve(id) {
			t.Errorf("IsPQCCurve(%v) = false, want true", id)
		}
	}
	for _, id := range []tls.CurveID{0, tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521} {
		if kcrypto.IsPQCCurve(id) {
			t.Errorf("IsPQCCurve(%v) = true, want false", id)
		}
	}
}

func TestOutboundTLSHandshakeRejectsTLS12Peer(t *testing.T) {
	t.Parallel()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, priv.Public(), priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)

	serverCfg := &tls.Config{ //nolint:gosec // G402: synthetic TLS 1.2 server fixture verifying TLS 1.3 rejection.
		MinVersion:   tls.VersionTLS12,
		MaxVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	}
	lc := net.ListenConfig{}
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	tlsLn := tls.NewListener(ln, serverCfg)
	t.Cleanup(func() { _ = tlsLn.Close() })

	go func() {
		conn, acceptErr := tlsLn.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if tc, ok := conn.(*tls.Conn); ok {
			_ = tc.HandshakeContext(t.Context())
		}
	}()

	clientCfg := kcrypto.ApplyOutboundTLS(&tls.Config{RootCAs: roots, ServerName: "localhost"}, kcrypto.TLSOptions{})
	dialer := tls.Dialer{Config: clientCfg}
	conn, err := dialer.DialContext(t.Context(), "tcp", ln.Addr().String())
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected TLS 1.2 peer handshake to fail under default TLS 1.3 policy")
	}
}

func TestOutboundTLSHandshakeSupportsClassicalPeerCurves(t *testing.T) {
	t.Parallel()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, priv.Public(), priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)

	// Simulate an external peer restricted strictly to classical X25519.
	serverCfg := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
		Certificates:     []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	}
	lc := net.ListenConfig{}
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	tlsLn := tls.NewListener(ln, serverCfg)
	t.Cleanup(func() { _ = tlsLn.Close() })

	done := make(chan error, 1)
	go func() {
		conn, acceptErr := tlsLn.Accept()
		if acceptErr != nil {
			done <- acceptErr
			return
		}
		defer func() { _ = conn.Close() }()
		if tc, ok := conn.(*tls.Conn); ok {
			done <- tc.HandshakeContext(t.Context())
			return
		}
		done <- nil
	}()

	clientCfg := kcrypto.OutboundTLSConfig(kcrypto.TLSOptions{ServerName: "localhost"})
	clientCfg.RootCAs = roots
	dialer := tls.Dialer{Config: clientCfg}
	conn, err := dialer.DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("DialContext against classical X25519 peer failed: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if tc, ok := conn.(*tls.Conn); !ok || tc.ConnectionState().CurveID != tls.X25519 {
		t.Fatalf("expected X25519 handshake with classical peer, got %+v", conn)
	}
	if srvErr := <-done; srvErr != nil {
		t.Fatalf("server handshake error: %v", srvErr)
	}
}
