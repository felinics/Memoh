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

// ProjectProviderCatalog decodes all persisted catalog layers from view and computes its HTTP catalog projection.
func ProjectProviderCatalog(view store.ProviderView) (domain.CatalogProjection, error) {
	cat, err := domain.DecodeProviderCatalogLayers(
		view.Protocol,
		view.ConfigJSON,
		view.ModelsJSON,
		view.ModelReferenceJSON,
		view.ExtraModelIDsJSON,
		view.ModelOverridesJSON,
	)
	if err != nil {
		return domain.CatalogProjection{}, err
	}
	return domain.ProjectCatalog(cat)
}

// HTTPModelCatalogFromView projects view's persisted catalog layers into an HTTP model catalog view.
func HTTPModelCatalogFromView(view store.ProviderView) (llm.HTTPModelCatalog, error) {
	proj, err := ProjectProviderCatalog(view)
	if err != nil {
		return llm.HTTPModelCatalog{}, err
	}
	return proj.HTTPView(), nil
}

// ResolveSettingsFromView validates a previously loaded safe provider view and resolves the requested model.
func ResolveSettingsFromView(view store.ProviderView, requested string) (domain.LlmSettingsSnapshotPayload, llm.ModelSpec, error) {
	var settings domain.LlmSettingsSnapshotPayload
	cat, err := domain.DecodeProviderCatalogLayers(
		view.Protocol,
		view.ConfigJSON,
		view.ModelsJSON,
		view.ModelReferenceJSON,
		view.ExtraModelIDsJSON,
		view.ModelOverridesJSON,
	)
	if err != nil {
		return settings, llm.ModelSpec{}, err
	}
	if !view.Enabled {
		return settings, llm.ModelSpec{}, apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "provider is disabled")
	}
	if acpCfg, ok := cat.Config.(llm.ACPConfig); ok {
		if _, valErr := domain.NormalizeAndValidateModels(llm.ProtocolACP, cat.Base); valErr != nil {
			return settings, llm.ModelSpec{}, valErr
		}
		model, valErr := domain.ValidateModelName(requested, "model")
		if valErr != nil {
			return settings, llm.ModelSpec{}, valErr
		}
		if model == "" {
			model = acpCfg.DefaultConfigOverrides["model"]
		}
		return domain.LlmSettingsSnapshotPayload{
			ProviderID:         view.ID,
			Protocol:           llm.ProtocolACP,
			Model:              model,
			Cwd:                &domain.WorkspaceCwd{EnvironmentID: acpCfg.EnvironmentID, Path: "."},
			ACPConfigOverrides: maps.Clone(acpCfg.DefaultConfigOverrides),
		}, llm.ModelSpec{ID: model}, nil
	}
	proj, err := domain.ProjectCatalog(cat)
	if err != nil {
		return settings, llm.ModelSpec{}, err
	}
	spec, err := proj.Resolve(requested)
	if err != nil {
		return settings, spec, err
	}
	if err := domain.ValidateContextWindowEligible(spec); err != nil {
		return settings, spec, err
	}
	if spec.SupportsTools != nil && !*spec.SupportsTools {
		return settings, spec, Invalid("model", apperr.ViolationInvalidReference, "select a provider model that supports tools")
	}
	return domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: cat.Config.Protocol(), Model: spec.ID}, spec, nil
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
	if err := applyConfigACPOverrides(cmd, saved, &target, &changes); err != nil {
		return changes, err
	}
	if changes.Model == nil && (cmd.Model != "" || target.ProviderID != saved.ProviderID) {
		changes.Model = &target.Model
	}
	if cmd.ReasoningEffort != "" {
		changes.ReasoningEffort = &cmd.ReasoningEffort
	}
	changes.ThinkingBudgetTokens = cmd.ThinkingBudgetTokens
	changes.ServiceTier = cmd.ServiceTier
	cwd, setCwd, err := resolveConfigWorkspace(cmd, saved, target)
	if err != nil {
		return changes, err
	}
	if setCwd {
		changes.Cwd = &cwd
	}
	return changes, ValidateModelSettings(statemachine.MergeSettings(saved, changes), spec)
}

func applyConfigACPOverrides(
	cmd Command,
	saved domain.LlmSettingsSnapshotPayload,
	target *domain.LlmSettingsSnapshotPayload,
	changes *domain.SettingsChanges,
) error {
	if target.Protocol != llm.ProtocolACP {
		if len(cmd.ACPConfigOverrides) > 0 || cmd.ReplaceACPConfigOverrides {
			return Invalid("acp_config_overrides", apperr.ViolationNotAllowed, "acp_config_overrides is only valid for ACP providers")
		}
		return nil
	}
	mergedOverrides, overrideModel, err := mergeACPConfigOverrides(cmd, saved, *target)
	if err != nil {
		return err
	}
	if mergedOverrides != nil {
		changes.ACPConfigOverrides = mergedOverrides
	}
	if overrideModel != nil {
		target.Model = *overrideModel
		changes.Model = &target.Model
	}
	return nil
}

func mergeACPConfigOverrides(
	cmd Command,
	saved domain.LlmSettingsSnapshotPayload,
	target domain.LlmSettingsSnapshotPayload,
) (map[string]string, *string, error) {
	switchingProvider := target.ProviderID != saved.ProviderID || saved.Protocol != llm.ProtocolACP
	if !switchingProvider && len(cmd.ACPConfigOverrides) == 0 && !cmd.ReplaceACPConfigOverrides && cmd.Model == "" {
		return nil, nil, nil
	}
	merged := seedACPConfigOverrides(cmd, saved, target, switchingProvider)
	explicitModel, err := ApplyACPConfigOverrideMap(merged, cmd.ACPConfigOverrides)
	if err != nil {
		return nil, nil, err
	}
	if cmd.Model != "" {
		merged["model"] = cmd.Model
	}
	return merged, explicitModel, nil
}

func seedACPConfigOverrides(
	cmd Command,
	saved domain.LlmSettingsSnapshotPayload,
	target domain.LlmSettingsSnapshotPayload,
	switchingProvider bool,
) map[string]string {
	var base map[string]string
	switch {
	case cmd.ReplaceACPConfigOverrides:
		return make(map[string]string, len(cmd.ACPConfigOverrides))
	case switchingProvider:
		base = target.ACPConfigOverrides
	default:
		base = saved.ACPConfigOverrides
	}
	if len(base) == 0 {
		return make(map[string]string)
	}
	return maps.Clone(base)
}

// ApplyACPConfigOverrideMap validates and merges ACP peer config overrides into merged.
// When "model" is present in overrides, it returns the trimmed value (empty string means delete).
func ApplyACPConfigOverrideMap(merged, overrides map[string]string) (*string, error) {
	var explicitModel *string
	for rawKey, rawVal := range overrides {
		key, val, err := ParseACPConfigOverrideEntry(rawKey, rawVal)
		if err != nil {
			return nil, err
		}
		if val == "" {
			delete(merged, key)
		} else {
			merged[key] = val
		}
		if key == "model" {
			m := val
			explicitModel = &m
		}
	}
	return explicitModel, nil
}

// ParseACPConfigOverrideEntry trims and validates a single KEY=VALUE ACP override entry.
func ParseACPConfigOverrideEntry(rawKey, rawVal string) (string, string, error) {
	key := strings.TrimSpace(rawKey)
	if key == "" || len(key) > 128 || strings.ContainsRune(key, 0) {
		return "", "", Invalid("acp_config_overrides", apperr.ViolationInvalidFormat, "ACP config override key must be non-empty")
	}
	val := strings.TrimSpace(rawVal)
	if strings.ContainsRune(val, 0) || len(val) > 512 {
		return "", "", Invalid("acp_config_overrides", apperr.ViolationInvalidFormat, "ACP config override value is invalid")
	}
	return key, val, nil
}

// CheckSubagentWorkspaceBinding rejects binding a workspace to a subagent whose parent session
// has no bound workspace, preventing child prompts or questions with no valid reply path.
func CheckSubagentWorkspaceBinding(parentCwd, childCwd *domain.WorkspaceCwd) error {
	parentHasWS := parentCwd != nil && strings.TrimSpace(parentCwd.EnvironmentID) != ""
	childHasWS := childCwd != nil && strings.TrimSpace(childCwd.EnvironmentID) != ""
	if !parentHasWS && childHasWS {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "cannot bind a workspace to a subagent whose parent session has no workspace")
	}
	return nil
}

func resolveConfigWorkspace(
	cmd Command,
	saved domain.LlmSettingsSnapshotPayload,
	target domain.LlmSettingsSnapshotPayload,
) (domain.WorkspaceCwd, bool, error) {
	if target.Protocol != llm.ProtocolACP {
		if cmd.ClearWorkspace || cmd.WorkspaceID != nil || cmd.WorkingDirectory != nil {
			cwd, err := mergeWorkspaceConfig(cmd, saved.Cwd)
			if err != nil {
				return domain.WorkspaceCwd{}, false, err
			}
			return *cwd, true, nil
		}
		return domain.WorkspaceCwd{}, false, nil
	}
	return resolveACPConfigWorkspace(cmd, saved, target)
}

func resolveACPConfigWorkspace(
	cmd Command,
	saved domain.LlmSettingsSnapshotPayload,
	target domain.LlmSettingsSnapshotPayload,
) (domain.WorkspaceCwd, bool, error) {
	if cmd.ClearWorkspace {
		return domain.WorkspaceCwd{}, false, Invalid("clear_workspace", apperr.ViolationConflict, "ACP providers require their bound workspace")
	}
	if target.Cwd == nil || target.Cwd.EnvironmentID == "" {
		return domain.WorkspaceCwd{}, false, Invalid("provider_id", apperr.ViolationInvalidReference, "ACP provider is missing its bound workspace")
	}
	envID := target.Cwd.EnvironmentID
	if err := validateACPWorkspaceMatch(cmd.WorkspaceID, envID); err != nil {
		return domain.WorkspaceCwd{}, false, err
	}
	dir, err := resolveACPWorkingDir(cmd.WorkingDirectory, saved.Cwd, envID)
	if err != nil {
		return domain.WorkspaceCwd{}, false, err
	}
	if saved.Cwd != nil && saved.Cwd.EnvironmentID == envID && saved.Cwd.Path == dir && cmd.WorkspaceID == nil && cmd.WorkingDirectory == nil {
		return domain.WorkspaceCwd{}, false, nil
	}
	return domain.WorkspaceCwd{EnvironmentID: envID, Path: dir}, true, nil
}

func validateACPWorkspaceMatch(workspaceID *string, envID string) error {
	if workspaceID == nil {
		return nil
	}
	wsID, err := workspace.ParseWorkspaceID(*workspaceID)
	if err != nil {
		return Invalid("workspace_id", apperr.ViolationInvalidFormat, "invalid workspace identifier")
	}
	if wsID.String() != envID {
		return Invalid("workspace_id", apperr.ViolationConflict, "workspace does not match the ACP provider's environment")
	}
	return nil
}

func resolveACPWorkingDir(requested *string, savedCwd *domain.WorkspaceCwd, envID string) (string, error) {
	if requested != nil {
		d := *requested
		if len(d) > 4096 {
			return "", Invalid("working_directory", apperr.ViolationMaxLength, "working directory exceeds 4096 bytes")
		}
		if !utf8.ValidString(d) || strings.TrimSpace(d) == "" || strings.ContainsRune(d, 0) {
			return "", Invalid("working_directory", apperr.ViolationInvalidFormat, "expected a nonblank UTF-8 path without NUL")
		}
		return d, nil
	}
	if savedCwd != nil && savedCwd.EnvironmentID == envID && strings.TrimSpace(savedCwd.Path) != "" {
		return savedCwd.Path, nil
	}
	return ".", nil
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

// SettingsAtHeadLocked reads saved settings without revert_clock sandwich checks.
// Callers must hold FOR UPDATE on the session row or execute inside a REPEATABLE READ snapshot.
func SettingsAtHeadLocked(ctx context.Context, st *store.Store, r db.Reader, session domain.Session) (domain.LlmSettingsSnapshotPayload, error) {
	return settingsAtHead(ctx, st, r, session, false)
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
