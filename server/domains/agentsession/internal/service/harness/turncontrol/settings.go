package turncontrol

import (
	"context"
	"maps"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/provider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func CheckTarget(ctx context.Context, st *store.Store, tx db.Reader, current domain.Session) error {
	return checkTarget(ctx, st, tx, current, true)
}

// CheckTargetLocked validates the saved target without revert_clock sandwich reads.
// Callers must hold FOR UPDATE on the session row or execute inside a REPEATABLE READ snapshot.
func CheckTargetLocked(ctx context.Context, st *store.Store, tx db.Reader, current domain.Session) error {
	return checkTarget(ctx, st, tx, current, false)
}

func checkTarget(ctx context.Context, st *store.Store, tx db.Reader, current domain.Session, checkRevertClock bool) error {
	settings, err := settingsAtHead(ctx, st, tx, current, checkRevertClock)
	if err != nil {
		return err
	}
	view, err := st.GetProvider(ctx, tx, current.TenantID, settings.ProviderID)
	if err != nil {
		return err
	}
	return CheckTargetFromView(settings, view)
}

// CheckTargetFromView validates saved session settings against a preloaded safe provider view.
func CheckTargetFromView(settings domain.LlmSettingsSnapshotPayload, view store.ProviderView) error {
	target, spec, err := ResolveSettingsFromView(view, settings.Model)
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
	view, err := st.GetProvider(ctx, r, tenant, id)
	if err != nil {
		return domain.LlmSettingsSnapshotPayload{}, llm.ModelSpec{}, err
	}
	return ResolveSettingsFromView(view, requested)
}

// ResolveSettingsFromView validates a previously loaded safe provider view and resolves the requested model.
func ResolveSettingsFromView(view store.ProviderView, requested string) (domain.LlmSettingsSnapshotPayload, llm.ModelSpec, error) {
	var settings domain.LlmSettingsSnapshotPayload
	p, err := provider.DecodeProviderView(view)
	if err != nil {
		return settings, llm.ModelSpec{}, err
	}
	if !p.Enabled {
		return settings, llm.ModelSpec{}, apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "provider is disabled")
	}
	if acpCfg, ok := p.Config.(llm.ACPConfig); ok {
		model, valErr := domain.ValidateModelName(requested, "model")
		if valErr != nil {
			return settings, llm.ModelSpec{}, valErr
		}
		if model == "" {
			model = acpCfg.DefaultConfigOverrides["model"]
		}
		return domain.LlmSettingsSnapshotPayload{
			ProviderID:         p.ID,
			Protocol:           llm.ProtocolACP,
			Model:              model,
			Cwd:                &domain.WorkspaceCwd{EnvironmentID: acpCfg.EnvironmentID, Path: "."},
			ACPConfigOverrides: maps.Clone(acpCfg.DefaultConfigOverrides),
		}, llm.ModelSpec{ID: model}, nil
	}
	endpoint, err := domain.ResolveEndpoint(p.Config)
	if err != nil {
		return settings, llm.ModelSpec{}, err
	}
	spec, err := domain.ResolveEffectiveModel(requested, endpoint.ListModels(p.Models))
	if err != nil {
		return settings, spec, err
	}
	if err := domain.ValidateContextWindowEligible(spec); err != nil {
		return settings, spec, err
	}
	if spec.SupportsTools != nil && !*spec.SupportsTools {
		return settings, spec, Invalid("model", apperr.ViolationInvalidReference, "select a provider model that supports tools")
	}
	return domain.LlmSettingsSnapshotPayload{ProviderID: p.ID, Protocol: endpoint.Protocol, Model: spec.ID}, spec, nil
}

// ConfigChanges validates the proposed target even if the old provider is disabled.
func ConfigChanges(ctx context.Context, st *store.Store, r db.Reader, current domain.Session, cmd Command) (domain.SettingsChanges, error) {
	return configChanges(ctx, st, r, current, cmd, true)
}

// ConfigChangesLocked validates the proposed target inside a FOR UPDATE or REPEATABLE READ snapshot.
func ConfigChangesLocked(ctx context.Context, st *store.Store, r db.Reader, current domain.Session, cmd Command) (domain.SettingsChanges, error) {
	return configChanges(ctx, st, r, current, cmd, false)
}

func configChanges(ctx context.Context, st *store.Store, r db.Reader, current domain.Session, cmd Command, checkRevertClock bool) (domain.SettingsChanges, error) {
	var changes domain.SettingsChanges
	saved, err := settingsAtHead(ctx, st, r, current, checkRevertClock)
	if err != nil {
		return changes, err
	}
	id := saved.ProviderID
	if !cmd.ProviderID.IsZero() {
		id = cmd.ProviderID
	}
	view, err := st.GetProvider(ctx, r, current.TenantID, id)
	if err != nil {
		return changes, err
	}
	return ConfigChangesFromView(saved, view, cmd)
}

// ConfigChangesFromView validates a proposed configuration patch against preloaded saved settings and provider view.
func ConfigChangesFromView(saved domain.LlmSettingsSnapshotPayload, view store.ProviderView, cmd Command) (domain.SettingsChanges, error) {
	var changes domain.SettingsChanges
	if strings.TrimSpace(cmd.Model) != cmd.Model {
		return changes, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid model", "model", apperr.ViolationInvalidFormat, "model identifiers must not start or end with whitespace")
	}
	id := saved.ProviderID
	if !cmd.ProviderID.IsZero() {
		id = cmd.ProviderID
	}
	model := cmd.Model
	if model == "" && id == saved.ProviderID {
		model = saved.Model
	}
	target, spec, err := ResolveSettingsFromView(view, model)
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
	if cmd.ClearWorkspace || cmd.WorkspaceID != nil || cmd.WorkingDirectory != nil {
		cwd, err := mergeWorkspaceConfig(cmd, saved.Cwd)
		if err != nil {
			return changes, err
		}
		changes.Cwd = cwd
	}
	return changes, ValidateModelSettings(statemachine.MergeSettings(saved, changes), spec)
}

func mergeWorkspaceConfig(cmd Command, saved *domain.WorkspaceCwd) (*domain.WorkspaceCwd, error) {
	if cmd.ClearWorkspace {
		if cmd.WorkspaceID != nil || cmd.WorkingDirectory != nil {
			return nil, Invalid("clear_workspace", apperr.ViolationConflict, "clear_workspace cannot be combined with workspace_id or working_directory")
		}
		return &domain.WorkspaceCwd{}, nil
	}
	var envID string
	var dir string
	if cmd.WorkspaceID != nil {
		id, err := workspace.ParseWorkspaceID(*cmd.WorkspaceID)
		if err != nil {
			return nil, Invalid("workspace_id", apperr.ViolationInvalidFormat, "invalid workspace identifier")
		}
		envID = id.String()
		dir = "."
	} else {
		if saved == nil || saved.EnvironmentID == "" {
			return nil, Invalid("workspace_id", apperr.ViolationRequired, "working_directory requires a bound workspace")
		}
		envID = saved.EnvironmentID
		dir = saved.Path
	}
	if cmd.WorkingDirectory != nil {
		d := *cmd.WorkingDirectory
		if len(d) > 4096 {
			return nil, Invalid("working_directory", apperr.ViolationMaxLength, "working directory exceeds 4096 bytes")
		}
		if !utf8.ValidString(d) || strings.TrimSpace(d) == "" || strings.ContainsRune(d, 0) {
			return nil, Invalid("working_directory", apperr.ViolationInvalidFormat, "expected a nonblank UTF-8 path without NUL")
		}
		dir = d
	}
	return &domain.WorkspaceCwd{EnvironmentID: envID, Path: dir}, nil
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
	if settings.Protocol == llm.ProtocolACP {
		return nil
	}
	return client.EnforceStreamModelCapabilities(settings.Protocol, spec, &req)
}

func SettingsAtHead(ctx context.Context, st *store.Store, r db.Reader, session domain.Session) (domain.LlmSettingsSnapshotPayload, error) {
	return settingsAtHead(ctx, st, r, session, true)
}

func settingsAtHead(ctx context.Context, st *store.Store, r db.Reader, session domain.Session, checkRevertClock bool) (domain.LlmSettingsSnapshotPayload, error) {
	var expectedRevert *int64
	if checkRevertClock {
		expectedRevert = &session.RevertClock
	}
	cfg, _, err := st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
		TenantID: session.TenantID, SessionID: session.ID, CommitType: domain.CommitTypeSnapshotLlmSettings,
		UpToCommitIndex: &session.HeadCommitIndex, ExpectedRevertClock: expectedRevert,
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
