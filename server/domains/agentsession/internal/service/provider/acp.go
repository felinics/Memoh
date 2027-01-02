package provider

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/acp"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const acpProbeTimeout = 45 * time.Second

type usageCacheKey struct {
	tenantID   uuid.UUID
	providerID llm.ProviderID
}

type cachedACPUsage struct {
	launchKey acpLaunchKey
	usage     llm.ACPClientUsage
}

type acpLaunchKey struct {
	environmentID string
	command       string
	argsKey       string
}

func makeACPLaunchKey(cfg llm.ACPConfig) acpLaunchKey {
	return acpLaunchKey{
		environmentID: cfg.EnvironmentID,
		command:       strings.TrimSpace(cfg.Command),
		argsKey:       strings.Join(cfg.Args, "\x00"),
	}
}

func sameACPLaunchKey(a, b llm.ACPConfig) bool {
	return a.EnvironmentID == b.EnvironmentID &&
		strings.TrimSpace(a.Command) == strings.TrimSpace(b.Command) &&
		slices.Equal(a.Args, b.Args)
}

// ProbeACPProvider opens an ACP bridge on the bound workspace daemon, runs an ACP initialize/session
// probe, persists the discovered CachedConfigOptions, capabilities, and probe health status,
// and returns the updated provider.
func (s *Service) ProbeACPProvider(ctx context.Context, in llm.ProbeACPProviderInput) (llm.Provider, error) {
	current, acpCfg, wsID, err := s.prepareACPProbeTarget(ctx, in)
	if err != nil {
		return llm.Provider{}, err
	}
	dir, err := normalizeProbeDir(in.WorkingDirectory)
	if err != nil {
		return llm.Provider{}, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, acpProbeTimeout)
	defer cancel()

	details, err := s.runACPProbe(probeCtx, ctx, in, acpCfg, wsID, dir)
	if err != nil {
		return llm.Provider{}, err
	}
	probedAt := s.now().UTC()
	caps := details.Capabilities
	status := llm.ACPProbeStatus{
		Status:           llm.ACPProbeHealthHealthy,
		ProbedAt:         &probedAt,
		LatencyMS:        max(details.Elapsed.Milliseconds(), 0),
		WorkingDirectory: dir,
	}
	saved, err := s.persistProbedACPOptions(ctx, in.TenantID, in.ProviderID, current.UpdatedAt, acpCfg, details.Options, &caps, &status)
	if err != nil {
		return llm.Provider{}, err
	}
	if s.onProviderChanged != nil {
		s.onProviderChanged(ctx, in.TenantID, saved.ID)
	}
	s.logger.InfoContext(ctx, "llmrequests_acp_provider_probed",
		slog.String("tenant_id", in.TenantID.String()),
		slog.String("provider_id", saved.ID.String()),
		slog.Int("options_count", len(details.Options)),
		slog.Int64("latency_ms", status.LatencyMS),
	)
	return s.enrichProviderEnvironment(ctx, saved), nil
}

func normalizeProbeDir(raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return ".", nil
	}
	if len(dir) > 4096 || strings.ContainsRune(dir, 0) {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid working_directory", "working_directory", apperr.ViolationInvalidFormat, "must be a valid non-NUL path")
	}
	return dir, nil
}

func (s *Service) runACPProbe(
	probeCtx, reqCtx context.Context,
	in llm.ProbeACPProviderInput,
	acpCfg llm.ACPConfig,
	wsID workspace.WorkspaceID,
	dir string,
) (acp.ProbeDetails, error) {
	startedAt := s.now().UTC()
	sess, err := s.acpBridge.OpenACP(probeCtx, public.ACPOpenRequest{
		TenantID:    in.TenantID,
		ActorID:     in.ActorID,
		WorkspaceID: wsID,
		Directory:   dir,
		Command:     acpCfg.Command,
		Args:        acpCfg.Args,
	})
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && (ae.Kind == apperr.KindPermissionDenied || ae.Kind == apperr.KindUnauthenticated || ae.Kind == apperr.KindNotFound) {
			return acp.ProbeDetails{}, err
		}
		health := llm.ACPProbeHealthFailed
		if errors.Is(err, workspace.ErrWorkspaceOffline) {
			health = llm.ACPProbeHealthOffline
		}
		finishedAt := s.now().UTC()
		s.persistFailedACPProbeBestEffort(reqCtx, in.TenantID, in.ProviderID, acpCfg, llm.ACPProbeStatus{
			Status:           health,
			ProbedAt:         &finishedAt,
			LatencyMS:        max(finishedAt.Sub(startedAt).Milliseconds(), 0),
			Message:          llm.SanitizeDiagnosticText(err.Error()),
			WorkingDirectory: dir,
		})
		return acp.ProbeDetails{}, apperr.Wrap(err, apperr.KindDependency, llm.CodeUpstreamFailed, "failed to open ACP bridge on workspace")
	}
	details, err := acp.ProbeDetailed(probeCtx, sess, dir)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && (ae.Kind == apperr.KindPermissionDenied || ae.Kind == apperr.KindUnauthenticated || ae.Kind == apperr.KindNotFound) {
			return acp.ProbeDetails{}, err
		}
		finishedAt := s.now().UTC()
		s.persistFailedACPProbeBestEffort(reqCtx, in.TenantID, in.ProviderID, acpCfg, llm.ACPProbeStatus{
			Status:           llm.ACPProbeHealthFailed,
			ProbedAt:         &finishedAt,
			LatencyMS:        max(details.Elapsed.Milliseconds(), 0),
			Message:          llm.SanitizeDiagnosticText(err.Error()),
			WorkingDirectory: dir,
		})
		return acp.ProbeDetails{}, apperr.Wrap(err, apperr.KindDependency, llm.CodeUpstreamFailed, "ACP probe failed")
	}
	return details, nil
}

// ListACPEnvironments lists tenant workspaces visible to the caller that can host ACP clients.
func (s *Service) ListACPEnvironments(ctx context.Context, tenantID uuid.UUID) ([]llm.ACPEnvironment, error) {
	if err := shared.AuthorizeProvider(ctx, tenantID, public.PermProvidersRead); err != nil {
		return nil, err
	}
	envs, err := s.listACPEnvironments(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := make([]llm.ACPEnvironment, 0, len(envs))
	for _, env := range envs {
		out = append(out, llm.ACPEnvironment{
			WorkspaceID: env.WorkspaceID.String(),
			Name:        env.Name,
			Online:      env.Online,
			SupportsACP: env.SupportsACP,
		})
	}
	return out, nil
}

// GetACPClientUsage returns cached or refreshed usage statistics for an ACP provider.
func (s *Service) GetACPClientUsage(ctx context.Context, in llm.GetACPClientUsageInput) (llm.ACPClientUsage, error) {
	if err := s.validateUsageInput(ctx, in); err != nil {
		return llm.ACPClientUsage{}, err
	}
	current, err := s.getProvider(ctx, in.TenantID, in.ProviderID)
	if err != nil {
		return llm.ACPClientUsage{}, err
	}
	acpCfg, ok := current.Config.(llm.ACPConfig)
	if !ok {
		return llm.ACPClientUsage{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "provider is not an ACP provider")
	}
	key := usageCacheKey{tenantID: in.TenantID, providerID: in.ProviderID}
	launchKey := makeACPLaunchKey(acpCfg)
	now := s.now().UTC()
	if cached, hit := s.tryCachedUsage(key, launchKey, in, now); hit {
		return cached, nil
	}

	var ownerFilter *uuid.UUID
	if current.OwnerScope == llm.OwnerScopeUser && current.OwnerUserID != uuid.Nil() {
		uid := current.OwnerUserID
		ownerFilter = &uid
	}
	var summary store.ProviderUsageSummary
	if err := db.WithinTenantActorRead(ctx, s.tenantTx, in.TenantID, callerActorID(ctx), func(txCtx context.Context, r db.Reader) error {
		var sumErr error
		summary, sumErr = s.store.SumProviderUsage(txCtx, r, in.TenantID, in.ProviderID, ownerFilter)
		return sumErr
	}); err != nil {
		return llm.ACPClientUsage{}, err
	}
	fetchedAt := now
	usage := llm.ACPClientUsage{
		ProviderID:          in.ProviderID,
		Status:              llm.ACPUsageStatusAvailable,
		FromCache:           false,
		FetchedAt:           &fetchedAt,
		RequestCount:        summary.RequestCount,
		InputTokens:         summary.InputTokens,
		OutputTokens:        summary.OutputTokens,
		CachedTokens:        summary.CachedTokens,
		CacheCreationTokens: summary.CacheCreationTokens,
		ReasoningTokens:     summary.ReasoningTokens,
		TotalTokens:         summary.TotalTokens,
		LastUsedAt:          summary.LastUsedAt,
	}
	s.setCachedUsage(key, cachedACPUsage{launchKey: launchKey, usage: usage})
	return usage, nil
}

func (s *Service) checkEnvironment(ctx context.Context, cfg llm.ProtocolConfig) error {
	acpCfg, ok := cfg.(llm.ACPConfig)
	if !ok {
		return nil
	}
	if tenantID, memberID, isManaged := managedProviderMember(ctx); isManaged {
		if s.checkMemberWorkspaceBinding == nil {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace access denied")
		}
		id, err := workspace.ParseWorkspaceID(acpCfg.EnvironmentID)
		if err != nil {
			return workspace.ErrNotFound()
		}
		return s.checkMemberWorkspaceBinding(ctx, tenantID, memberID, id)
	}
	if s.checkWorkspaceBinding == nil {
		return nil
	}
	id, err := workspace.ParseWorkspaceID(acpCfg.EnvironmentID)
	if err != nil {
		return workspace.ErrNotFound()
	}
	return s.checkWorkspaceBinding(ctx, id)
}

func (s *Service) listACPEnvironments(ctx context.Context, tenantID uuid.UUID) ([]public.ACPEnvironmentSummary, error) {
	if s.acpEnvDirectory == nil {
		return []public.ACPEnvironmentSummary{}, nil
	}
	if acTenantID, memberID, isManaged := managedProviderMember(ctx); isManaged {
		if tenantID != uuid.Nil() && acTenantID != tenantID {
			return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace access denied")
		}
		memberDir, ok := s.acpEnvDirectory.(public.MemberACPEnvironmentDirectory)
		if !ok {
			return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace access denied")
		}
		return memberDir.ListMemberACPEnvironments(ctx, acTenantID, memberID)
	}
	return s.acpEnvDirectory.ListACPEnvironments(ctx)
}

func managedProviderMember(ctx context.Context) (uuid.UUID, uuid.UUID, bool) {
	ac, ok := authctx.FromContext(ctx)
	if !ok || ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialMachine {
		return uuid.Nil(), uuid.Nil(), false
	}
	memberID := shared.ProviderActorFromContext(ctx)
	if ac.TenantID == uuid.Nil() || memberID == uuid.Nil() {
		return uuid.Nil(), uuid.Nil(), false
	}
	return ac.TenantID, memberID, true
}

func (s *Service) validateUsageInput(ctx context.Context, in llm.GetACPClientUsageInput) error {
	if err := s.requireProviderAccess(ctx, in.TenantID, in.ProviderID, public.PermProvidersRead); err != nil {
		return err
	}
	if in.Cached && in.MaxAgeSeconds != nil {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"cached and max_age_seconds cannot be combined",
			"max_age_seconds",
			apperr.ViolationConflict,
			"specify either cached=true or max_age_seconds",
		)
	}
	if in.MaxAgeSeconds != nil && *in.MaxAgeSeconds < 0 {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"max_age_seconds must be non-negative",
			"max_age_seconds",
			apperr.ViolationMinValue,
			"must be >= 0",
		)
	}
	return nil
}

func (s *Service) tryCachedUsage(
	key usageCacheKey,
	launchKey acpLaunchKey,
	in llm.GetACPClientUsageInput,
	now time.Time,
) (llm.ACPClientUsage, bool) {
	cachedEntry, hasCached := s.getCachedUsage(key, launchKey)
	if in.Cached {
		if hasCached {
			out := cachedEntry.usage
			out.FromCache = true
			return out, true
		}
		return llm.ACPClientUsage{
			ProviderID: in.ProviderID,
			Status:     llm.ACPUsageStatusIdle,
			FromCache:  true,
		}, true
	}
	if hasCached && in.MaxAgeSeconds != nil && *in.MaxAgeSeconds > 0 && cachedEntry.usage.FetchedAt != nil {
		if now.Sub(*cachedEntry.usage.FetchedAt) < time.Duration(*in.MaxAgeSeconds)*time.Second {
			out := cachedEntry.usage
			out.FromCache = true
			return out, true
		}
	}
	return llm.ACPClientUsage{}, false
}

func (s *Service) getCachedUsage(key usageCacheKey, launchKey acpLaunchKey) (cachedACPUsage, bool) {
	s.usageMu.RLock()
	defer s.usageMu.RUnlock()
	entry, ok := s.usageCache[key]
	if !ok || entry.launchKey != launchKey {
		return cachedACPUsage{}, false
	}
	return entry, true
}

func (s *Service) setCachedUsage(key usageCacheKey, entry cachedACPUsage) {
	s.usageMu.Lock()
	if s.usageCache == nil {
		s.usageCache = make(map[usageCacheKey]cachedACPUsage)
	}
	s.usageCache[key] = entry
	s.usageMu.Unlock()
}

func (s *Service) evictUsageCache(tenantID uuid.UUID, providerID llm.ProviderID) {
	s.usageMu.Lock()
	delete(s.usageCache, usageCacheKey{tenantID: tenantID, providerID: providerID})
	s.usageMu.Unlock()
}

func (s *Service) enrichProviderEnvironment(ctx context.Context, p llm.Provider) llm.Provider {
	if s.acpEnvDirectory == nil || p.Protocol() != llm.ProtocolACP {
		return p
	}
	items := s.enrichProvidersEnvironments(ctx, []llm.Provider{p})
	return items[0]
}

func (s *Service) enrichProvidersEnvironments(ctx context.Context, items []llm.Provider) []llm.Provider {
	if s.acpEnvDirectory == nil || len(items) == 0 {
		return items
	}
	hasACP := false
	for _, item := range items {
		if item.Protocol() == llm.ProtocolACP {
			hasACP = true
			break
		}
	}
	if !hasACP {
		return items
	}
	envs, err := s.listACPEnvironments(ctx, items[0].TenantID)
	if err != nil || len(envs) == 0 {
		return items
	}
	byID := make(map[string]public.ACPEnvironmentSummary, len(envs))
	for _, env := range envs {
		byID[env.WorkspaceID.String()] = env
	}
	for i := range items {
		acpCfg, ok := items[i].Config.(llm.ACPConfig)
		if !ok {
			continue
		}
		if env, found := byID[acpCfg.EnvironmentID]; found {
			acpCfg.EnvironmentName = env.Name
			online := env.Online
			acpCfg.EnvironmentOnline = &online
			items[i].Config = acpCfg
		}
	}
	return items
}

func (s *Service) prepareACPProbeTarget(
	ctx context.Context,
	in llm.ProbeACPProviderInput,
) (llm.Provider, llm.ACPConfig, workspace.WorkspaceID, error) {
	if err := s.requireProviderAccess(ctx, in.TenantID, in.ProviderID, public.PermProvidersWrite); err != nil {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, err
	}
	if in.ActorID == uuid.Nil() {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, apperr.New(apperr.KindUnauthenticated, llm.CodeProviderInvalidInput, "authenticated actor is required for ACP probe")
	}
	if s.acpBridge == nil {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "ACP workspace bridge is not configured")
	}
	current, err := s.getProvider(ctx, in.TenantID, in.ProviderID)
	if err != nil {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, err
	}
	var ownerPtr *uuid.UUID
	if current.OwnerUserID != uuid.Nil() {
		uid := current.OwnerUserID
		ownerPtr = &uid
	}
	if !canModifyProvider(ctx, current.OwnerScope, ownerPtr) {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "caller cannot probe this ACP provider")
	}
	acpCfg, ok := current.Config.(llm.ACPConfig)
	if !ok {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "provider is not an ACP provider")
	}
	wsID, err := workspace.ParseWorkspaceID(acpCfg.EnvironmentID)
	if err != nil {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, apperr.FieldError(llm.CodeProviderInvalidInput, "ACP environment_id must be a valid workspace ID", "acp.environment_id", apperr.ViolationInvalidFormat, "environment_id must reference a workspace")
	}
	if envErr := s.checkEnvironment(ctx, acpCfg); envErr != nil {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, envErr
	}
	return current, acpCfg, wsID, nil
}

func (s *Service) persistProbedACPOptions(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	prevUpdatedAt time.Time,
	acpCfg llm.ACPConfig,
	options []llm.ACPConfigOption,
	probedCaps *llm.ACPProbedCapabilities,
	probeStatus *llm.ACPProbeStatus,
) (llm.Provider, error) {
	var saved llm.Provider
	err := db.WithinTenantActorTx(ctx, s.tenantTx, tenantID, callerActorID(ctx), nil, func(txCtx context.Context, tx db.Tx) error {
		rec, loadErr := s.store.GetProviderForUpdate(txCtx, tx, tenantID, providerID)
		if loadErr != nil {
			return loadErr
		}
		cfg, decErr := domain.UnmarshalProtocolConfig(rec.Protocol, rec.ConfigJSON)
		if decErr != nil {
			return decErr
		}
		curACP, isACP := cfg.(llm.ACPConfig)
		if !isACP || !sameACPLaunchKey(curACP, acpCfg) {
			return apperr.New(apperr.KindPrecondition, llm.CodeProviderInvalidInput, "ACP provider changed during probe; retry probe")
		}
		curACP.CachedConfigOptions = options
		curACP.ProbedCapabilities = probedCaps
		curACP.LastProbe = probeStatus
		normCfg, valErr := domain.NormalizeAndValidateProtocolConfig(curACP, s.opts.AllowInsecureCustomBaseURL)
		if valErr != nil {
			return valErr
		}
		rawCfg, marErr := domain.MarshalProtocolConfig(normCfg)
		if marErr != nil {
			return marErr
		}
		rec.ConfigJSON = rawCfg
		rec.UpdatedAt = s.now().UTC().Truncate(time.Microsecond)
		if !rec.UpdatedAt.After(prevUpdatedAt) {
			rec.UpdatedAt = prevUpdatedAt.Add(time.Microsecond)
		}
		view, upErr := s.store.UpdateProvider(txCtx, tx, rec)
		if upErr != nil {
			return upErr
		}
		saved = toSafeProviderForCaller(ctx, view, normCfg, nil)
		return nil
	})
	return saved, err
}

func (s *Service) persistFailedACPProbeBestEffort(
	ctx context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	acpCfg llm.ACPConfig,
	probeStatus llm.ACPProbeStatus,
) {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_ = db.WithinTenantActorTx(saveCtx, s.tenantTx, tenantID, callerActorID(ctx), nil, func(txCtx context.Context, tx db.Tx) error {
		rec, loadErr := s.store.GetProviderForUpdate(txCtx, tx, tenantID, providerID)
		if loadErr != nil {
			return loadErr
		}
		cfg, decErr := domain.UnmarshalProtocolConfig(rec.Protocol, rec.ConfigJSON)
		if decErr != nil {
			return decErr
		}
		curACP, isACP := cfg.(llm.ACPConfig)
		if !isACP || !sameACPLaunchKey(curACP, acpCfg) {
			return nil
		}
		curACP.LastProbe = &probeStatus
		normCfg, valErr := domain.NormalizeAndValidateProtocolConfig(curACP, s.opts.AllowInsecureCustomBaseURL)
		if valErr != nil {
			return valErr
		}
		rawCfg, marErr := domain.MarshalProtocolConfig(normCfg)
		if marErr != nil {
			return marErr
		}
		rec.ConfigJSON = rawCfg
		nextTS := s.now().UTC().Truncate(time.Microsecond)
		if !nextTS.After(rec.UpdatedAt) {
			nextTS = rec.UpdatedAt.Add(time.Microsecond)
		}
		rec.UpdatedAt = nextTS
		_, upErr := s.store.UpdateProvider(txCtx, tx, rec)
		return upErr
	})
}
