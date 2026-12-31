package client

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"golang.org/x/sync/singleflight"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/shared"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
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

// cachedProvider stores only parsed non-secret metadata, the immutable catalog projection,
// ownership boundary metadata, and the still-encrypted secret envelope.
// Plaintext API keys and raw JSON columns are never retained in memory; decryption runs per
// resolution via the cached AEAD.
type cachedProvider struct {
	providerID       llm.ProviderID
	tenantID         uuid.UUID
	ownerScope       llm.OwnerScope
	ownerUserID      *uuid.UUID
	authMode         llm.AuthMode
	secretCiphertext []byte
	endpoint         domain.ResolvedEndpoint
	capabilities     llm.ProviderCapabilities
	projection       *domain.CatalogProjection
	models           []llm.ModelSpec
	endpointDigest   string
	expiresAt        time.Time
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

type targetAccess struct {
	enforceOwner bool
	actorID      uuid.UUID
}

func actorScopedAccess(ctx context.Context) targetAccess {
	return targetAccess{
		enforceOwner: true,
		actorID:      shared.ProviderActorFromContext(ctx),
	}
}

func workerAdmittedAccess(ctx context.Context) targetAccess {
	return targetAccess{
		enforceOwner: false,
		actorID:      shared.ProviderActorFromContext(ctx),
	}
}

func (a targetAccess) sfScope() string {
	if !a.enforceOwner && a.actorID == uuid.Nil() {
		return "worker"
	}
	if a.actorID == uuid.Nil() {
		return "actor:none"
	}
	return "actor:" + a.actorID.String()
}

func providerAccessible(scope llm.OwnerScope, ownerUserID *uuid.UUID, access targetAccess) bool {
	switch scope {
	case llm.OwnerScopeTenant:
		return ownerUserID == nil
	case llm.OwnerScopeUser:
		if ownerUserID == nil || *ownerUserID == uuid.Nil() {
			return false
		}
		if !access.enforceOwner && access.actorID == uuid.Nil() {
			return true
		}
		return access.actorID != uuid.Nil() && *ownerUserID == access.actorID
	default:
		return false
	}
}

func providerNotFoundError() error {
	return apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "LLM provider not found")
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
			c.reset(true)
		}, &redis.WatchSignalOptions{
			OnError: func(_ context.Context, _ redis.SignalWatchError) {
				c.reset(false)
			},
		})
		c.reset(false)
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
	c.reset(false)
	if cancel != nil {
		cancel()
		c.wg.Wait()
	}
}

func (c *providerCache) reset(active bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.active.Store(active)
	c.gen++
	clear(c.entries)
	c.mu.Unlock()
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

func (c *providerCache) getOrGen(key providerCacheKey, now time.Time) (cachedProvider, uint64, bool, bool) {
	if c == nil {
		return cachedProvider{}, 0, false, false
	}
	c.mu.RLock()
	active := c.active.Load()
	gen := c.gen
	if !active {
		c.mu.RUnlock()
		return cachedProvider{}, gen, false, false
	}
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return cachedProvider{}, gen, false, true
	}
	return entry, gen, true, true
}

func (c *providerCache) get(key providerCacheKey, now time.Time) (cachedProvider, bool) {
	entry, _, ok, _ := c.getOrGen(key, now)
	return entry, ok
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

func providerSFKey(tenantID uuid.UUID, providerID llm.ProviderID, accessScope string, gen uint64) string {
	return strconv.FormatUint(gen, 16) + ":" + accessScope + ":" + tenantID.String() + ":" + providerID.String()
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

func (s *Service) resolveStoredTargetCached(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	access targetAccess,
) (domain.ResolvedTarget, error) {
	key := providerCacheKey{tenantID: tenantID, providerID: providerID}
	for range 2 {
		entry, gen, hit, active := s.cache.getOrGen(key, time.Now())
		if !active {
			return s.resolveStoredTargetDirect(ctx, tenantID, providerID, access)
		}
		if hit {
			return s.materializeCachedTarget(entry, access)
		}
		sfKey := providerSFKey(tenantID, providerID, access.sfScope(), gen)
		ch := s.cache.sf.DoChan(sfKey, func() (any, error) {
			loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			return s.loadAndParseProvider(loadCtx, tenantID, providerID, access, gen)
		})
		select {
		case res := <-ch:
			if s.cache.currentGen() != gen {
				if err := ctx.Err(); err != nil {
					return domain.ResolvedTarget{}, err
				}
				continue
			}
			if res.Err != nil {
				return domain.ResolvedTarget{}, res.Err
			}
			loaded, ok := res.Val.(cachedProvider)
			if !ok {
				return domain.ResolvedTarget{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unexpected cached provider type")
			}
			return s.materializeCachedTarget(loaded, access)
		case <-ctx.Done():
			return domain.ResolvedTarget{}, ctx.Err()
		}
	}
	return s.resolveStoredTargetDirect(ctx, tenantID, providerID, access)
}

func (s *Service) loadAndParseProvider(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	access targetAccess,
	loadGen uint64,
) (cachedProvider, error) {
	rec, err := s.loadProviderRecord(ctx, tenantID, providerID)
	if err != nil {
		return cachedProvider{}, err
	}
	if !providerAccessible(rec.OwnerScope, rec.OwnerUserID, access) {
		return cachedProvider{}, providerNotFoundError()
	}
	cfg, proj, err := decodeStoredRecord(rec)
	if err != nil {
		return cachedProvider{}, err
	}
	entry, err := s.prepareStoredProvider(rec, cfg, proj)
	if err != nil {
		return cachedProvider{}, err
	}
	now := time.Now()
	entry.expiresAt = now.Add(providerCacheTTL)
	s.cache.put(providerCacheKey{tenantID: tenantID, providerID: providerID}, entry, loadGen, now)
	return entry, nil
}

func (s *Service) materializeCachedTarget(entry cachedProvider, access targetAccess) (domain.ResolvedTarget, error) {
	if !providerAccessible(entry.ownerScope, entry.ownerUserID, access) {
		return domain.ResolvedTarget{}, providerNotFoundError()
	}
	cred, err := s.resolveCredential(entry.tenantID, entry.providerID, entry.authMode, entry.secretCiphertext)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	return entry.withCredential(entry.providerID, cred)
}

func (entry cachedProvider) withCredential(id llm.ProviderID, cred spi.ResolvedCredential) (domain.ResolvedTarget, error) {
	_, hasKey := cred.APIKey()
	switch cred.Mode() {
	case "":
		return domain.ResolvedTarget{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "resolved provider target missing credential")
	case llm.AuthModeAPIKey:
		if !hasKey {
			return domain.ResolvedTarget{}, apperr.New(apperr.KindPrecondition, llm.CodeMissingSecret, "LLM provider does not have an API key configured")
		}
	case llm.AuthModeNone:
	default:
		return domain.ResolvedTarget{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unknown resolved provider auth_mode")
	}
	modelsForAggregate := entry.models
	if entry.projection != nil {
		// Projection.Resolve enforces catalog admission and disabled defaults per operation.
		modelsForAggregate = nil
	}
	if err := entry.endpoint.ValidateHTTPAggregate(modelsForAggregate, cred.Mode(), hasKey, true); err != nil {
		return domain.ResolvedTarget{}, err
	}
	models := entry.models
	if entry.projection != nil {
		models = entry.projection.EffectiveModels()
	}
	return domain.ResolvedTarget{
		ProviderID:     id,
		Endpoint:       cloneResolvedEndpoint(entry.endpoint),
		EndpointDigest: entry.endpointDigest,
		Capabilities:   entry.capabilities,
		Credential:     cred,
		Models:         models,
		Projection:     entry.projection,
	}, nil
}

func cloneResolvedEndpoint(ep domain.ResolvedEndpoint) domain.ResolvedEndpoint {
	if ep.DefaultStore != nil {
		ep.DefaultStore = new(*ep.DefaultStore)
	}
	ep.BetaHeaders = slices.Clone(ep.BetaHeaders)
	return ep
}

func cloneOptionalUUID(id *uuid.UUID) *uuid.UUID {
	if id == nil {
		return nil
	}
	return new(*id)
}
