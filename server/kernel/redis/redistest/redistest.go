// Package redistest connects integration tests to an external Redis 8 server (MEMOH_TEST_REDIS_ADDR)
// with per-test KeyPrefix isolation and provides thread-safe in-memory Redis test fakes such as FakeRateLimiter.
package redistest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/internal/testenv"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

// RedisAddrEnv names the external Redis 8 host:port (or redis:// URL) endpoint used by integration tests.
const RedisAddrEnv = testenv.RedisAddrEnv

const (
	defaultDevRedisPort   = "16379"
	defaultRedisPort      = "6379"
	devRedisPortEnv       = "DEV_REDIS_PORT"
	redisProbeTimeout     = 3 * time.Second
	randomPrefixByteCount = 8
)

var verifiedRedisCache sync.Map

// TestRedis references an external Redis 8 server shared across tests using unique random key prefixes.
type TestRedis struct {
	addr       string
	username   string
	password   string
	db         int
	tlsEnabled bool
}

type parsedRedisEndpoint struct {
	raw        string
	host       string
	port       string
	addr       string
	username   string
	password   string
	db         int
	tlsEnabled bool
}

// RequireRedis enforces the external Redis 8 environment contract (MEMOH_TEST_REDIS_ADDR),
// skipping in -short mode or when unset unless MEMOH_REQUIRE_INTEGRATION=1, and failing closed
// whenever the address is set but invalid, unsafe, or unreachable.
func RequireRedis(tb testing.TB) {
	tb.Helper()
	testenv.Gate(tb, "redis", RedisAddrEnv, "", verifyExternalRedisAddr)
}

// OpenRedis validates MEMOH_TEST_REDIS_ADDR against the 3-layer safety guard, verifies live Redis 8
// reachability once per endpoint, and returns a reusable *TestRedis handle.
func OpenRedis(ctx context.Context) (*TestRedis, error) {
	rawAddr := strings.TrimSpace(os.Getenv(RedisAddrEnv))
	if rawAddr == "" {
		return nil, fmt.Errorf("redistest: %s is not set", RedisAddrEnv)
	}
	parsed, err := validateAndProbeExternalRedis(ctx, rawAddr)
	if err != nil {
		return nil, err
	}
	return &TestRedis{
		addr:       parsed.addr,
		username:   parsed.username,
		password:   parsed.password,
		db:         parsed.db,
		tlsEnabled: parsed.tlsEnabled,
	}, nil
}

// Connect enforces RequireRedis, opens the external Redis 8 handle, and returns it ready for NewClient/NewConfig.
func Connect(tb testing.TB) *TestRedis {
	tb.Helper()
	RequireRedis(tb)

	tr, err := OpenRedis(tb.Context())
	if err != nil {
		tb.Fatalf("redistest: open external redis: %v", err)
	}
	return tr
}

// Addr returns the host:port endpoint of the backing external Redis 8 server.
func (r *TestRedis) Addr() string {
	return r.addr
}

// NewConfig returns a redis.Config targeting this server with a unique random KeyPrefix for test isolation.
func (r *TestRedis) NewConfig() redis.Config {
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{r.addr}
	cfg.Username = r.username
	if r.password != "" {
		cfg.Password = config.NewSecret(r.password)
	}
	cfg.DB = r.db
	cfg.TLSEnabled = r.tlsEnabled
	cfg.KeyPrefix = "test:" + randomHexPrefix() + ":"
	return cfg
}

// NewClient opens a *redis.Client with a unique random KeyPrefix, verifies PING, and registers tb.Cleanup to close it.
func (r *TestRedis) NewClient(tb testing.TB) *redis.Client {
	tb.Helper()
	client, err := redis.Open(r.NewConfig())
	if err != nil {
		tb.Fatalf("redistest: open redis client: %v", err)
	}
	tb.Cleanup(func() { _ = client.Close() })
	if err := client.Ping(tb.Context()); err != nil {
		tb.Fatalf("redistest: ping redis at %s: %v", r.addr, err)
	}
	return client
}

// Close is a safe idempotent no-op retained for shared-infrastructure lifecycle symmetry.
func (r *TestRedis) Close(context.Context) error {
	return nil
}

func verifyExternalRedisAddr(rawAddr string) error {
	ctx, cancel := context.WithTimeout(context.Background(), redisProbeTimeout)
	defer cancel()
	_, err := validateAndProbeExternalRedis(ctx, rawAddr)
	return err
}

func validateAndProbeExternalRedis(ctx context.Context, rawAddr string) (parsedRedisEndpoint, error) {
	parsed, err := parseAndValidateExternalRedisAddr(rawAddr)
	if err != nil {
		return parsedRedisEndpoint{}, err
	}
	if _, ok := verifiedRedisCache.Load(parsed.raw); ok {
		return parsed, nil
	}
	if err := probeExternalRedisServer(ctx, parsed); err != nil {
		return parsedRedisEndpoint{}, err
	}
	verifiedRedisCache.Store(parsed.raw, struct{}{})
	return parsed, nil
}

func parseAndValidateExternalRedisAddr(rawAddr string) (parsedRedisEndpoint, error) {
	trimmed := strings.TrimSpace(rawAddr)
	if trimmed == "" {
		return parsedRedisEndpoint{}, fmt.Errorf("redistest: %s is empty", RedisAddrEnv)
	}
	parsed, err := parseRedisEndpoint(trimmed)
	if err != nil {
		return parsedRedisEndpoint{}, err
	}
	if os.Getenv(testenv.AllowRemoteRedisEnv) != "1" && !testenv.IsLoopbackHost(parsed.host) {
		return parsedRedisEndpoint{}, fmt.Errorf("redistest: refusing non-loopback redis host %q (set %s=1 to override)", parsed.host, testenv.AllowRemoteRedisEnv)
	}
	if err := rejectDevRedisPort(parsed.port); err != nil {
		return parsedRedisEndpoint{}, err
	}
	return parsed, nil
}

func parseRedisEndpoint(trimmed string) (parsedRedisEndpoint, error) {
	if strings.Contains(trimmed, "://") {
		return parseRedisURL(trimmed)
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil || host == "" || port == "" {
		return parsedRedisEndpoint{}, fmt.Errorf("redistest: invalid %s %q (expected host:port or redis:// URL)", RedisAddrEnv, trimmed)
	}
	return parsedRedisEndpoint{
		raw:  trimmed,
		host: host,
		port: port,
		addr: net.JoinHostPort(host, port),
	}, nil
}

func parseRedisURL(trimmed string) (parsedRedisEndpoint, error) {
	u, err := url.Parse(trimmed)
	if err != nil {
		return parsedRedisEndpoint{}, fmt.Errorf("redistest: parse %s URL: %w", RedisAddrEnv, err)
	}
	if u.Scheme != "redis" && u.Scheme != "rediss" {
		return parsedRedisEndpoint{}, fmt.Errorf("redistest: %s scheme %q must be redis or rediss", RedisAddrEnv, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return parsedRedisEndpoint{}, fmt.Errorf("redistest: %s URL must specify a host", RedisAddrEnv)
	}
	port := u.Port()
	if port == "" {
		port = defaultRedisPort
	}
	dbIndex, err := parseRedisDBPath(u.Path)
	if err != nil {
		return parsedRedisEndpoint{}, err
	}
	var user, pw string
	if u.User != nil {
		user = u.User.Username()
		pw, _ = u.User.Password()
	}
	return parsedRedisEndpoint{
		raw:        trimmed,
		host:       host,
		port:       port,
		addr:       net.JoinHostPort(host, port),
		username:   user,
		password:   pw,
		db:         dbIndex,
		tlsEnabled: u.Scheme == "rediss",
	}, nil
}

func parseRedisDBPath(rawPath string) (int, error) {
	trimmed := strings.TrimPrefix(rawPath, "/")
	if trimmed == "" {
		return 0, nil
	}
	dbIndex, err := strconv.Atoi(trimmed)
	if err != nil || dbIndex < 0 {
		return 0, fmt.Errorf("redistest: invalid Redis DB index %q in %s", trimmed, RedisAddrEnv)
	}
	return dbIndex, nil
}

func rejectDevRedisPort(port string) error {
	if port == defaultDevRedisPort {
		return fmt.Errorf("redistest: refusing dev Redis port %s; point %s at dedicated test infrastructure", port, RedisAddrEnv)
	}
	if devPort := strings.TrimSpace(os.Getenv(devRedisPortEnv)); devPort != "" && port == devPort {
		return fmt.Errorf("redistest: refusing %s=%s; point %s at dedicated test infrastructure", devRedisPortEnv, devPort, RedisAddrEnv)
	}
	return nil
}

func probeExternalRedisServer(ctx context.Context, parsed parsedRedisEndpoint) error {
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{parsed.addr}
	cfg.Username = parsed.username
	if parsed.password != "" {
		cfg.Password = config.NewSecret(parsed.password)
	}
	cfg.DB = parsed.db
	cfg.TLSEnabled = parsed.tlsEnabled

	client, err := redis.Open(cfg)
	if err != nil {
		return fmt.Errorf("redistest: open probe client for %s: %w", parsed.addr, err)
	}
	defer func() { _ = client.Close() }()

	probeCtx, cancel := context.WithTimeout(ctx, redisProbeTimeout)
	defer cancel()
	rawClient, err := client.Raw(probeCtx)
	if err != nil {
		return fmt.Errorf("redistest: raw probe client for %s: %w", parsed.addr, err)
	}
	info, err := rawClient.Do(probeCtx, rawClient.B().Info().Section("server").Build()).ToString()
	if err != nil {
		return fmt.Errorf("redistest: INFO server at %s: %w", parsed.addr, err)
	}
	if !strings.Contains(info, "redis_version:8.") {
		return fmt.Errorf("redistest: expected live Redis 8 server at %s, got non-8 INFO server", parsed.addr)
	}
	return nil
}

func randomHexPrefix() string {
	buf := make([]byte, randomPrefixByteCount)
	if _, err := rand.Read(buf); err != nil {
		panic("redistest: crypto/rand read failed: " + err.Error())
	}
	return hex.EncodeToString(buf)
}
