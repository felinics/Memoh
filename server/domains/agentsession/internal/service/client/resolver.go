package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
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
	bound, err := w.svc.bindModel(ctx, tenantID, id, model)
	if err != nil {
		return nil, err
	}
	return bound, nil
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
	err := db.SingleTenantRead(ctx, s.tenantTx, tenantID, func(txCtx context.Context, reader db.Reader) error {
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

func (s *Service) resolveStoredTarget(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (domain.ResolvedTarget, error) {
	if s.tenantTx == nil || s.store == nil {
		return domain.ResolvedTarget{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "LLM provider persistence is not configured")
	}
	if s.cache != nil && s.cache.active.Load() {
		return s.resolveStoredTargetCached(ctx, tenantID, providerID)
	}
	var rec store.ProviderRecord
	err := db.SingleTenantRead(ctx, s.tenantTx, tenantID, func(txCtx context.Context, reader db.Reader) error {
		var loadErr error
		rec, loadErr = s.store.GetProviderForResolution(txCtx, reader, tenantID, providerID)
		return loadErr
	})
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	return s.resolveStoredRecord(rec)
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

func (s *Service) resolveStoredRecord(rec store.ProviderRecord) (domain.ResolvedTarget, error) {
	if !rec.Enabled {
		return domain.ResolvedTarget{}, apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "LLM provider is disabled")
	}
	cfg, err := domain.UnmarshalProtocolConfig(rec.Protocol, rec.ConfigJSON)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	models, err := domain.UnmarshalModels(rec.ModelsJSON)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	cred, err := s.resolveRecordCredential(rec)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	return s.prepareExecutionTarget(rec.TenantID, rec.ID, spi.ResolvedTarget{
		TenantID: rec.TenantID, ProviderID: rec.ID, Config: cfg, Models: models, Credential: cred,
	}, rec.SecretCiphertext)
}

func (s *Service) resolveRecordCredential(rec store.ProviderRecord) (spi.ResolvedCredential, error) {
	switch rec.AuthMode {
	case llm.AuthModeNone:
		return spi.NoCredential(), nil
	case llm.AuthModeAPIKey:
		secret, err := domain.DecryptProviderSecret(s.keyring, rec.TenantID, rec.ID, rec.SecretCiphertext)
		if err != nil {
			return spi.ResolvedCredential{}, err
		}
		return spi.APIKeyCredential(secret)
	case llm.AuthModeOAuth:
		return spi.ResolvedCredential{}, apperr.New(apperr.KindPrecondition, llm.CodeAuthUnsupported, "OAuth provider authentication is not yet supported")
	default:
		return spi.ResolvedCredential{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unknown stored provider auth_mode")
	}
}

func (s *Service) prepareExecutionTarget(
	tenantID uuid.UUID, providerID llm.ProviderID, raw spi.ResolvedTarget, envelope []byte,
) (domain.ResolvedTarget, error) {
	if raw.TenantID != tenantID || raw.ProviderID != providerID {
		return domain.ResolvedTarget{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "resolved provider target identity mismatch")
	}
	cfg, err := domain.NormalizeAndValidateProtocolConfig(raw.Config, s.allowInsecure)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	models, err := domain.NormalizeAndValidateModels(cfg.Protocol(), raw.Models)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	ep, err := domain.ResolveEndpoint(cfg)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	mode := raw.Credential.Mode()
	if mode == "" {
		return domain.ResolvedTarget{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "resolved provider target missing credential")
	}
	cred, err := domainCredential(raw.Credential)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	_, hasKey := cred.APIKey()
	if err = ep.ValidateHTTPAggregate(models, mode, hasKey, true); err != nil {
		return domain.ResolvedTarget{}, err
	}
	return domain.ResolvedTarget{
		ProviderID: providerID, Endpoint: ep, EndpointDigest: scopedEndpointDigest(ep.EndpointDigest(), raw, envelope),
		Capabilities: llm.CapabilitiesFor(cfg), Credential: cred, Models: models,
	}, nil
}

func domainCredential(raw spi.ResolvedCredential) (domain.ResolvedCredential, error) {
	switch raw.Mode() {
	case llm.AuthModeNone:
		return domain.NoCredential(), nil
	case llm.AuthModeAPIKey:
		key, ok := raw.APIKey()
		if !ok {
			return domain.ResolvedCredential{}, apperr.New(apperr.KindPrecondition, llm.CodeMissingSecret, "LLM provider does not have an API key configured")
		}
		return domain.APIKeyCredential(key)
	default:
		return domain.ResolvedCredential{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unknown resolved provider auth_mode")
	}
}

func scopedEndpointDigest(base string, raw spi.ResolvedTarget, envelope []byte) string {
	key, ok := raw.Credential.APIKey()
	if base == "" || !ok {
		return base
	}
	if len(envelope) != 0 {
		// Decryption already authenticated the randomized envelope against
		// this tenant and provider. Re-sealing also changes its state scope.
		return crypto.SHA256Hex("db:" + base + string(envelope))
	}
	// The fixed-width namespace precedes the variable-length host credential.
	scope := base + raw.TenantID.String() + raw.ProviderID.UUID().String()
	return hex.EncodeToString(crypto.HMACSHA256(hostScopeKey, scope+key.Reveal()))
}
