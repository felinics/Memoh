package provider

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type catalogRefresh struct {
	version time.Time
	extras  []llm.ModelSpec
}

// RefreshModelCatalog performs discovery or fills gaps in a saved catalog.
// Both paths fetch outside the transaction and reject a stale snapshot.
func (s *Service) RefreshModelCatalog(ctx context.Context, in llm.RefreshModelCatalogInput) (llm.RefreshModelCatalogResult, error) {
	if err := s.requireProviderAccess(ctx, in.TenantID, in.ProviderID, public.PermProvidersWrite); err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	source := strings.TrimSpace(in.ModelsDevSource)
	if source == "" && s.fetchModels == nil {
		return llm.RefreshModelCatalogResult{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "model discovery is not configured")
	}
	var snapshot store.ProviderRecord
	err := db.WithinTenantActorRead(ctx, s.tenantTx, in.TenantID, callerActorID(ctx), func(txCtx context.Context, reader db.Reader) error {
		if source != "" {
			// An explicit source supplements saved rows without resolving credentials.
			view, err := s.store.GetProvider(txCtx, reader, in.TenantID, in.ProviderID)
			if err != nil {
				return err
			}
			snapshot = store.ProviderRecord{
				Protocol: view.Protocol, Enabled: view.Enabled, UpdatedAt: view.UpdatedAt,
				ConfigJSON: view.ConfigJSON, ModelsJSON: view.ModelsJSON,
			}
			return nil
		}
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
	if err = requireEnabled(snapshot.Enabled); err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	catalog, err := domain.DecodeProviderCatalog(snapshot.Protocol, snapshot.ConfigJSON, snapshot.ModelsJSON)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	if source == "" {
		if err = s.discover(ctx, snapshot, &catalog); err != nil {
			return llm.RefreshModelCatalogResult{}, err
		}
	} else if s.fillMetadata == nil || catalog.WithExtras() == nil {
		return llm.RefreshModelCatalogResult{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "a stored HTTP model catalog is required")
	}
	filled, err := s.supplement(ctx, &catalog, source)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	updated, _, err := s.updateProvider(ctx, llm.UpdateProviderInput{
		TenantID: in.TenantID, ProviderID: in.ProviderID, Models: &catalog.Base,
	}, &catalogRefresh{version: snapshot.UpdatedAt, extras: catalog.ExtraMetadata})
	return llm.RefreshModelCatalogResult{Provider: updated, FilledContextWindows: filled}, err
}

func (s *Service) discover(ctx context.Context, snapshot store.ProviderRecord, catalog *domain.ProviderCatalog) error {
	models, err := s.fetchModels(ctx, snapshot)
	if err == nil && models == nil {
		err = apperr.New(apperr.KindDependency, llm.CodeUpstreamFailed, "missing upstream model catalog")
	}
	if err == nil {
		catalog.Base = models
		return nil
	}
	// A gateway may not implement /models at all. Keep any prior rows, but
	// never treat access, configuration or cancellation errors as discovery.
	ae, ok := errors.AsType[*apperr.Error](err)
	if ctx.Err() != nil || !ok || ae.Code != llm.CodeUpstreamFailed ||
		catalog.Settings == nil || len(catalog.Settings.ExtraModelIDs) == 0 {
		return err
	}
	s.logger.WarnContext(ctx, "llmrequests_discovery_using_configured_models")
	return nil
}

func (s *Service) supplement(ctx context.Context, catalog *domain.ProviderCatalog, source string) (int32, error) {
	if s.fillMetadata == nil {
		return 0, nil
	}
	rows := catalog.WithExtras()
	filled, err := s.fillMetadata(ctx, catalog.Config.Protocol(), source, rows)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		if source != "" {
			return 0, err
		}
		s.logger.WarnContext(ctx, "llmrequests_reference_catalog_unavailable")
		return 0, nil
	}
	baseCount := len(catalog.Base)
	if catalog.Base != nil {
		catalog.Base = rows[:baseCount]
	}
	catalog.ExtraMetadata = rows[baseCount:]
	return filled, nil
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
