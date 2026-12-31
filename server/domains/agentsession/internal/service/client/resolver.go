package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// A host resolver has no persistent account ID. A new process must rebuild
// from portable history rather than assume a host key belongs to the same account.
var hostScopeKey = []byte(rand.Text())

type workerModels struct{ svc *Service }

// WorkerModels binds models for an already admitted turn, without requiring
// the customer's request context on the background worker.
func WorkerModels(s *Service) llm.ModelResolver {
	return workerModels{svc: s}
}

func (w workerModels) BindModel(ctx context.Context, tenantID uuid.UUID, id llm.ProviderID, model string) (llm.BoundModel, error) {
	bound, err := w.svc.bindModel(ctx, tenantID, id, model, workerAdmittedAccess(ctx))
	if err != nil {
		return nil, err
	}
	return bound, nil
}

// SupportsRemoteCompaction reports whether the worker resolver's wire supports remote_v2 compaction.
func (w workerModels) SupportsRemoteCompaction() bool {
	return w.svc != nil && w.svc.SupportsRemoteCompaction()
}

// ResolveACPEnvironment verifies the device binding without dialing the peer
// or reading HTTP secrets. A host-owned ID never falls through to tenant rows.
func (w workerModels) ResolveACPEnvironment(ctx context.Context, tenantID uuid.UUID, id llm.ProviderID) (string, error) {
	if err := domain.ValidateTenantAndProvider(tenantID, id); err != nil {
		return "", err
	}
	raw, handled, err := w.svc.hostTarget(ctx, tenantID, id)
	if err != nil {
		return "", err
	}
	if !handled {
		return w.svc.storedACPEnvironment(ctx, tenantID, id)
	}
	cfg, err := domain.NormalizeAndValidateProtocolConfig(raw.Config, w.svc.allowInsecure)
	if err != nil {
		return "", err
	}
	device, ok := cfg.(llm.ACPConfig)
	if !ok {
		return "", apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "selected provider is not an ACP device")
	}
	_, hasKey := raw.Credential.APIKey()
	return device.EnvironmentID, domain.ValidateProviderAggregate(cfg, raw.Models, raw.Credential.Mode(), hasKey, true)
}

func (s *Service) hostTarget(ctx context.Context, tenantID uuid.UUID, id llm.ProviderID) (spi.ResolvedTarget, bool, error) {
	if s.hostResolver == nil {
		return spi.ResolvedTarget{}, false, nil
	}
	target, handled, err := s.hostResolver.ResolveTarget(ctx, tenantID, id)
	if err == nil && handled && (target.TenantID != tenantID || target.ProviderID != id) {
		return spi.ResolvedTarget{}, false, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "resolved provider target identity mismatch")
	}
	return target, handled, err
}

func (s *Service) storedACPEnvironment(ctx context.Context, tenantID uuid.UUID, id llm.ProviderID) (string, error) {
	if s.tenantTx == nil || s.store == nil {
		return "", apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "LLM provider persistence is not configured")
	}
	var rec store.ProviderView
	err := db.SingleTenantActorRead(ctx, s.tenantTx, tenantID, shared.ProviderActorFromContext(ctx), func(txCtx context.Context, reader db.Reader) error {
		var loadErr error
		rec, loadErr = s.store.GetProvider(txCtx, reader, tenantID, id)
		return loadErr
	})
	if err != nil {
		return "", err
	}
	if !rec.Enabled {
		return "", apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "LLM provider is disabled")
	}
	cfg, err := domain.UnmarshalProtocolConfig(rec.Protocol, rec.ConfigJSON)
	if err != nil {
		return "", err
	}
	device, ok := cfg.(llm.ACPConfig)
	if !ok {
		return "", apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "selected provider is not an ACP device")
	}
	return device.EnvironmentID, nil
}

func (s *Service) resolveStoredTarget(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	access targetAccess,
) (domain.ResolvedTarget, error) {
	if s.loadRecord == nil && (s.tenantTx == nil || s.store == nil) {
		return domain.ResolvedTarget{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "LLM provider persistence is not configured")
	}
	if s.cache != nil && s.cache.active.Load() {
		return s.resolveStoredTargetCached(ctx, tenantID, providerID, access)
	}
	return s.resolveStoredTargetDirect(ctx, tenantID, providerID, access)
}

func (s *Service) resolveStoredTargetDirect(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	access targetAccess,
) (domain.ResolvedTarget, error) {
	rec, err := s.loadProviderRecord(ctx, tenantID, providerID)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	if !providerAccessible(rec.OwnerScope, rec.OwnerUserID, access) {
		return domain.ResolvedTarget{}, providerNotFoundError()
	}
	return s.resolveStoredRecord(rec)
}

func (s *Service) loadProviderRecord(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderRecord, error) {
	if s.loadRecord != nil {
		return s.loadRecord(ctx, tenantID, providerID)
	}
	var rec store.ProviderRecord
	err := db.SingleTenantActorRead(ctx, s.tenantTx, tenantID, shared.ProviderActorFromContext(ctx), func(txCtx context.Context, reader db.Reader) error {
		var loadErr error
		rec, loadErr = s.store.GetProviderForResolution(txCtx, reader, tenantID, providerID)
		return loadErr
	})
	return rec, err
}

// CatalogFetcher connects discovery to the saved provider, never a host override.
// The credential stays between the resolver and the wire adapter.
func CatalogFetcher(
	s *Service, fetch func(context.Context, domain.ResolvedTarget) ([]llm.ModelSpec, error),
) func(context.Context, store.ProviderRecord) ([]llm.ModelSpec, error) {
	return func(ctx context.Context, rec store.ProviderRecord) ([]llm.ModelSpec, error) {
		target, err := s.resolveStoredRecord(rec)
		if err != nil {
			return nil, err
		}
		catalog, err := fetch(ctx, target)
		return catalog, MapWireError(err)
	}
}

func decodeStoredRecord(rec store.ProviderRecord) (llm.ProtocolConfig, *domain.CatalogProjection, error) {
	if !rec.Enabled {
		return nil, nil, apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "LLM provider is disabled")
	}
	catalog, err := domain.DecodeProviderCatalogLayers(
		rec.Protocol,
		rec.ConfigJSON,
		rec.ModelsJSON,
		rec.ModelReferenceJSON,
		rec.ExtraModelIDsJSON,
		rec.ModelOverridesJSON,
	)
	if err != nil {
		return nil, nil, err
	}
	proj, err := domain.ProjectCatalog(catalog)
	if err != nil {
		return nil, nil, err
	}
	return catalog.Config, &proj, nil
}

func (s *Service) resolveStoredRecord(rec store.ProviderRecord) (domain.ResolvedTarget, error) {
	cfg, proj, err := decodeStoredRecord(rec)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	entry, err := s.prepareStoredProvider(rec, cfg, proj)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	cred, err := s.resolveCredential(rec.TenantID, rec.ID, rec.AuthMode, rec.SecretCiphertext)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	return entry.withCredential(rec.ID, cred)
}

func (s *Service) resolveCredential(
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	authMode llm.AuthMode,
	secretCiphertext []byte,
) (spi.ResolvedCredential, error) {
	switch authMode {
	case llm.AuthModeNone:
		return spi.NoCredential(), nil
	case llm.AuthModeAPIKey:
		return domain.DecryptProviderSecret(s.keyring, tenantID, providerID, secretCiphertext)
	case llm.AuthModeOAuth:
		return spi.ResolvedCredential{}, apperr.New(apperr.KindPrecondition, llm.CodeAuthUnsupported, "OAuth provider authentication is not yet supported")
	default:
		return spi.ResolvedCredential{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unknown stored provider auth_mode")
	}
}

func (s *Service) normalizeEndpoint(config llm.ProtocolConfig) (cachedProvider, error) {
	cfg, err := domain.NormalizeAndValidateProtocolConfig(config, s.allowInsecure)
	if err != nil {
		return cachedProvider{}, err
	}
	ep, err := domain.ResolveEndpoint(cfg)
	if err != nil {
		return cachedProvider{}, err
	}
	return cachedProvider{
		endpoint:       ep,
		endpointDigest: ep.EndpointDigest(),
		capabilities:   llm.CapabilitiesFor(cfg),
	}, nil
}

func (s *Service) prepareStoredProvider(
	rec store.ProviderRecord,
	cfg llm.ProtocolConfig,
	proj *domain.CatalogProjection,
) (cachedProvider, error) {
	if proj == nil {
		return cachedProvider{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "catalog projection is required")
	}
	entry, err := s.normalizeEndpoint(cfg)
	if err != nil {
		return cachedProvider{}, err
	}
	// A new envelope changes the state scope, even for the same endpoint.
	if entry.endpointDigest != "" && rec.AuthMode == llm.AuthModeAPIKey && len(rec.SecretCiphertext) != 0 {
		entry.endpointDigest = crypto.SHA256Hex("db:" + entry.endpointDigest + string(rec.SecretCiphertext))
	}
	entry.providerID = rec.ID
	entry.tenantID = rec.TenantID
	entry.ownerScope = rec.OwnerScope
	entry.ownerUserID = cloneOptionalUUID(rec.OwnerUserID)
	entry.authMode = rec.AuthMode
	entry.secretCiphertext = bytes.Clone(rec.SecretCiphertext)
	entry.projection = proj
	return entry, nil
}

func (s *Service) prepareHostTarget(raw spi.ResolvedTarget) (domain.ResolvedTarget, error) {
	entry, err := s.normalizeEndpoint(raw.Config)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	models, err := domain.NormalizeAndValidateModels(entry.endpoint.Protocol, raw.Models)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	entry.models = models
	target, err := entry.withCredential(raw.ProviderID, raw.Credential)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	if key, ok := raw.Credential.APIKey(); ok && target.EndpointDigest != "" {
		// The fixed-width namespace precedes the variable-length host credential.
		scope := target.EndpointDigest + raw.TenantID.String() + raw.ProviderID.UUID().String()
		target.EndpointDigest = hex.EncodeToString(crypto.HMACSHA256(hostScopeKey, scope+key.Reveal()))
	}
	return target, nil
}
