package redistest

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/internal/testenv"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

// RedisClusterAddrsEnv names the comma-separated Redis 8 Cluster seed endpoints used by integration tests.
const RedisClusterAddrsEnv = testenv.RedisClusterAddrsEnv

var verifiedRedisClusterCache sync.Map

// TestRedisCluster references an external Redis 8 Cluster fixture shared across tests via random key prefixes.
type TestRedisCluster struct {
	addrs      []string
	username   string
	password   string
	tlsEnabled bool
}

type parsedRedisCluster struct {
	cacheKey   string
	addrs      []string
	username   string
	password   string
	tlsEnabled bool
}

// RequireRedisCluster enforces the external Redis 8 Cluster environment contract (MEMOH_TEST_REDIS_CLUSTER_ADDRS),
// skipping in -short mode or when unset unless MEMOH_REQUIRE_INTEGRATION=1, and failing closed whenever
// the endpoints are set but invalid, unsafe, non-cluster, or unreachable.
func RequireRedisCluster(tb testing.TB) {
	tb.Helper()
	testenv.Gate(tb, "redis-cluster", RedisClusterAddrsEnv, "", verifyExternalRedisClusterAddrs)
}

// OpenRedisCluster validates MEMOH_TEST_REDIS_CLUSTER_ADDRS against loopback and dev-port safety guards,
// verifies live Redis 8 Cluster readiness once per endpoint set, and returns a reusable *TestRedisCluster handle.
func OpenRedisCluster(ctx context.Context) (*TestRedisCluster, error) {
	rawAddrs := strings.TrimSpace(os.Getenv(RedisClusterAddrsEnv))
	if rawAddrs == "" {
		return nil, fmt.Errorf("redistest: %s is not set", RedisClusterAddrsEnv)
	}
	parsed, err := validateAndProbeExternalRedisCluster(ctx, rawAddrs)
	if err != nil {
		return nil, err
	}
	return &TestRedisCluster{
		addrs:      parsed.addrs,
		username:   parsed.username,
		password:   parsed.password,
		tlsEnabled: parsed.tlsEnabled,
	}, nil
}

// ConnectCluster enforces RequireRedisCluster, opens the external Redis 8 Cluster handle,
// and returns it ready for NewConfig and NewClient.
func ConnectCluster(tb testing.TB) *TestRedisCluster {
	tb.Helper()
	RequireRedisCluster(tb)

	tr, err := OpenRedisCluster(tb.Context())
	if err != nil {
		tb.Fatalf("redistest: open external redis cluster: %v", err)
	}
	return tr
}

// Addrs returns a fresh copy of the verified Redis Cluster seed host:port endpoints.
func (r *TestRedisCluster) Addrs() []string {
	if r == nil {
		return nil
	}
	return slices.Clone(r.addrs)
}

// NewConfig returns a ModeCluster redis.Config targeting this cluster with a unique random KeyPrefix.
func (r *TestRedisCluster) NewConfig() redis.Config {
	cfg := redis.DefaultConfig()
	cfg.Mode = redis.ModeCluster
	cfg.Addrs = slices.Clone(r.addrs)
	cfg.Username = r.username
	if r.password != "" {
		cfg.Password = config.NewSecret(r.password)
	}
	cfg.DB = 0
	cfg.TLSEnabled = r.tlsEnabled
	cfg.KeyPrefix = "test:" + randomHexPrefix() + ":"
	return cfg
}

// NewClient opens a ModeCluster *redis.Client with a unique random KeyPrefix, verifies PING,
// and registers tb.Cleanup to remove only keys created under this test's unique prefix before closing.
func (r *TestRedisCluster) NewClient(tb testing.TB) *redis.Client {
	tb.Helper()
	cfg := r.NewConfig()
	client, err := redis.Open(cfg)
	if err != nil {
		tb.Fatalf("redistest: open redis cluster client: %v", err)
	}
	tb.Cleanup(func() {
		cleanupClusterPrefix(client, cfg.KeyPrefix)
		_ = client.Close()
	})
	if err := client.Ping(tb.Context()); err != nil {
		tb.Fatalf("redistest: ping redis cluster at %v: %v", r.addrs, err)
	}
	return client
}

func cleanupClusterPrefix(client *redis.Client, prefix string) {
	if client == nil || prefix == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), redisProbeTimeout)
	defer cancel()
	raw, err := client.Raw(ctx)
	if err != nil {
		return
	}
	pattern := prefix + "*"
	for _, node := range raw.Nodes() {
		var cursor uint64
		for {
			entry, scanErr := node.Do(ctx, node.B().Scan().Cursor(cursor).Match(pattern).Count(256).Build()).AsScanEntry()
			if scanErr != nil {
				break
			}
			for _, k := range entry.Elements {
				_ = node.Do(ctx, node.B().Unlink().Key(k).Build()).Error()
			}
			cursor = entry.Cursor
			if cursor == 0 {
				break
			}
		}
	}
}

// Close is a safe idempotent no-op retained for shared-infrastructure lifecycle symmetry.
func (r *TestRedisCluster) Close(context.Context) error {
	return nil
}

func verifyExternalRedisClusterAddrs(rawAddrs string) error {
	ctx, cancel := context.WithTimeout(context.Background(), redisProbeTimeout)
	defer cancel()
	_, err := validateAndProbeExternalRedisCluster(ctx, rawAddrs)
	return err
}

func validateAndProbeExternalRedisCluster(ctx context.Context, rawAddrs string) (parsedRedisCluster, error) {
	parsed, err := parseAndValidateExternalRedisClusterAddrs(rawAddrs)
	if err != nil {
		return parsedRedisCluster{}, err
	}
	if _, ok := verifiedRedisClusterCache.Load(parsed.cacheKey); ok {
		return parsed, nil
	}
	if err := probeExternalRedisCluster(ctx, parsed); err != nil {
		return parsedRedisCluster{}, err
	}
	verifiedRedisClusterCache.Store(parsed.cacheKey, struct{}{})
	return parsed, nil
}

func parseAndValidateExternalRedisClusterAddrs(rawAddrs string) (parsedRedisCluster, error) {
	trimmed := strings.TrimSpace(rawAddrs)
	if trimmed == "" {
		return parsedRedisCluster{}, fmt.Errorf("redistest: %s is empty", RedisClusterAddrsEnv)
	}

	var out parsedRedisCluster
	seen := make(map[string]struct{})
	for raw := range strings.SplitSeq(trimmed, ",") {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		ep, err := parseClusterEndpoint(item)
		if err != nil {
			return parsedRedisCluster{}, err
		}
		if len(out.addrs) == 0 {
			out.username = ep.username
			out.password = ep.password
			out.tlsEnabled = ep.tlsEnabled
		} else if ep.username != out.username || ep.password != out.password || ep.tlsEnabled != out.tlsEnabled {
			return parsedRedisCluster{}, fmt.Errorf("redistest: %s endpoints must share identical credentials and TLS scheme", RedisClusterAddrsEnv)
		}
		if _, dup := seen[ep.addr]; dup {
			continue
		}
		seen[ep.addr] = struct{}{}
		out.addrs = append(out.addrs, ep.addr)
	}
	if len(out.addrs) == 0 {
		return parsedRedisCluster{}, fmt.Errorf("redistest: %s contains no valid endpoints", RedisClusterAddrsEnv)
	}
	out.cacheKey = fmt.Sprintf("%s|%t|%s", strings.Join(out.addrs, ","), out.tlsEnabled, out.username)
	return out, nil
}

func parseClusterEndpoint(item string) (parsedRedisEndpoint, error) {
	ep, err := parseAndValidateExternalRedisAddr(item)
	if err != nil {
		return parsedRedisEndpoint{}, fmt.Errorf("%s: %w", RedisClusterAddrsEnv, err)
	}
	if ep.db != 0 {
		return parsedRedisEndpoint{}, fmt.Errorf("redistest: %s must use DB 0 in cluster mode, got %d", RedisClusterAddrsEnv, ep.db)
	}
	return ep, nil
}

func probeExternalRedisCluster(ctx context.Context, parsed parsedRedisCluster) error {
	cfg := redis.DefaultConfig()
	cfg.Mode = redis.ModeCluster
	cfg.Addrs = slices.Clone(parsed.addrs)
	cfg.Username = parsed.username
	if parsed.password != "" {
		cfg.Password = config.NewSecret(parsed.password)
	}
	cfg.TLSEnabled = parsed.tlsEnabled

	client, err := redis.Open(cfg)
	if err != nil {
		return fmt.Errorf("redistest: open probe cluster client for %v: %w", parsed.addrs, err)
	}
	defer func() { _ = client.Close() }()

	probeCtx, cancel := context.WithTimeout(ctx, redisProbeTimeout)
	defer cancel()
	rawClient, err := client.Raw(probeCtx)
	if err != nil {
		return fmt.Errorf("redistest: raw probe cluster client for %v: %w", parsed.addrs, err)
	}

	info, err := rawClient.Do(probeCtx, rawClient.B().Info().Section("server").Build()).ToString()
	if err != nil {
		return fmt.Errorf("redistest: INFO server on cluster %v: %w", parsed.addrs, err)
	}
	if !strings.Contains(info, "redis_version:8.") {
		return fmt.Errorf("redistest: expected live Redis 8 cluster at %v, got non-8 INFO server", parsed.addrs)
	}

	clusterInfo, err := rawClient.Do(probeCtx, rawClient.B().ClusterInfo().Build()).ToString()
	if err != nil {
		return fmt.Errorf("redistest: CLUSTER INFO on %v: %w", parsed.addrs, err)
	}
	if !strings.Contains(clusterInfo, "cluster_state:ok") {
		return fmt.Errorf("redistest: redis cluster at %v is not healthy (missing cluster_state:ok)", parsed.addrs)
	}
	if !strings.Contains(clusterInfo, "cluster_slots_assigned:16384") {
		return fmt.Errorf("redistest: redis cluster at %v does not cover all 16384 slots", parsed.addrs)
	}
	return nil
}
