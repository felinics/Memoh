package redistest_test

import (
	"strings"
	"testing"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestExternalRedisClusterAddrsSafetyGuards(t *testing.T) {
	cases := []struct {
		name        string
		addrs       string
		allowRemote string
		devPort     string
		wantErr     string
	}{
		{
			name:    "rejects_empty_addrs",
			addrs:   "",
			wantErr: redistest.RedisClusterAddrsEnv,
		},
		{
			name:    "rejects_malformed_addr",
			addrs:   "not-a-host-port",
			wantErr: "invalid",
		},
		{
			name:    "rejects_remote_host_by_default",
			addrs:   "127.0.0.1:26381,redis-cluster.example.com:6379",
			wantErr: "non-loopback",
		},
		{
			name:    "rejects_default_dev_port_16379",
			addrs:   "127.0.0.1:16379,127.0.0.1:26382",
			wantErr: "16379",
		},
		{
			name:    "rejects_worktree_dev_redis_port",
			addrs:   "127.0.0.1:17379,127.0.0.1:26382",
			devPort: "17379",
			wantErr: "DEV_REDIS_PORT",
		},
		{
			name:    "rejects_non_zero_db_in_cluster_url",
			addrs:   "redis://127.0.0.1:26381/1",
			wantErr: "DB 0",
		},
		{
			name:    "rejects_mismatched_tls_schemes",
			addrs:   "redis://127.0.0.1:26381,rediss://127.0.0.1:26382",
			wantErr: "identical credentials and TLS scheme",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(redistest.RedisClusterAddrsEnv, tc.addrs)
			t.Setenv("MEMOH_TEST_ALLOW_REMOTE_REDIS", tc.allowRemote)
			t.Setenv("DEV_REDIS_PORT", tc.devPort)

			_, err := redistest.OpenRedisCluster(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("OpenRedisCluster err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestRedis8ClusterLive_SameSlotLuaAndCrossSlotGuard(t *testing.T) {
	t.Parallel()
	cluster := redistest.ConnectCluster(t)

	cfg := cluster.NewConfig()
	if cfg.Mode != redis.ModeCluster || len(cfg.Addrs) == 0 || cfg.DB != 0 {
		t.Fatalf("unexpected cluster config: %+v", cfg)
	}

	client := cluster.NewClient(t)
	raw, err := client.Raw(t.Context())
	if err != nil {
		t.Fatalf("cluster Raw: %v", err)
	}

	// Verify same-slot multi-key Lua succeeds across multiple hash-tag buckets spanning cluster masters.
	sameSlotScript := rueidis.NewLuaScript(`
		redis.call("SET", KEYS[1], ARGV[1], "EX", 30)
		redis.call("SET", KEYS[2], ARGV[2], "EX", 30)
		return {redis.call("GET", KEYS[1]), redis.call("GET", KEYS[2])}
	`)
	for _, tag := range []string{"{s0}", "{s1}", "{s2}", "{s17}", "{s42}", "{s99}"} {
		keys := []string{client.Key(tag + ":a"), client.Key(tag + ":b")}
		vals, execErr := sameSlotScript.Exec(t.Context(), raw, keys, []string{"v1", "v2"}).AsStrSlice()
		if execErr != nil {
			t.Fatalf("same-slot Lua for %s failed: %v", tag, execErr)
		}
		if len(vals) != 2 || vals[0] != "v1" || vals[1] != "v2" {
			t.Fatalf("same-slot Lua for %s = %v, want [v1 v2]", tag, vals)
		}
	}

	// Verify rueidis ModeCluster strictly rejects cross-slot multi-key Lua commands.
	crossSlotKeys := []string{client.Key("{slot-alpha}:a"), client.Key("{slot-beta}:b")}
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected rueidis ModeCluster to panic on cross-slot multi-key Lua invocation")
			}
		}()
		_ = sameSlotScript.Exec(t.Context(), raw, crossSlotKeys, []string{"x", "y"}).Error()
	}()
}
