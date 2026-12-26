package client

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"golang.org/x/sync/singleflight"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	providerInvalidationChannel = "agentsession:provider:inv"
	providerCacheTTL            = 5 * time.Second
	maxProviderCacheEntries     = 1024
	providerInvalidateTimeout   = 2 * time.Second
)

type providerCacheKey struct {
	tenantID   uuid.UUID
	providerID llm.ProviderID
}

// cachedProvider stores only parsed non-secret metadata and the still-encrypted secret envelope.
// Plaintext API keys are never retained in memory; decryption runs per BindModel via the cached AEAD.
type cachedProvider struct {
	rec            store.ProviderRecord
	endpoint       domain.ResolvedEndpoint
	capabilities   llm.ProviderCapabilities
	models         []llm.ModelSpec
	endpointDigest string
	expiresAt      time.Time
}

type providerCache struct {
	redis   *redis.Client
	active  atomic.Bool
	mu      sync.RWMutex
	gen     uint64
	entries map[providerCacheKey]cachedProvider
	sf      singleflight.Group
	watchMu sync.Mutex
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func newProviderCache(rc *redis.Client) *providerCache {
	if rc == nil || !rc.Enabled() {
		return nil
	}
	return &providerCache{
		redis:   rc,
		entries: make(map[providerCacheKey]cachedProvider),
	}
}

func (c *providerCache) start(ctx context.Context) {
	if c == nil || c.redis == nil || !c.redis.Enabled() {
		return
	}
	bus := c.redis.PubSub()
	if bus == nil {
		return
	}
	c.watchMu.Lock()
	if c.cancel != nil {
		c.watchMu.Unlock()
		return
	}
	watchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.cancel = cancel
	c.wg.Go(func() {
		_ = bus.WatchSignal(watchCtx, providerInvalidationChannel, func(_ context.Context, _ redis.Signal) {
			c.clear()
			c.active.Store(true)
		}, &redis.WatchSignalOptions{
			OnError: func(_ context.Context, _ redis.SignalWatchError) {
				c.active.Store(false)
				c.clear()
			},
		})
		c.active.Store(false)
		c.clear()
	})
	c.watchMu.Unlock()
}

func (c *providerCache) stop() {
	if c == nil {
		return
	}
	c.watchMu.Lock()
	cancel := c.cancel
	c.cancel = nil
	c.watchMu.Unlock()
	c.active.Store(false)
	c.clear()
	if cancel != nil {
		cancel()
		c.wg.Wait()
	}
}

func (c *providerCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	clear(c.entries)
	c.mu.Unlock()
}

func (c *providerCache) invalidate(tenantID uuid.UUID, providerID llm.ProviderID) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	delete(c.entries, providerCacheKey{tenantID: tenantID, providerID: providerID})
	c.mu.Unlock()
	c.sf.Forget(providerSFKey(tenantID, providerID))
}

func (c *providerCache) currentGen() uint64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	gen := c.gen
	c.mu.RUnlock()
	return gen
}

func (c *providerCache) get(key providerCacheKey, now time.Time) (cachedProvider, bool) {
	if c == nil || !c.active.Load() {
		return cachedProvider{}, false
	}
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return cachedProvider{}, false
	}
	return entry, true
}

func (c *providerCache) put(key providerCacheKey, entry cachedProvider, loadGen uint64, now time.Time) {
	if c == nil || !c.active.Load() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.active.Load() || c.gen != loadGen {
		return
	}
	if len(c.entries) >= maxProviderCacheEntries {
		for k, existing := range c.entries {
			if !now.Before(existing.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= maxProviderCacheEntries {
			clear(c.entries)
		}
	}
	c.entries[key] = entry
}

func providerSFKey(tenantID uuid.UUID, providerID llm.ProviderID) string {
	return tenantID.String() + ":" + providerID.String()
}

// StartProviderCache activates fail-closed Redis-invalidated caching of encrypted provider metadata.
func (s *Service) StartProviderCache(ctx context.Context) {
	if s != nil {
		s.cache.start(ctx)
	}
}

// StopProviderCache stops the provider invalidation watcher and flushes all cached entries.
func (s *Service) StopProviderCache() {
	if s != nil {
		s.cache.stop()
	}
}

// InvalidateProvider removes one provider entry locally and publishes a best-effort invalidation
// signal so peer workers drop cached metadata immediately.
func (s *Service) InvalidateProvider(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) {
	if s == nil {
		return
	}
	s.cache.invalidate(tenantID, providerID)
	if s.redis == nil || !s.redis.Enabled() {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), providerInvalidateTimeout)
	defer cancel()
	if err := s.redis.Publish(pubCtx, providerInvalidationChannel, ""); err != nil && s.logger != nil {
		s.logger.WarnContext(pubCtx, "llmrequests_provider_cache_invalidation_publish_failed",
			slog.String("tenant_id", tenantID.String()),
			slog.String("provider_id", providerID.String()),
			slog.String("error", err.Error()),
		)
	}
}

func (s *Service) resolveStoredTargetCached(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (domain.ResolvedTarget, error) {
	key := providerCacheKey{tenantID: tenantID, providerID: providerID}
	now := time.Now()
	if entry, ok := s.cache.get(key, now); ok {
		return s.materializeCachedTarget(entry)
	}
	sfKey := providerSFKey(tenantID, providerID)
	ch := s.cache.sf.DoChan(sfKey, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return s.loadAndParseProvider(loadCtx, tenantID, providerID)
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return domain.ResolvedTarget{}, res.Err
		}
		entry, ok := res.Val.(cachedProvider)
		if !ok {
			return domain.ResolvedTarget{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unexpected cached provider type")
		}
		return s.materializeCachedTarget(entry)
	case <-ctx.Done():
		return domain.ResolvedTarget{}, ctx.Err()
	}
}

func (s *Service) loadAndParseProvider(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (cachedProvider, error) {
	loadGen := s.cache.currentGen()
	var rec store.ProviderRecord
	err := db.SingleTenantRead(ctx, s.tenantTx, tenantID, func(txCtx context.Context, reader db.Reader) error {
		var loadErr error
		rec, loadErr = s.store.GetProviderForResolution(txCtx, reader, tenantID, providerID)
		return loadErr
	})
	if err != nil {
		return cachedProvider{}, err
	}
	if !rec.Enabled {
		return cachedProvider{}, apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "LLM provider is disabled")
	}
	cfg, err := domain.UnmarshalProtocolConfig(rec.Protocol, rec.ConfigJSON)
	if err != nil {
		return cachedProvider{}, err
	}
	models, err := domain.UnmarshalModels(rec.ModelsJSON)
	if err != nil {
		return cachedProvider{}, err
	}
	normCfg, err := domain.NormalizeAndValidateProtocolConfig(cfg, s.allowInsecure)
	if err != nil {
		return cachedProvider{}, err
	}
	normModels, err := domain.NormalizeAndValidateModels(normCfg.Protocol(), models)
	if err != nil {
		return cachedProvider{}, err
	}
	ep, err := domain.ResolveEndpoint(normCfg)
	if err != nil {
		return cachedProvider{}, err
	}
	digest := ep.EndpointDigest()
	if digest != "" && rec.AuthMode == llm.AuthModeAPIKey && len(rec.SecretCiphertext) != 0 {
		digest = crypto.SHA256Hex("db:" + digest + string(rec.SecretCiphertext))
	}
	now := time.Now()
	entry := cachedProvider{
		rec:            rec,
		endpoint:       ep,
		capabilities:   llm.CapabilitiesFor(normCfg),
		models:         normModels,
		endpointDigest: digest,
		expiresAt:      now.Add(providerCacheTTL),
	}
	s.cache.put(providerCacheKey{tenantID: tenantID, providerID: providerID}, entry, loadGen, now)
	return entry, nil
}

func (s *Service) materializeCachedTarget(entry cachedProvider) (domain.ResolvedTarget, error) {
	rawCred, err := s.resolveRecordCredential(entry.rec)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	cred, err := domainCredential(rawCred)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	_, hasKey := cred.APIKey()
	if err = entry.endpoint.ValidateHTTPAggregate(entry.models, rawCred.Mode(), hasKey, true); err != nil {
		return domain.ResolvedTarget{}, err
	}
	return domain.ResolvedTarget{
		ProviderID:     entry.rec.ID,
		Endpoint:       entry.endpoint,
		EndpointDigest: entry.endpointDigest,
		Capabilities:   entry.capabilities,
		Credential:     cred,
		Models:         entry.models,
	}, nil
}
