package provider

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	takeoverTokenPrefix = "tkv1:"
	takeoverTokenDomain = "memoh.catalog.takeover.preview.v1"
)

type takeoverReferenceFetch struct {
	result domain.ReferenceResult
	err    error
}

// needsLegacyTakeover reports whether a legacy HTTP provider carries stored rows
// or settings that require explicit administrator review before layered takeover.
func needsLegacyTakeover(c domain.ProviderCatalog) bool {
	if !c.Legacy {
		return false
	}
	if len(c.Base) > 0 {
		return true
	}
	if c.Settings != nil && (len(c.Settings.ExtraModelIDs) > 0 || len(c.Settings.ModelOverrides) > 0) {
		return true
	}
	return len(c.ExtraMetadata) > 0
}

func (s *Service) refreshTakeoverPreview(
	ctx context.Context,
	_ llm.RefreshModelCatalogInput,
	snapshot store.ProviderRecord,
	curCatalog domain.ProviderCatalog,
	ep domain.ResolvedEndpoint,
	status llm.CatalogRefreshStatus,
) (llm.RefreshModelCatalogResult, error) {
	if !curCatalog.Legacy {
		return llm.RefreshModelCatalogResult{}, apperr.New(
			apperr.KindPrecondition,
			llm.CodeProviderInvalidInput,
			"provider catalog is already using layered management",
		)
	}
	upstream, err := s.discoverUpstream(ctx, snapshot, curCatalog, false)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	baseRef, err := s.reconcileReferenceBestEffort(ctx, ep, upstream, nil, domain.CatalogReference{})
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	preview, err := buildTakeoverPreview(snapshot, curCatalog, ep, upstream, baseRef)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	currentProvider, err := decodeProviderRecordView(ctx, snapshot)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	return llm.RefreshModelCatalogResult{
		Provider: s.enrichProviderEnvironment(ctx, currentProvider),
		Status:   status,
		Preview:  &preview,
	}, nil
}

func (s *Service) refreshTakeoverConfirm(
	ctx context.Context,
	in llm.RefreshModelCatalogInput,
	snapshot store.ProviderRecord,
	curCatalog domain.ProviderCatalog,
	ep domain.ResolvedEndpoint,
) (llm.RefreshModelCatalogResult, error) {
	if !curCatalog.Legacy {
		return llm.RefreshModelCatalogResult{}, apperr.New(
			apperr.KindPrecondition,
			llm.CodeProviderInvalidInput,
			"provider catalog is already using layered management",
		)
	}
	confirmedSettings := buildConfirmedSettings(in.Confirmation)
	if err := domain.ValidateModelSettings(snapshot.Protocol, confirmedSettings); err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	upstream, err := s.discoverUpstream(ctx, snapshot, curCatalog, false)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	refFetch, err := s.fetchTakeoverReference(ctx, ep, upstream, confirmedSettings, in.Confirmation.AdmissionMode)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	if err = verifyTakeoverPreviewToken(snapshot, ep, upstream, refFetch.result, refFetch.err, in.Confirmation.PreviewToken); err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	nextCatalog, nextProj, err := buildConfirmedLayeredCatalog(curCatalog, ep, upstream, confirmedSettings, in.Confirmation.AdmissionMode, refFetch.result, refFetch.err)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	savedProvider, err := s.commitTakeover(ctx, in, nextCatalog, nextProj)
	if err != nil {
		return llm.RefreshModelCatalogResult{}, err
	}
	s.evictUsageCache(in.TenantID, savedProvider.ID)
	if s.onProviderChanged != nil {
		s.onProviderChanged(ctx, in.TenantID, savedProvider.ID)
	}
	s.logger.InfoContext(ctx, "llmrequests_provider_catalog_taken_over",
		slog.String("tenant_id", in.TenantID.String()),
		slog.String("provider_id", savedProvider.ID.String()),
	)
	return llm.RefreshModelCatalogResult{
		Provider:             s.enrichProviderEnvironment(ctx, savedProvider),
		FilledContextWindows: nextCatalog.Reference.FilledContextWindows(),
		Status:               llm.CatalogRefreshStatusApplied,
	}, nil
}

func (s *Service) fetchTakeoverReference(
	ctx context.Context,
	ep domain.ResolvedEndpoint,
	upstream domain.UpstreamCatalog,
	confirmedSettings *llm.ModelSettings,
	admission llm.CatalogAdmissionMode,
) (takeoverReferenceFetch, error) {
	confirmedExtras, _ := extractSettingsSlices(confirmedSettings)
	if admission == llm.CatalogAdmissionEmpty {
		confirmedExtras = nil
	}
	wanted := collectTakeoverWanted(ep.Protocol, upstream, confirmedExtras)
	if len(wanted) == 0 || s.fetchReference == nil {
		return takeoverReferenceFetch{}, nil
	}
	refResult, refErr := s.fetchReferenceOnce(ctx, wanted, "", false)
	if ctx.Err() != nil {
		return takeoverReferenceFetch{}, ctx.Err()
	}
	return takeoverReferenceFetch{result: refResult, err: refErr}, nil
}

func verifyTakeoverPreviewToken(
	snapshot store.ProviderRecord,
	ep domain.ResolvedEndpoint,
	upstream domain.UpstreamCatalog,
	refResult domain.ReferenceResult,
	refErr error,
	providedToken string,
) error {
	baseRef := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: ep,
		Upstream: upstream,
		Result:   refResult,
		Err:      refErr,
	})
	expectedToken, err := computeTakeoverPreviewToken(snapshot, ep, upstream, baseRef)
	if err != nil {
		return err
	}
	if tokensEqual(expectedToken, strings.TrimSpace(providedToken)) {
		return nil
	}
	return apperr.New(
		apperr.KindConflict,
		llm.CodeProviderInvalidInput,
		"takeover preview is stale or invalid; run preview_takeover again",
	).WithViolation(
		"confirmation.preview_token",
		apperr.ViolationConflict,
		"preview_token does not match the current provider connection or upstream snapshot",
	)
}

func (s *Service) commitTakeover(
	ctx context.Context,
	in llm.RefreshModelCatalogInput,
	nextCatalog domain.ProviderCatalog,
	nextProj domain.CatalogProjection,
) (llm.Provider, error) {
	var updated llm.Provider
	err := db.WithinTenantActorTx(ctx, s.tenantTx, in.TenantID, callerActorID(ctx), nil, func(txCtx context.Context, tx db.Tx) error {
		cur, loadErr := s.store.GetProviderForUpdate(txCtx, tx, in.TenantID, in.ProviderID)
		if loadErr != nil {
			return loadErr
		}
		if !canModifyProvider(ctx, cur.OwnerScope, cur.OwnerUserID) {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "caller cannot modify this provider")
		}
		if err := checkProviderVersion(cur.UpdatedAt, in.ExpectedUpdatedAt); err != nil {
			return err
		}
		if err := requireEnabled(cur.Enabled); err != nil {
			return err
		}
		curLocked, decErr := decodeProviderRecordCatalog(cur)
		if decErr != nil {
			return decErr
		}
		if !curLocked.Legacy {
			return apperr.New(
				apperr.KindConflict,
				llm.CodeProviderInvalidInput,
				"provider catalog was already taken over concurrently",
			)
		}
		if err := validateProjectedAggregate(nextCatalog.Config, nextProj, cur.AuthMode, len(cur.SecretCiphertext) > 0, cur.Enabled); err != nil {
			return err
		}
		cfgJSON, modelsJSON, refJSON, extraIDsJSON, overridesJSON, marErr := marshalLayeredProviderBlobs(nextCatalog)
		if marErr != nil {
			return marErr
		}
		next := cur
		next.ConfigJSON = cfgJSON
		next.ModelsJSON = modelsJSON
		next.ModelReferenceJSON = refJSON
		next.ExtraModelIDsJSON = extraIDsJSON
		next.ModelOverridesJSON = overridesJSON
		next.UpdatedAt = s.now().UTC().Truncate(time.Microsecond)
		if !next.UpdatedAt.After(cur.UpdatedAt) {
			next.UpdatedAt = cur.UpdatedAt.Add(time.Microsecond)
		}
		saved, upErr := s.store.UpdateProvider(txCtx, tx, next)
		if upErr != nil {
			return upErr
		}
		decoded, viewErr := decodeProviderViewForCaller(ctx, saved)
		if viewErr != nil {
			return viewErr
		}
		updated = decoded
		return nil
	})
	return updated, err
}

func buildTakeoverPreview(
	snapshot store.ProviderRecord,
	curCatalog domain.ProviderCatalog,
	ep domain.ResolvedEndpoint,
	upstream domain.UpstreamCatalog,
	baseRef domain.CatalogReference,
) (llm.CatalogTakeoverPreview, error) {
	oldProj, err := domain.ProjectCatalog(curCatalog)
	if err != nil {
		return llm.CatalogTakeoverPreview{}, err
	}
	candidateCatalog := domain.ProviderCatalog{
		Config:    curCatalog.Config,
		Base:      upstream.Models,
		Reference: baseRef,
		Legacy:    false,
	}
	newProj, err := domain.ProjectCatalog(candidateCatalog)
	if err != nil {
		return llm.CatalogTakeoverPreview{}, err
	}
	token, err := computeTakeoverPreviewToken(snapshot, ep, upstream, baseRef)
	if err != nil {
		return llm.CatalogTakeoverPreview{}, err
	}
	removed, added, changed := diffEffectiveModels(oldProj.EffectiveModels(), newProj.EffectiveModels())
	manual := collectLegacyManualModelIDs(curCatalog, upstream.Models)
	return llm.CatalogTakeoverPreview{
		PreviewToken:         token,
		ExpectedUpdatedAt:    snapshot.UpdatedAt.UTC().Truncate(time.Microsecond),
		RemovedModelIDs:      removed,
		AddedModelIDs:        added,
		ChangedModelIDs:      changed,
		LegacyManualModelIDs: manual,
		DefaultModelChanged:  oldProj.DefaultModel() != newProj.DefaultModel(),
	}, nil
}

func diffEffectiveModels(oldModels, newModels []llm.ModelSpec) ([]string, []string, []string) {
	oldByID := indexSpecsByID(oldModels)
	newByID := indexSpecsByID(newModels)
	var removed, added, changed []string
	for id, oldSpec := range oldByID {
		newSpec, exists := newByID[id]
		if !exists {
			removed = append(removed, id)
			continue
		}
		if !oldSpec.Equal(newSpec) {
			changed = append(changed, id)
		}
	}
	for id := range newByID {
		if _, exists := oldByID[id]; !exists {
			added = append(added, id)
		}
	}
	slices.Sort(removed)
	slices.Sort(added)
	slices.Sort(changed)
	return removed, added, changed
}

func collectLegacyManualModelIDs(curCatalog domain.ProviderCatalog, upstreamModels []llm.ModelSpec) []string {
	upstreamByID := indexSpecsByID(upstreamModels)
	manualSet := make(map[string]struct{})
	if curCatalog.Settings != nil {
		for _, id := range curCatalog.Settings.ExtraModelIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				manualSet[trimmed] = struct{}{}
			}
		}
	}
	for _, row := range curCatalog.Base {
		id := strings.TrimSpace(row.ID)
		if id == "" {
			continue
		}
		if _, inUpstream := upstreamByID[id]; !inUpstream {
			manualSet[id] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(manualSet))
}

func buildConfirmedSettings(conf *llm.CatalogTakeoverConfirmation) *llm.ModelSettings {
	if conf == nil || (len(conf.ExtraModelIDs) == 0 && len(conf.ModelOverrides) == 0) {
		return nil
	}
	settings := &llm.ModelSettings{
		ExtraModelIDs: slices.Clone(conf.ExtraModelIDs),
	}
	if len(conf.ModelOverrides) > 0 {
		settings.ModelOverrides = make([]llm.ModelOverrideRule, len(conf.ModelOverrides))
		for i, rule := range conf.ModelOverrides {
			settings.ModelOverrides[i] = rule.Clone()
		}
	}
	return settings
}

func buildConfirmedLayeredCatalog(
	curCatalog domain.ProviderCatalog,
	ep domain.ResolvedEndpoint,
	upstream domain.UpstreamCatalog,
	confirmedSettings *llm.ModelSettings,
	admission llm.CatalogAdmissionMode,
	refResult domain.ReferenceResult,
	refErr error,
) (domain.ProviderCatalog, domain.CatalogProjection, error) {
	extraIDs, _ := extractSettingsSlices(confirmedSettings)
	base, finalRef, err := resolveConfirmedBaseAndReference(ep, upstream, extraIDs, admission, refResult, refErr)
	if err != nil {
		return domain.ProviderCatalog{}, domain.CatalogProjection{}, err
	}
	normBase, err := domain.NormalizeAndValidateModels(ep.Protocol, base)
	if err != nil {
		return domain.ProviderCatalog{}, domain.CatalogProjection{}, err
	}
	nextCatalog := domain.ProviderCatalog{
		Config:    curCatalog.Config,
		Base:      normBase,
		Settings:  confirmedSettings.Clone(),
		Reference: finalRef,
		Legacy:    false,
	}
	proj, err := domain.ProjectCatalog(nextCatalog)
	if err != nil {
		return domain.ProviderCatalog{}, domain.CatalogProjection{}, err
	}
	if ep.DefaultModel != "" && proj.DefaultModel() == "" {
		nextCatalog.Config = domain.ReconcileModelChoices(nextCatalog.Config, nil)
		proj, err = domain.ProjectCatalog(nextCatalog)
		if err != nil {
			return domain.ProviderCatalog{}, domain.CatalogProjection{}, err
		}
	}
	return nextCatalog, proj, nil
}

func resolveConfirmedBaseAndReference(
	ep domain.ResolvedEndpoint,
	upstream domain.UpstreamCatalog,
	extraIDs []string,
	admission llm.CatalogAdmissionMode,
	refResult domain.ReferenceResult,
	refErr error,
) ([]llm.ModelSpec, domain.CatalogReference, error) {
	switch admission {
	case "":
		effExtras := extraIDs
		if currentAdmissionMode(upstream.Models) == llm.CatalogAdmissionEmpty {
			effExtras = nil
		}
		return upstream.Models, domain.ReconcileReference(domain.ReconcileReferenceInput{
			Endpoint:      ep,
			Upstream:      upstream,
			ExtraModelIDs: effExtras,
			Result:        refResult,
			Err:           refErr,
		}), nil
	case llm.CatalogAdmissionOpen:
		return nil, domain.ReconcileReference(domain.ReconcileReferenceInput{
			Endpoint:      ep,
			ExtraModelIDs: extraIDs,
			Result:        refResult,
			Err:           refErr,
		}), nil
	case llm.CatalogAdmissionEmpty:
		return []llm.ModelSpec{}, domain.CatalogReference{
			Version:        domain.CatalogReferenceVersionLayered,
			EndpointDigest: ep.EndpointDigest(),
		}, nil
	case llm.CatalogAdmissionRestricted:
		if len(upstream.Models) == 0 {
			return nil, domain.CatalogReference{}, apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"restricted admission requires discovered upstream models",
				"confirmation.admission_mode",
				apperr.ViolationNotAllowed,
				"upstream returned no models for restricted catalog admission",
			)
		}
		return upstream.Models, domain.ReconcileReference(domain.ReconcileReferenceInput{
			Endpoint:      ep,
			Upstream:      upstream,
			ExtraModelIDs: extraIDs,
			Result:        refResult,
			Err:           refErr,
		}), nil
	default:
		return nil, domain.CatalogReference{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid confirmation admission_mode",
			"confirmation.admission_mode",
			apperr.ViolationInvalidEnum,
			"admission_mode must be open, empty, or restricted",
		)
	}
}

func collectTakeoverWanted(protocol llm.Protocol, upstream domain.UpstreamCatalog, extraIDs []string) map[string]struct{} {
	wanted := collectReferenceWanted(protocol, upstream.Models, upstream.Presence, nil)
	if len(extraIDs) == 0 {
		return wanted
	}
	if wanted == nil {
		wanted = make(map[string]struct{}, len(extraIDs))
	}
	remote := make(map[string]struct{}, len(upstream.Models))
	for _, spec := range upstream.Models {
		if id := strings.TrimSpace(spec.ID); id != "" {
			remote[id] = struct{}{}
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

func computeTakeoverPreviewToken(
	snapshot store.ProviderRecord,
	ep domain.ResolvedEndpoint,
	upstream domain.UpstreamCatalog,
	baseRef domain.CatalogReference,
) (string, error) {
	h := sha256.New()
	writeTakeoverEndpointHeader(h, snapshot, ep)
	normModels, err := domain.NormalizeAndValidateModels(ep.Protocol, upstream.Models)
	if err != nil {
		return "", err
	}
	modelsJSON, err := domain.MarshalModels(normModels)
	if err != nil {
		return "", err
	}
	writeTokenBytes(h, modelsJSON)
	if err = writeTakeoverReferenceState(h, upstream.Presence, baseRef.Contributions); err != nil {
		return "", err
	}
	return takeoverTokenPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

func writeTakeoverEndpointHeader(
	h interface{ Write([]byte) (int, error) },
	snapshot store.ProviderRecord,
	ep domain.ResolvedEndpoint,
) {
	writeTokenString(h, takeoverTokenDomain)
	writeTokenString(h, snapshot.TenantID.String())
	writeTokenString(h, snapshot.ID.String())
	writeTokenString(h, snapshot.UpdatedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano))
	writeTokenString(h, string(ep.Protocol))
	writeTokenString(h, ep.EndpointDigest())
	writeTokenString(h, ep.APIVersion)
	writeTokenUint64(h, uint64(len(ep.BetaHeaders)))
	for _, header := range ep.BetaHeaders {
		writeTokenString(h, header)
	}
	writeTokenString(h, string(snapshot.AuthMode))
	secretDigest := sha256.Sum256(snapshot.SecretCiphertext)
	writeTokenBytes(h, secretDigest[:])
}

func writeTakeoverReferenceState(
	h interface{ Write([]byte) (int, error) },
	presence map[string]domain.EffortPresence,
	contributions map[string]domain.ReferenceContribution,
) error {
	writeTokenUint64(h, uint64(len(presence)))
	for _, id := range slices.Sorted(maps.Keys(presence)) {
		p := presence[id]
		writeTokenString(h, id)
		var flags [2]byte
		if p.LevelsDeclared {
			flags[0] = 1
		}
		if p.DefaultDeclared {
			flags[1] = 1
		}
		writeTokenBytes(h, flags[:])
	}
	writeTokenUint64(h, uint64(len(contributions)))
	for _, id := range slices.Sorted(maps.Keys(contributions)) {
		contribJSON, marErr := json.Marshal(contributions[id])
		if marErr != nil {
			return apperr.Wrap(marErr, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to hash takeover preview reference")
		}
		writeTokenString(h, id)
		writeTokenBytes(h, contribJSON)
	}
	return nil
}

func writeTokenString(h interface{ Write([]byte) (int, error) }, s string) {
	writeTokenUint64(h, uint64(len(s)))
	_, _ = h.Write([]byte(s))
}

func writeTokenBytes(h interface{ Write([]byte) (int, error) }, b []byte) {
	writeTokenUint64(h, uint64(len(b)))
	_, _ = h.Write(b)
}

func writeTokenUint64(h interface{ Write([]byte) (int, error) }, v uint64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}

func tokensEqual(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func indexSpecsByID(specs []llm.ModelSpec) map[string]llm.ModelSpec {
	out := make(map[string]llm.ModelSpec, len(specs))
	for _, spec := range specs {
		out[spec.ID] = spec
	}
	return out
}
