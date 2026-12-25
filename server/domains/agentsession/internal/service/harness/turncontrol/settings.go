package turncontrol

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/provider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func CheckTarget(ctx context.Context, st *store.Store, tx db.Reader, current domain.Session) error {
	settings, err := SettingsAtHead(ctx, st, tx, current)
	if err != nil {
		return err
	}
	target, spec, err := ResolveSettings(ctx, st, tx, current.TenantID, settings.ProviderID, settings.Model)
	if err != nil {
		return err
	}
	if target.Protocol != settings.Protocol || target.Model != settings.Model {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "saved chat target is no longer available")
	}
	return ValidateModelSettings(settings, spec)
}

// ResolveSettings reads the same credential-free catalog for admission and execution.
func ResolveSettings(ctx context.Context, st *store.Store, r db.Reader, tenant uuid.UUID, id llm.ProviderID, requested string) (domain.LlmSettingsSnapshotPayload, llm.ModelSpec, error) {
	var settings domain.LlmSettingsSnapshotPayload
	view, err := st.GetProvider(ctx, r, tenant, id)
	if err != nil {
		return settings, llm.ModelSpec{}, err
	}
	p, err := provider.DecodeProviderView(view)
	if err != nil {
		return settings, llm.ModelSpec{}, err
	}
	if !p.Enabled {
		return settings, llm.ModelSpec{}, apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "provider is disabled")
	}
	endpoint, err := domain.ResolveEndpoint(p.Config)
	if err != nil {
		return settings, llm.ModelSpec{}, err
	}
	spec, err := domain.ResolveEffectiveModel(requested, endpoint.ListModels(p.Models))
	if err != nil {
		return settings, spec, err
	}
	if spec.SupportsTools != nil && !*spec.SupportsTools {
		return settings, spec, Invalid("model", apperr.ViolationInvalidReference, "select a provider model that supports tools")
	}
	return domain.LlmSettingsSnapshotPayload{ProviderID: p.ID, Protocol: endpoint.Protocol, Model: spec.ID}, spec, nil
}

// ConfigChanges validates the proposed target even if the old provider is disabled.
func ConfigChanges(ctx context.Context, st *store.Store, r db.Reader, current domain.Session, cmd Command) (domain.SettingsChanges, error) {
	var changes domain.SettingsChanges
	saved, err := SettingsAtHead(ctx, st, r, current)
	if err != nil {
		return changes, err
	}
	id := saved.ProviderID
	if !cmd.ProviderID.IsZero() {
		id = cmd.ProviderID
	}
	model := cmd.Model
	if model == "" && id == saved.ProviderID {
		model = saved.Model
	}
	target, spec, err := ResolveSettings(ctx, st, r, current.TenantID, id, model)
	if err != nil {
		return changes, err
	}
	return mergeConfig(cmd, saved, target, spec)
}

// Keep omitted settings out of the patch so earlier controls remain effective.
func mergeConfig(cmd Command, saved, target domain.LlmSettingsSnapshotPayload, spec llm.ModelSpec) (domain.SettingsChanges, error) {
	var changes domain.SettingsChanges
	if !cmd.ProviderID.IsZero() {
		changes.Provider = &domain.ProviderSelection{ID: target.ProviderID, Protocol: target.Protocol}
	} else if target.Protocol != saved.Protocol {
		return changes, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "saved chat target is no longer available")
	}
	if cmd.Model != "" || target.ProviderID != saved.ProviderID {
		changes.Model = &target.Model
	}
	if cmd.ReasoningEffort != "" {
		changes.ReasoningEffort = &cmd.ReasoningEffort
	}
	changes.ThinkingBudgetTokens = cmd.ThinkingBudgetTokens
	changes.ServiceTier = cmd.ServiceTier
	return changes, ValidateModelSettings(statemachine.MergeSettings(saved, changes), spec)
}

// ValidateModelSettings checks the catalog without replacing an automatic selection.
func ValidateModelSettings(settings domain.LlmSettingsSnapshotPayload, spec llm.ModelSpec) error {
	req := llm.StreamRequest{
		ReasoningEffort:      settings.ReasoningEffort,
		ThinkingBudgetTokens: settings.ThinkingBudgetTokens,
		ServiceTier:          settings.ServiceTier,
	}
	if err := llm.ValidateReasoning(settings.Protocol, req.ReasoningEffort, req.ThinkingBudgetTokens); err != nil {
		return err
	}
	return client.EnforceStreamModelCapabilities(settings.Protocol, spec, &req)
}

func SettingsAtHead(ctx context.Context, st *store.Store, r db.Reader, session domain.Session) (domain.LlmSettingsSnapshotPayload, error) {
	cfg, _, err := st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
		TenantID: session.TenantID, SessionID: session.ID, CommitType: domain.CommitTypeSnapshotLlmSettings,
		UpToCommitIndex: &session.HeadCommitIndex, ExpectedRevertClock: &session.RevertClock,
	})
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, err
	}
	settings, ok := cfg.Payload.(domain.LlmSettingsSnapshotPayload)
	if !ok {
		return domain.LlmSettingsSnapshotPayload{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "missing conversation settings")
	}
	return settings, nil
}
