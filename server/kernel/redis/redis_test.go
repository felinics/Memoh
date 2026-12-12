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
	"math/big"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type fakePubSubBroker struct {
	addr         string
	subscribedCh chan string
	mu           sync.Mutex
	subs         map[string][]net.Conn
	published    []string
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
	if _, ok := singleClient.Raw().(*goredis.Client); !ok {
		t.Fatalf("expected *goredis.Client for single node, got %T", singleClient.Raw())
	}
	if got := singleClient.Key("session:1"); got != "app:test:session:1" {
		t.Fatalf("unexpected Key prefixing: %q", got)
	}

	clusterCfg := redis.DefaultConfig()
	clusterCfg.Addrs = []string{"127.0.0.1:7001", "127.0.0.1:7002"}
	clusterClient, err := redis.Open(clusterCfg)
	if err != nil {
		t.Fatalf("Open(clusterCfg) failed: %v", err)
	}
	t.Cleanup(func() { _ = clusterClient.Close() })
	if _, ok := clusterClient.Raw().(*goredis.ClusterClient); !ok {
		t.Fatalf("expected *goredis.ClusterClient for multi-addr cluster, got %T", clusterClient.Raw())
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

	// MinIdleConns > PoolSize must fail.
	badPool := redis.DefaultConfig()
	badPool.MinIdleConns = badPool.PoolSize + 1
	if err := badPool.Validate(); err == nil {
		t.Fatal("expected error when min_idle_conns > pool_size")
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
	cfg.MinIdleConns = 0
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	parentCtx, parentSpan := tp.Tracer("test").Start(t.Context(), "auth_flow")
	if err := client.Raw().Set(parentCtx, client.Key("otp:user-1"), "otp-secret-998877", time.Minute).Err(); err != nil {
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

	rawClient, ok := client.Raw().(*goredis.Client)
	if !ok {
		t.Fatalf("expected *goredis.Client, got %T", client.Raw())
	}
	tlsCfg := rawClient.Options().TLSConfig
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
	tls12Raw, ok := tls12Client.Raw().(*goredis.Client)
	if !ok {
		t.Fatalf("expected *goredis.Client, got %T", tls12Client.Raw())
	}
	if got := tls12Raw.Options().TLSConfig.MinVersion; got != tls.VersionTLS12 {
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
				serveFakeRESPConn(c)
			}(conn)
		}
	}()

	liveCfg := redis.DefaultConfig()
	liveCfg.Addrs = []string{tlsLn.Addr().String()}
	liveCfg.TLSEnabled = true
	liveCfg.TLSServerName = "localhost"
	liveCfg.TLSConfig = &tls.Config{RootCAs: roots}
	liveCfg.MinIdleConns = 0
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

	broker := startFakePubSubRESPServer(t)

	prefixedCfg := redis.DefaultConfig()
	prefixedCfg.Addrs = []string{broker.addr}
	prefixedCfg.KeyPrefix = "env:prod:"
	prefixedCfg.MinIdleConns = 0
	prefixedClient, err := redis.Open(prefixedCfg)
	if err != nil {
		t.Fatalf("redis.Open(prefixed): %v", err)
	}
	t.Cleanup(func() { _ = prefixedClient.Close() })

	subCtx, cancelSub := context.WithCancel(t.Context())
	defer cancelSub()

	receivedCh := make(chan string, 4)
	loopDone := make(chan error, 1)
	go func() {
		loopDone <- prefixedClient.SubscribeLoop(subCtx, "flags:updated", func(_ context.Context, payload string) {
			receivedCh <- payload
		}, nil)
	}()

	// Wait until SUBSCRIBE has been recorded by the fake broker.
	select {
	case subTopic := <-broker.subscribedCh:
		if subTopic != "env:prod:flags:updated" {
			t.Fatalf("SUBSCRIBE topic = %q, want env:prod:flags:updated", subTopic)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SUBSCRIBE command")
	}

	if pubErr := prefixedClient.Publish(t.Context(), "flags:updated", "rev-42"); pubErr != nil {
		t.Fatalf("Publish(unprefixed topic): %v", pubErr)
	}
	if pubErr := prefixedClient.Publish(t.Context(), prefixedClient.Key("flags:updated"), "rev-43"); pubErr != nil {
		t.Fatalf("Publish(already-prefixed topic): %v", pubErr)
	}

	gotMsgs := make([]string, 0, 2)
	for range 2 {
		select {
		case msg := <-receivedCh:
			gotMsgs = append(gotMsgs, msg)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for pub/sub messages (got %v)", gotMsgs)
		}
	}
	if !slices.Equal(gotMsgs, []string{"rev-42", "rev-43"}) {
		t.Fatalf("received payloads = %v, want [rev-42 rev-43]", gotMsgs)
	}

	cancelSub()
	select {
	case loopErr := <-loopDone:
		if loopErr != nil && !errors.Is(loopErr, context.Canceled) {
			t.Fatalf("SubscribeLoop unexpected exit error: %v", loopErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SubscribeLoop did not exit after context cancel")
	}

	// Empty KeyPrefix leaves topic unmodified.
	rawCfg := redis.DefaultConfig()
	rawCfg.Addrs = []string{broker.addr}
	rawCfg.KeyPrefix = ""
	rawCfg.MinIdleConns = 0
	rawClient, err := redis.Open(rawCfg)
	if err != nil {
		t.Fatalf("redis.Open(raw): %v", err)
	}
	t.Cleanup(func() { _ = rawClient.Close() })
	if pubErr := rawClient.Publish(t.Context(), "plain:topic", "hello"); pubErr != nil {
		t.Fatalf("Publish(empty prefix): %v", pubErr)
	}

	wantPublished := []string{"env:prod:flags:updated", "env:prod:flags:updated", "plain:topic"}
	if got := broker.publishedTopics(); !slices.Equal(got, wantPublished) {
		t.Fatalf("published topics = %v, want %v", got, wantPublished)
	}
}

func (b *fakePubSubBroker) publishedTopics() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.published)
}

func startFakePubSubRESPServer(t *testing.T) *fakePubSubBroker {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake pubsub RESP server: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	broker := &fakePubSubBroker{
		addr:         ln.Addr().String(),
		subscribedCh: make(chan string, 8),
		subs:         make(map[string][]net.Conn),
	}
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go broker.serveConn(conn)
		}
	}()
	return broker
}

func (b *fakePubSubBroker) serveConn(c net.Conn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	for {
		args, err := readRESPCommand(r)
		if err != nil || len(args) == 0 {
			return
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "HELLO":
			// Force RESP2 fallback so standard *3 pub/sub frames are consumed cleanly.
			if _, wErr := c.Write([]byte("-ERR unknown command 'HELLO'\r\n")); wErr != nil {
				return
			}
		case "SUBSCRIBE":
			if len(args) < 2 {
				return
			}
			ch := args[1]
			b.mu.Lock()
			b.subs[ch] = append(b.subs[ch], c)
			b.mu.Unlock()
			ack := fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:1\r\n", len(ch), ch)
			if _, wErr := c.Write([]byte(ack)); wErr != nil {
				return
			}
			select {
			case b.subscribedCh <- ch:
			default:
			}
		case "PUBLISH":
			if len(args) < 3 {
				return
			}
			ch, payload := args[1], args[2]
			b.mu.Lock()
			b.published = append(b.published, ch)
			targets := slices.Clone(b.subs[ch])
			b.mu.Unlock()
			frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
			for _, subConn := range targets {
				_, _ = subConn.Write([]byte(frame))
			}
			if _, wErr := fmt.Fprintf(c, ":%d\r\n", len(targets)); wErr != nil {
				return
			}
		case "PING":
			if _, wErr := c.Write([]byte("+PONG\r\n")); wErr != nil {
				return
			}
		default:
			if _, wErr := c.Write([]byte("+OK\r\n")); wErr != nil {
				return
			}
		}
	}
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("unexpected RESP line %q", line)
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := range n {
		szLine, err := r.ReadString('\n')
		if err != nil || !strings.HasPrefix(szLine, "$") {
			return nil, fmt.Errorf("unexpected bulk size line %q: %w", szLine, err)
		}
		sz, err := strconv.Atoi(strings.TrimSpace(szLine[1:]))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:sz])
	}
	return args, nil
}

// startFakeRESPServer runs a minimal in-process RESP responder replying +OK to every command
// (including HELLO/CLIENT SETINFO/SET) so redisotel hooks can be verified offline.
func startFakeRESPServer(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake RESP server: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				serveFakeRESPConn(c)
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func serveFakeRESPConn(c net.Conn) {
	r := bufio.NewReader(c)
	for {
		line, readErr := r.ReadString('\n')
		if readErr != nil {
			return
		}
		var firstCmd string
		if strings.HasPrefix(line, "*") {
			n, convErr := strconv.Atoi(strings.TrimSpace(line[1:]))
			if convErr != nil {
				return
			}
			for idx := range n {
				szLine, err1 := r.ReadString('\n')
				if err1 != nil || !strings.HasPrefix(szLine, "$") {
					return
				}
				sz, err2 := strconv.Atoi(strings.TrimSpace(szLine[1:]))
				if err2 != nil {
					return
				}
				buf := make([]byte, sz+2)
				if _, err3 := io.ReadFull(r, buf); err3 != nil {
					return
				}
				if idx == 0 {
					firstCmd = strings.ToUpper(string(buf[:sz]))
				}
			}
		}
		reply := "+OK\r\n"
		if firstCmd == "HELLO" {
			reply = "%0\r\n"
		}
		if _, writeErr := c.Write([]byte(reply)); writeErr != nil {
			return
		}
	}
}
