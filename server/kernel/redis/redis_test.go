package redis_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestRedisConfigValidateAndUniversalTopologies(t *testing.T) {
	t.Parallel()

	singleCfg := redis.DefaultConfig()
	singleCfg.KeyPrefix = "app:test:"
	singleCfg.TLSEnabled = true
	singleCfg.TLSServerName = "cache.internal"
	singleClient, err := redis.Open(singleCfg)
	if err != nil {
		t.Fatalf("Open(singleCfg) failed: %v", err)
	}
	t.Cleanup(func() { _ = singleClient.Close() })
	singleOpt := singleClient.RueidisOptionForTest()
	if !singleOpt.ForceSingleClient || singleOpt.Sentinel.MasterSet != "" || singleOpt.PipelineMultiplex != -1 || !singleOpt.DisableCache {
		t.Fatalf("unexpected single-node rueidis option: %+v", singleOpt)
	}
	if singleOpt.ConnWriteTimeout != 5*time.Second || singleOpt.Dialer.KeepAlive != 30*time.Second {
		t.Fatalf("unexpected default timeouts: write=%v keepalive=%v", singleOpt.ConnWriteTimeout, singleOpt.Dialer.KeepAlive)
	}
	if got := singleClient.Key("session:1"); got != "app:test:session:1" {
		t.Fatalf("unexpected Key prefixing: %q", got)
	}
	var nilClient *redis.Client
	if got := nilClient.Key("session:1"); got != "session:1" {
		t.Fatalf("nil Client.Key = %q, want unprefixed %q", got, "session:1")
	}

	clusterCfg := redis.DefaultConfig()
	clusterCfg.Addrs = []string{"127.0.0.1:7001", "127.0.0.1:7002"}
	clusterClient, err := redis.Open(clusterCfg)
	if err != nil {
		t.Fatalf("Open(clusterCfg) failed: %v", err)
	}
	t.Cleanup(func() { _ = clusterClient.Close() })
	clusterOpt := clusterClient.RueidisOptionForTest()
	if clusterOpt.ForceSingleClient || clusterOpt.Sentinel.MasterSet != "" || len(clusterOpt.InitAddress) != 2 {
		t.Fatalf("unexpected cluster rueidis option: %+v", clusterOpt)
	}

	// Cluster mode must reject non-zero DB.
	badCluster := clusterCfg
	badCluster.DB = 2
	if _, openErr := redis.Open(badCluster); openErr == nil {
		t.Fatal("expected error when DB != 0 in cluster mode")
	}

	// Sentinel failover mode allows multiple sentinel addresses with MasterName and non-zero DB.
	sentinelCfg := clusterCfg
	sentinelCfg.MasterName = "primary-set"
	sentinelCfg.DB = 2
	sentinelClient, err := redis.Open(sentinelCfg)
	if err != nil {
		t.Fatalf("Open(sentinelCfg) failed: %v", err)
	}
	t.Cleanup(func() { _ = sentinelClient.Close() })
	sentinelOpt := sentinelClient.RueidisOptionForTest()
	if sentinelOpt.ForceSingleClient || sentinelOpt.Sentinel.MasterSet != "primary-set" || sentinelOpt.SelectDB != 2 {
		t.Fatalf("unexpected sentinel rueidis option: %+v", sentinelOpt)
	}

	// Non-positive DialTimeout or negative IOTimeout/PingInterval/MaxRetries must fail.
	badTransport := redis.DefaultConfig()
	badTransport.DialTimeout = 0
	if err := badTransport.Validate(); err == nil {
		t.Fatal("expected error when dial_timeout <= 0")
	}
	badIO := redis.DefaultConfig()
	badIO.IOTimeout = -time.Second
	if err := badIO.Validate(); err == nil {
		t.Fatal("expected error when io_timeout < 0")
	}
	badPing := redis.DefaultConfig()
	badPing.PingInterval = -time.Second
	if err := badPing.Validate(); err == nil {
		t.Fatal("expected error when ping_interval < 0")
	}
	badRetries := redis.DefaultConfig()
	badRetries.MaxRetries = -1
	if err := badRetries.Validate(); err == nil {
		t.Fatal("expected error when max_retries < 0")
	}
}

func TestRedisConfigValidateEnv(t *testing.T) {
	t.Parallel()

	// DefaultConfig (127.0.0.1:6379, TLSEnabled=false) is valid in dev, rejected outside dev.
	if err := redis.DefaultConfig().ValidateEnv(true); err != nil {
		t.Fatalf("DefaultConfig().ValidateEnv(true) failed: %v", err)
	}
	if err := redis.DefaultConfig().ValidateEnv(false); err == nil {
		t.Fatal("expected DefaultConfig().ValidateEnv(false) to reject loopback address and disabled TLS")
	}

	prodCfg := redis.DefaultConfig()
	prodCfg.Addrs = []string{"redis.prod.internal:6379"}
	prodCfg.TLSEnabled = true
	if err := prodCfg.ValidateEnv(false); err != nil {
		t.Fatalf("valid prod redis config failed ValidateEnv(false): %v", err)
	}

	noTLS := prodCfg
	noTLS.TLSEnabled = false
	if err := noTLS.ValidateEnv(false); err == nil {
		t.Fatal("expected ValidateEnv(false) to reject TLSEnabled=false")
	}

	for _, loopbackAddr := range []string{"127.0.0.1:6379", "localhost:6379", "sub.localhost:6379", "[::1]:6379", "::1", "0.0.0.0:6379"} {
		bad := prodCfg
		bad.Addrs = []string{loopbackAddr}
		if err := bad.ValidateEnv(false); err == nil {
			t.Fatalf("expected ValidateEnv(false) to reject loopback addr %q", loopbackAddr)
		}
	}

	// Optional Redis: empty Addrs disables Redis cleanly even in non-dev strict TLS mode.
	disabledCfg := redis.DefaultConfig()
	disabledCfg.Addrs = nil
	if disabledCfg.Enabled() {
		t.Fatal("expected Enabled()=false when Addrs is empty")
	}
	if err := disabledCfg.ValidateOptionalEnv(false, true); err != nil {
		t.Fatalf("disabled Redis ValidateOptionalEnv(false, true) failed: %v", err)
	}

	// Configured Redis in private_network (strictTLS=false) allows non-TLS container/LAN endpoints.
	privateCfg := redis.DefaultConfig()
	privateCfg.Addrs = []string{"redis:6379"}
	privateCfg.TLSEnabled = false
	if err := privateCfg.ValidateOptionalEnv(false, false); err != nil {
		t.Fatalf("private_network Redis ValidateOptionalEnv(false, false) failed: %v", err)
	}
	if err := privateCfg.ValidateOptionalEnv(false, true); err == nil {
		t.Fatal("expected strictTLS=true to reject non-TLS Redis outside dev")
	}
}

func TestRedisOTelTracingRedactsRawCommandValues(t *testing.T) {
	addr := startFakeRESPServer(t)

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
	})

	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{addr}
	cfg.KeyPrefix = "app:auth:"
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	parentCtx, parentSpan := tp.Tracer("test").Start(t.Context(), "auth_flow")
	rc, err := client.Raw(parentCtx)
	if err != nil {
		t.Fatalf("client.Raw failed: %v", err)
	}
	if err := rc.Do(parentCtx, rc.B().Set().Key(client.Key("otp:user-1")).Value("otp-secret-998877").Ex(time.Minute).Build()).Error(); err != nil {
		t.Fatalf("redis SET failed: %v", err)
	}
	parentSpan.End()

	var foundSetSpan bool
	for _, sp := range memExp.GetSpans() {
		if strings.EqualFold(sp.Name, "set") {
			foundSetSpan = true
		}
		for _, kv := range sp.Attributes {
			val := kv.Value.String()
			if kv.Key == "db.statement" {
				t.Fatalf("expected db.statement to be disabled on Redis spans, got %q", val)
			}
			if strings.Contains(val, "otp-secret-998877") {
				t.Fatalf("Redis command secret leaked in attribute %s=%q", kv.Key, val)
			}
		}
	}
	if !foundSetSpan {
		t.Fatalf("expected redisotel client span for SET command, got spans: %+v", memExp.GetSpans())
	}
}

func TestRedisPQCTLSWiringAndHandshake(t *testing.T) {
	t.Parallel()

	// 1. Default TLSEnabled=true uses InternalTLSConfig (TLS 1.3 + PQC KEMs).
	cfg := redis.DefaultConfig()
	cfg.TLSEnabled = true
	cfg.TLSServerName = "redis.internal"
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open(TLSEnabled) failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	tlsCfg := client.TLSConfigForTest()
	if tlsCfg == nil {
		t.Fatal("expected non-nil TLSConfig when TLSEnabled=true")
	}
	if tlsCfg.MinVersion != tls.VersionTLS13 || tlsCfg.ServerName != "redis.internal" {
		t.Fatalf("unexpected Redis TLSConfig: MinVersion=%#x ServerName=%q", tlsCfg.MinVersion, tlsCfg.ServerName)
	}
	wantCurves := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{}).CurvePreferences
	if !slices.Equal(tlsCfg.CurvePreferences, wantCurves) {
		t.Fatalf("Redis CurvePreferences = %v, want %v", tlsCfg.CurvePreferences, wantCurves)
	}

	// 2. TLSAllowTLS12 relaxes MinVersion to TLS 1.2 while preserving PQC curve preferences.
	tls12Cfg := cfg
	tls12Cfg.TLSAllowTLS12 = true
	tls12Client, err := redis.Open(tls12Cfg)
	if err != nil {
		t.Fatalf("redis.Open(TLSAllowTLS12) failed: %v", err)
	}
	t.Cleanup(func() { _ = tls12Client.Close() })
	if got := tls12Client.TLSConfigForTest().MinVersion; got != tls.VersionTLS12 {
		t.Fatalf("TLSAllowTLS12 MinVersion = %#x, want TLS 1.2", got)
	}

	// 3. Real TLS handshake against PQC RESP server negotiates TLS 1.3 + PQC KEM.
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

	srvTLS := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{})
	srvTLS.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}

	var lc net.ListenConfig
	rawLn, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen TLS RESP server: %v", err)
	}
	tlsLn := tls.NewListener(rawLn, srvTLS)
	t.Cleanup(func() { _ = tlsLn.Close() })

	curveCh := make(chan tls.CurveID, 1)
	go func() {
		for {
			conn, acceptErr := tlsLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				if tc, isTLS := c.(*tls.Conn); isTLS {
					if hsErr := tc.HandshakeContext(t.Context()); hsErr != nil {
						return
					}
					select {
					case curveCh <- tc.ConnectionState().CurveID:
					default:
					}
				}
				serveRESPConn(c, nil)
			}(conn)
		}
	}()

	liveCfg := redis.DefaultConfig()
	liveCfg.Addrs = []string{tlsLn.Addr().String()}
	liveCfg.TLSEnabled = true
	liveCfg.TLSServerName = "localhost"
	liveCfg.TLSConfig = &tls.Config{RootCAs: roots}
	liveClient, err := redis.Open(liveCfg)
	if err != nil {
		t.Fatalf("redis.Open(live PQC TLS) failed: %v", err)
	}
	t.Cleanup(func() { _ = liveClient.Close() })

	if err := liveClient.Ping(t.Context()); err != nil {
		t.Fatalf("live PQC TLS Ping failed: %v", err)
	}
	gotCurve := <-curveCh
	pqcCurves := []tls.CurveID{tls.SecP384r1MLKEM1024, tls.MLKEM1024, tls.X25519MLKEM768}
	if !slices.Contains(pqcCurves, gotCurve) {
		t.Fatalf("Redis TLS negotiated CurveID = %v, want PQC KEM %v", gotCurve, pqcCurves)
	}
}

func TestRedisPubSubHonorsKeyPrefix(t *testing.T) {
	t.Parallel()

	broker := startFakeRESP3Server(t)

	prefixedCfg := redis.DefaultConfig()
	prefixedCfg.Addrs = []string{broker.addr}
	prefixedCfg.KeyPrefix = "env:prod:"
	prefixedClient, err := redis.Open(prefixedCfg)
	if err != nil {
		t.Fatalf("redis.Open(prefixed): %v", err)
	}
	t.Cleanup(func() { _ = prefixedClient.Close() })

	for _, bad := range []string{"", " ", " flags:updated", "flags:updated "} {
		if pubErr := prefixedClient.Publish(t.Context(), bad, "x"); !errors.Is(pubErr, redis.ErrInvalidChannel) {
			t.Fatalf("Publish(%q) = %v, want ErrInvalidChannel", bad, pubErr)
		}
	}

	sub, err := prefixedClient.PubSub().SubscribeSignal(t.Context(), "flags:updated")
	if err != nil {
		t.Fatalf("SubscribeSignal: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	// Wait until SUBSCRIBE has been recorded by the fake broker.
	ack := broker.waitForEvent(t, func(ev brokerEvent) bool {
		return ev.Kind == "subscribe_ack"
	})
	if ack.Channel != "env:prod:flags:updated" {
		t.Fatalf("SUBSCRIBE channel = %q, want env:prod:flags:updated", ack.Channel)
	}

	if pubErr := prefixedClient.Publish(t.Context(), "flags:updated", "rev-42"); pubErr != nil {
		t.Fatalf("Publish(unprefixed channel): %v", pubErr)
	}
	if pubErr := prefixedClient.Publish(t.Context(), prefixedClient.Key("flags:updated"), "rev-43"); pubErr != nil {
		t.Fatalf("Publish(already-prefixed channel): %v", pubErr)
	}

	var total uint64
	for total < 2 {
		nextCtx, cancelNext := context.WithTimeout(t.Context(), 3*time.Second)
		sig, nextErr := sub.Next(nextCtx)
		cancelNext()
		if nextErr != nil {
			t.Fatalf("SignalSubscription.Next: %v (total=%d)", nextErr, total)
		}
		if sig.Reconnected {
			t.Fatalf("unexpected Reconnected signal: %+v", sig)
		}
		total += sig.Messages
	}

	if closeErr := sub.Close(); closeErr != nil {
		t.Fatalf("sub.Close: %v", closeErr)
	}

	// Empty KeyPrefix leaves channel unmodified.
	rawCfg := redis.DefaultConfig()
	rawCfg.Addrs = []string{broker.addr}
	rawCfg.KeyPrefix = ""
	rawClient, err := redis.Open(rawCfg)
	if err != nil {
		t.Fatalf("redis.Open(raw): %v", err)
	}
	t.Cleanup(func() { _ = rawClient.Close() })
	if pubErr := rawClient.Publish(t.Context(), "plain:channel", "hello"); pubErr != nil {
		t.Fatalf("Publish(empty prefix): %v", pubErr)
	}

	wantPublished := []string{"env:prod:flags:updated", "env:prod:flags:updated", "plain:channel"}
	if got := broker.publishedChannels(); !slices.Equal(got, wantPublished) {
		t.Fatalf("published channels = %v, want %v", got, wantPublished)
	}
}

// startFakeRESPServer runs a minimal in-process RESP responder replying +OK to every command
// (including HELLO/CLIENT SETINFO/SET) so redisotel hooks can be verified offline.
func startFakeRESPServer(t *testing.T) string {
	t.Helper()
	return startRESPHandlerServer(t, nil)
}
