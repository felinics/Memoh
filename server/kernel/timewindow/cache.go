package timewindow

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// DefaultCacheTTL is the default freshness lifetime for cached query-side time-series results.
	DefaultCacheTTL = 60 * time.Second
	// DefaultCacheMaxEntries caps stored cache keys to prevent unbounded memory growth.
	DefaultCacheMaxEntries = 256
	// DefaultCacheLoadTimeout bounds detached singleflight cache loads so stalled queries cannot run unbounded.
	DefaultCacheLoadTimeout = 10 * time.Second
)

// CacheOptions configures a bounded TTL + singleflight read cache.
type CacheOptions[V any] struct {
	// TTL sets how long a loaded value remains fresh. Defaults to DefaultCacheTTL when <= 0.
	TTL time.Duration
	// MaxEntries caps stored keys. Defaults to DefaultCacheMaxEntries when <= 0.
	MaxEntries int
	// LoadTimeout bounds detached singleflight loader execution. Defaults to DefaultCacheLoadTimeout when <= 0.
	LoadTimeout time.Duration
	// Now provides the current time instant. Defaults to time.Now when nil.
	Now func() time.Time
	// Clone optionally copies values on store and retrieval so callers cannot mutate cached slices or maps.
	Clone func(V) V
}

type cacheEntry[V any] struct {
	value     V
	expiresAt time.Time
}

// Cache is a bounded-capacity TTL + singleflight read cache for read-only time-series and summary queries.
type Cache[K comparable, V any] struct {
	ttl         time.Duration
	maxEntries  int
	loadTimeout time.Duration
	now         func() time.Time
	clone       func(V) V

	mu      sync.RWMutex
	entries map[K]cacheEntry[V]
	flights map[K]*singleflight.Group
}

// NewCache constructs a bounded TTL + singleflight read cache with safe defaults.
func NewCache[K comparable, V any](opts CacheOptions[V]) *Cache[K, V] {
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultCacheMaxEntries
	}
	loadTimeout := opts.LoadTimeout
	if loadTimeout <= 0 {
		loadTimeout = DefaultCacheLoadTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Cache[K, V]{
		ttl:         ttl,
		maxEntries:  maxEntries,
		loadTimeout: loadTimeout,
		now:         nowFn,
		clone:       opts.Clone,
		entries:     make(map[K]cacheEntry[V]),
		flights:     make(map[K]*singleflight.Group),
	}
}

// GetOrLoad returns a fresh cached value for key or coalesces concurrent misses into a single load call.
// The loader runs on a detached context bounded by CacheOptions.LoadTimeout (default DefaultCacheLoadTimeout)
// so one canceled caller does not abort peer waiters and stalled loaders cannot run unbounded.
func (c *Cache[K, V]) GetOrLoad(ctx context.Context, key K, load func(context.Context) (V, error)) (V, error) {
	var zero V
	if err := ctx.Err(); err != nil {
		return zero, err
	}

	if val, ok := c.get(key, c.now().UTC()); ok {
		return val, nil
	}

	val, hit, resCh := c.acquireOrStartFlight(ctx, key, load)
	if hit {
		return val, nil
	}

	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case res := <-resCh:
		if res.Err != nil {
			return zero, res.Err
		}
		loaded, _ := res.Val.(V)
		return c.cloneValue(loaded), nil
	}
}

// Len returns the current number of stored cache entries (primarily for diagnostics and tests).
func (c *Cache[K, V]) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

func (c *Cache[K, V]) acquireOrStartFlight(
	ctx context.Context,
	key K,
	load func(context.Context) (V, error),
) (V, bool, <-chan singleflight.Result) {
	var zero V
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && c.now().UTC().Before(entry.expiresAt) {
		val := entry.value
		c.mu.Unlock()
		return c.cloneValue(val), true, nil
	}
	group := c.flights[key]
	if group == nil {
		group = new(singleflight.Group)
		c.flights[key] = group
	}
	resCh := group.DoChan("", func() (any, error) {
		return c.executeFlight(ctx, key, group, load)
	})
	c.mu.Unlock()
	return zero, false, resCh
}

func (c *Cache[K, V]) executeFlight(
	ctx context.Context,
	key K,
	group *singleflight.Group,
	load func(context.Context) (V, error),
) (V, error) {
	var (
		stored      V
		loadErr     error
		loadedAt    time.Time
		shouldStore bool
	)
	defer func() {
		c.mu.Lock()
		if shouldStore {
			c.setLocked(key, stored, loadedAt)
		}
		if c.flights[key] == group {
			delete(c.flights, key)
		}
		c.mu.Unlock()
	}()

	func() {
		defer func() {
			if r := recover(); r != nil {
				loadErr = fmt.Errorf("timewindow cache loader panicked: %v", r)
				shouldStore = false
			}
		}()
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.loadTimeout)
		defer cancel()
		var loaded V
		loaded, loadErr = load(loadCtx)
		if loadErr != nil {
			return
		}
		stored = c.cloneValue(loaded)
		loadedAt = c.now().UTC()
		shouldStore = true
	}()

	if loadErr != nil {
		var zero V
		return zero, loadErr
	}
	return stored, nil
}

func (c *Cache[K, V]) get(key K, now time.Time) (V, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		var zero V
		return zero, false
	}
	return c.cloneValue(entry.value), true
}

func (c *Cache[K, V]) setLocked(key K, val V, now time.Time) {
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		for k, entry := range c.entries {
			if !now.Before(entry.expiresAt) {
				delete(c.entries, k)
			}
		}
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		var (
			oldestKey K
			oldestExp time.Time
			hasOldest bool
		)
		for k, entry := range c.entries {
			if !hasOldest || entry.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = entry.expiresAt
				hasOldest = true
			}
		}
		if hasOldest {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = cacheEntry[V]{
		value:     val,
		expiresAt: now.Add(c.ttl),
	}
}

func (c *Cache[K, V]) cloneValue(val V) V {
	if c.clone == nil {
		return val
	}
	return c.clone(val)
}
