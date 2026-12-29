package client

import (
	"testing"
	"time"
	"uuid"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestProviderCacheGenerationPreventsStaleFill(t *testing.T) {
	t.Parallel()
	cache := &providerCache{
		entries: make(map[providerCacheKey]cachedProvider),
	}
	cache.active.Store(true)

	tenantID := uuid.NewV7()
	providerID := llm.NewProviderID()
	key := providerCacheKey{tenantID: tenantID, providerID: providerID}
	now := time.Now()
	entry := cachedProvider{
		endpointDigest: "digest-v1",
		expiresAt:      now.Add(providerCacheTTL),
	}

	staleGen := cache.currentGen()
	cache.invalidate(tenantID, providerID)
	cache.put(key, entry, staleGen, now)
	if _, ok := cache.get(key, now); ok {
		t.Fatal("stale load populated cache after concurrent invalidate")
	}

	freshGen := cache.currentGen()
	cache.put(key, entry, freshGen, now)
	got, ok := cache.get(key, now)
	if !ok || got.endpointDigest != "digest-v1" {
		t.Fatalf("cache.get after fresh put = (%+v, %t), want digest-v1", got, ok)
	}

	preClearGen := cache.currentGen()
	cache.clear()
	cache.put(key, entry, preClearGen, now)
	if _, ok := cache.get(key, now); ok {
		t.Fatal("stale load populated cache after concurrent clear")
	}
}

func TestProviderCacheBoundsEntriesAndFailsClosed(t *testing.T) {
	t.Parallel()
	cache := &providerCache{
		entries: make(map[providerCacheKey]cachedProvider),
	}
	cache.active.Store(true)

	now := time.Now()
	gen := cache.currentGen()
	tenantID := uuid.NewV7()
	for range maxProviderCacheEntries + 32 {
		key := providerCacheKey{tenantID: tenantID, providerID: llm.NewProviderID()}
		cache.put(key, cachedProvider{expiresAt: now.Add(providerCacheTTL)}, gen, now)
	}
	cache.mu.RLock()
	size := len(cache.entries)
	cache.mu.RUnlock()
	if size > maxProviderCacheEntries {
		t.Fatalf("cache size = %d, exceeds max %d", size, maxProviderCacheEntries)
	}

	cache.active.Store(false)
	key := providerCacheKey{tenantID: tenantID, providerID: llm.NewProviderID()}
	cache.put(key, cachedProvider{expiresAt: now.Add(providerCacheTTL)}, gen, now)
	if _, ok := cache.get(key, now); ok {
		t.Fatal("inactive cache must fail closed")
	}
}
