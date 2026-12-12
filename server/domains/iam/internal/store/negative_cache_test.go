package store

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLocalNegativeCacheNilSafeAndTTL(t *testing.T) {
	t.Parallel()

	var nilCache *LocalNegativeCache
	nilCache.MarkMissing(t.Context(), "k1", time.Second)
	if nilCache.IsMissing(t.Context(), "k1") {
		t.Fatal("nil LocalNegativeCache must return false")
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	c := &LocalNegativeCache{
		now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	}

	c.MarkMissing(t.Context(), "k1", 15*time.Second)
	if !c.IsMissing(t.Context(), "k1") {
		t.Fatal("expected k1 missing immediately after MarkMissing")
	}
	if c.IsMissing(t.Context(), "k-valid") {
		t.Fatal("unexpected hit for valid uncached key")
	}

	clockMu.Lock()
	now = now.Add(15 * time.Second)
	clockMu.Unlock()
	if c.IsMissing(t.Context(), "k1") {
		t.Fatal("expected k1 to expire at TTL boundary")
	}
}

func TestLocalNegativeCacheBoundedPerShard(t *testing.T) {
	t.Parallel()

	c := NewLocalNegativeCache()
	totalLimit := negativeCacheShardCount * negativeCacheMaxPerShard
	for i := range totalLimit + 5000 {
		c.MarkMissing(t.Context(), fmt.Sprintf("flood-%d", i), 15*time.Second)
	}
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.RLock()
		n := len(sh.entries)
		sh.mu.RUnlock()
		if n > negativeCacheMaxPerShard {
			t.Fatalf("shard[%d] len = %d, want <= %d", i, n, negativeCacheMaxPerShard)
		}
	}
}

func TestLocalNegativeCacheConcurrentRace(t *testing.T) {
	t.Parallel()

	c := NewLocalNegativeCache()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				k := fmt.Sprintf("key-%d-%d", id, i%32)
				c.MarkMissing(t.Context(), k, time.Second)
				_ = c.IsMissing(t.Context(), k)
			}
		}(g)
	}
	wg.Wait()
}
