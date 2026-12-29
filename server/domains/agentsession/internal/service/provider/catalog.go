package provider

import (
	"context"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// RefreshModelCatalog performs discovery or fills gaps in a saved catalog.
// Both paths fetch outside the transaction and reject a stale snapshot.
func (s *Service) RefreshModelCatalog(ctx context.Context, in llm.RefreshModelCatalogInput) (llm.RefreshModelCatalogResult, error) {
	if err := s.requireProviderAccess(ctx, in.TenantID, in.ProviderID, public.PermProvidersWrite); err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	if source := strings.TrimSpace(in.ModelsDevSource); source != "" {
		return s.fillCatalogWindows(ctx, in, source)
	}
	if s.fetchModels == nil {
		return llm.RefreshModelCatalogResult{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "model discovery is not configured")
	}
	var snapshot store.ProviderRecord
	err := db.WithinTenantActorRead(ctx, s.tenantTx, in.TenantID, callerActorID(ctx), func(txCtx context.Context, reader db.Reader) error {
		var loadErr error
		snapshot, loadErr = s.store.GetProviderForResolution(txCtx, reader, in.TenantID, in.ProviderID)
		return loadErr
	})
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	if snapshot.Protocol == llm.ProtocolACP {
		return llm.RefreshModelCatalogResult{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "ACP model options are supplied by the device")
	}
	models, err := s.fetchModels(ctx, snapshot)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	if models == nil {
		return llm.RefreshModelCatalogResult{}, apperr.New(apperr.KindDependency, llm.CodeUpstreamFailed, "missing upstream model catalog")
	}
	updated, _, err := s.updateProvider(ctx, llm.UpdateProviderInput{
		TenantID: in.TenantID, ProviderID: in.ProviderID, Models: &models,
	}, &snapshot.UpdatedAt)
	return llm.RefreshModelCatalogResult{Provider: updated}, err
}

// Supplement the exact catalog the administrator can already see. This operation
// neither resolves the provider credential nor requires the provider to be online.
func (s *Service) fillCatalogWindows(ctx context.Context, in llm.RefreshModelCatalogInput, source string) (llm.RefreshModelCatalogResult, error) {
	p, err := s.getProvider(ctx, in.TenantID, in.ProviderID)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	if enabledErr := requireEnabled(p.Enabled); enabledErr != nil {
		return llm.RefreshModelCatalogResult{}, enabledErr
	}
	if s.fillWindows == nil || p.Config.Protocol() == llm.ProtocolACP || p.Models == nil {
		return llm.RefreshModelCatalogResult{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "a stored HTTP model catalog is required")
	}
	filled, err := s.fillWindows(ctx, source, p.Models)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	if filled == 0 {
		err = db.WithinTenantActorTx(ctx, s.tenantTx, in.TenantID, callerActorID(ctx), nil, func(txCtx context.Context, tx db.Tx) error {
			enabled, updatedAt, lockErr := s.store.LockProviderVersion(txCtx, tx, in.TenantID, in.ProviderID)
			if lockErr != nil {
				return lockErr
			}
			if versionErr := checkProviderVersion(updatedAt, &p.UpdatedAt); versionErr != nil {
				return versionErr
			}
			return requireEnabled(enabled)
		})
	} else {
		p, _, err = s.updateProvider(ctx, llm.UpdateProviderInput{
			TenantID: in.TenantID, ProviderID: in.ProviderID, Models: &p.Models,
		}, &p.UpdatedAt)
	}
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	return llm.RefreshModelCatalogResult{Provider: p, FilledContextWindows: filled}, nil
}

func requireEnabled(enabled bool) error {
	if !enabled {
		return apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "provider is disabled")
	}
	return nil
}

func changesCredentials(cur store.ProviderRecord, in *llm.UpdateProviderInput) bool {
	return (in.AuthMode != nil && *in.AuthMode != cur.AuthMode) ||
		in.SecretUpdate.Kind() == llm.SecretUpdateReplace ||
		(in.SecretUpdate.Kind() == llm.SecretUpdateClear && len(cur.SecretCiphertext) != 0)
}

func resolveHTTPConfig(cur store.ProviderRecord, old llm.ProtocolConfig, in *llm.UpdateProviderInput) (llm.ProtocolConfig, error) {
	credentialsChanged := changesCredentials(cur, in)
	if in.Config == nil && (in.Models != nil || !credentialsChanged) {
		return old, nil
	}
	before, err := domain.ResolveEndpoint(old)
	if err != nil {
		return nil, err
	}
	if !credentialsChanged {
		after, err := domain.ResolveEndpoint(in.Config)
		if err != nil {
			return nil, err
		}
		if before.EndpointDigest() == after.EndpointDigest() && before.APIVersion == after.APIVersion &&
			slices.Equal(before.BetaHeaders, after.BetaHeaders) {
			return in.Config, nil
		}
	}
	in.Models = new([]llm.ModelSpec)
	if in.Config == nil {
		if before.DefaultModel == "" {
			return old, nil
		}
		in.Config = domain.ReconcileModelChoices(old, nil)
		return in.Config, nil
	}
	return domain.ClearInheritedModelChoices(in.Config, before), nil
}
