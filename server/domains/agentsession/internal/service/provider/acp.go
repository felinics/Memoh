package provider

import (
	"context"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/acp"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const acpProbeTimeout = 45 * time.Second

// ProbeACPProvider opens an ACP bridge on the bound workspace daemon, runs an ACP initialize/session
// probe, persists the discovered CachedConfigOptions, and returns the updated provider.
func (s *Service) ProbeACPProvider(ctx context.Context, in llm.ProbeACPProviderInput) (llm.Provider, error) {
	current, acpCfg, wsID, err := s.prepareACPProbeTarget(ctx, in)
	if err != nil {
		return llm.Provider{}, err
	}
	dir := strings.TrimSpace(in.WorkingDirectory)
	if dir == "" {
		dir = "."
	}
	probeCtx, cancel := context.WithTimeout(ctx, acpProbeTimeout)
	defer cancel()

	sess, err := s.acpBridge.OpenACP(probeCtx, public.ACPOpenRequest{
		TenantID:    in.TenantID,
		ActorID:     in.ActorID,
		WorkspaceID: wsID,
		Directory:   dir,
		Command:     acpCfg.Command,
		Args:        acpCfg.Args,
	})
	if err != nil {
		return llm.Provider{}, apperr.Wrap(err, apperr.KindDependency, llm.CodeUpstreamFailed, "failed to open ACP bridge on workspace")
	}
	options, _, err := acp.Probe(probeCtx, sess, dir)
	if err != nil {
		return llm.Provider{}, apperr.Wrap(err, apperr.KindDependency, llm.CodeUpstreamFailed, "ACP probe failed")
	}
	saved, err := s.persistProbedACPOptions(ctx, in.TenantID, in.ProviderID, current.UpdatedAt, acpCfg, options)
	if err != nil {
		return llm.Provider{}, err
	}
	if s.onProviderChanged != nil {
		s.onProviderChanged(ctx, in.TenantID, saved.ID)
	}
	s.logger.InfoContext(ctx, "llmrequests_acp_provider_probed",
		slog.String("tenant_id", in.TenantID.String()),
		slog.String("provider_id", saved.ID.String()),
		slog.Int("options_count", len(options)),
	)
	return saved, nil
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
	acpCfg, ok := current.Config.(llm.ACPConfig)
	if !ok {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "provider is not an ACP provider")
	}
	wsID, err := workspace.ParseWorkspaceID(acpCfg.EnvironmentID)
	if err != nil {
		return llm.Provider{}, llm.ACPConfig{}, workspace.WorkspaceID{}, apperr.FieldError(llm.CodeProviderInvalidInput, "ACP environment_id must be a valid workspace ID", "acp.environment_id", apperr.ViolationInvalidFormat, "environment_id must reference a workspace")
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
) (llm.Provider, error) {
	var saved llm.Provider
	err := s.tenantTx.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		rec, loadErr := s.store.GetProviderForUpdate(txCtx, tx, tenantID, providerID)
		if loadErr != nil {
			return loadErr
		}
		cfg, decErr := domain.UnmarshalProtocolConfig(rec.Protocol, rec.ConfigJSON)
		if decErr != nil {
			return decErr
		}
		curACP, isACP := cfg.(llm.ACPConfig)
		if !isACP || curACP.EnvironmentID != acpCfg.EnvironmentID || curACP.Command != acpCfg.Command {
			return apperr.New(apperr.KindPrecondition, llm.CodeProviderInvalidInput, "ACP provider changed during probe; retry probe")
		}
		curACP.CachedConfigOptions = options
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
		saved = toSafeProvider(view, normCfg, nil)
		return nil
	})
	return saved, err
}
