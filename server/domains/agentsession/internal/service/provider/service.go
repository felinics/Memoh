// Package provider manages tenant connections and their model catalogs.
package provider

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const procListProviders = "/memoh.llmrequests.v1.LlmProviderService/ListProviders"

var _ llm.Service = (*Service)(nil)

// Prober executes live provider connectivity probes.
type Prober interface {
	Probe(ctx context.Context, in llm.ProbeProviderInput) (llm.ProbeResult, error)
}

// Options configures provider management. Non-positive page bounds use kernel defaults.
type Options struct {
	DefaultPageSize            int32
	MaxPageSize                int32
	AllowInsecureCustomBaseURL bool
}

// Dependencies supplies persistence, encryption, pagination, probing, and observability handles.
type Dependencies struct {
	TenantTx          db.TenantTransactor
	Store             *store.Store
	Keyring           *crypto.Keyring
	CursorSealer      *pagination.Sealer
	Prober            Prober
	ACPBridge         public.ACPBridge
	ACPEnvDirectory   public.ACPEnvironmentDirectory
	FetchModels       func(context.Context, store.ProviderRecord) ([]llm.ModelSpec, error)
	FillMetadata      func(context.Context, llm.Protocol, string, []llm.ModelSpec) (int32, error)
	OnProviderChanged func(context.Context, uuid.UUID, llm.ProviderID)
	Logger            *slog.Logger
	Now               func() time.Time

	CheckWorkspaceBinding func(context.Context, workspace.WorkspaceID) error
}

// Service manages providers with tenant-isolated FORCE RLS transactions and AEAD secret encryption.
type Service struct {
	opts              Options
	tenantTx          db.TenantTransactor
	store             *store.Store
	keyring           *crypto.Keyring
	cursorSealer      *pagination.Sealer
	prober            Prober
	acpBridge         public.ACPBridge
	acpEnvDirectory   public.ACPEnvironmentDirectory
	fetchModels       func(context.Context, store.ProviderRecord) ([]llm.ModelSpec, error)
	fillMetadata      func(context.Context, llm.Protocol, string, []llm.ModelSpec) (int32, error)
	onProviderChanged func(context.Context, uuid.UUID, llm.ProviderID)
	logger            *slog.Logger
	now               func() time.Time
	usageMu           sync.RWMutex
	usageCache        map[usageCacheKey]cachedACPUsage

	checkWorkspaceBinding func(context.Context, workspace.WorkspaceID) error
}

type providerUpdate struct {
	store.ProviderRecord
	discoverModels bool
	settings       *llm.ModelSettings
}

// New constructs a provider management Service.
func New(opts Options, deps Dependencies) *Service {
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		opts:              opts,
		tenantTx:          deps.TenantTx,
		store:             deps.Store,
		keyring:           deps.Keyring,
		cursorSealer:      deps.CursorSealer,
		prober:            deps.Prober,
		acpBridge:         deps.ACPBridge,
		acpEnvDirectory:   deps.ACPEnvDirectory,
		fetchModels:       deps.FetchModels,
		fillMetadata:      deps.FillMetadata,
		onProviderChanged: deps.OnProviderChanged,
		logger:            logger,
		now:               nowFn,
		usageCache:        make(map[usageCacheKey]cachedACPUsage),

		checkWorkspaceBinding: deps.CheckWorkspaceBinding,
	}
}

// CreateProvider validates the full aggregate state, encrypts any supplied API key, and persists a new tenant-scoped provider.
func (s *Service) CreateProvider(ctx context.Context, in llm.CreateProviderInput) (llm.Provider, error) {
	if err := shared.AuthorizeProvider(ctx, in.TenantID, public.PermProvidersWrite); err != nil {
		return llm.Provider{}, err
	}
	rec, normCfg, normModels, err := s.buildCreateRecord(ctx, in)
	if err != nil {
		return llm.Provider{}, err
	}
	if err = s.checkEnvironment(ctx, normCfg); err != nil {
		return llm.Provider{}, err
	}
	actorID := effectiveActorID(ctx, rec.OwnerUserID)
	var created store.ProviderView
	err = db.WithinTenantActorTx(ctx, s.tenantTx, in.TenantID, actorID, nil, func(txCtx context.Context, tx db.Tx) error {
		var createErr error
		created, createErr = s.store.CreateProvider(txCtx, tx, rec)
		return createErr
	})
	if err != nil {
		return llm.Provider{}, err
	}
	s.logger.InfoContext(ctx, "llmrequests_provider_created",
		slog.String("tenant_id", in.TenantID.String()),
		slog.String("provider_id", created.ID.String()),
		slog.String("protocol", string(created.Protocol)),
		slog.String("owner_scope", string(created.OwnerScope)),
	)
	p := toSafeProviderForCaller(ctx, created, normCfg, normModels)
	p.ModelSettings = in.ModelSettings
	return s.enrichProviderEnvironment(ctx, p), nil
}

// GetProvider loads one tenant-scoped safe Provider view without returning any secret material.
func (s *Service) GetProvider(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (llm.Provider, error) {
	if err := s.requireProviderAccess(ctx, tenantID, providerID, public.PermProvidersRead); err != nil {
		return llm.Provider{}, err
	}
	p, err := s.getProvider(ctx, tenantID, providerID)
	if err != nil {
		return llm.Provider{}, err
	}
	return s.enrichProviderEnvironment(ctx, p), nil
}

// ListModels uses only the same tenant-scoped, credential-free read as GetProvider.
func (s *Service) ListModels(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (llm.ModelCatalog, error) {
	p, err := s.GetProvider(ctx, tenantID, providerID)
	if err != nil {
		return nil, err
	}
	return domain.ListModels(p)
}

// ListProviders returns one keyset-paginated page of tenant-scoped safe Provider views.
func (s *Service) ListProviders(ctx context.Context, params llm.ListProvidersParams) (llm.ProviderPage, error) {
	if err := shared.AuthorizeProvider(ctx, params.TenantID, public.PermProvidersRead); err != nil {
		return llm.ProviderPage{}, err
	}
	plan, err := s.prepareProviderList(params)
	if err != nil {
		return llm.ProviderPage{}, err
	}
	if storeErr := s.requireStore(); storeErr != nil {
		return llm.ProviderPage{}, storeErr
	}
	page, err := pagination.FetchPage(ctx, s.cursorSealer, plan,
		func(ctx context.Context, cur *pagination.Cursor) ([]store.ProviderView, error) {
			return s.fetchProviderList(ctx, store.ProviderListQuery{
				TenantID: params.TenantID, Protocol: params.Protocol, OwnerScope: params.OwnerScope, Enabled: params.Enabled,
				CursorTS: cur.TimeParam(), CursorID: cur.UUIDParam(), Backward: cur.IsBackward(),
				PageLimit: plan.Limit,
			})
		},
		func(row store.ProviderView) pagination.Cursor {
			return pagination.TimeUUIDCursor(row.CreatedAt, row.ID.UUID())
		},
	)
	if err != nil {
		return llm.ProviderPage{}, err
	}
	items, err := decodeProviderViewsForCaller(ctx, page.Items)
	if err != nil {
		return llm.ProviderPage{}, err
	}
	items = s.enrichProvidersEnvironments(ctx, items)
	// An ACP provider may remain shared after its workspace becomes private.
	// Never return a stale environment ID, probe result or device name.
	items = slices.DeleteFunc(items, func(p llm.Provider) bool {
		cfg, ok := p.Config.(llm.ACPConfig)
		return ok && cfg.EnvironmentOnline == nil && s.checkEnvironment(ctx, cfg) != nil
	})
	return llm.ProviderPage{
		Items:         items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// UpdateProvider merges and validates changes under the provider row lock.
// It returns the saved provider and whether its HTTP connection needs model discovery.
func (s *Service) UpdateProvider(ctx context.Context, in llm.UpdateProviderInput) (llm.Provider, bool, error) {
	if err := s.requireProviderAccess(ctx, in.TenantID, in.ProviderID, public.PermProvidersWrite); err != nil {
		return llm.Provider{}, false, err
	}
	p, err := s.getProvider(ctx, in.TenantID, in.ProviderID)
	if err != nil {
		return llm.Provider{}, false, err
	}
	if in.ModelSettings != nil && len(in.ModelSettings.ExtraModelIDs) > 0 &&
		(p.ModelSettings == nil || !slices.Equal(in.ModelSettings.ExtraModelIDs, p.ModelSettings.ExtraModelIDs)) {
		if err := domain.ValidateModelSettings(p.Config.Protocol(), in.ModelSettings); err != nil {
			return llm.Provider{}, false, err
		}
		catalog := domain.ProviderCatalog{Config: p.Config, Settings: in.ModelSettings}
		if _, err := s.supplement(ctx, &catalog, ""); err != nil {
			return llm.Provider{}, false, err
		}
		return s.updateProvider(ctx, in, &catalogRefresh{version: p.UpdatedAt, extras: catalog.ExtraMetadata})
	}
	return s.updateProvider(ctx, in, nil)
}

// DeleteProvider permanently removes one tenant-scoped provider row.
func (s *Service) DeleteProvider(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) error {
	if err := s.requireProviderAccess(ctx, tenantID, providerID, public.PermProvidersWrite); err != nil {
		return err
	}
	actorID := callerActorID(ctx)
	if err := db.WithinTenantActorTx(ctx, s.tenantTx, tenantID, actorID, nil, func(txCtx context.Context, tx db.Tx) error {
		cur, loadErr := s.store.GetProviderForUpdate(txCtx, tx, tenantID, providerID)
		if loadErr != nil {
			return loadErr
		}
		if !canModifyProvider(ctx, cur.OwnerScope, cur.OwnerUserID) {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "caller cannot delete this provider")
		}
		inUse, useErr := s.store.HasActiveSessionUsingProvider(txCtx, tx, tenantID, providerID, nil)
		if useErr != nil {
			return useErr
		}
		if inUse {
			return apperr.New(apperr.KindPrecondition, llm.CodeProviderInUse, "provider cannot be deleted while an active session turn uses it")
		}
		deleted, delErr := s.store.DeleteProvider(txCtx, tx, tenantID, providerID)
		if delErr != nil {
			return delErr
		}
		if !deleted {
			return apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "LLM provider not found")
		}
		return nil
	}); err != nil {
		return err
	}
	s.evictUsageCache(tenantID, providerID)
	if s.onProviderChanged != nil {
		s.onProviderChanged(ctx, tenantID, providerID)
	}
	s.logger.InfoContext(ctx, "llmrequests_provider_deleted",
		slog.String("tenant_id", tenantID.String()),
		slog.String("provider_id", providerID.String()),
	)
	return nil
}

// TransferProviderScope atomically migrates a provider between personal user scope and team tenant scope.
func (s *Service) TransferProviderScope(ctx context.Context, in llm.TransferProviderScopeInput) (llm.TransferProviderScopeResult, error) {
	actorID, err := s.validateTransferScopeInput(ctx, in)
	if err != nil {
		return llm.TransferProviderScopeResult{}, err
	}
	if _, err = s.getProvider(ctx, in.TenantID, in.ProviderID); err != nil {
		return llm.TransferProviderScopeResult{}, err
	}
	var result llm.TransferProviderScopeResult
	err = db.WithinTenantActorTx(ctx, s.tenantTx, in.TenantID, actorID, nil, func(txCtx context.Context, tx db.Tx) error {
		var txErr error
		result, txErr = s.transferScopeLocked(txCtx, tx, in, actorID)
		return txErr
	})
	if err != nil {
		return llm.TransferProviderScopeResult{}, err
	}
	if result.Changed {
		s.evictUsageCache(in.TenantID, in.ProviderID)
		if s.onProviderChanged != nil {
			s.onProviderChanged(ctx, in.TenantID, in.ProviderID)
		}
		s.logger.InfoContext(ctx, "llmrequests_provider_scope_transferred",
			slog.String("tenant_id", in.TenantID.String()),
			slog.String("provider_id", in.ProviderID.String()),
			slog.String("target_scope", string(in.TargetScope)),
		)
	}
	result.Provider = s.enrichProviderEnvironment(ctx, result.Provider)
	return result, nil
}

// ProbeProvider delegates live credential and latency probing to the configured LLM Client.
func (s *Service) ProbeProvider(ctx context.Context, in llm.ProbeProviderInput) (llm.ProbeResult, error) {
	if err := shared.AuthorizeProvider(ctx, in.TenantID, public.PermProvidersWrite); err != nil {
		return llm.ProbeResult{}, err
	}
	if s.prober == nil {
		return llm.ProbeResult{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "LLM prober is not configured")
	}
	return s.prober.Probe(ctx, in)
}

func (s *Service) requireProviderAccess(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID, permission authctx.Permission) error {
	if err := shared.AuthorizeProvider(ctx, tenantID, permission); err != nil {
		return err
	}
	if err := domain.ValidateTenantAndProvider(tenantID, providerID); err != nil {
		return err
	}
	return s.requireStore()
}

func (s *Service) getProvider(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (llm.Provider, error) {
	var view store.ProviderView
	err := db.WithinTenantActorRead(ctx, s.tenantTx, tenantID, callerActorID(ctx), func(txCtx context.Context, r db.Reader) error {
		var loadErr error
		view, loadErr = s.store.GetProvider(txCtx, r, tenantID, providerID)
		return loadErr
	})
	if err != nil {
		return llm.Provider{}, err
	}
	p, err := decodeProviderViewForCaller(ctx, view)
	if err != nil {
		return llm.Provider{}, err
	}
	if err = s.checkEnvironment(ctx, p.Config); err != nil {
		return llm.Provider{}, err
	}
	return p, nil
}

func checkProviderVersion(updatedAt time.Time, expected *time.Time) error {
	if expected != nil && !updatedAt.Equal(*expected) {
		return apperr.New(apperr.KindPrecondition, llm.CodeProviderInvalidInput, "provider changed during discovery; refresh again")
	}
	return nil
}

func (s *Service) updateProvider(ctx context.Context, in llm.UpdateProviderInput, refresh *catalogRefresh) (llm.Provider, bool, error) {
	var updated llm.Provider
	var changed, discover bool
	actorID := callerActorID(ctx)
	err := db.WithinTenantActorTx(ctx, s.tenantTx, in.TenantID, actorID, nil, func(txCtx context.Context, tx db.Tx) error {
		cur, err := s.store.GetProviderForUpdate(txCtx, tx, in.TenantID, in.ProviderID)
		if err != nil {
			return err
		}
		if !canModifyProvider(ctx, cur.OwnerScope, cur.OwnerUserID) {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "caller cannot modify this provider")
		}
		if refresh != nil {
			if versionErr := checkProviderVersion(cur.UpdatedAt, &refresh.version); versionErr != nil {
				return versionErr
			}
		}
		next, cfg, models, err := s.applyUpdate(cur, refresh, in)
		if err != nil {
			return err
		}
		changed, discover = !next.UpdatedAt.Equal(cur.UpdatedAt), next.discoverModels
		if !changed {
			updated = toSafeProviderForCaller(ctx, store.ProviderView{
				ID: cur.ID, TenantID: cur.TenantID, OwnerScope: cur.OwnerScope, OwnerUserID: cur.OwnerUserID, DisplayName: cur.DisplayName,
				AuthMode: cur.AuthMode, SecretHint: cur.SecretHint,
				Enabled: cur.Enabled, CreatedAt: cur.CreatedAt, UpdatedAt: cur.UpdatedAt,
			}, cfg, models)
			updated.ModelSettings = next.settings
			return nil
		}
		saved, err := s.store.UpdateProvider(txCtx, tx, next.ProviderRecord)
		if err != nil {
			return err
		}
		updated = toSafeProviderForCaller(ctx, saved, cfg, models)
		updated.ModelSettings = next.settings
		return nil
	})
	if err != nil {
		return llm.Provider{}, false, err
	}
	if changed {
		s.evictUsageCache(in.TenantID, updated.ID)
		if s.onProviderChanged != nil {
			s.onProviderChanged(ctx, in.TenantID, updated.ID)
		}
		s.logger.InfoContext(ctx, "llmrequests_provider_updated",
			slog.String("tenant_id", in.TenantID.String()),
			slog.String("provider_id", updated.ID.String()),
		)
	}
	return s.enrichProviderEnvironment(ctx, updated), discover, nil
}

func (s *Service) prepareCreateCandidate(
	in llm.CreateProviderInput,
) (llm.ProtocolConfig, []llm.ModelSpec, llm.AuthMode, bool, error) {
	normCfg, err := domain.NormalizeAndValidateProtocolConfig(in.Config, s.opts.AllowInsecureCustomBaseURL)
	if err != nil {
		return nil, nil, "", false, err
	}
	normModels, err := domain.NormalizeAndValidateModels(normCfg.Protocol(), in.Models)
	if err != nil {
		return nil, nil, "", false, err
	}
	authMode := in.AuthMode
	if authMode == "" {
		authMode = domain.DefaultAuthMode(normCfg.Protocol())
	}
	rawKey, err := domain.ValidateAPIKey(in.Secret)
	if err != nil {
		return nil, nil, "", false, err
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	effective, err := domain.ApplyModelSettings(normCfg.Protocol(), normModels, in.ModelSettings)
	if err != nil {
		return nil, nil, "", false, err
	}
	if err := domain.ValidateProviderAggregate(normCfg, effective, authMode, rawKey != "", enabled); err != nil {
		return nil, nil, "", false, err
	}
	return normCfg, normModels, authMode, enabled, nil
}

func (s *Service) fetchProviderList(ctx context.Context, query store.ProviderListQuery) ([]store.ProviderView, error) {
	var rows []store.ProviderView
	if err := db.WithinTenantActorRead(ctx, s.tenantTx, query.TenantID, callerActorID(ctx), func(txCtx context.Context, r db.Reader) error {
		var listErr error
		rows, listErr = s.store.ListProviders(txCtx, r, query)
		return listErr
	}); err != nil {
		return nil, err
	}
	return rows, nil
}

// DecodeProviderView decodes a credential-free provider projection without opening a transaction.
func DecodeProviderView(row store.ProviderView) (llm.Provider, error) {
	catalog, err := domain.DecodeProviderCatalog(row.Protocol, row.ConfigJSON, row.ModelsJSON)
	if err != nil {
		return llm.Provider{}, err
	}
	models, err := catalog.Effective()
	if err != nil {
		return llm.Provider{}, err
	}
	p := toSafeProvider(row, catalog.Config, models)
	p.ModelSettings = catalog.Settings
	return p, nil
}

func decodeProviderViewForCaller(ctx context.Context, row store.ProviderView) (llm.Provider, error) {
	p, err := DecodeProviderView(row)
	if err != nil {
		return llm.Provider{}, err
	}
	return applyCallerReadOnly(ctx, p, row.OwnerScope, row.OwnerUserID), nil
}

func decodeProviderRecordView(ctx context.Context, rec store.ProviderRecord) (llm.Provider, error) {
	return decodeProviderViewForCaller(ctx, store.ProviderView{
		ID:          rec.ID,
		TenantID:    rec.TenantID,
		OwnerScope:  rec.OwnerScope,
		OwnerUserID: rec.OwnerUserID,
		DisplayName: rec.DisplayName,
		Protocol:    rec.Protocol,
		ConfigJSON:  rec.ConfigJSON,
		ModelsJSON:  rec.ModelsJSON,
		AuthMode:    rec.AuthMode,
		SecretHint:  rec.SecretHint,
		Enabled:     rec.Enabled,
		CreatedAt:   rec.CreatedAt,
		UpdatedAt:   rec.UpdatedAt,
	})
}

func decodeProviderViewsForCaller(ctx context.Context, rows []store.ProviderView) ([]llm.Provider, error) {
	items := make([]llm.Provider, 0, len(rows))
	for _, row := range rows {
		item, err := decodeProviderViewForCaller(ctx, row)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func (s *Service) applyUpdate(
	cur store.ProviderRecord,
	refresh *catalogRefresh,
	in llm.UpdateProviderInput,
) (providerUpdate, llm.ProtocolConfig, []llm.ModelSpec, error) {
	next := cur
	if in.DisplayName != nil {
		name, err := domain.ValidateDisplayName(*in.DisplayName)
		if err != nil {
			return providerUpdate{}, nil, nil, err
		}
		next.DisplayName = name
	}
	explicitCatalog := in.Models != nil
	catalog, finalModels, err := s.resolveUpdatedCatalog(cur, refresh, &in)
	if err != nil {
		return providerUpdate{}, nil, nil, err
	}
	if in.AuthMode != nil {
		next.AuthMode = *in.AuthMode
	}
	if in.Enabled != nil {
		next.Enabled = *in.Enabled
	}
	if err := validateAndEncodeUpdate(&next, in, catalog, finalModels); err != nil {
		return providerUpdate{}, nil, nil, err
	}
	if !providerChanged(cur, next, &in) {
		return providerUpdate{ProviderRecord: cur, settings: catalog.Settings}, catalog.Config, finalModels, nil
	}
	if err := s.applySecretUpdate(&next, in); err != nil {
		return providerUpdate{}, nil, nil, err
	}
	// A late discovery must not publish across an edit followed by its inverse.
	next.UpdatedAt = s.now().UTC().Truncate(time.Microsecond)
	if !next.UpdatedAt.After(cur.UpdatedAt) {
		next.UpdatedAt = cur.UpdatedAt.Add(time.Microsecond)
	}
	// Only connection invalidation turns an omitted catalog into a catalog write.
	discover := next.Enabled && cur.Protocol != llm.ProtocolACP && !explicitCatalog && (!cur.Enabled || in.Models != nil)
	return providerUpdate{ProviderRecord: next, discoverModels: discover, settings: catalog.Settings}, catalog.Config, finalModels, nil
}

func providerChanged(cur, next store.ProviderRecord, in *llm.UpdateProviderInput) bool {
	// JSONB may reorder keys and change whitespace, but null and [] are distinct catalogs.
	equalJSON := func(a, b []byte) bool {
		return bytes.Equal(a, b) || domain.JSONValuesEqualLossless(a, b)
	}
	return cur.DisplayName != next.DisplayName || cur.Enabled != next.Enabled || changesCredentials(cur, in) ||
		!equalJSON(cur.ConfigJSON, next.ConfigJSON) || !equalJSON(cur.ModelsJSON, next.ModelsJSON)
}

func validateAndEncodeUpdate(
	rec *store.ProviderRecord,
	in llm.UpdateProviderInput,
	catalog domain.ProviderCatalog,
	models []llm.ModelSpec,
) error {
	willHaveSecret, err := previewSecretTransition(len(rec.SecretCiphertext) > 0, in.SecretUpdate)
	if err != nil {
		return err
	}
	if err := domain.ValidateProviderAggregate(catalog.Config, models, rec.AuthMode, willHaveSecret, rec.Enabled); err != nil {
		return err
	}
	if in.Config != nil || in.ModelSettings != nil || (in.Models != nil && catalog.Settings != nil) {
		rawCfg, err := catalog.MarshalConfig()
		if err != nil {
			return err
		}
		rec.ConfigJSON = rawCfg
	}
	if in.Models != nil {
		rawModels, err := domain.MarshalModels(catalog.Base)
		if err != nil {
			return err
		}
		rec.ModelsJSON = rawModels
	}
	return nil
}

func (s *Service) resolveUpdatedConfig(cur store.ProviderRecord, existingCfg llm.ProtocolConfig, in *llm.UpdateProviderInput) (llm.ProtocolConfig, error) {
	if in.Config != nil {
		cfg, err := domain.NormalizeAndValidateProtocolConfig(in.Config, s.opts.AllowInsecureCustomBaseURL)
		if err != nil {
			return nil, err
		}
		if cfg.Protocol() != cur.Protocol {
			return nil, apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"provider protocol is immutable",
				"protocol_config",
				apperr.ViolationNotAllowed,
				"protocol_config must match existing provider protocol",
			)
		}
		// An explicit HTTP catalog belongs to the supplied connection.
		if in.Models != nil && cur.Protocol != llm.ProtocolACP {
			return cfg, nil
		}
		in.Config = cfg
	}
	if cur.Protocol != llm.ProtocolACP {
		return resolveHTTPConfig(cur, existingCfg, in)
	}
	curACP, curOK := existingCfg.(llm.ACPConfig)
	nextACP, nextOK := in.Config.(llm.ACPConfig)
	if !curOK || !nextOK {
		return existingCfg, nil
	}
	if nextACP.EnvironmentID != curACP.EnvironmentID {
		return nil, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"ACP provider environment_id is immutable",
			"acp.environment_id",
			apperr.ViolationNotAllowed,
			"environment_id cannot be mutated after provider creation",
		)
	}
	if strings.TrimSpace(curACP.Command) != nextACP.Command || !slices.Equal(curACP.Args, nextACP.Args) {
		nextACP.CachedConfigOptions = nil
		nextACP.ProbedCapabilities = nil
		nextACP.LastProbe = nil
	} else {
		if nextACP.ProbedCapabilities == nil {
			nextACP.ProbedCapabilities = curACP.ProbedCapabilities
		}
		if nextACP.LastProbe == nil {
			nextACP.LastProbe = curACP.LastProbe
		}
	}
	return nextACP, nil
}

func (s *Service) resolveUpdatedCatalog(cur store.ProviderRecord, refresh *catalogRefresh, in *llm.UpdateProviderInput) (domain.ProviderCatalog, []llm.ModelSpec, error) {
	catalog, err := domain.DecodeProviderCatalog(cur.Protocol, cur.ConfigJSON, cur.ModelsJSON)
	if err != nil {
		return domain.ProviderCatalog{}, nil, err
	}
	catalog.Config, err = s.resolveUpdatedConfig(cur, catalog.Config, in)
	if err != nil {
		return domain.ProviderCatalog{}, nil, err
	}
	if in.ModelSettings != nil {
		catalog.Settings = in.ModelSettings
	}
	if refresh != nil && refresh.extras != nil {
		catalog.ExtraMetadata = refresh.extras
	}
	if in.Models != nil {
		catalog.Base, err = domain.NormalizeAndValidateModels(cur.Protocol, *in.Models)
		if err != nil {
			return domain.ProviderCatalog{}, nil, err
		}
	}
	models, err := catalog.Effective()
	if err != nil {
		return domain.ProviderCatalog{}, nil, err
	}
	// Only inherited choices can be retired silently. Validate explicit choices as submitted.
	if (in.Models != nil || in.ModelSettings != nil) && models != nil && in.Config == nil {
		catalog.Config = domain.ReconcileModelChoices(catalog.Config, models)
		in.Config = catalog.Config
	}
	return catalog, models, nil
}

func previewSecretTransition(curHasSecret bool, upd llm.SecretUpdate) (bool, error) {
	switch upd.Kind() {
	case llm.SecretUpdateClear:
		return false, nil
	case llm.SecretUpdateReplace:
		if _, err := domain.ValidateAPIKey(upd.Secret()); err != nil {
			return false, err
		}
		return true, nil
	default:
		return curHasSecret, nil
	}
}

func (s *Service) applySecretUpdate(rec *store.ProviderRecord, in llm.UpdateProviderInput) error {
	switch in.SecretUpdate.Kind() {
	case llm.SecretUpdateClear:
		rec.SecretCiphertext = nil
		rec.SecretHint = ""
		return nil
	case llm.SecretUpdateReplace:
		ct, hint, err := domain.EncryptProviderSecret(s.keyring, in.TenantID, in.ProviderID, in.SecretUpdate.Secret())
		if err != nil {
			return err
		}
		rec.SecretCiphertext = ct
		rec.SecretHint = hint
		return nil
	default:
		return nil
	}
}

func marshalProviderBlobs(catalog domain.ProviderCatalog) ([]byte, []byte, error) {
	cfgJSON, err := catalog.MarshalConfig()
	if err != nil {
		return nil, nil, err
	}
	modelsJSON, err := domain.MarshalModels(catalog.Base)
	if err != nil {
		return nil, nil, err
	}
	return cfgJSON, modelsJSON, nil
}

func (s *Service) prepareProviderList(params llm.ListProvidersParams) (pagination.PreparedList, error) {
	if params.Protocol != "" && !params.Protocol.Valid() {
		return pagination.PreparedList{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid protocol filter",
			"protocol",
			apperr.ViolationInvalidEnum,
			"expected a supported provider protocol",
		)
	}
	if params.OwnerScope != "" && !params.OwnerScope.Valid() {
		return pagination.PreparedList{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid owner_scope filter",
			"owner_scope",
			apperr.ViolationInvalidEnum,
			"expected tenant or user",
		)
	}
	plan, err := pagination.PrepareList(s.cursorSealer, pagination.ListRequest{
		Procedure:      procListProviders,
		PrincipalScope: pagination.PrincipalTenant(params.TenantID),
		SortField:      "created_at",
		SortDirection:  pagination.SortDesc,
		CursorKind:     pagination.CursorTime,
		FilterDigest: pagination.NewFilterHasher().
			String("protocol", string(params.Protocol)).
			String("owner_scope", string(params.OwnerScope)).
			OptionalBool("enabled", params.Enabled).
			Hex(),
		PageSize:        params.PageSize,
		DefaultPageSize: s.opts.DefaultPageSize,
		MaxPageSize:     s.opts.MaxPageSize,
		PageToken:       params.PageToken,
	})
	if errors.Is(err, pagination.ErrPageLimitOverflow) {
		return pagination.PreparedList{}, apperr.New(
			apperr.KindInternal,
			llm.CodeProviderStoreFailed,
			"provider pagination page size exceeds int32 lookahead bound",
		)
	}

	return plan, err
}

func (s *Service) requireStore() error {
	if s.tenantTx == nil || s.store == nil {
		return apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "LLM provider persistence is not configured")
	}
	return nil
}

func toSafeProvider(view store.ProviderView, cfg llm.ProtocolConfig, models []llm.ModelSpec) llm.Provider {
	scope := normalizedOwnerScope(view.OwnerScope)
	var ownerUserID uuid.UUID
	if view.OwnerUserID != nil {
		ownerUserID = *view.OwnerUserID
	}
	if cfgVal, ok := cfg.(llm.ACPConfig); ok && cfgVal.DefaultConfigOverrides != nil {
		cfgVal.DefaultConfigOverrides = maps.Clone(cfgVal.DefaultConfigOverrides)
		cfg = cfgVal
	}
	return llm.Provider{
		ID:          view.ID,
		TenantID:    view.TenantID,
		OwnerScope:  scope,
		OwnerUserID: ownerUserID,
		DisplayName: view.DisplayName,
		Config:      cfg,
		Models:      models,
		AuthMode:    view.AuthMode,
		HasSecret:   view.SecretHint != "",
		SecretHint:  view.SecretHint,
		Enabled:     view.Enabled,
		CreatedAt:   view.CreatedAt,
		UpdatedAt:   view.UpdatedAt,
	}
}

func toSafeProviderForCaller(ctx context.Context, view store.ProviderView, cfg llm.ProtocolConfig, models []llm.ModelSpec) llm.Provider {
	return applyCallerReadOnly(ctx, toSafeProvider(view, cfg, models), view.OwnerScope, view.OwnerUserID)
}

func applyCallerReadOnly(ctx context.Context, p llm.Provider, scope llm.OwnerScope, ownerUserID *uuid.UUID) llm.Provider {
	if ac, ok := authctx.FromContext(ctx); ok && ac.ActorID != uuid.Nil() {
		p.ReadOnly = !canModifyProvider(ctx, normalizedOwnerScope(scope), ownerUserID)
	}
	return p
}

func (s *Service) buildCreateRecord(ctx context.Context, in llm.CreateProviderInput) (store.ProviderRecord, llm.ProtocolConfig, []llm.ModelSpec, error) {
	displayName, err := domain.ValidateDisplayName(in.DisplayName)
	if err != nil {
		return store.ProviderRecord{}, nil, nil, err
	}
	ownerScope, ownerUserID, err := resolveCreateOwnership(ctx, in.OwnerScope, in.OwnerUserID)
	if err != nil {
		return store.ProviderRecord{}, nil, nil, err
	}
	normCfg, normModels, authMode, enabled, err := s.prepareCreateCandidate(in)
	if err != nil {
		return store.ProviderRecord{}, nil, nil, err
	}
	catalog := domain.ProviderCatalog{Config: normCfg, Base: normModels, Settings: in.ModelSettings}
	if catalog.Settings != nil && len(catalog.Settings.ExtraModelIDs) > 0 {
		if _, err = s.supplement(ctx, &catalog, ""); err != nil {
			return store.ProviderRecord{}, nil, nil, err
		}
	}
	effective, err := catalog.Effective()
	if err != nil {
		return store.ProviderRecord{}, nil, nil, err
	}
	cfgJSON, modelsJSON, err := marshalProviderBlobs(catalog)
	if err != nil {
		return store.ProviderRecord{}, nil, nil, err
	}
	if storeErr := s.requireStore(); storeErr != nil {
		return store.ProviderRecord{}, nil, nil, storeErr
	}
	providerID := llm.NewProviderID()
	ciphertext, hint, err := domain.EncryptProviderSecret(s.keyring, in.TenantID, providerID, in.Secret)
	if err != nil {
		return store.ProviderRecord{}, nil, nil, err
	}
	ts := s.now().UTC()
	return store.ProviderRecord{
		ID:               providerID,
		TenantID:         in.TenantID,
		OwnerScope:       ownerScope,
		OwnerUserID:      ownerUserID,
		DisplayName:      displayName,
		Protocol:         normCfg.Protocol(),
		ConfigJSON:       cfgJSON,
		ModelsJSON:       modelsJSON,
		AuthMode:         authMode,
		SecretCiphertext: ciphertext,
		SecretHint:       hint,
		Enabled:          enabled,
		CreatedAt:        ts,
		UpdatedAt:        ts,
	}, normCfg, effective, nil
}

func (s *Service) validateTransferScopeInput(ctx context.Context, in llm.TransferProviderScopeInput) (uuid.UUID, error) {
	if err := s.requireProviderAccess(ctx, in.TenantID, in.ProviderID, public.PermProvidersWrite); err != nil {
		return uuid.Nil(), err
	}
	if !in.TargetScope.Valid() {
		return uuid.Nil(), apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid target_scope",
			"target_scope",
			apperr.ViolationInvalidEnum,
			"target_scope must be tenant or user",
		)
	}
	actorID := in.ActorID
	if actorID == uuid.Nil() {
		actorID = callerActorID(ctx)
	}
	if in.TargetScope == llm.OwnerScopeUser && actorID == uuid.Nil() {
		return uuid.Nil(), apperr.New(apperr.KindUnauthenticated, llm.CodeProviderInvalidInput, "authenticated actor is required for personal scope")
	}
	return actorID, nil
}

func (s *Service) transferScopeLocked(
	txCtx context.Context,
	tx db.Tx,
	in llm.TransferProviderScopeInput,
	actorID uuid.UUID,
) (llm.TransferProviderScopeResult, error) {
	cur, loadErr := s.store.GetProviderForUpdate(txCtx, tx, in.TenantID, in.ProviderID)
	if loadErr != nil {
		return llm.TransferProviderScopeResult{}, loadErr
	}
	if !canModifyProvider(txCtx, cur.OwnerScope, cur.OwnerUserID) {
		return llm.TransferProviderScopeResult{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "caller cannot transfer this provider")
	}
	if normalizedOwnerScope(cur.OwnerScope) == in.TargetScope {
		return unchangedScopeTransfer(txCtx, cur, actorID)
	}
	if err := s.checkScopeNarrowingAllowed(txCtx, tx, in, actorID); err != nil {
		return llm.TransferProviderScopeResult{}, err
	}
	var nextOwner *uuid.UUID
	if in.TargetScope == llm.OwnerScopeUser {
		owner := actorID
		nextOwner = &owner
	}
	nextUpdated := s.now().UTC().Truncate(time.Microsecond)
	if !nextUpdated.After(cur.UpdatedAt) {
		nextUpdated = cur.UpdatedAt.Add(time.Microsecond)
	}
	saved, upErr := s.store.TransferProviderScope(txCtx, tx, in.TenantID, in.ProviderID, in.TargetScope, nextOwner, nextUpdated)
	if upErr != nil {
		return llm.TransferProviderScopeResult{}, upErr
	}
	decoded, decErr := decodeProviderViewForCaller(txCtx, saved)
	if decErr != nil {
		return llm.TransferProviderScopeResult{}, decErr
	}
	return llm.TransferProviderScopeResult{Provider: decoded, Changed: true}, nil
}

func unchangedScopeTransfer(ctx context.Context, cur store.ProviderRecord, actorID uuid.UUID) (llm.TransferProviderScopeResult, error) {
	if normalizedOwnerScope(cur.OwnerScope) == llm.OwnerScopeUser && (cur.OwnerUserID == nil || *cur.OwnerUserID != actorID) {
		return llm.TransferProviderScopeResult{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "provider is owned by another user")
	}
	decoded, decErr := decodeProviderRecordView(ctx, cur)
	if decErr != nil {
		return llm.TransferProviderScopeResult{}, decErr
	}
	return llm.TransferProviderScopeResult{Provider: decoded, Changed: false}, nil
}

func (s *Service) checkScopeNarrowingAllowed(
	txCtx context.Context,
	tx db.Tx,
	in llm.TransferProviderScopeInput,
	actorID uuid.UUID,
) error {
	if in.TargetScope != llm.OwnerScopeUser {
		return nil
	}
	exclude := actorID
	inUse, useErr := s.store.HasActiveSessionUsingProvider(txCtx, tx, in.TenantID, in.ProviderID, &exclude)
	if useErr != nil {
		return useErr
	}
	if inUse {
		return apperr.New(apperr.KindPrecondition, llm.CodeProviderInUse, "provider cannot be moved to personal scope while another member has an active session turn")
	}
	return nil
}

func normalizedOwnerScope(scope llm.OwnerScope) llm.OwnerScope {
	if scope == "" {
		return llm.OwnerScopeTenant
	}
	return scope
}

func callerActorID(ctx context.Context) uuid.UUID {
	return shared.ProviderActorFromContext(ctx)
}

func effectiveActorID(ctx context.Context, ownerUserID *uuid.UUID) uuid.UUID {
	if ownerUserID != nil && *ownerUserID != uuid.Nil() {
		return *ownerUserID
	}
	return callerActorID(ctx)
}

func resolveCreateOwnership(ctx context.Context, requested llm.OwnerScope, explicitOwner uuid.UUID) (llm.OwnerScope, *uuid.UUID, error) {
	scope := requested
	if scope == "" {
		scope = llm.OwnerScopeTenant
	}
	if !scope.Valid() {
		return "", nil, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid owner_scope",
			"owner_scope",
			apperr.ViolationInvalidEnum,
			"owner_scope must be tenant or user",
		)
	}
	if scope == llm.OwnerScopeTenant {
		return llm.OwnerScopeTenant, nil, nil
	}
	ownerID := explicitOwner
	if ownerID == uuid.Nil() {
		ownerID = callerActorID(ctx)
	}
	if ownerID == uuid.Nil() {
		return "", nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "user-scoped providers require a user principal")
	}
	return llm.OwnerScopeUser, &ownerID, nil
}

func canModifyProvider(ctx context.Context, scope llm.OwnerScope, ownerUserID *uuid.UUID) bool {
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return false
	}
	if !slices.Contains(ac.Permissions, public.PermProvidersWrite) {
		return false
	}
	if normalizedOwnerScope(scope) == llm.OwnerScopeUser {
		actorID := callerActorID(ctx)
		return actorID != uuid.Nil() && ownerUserID != nil && *ownerUserID != uuid.Nil() && *ownerUserID == actorID
	}
	return true
}
