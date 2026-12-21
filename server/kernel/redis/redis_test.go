package redis_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/rueidis"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type captureRetryRecord struct {
	msg     string
	attempt int64
	delay   time.Duration
}

type captureRetryHandler struct {
	mu      sync.Mutex
	records []captureRetryRecord
}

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
	if singleOpt.ConnWriteTimeout != 5*time.Second || singleOpt.Dialer.KeepAlive != 3*time.Second {
		t.Fatalf("unexpected default timeouts: write=%v keepalive=%v", singleOpt.ConnWriteTimeout, singleOpt.Dialer.KeepAlive)
	}
	if got := singleClient.Key("session:1"); got != "app:test:session:1" {
		t.Fatalf("unexpected Key prefixing: %q", got)
	}
	var nilClient *redis.Client
	if got := nilClient.Key("session:1"); got != "session:1" {
		t.Fatalf("nil Client.Key = %q, want unprefixed %q", got, "session:1")
	}

	// Empty Mode defaults to standalone (ForceSingleClient=true).
	implicitStandalone := redis.DefaultConfig()
	implicitStandalone.Mode = ""
	implicitClient, err := redis.Open(implicitStandalone)
	if err != nil {
		t.Fatalf("Open(empty Mode) failed: %v", err)
	}
	t.Cleanup(func() { _ = implicitClient.Close() })
	if !implicitClient.RueidisOptionForTest().ForceSingleClient {
		t.Fatal("expected empty Mode to default to standalone ForceSingleClient=true")
	}

	// Standalone mode rejects multiple addrs, master_name, and sentinel credentials.
	badStandaloneMulti := redis.DefaultConfig()
	badStandaloneMulti.Addrs = []string{"127.0.0.1:7001", "127.0.0.1:7002"}
	if vErr := badStandaloneMulti.Validate(); vErr == nil {
		t.Fatal("expected standalone mode to reject multiple addrs")
	}
	badStandaloneMaster := redis.DefaultConfig()
	badStandaloneMaster.MasterName = "primary-set"
	if vErr := badStandaloneMaster.Validate(); vErr == nil {
		t.Fatal("expected standalone mode to reject master_name")
	}
	badStandaloneSentinelAuth := redis.DefaultConfig()
	badStandaloneSentinelAuth.SentinelUsername = "sentinel-acl"
	if vErr := badStandaloneSentinelAuth.Validate(); vErr == nil {
		t.Fatal("expected standalone mode to reject sentinel_username")
	}
	badStandaloneSentinelPass := redis.DefaultConfig()
	badStandaloneSentinelPass.SentinelPassword = config.NewSecret("sentinel-secret")
	if vErr := badStandaloneSentinelPass.Validate(); vErr == nil {
		t.Fatal("expected standalone mode to reject sentinel_password")
	}

	// Cluster mode supports single configuration/discovery endpoints (ForceSingleClient=false) and multiple seeds.
	singleEndpointCluster := redis.DefaultConfig()
	singleEndpointCluster.Mode = redis.ModeCluster
	singleEndpointCluster.Addrs = []string{"clustercfg.memoh.use1.cache.amazonaws.com:6379"}
	singleClusterClient, err := redis.Open(singleEndpointCluster)
	if err != nil {
		t.Fatalf("Open(single-endpoint cluster) failed: %v", err)
	}
	t.Cleanup(func() { _ = singleClusterClient.Close() })
	singleClusterOpt := singleClusterClient.RueidisOptionForTest()
	if singleClusterOpt.ForceSingleClient || singleClusterOpt.Sentinel.MasterSet != "" || len(singleClusterOpt.InitAddress) != 1 {
		t.Fatalf("unexpected single-endpoint cluster rueidis option: %+v", singleClusterOpt)
	}

	clusterCfg := redis.DefaultConfig()
	clusterCfg.Mode = redis.ModeCluster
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

	// Cluster mode must reject non-zero DB, master_name, and sentinel credentials.
	badCluster := clusterCfg
	badCluster.DB = 2
	if _, openErr := redis.Open(badCluster); openErr == nil {
		t.Fatal("expected error when DB != 0 in cluster mode")
	}
	badClusterMaster := clusterCfg
	badClusterMaster.MasterName = "primary-set"
	if vErr := badClusterMaster.Validate(); vErr == nil {
		t.Fatal("expected cluster mode to reject master_name")
	}
	badClusterSentinelPass := clusterCfg
	badClusterSentinelPass.SentinelPassword = config.NewSecret("sentinel-secret")
	if vErr := badClusterSentinelPass.Validate(); vErr == nil {
		t.Fatal("expected cluster mode to reject sentinel_password")
	}

	// Sentinel failover mode requires master_name, allows non-zero DB, and never copies primary credentials into Sentinel.
	badSentinelNoMaster := redis.DefaultConfig()
	badSentinelNoMaster.Mode = redis.ModeSentinel
	if vErr := badSentinelNoMaster.Validate(); vErr == nil {
		t.Fatal("expected sentinel mode without master_name to fail validation")
	}

	sentinelNoAuthCfg := redis.DefaultConfig()
	sentinelNoAuthCfg.Mode = redis.ModeSentinel
	sentinelNoAuthCfg.Addrs = []string{"127.0.0.1:26379", "127.0.0.1:26380"}
	sentinelNoAuthCfg.MasterName = "primary-set"
	sentinelNoAuthCfg.Username = "app-user"
	sentinelNoAuthCfg.Password = config.NewSecret("primary-secret")
	sentinelNoAuthCfg.DB = 2
	sentinelNoAuthClient, err := redis.Open(sentinelNoAuthCfg)
	if err != nil {
		t.Fatalf("Open(sentinelNoAuthCfg) failed: %v", err)
	}
	t.Cleanup(func() { _ = sentinelNoAuthClient.Close() })
	sentinelNoAuthOpt := sentinelNoAuthClient.RueidisOptionForTest()
	if sentinelNoAuthOpt.ForceSingleClient ||
		sentinelNoAuthOpt.Sentinel.MasterSet != "primary-set" ||
		sentinelNoAuthOpt.SelectDB != 2 ||
		sentinelNoAuthOpt.Username != "app-user" ||
		sentinelNoAuthOpt.Password != "primary-secret" ||
		sentinelNoAuthOpt.Sentinel.Username != "" ||
		sentinelNoAuthOpt.Sentinel.Password != "" {
		t.Fatalf("unexpected sentinel (no sentinel auth) rueidis option: %+v", sentinelNoAuthOpt)
	}

	// Sentinel ACL credentials wire independently into opt.Sentinel without overriding primary credentials.
	sentinelAuthCfg := sentinelNoAuthCfg
	sentinelAuthCfg.SentinelUsername = "sentinel-acl"
	sentinelAuthCfg.SentinelPassword = config.NewSecret("sentinel-secret")
	sentinelAuthClient, err := redis.Open(sentinelAuthCfg)
	if err != nil {
		t.Fatalf("Open(sentinelAuthCfg) failed: %v", err)
	}
	t.Cleanup(func() { _ = sentinelAuthClient.Close() })
	sentinelAuthOpt := sentinelAuthClient.RueidisOptionForTest()
	if sentinelAuthOpt.Username != "app-user" ||
		sentinelAuthOpt.Password != "primary-secret" ||
		sentinelAuthOpt.Sentinel.Username != "sentinel-acl" ||
		sentinelAuthOpt.Sentinel.Password != "sentinel-secret" {
		t.Fatalf("unexpected sentinel auth wiring: %+v", sentinelAuthOpt)
	}

	// Unknown or whitespace-padded mode must fail validation.
	for _, badMode := range []redis.Mode{"auto", "Cluster", " standalone "} {
		cfg := redis.DefaultConfig()
		cfg.Mode = badMode
		if vErr := cfg.Validate(); vErr == nil {
			t.Fatalf("expected invalid mode %q to fail validation", badMode)
		}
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
		t.Fatalf("expected rueidisotel client span for SET command, got spans: %+v", memExp.GetSpans())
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
// (including HELLO/CLIENT SETINFO/SET) so rueidisotel hooks can be verified offline.
func startFakeRESPServer(t *testing.T) string {
	t.Helper()
	return startRESPHandlerServer(t, nil)
}

func (h *captureRetryHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureRetryHandler) Handle(_ context.Context, r slog.Record) error {
	rec := captureRetryRecord{msg: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "attempt":
			rec.attempt = a.Value.Int64()
		case "retry_delay":
			rec.delay = a.Value.Duration()
		}
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
	return nil
}
func (h *captureRetryHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureRetryHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureRetryHandler) last() captureRetryRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.records) == 0 {
		return captureRetryRecord{}
	}
	return h.records[len(h.records)-1]
}

func TestRedisRetryDelaySeparationJitterAndRecoveryReset(t *testing.T) {
	t.Parallel()

	logHandler := &captureRetryHandler{}
	cfg := redis.DefaultConfig()
	cfg.Logger = slog.New(logHandler)
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	)
	client.SetClockForTest(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	retryFn := client.RueidisOptionForTest().RetryDelay
	if retryFn == nil {
		t.Fatal("expected non-nil RetryDelay")
	}

	// Build Completed commands via rueidis.Client raw builder on a fake server so cmd.NoReply() matches production.
	addr := startFakeRESPServer(t)
	rawCfg := redis.DefaultConfig()
	rawCfg.Addrs = []string{addr}
	rawClient, err := redis.Open(rawCfg)
	if err != nil {
		t.Fatalf("redis.Open(raw): %v", err)
	}
	t.Cleanup(func() { _ = rawClient.Close() })
	rc, err := rawClient.Raw(t.Context())
	if err != nil {
		t.Fatalf("rawClient.Raw: %v", err)
	}

	readCmd := rc.B().Get().Key("k").Build()
	subCmdA := rc.B().Subscribe().Channel("ch:a").Build()
	subCmdB := rc.B().Subscribe().Channel("ch:b").Build()

	// Normal read retries use short jittered backoff (10ms..200ms) and guard attempts <= 0.
	if d := retryFn(0, readCmd, io.EOF); d < 5*time.Millisecond || d > 10*time.Millisecond {
		t.Fatalf("read retry attempt=0 delay = %v, want [5ms, 10ms]", d)
	}
	if d := retryFn(1, readCmd, io.EOF); d < 5*time.Millisecond || d > 10*time.Millisecond {
		t.Fatalf("read retry attempt=1 delay = %v, want [5ms, 10ms]", d)
	}
	if d := retryFn(2, readCmd, io.EOF); d < 10*time.Millisecond || d > 20*time.Millisecond {
		t.Fatalf("read retry attempt=2 delay = %v, want [10ms, 20ms]", d)
	}
	if d := retryFn(3, readCmd, io.EOF); d != -1 {
		t.Fatalf("read retry attempt=3 delay = %v, want -1 (> MaxRetries)", d)
	}

	// Subscribe retries use [100ms..5s] equal jitter and isolate attempt counters per channel.
	if d := retryFn(1, subCmdA, io.EOF); d < 50*time.Millisecond || d > 100*time.Millisecond {
		t.Fatalf("subA attempt=1 delay = %v, want [50ms, 100ms]", d)
	}
	if rec := logHandler.last(); rec.msg != "redis_pubsub_connection_failed" || rec.attempt != 1 {
		t.Fatalf("subA attempt=1 log = %+v, want attempt=1", rec)
	}

	advanceClock(time.Second)
	if d := retryFn(7, subCmdA, io.EOF); d < 2500*time.Millisecond || d > 5*time.Second {
		t.Fatalf("subA attempt=7 delay = %v, want [2.5s, 5s]", d)
	}
	if rec := logHandler.last(); rec.attempt != 7 {
		t.Fatalf("subA attempt=7 log = %+v, want attempt=7", rec)
	}

	// A peer channel disconnecting at the same moment still starts at attempt=1.
	if d := retryFn(1, subCmdB, io.EOF); d < 50*time.Millisecond || d > 100*time.Millisecond {
		t.Fatalf("subB attempt=1 delay = %v, want [50ms, 100ms]", d)
	}
	if rec := logHandler.last(); rec.attempt != 1 {
		t.Fatalf("subB attempt=1 log = %+v, want attempt=1", rec)
	}

	// After stable recovery (> 2*subscribeMaxBackoff = 10s), rueidis's monotonic attempts=8 resets to effective attempt=1.
	advanceClock(11 * time.Second)
	if d := retryFn(8, subCmdA, io.EOF); d < 50*time.Millisecond || d > 100*time.Millisecond {
		t.Fatalf("subA post-recovery attempt=8 delay = %v, want [50ms, 100ms]", d)
	}
	if rec := logHandler.last(); rec.attempt != 1 {
		t.Fatalf("subA post-recovery log = %+v, want effective attempt=1", rec)
	}

	// Immediate follow-up failure advances to effective attempt=2.
	advanceClock(100 * time.Millisecond)
	if d := retryFn(9, subCmdA, io.EOF); d < 100*time.Millisecond || d > 200*time.Millisecond {
		t.Fatalf("subA follow-up attempt=9 delay = %v, want [100ms, 200ms]", d)
	}
	if rec := logHandler.last(); rec.attempt != 2 {
		t.Fatalf("subA follow-up log = %+v, want effective attempt=2", rec)
	}

	// Jitter produces spread across repeated samples at max backoff.
	seen := make(map[time.Duration]struct{})
	for i := range 20 {
		seen[retryFn(16+i, subCmdA, io.EOF)] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatalf("expected jittered delays to vary across samples, got %v", seen)
	}
}

func TestRedisErrorCategory(t *testing.T) {
	t.Parallel()

	if got := redis.ErrorCategory(nil); got != "" {
		t.Fatalf("ErrorCategory(nil) = %q, want empty", got)
	}
	if got := redis.ErrorCategory(context.Canceled); got != "context_canceled" {
		t.Fatalf("ErrorCategory(Canceled) = %q", got)
	}
	if got := redis.ErrorCategory(context.DeadlineExceeded); got != "context_deadline_exceeded" {
		t.Fatalf("ErrorCategory(DeadlineExceeded) = %q", got)
	}
	if got := redis.ErrorCategory(redis.ErrPubSubBusClosed); got != "pubsub_bus_closed" {
		t.Fatalf("ErrorCategory(ErrPubSubBusClosed) = %q", got)
	}
	if got := redis.ErrorCategory(io.EOF); got != "network" {
		t.Fatalf("ErrorCategory(EOF) = %q, want network", got)
	}
	if got := redis.ErrorCategory(errors.New("opaque failure")); got != "internal" {
		t.Fatalf("ErrorCategory(generic) = %q, want internal", got)
	}

	addr := startRESPHandlerServer(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "GET":
			if len(args) > 1 && args[1] == "noperm" {
				return "-NOPERM this user has no permissions\r\n"
			}
			return "-CUSTOMCODE sensitive-payload-must-not-leak\r\n"
		default:
			return ""
		}
	})
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{addr}
	cfg.MaxRetries = 0
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	rc, err := client.Raw(t.Context())
	if err != nil {
		t.Fatalf("Raw: %v", err)
	}

	nopermErr := rc.Do(t.Context(), rc.B().Get().Key("noperm").Build()).Error()
	if _, ok := errors.AsType[*rueidis.RedisError](nopermErr); !ok {
		t.Fatalf("expected *rueidis.RedisError, got %T (%v)", nopermErr, nopermErr)
	}
	if got := redis.ErrorCategory(nopermErr); got != "redis_noperm" {
		t.Fatalf("ErrorCategory(NOPERM) = %q, want redis_noperm", got)
	}

	unknownProtoErr := rc.Do(t.Context(), rc.B().Get().Key("other").Build()).Error()
	if got := redis.ErrorCategory(unknownProtoErr); got != "redis_protocol_error" {
		t.Fatalf("ErrorCategory(unknown Redis error) = %q, want redis_protocol_error", got)
	}
}

func TestRedisRESP2FallbackCommandsAndPubSub(t *testing.T) {
	t.Parallel()

	addr := startFakeRESP2Server(t)
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{addr}
	cfg.KeyPrefix = "resp2:"
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open(RESP2): %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	if pingErr := client.Ping(t.Context()); pingErr != nil {
		t.Fatalf("RESP2 Ping failed: %v", pingErr)
	}

	store := redis.NewEphemeralStore(client)
	if setErr := store.Set(t.Context(), "k1", []byte("v1"), time.Minute); setErr != nil {
		t.Fatalf("RESP2 Set failed: %v", setErr)
	}
	got, ok, err := store.Get(t.Context(), "k1")
	if err != nil || !ok || string(got) != "v1" {
		t.Fatalf("RESP2 Get = (%q, %v, %v), want (v1, true, nil)", got, ok, err)
	}

	sub, err := client.PubSub().SubscribeSignal(t.Context(), "events")
	if err != nil {
		t.Fatalf("RESP2 SubscribeSignal failed: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	if pubErr := client.Publish(t.Context(), "events", "hello-resp2"); pubErr != nil {
		t.Fatalf("RESP2 Publish failed: %v", pubErr)
	}
	nextCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	sig, err := sub.Next(nextCtx)
	if err != nil || sig.Messages != 1 || sig.Reconnected {
		t.Fatalf("RESP2 Next = (%+v, %v), want ({Messages:1 Reconnected:false}, nil)", sig, err)
	}
}

func startFakeRESP2Server(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake RESP2 server: %v", err)
	}

	var (
		mu       sync.Mutex
		closed   bool
		conns    = make(map[net.Conn]*sync.Mutex)
		kv       = make(map[string]string)
		channels = make(map[string]map[net.Conn]struct{})
		wg       sync.WaitGroup
	)
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		closed = true
		active := make([]net.Conn, 0, len(conns))
		for c := range conns {
			active = append(active, c)
		}
		mu.Unlock()
		for _, c := range active {
			_ = c.Close()
		}
		wg.Wait()
	})

	writeConn := func(c net.Conn, data []byte) bool {
		mu.Lock()
		wmu := conns[c]
		mu.Unlock()
		if wmu == nil {
			return false
		}
		wmu.Lock()
		_, wErr := c.Write(data)
		wmu.Unlock()
		return wErr == nil
	}

	wg.Go(func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				_ = conn.Close()
				return
			}
			conns[conn] = &sync.Mutex{}
			mu.Unlock()
			wg.Go(func() {
				defer func() {
					_ = conn.Close()
					mu.Lock()
					delete(conns, conn)
					for ch, set := range channels {
						delete(set, conn)
						if len(set) == 0 {
							delete(channels, ch)
						}
					}
					mu.Unlock()
				}()
				r := bufio.NewReader(conn)
				for {
					args, rErr := readRESPCommand(r)
					if rErr != nil || len(args) == 0 {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						if !writeConn(conn, []byte("-ERR unknown command 'HELLO'\r\n")) {
							return
						}
					case "PING":
						if !writeConn(conn, []byte("+PONG\r\n")) {
							return
						}
					case "SET":
						if len(args) >= 3 {
							mu.Lock()
							kv[args[1]] = args[2]
							mu.Unlock()
						}
						if !writeConn(conn, []byte("+OK\r\n")) {
							return
						}
					case "GET":
						var val string
						var exists bool
						if len(args) >= 2 {
							mu.Lock()
							val, exists = kv[args[1]]
							mu.Unlock()
						}
						var frame []byte
						if !exists {
							frame = []byte("$-1\r\n")
						} else {
							frame = fmt.Appendf(nil, "$%d\r\n%s\r\n", len(val), val)
						}
						if !writeConn(conn, frame) {
							return
						}
					case "SUBSCRIBE":
						for _, ch := range args[1:] {
							mu.Lock()
							if channels[ch] == nil {
								channels[ch] = make(map[net.Conn]struct{})
							}
							channels[ch][conn] = struct{}{}
							mu.Unlock()
							frame := fmt.Appendf(nil, "*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:1\r\n", len(ch), ch)
							if !writeConn(conn, frame) {
								return
							}
						}
					case "UNSUBSCRIBE":
						for _, ch := range args[1:] {
							mu.Lock()
							if set := channels[ch]; set != nil {
								delete(set, conn)
								if len(set) == 0 {
									delete(channels, ch)
								}
							}
							mu.Unlock()
							frame := fmt.Appendf(nil, "*3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:0\r\n", len(ch), ch)
							if !writeConn(conn, frame) {
								return
							}
						}
					case "PUBLISH":
						if len(args) < 3 {
							return
						}
						ch, payload := args[1], args[2]
						mu.Lock()
						targets := make([]net.Conn, 0, len(channels[ch]))
						for target := range channels[ch] {
							targets = append(targets, target)
						}
						mu.Unlock()
						msgFrame := fmt.Appendf(nil, "*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
						delivered := 0
						for _, target := range targets {
							if writeConn(target, msgFrame) {
								delivered++
							}
						}
						if !writeConn(conn, fmt.Appendf(nil, ":%d\r\n", delivered)) {
							return
						}
					default:
						if !writeConn(conn, []byte("+OK\r\n")) {
							return
						}
					}
				}
			})
		}
	})
	return ln.Addr().String()
}
