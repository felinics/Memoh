package redis_test

import (
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestKeyPrefixReservesHashTagsOnlyInClusterMode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode   redis.Mode
		prefix string
		reject bool
	}{
		{redis.ModeCluster, "cell:{tag}:", true},
		{redis.ModeCluster, "cell:{", true},
		{redis.ModeCluster, "cell:}", true},
		{redis.ModeCluster, "cell:{}:", true},
		{redis.ModeCluster, "cell:", false},
		{redis.ModeCluster, "", false},
		{redis.ModeSentinel, "cell:{tag}:", false},
		{redis.ModeStandalone, "cell:{tag}:", false},
		{"", "cell:{tag}:", false},
	} {
		cfg := redis.DefaultConfig()
		cfg.Mode, cfg.KeyPrefix = tc.mode, tc.prefix
		if tc.mode == redis.ModeSentinel {
			cfg.MasterName = "primary"
			cfg.Addrs = []string{"sentinel-a:26379", "sentinel-b:26379"}
		}
		client, err := redis.Open(cfg)
		if client != nil {
			t.Cleanup(func() { _ = client.Close() })
		}
		if tc.reject {
			if client != nil || err == nil || !strings.Contains(err.Error(), "key_prefix") {
				t.Errorf("cluster prefix %q: expected key_prefix rejection, got %v", tc.prefix, err)
			}
			continue
		}
		if err != nil || client == nil || client.Key("{bucket}:key") != tc.prefix+"{bucket}:key" {
			t.Errorf("mode %q must preserve prefix %q: %v", tc.mode, tc.prefix, err)
		}
	}
}
