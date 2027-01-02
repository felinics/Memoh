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

var (
	_ llm.Service   = (*Service)(nil)
	_ providerStore = (*store.Store)(nil)
)

type providerStore interface {
	CreateProvider(ctx context.Context, tx db.Tx, rec store.ProviderRecord) (store.ProviderView, error)
	GetProvider(ctx context.Context, r db.Reader, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderView, error)
	GetProviderForResolution(ctx context.Context, r db.Reader, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderRecord, error)
	GetProviderForUpdate(ctx context.Context, tx db.Tx, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderRecord, error)
	UpdateProvider(ctx context.Context, tx db.Tx, rec store.ProviderRecord) (store.ProviderView, error)
	TransferProviderScope(ctx context.Context, tx db.Tx, tenantID uuid.UUID, providerID llm.ProviderID, targetScope llm.OwnerScope, ownerUserID *uuid.UUID, updatedAt time.Time) (store.ProviderView, error)
	DeleteProvider(ctx context.Context, tx db.Tx, tenantID uuid.UUID, providerID llm.ProviderID) (bool, error)
	HasActiveSessionUsingProvider(ctx context.Context, r db.Reader, tenantID uuid.UUID, providerID llm.ProviderID, excludeActorID *uuid.UUID) (bool, error)
	SumProviderUsage(ctx context.Context, r db.Reader, tenantID uuid.UUID, providerID llm.ProviderID, ownerUserID *uuid.UUID) (store.ProviderUsageSummary, error)
	ListProviders(ctx context.Context, r db.Reader, q store.ProviderListQuery) ([]store.ProviderView, error)
}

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
	TenantTx             db.TenantTransactor
	Store                *store.Store
	Keyring              *crypto.Keyring
	CursorSealer         *pagination.Sealer
	Prober               Prober
	ACPBridge            public.ACPBridge
	ACPEnvDirectory      public.ACPEnvironmentDirectory
	FetchUpstreamCatalog func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error)
	FetchModelReference  func(context.Context, map[string]struct{}, string) (domain.ReferenceResult, error)
	OnProviderChanged    func(context.Context, uuid.UUID, llm.ProviderID)
	Logger               *slog.Logger
	Now                  func() time.Time

	CheckWorkspaceBinding       func(context.Context, workspace.WorkspaceID) error
	CheckMemberWorkspaceBinding func(context.Context, uuid.UUID, uuid.UUID, workspace.WorkspaceID) error
}

// Service manages providers with tenant-isolated FORCE RLS transactions and AEAD secret encryption.
type Service struct {
	opts              Options
	tenantTx          db.TenantTransactor
	store             providerStore
	keyring           *crypto.Keyring
	cursorSealer      *pagination.Sealer
	prober            Prober
	acpBridge         public.ACPBridge
	acpEnvDirectory   public.ACPEnvironmentDirectory
	fetchUpstream     func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error)
	fetchReference    func(context.Context, map[string]struct{}, string) (domain.ReferenceResult, error)
	onProviderChanged func(context.Context, uuid.UUID, llm.ProviderID)
	logger            *slog.Logger
	now               func() time.Time
	usageMu           sync.RWMutex
	usageCache        map[usageCacheKey]cachedACPUsage

	checkWorkspaceBinding       func(context.Context, workspace.WorkspaceID) error
	checkMemberWorkspaceBinding func(context.Context, uuid.UUID, uuid.UUID, workspace.WorkspaceID) error
}

type providerUpdate struct {
	store.ProviderRecord
	discoverModels bool
	settings       *llm.ModelSettings
	catalogState   llm.CatalogManagementState
}

type updatedCatalogPlan struct {
	catalog         domain.ProviderCatalog
	projection      domain.CatalogProjection
	hasProjection   bool
	effectiveModels []llm.ModelSpec
	catalogState    llm.CatalogManagementState
	connectionReset bool
	configChanged   bool
	modelsChanged   bool
	layersChanged   bool
	refChanged      bool
}

type createRecordBlobs struct {
	configJSON    []byte
	modelsJSON    []byte
	refJSON       []byte
	extraIDsJSON  []byte
	overridesJSON []byte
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
	var st providerStore
	if deps.Store != nil {
		st = deps.Store
	}
	return &Service{
		opts:              opts,
		tenantTx:          deps.TenantTx,
		store:             st,
		keyring:           deps.Keyring,
		cursorSealer:      deps.CursorSealer,
		prober:            deps.Prober,
		acpBridge:         deps.ACPBridge,
		acpEnvDirectory:   deps.ACPEnvDirectory,
		fetchUpstream:     deps.FetchUpstreamCatalog,
		fetchReference:    deps.FetchModelReference,
		onProviderChanged: deps.OnProviderChanged,
		logger:            logger,
		now:               nowFn,
		usageCache:        make(map[usageCacheKey]cachedACPUsage),

		checkWorkspaceBinding:       deps.CheckWorkspaceBinding,
		checkMemberWorkspaceBinding: deps.CheckMemberWorkspaceBinding,
	}
}

// CreateProvider validates the full aggregate state, encrypts any supplied API key, and persists a new tenant-scoped provider.
func (s *Service) CreateProvider(ctx context.Context, in llm.CreateProviderInput) (llm.Provider, error) {
	if err := shared.AuthorizeProvider(ctx, in.TenantID, public.PermProvidersWrite); err != nil {
		return llm.Provider{}, err
	}
	rec, normCfg, err := s.buildCreateRecord(ctx, in)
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
	p, err := decodeProviderViewForCaller(ctx, created)
	if err != nil {
		return llm.Provider{}, err
	}
	s.logger.InfoContext(ctx, "llmrequests_provider_created",
		slog.String("tenant_id", in.TenantID.String()),
		slog.String("provider_id", created.ID.String()),
		slog.String("protocol", string(created.Protocol)),
		slog.String("owner_scope", string(created.OwnerScope)),
	)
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
	if err := s.requireProviderAccess(ctx, tenantID, providerID, public.PermProvidersRead); err != nil {
		return nil, err
	}
	var view store.ProviderView
	err := db.WithinTenantActorRead(ctx, s.tenantTx, tenantID, callerActorID(ctx), func(txCtx context.Context, r db.Reader) error {
		var loadErr error
		view, loadErr = s.store.GetProvider(txCtx, r, tenantID, providerID)
		return loadErr
	})
	if err != nil {
		return nil, err
	}
	catalog, err := decodeProviderViewCatalog(view)
	if err != nil {
		return nil, err
	}
	if view.Protocol == llm.ProtocolACP {
		if _, valErr := domain.NormalizeAndValidateModels(llm.ProtocolACP, catalog.Base); valErr != nil {
			return nil, valErr
		}
		if envErr := s.checkEnvironment(ctx, catalog.Config); envErr != nil {
			return nil, envErr
		}
		return domain.ListModels(toSafeProvider(view, catalog.Config, nil))
	}
	proj, err := domain.ProjectCatalog(catalog)
	if err != nil {
		return nil, err
	}
	return proj.HTTPView(), nil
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
	if err := validateUpdateInputPreconditions(in); err != nil {
		return llm.Provider{}, false, err
	}
	view, p, err := s.getProviderWithView(ctx, in.TenantID, in.ProviderID)
	if err != nil {
		return llm.Provider{}, false, err
	}
	var refresh *catalogRefresh
	if shouldFetchExtraReferenceForUpdate(view, p, in, s.fetchReference != nil) {
		prepared, ok, prepErr := s.prepareExtraReferenceRefresh(ctx, view, p, in)
		if prepErr != nil {
			return llm.Provider{}, false, prepErr
		}
		if ok {
			refresh = &prepared
		}
	}
	return s.updateProvider(ctx, in, refresh)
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
	_, p, err := s.getProviderWithView(ctx, tenantID, providerID)
	return p, err
}

func (s *Service) getProviderWithView(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderView, llm.Provider, error) {
	var view store.ProviderView
	err := db.WithinTenantActorRead(ctx, s.tenantTx, tenantID, callerActorID(ctx), func(txCtx context.Context, r db.Reader) error {
		var loadErr error
		view, loadErr = s.store.GetProvider(txCtx, r, tenantID, providerID)
		return loadErr
	})
	if err != nil {
		return store.ProviderView{}, llm.Provider{}, err
	}
	p, err := decodeProviderViewForCaller(ctx, view)
	if err != nil {
		return store.ProviderView{}, llm.Provider{}, err
	}
	if err = s.checkEnvironment(ctx, p.Config); err != nil {
		return store.ProviderView{}, llm.Provider{}, err
	}
	return view, p, nil
}

func timestampsEqualMicros(a, b time.Time) bool {
	return a.UTC().Truncate(time.Microsecond).Equal(b.UTC().Truncate(time.Microsecond))
}

func checkProviderVersion(updatedAt time.Time, expected *time.Time) error {
	if expected != nil && !timestampsEqualMicros(updatedAt, *expected) {
		return apperr.New(
			apperr.KindConflict,
			llm.CodeProviderInvalidInput,
			"provider was modified concurrently; reload and retry",
		).WithViolation(
			"expected_updated_at",
			apperr.ViolationConflict,
			"provider updated_at does not match expected_updated_at",
		)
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
		if in.ExpectedUpdatedAt != nil {
			if versionErr := checkProviderVersion(cur.UpdatedAt, in.ExpectedUpdatedAt); versionErr != nil {
				return versionErr
			}
		}
		if refresh != nil && !refresh.version.IsZero() {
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
			updated = toSafeProviderForCaller(ctx, providerRecordToView(cur), cfg, models)
			updated.ModelSettings = next.settings
			updated.CatalogState = next.catalogState
			return nil
		}
		saved, err := s.store.UpdateProvider(txCtx, tx, next.ProviderRecord)
		if err != nil {
			return err
		}
		decoded, decErr := decodeProviderViewForCaller(ctx, saved)
		if decErr != nil {
			return decErr
		}
		updated = decoded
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
	if err = domain.ValidateModelSettings(normCfg.Protocol(), in.ModelSettings); err != nil {
		return nil, nil, "", false, err
	}
	if normCfg.Protocol() == llm.ProtocolACP {
		if err = domain.ValidateProviderAggregate(normCfg, nil, authMode, rawKey != "", enabled); err != nil {
			return nil, nil, "", false, err
		}
		return normCfg, nil, authMode, enabled, nil
	}
	proj, err := domain.ProjectCatalog(domain.ProviderCatalog{
		Config:    normCfg,
		Base:      normModels,
		Settings:  in.ModelSettings.Clone(),
		Reference: domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered},
	})
	if err != nil {
		return nil, nil, "", false, err
	}
	if err = validateProjectedAggregate(normCfg, proj, authMode, rawKey != "", enabled); err != nil {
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
	catalog, err := decodeProviderViewCatalog(row)
	if err != nil {
		return llm.Provider{}, err
	}
	if row.Protocol == llm.ProtocolACP {
		if _, valErr := domain.NormalizeAndValidateModels(llm.ProtocolACP, catalog.Base); valErr != nil {
			return llm.Provider{}, valErr
		}
		return toSafeProvider(row, catalog.Config, nil), nil
	}
	proj, err := domain.ProjectCatalog(catalog)
	if err != nil {
		return llm.Provider{}, err
	}
	p := toSafeProvider(row, catalog.Config, proj.EffectiveModels())
	p.ModelSettings = catalog.Settings.Clone()
	p.CatalogState = proj.ManagementState()
	return p, nil
}

func decodeProviderViewCatalog(row store.ProviderView) (domain.ProviderCatalog, error) {
	return domain.DecodeProviderCatalogLayers(
		row.Protocol,
		row.ConfigJSON,
		row.ModelsJSON,
		row.ModelReferenceJSON,
		row.ExtraModelIDsJSON,
		row.ModelOverridesJSON,
	)
}

func decodeProviderRecordCatalog(rec store.ProviderRecord) (domain.ProviderCatalog, error) {
	return domain.DecodeProviderCatalogLayers(
		rec.Protocol,
		rec.ConfigJSON,
		rec.ModelsJSON,
		rec.ModelReferenceJSON,
		rec.ExtraModelIDsJSON,
		rec.ModelOverridesJSON,
	)
}

func providerRecordToView(rec store.ProviderRecord) store.ProviderView {
	return store.ProviderView{
		ID:                 rec.ID,
		TenantID:           rec.TenantID,
		OwnerScope:         rec.OwnerScope,
		OwnerUserID:        rec.OwnerUserID,
		DisplayName:        rec.DisplayName,
		Protocol:           rec.Protocol,
		ConfigJSON:         rec.ConfigJSON,
		ModelsJSON:         rec.ModelsJSON,
		ModelReferenceJSON: rec.ModelReferenceJSON,
		ExtraModelIDsJSON:  rec.ExtraModelIDsJSON,
		ModelOverridesJSON: rec.ModelOverridesJSON,
		AuthMode:           rec.AuthMode,
		SecretHint:         rec.SecretHint,
		Enabled:            rec.Enabled,
		CreatedAt:          rec.CreatedAt,
		UpdatedAt:          rec.UpdatedAt,
	}
}

func decodeProviderViewForCaller(ctx context.Context, row store.ProviderView) (llm.Provider, error) {
	p, err := DecodeProviderView(row)
	if err != nil {
		return llm.Provider{}, err
	}
	return applyCallerReadOnly(ctx, p, row.OwnerScope, row.OwnerUserID), nil
}

func decodeProviderRecordView(ctx context.Context, rec store.ProviderRecord) (llm.Provider, error) {
	return decodeProviderViewForCaller(ctx, providerRecordToView(rec))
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
	if err := validateUpdateInputPreconditions(in); err != nil {
		return providerUpdate{}, nil, nil, err
	}
	next := cur
	if err := applyUpdateScalarFields(&next, in); err != nil {
		return providerUpdate{}, nil, nil, err
	}
	explicitCatalog := in.Models != nil || in.CatalogAdmission != nil
	plan, err := s.resolveUpdatedCatalog(cur, refresh, &in)
	if err != nil {
		return providerUpdate{}, nil, nil, err
	}
	if err = validateAndEncodeUpdate(&next, in, plan); err != nil {
		return providerUpdate{}, nil, nil, err
	}
	if !providerChanged(cur, next, &in) {
		return providerUpdate{
			ProviderRecord: cur,
			settings:       plan.catalog.Settings.Clone(),
			catalogState:   plan.catalogState,
		}, plan.catalog.Config, plan.effectiveModels, nil
	}
	if err = s.applySecretUpdate(&next, in); err != nil {
		return providerUpdate{}, nil, nil, err
	}
	// A late discovery must not publish across an edit followed by its inverse.
	next.UpdatedAt = nextMonotonicTimestamp(s.now(), cur.UpdatedAt)
	// Only connection invalidation turns an omitted catalog into a catalog write.
	discover := next.Enabled && cur.Protocol != llm.ProtocolACP && !explicitCatalog && (!cur.Enabled || plan.connectionReset)
	return providerUpdate{
		ProviderRecord: next,
		discoverModels: discover,
		settings:       plan.catalog.Settings.Clone(),
		catalogState:   plan.catalogState,
	}, plan.catalog.Config, plan.effectiveModels, nil
}

func applyUpdateScalarFields(next *store.ProviderRecord, in llm.UpdateProviderInput) error {
	if in.DisplayName != nil {
		name, err := domain.ValidateDisplayName(*in.DisplayName)
		if err != nil {
			return err
		}
		next.DisplayName = name
	}
	if in.AuthMode != nil {
		next.AuthMode = *in.AuthMode
	}
	if in.Enabled != nil {
		next.Enabled = *in.Enabled
	}
	return nil
}

func nextMonotonicTimestamp(now, prev time.Time) time.Time {
	ts := now.UTC().Truncate(time.Microsecond)
	if !ts.After(prev) {
		return prev.Add(time.Microsecond)
	}
	return ts
}

func providerChanged(cur, next store.ProviderRecord, in *llm.UpdateProviderInput) bool {
	// JSONB may reorder keys and change whitespace, but null and [] are distinct catalogs.
	equalJSON := func(a, b []byte) bool {
		return bytes.Equal(a, b) || domain.JSONValuesEqualLossless(a, b)
	}
	equalLayer := func(a, b, fallback []byte) bool {
		if len(bytes.TrimSpace(a)) == 0 {
			a = fallback
		}
		if len(bytes.TrimSpace(b)) == 0 {
			b = fallback
		}
		return equalJSON(a, b)
	}
	emptyObj, emptyArr := []byte("{}"), []byte("[]")
	return cur.DisplayName != next.DisplayName || cur.Enabled != next.Enabled || changesCredentials(cur, in) ||
		!equalJSON(cur.ConfigJSON, next.ConfigJSON) ||
		!equalJSON(cur.ModelsJSON, next.ModelsJSON) ||
		!equalLayer(cur.ModelReferenceJSON, next.ModelReferenceJSON, emptyObj) ||
		!equalLayer(cur.ExtraModelIDsJSON, next.ExtraModelIDsJSON, emptyArr) ||
		!equalLayer(cur.ModelOverridesJSON, next.ModelOverridesJSON, emptyArr)
}

func validateAndEncodeUpdate(
	rec *store.ProviderRecord,
	in llm.UpdateProviderInput,
	plan updatedCatalogPlan,
) error {
	willHaveSecret, err := previewSecretTransition(len(rec.SecretCiphertext) > 0, in.SecretUpdate)
	if err != nil {
		return err
	}
	if rec.Protocol == llm.ProtocolACP {
		return encodeACPUpdate(rec, plan, willHaveSecret)
	}
	if err = validateProjectedAggregate(plan.catalog.Config, plan.projection, rec.AuthMode, willHaveSecret, rec.Enabled); err != nil {
		return err
	}
	if err = encodeUpdatedConfig(rec, plan); err != nil {
		return err
	}
	if plan.modelsChanged {
		rawModels, marErr := domain.MarshalModels(plan.catalog.Base)
		if marErr != nil {
			return marErr
		}
		rec.ModelsJSON = rawModels
	}
	return encodeUpdatedLayeredColumns(rec, plan)
}

func encodeACPUpdate(rec *store.ProviderRecord, plan updatedCatalogPlan, willHaveSecret bool) error {
	if err := domain.ValidateProviderAggregate(plan.catalog.Config, nil, rec.AuthMode, willHaveSecret, rec.Enabled); err != nil {
		return err
	}
	if !plan.configChanged {
		return nil
	}
	rawCfg, err := domain.MarshalProtocolConfig(plan.catalog.Config)
	if err != nil {
		return err
	}
	rec.ConfigJSON = rawCfg
	return nil
}

func encodeUpdatedConfig(rec *store.ProviderRecord, plan updatedCatalogPlan) error {
	if !plan.configChanged {
		return nil
	}
	var (
		rawCfg []byte
		err    error
	)
	if plan.catalog.Legacy {
		rawCfg, err = plan.catalog.MarshalConfig()
	} else {
		rawCfg, err = plan.catalog.MarshalLayeredConfig()
	}
	if err != nil {
		return err
	}
	rec.ConfigJSON = rawCfg
	return nil
}

func encodeUpdatedLayeredColumns(rec *store.ProviderRecord, plan updatedCatalogPlan) error {
	if plan.catalog.Legacy {
		return nil
	}
	if plan.refChanged {
		rawRef, err := domain.MarshalCatalogReference(plan.catalog.Reference)
		if err != nil {
			return err
		}
		rec.ModelReferenceJSON = rawRef
	}
	if !plan.layersChanged {
		return nil
	}
	extraIDs, overrides := extractSettingsSlices(plan.catalog.Settings)
	rawExtras, err := domain.MarshalExtraModelIDs(extraIDs)
	if err != nil {
		return err
	}
	rawOverrides, err := domain.MarshalModelOverrides(overrides)
	if err != nil {
		return err
	}
	rec.ExtraModelIDsJSON = rawExtras
	rec.ModelOverridesJSON = rawOverrides
	return nil
}

func (s *Service) resolveUpdatedConfig(cur store.ProviderRecord, existingCfg llm.ProtocolConfig, in *llm.UpdateProviderInput) (llm.ProtocolConfig, bool, error) {
	if in.Config != nil {
		cfg, err := domain.NormalizeAndValidateProtocolConfig(in.Config, s.opts.AllowInsecureCustomBaseURL)
		if err != nil {
			return nil, false, err
		}
		if cfg.Protocol() != cur.Protocol {
			return nil, false, apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"provider protocol is immutable",
				"protocol_config",
				apperr.ViolationNotAllowed,
				"protocol_config must match existing provider protocol",
			)
		}
		// An explicit HTTP catalog belongs to the supplied connection.
		if in.Models != nil && cur.Protocol != llm.ProtocolACP {
			return cfg, false, nil
		}
		in.Config = cfg
	}
	if cur.Protocol != llm.ProtocolACP {
		return resolveHTTPConfig(cur, existingCfg, in)
	}
	curACP, curOK := existingCfg.(llm.ACPConfig)
	nextACP, nextOK := in.Config.(llm.ACPConfig)
	if !curOK || !nextOK {
		return existingCfg, false, nil
	}
	if nextACP.EnvironmentID != curACP.EnvironmentID {
		return nil, false, apperr.FieldError(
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
	return nextACP, false, nil
}

func (s *Service) resolveUpdatedCatalog(cur store.ProviderRecord, refresh *catalogRefresh, in *llm.UpdateProviderInput) (updatedCatalogPlan, error) {
	catalog, err := decodeProviderRecordCatalog(cur)
	if err != nil {
		return updatedCatalogPlan{}, err
	}
	if cur.Protocol == llm.ProtocolACP {
		return s.resolveUpdatedACPCatalog(cur, catalog, in)
	}
	allowBaseWrite := refresh != nil && refresh.allowBaseWrite
	if !catalog.Legacy && in.Models != nil && !allowBaseWrite {
		return updatedCatalogPlan{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"layered provider catalog cannot be replaced directly with models",
			"models",
			apperr.ViolationNotAllowed,
			"use RefreshModelCatalog, model_settings, or catalog_admission to manage a layered catalog",
		)
	}
	hadExplicitConfig := in.Config != nil
	nextCfg, connectionReset, err := s.resolveUpdatedConfig(cur, catalog.Config, in)
	if err != nil {
		return updatedCatalogPlan{}, err
	}
	catalog.Config = nextCfg
	plan := updatedCatalogPlan{
		catalog:         catalog,
		connectionReset: connectionReset,
		configChanged:   hadExplicitConfig || in.Config != nil,
	}
	if err := applyUpdatedCatalogMutations(&plan, cur.Protocol, refresh, in); err != nil {
		return updatedCatalogPlan{}, err
	}
	return finalizeUpdatedHTTPCatalog(plan, hadExplicitConfig, in)
}

func (s *Service) resolveUpdatedACPCatalog(
	cur store.ProviderRecord,
	catalog domain.ProviderCatalog,
	in *llm.UpdateProviderInput,
) (updatedCatalogPlan, error) {
	if in.CatalogAdmission != nil {
		return updatedCatalogPlan{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"ACP providers do not support catalog_admission",
			"catalog_admission",
			apperr.ViolationNotAllowed,
			"catalog_admission is only supported for HTTP providers",
		)
	}
	if err := domain.ValidateModelSettings(llm.ProtocolACP, in.ModelSettings); err != nil {
		return updatedCatalogPlan{}, err
	}
	if in.Models != nil {
		if _, err := domain.NormalizeAndValidateModels(llm.ProtocolACP, *in.Models); err != nil {
			return updatedCatalogPlan{}, err
		}
	}
	hadConfig := in.Config != nil
	nextCfg, _, err := s.resolveUpdatedConfig(cur, catalog.Config, in)
	if err != nil {
		return updatedCatalogPlan{}, err
	}
	catalog.Config = nextCfg
	return updatedCatalogPlan{
		catalog:       catalog,
		configChanged: hadConfig,
	}, nil
}

func applyUpdatedCatalogMutations(
	plan *updatedCatalogPlan,
	protocol llm.Protocol,
	refresh *catalogRefresh,
	in *llm.UpdateProviderInput,
) error {
	catalog := &plan.catalog
	if refresh != nil && refresh.upgradeToLayered {
		catalog.Legacy = false
		catalog.ExtraMetadata = nil
		plan.configChanged = true
		plan.layersChanged = true
		plan.refChanged = true
	}
	if plan.connectionReset {
		applyConnectionResetMutation(plan)
	}
	if in.ModelSettings != nil {
		if err := applyModelSettingsMutation(plan, protocol, in.ModelSettings); err != nil {
			return err
		}
	}
	if in.Models != nil {
		var err error
		catalog.Base, err = domain.NormalizeAndValidateModels(protocol, *in.Models)
		if err != nil {
			return err
		}
		plan.modelsChanged = true
		if catalog.Legacy && catalog.Settings != nil {
			plan.configChanged = true
		}
	}
	if in.CatalogAdmission != nil {
		if err := applyAdmissionChange(plan, *in.CatalogAdmission); err != nil {
			return err
		}
	}
	return applyRefreshReferenceState(plan, refresh, in)
}

func applyConnectionResetMutation(plan *updatedCatalogPlan) {
	catalog := &plan.catalog
	catalog.Base = nil
	plan.modelsChanged = true
	if !catalog.Legacy {
		catalog.Reference = domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered}
		plan.refChanged = true
		return
	}
	catalog.ExtraMetadata = nil
	if catalog.Settings != nil {
		plan.configChanged = true
	}
}

func applyModelSettingsMutation(plan *updatedCatalogPlan, protocol llm.Protocol, settings *llm.ModelSettings) error {
	if err := domain.ValidateModelSettings(protocol, settings); err != nil {
		return err
	}
	if len(settings.ExtraModelIDs) == 0 && len(settings.ModelOverrides) == 0 {
		plan.catalog.Settings = nil
	} else {
		plan.catalog.Settings = settings.Clone()
	}
	if plan.catalog.Legacy {
		plan.configChanged = true
	} else {
		plan.layersChanged = true
	}
	return nil
}

func applyAdmissionChange(plan *updatedCatalogPlan, target llm.CatalogAdmissionMode) error {
	catalog := &plan.catalog
	current := currentAdmissionMode(catalog.Base)
	switch target {
	case llm.CatalogAdmissionOpen:
		if current == llm.CatalogAdmissionOpen {
			return nil
		}
		catalog.Base = nil
		plan.modelsChanged = true
	case llm.CatalogAdmissionEmpty:
		if current == llm.CatalogAdmissionEmpty {
			return nil
		}
		catalog.Base = []llm.ModelSpec{}
		plan.modelsChanged = true
	case llm.CatalogAdmissionRestricted:
		if current == llm.CatalogAdmissionRestricted {
			return nil
		}
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"restricted catalog admission requires discovered models",
			"catalog_admission",
			apperr.ViolationNotAllowed,
			"discover upstream models to enter restricted catalog admission",
		)
	default:
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid catalog_admission",
			"catalog_admission",
			apperr.ViolationInvalidEnum,
			"catalog_admission must be open, empty, or restricted",
		)
	}
	if !catalog.Legacy {
		ep, err := domain.ResolveEndpoint(catalog.Config)
		if err != nil {
			return err
		}
		var extraIDs []string
		if target != llm.CatalogAdmissionEmpty {
			extraIDs, _ = extractSettingsSlices(catalog.Settings)
		}
		catalog.Reference = domain.ReconcileReference(domain.ReconcileReferenceInput{
			Endpoint:      ep,
			ExtraModelIDs: extraIDs,
			Previous:      catalog.Reference,
			Err:           errCarryOverReference,
		})
		plan.refChanged = true
	}
	return nil
}

func applyRefreshReferenceState(plan *updatedCatalogPlan, refresh *catalogRefresh, in *llm.UpdateProviderInput) error {
	catalog := &plan.catalog
	if catalog.Legacy {
		if refresh != nil && refresh.legacyExtras != nil {
			catalog.ExtraMetadata = refresh.legacyExtras
			plan.configChanged = true
		} else if refresh != nil && len(refresh.extraIDs) > 0 && refresh.extraRefErr == nil && len(refresh.extraRefResult) > 0 {
			ep, err := domain.ResolveEndpoint(catalog.Config)
			if err != nil {
				return err
			}
			settled := domain.ReconcileReference(domain.ReconcileReferenceInput{
				Endpoint:      ep,
				ExtraModelIDs: refresh.extraIDs,
				Result:        refresh.extraRefResult,
			})
			applyReferenceToLegacyExtras(catalog, settled)
			plan.configChanged = true
		}
		return nil
	}
	if refresh != nil && refresh.reference != nil {
		catalog.Reference = refresh.reference.Clone()
		plan.refChanged = true
		return nil
	}
	if in.ModelSettings != nil && !plan.connectionReset {
		ep, err := domain.ResolveEndpoint(catalog.Config)
		if err != nil {
			return err
		}
		extraIDs, _ := extractSettingsSlices(catalog.Settings)
		merged := mergeLayeredExtraReference(ep, catalog.Base, extraIDs, catalog.Reference, refresh)
		catalog.Reference = merged
		plan.refChanged = true
	}
	return nil
}

func finalizeUpdatedHTTPCatalog(
	plan updatedCatalogPlan,
	hadExplicitConfig bool,
	in *llm.UpdateProviderInput,
) (updatedCatalogPlan, error) {
	proj, err := domain.ProjectCatalog(plan.catalog)
	if err != nil {
		return updatedCatalogPlan{}, err
	}
	ep, err := domain.ResolveEndpoint(plan.catalog.Config)
	if err != nil {
		return updatedCatalogPlan{}, err
	}
	// Only inherited choices can be retired silently. Explicit config choices are validated as submitted.
	if !hadExplicitConfig && (plan.modelsChanged || in.ModelSettings != nil || in.CatalogAdmission != nil) &&
		ep.DefaultModel != "" && proj.DefaultModel() == "" {
		plan.catalog.Config = domain.ReconcileModelChoices(plan.catalog.Config, nil)
		plan.configChanged = true
		proj, err = domain.ProjectCatalog(plan.catalog)
		if err != nil {
			return updatedCatalogPlan{}, err
		}
	}
	plan.projection = proj
	plan.hasProjection = true
	plan.effectiveModels = proj.EffectiveModels()
	plan.catalogState = proj.ManagementState()
	return plan, nil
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

func validateUpdateInputPreconditions(in llm.UpdateProviderInput) error {
	if in.ExpectedUpdatedAt != nil && in.ExpectedUpdatedAt.IsZero() {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid expected_updated_at",
			"expected_updated_at",
			apperr.ViolationInvalidFormat,
			"expected_updated_at must be a valid timestamp",
		)
	}
	if in.CatalogAdmission != nil {
		if !in.CatalogAdmission.Valid() {
			return apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"invalid catalog_admission",
				"catalog_admission",
				apperr.ViolationInvalidEnum,
				"catalog_admission must be open, empty, or restricted",
			)
		}
		if in.Models != nil {
			return apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"models and catalog_admission cannot be combined",
				"catalog_admission",
				apperr.ViolationConflict,
				"specify either models or catalog_admission",
			)
		}
	}
	return nil
}

func validateProjectedAggregate(
	cfg llm.ProtocolConfig,
	proj domain.CatalogProjection,
	authMode llm.AuthMode,
	hasSecret bool,
	enabled bool,
) error {
	httpView := proj.HTTPView()
	if err := domain.ValidateProviderAggregate(cfg, httpView.Models, authMode, hasSecret, enabled); err != nil {
		return err
	}
	ep, err := domain.ResolveEndpoint(cfg)
	if err != nil {
		return err
	}
	if ep.DefaultModel != "" && proj.IsDisabled(ep.DefaultModel) {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"default_model is disabled in provider catalog",
			"default_model",
			apperr.ViolationNotAllowed,
			"default_model cannot reference a disabled model",
		)
	}
	return nil
}

func extractSettingsSlices(settings *llm.ModelSettings) ([]string, []llm.ModelOverrideRule) {
	if settings == nil {
		return nil, nil
	}
	return settings.ExtraModelIDs, settings.ModelOverrides
}

func currentAdmissionMode(base []llm.ModelSpec) llm.CatalogAdmissionMode {
	if base == nil {
		return llm.CatalogAdmissionOpen
	}
	if len(base) == 0 {
		return llm.CatalogAdmissionEmpty
	}
	return llm.CatalogAdmissionRestricted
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

func (s *Service) buildCreateRecord(ctx context.Context, in llm.CreateProviderInput) (store.ProviderRecord, llm.ProtocolConfig, error) {
	displayName, err := domain.ValidateDisplayName(in.DisplayName)
	if err != nil {
		return store.ProviderRecord{}, nil, err
	}
	ownerScope, ownerUserID, err := resolveCreateOwnership(ctx, in.OwnerScope, in.OwnerUserID)
	if err != nil {
		return store.ProviderRecord{}, nil, err
	}
	normCfg, normModels, authMode, enabled, err := s.prepareCreateCandidate(in)
	if err != nil {
		return store.ProviderRecord{}, nil, err
	}
	if storeErr := s.requireStore(); storeErr != nil {
		return store.ProviderRecord{}, nil, storeErr
	}
	hasSecret := strings.TrimSpace(in.Secret.Reveal()) != ""
	blobs, err := s.encodeCreateRecordBlobs(ctx, normCfg, normModels, in.ModelSettings, authMode, hasSecret, enabled)
	if err != nil {
		return store.ProviderRecord{}, nil, err
	}
	providerID := llm.NewProviderID()
	ciphertext, hint, err := domain.EncryptProviderSecret(s.keyring, in.TenantID, providerID, in.Secret)
	if err != nil {
		return store.ProviderRecord{}, nil, err
	}
	ts := s.now().UTC().Truncate(time.Microsecond)
	return store.ProviderRecord{
		ID:                 providerID,
		TenantID:           in.TenantID,
		OwnerScope:         ownerScope,
		OwnerUserID:        ownerUserID,
		DisplayName:        displayName,
		Protocol:           normCfg.Protocol(),
		ConfigJSON:         blobs.configJSON,
		ModelsJSON:         blobs.modelsJSON,
		ModelReferenceJSON: blobs.refJSON,
		ExtraModelIDsJSON:  blobs.extraIDsJSON,
		ModelOverridesJSON: blobs.overridesJSON,
		AuthMode:           authMode,
		SecretCiphertext:   ciphertext,
		SecretHint:         hint,
		Enabled:            enabled,
		CreatedAt:          ts,
		UpdatedAt:          ts,
	}, normCfg, nil
}

func (s *Service) encodeCreateRecordBlobs(
	ctx context.Context,
	normCfg llm.ProtocolConfig,
	normModels []llm.ModelSpec,
	settings *llm.ModelSettings,
	authMode llm.AuthMode,
	hasSecret, enabled bool,
) (createRecordBlobs, error) {
	if normCfg.Protocol() == llm.ProtocolACP {
		cfgJSON, err := domain.MarshalProtocolConfig(normCfg)
		if err != nil {
			return createRecordBlobs{}, err
		}
		return createRecordBlobs{
			configJSON:    cfgJSON,
			modelsJSON:    []byte("null"),
			refJSON:       []byte("{}"),
			extraIDsJSON:  []byte("[]"),
			overridesJSON: []byte("[]"),
		}, nil
	}
	return s.encodeCreateHTTPBlobs(ctx, normCfg, normModels, settings, authMode, hasSecret, enabled)
}

func (s *Service) encodeCreateHTTPBlobs(
	ctx context.Context,
	normCfg llm.ProtocolConfig,
	normModels []llm.ModelSpec,
	settings *llm.ModelSettings,
	authMode llm.AuthMode,
	hasSecret, enabled bool,
) (createRecordBlobs, error) {
	catalog := domain.ProviderCatalog{
		Config:    normCfg,
		Base:      normModels,
		Settings:  settings.Clone(),
		Reference: domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered},
	}
	if s.shouldReconcileCreateExtras(catalog) {
		ep, err := domain.ResolveEndpoint(normCfg)
		if err != nil {
			return createRecordBlobs{}, err
		}
		ref, err := s.reconcileReferenceBestEffort(ctx, ep, domain.UpstreamCatalog{Models: catalog.Base}, catalog.Settings.ExtraModelIDs, domain.CatalogReference{})
		if err != nil {
			return createRecordBlobs{}, err
		}
		catalog.Reference = ref
	}
	proj, err := domain.ProjectCatalog(catalog)
	if err != nil {
		return createRecordBlobs{}, err
	}
	if err = validateProjectedAggregate(normCfg, proj, authMode, hasSecret, enabled); err != nil {
		return createRecordBlobs{}, err
	}
	cfgJSON, modelsJSON, refJSON, extraIDsJSON, overridesJSON, err := marshalLayeredProviderBlobs(catalog)
	if err != nil {
		return createRecordBlobs{}, err
	}
	return createRecordBlobs{
		configJSON:    cfgJSON,
		modelsJSON:    modelsJSON,
		refJSON:       refJSON,
		extraIDsJSON:  extraIDsJSON,
		overridesJSON: overridesJSON,
	}, nil
}

func (s *Service) shouldReconcileCreateExtras(catalog domain.ProviderCatalog) bool {
	return catalog.Settings != nil &&
		len(catalog.Settings.ExtraModelIDs) > 0 &&
		currentAdmissionMode(catalog.Base) != llm.CatalogAdmissionEmpty &&
		s.fetchReference != nil
}

func marshalLayeredProviderBlobs(catalog domain.ProviderCatalog) ([]byte, []byte, []byte, []byte, []byte, error) {
	cfgJSON, err := catalog.MarshalLayeredConfig()
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	modelsJSON, err := domain.MarshalModels(catalog.Base)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	refJSON, err := domain.MarshalCatalogReference(catalog.Reference)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	extraIDs, overrides := extractSettingsSlices(catalog.Settings)
	extraIDsJSON, err := domain.MarshalExtraModelIDs(extraIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	overridesJSON, err := domain.MarshalModelOverrides(overrides)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	return cfgJSON, modelsJSON, refJSON, extraIDsJSON, overridesJSON, nil
}

func shouldFetchExtraReferenceForUpdate(
	view store.ProviderView,
	p llm.Provider,
	in llm.UpdateProviderInput,
	hasRefFetcher bool,
) bool {
	if !hasRefFetcher || view.Protocol == llm.ProtocolACP || p.ReadOnly || in.ModelSettings == nil || len(in.ModelSettings.ExtraModelIDs) == 0 {
		return false
	}
	if in.ExpectedUpdatedAt != nil && !timestampsEqualMicros(p.UpdatedAt, *in.ExpectedUpdatedAt) {
		return false
	}
	if in.CatalogAdmission != nil && *in.CatalogAdmission == llm.CatalogAdmissionEmpty {
		return false
	}
	return len(addedExtraModelIDs(p.ModelSettings, in.ModelSettings)) > 0
}

func (s *Service) prepareExtraReferenceRefresh(
	ctx context.Context,
	view store.ProviderView,
	p llm.Provider,
	in llm.UpdateProviderInput,
) (catalogRefresh, bool, error) {
	if err := domain.ValidateModelSettings(view.Protocol, in.ModelSettings); err != nil {
		return catalogRefresh{}, false, err
	}
	curCatalog, err := decodeProviderViewCatalog(view)
	if err != nil {
		return catalogRefresh{}, false, err
	}
	if currentAdmissionMode(curCatalog.Base) == llm.CatalogAdmissionEmpty && in.CatalogAdmission == nil {
		return catalogRefresh{}, false, nil
	}
	added := addedExtraModelIDs(p.ModelSettings, in.ModelSettings)
	wanted := make(map[string]struct{}, len(added))
	remote := make(map[string]struct{}, len(curCatalog.Base))
	for _, m := range curCatalog.Base {
		remote[m.ID] = struct{}{}
	}
	for _, id := range added {
		if _, isRemote := remote[id]; !isRemote {
			wanted[id] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return catalogRefresh{}, false, nil
	}
	refResult, refErr := s.fetchReferenceOnce(ctx, wanted, "", false)
	if ctx.Err() != nil {
		return catalogRefresh{}, false, ctx.Err()
	}
	return catalogRefresh{
		version:        p.UpdatedAt,
		extraIDs:       added,
		extraRefResult: refResult,
		extraRefErr:    refErr,
	}, true, nil
}

func addedExtraModelIDs(prev, next *llm.ModelSettings) []string {
	if next == nil || len(next.ExtraModelIDs) == 0 {
		return nil
	}
	var existing map[string]struct{}
	if prev != nil && len(prev.ExtraModelIDs) > 0 {
		existing = make(map[string]struct{}, len(prev.ExtraModelIDs))
		for _, id := range prev.ExtraModelIDs {
			existing[id] = struct{}{}
		}
	}
	var added []string
	for _, id := range next.ExtraModelIDs {
		if _, ok := existing[id]; !ok {
			added = append(added, id)
		}
	}
	return added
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
