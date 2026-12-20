package redis_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestMemoryRateLimiterGCRAWindowAndFallback(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		limiter := redis.NewMemoryRateLimiter()
		ctx := t.Context()

		if _, err := limiter.Allow(ctx, "", 3, time.Second); err == nil {
			t.Fatal("expected empty key error")
		}
		if _, err := limiter.Allow(ctx, "k", 0, time.Second); err == nil {
			t.Fatal("expected non-positive limit error")
		}
		if _, err := limiter.Allow(ctx, "k", 3, 0); err == nil {
			t.Fatal("expected non-positive window error")
		}

		// 3 requests per 3s: burst of 3 allowed immediately, 4th rejected with RetryAfter == 1s.
		for i, wantRem := range []int64{2, 1, 0} {
			res, err := limiter.Allow(ctx, "otp:ip:198.51.100.1", 3, 3*time.Second)
			if err != nil {
				t.Fatalf("Allow #%d failed: %v", i+1, err)
			}
			if !res.Allowed || res.Remaining != wantRem || res.RetryAfter != 0 {
				t.Fatalf("Allow #%d = %+v, want Allowed=true Remaining=%d RetryAfter=0", i+1, res, wantRem)
			}
		}

		denied, err := limiter.Allow(ctx, "otp:ip:198.51.100.1", 3, 3*time.Second)
		if err != nil {
			t.Fatalf("Allow #4 failed: %v", err)
		}
		if denied.Allowed || denied.Remaining != 0 || denied.RetryAfter != time.Second {
			t.Fatalf("Allow #4 = %+v, want Allowed=false Remaining=0 RetryAfter=1s", denied)
		}

		// Distinct key has independent quota.
		other, err := limiter.Allow(ctx, "otp:ip:198.51.100.2", 3, 3*time.Second)
		if err != nil || !other.Allowed || other.Remaining != 2 {
			t.Fatalf("independent key unexpected result: %+v, err=%v", other, err)
		}

		// Advance fake synctest clock by 1s -> 1 cell recovers instantaneously!
		time.Sleep(time.Second)
		recovered, err := limiter.Allow(ctx, "otp:ip:198.51.100.1", 3, 3*time.Second)
		if err != nil || !recovered.Allowed {
			t.Fatalf("expected cell recovery after 1s, got %+v, err=%v", recovered, err)
		}

		// Nil Redis client falls back cleanly to MemoryRateLimiter.
		fallback := redis.NewRateLimiter(nil)
		res, err := fallback.Allow(ctx, "fallback:key", 2, time.Minute)
		if err != nil || !res.Allowed || res.Remaining != 1 {
			t.Fatalf("nil-client fallback unexpected result: %+v, err=%v", res, err)
		}
	})
}

func TestMemoryRateLimiterBoundedUnderKeyFloodAndPreservesThrottledKey(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	limiter := redis.NewMemoryRateLimiterWithClock(func() time.Time { return now })
	ctx := t.Context()

	const (
		targetKey = "login:email:victim@example.com"
		maxKeys   = 4096
		floodKeys = 20000
	)

	// Exhaust quota on targetKey so its TAT sits at the far end of the 10m window.
	for i := range 5 {
		res, err := limiter.Allow(ctx, targetKey, 5, 10*time.Minute)
		if err != nil || !res.Allowed {
			t.Fatalf("target Allow #%d = (%+v, %v), want allowed", i+1, res, err)
		}
	}
	if denied, err := limiter.Allow(ctx, targetKey, 5, 10*time.Minute); err != nil || denied.Allowed {
		t.Fatalf("expected targetKey throttled after burst, got (%+v, %v)", denied, err)
	}

	// Flood 20,000 distinct single-hit keys inside the same window; memory must stay strictly
	// capped at 4096 with O(log K) updates and targetKey must NOT be evicted by lower-TAT flood keys.
	for i := range floodKeys {
		res, err := limiter.Allow(ctx, fmt.Sprintf("login:email:flood-%d@example.com", i), 5, 10*time.Minute)
		if err != nil || !res.Allowed {
			t.Fatalf("flood key #%d = (%+v, %v), want allowed", i, res, err)
		}
		if got := limiter.TrackedKeyCountForTest(); got > maxKeys {
			t.Fatalf("tracked keys grew to %d > cap %d at flood iteration %d", got, maxKeys, i)
		}
	}
	if got := limiter.TrackedKeyCountForTest(); got != maxKeys {
		t.Fatalf("tracked keys after flood = %d, want %d", got, maxKeys)
	}

	if stillDenied, err := limiter.Allow(ctx, targetKey, 5, 10*time.Minute); err != nil || stillDenied.Allowed {
		t.Fatalf("throttled targetKey was unexpectedly evicted by key flood: (%+v, %v)", stillDenied, err)
	}

	// After the window expires, amortized pruning reclaims expired entries cleanly and targetKey recovers.
	now = now.Add(11 * time.Minute)
	beforePrune := limiter.TrackedKeyCountForTest()
	if res, err := limiter.Allow(ctx, "login:email:post-expiry@example.com", 5, 10*time.Minute); err != nil || !res.Allowed {
		t.Fatalf("post-expiry Allow = (%+v, %v), want allowed", res, err)
	}
	if afterPrune := limiter.TrackedKeyCountForTest(); afterPrune >= beforePrune {
		t.Fatalf("expected amortized expiry pruning to shrink tracked keys: before=%d after=%d", beforePrune, afterPrune)
	}
	if recovered, err := limiter.Allow(ctx, targetKey, 5, 10*time.Minute); err != nil || !recovered.Allowed {
		t.Fatalf("expected targetKey recovery after window expiry, got (%+v, %v)", recovered, err)
	}
}

func TestRedisRateLimiterDelegatesWithConfiguredKeyPrefix(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		seenKeys []string
		callSeq  int
	)
	addr := startFakeEvalRESPServer(t, func(evalKey string) []string {
		mu.Lock()
		defer mu.Unlock()
		seenKeys = append(seenKeys, evalKey)
		callSeq++
		if callSeq <= 2 {
			rem := int64(2 - callSeq)
			return []string{":1\r\n", fmt.Sprintf(":%d\r\n", rem), "$2\r\n-1\r\n", "$1\r\n1\r\n"}
		}
		return []string{":0\r\n", ":0\r\n", "$3\r\n0.5\r\n", "$1\r\n1\r\n"}
	})

	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{addr}
	cfg.KeyPrefix = "cell1:api:"
	cfg.MinIdleConns = 0
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	rl := redis.NewRateLimiter(client)
	ctx := t.Context()

	r1, err := rl.Allow(ctx, "auth:otp:ip:203.0.113.9", 2, time.Minute)
	if err != nil || !r1.Allowed || r1.Remaining != 1 || r1.RetryAfter != 0 {
		t.Fatalf("1st Redis Allow = %+v, err=%v", r1, err)
	}
	r2, err := rl.Allow(ctx, "auth:otp:ip:203.0.113.9", 2, time.Minute)
	if err != nil || !r2.Allowed || r2.Remaining != 0 {
		t.Fatalf("2nd Redis Allow = %+v, err=%v", r2, err)
	}
	r3, err := rl.Allow(ctx, "auth:otp:ip:203.0.113.9", 2, time.Minute)
	if err != nil || r3.Allowed || r3.RetryAfter != 500*time.Millisecond {
		t.Fatalf("3rd Redis Allow = %+v, err=%v (want RetryAfter=500ms)", r3, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenKeys) == 0 || seenKeys[0] != "rate:cell1:api:auth:otp:ip:203.0.113.9" {
		t.Fatalf("expected redis_rate key prefixed with client.Key, got %v", seenKeys)
	}
}

func startFakeEvalRESPServer(t *testing.T, onEval func(key string) []string) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake eval RESP server: %v", err)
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
				r := bufio.NewReader(c)
				for {
					line, readErr := r.ReadString('\n')
					if readErr != nil {
						return
					}
					var args []string
					if strings.HasPrefix(line, "*") {
						n, convErr := strconv.Atoi(strings.TrimSpace(line[1:]))
						if convErr != nil {
							return
						}
						for range n {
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
							args = append(args, string(buf[:sz]))
						}
					}
					if len(args) == 0 {
						continue
					}
					cmd := strings.ToUpper(args[0])
					switch cmd {
					case "HELLO":
						_, _ = c.Write([]byte("%0\r\n"))
					case "EVAL", "EVALSHA", "EVAL_RO", "EVALSHA_RO":
						var evalKey string
						if len(args) >= 4 {
							evalKey = args[3]
						}
						elems := onEval(evalKey)
						var resp strings.Builder
						fmt.Fprintf(&resp, "*%d\r\n", len(elems))
						for _, e := range elems {
							resp.WriteString(e)
						}
						_, _ = c.Write([]byte(resp.String()))
					default:
						_, _ = c.Write([]byte("+OK\r\n"))
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func TestRateLimiterEmitsDecisionsAndSemConvRedisMetrics(t *testing.T) {
	t.Parallel()

	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	t.Cleanup(func() {
		_ = mp.Shutdown(context.WithoutCancel(t.Context()))
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
	})

	// 1. MemoryRateLimiter emits allowed and throttled with bounded bucket.
	memLimiter := redis.NewMemoryRateLimiterWithMeterProvider(mp)
	for range 2 {
		if res, err := memLimiter.Allow(t.Context(), "mem_otp:ip:198.51.100.9", 1, time.Minute); err != nil {
			t.Fatalf("memLimiter.Allow failed: %v", err)
		} else {
			_ = res
		}
	}

	// 2. Redis RateLimiter emits allowed, throttled, and error outcomes + semconv metrics.
	var callSeq int
	addr := startFakeEvalRESPServer(t, func(string) []string {
		callSeq++
		switch callSeq {
		case 1:
			return []string{":1\r\n", ":0\r\n", "$2\r\n-1\r\n", "$1\r\n1\r\n"}
		case 2:
			return []string{":0\r\n", ":0\r\n", "$1\r\n1\r\n", "$1\r\n1\r\n"}
		default:
			return nil
		}
	})

	var logBuf bytes.Buffer
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{addr}
	cfg.MinIdleConns = 0
	cfg.MaxRetries = 0
	cfg.MeterProvider = mp
	cfg.TracerProvider = tp
	cfg.Logger = telemetry.NewLogger(&logBuf, slog.LevelWarn)
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	rl := redis.NewRateLimiter(client)
	if res, err := rl.Allow(t.Context(), "support_webhook:tenant:tnt_1", 1, time.Minute); err != nil || !res.Allowed {
		t.Fatalf("1st redis Allow = (%+v, %v)", res, err)
	}
	if res, err := rl.Allow(t.Context(), "support_webhook:tenant:tnt_1", 1, time.Minute); err != nil || res.Allowed {
		t.Fatalf("2nd redis Allow = (%+v, %v)", res, err)
	}

	// Collect before closing client so redisotel's async pool callback reports semconv monotonic counters.
	var preCloseRM metricdata.ResourceMetrics
	if err := metricReader.Collect(t.Context(), &preCloseRM); err != nil {
		t.Fatalf("Collect pre-close metrics: %v", err)
	}
	var sawSemConvMonotonic bool
	for _, sm := range preCloseRM.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "db.client.connections.hits", "db.client.connections.misses", "db.client.connections.waits", "db.client.connections.timeouts":
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok && sum.IsMonotonic {
					sawSemConvMonotonic = true
				}
			}
		}
	}

	// Close the client to force an error outcome on the 3rd call.
	_ = client.Close()
	if _, err := rl.Allow(t.Context(), "support_webhook:tenant:tnt_1", 1, time.Minute); err == nil {
		t.Fatal("expected error after client close")
	}
	if !strings.Contains(logBuf.String(), "redis_ratelimit_fallback") || !strings.Contains(logBuf.String(), "support_webhook") {
		t.Fatalf("expected WARN log for redis_ratelimit_fallback, got: %s", logBuf.String())
	}

	var rm metricdata.ResourceMetrics
	if err := metricReader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect metrics: %v", err)
	}

	counts := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "ratelimit.decisions" {
				if m.Unit != "{decision}" {
					t.Fatalf("ratelimit.decisions Unit = %q, want {decision}", m.Unit)
				}
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("unexpected ratelimit.decisions data type %T", m.Data)
				}
				for _, dp := range sum.DataPoints {
					b, _ := dp.Attributes.Value("bucket")
					o, _ := dp.Attributes.Value("outcome")
					counts[b.AsString()+"/"+o.AsString()] = dp.Value
				}
			}
		}
	}

	for _, wantKey := range []string{
		"mem_otp/allowed",
		"mem_otp/throttled",
		"support_webhook/allowed",
		"support_webhook/throttled",
		"support_webhook/error",
	} {
		if counts[wantKey] != 1 {
			t.Fatalf("expected ratelimit.decisions[%s]=1, got counts=%+v", wantKey, counts)
		}
	}
	if !sawSemConvMonotonic {
		t.Fatal("expected monotonic Sum[int64] on redisotel connection pool metrics from WithSemConvCompliantMetrics(true)")
	}
	if len(memExp.GetSpans()) == 0 {
		t.Fatal("expected injected TracerProvider to record Redis spans")
	}
}
