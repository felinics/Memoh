package client

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

type fakeStreamWire struct {
	mu      sync.Mutex
	calls   int
	lastReq llm.StreamRequest
	lastTgt domain.ResolvedTarget
}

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

func (w *fakeStreamWire) Stream(
	_ context.Context,
	target domain.ResolvedTarget,
	req llm.StreamRequest,
	_ func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	w.mu.Lock()
	w.calls++
	w.lastReq = req
	w.lastTgt = target
	w.mu.Unlock()
	model := req.Model
	if model == "" {
		model = target.BoundModelID()
	}
	return llm.StreamResult{Model: model, FinishReason: llm.FinishReasonStop}, nil
}

func (w *fakeStreamWire) callCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

func newTestKeyring(t *testing.T) *crypto.Keyring {
	t.Helper()
	key := bytes.Repeat([]byte{0x42}, 32)
	kr, err := crypto.NewKeyring("k1", key, nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return kr
}

func newActiveCacheService(
	wire WireExecutor,
	kr *crypto.Keyring,
	loader func(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderRecord, error),
) *Service {
	svc := New(Dependencies{
		Keyring:                    kr,
		Wire:                       wire,
		AllowInsecureCustomBaseURL: true,
	})
	svc.loadRecord = loader
	svc.cache = &providerCache{
		entries: make(map[providerCacheKey]cachedProvider),
	}
	svc.cache.active.Store(true)
	return svc
}

func TestProviderCacheUserScopeOwnershipIsolation(t *testing.T) {
	t.Parallel()

	kr := newTestKeyring(t)
	tenantID := uuid.NewV7()
	aliceID := uuid.NewV7()
	bobID := uuid.NewV7()
	personalID := llm.NewProviderID()
	tenantProvID := llm.NewProviderID()

	const personalPlaintext = "sk-alice-private-key-9999"
	encrypted, _, err := domain.EncryptProviderSecret(kr, tenantID, personalID, crypto.NewBearer(personalPlaintext))
	if err != nil {
		t.Fatalf("EncryptProviderSecret: %v", err)
	}

	refJSON, err := domain.MarshalCatalogReference(domain.CatalogReference{
		Version: domain.CatalogReferenceVersionLayered,
	})
	if err != nil {
		t.Fatal(err)
	}

	records := map[llm.ProviderID]store.ProviderRecord{
		personalID: {
			ID:                 personalID,
			TenantID:           tenantID,
			OwnerScope:         llm.OwnerScopeUser,
			OwnerUserID:        &aliceID,
			Protocol:           llm.ProtocolResponses,
			ConfigJSON:         []byte(`{"base_url":"https://personal.example/v1","default_model":"gpt-a"}`),
			ModelsJSON:         []byte(`[{"id":"gpt-a","context_window":128000}]`),
			ModelReferenceJSON: refJSON,
			ExtraModelIDsJSON:  []byte(`[]`),
			ModelOverridesJSON: []byte(`[]`),
			AuthMode:           llm.AuthModeAPIKey,
			SecretCiphertext:   encrypted,
			Enabled:            true,
		},
		tenantProvID: {
			ID:                 tenantProvID,
			TenantID:           tenantID,
			OwnerScope:         llm.OwnerScopeTenant,
			Protocol:           llm.ProtocolResponses,
			ConfigJSON:         []byte(`{"base_url":"https://shared.example/v1","default_model":"gpt-s"}`),
			ModelsJSON:         []byte(`[{"id":"gpt-s","context_window":128000}]`),
			ModelReferenceJSON: refJSON,
			ExtraModelIDsJSON:  []byte(`[]`),
			ModelOverridesJSON: []byte(`[]`),
			AuthMode:           llm.AuthModeNone,
			Enabled:            true,
		},
	}

	var loads atomic.Int32
	wire := &fakeStreamWire{}
	svc := newActiveCacheService(wire, kr, func(ctx context.Context, tid uuid.UUID, pid llm.ProviderID) (store.ProviderRecord, error) {
		loads.Add(1)
		rec, ok := records[pid]
		if !ok || rec.TenantID != tid {
			return store.ProviderRecord{}, providerNotFoundError()
		}
		// Simulate role_api RLS when an actor is bound; leave role_worker unobstructed when unset.
		if actor := shared.ProviderActorFromContext(ctx); actor != uuid.Nil() && rec.OwnerScope == llm.OwnerScopeUser {
			if rec.OwnerUserID == nil || *rec.OwnerUserID != actor {
				return store.ProviderRecord{}, providerNotFoundError()
			}
		}
		return rec, nil
	})

	aliceCtx := authctxtest.WithCustomer(t.Context(), aliceID, tenantID, public.PermProvidersWrite)
	bobCtx := authctxtest.WithCustomer(t.Context(), bobID, tenantID, public.PermProvidersWrite)
	apiKeyCtx := authctxtest.WithMachine(t.Context(), uuid.NewV7(), tenantID, authctx.CredentialTenantAPIKey, public.PermProvidersWrite)
	managedAliceCtx := shared.WithProviderActor(apiKeyCtx, aliceID)
	managedBobCtx := shared.WithProviderActor(apiKeyCtx, bobID)

	// 1. Alice populates cache for her personal provider.
	bound, err := svc.BindModel(aliceCtx, tenantID, personalID, "")
	if err != nil || bound.Profile().Model.ID != "gpt-a" || loads.Load() != 1 {
		t.Fatalf("Alice initial BindModel = (%v, %v), loads=%d", bound, err, loads.Load())
	}
	// Verify cached entry stores immutable projection and encrypted ciphertext, never plaintext.
	cached, ok := svc.cache.get(providerCacheKey{tenantID: tenantID, providerID: personalID}, time.Now())
	if !ok || cached.projection == nil || len(cached.secretCiphertext) == 0 || bytes.Contains(cached.secretCiphertext, []byte(personalPlaintext)) {
		t.Fatalf("cached entry missing projection or leaked plaintext: ok=%t proj=%v", ok, cached.projection != nil)
	}

	// 2. Alice's second call hits cache without another DB load.
	if _, err = svc.BindModel(aliceCtx, tenantID, personalID, ""); err != nil || loads.Load() != 1 {
		t.Fatalf("Alice cached BindModel = %v, loads=%d, want 1", err, loads.Load())
	}
	// Managed caller acting on behalf of Alice also hits cache.
	if _, err = svc.BindModel(managedAliceCtx, tenantID, personalID, ""); err != nil || loads.Load() != 1 {
		t.Fatalf("managed Alice cached BindModel = %v, loads=%d, want 1", err, loads.Load())
	}

	// 3. Another member, a tenant API key without member delegation, and a managed caller for Bob
	// MUST NOT bypass ownership via cache hit.
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"other customer Bob", bobCtx},
		{"tenant API key without actor", apiKeyCtx},
		{"managed caller for Bob", managedBobCtx},
	} {
		_, err = svc.BindModel(tc.ctx, tenantID, personalID, "")
		_ = apperrtest.RequireCode(t, err, llm.CodeProviderNotFound)
		_, err = svc.Stream(tc.ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: personalID}, nil)
		_ = apperrtest.RequireCode(t, err, llm.CodeProviderNotFound)
		_, err = svc.Probe(tc.ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: personalID})
		_ = apperrtest.RequireCode(t, err, llm.CodeProviderNotFound)
	}
	if wire.callCount() != 0 || loads.Load() != 1 {
		t.Fatalf("denied cache hits touched wire=%d or DB loads=%d", wire.callCount(), loads.Load())
	}

	// 4. Background worker executing an already admitted turn without customer context hits cache,
	// while a worker call carrying a mismatched actor still fails closed.
	worker := WorkerModels(svc)
	if workerBound, wErr := worker.BindModel(t.Context(), tenantID, personalID, ""); wErr != nil || workerBound.Profile().Model.ID != "gpt-a" || loads.Load() != 1 {
		t.Fatalf("worker admitted BindModel = (%v, %v), loads=%d", workerBound, wErr, loads.Load())
	}
	_, err = worker.BindModel(shared.WithProviderActor(t.Context(), bobID), tenantID, personalID, "")
	_ = apperrtest.RequireCode(t, err, llm.CodeProviderNotFound)

	// 5. Tenant-scoped provider is shared across Alice, Bob, API key, and worker on one DB load.
	loads.Store(0)
	for _, ctx := range []context.Context{aliceCtx, bobCtx, apiKeyCtx} {
		if _, bindErr := svc.BindModel(ctx, tenantID, tenantProvID, ""); bindErr != nil {
			t.Fatalf("tenant provider BindModel failed: %v", bindErr)
		}
	}
	if _, bindErr := worker.BindModel(t.Context(), tenantID, tenantProvID, ""); bindErr != nil {
		t.Fatalf("worker tenant provider BindModel failed: %v", bindErr)
	}
	if loads.Load() != 1 {
		t.Fatalf("tenant provider DB loads = %d, want 1", loads.Load())
	}

	// 6. Malformed ownership metadata always fails closed even if returned by storage.
	nilUser := uuid.Nil()
	for _, bad := range []struct {
		name  string
		scope llm.OwnerScope
		owner *uuid.UUID
	}{
		{"empty scope", "", nil},
		{"unknown scope", llm.OwnerScope("other"), nil},
		{"tenant with owner", llm.OwnerScopeTenant, &aliceID},
		{"user with nil owner", llm.OwnerScopeUser, nil},
		{"user with zero owner", llm.OwnerScopeUser, &nilUser},
	} {
		if providerAccessible(bad.scope, bad.owner, actorScopedAccess(aliceCtx)) {
			t.Fatalf("%s unexpectedly accessible to actor", bad.name)
		}
		if providerAccessible(bad.scope, bad.owner, workerAdmittedAccess(t.Context())) {
			t.Fatalf("%s unexpectedly accessible to worker", bad.name)
		}
	}
}

func TestProviderCacheSingleflightIsolatesConcurrentActors(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	aliceID := uuid.NewV7()
	bobID := uuid.NewV7()
	personalID := llm.NewProviderID()

	bobStarted := make(chan struct{})
	releaseBob := make(chan struct{})

	wire := &fakeStreamWire{}
	svc := newActiveCacheService(wire, nil, func(ctx context.Context, tid uuid.UUID, pid llm.ProviderID) (store.ProviderRecord, error) {
		actor := shared.ProviderActorFromContext(ctx)
		if actor == bobID {
			close(bobStarted)
			<-releaseBob
			return store.ProviderRecord{}, providerNotFoundError()
		}
		return store.ProviderRecord{
			ID:          pid,
			TenantID:    tid,
			OwnerScope:  llm.OwnerScopeUser,
			OwnerUserID: &aliceID,
			Protocol:    llm.ProtocolResponses,
			ConfigJSON:  []byte(`{"base_url":"https://personal.example/v1","default_model":"gpt-a"}`),
			ModelsJSON:  []byte(`[{"id":"gpt-a","context_window":128000}]`),
			AuthMode:    llm.AuthModeNone,
			Enabled:     true,
		}, nil
	})

	aliceCtx := authctxtest.WithCustomer(t.Context(), aliceID, tenantID, public.PermProvidersWrite)
	bobCtx := authctxtest.WithCustomer(t.Context(), bobID, tenantID, public.PermProvidersWrite)

	bobErrCh := make(chan error, 1)
	go func() {
		_, err := svc.BindModel(bobCtx, tenantID, personalID, "")
		bobErrCh <- err
	}()
	<-bobStarted

	// While Bob's failing load is in-flight, Alice must resolve on her own singleflight key
	// without waiting for or inheriting Bob's NotFound error.
	aliceBound, err := svc.BindModel(aliceCtx, tenantID, personalID, "")
	if err != nil || aliceBound.Profile().Model.ID != "gpt-a" {
		t.Fatalf("Alice BindModel during Bob in-flight failure = (%v, %v)", aliceBound, err)
	}

	close(releaseBob)
	_ = apperrtest.RequireCode(t, <-bobErrCh, llm.CodeProviderNotFound)
}

func TestProviderCacheSingleflightGenerationFenceOnClearAndInvalidate(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		invalidate func(svc *Service, ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID)
	}{
		{
			name: "clear",
			invalidate: func(svc *Service, _ context.Context, _ uuid.UUID, _ llm.ProviderID) {
				svc.cache.clear()
			},
		},
		{
			name: "invalidate_provider",
			invalidate: func(svc *Service, ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) {
				svc.InvalidateProvider(ctx, tenantID, providerID)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tenantID := uuid.NewV7()
			actorID := uuid.NewV7()
			providerID := llm.NewProviderID()
			ctx := authctxtest.WithCustomer(t.Context(), actorID, tenantID, public.PermProvidersWrite)

			v1Rec := store.ProviderRecord{
				ID:         providerID,
				TenantID:   tenantID,
				OwnerScope: llm.OwnerScopeTenant,
				Protocol:   llm.ProtocolResponses,
				ConfigJSON: []byte(`{"base_url":"https://gw.example/v1","default_model":"model-v1"}`),
				ModelsJSON: []byte(`[{"id":"model-v1","max_output_tokens":512}]`),
				AuthMode:   llm.AuthModeNone,
				Enabled:    true,
			}
			v2Rec := store.ProviderRecord{
				ID:         providerID,
				TenantID:   tenantID,
				OwnerScope: llm.OwnerScopeTenant,
				Protocol:   llm.ProtocolResponses,
				ConfigJSON: []byte(`{"base_url":"https://gw.example/v1","default_model":"model-v2"}`),
				ModelsJSON: []byte(`[{"id":"model-v2","max_output_tokens":2048}]`),
				AuthMode:   llm.AuthModeNone,
				Enabled:    true,
			}

			var version atomic.Int32
			version.Store(1)
			var loads atomic.Int32
			v1Started := make(chan struct{})
			releaseV1 := make(chan struct{})
			var v1Once sync.Once

			wire := &fakeStreamWire{}
			svc := newActiveCacheService(wire, nil, func(_ context.Context, _ uuid.UUID, _ llm.ProviderID) (store.ProviderRecord, error) {
				loads.Add(1)
				if version.Load() == 1 {
					v1Once.Do(func() { close(v1Started) })
					<-releaseV1
					return v1Rec, nil
				}
				return v2Rec, nil
			})

			// 1. Start stale-generation singleflight load and block it in-flight.
			firstDone := make(chan llm.ModelProfile, 1)
			firstErr := make(chan error, 1)
			go func() {
				bound, err := svc.BindModel(ctx, tenantID, providerID, "")
				if err != nil {
					firstErr <- err
					return
				}
				firstDone <- bound.Profile()
			}()
			<-v1Started

			// 2. Advance underlying version and invalidate/clear cache while v1 load is still blocked.
			version.Store(2)
			tc.invalidate(svc, ctx, tenantID, providerID)

			// 3. A new waiter arriving after invalidation must NOT attach to the old-generation
			// singleflight; it must immediately resolve v2 while v1 is still blocked.
			secondBound, err := svc.BindModel(ctx, tenantID, providerID, "")
			if err != nil {
				t.Fatalf("post-invalidation BindModel failed: %v", err)
			}
			if p := secondBound.Profile().Model; p.ID != "model-v2" || p.MaxOutputTokens == nil || *p.MaxOutputTokens != 2048 {
				t.Fatalf("post-invalidation waiter got stale model: %+v", p)
			}

			// 4. Unblock the old-generation load; it must neither return stale v1 nor clobber v2 in cache.
			close(releaseV1)
			select {
			case firstCallErr := <-firstErr:
				t.Fatalf("first BindModel returned error after retry: %v", firstCallErr)
			case p := <-firstDone:
				if p.Model.ID != "model-v2" {
					t.Fatalf("first waiter after generation change got %q, want model-v2", p.Model.ID)
				}
			}

			// 5. Subsequent call hits cache with v2 without additional DB loads.
			loadsAfter := loads.Load()
			thirdBound, err := svc.BindModel(ctx, tenantID, providerID, "")
			if err != nil || thirdBound.Profile().Model.ID != "model-v2" || loads.Load() != loadsAfter {
				t.Fatalf("cached lookup after stale load finished = (%v, %v), loads=%d->%d", thirdBound, err, loadsAfter, loads.Load())
			}
		})
	}
}

func TestProviderCacheCoalescedWaitersFenceAcrossClearAndDisconnect(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	providerID := llm.NewProviderID()
	ctx := authctxtest.WithCustomer(t.Context(), actorID, tenantID, public.PermProvidersWrite)

	makeRec := func(model string) store.ProviderRecord {
		return store.ProviderRecord{
			ID:         providerID,
			TenantID:   tenantID,
			OwnerScope: llm.OwnerScopeTenant,
			Protocol:   llm.ProtocolResponses,
			ConfigJSON: []byte(`{"base_url":"https://gw.example/v1","default_model":"` + model + `"}`),
			ModelsJSON: []byte(`[{"id":"` + model + `"}]`),
			AuthMode:   llm.AuthModeNone,
			Enabled:    true,
		}
	}

	var version atomic.Int32
	version.Store(1)
	var loads atomic.Int32
	v1Started := make(chan struct{})
	releaseV1 := make(chan struct{})
	var v1Once sync.Once

	svc := newActiveCacheService(&fakeStreamWire{}, nil, func(_ context.Context, _ uuid.UUID, _ llm.ProviderID) (store.ProviderRecord, error) {
		loads.Add(1)
		if version.Load() == 1 {
			v1Once.Do(func() { close(v1Started) })
			<-releaseV1
			return makeRec("model-v1"), nil
		}
		return makeRec("model-v2"), nil
	})

	// Launch two concurrent callers on generation 0, then flip to v2 + clear before unblocking v1.
	var wg sync.WaitGroup
	results := make([]string, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			bound, err := svc.BindModel(ctx, tenantID, providerID, "")
			errs[i] = err
			if err == nil {
				results[i] = bound.Profile().Model.ID
			}
		})
	}
	<-v1Started
	version.Store(2)
	svc.cache.clear()
	close(releaseV1)
	wg.Wait()

	for i := range 2 {
		if errs[i] != nil || results[i] != "model-v2" {
			t.Fatalf("caller[%d] = (%q, %v), want model-v2", i, results[i], errs[i])
		}
	}

	// Disconnecting Redis (reset(false)) fails closed and routes subsequent calls directly to DB
	// without populating the inactive cache.
	svc.cache.reset(false)
	version.Store(3)
	before := loads.Load()
	boundDirect, err := svc.BindModel(ctx, tenantID, providerID, "")
	if err != nil || boundDirect.Profile().Model.ID != "model-v2" || loads.Load() != before+1 {
		t.Fatalf("direct fallback while inactive = (%v, %v), loads=%d->%d", boundDirect, err, before, loads.Load())
	}
	if _, ok := svc.cache.get(providerCacheKey{tenantID: tenantID, providerID: providerID}, time.Now()); ok {
		t.Fatal("inactive cache must remain empty after direct fallback")
	}
}

func requireErrCode(t *testing.T, err error, code string) {
	t.Helper()
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Code != code {
		t.Fatalf("got err=%v, want apperr code %q", err, code)
	}
}
