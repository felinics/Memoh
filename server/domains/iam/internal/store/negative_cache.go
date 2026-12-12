package store

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
)

const (
	negativeCacheShardCount   = 64
	negativeCacheShardMask    = negativeCacheShardCount - 1
	negativeCacheMaxPerShard  = 256
	negativeCacheEvictPerCall = 16
)

var _ public.NegativeCache = (*LocalNegativeCache)(nil)

type (
	// LocalNegativeCache is a sharded, bounded in-process negative-lookup cache for invalid or
	// irreversibly revoked credentials (negative sentinels only, zero Redis RTT).
	LocalNegativeCache struct {
		now    func() time.Time
		shards [negativeCacheShardCount]negativeCacheShard
	}

	negativeCacheShard struct {
		nonEmpty atomic.Bool
		mu       sync.RWMutex
		entries  map[string]int64
	}
)

// NewLocalNegativeCache constructs a bounded sharded in-process NegativeCache.
func NewLocalNegativeCache() *LocalNegativeCache {
	return &LocalNegativeCache{now: time.Now}
}

// IsMissing reports whether key is currently cached as missing on this process.
func (c *LocalNegativeCache) IsMissing(_ context.Context, key string) bool {
	if c == nil || key == "" {
		return false
	}
	sh := c.shardFor(key)
	if !sh.nonEmpty.Load() {
		return false
	}
	nowNano := c.now().UnixNano()
	sh.mu.RLock()
	expNano, ok := sh.entries[key]
	sh.mu.RUnlock()
	return ok && nowNano < expNano
}

// MarkMissing records a short-lived missing-token sentinel in the target shard with O(1) bounded eviction.
func (c *LocalNegativeCache) MarkMissing(_ context.Context, key string, ttl time.Duration) {
	if c == nil || key == "" || ttl <= 0 {
		return
	}
	now := c.now()
	nowNano := now.UnixNano()
	expNano := now.Add(ttl).UnixNano()

	sh := c.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if sh.entries == nil {
		sh.entries = make(map[string]int64, 16)
	}
	if _, exists := sh.entries[key]; !exists && len(sh.entries) >= negativeCacheMaxPerShard {
		for k, exp := range sh.entries {
			if nowNano >= exp {
				delete(sh.entries, k)
			}
		}
		if len(sh.entries) >= negativeCacheMaxPerShard {
			evicted := 0
			for k := range sh.entries {
				delete(sh.entries, k)
				evicted++
				if evicted >= negativeCacheEvictPerCall {
					break
				}
			}
		}
	}
	sh.entries[key] = expNano
	sh.nonEmpty.Store(true)
}

func (c *LocalNegativeCache) shardFor(key string) *negativeCacheShard {
	const (
		fnvOffset64 = 14695981039346656037
		fnvPrime64  = 1099511628211
	)
	var h uint64 = fnvOffset64
	for i := range len(key) {
		h ^= uint64(key[i])
		h *= fnvPrime64
	}
	return &c.shards[h&negativeCacheShardMask]
}
