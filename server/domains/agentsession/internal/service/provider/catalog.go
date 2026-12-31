package provider

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const maxReferenceSourceLen = 128

var errCarryOverReference = errors.New("carry over existing reference contributions")

type catalogRefresh struct {
	version          time.Time
	allowBaseWrite   bool
	upgradeToLayered bool
	reference        *domain.CatalogReference
	extraIDs         []string
	extraRefResult   domain.ReferenceResult
	extraRefErr      error
	legacyExtras     []llm.ModelSpec
}

type parsedRefreshInput struct {
	op     llm.CatalogRefreshOperation
	source string
}

type refreshTarget struct {
	snapshot store.ProviderRecord
	catalog  domain.ProviderCatalog
	endpoint domain.ResolvedEndpoint
}

// RefreshModelCatalog performs upstream discovery, local reference supplementation,
// or controlled legacy-to-layered catalog takeover preview and confirmation.
// All external lookups run outside the database transaction and reject stale snapshots.
func (s *Service) RefreshModelCatalog(ctx context.Context, in llm.RefreshModelCatalogInput) (llm.RefreshModelCatalogResult, error) {
	if err := s.requireProviderAccess(ctx, in.TenantID, in.ProviderID, public.PermProvidersWrite); err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	parsed, err := parseRefreshInput(in)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	if err = s.requireRefreshDependencies(parsed.op); err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	target, err := s.loadRefreshTarget(ctx, in, parsed.op)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	switch parsed.op {
	case llm.CatalogRefreshOperationSupplement:
		return s.refreshSupplement(ctx, in, target.snapshot, target.catalog, target.endpoint, parsed.source)
	case llm.CatalogRefreshOperationPreviewTakeover:
		return s.refreshTakeoverPreview(ctx, in, target.snapshot, target.catalog, target.endpoint, llm.CatalogRefreshStatusPreviewReady)
	case llm.CatalogRefreshOperationConfirmTakeover:
		return s.refreshTakeoverConfirm(ctx, in, target.snapshot, target.catalog, target.endpoint)
	default:
		if needsLegacyTakeover(target.catalog) {
			return s.refreshTakeoverPreview(ctx, in, target.snapshot, target.catalog, target.endpoint, llm.CatalogRefreshStatusTakeoverRequired)
		}
		return s.refreshDiscoverLayered(ctx, in, target.snapshot, target.catalog, target.endpoint)
	}
}

func (s *Service) loadRefreshTarget(
	ctx context.Context,
	in llm.RefreshModelCatalogInput,
	op llm.CatalogRefreshOperation,
) (refreshTarget, error) {
	snapshot, err := s.loadRefreshSnapshot(ctx, in, op == llm.CatalogRefreshOperationSupplement)
	if err != nil {
		return refreshTarget{}, err
	}
	if !canModifyProvider(ctx, snapshot.OwnerScope, snapshot.OwnerUserID) {
		return refreshTarget{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "caller cannot refresh this provider")
	}
	if snapshot.Protocol == llm.ProtocolACP {
		return refreshTarget{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "ACP model options are supplied by the device")
	}
	if err = requireEnabled(snapshot.Enabled); err != nil {
		return refreshTarget{}, err
	}
	if err = checkProviderVersion(snapshot.UpdatedAt, in.ExpectedUpdatedAt); err != nil {
		return refreshTarget{}, err
	}
	curCatalog, err := decodeProviderRecordCatalog(snapshot)
	if err != nil {
		return refreshTarget{}, err
	}
	ep, err := domain.ResolveEndpoint(curCatalog.Config)
	if err != nil {
		return refreshTarget{}, err
	}
	return refreshTarget{snapshot: snapshot, catalog: curCatalog, endpoint: ep}, nil
}

func parseRefreshInput(in llm.RefreshModelCatalogInput) (parsedRefreshInput, error) {
	// Reject whitespace-only sources before reading credentials or contacting upstream
	// so a malformed supplement request never falls through into discovery.
	if in.ModelsDevSource != "" && strings.TrimSpace(in.ModelsDevSource) == "" {
		return parsedRefreshInput{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid models_dev_source",
			"models_dev_source",
			apperr.ViolationInvalidFormat,
			"models_dev_source must not be whitespace-only",
		)
	}
	source := strings.TrimSpace(in.ModelsDevSource)
	if source != "" && (len(source) > maxReferenceSourceLen || strings.ContainsFunc(in.ModelsDevSource, unicode.IsControl)) {
		return parsedRefreshInput{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid models_dev_source",
			"models_dev_source",
			apperr.ViolationInvalidFormat,
			"models_dev_source contains invalid characters or exceeds maximum length",
		)
	}
	if in.Operation != llm.CatalogRefreshOperationUnspecified && !in.Operation.Valid() {
		return parsedRefreshInput{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid catalog refresh operation",
			"operation",
			apperr.ViolationInvalidEnum,
			"operation must be discover, supplement, preview_takeover, or confirm_takeover",
		)
	}
	op := in.Operation
	if op == llm.CatalogRefreshOperationUnspecified {
		if source != "" {
			op = llm.CatalogRefreshOperationSupplement
		} else {
			op = llm.CatalogRefreshOperationDiscover
		}
	} else if source != "" && op != llm.CatalogRefreshOperationSupplement {
		return parsedRefreshInput{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"models_dev_source conflicts with operation",
			"models_dev_source",
			apperr.ViolationConflict,
			"models_dev_source is only supported with supplement or unspecified operation",
		)
	}
	if in.ExpectedUpdatedAt != nil && in.ExpectedUpdatedAt.IsZero() {
		return parsedRefreshInput{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid expected_updated_at",
			"expected_updated_at",
			apperr.ViolationInvalidFormat,
			"expected_updated_at must be a valid timestamp",
		)
	}
	if err := validateRefreshConfirmation(op, in); err != nil {
		return parsedRefreshInput{}, err
	}
	return parsedRefreshInput{op: op, source: source}, nil
}

func validateRefreshConfirmation(op llm.CatalogRefreshOperation, in llm.RefreshModelCatalogInput) error {
	if op != llm.CatalogRefreshOperationConfirmTakeover {
		if in.Confirmation != nil {
			return apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"confirmation is only allowed for confirm_takeover",
				"confirmation",
				apperr.ViolationNotAllowed,
				"omit confirmation unless operation is confirm_takeover",
			)
		}
		return nil
	}
	if in.Confirmation == nil {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"confirmation is required for confirm_takeover",
			"confirmation",
			apperr.ViolationRequired,
			"provide confirmation payload from preview_takeover",
		)
	}
	if strings.TrimSpace(in.Confirmation.PreviewToken) == "" {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"preview_token is required for confirm_takeover",
			"confirmation.preview_token",
			apperr.ViolationRequired,
			"provide preview_token returned by preview_takeover",
		)
	}
	if in.ExpectedUpdatedAt == nil {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"expected_updated_at is required for confirm_takeover",
			"expected_updated_at",
			apperr.ViolationRequired,
			"provide expected_updated_at returned by preview_takeover",
		)
	}
	if in.Confirmation.AdmissionMode != "" && !in.Confirmation.AdmissionMode.Valid() {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid confirmation admission_mode",
			"confirmation.admission_mode",
			apperr.ViolationInvalidEnum,
			"admission_mode must be open, empty, or restricted",
		)
	}
	return nil
}

func (s *Service) requireRefreshDependencies(op llm.CatalogRefreshOperation) error {
	if op == llm.CatalogRefreshOperationSupplement {
		if s.fetchReference == nil {
			return apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "model reference catalog is not configured")
		}
		return nil
	}
	if s.fetchUpstream == nil {
		return apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "model discovery is not configured")
	}
	return nil
}

func (s *Service) loadRefreshSnapshot(
	ctx context.Context,
	in llm.RefreshModelCatalogInput,
	credentialFree bool,
) (store.ProviderRecord, error) {
	var snapshot store.ProviderRecord
	err := db.WithinTenantActorRead(ctx, s.tenantTx, in.TenantID, callerActorID(ctx), func(txCtx context.Context, reader db.Reader) error {
		if credentialFree {
			// Reference supplementation operates strictly on saved rows without loading credentials.
			view, loadErr := s.store.GetProvider(txCtx, reader, in.TenantID, in.ProviderID)
			if loadErr != nil {
				return loadErr
			}
			snapshot = store.ProviderRecord{
				ID:                 view.ID,
				TenantID:           view.TenantID,
				OwnerScope:         view.OwnerScope,
				OwnerUserID:        view.OwnerUserID,
				DisplayName:        view.DisplayName,
				Protocol:           view.Protocol,
				ConfigJSON:         view.ConfigJSON,
				ModelsJSON:         view.ModelsJSON,
				ModelReferenceJSON: view.ModelReferenceJSON,
				ExtraModelIDsJSON:  view.ExtraModelIDsJSON,
				ModelOverridesJSON: view.ModelOverridesJSON,
				AuthMode:           view.AuthMode,
				SecretHint:         view.SecretHint,
				Enabled:            view.Enabled,
				CreatedAt:          view.CreatedAt,
				UpdatedAt:          view.UpdatedAt,
			}
			return nil
		}
		var loadErr error
		snapshot, loadErr = s.store.GetProviderForResolution(txCtx, reader, in.TenantID, in.ProviderID)
		return loadErr
	})
	return snapshot, err
}

func (s *Service) refreshDiscoverLayered(
	ctx context.Context,
	in llm.RefreshModelCatalogInput,
	snapshot store.ProviderRecord,
	curCatalog domain.ProviderCatalog,
	ep domain.ResolvedEndpoint,
) (llm.RefreshModelCatalogResult, error) {
	upstream, err := s.discoverUpstream(ctx, snapshot, curCatalog, true)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	extraIDs, _ := extractSettingsSlices(curCatalog.Settings)
	effectiveExtras := extraIDs
	if currentAdmissionMode(upstream.Models) == llm.CatalogAdmissionEmpty {
		effectiveExtras = nil
	}
	prevRef := curCatalog.Reference
	if curCatalog.Legacy {
		prevRef = domain.CatalogReference{}
	}
	nextRef, err := s.reconcileReferenceBestEffort(ctx, ep, upstream, effectiveExtras, prevRef)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	updated, _, err := s.updateProvider(ctx, llm.UpdateProviderInput{
		TenantID:          in.TenantID,
		ProviderID:        in.ProviderID,
		Models:            &upstream.Models,
		ExpectedUpdatedAt: in.ExpectedUpdatedAt,
	}, &catalogRefresh{
		version:          snapshot.UpdatedAt,
		allowBaseWrite:   true,
		upgradeToLayered: true,
		reference:        &nextRef,
	})
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	return llm.RefreshModelCatalogResult{
		Provider:             updated,
		FilledContextWindows: nextRef.FilledContextWindows(),
		Status:               llm.CatalogRefreshStatusApplied,
	}, nil
}

func (s *Service) refreshSupplement(
	ctx context.Context,
	in llm.RefreshModelCatalogInput,
	snapshot store.ProviderRecord,
	curCatalog domain.ProviderCatalog,
	ep domain.ResolvedEndpoint,
	source string,
) (llm.RefreshModelCatalogResult, error) {
	extraIDs, _ := extractSettingsSlices(curCatalog.Settings)
	if curCatalog.Base == nil && len(extraIDs) == 0 {
		return llm.RefreshModelCatalogResult{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "a stored HTTP model catalog is required")
	}
	effectiveExtras := extraIDs
	if currentAdmissionMode(curCatalog.Base) == llm.CatalogAdmissionEmpty {
		effectiveExtras = nil
	}
	upstream := domain.UpstreamCatalog{
		Models:   curCatalog.Base,
		Presence: curCatalog.Reference.Presence,
	}
	wanted := collectReferenceWanted(ep.Protocol, upstream.Models, upstream.Presence, effectiveExtras)
	refResult, err := s.fetchReferenceOnce(ctx, wanted, source, true)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	prevRef := curCatalog.Reference
	if curCatalog.Legacy {
		prevRef = domain.CatalogReference{}
	}
	nextRef := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint:      ep,
		Upstream:      upstream,
		ExtraModelIDs: effectiveExtras,
		Previous:      prevRef,
		Result:        refResult,
	})
	if !curCatalog.Legacy {
		return s.commitLayeredSupplement(ctx, in, snapshot.UpdatedAt, nextRef)
	}
	return s.commitLegacySupplement(ctx, in, snapshot.UpdatedAt, curCatalog, nextRef)
}

func (s *Service) commitLayeredSupplement(
	ctx context.Context,
	in llm.RefreshModelCatalogInput,
	version time.Time,
	nextRef domain.CatalogReference,
) (llm.RefreshModelCatalogResult, error) {
	updated, _, err := s.updateProvider(ctx, llm.UpdateProviderInput{
		TenantID:          in.TenantID,
		ProviderID:        in.ProviderID,
		ExpectedUpdatedAt: in.ExpectedUpdatedAt,
	}, &catalogRefresh{
		version:   version,
		reference: &nextRef,
	})
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	return llm.RefreshModelCatalogResult{
		Provider:             updated,
		FilledContextWindows: nextRef.FilledContextWindows(),
		Status:               llm.CatalogRefreshStatusApplied,
	}, nil
}

func (s *Service) commitLegacySupplement(
	ctx context.Context,
	in llm.RefreshModelCatalogInput,
	version time.Time,
	curCatalog domain.ProviderCatalog,
	nextRef domain.CatalogReference,
) (llm.RefreshModelCatalogResult, error) {
	legacyBase, legacyExtras, filled := applyReferenceToLegacyCatalog(curCatalog, nextRef)
	updated, _, err := s.updateProvider(ctx, llm.UpdateProviderInput{
		TenantID:          in.TenantID,
		ProviderID:        in.ProviderID,
		Models:            &legacyBase,
		ExpectedUpdatedAt: in.ExpectedUpdatedAt,
	}, &catalogRefresh{
		version:        version,
		allowBaseWrite: true,
		legacyExtras:   legacyExtras,
	})
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	return llm.RefreshModelCatalogResult{
		Provider:             updated,
		FilledContextWindows: filled,
		Status:               llm.CatalogRefreshStatusApplied,
	}, nil
}

func (s *Service) discoverUpstream(
	ctx context.Context,
	snapshot store.ProviderRecord,
	curCatalog domain.ProviderCatalog,
	allowFallback bool,
) (domain.UpstreamCatalog, error) {
	if s.fetchUpstream == nil {
		return domain.UpstreamCatalog{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "model discovery is not configured")
	}
	upstream, err := s.fetchUpstream(ctx, snapshot)
	if err == nil && upstream.Models == nil {
		err = apperr.New(apperr.KindDependency, llm.CodeUpstreamFailed, "missing upstream model catalog")
	}
	if err == nil {
		return upstream, nil
	}
	// A gateway may not implement /models at all. On non-takeover refreshes, keep any prior rows
	// when manual extras are configured, but never treat access, config, or cancellation errors as discovery.
	ae, ok := errors.AsType[*apperr.Error](err)
	if !allowFallback || ctx.Err() != nil || !ok || ae.Code != llm.CodeUpstreamFailed ||
		curCatalog.Settings == nil || len(curCatalog.Settings.ExtraModelIDs) == 0 {
		return domain.UpstreamCatalog{}, err
	}
	s.logger.WarnContext(ctx, "llmrequests_discovery_using_configured_models")
	return domain.UpstreamCatalog{
		Models:   cloneModelSpecs(curCatalog.Base),
		Presence: maps.Clone(curCatalog.Reference.Presence),
	}, nil
}

func (s *Service) reconcileReferenceBestEffort(
	ctx context.Context,
	ep domain.ResolvedEndpoint,
	upstream domain.UpstreamCatalog,
	extraIDs []string,
	prevRef domain.CatalogReference,
) (domain.CatalogReference, error) {
	wanted := collectReferenceWanted(ep.Protocol, upstream.Models, upstream.Presence, extraIDs)
	var (
		refResult domain.ReferenceResult
		refErr    error
	)
	if len(wanted) > 0 && s.fetchReference != nil {
		refResult, refErr = s.fetchReferenceOnce(ctx, wanted, "", false)
		if ctx.Err() != nil {
			return domain.CatalogReference{}, ctx.Err()
		}
	}
	return domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint:      ep,
		Upstream:      upstream,
		ExtraModelIDs: extraIDs,
		Previous:      prevRef,
		Result:        refResult,
		Err:           refErr,
	}), nil
}

func (s *Service) fetchReferenceOnce(
	ctx context.Context,
	wanted map[string]struct{},
	source string,
	requireSuccess bool,
) (domain.ReferenceResult, error) {
	if len(wanted) == 0 {
		return domain.ReferenceResult{}, nil
	}
	if s.fetchReference == nil {
		if requireSuccess {
			return nil, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "model reference catalog is not configured")
		}
		return domain.ReferenceResult{}, nil
	}
	res, err := s.fetchReference(ctx, wanted, source)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if requireSuccess {
			return nil, err
		}
		s.logger.WarnContext(ctx, "llmrequests_reference_catalog_unavailable")
		return nil, err
	}
	return res, nil
}

func collectReferenceWanted(
	protocol llm.Protocol,
	base []llm.ModelSpec,
	presence map[string]domain.EffortPresence,
	extraIDs []string,
) map[string]struct{} {
	if currentAdmissionMode(base) == llm.CatalogAdmissionEmpty {
		return nil
	}
	wanted := make(map[string]struct{})
	remote := make(map[string]struct{}, len(base))
	for _, spec := range base {
		id := strings.TrimSpace(spec.ID)
		if id == "" {
			continue
		}
		remote[id] = struct{}{}
		if needsReferenceLookup(protocol, spec, presence[id]) {
			wanted[id] = struct{}{}
		}
	}
	for _, rawID := range extraIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, isRemote := remote[id]; !isRemote {
			wanted[id] = struct{}{}
		}
	}
	return wanted
}

func needsReferenceLookup(protocol llm.Protocol, spec llm.ModelSpec, presence domain.EffortPresence) bool {
	if !hasAllCoreMetadata(spec) {
		return true
	}
	if protocol == llm.ProtocolMessages || protocol == llm.ProtocolACP {
		return false
	}
	if spec.SupportsReasoning != nil && !*spec.SupportsReasoning {
		return false
	}
	return needsEffortReferenceLookup(spec, presence)
}

func hasAllCoreMetadata(spec llm.ModelSpec) bool {
	return strings.TrimSpace(spec.DisplayName) != "" &&
		spec.ContextWindow != nil &&
		spec.InputTokenLimit != nil &&
		spec.MaxOutputTokens != nil &&
		spec.SupportsTools != nil &&
		spec.SupportsReasoning != nil &&
		spec.SupportsVision != nil
}

func needsEffortReferenceLookup(spec llm.ModelSpec, presence domain.EffortPresence) bool {
	levelsDeclared := presence.LevelsDeclared || (spec.Effort != nil && spec.Effort.SupportedLevels != nil)
	if !levelsDeclared {
		return true
	}
	defaultDeclared := presence.DefaultDeclared || (spec.Effort != nil && strings.TrimSpace(string(spec.Effort.DefaultLevel)) != "")
	return !defaultDeclared && spec.Effort != nil && len(spec.Effort.SupportedLevels) > 0
}

func mergeLayeredExtraReference(
	ep domain.ResolvedEndpoint,
	base []llm.ModelSpec,
	extraIDs []string,
	prevRef domain.CatalogReference,
	refresh *catalogRefresh,
) domain.CatalogReference {
	digest := ep.EndpointDigest()
	sameEndpoint := prevRef.Version == domain.CatalogReferenceVersionLayered &&
		(prevRef.EndpointDigest == "" || prevRef.EndpointDigest == digest)
	next := domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered}
	if sameEndpoint {
		next.EndpointDigest = prevRef.EndpointDigest
		if len(prevRef.Presence) > 0 {
			next.Presence = maps.Clone(prevRef.Presence)
		}
	}
	remote := modelIDSet(base)
	if sameEndpoint {
		copyContributionsByOrigin(&next, prevRef.Contributions, domain.ModelOriginRemote, remote)
	}
	if currentAdmissionMode(base) != llm.CatalogAdmissionEmpty && len(extraIDs) > 0 {
		activeExtras := activeExtraIDSet(extraIDs, remote)
		if sameEndpoint {
			copyContributionsByOrigin(&next, prevRef.Contributions, domain.ModelOriginExtra, activeExtras)
		}
		applyRefreshedExtraContributions(&next, ep, refresh, activeExtras)
	}
	if len(next.Contributions) > 0 || len(next.Presence) > 0 {
		next.EndpointDigest = digest
	}
	return next
}

func modelIDSet(base []llm.ModelSpec) map[string]struct{} {
	ids := make(map[string]struct{}, len(base))
	for _, spec := range base {
		if id := strings.TrimSpace(spec.ID); id != "" {
			ids[id] = struct{}{}
		}
	}
	return ids
}

func activeExtraIDSet(extraIDs []string, remote map[string]struct{}) map[string]struct{} {
	active := make(map[string]struct{}, len(extraIDs))
	for _, rawID := range extraIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, isRemote := remote[id]; !isRemote {
			active[id] = struct{}{}
		}
	}
	return active
}

func copyContributionsByOrigin(
	dst *domain.CatalogReference,
	src map[string]domain.ReferenceContribution,
	origin domain.ModelOrigin,
	allowed map[string]struct{},
) {
	for id, contrib := range src {
		if contrib.Origin != origin {
			continue
		}
		if _, ok := allowed[id]; ok {
			setContribution(dst, id, contrib)
		}
	}
}

func applyRefreshedExtraContributions(
	dst *domain.CatalogReference,
	ep domain.ResolvedEndpoint,
	refresh *catalogRefresh,
	activeExtras map[string]struct{},
) {
	if refresh == nil || len(refresh.extraIDs) == 0 || refresh.extraRefErr != nil || len(refresh.extraRefResult) == 0 {
		return
	}
	settled := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint:      ep,
		ExtraModelIDs: refresh.extraIDs,
		Result:        refresh.extraRefResult,
	})
	for id, contrib := range settled.Contributions {
		if _, ok := activeExtras[id]; ok {
			setContribution(dst, id, contrib)
		}
	}
}

func setContribution(ref *domain.CatalogReference, id string, contrib domain.ReferenceContribution) {
	if contrib.IsEmpty() {
		return
	}
	if ref.Contributions == nil {
		ref.Contributions = make(map[string]domain.ReferenceContribution)
	}
	ref.Contributions[id] = contrib.Clone()
}

func applyReferenceToLegacyCatalog(cur domain.ProviderCatalog, ref domain.CatalogReference) ([]llm.ModelSpec, []llm.ModelSpec, int32) {
	var filled int32
	base := cloneModelSpecs(cur.Base)
	for i := range base {
		contrib, ok := ref.Contributions[base[i].ID]
		if !ok || contrib.Origin != domain.ModelOriginRemote {
			continue
		}
		if applyContributionMissingFields(&base[i], contrib) {
			filled++
		}
	}
	extraIDs, _ := extractSettingsSlices(cur.Settings)
	extras, extraFilled := applyReferenceToLegacyExtraRows(base, cur.ExtraMetadata, extraIDs, ref)
	return base, extras, filled + extraFilled
}

func applyReferenceToLegacyExtraRows(
	base, curExtras []llm.ModelSpec,
	extraIDs []string,
	ref domain.CatalogReference,
) ([]llm.ModelSpec, int32) {
	extras := cloneModelSpecs(curExtras)
	if currentAdmissionMode(base) == llm.CatalogAdmissionEmpty || len(extraIDs) == 0 {
		return extras, 0
	}
	extraIndex := make(map[string]int, len(extras))
	for i, row := range extras {
		extraIndex[row.ID] = i
	}
	remote := modelIDSet(base)
	var filled int32
	for _, id := range extraIDs {
		if _, isRemote := remote[id]; isRemote {
			continue
		}
		contrib, ok := ref.Contributions[id]
		if !ok || contrib.Origin != domain.ModelOriginExtra {
			continue
		}
		idx, exists := extraIndex[id]
		if !exists {
			idx = len(extras)
			extras = append(extras, llm.ModelSpec{ID: id})
			extraIndex[id] = idx
		}
		if applyContributionMissingFields(&extras[idx], contrib) {
			filled++
		}
	}
	return extras, filled
}

func applyReferenceToLegacyExtras(catalog *domain.ProviderCatalog, ref domain.CatalogReference) {
	_, extras, _ := applyReferenceToLegacyCatalog(*catalog, ref)
	catalog.ExtraMetadata = extras
}

func applyContributionMissingFields(spec *llm.ModelSpec, contrib domain.ReferenceContribution) bool {
	if strings.TrimSpace(spec.DisplayName) == "" && contrib.DisplayName != nil {
		spec.DisplayName = *contrib.DisplayName
	}
	filledWindow := fillMissingPtr(&spec.ContextWindow, contrib.ContextWindow)
	fillMissingPtr(&spec.InputTokenLimit, contrib.InputTokenLimit)
	fillMissingPtr(&spec.MaxOutputTokens, contrib.MaxOutputTokens)
	fillMissingPtr(&spec.SupportsTools, contrib.SupportsTools)
	fillMissingPtr(&spec.SupportsReasoning, contrib.SupportsReasoning)
	fillMissingPtr(&spec.SupportsVision, contrib.SupportsVision)
	applyContributionEffort(spec, contrib)
	return filledWindow
}

func fillMissingPtr[T any](dst **T, src *T) bool {
	if *dst != nil || src == nil {
		return false
	}
	*dst = new(*src)
	return true
}

func applyContributionEffort(spec *llm.ModelSpec, contrib domain.ReferenceContribution) {
	if len(contrib.EffortLevels) > 0 && (spec.Effort == nil || spec.Effort.SupportedLevels == nil) {
		var existingDefault llm.ReasoningEffort
		if spec.Effort != nil {
			existingDefault = spec.Effort.DefaultLevel
		}
		spec.Effort = &llm.ModelEffort{
			SupportedLevels: slices.Clone(contrib.EffortLevels),
			DefaultLevel:    existingDefault,
		}
	}
	if contrib.DefaultEffort != "" && spec.Effort != nil && spec.Effort.DefaultLevel == "" && len(spec.Effort.SupportedLevels) > 0 {
		spec.Effort.DefaultLevel = contrib.DefaultEffort
	}
}

func cloneModelSpecs(in []llm.ModelSpec) []llm.ModelSpec {
	if in == nil {
		return nil
	}
	out := make([]llm.ModelSpec, len(in))
	for i, spec := range in {
		out[i] = spec.Clone()
	}
	return out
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

func resolveHTTPConfig(cur store.ProviderRecord, old llm.ProtocolConfig, in *llm.UpdateProviderInput) (llm.ProtocolConfig, bool, error) {
	credentialsChanged := changesCredentials(cur, in)
	if in.Config == nil && (in.Models != nil || !credentialsChanged) {
		return old, false, nil
	}
	before, err := domain.ResolveEndpoint(old)
	if err != nil {
		return nil, false, err
	}
	if !credentialsChanged {
		after, err := domain.ResolveEndpoint(in.Config)
		if err != nil {
			return nil, false, err
		}
		if before.EndpointDigest() == after.EndpointDigest() && before.APIVersion == after.APIVersion &&
			slices.Equal(before.BetaHeaders, after.BetaHeaders) {
			return in.Config, false, nil
		}
	}
	if in.Config == nil {
		if before.DefaultModel == "" {
			return old, true, nil
		}
		in.Config = domain.ReconcileModelChoices(old, nil)
		return in.Config, true, nil
	}
	return domain.ClearInheritedModelChoices(in.Config, before), true, nil
}
