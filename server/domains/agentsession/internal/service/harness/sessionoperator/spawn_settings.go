package sessionoperator

import (
	"maps"
	"strings"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const maxSpawnTitleRunes = 200

func validateSpawnTitle(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if !utf8.ValidString(trimmed) || strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", turncontrol.Invalid("name", apperr.ViolationInvalidFormat, "session name must be valid single-line UTF-8 without NUL")
	}
	if utf8.RuneCountInString(trimmed) > maxSpawnTitleRunes {
		return "", turncontrol.Invalid("name", apperr.ViolationMaxLength, "session name exceeds 200 characters")
	}
	return trimmed, nil
}

func normalizeSpawnACPOverrides(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return map[string]string{}, nil
	}
	normalized := make(map[string]string, len(raw))
	for rawKey, rawVal := range raw {
		key, val, err := turncontrol.ParseACPConfigOverrideEntry(rawKey, rawVal)
		if err != nil {
			return nil, err
		}
		if _, dup := normalized[key]; dup {
			return nil, turncontrol.Invalid("acp_config_overrides", apperr.ViolationConflict, "duplicate ACP config override key")
		}
		normalized[key] = val
	}
	return normalized, nil
}

func peekNormalizedModelOverride(raw map[string]string) (string, bool, error) {
	normalized, err := normalizeSpawnACPOverrides(raw)
	if err != nil {
		return "", false, err
	}
	val, ok := normalized["model"]
	return val, ok, nil
}

// mergeSpawnACPOverrides resolves ACP peer config overrides with precedence:
// explicit request overrides > parent effective overrides (same ACP provider) > target defaults.
// It always clones maps so parent settings are never mutated.
func mergeSpawnACPOverrides(
	settings *domain.LlmSettingsSnapshotPayload,
	parentSettings *domain.LlmSettingsSnapshotPayload,
	sameProvider bool,
	explicitModel string,
	rawOverrides map[string]string,
) error {
	if settings.Protocol != llm.ProtocolACP {
		if len(rawOverrides) > 0 {
			return turncontrol.Invalid("acp_config_overrides", apperr.ViolationNotAllowed, "acp_config_overrides is only valid for ACP providers")
		}
		settings.ACPConfigOverrides = nil
		return nil
	}
	normalized, err := normalizeSpawnACPOverrides(rawOverrides)
	if err != nil {
		return err
	}
	trimmedExplicit := strings.TrimSpace(explicitModel)
	if trimmedExplicit != explicitModel {
		return turncontrol.Invalid("model", apperr.ViolationInvalidFormat, "model identifier must not start or end with whitespace")
	}
	if overrideModel, hasModel := normalized["model"]; hasModel && explicitModel != "" && overrideModel != explicitModel {
		return turncontrol.Invalid("acp_config_overrides", apperr.ViolationConflict, "model conflicts with acp_config_overrides model entry")
	}
	merged := seedSpawnACPOverrides(settings.ACPConfigOverrides, parentSettings, sameProvider)
	overrideModel, err := turncontrol.ApplyACPConfigOverrideMap(merged, normalized)
	if err != nil {
		return err
	}
	if err = syncSpawnACPModel(settings, merged, explicitModel, overrideModel); err != nil {
		return err
	}
	if len(merged) == 0 {
		settings.ACPConfigOverrides = nil
		return nil
	}
	settings.ACPConfigOverrides = merged
	return nil
}

func syncSpawnACPModel(
	settings *domain.LlmSettingsSnapshotPayload,
	merged map[string]string,
	explicitModel string,
	overrideModel *string,
) error {
	switch {
	case explicitModel != "":
		settings.Model = explicitModel
		merged["model"] = explicitModel
	case overrideModel != nil:
		if _, err := domain.ValidateModelName(*overrideModel, "model"); err != nil {
			return err
		}
		settings.Model = *overrideModel
		if *overrideModel != "" {
			merged["model"] = *overrideModel
		}
	case settings.Model != "":
		merged["model"] = settings.Model
	case merged["model"] != "":
		settings.Model = merged["model"]
	}
	return nil
}

func seedSpawnACPOverrides(
	targetDefaults map[string]string,
	parentSettings *domain.LlmSettingsSnapshotPayload,
	sameProvider bool,
) map[string]string {
	var base map[string]string
	if parentSettings != nil && sameProvider && parentSettings.Protocol == llm.ProtocolACP {
		base = parentSettings.ACPConfigOverrides
	} else {
		base = targetDefaults
	}
	if len(base) == 0 {
		return make(map[string]string)
	}
	return maps.Clone(base)
}

// bindSpawnWorkspace resolves the workspace and directory for both direct-child and root spawns.
// It preserves parentSettings.Cwd.Path when targeting the same environment without an explicit
// working directory override, and avoids carrying an old environment's path across environments.
func bindSpawnWorkspace(
	settings *domain.LlmSettingsSnapshotPayload,
	parentSettings *domain.LlmSettingsSnapshotPayload,
	workspaceID *string,
	workingDir *string,
) (workspace.WorkspaceID, error) {
	if workspaceID != nil {
		return bindExplicitSpawnWorkspace(settings, parentSettings, *workspaceID, workingDir)
	}
	if settings.Protocol == llm.ProtocolACP && settings.Cwd != nil {
		wsID, parseErr := workspace.ParseWorkspaceID(settings.Cwd.EnvironmentID)
		if parseErr != nil {
			return workspace.WorkspaceID{}, turncontrol.Invalid("workspace_id", apperr.ViolationInvalidFormat, "invalid ACP provider workspace identifier")
		}
		dir := resolveSpawnDir(parentSettings, settings.Cwd.EnvironmentID, workingDir, settings.Cwd.Path)
		settings.Cwd = &domain.WorkspaceCwd{EnvironmentID: wsID.String(), Path: dir}
		return wsID, nil
	}
	if parentSettings != nil && parentSettings.Cwd != nil && parentSettings.Cwd.Validate() == nil {
		inherited := *parentSettings.Cwd
		if workingDir != nil {
			inherited.Path = *workingDir
		}
		wsID, parseErr := workspace.ParseWorkspaceID(inherited.EnvironmentID)
		if parseErr != nil {
			return workspace.WorkspaceID{}, turncontrol.Invalid("workspace_id", apperr.ViolationInvalidFormat, "invalid workspace identifier")
		}
		settings.Cwd = &inherited
		return wsID, nil
	}
	if workingDir != nil {
		return workspace.WorkspaceID{}, turncontrol.Invalid("workspace_id", apperr.ViolationRequired, "working_directory requires a workspace")
	}
	return workspace.WorkspaceID{}, nil
}

func bindExplicitSpawnWorkspace(
	settings *domain.LlmSettingsSnapshotPayload,
	parentSettings *domain.LlmSettingsSnapshotPayload,
	rawWS string,
	workingDir *string,
) (workspace.WorkspaceID, error) {
	parsedWS, err := workspace.ParseWorkspaceID(rawWS)
	if err != nil {
		return workspace.WorkspaceID{}, turncontrol.Invalid("workspace_id", apperr.ViolationInvalidFormat, "invalid workspace identifier")
	}
	if settings.Protocol == llm.ProtocolACP && settings.Cwd != nil && settings.Cwd.EnvironmentID != parsedWS.String() {
		return workspace.WorkspaceID{}, turncontrol.Invalid("workspace_id", apperr.ViolationConflict, "workspace does not match the ACP provider's environment")
	}
	dir := resolveSpawnDir(parentSettings, parsedWS.String(), workingDir, ".")
	settings.Cwd = &domain.WorkspaceCwd{EnvironmentID: parsedWS.String(), Path: dir}
	return parsedWS, nil
}

func resolveSpawnDir(
	parentSettings *domain.LlmSettingsSnapshotPayload,
	targetEnvID string,
	explicitDir *string,
	fallback string,
) string {
	if explicitDir != nil {
		return *explicitDir
	}
	if parentSettings != nil &&
		parentSettings.Cwd != nil &&
		parentSettings.Cwd.EnvironmentID == targetEnvID &&
		strings.TrimSpace(parentSettings.Cwd.Path) != "" {
		return parentSettings.Cwd.Path
	}
	if strings.TrimSpace(fallback) != "" {
		return fallback
	}
	return "."
}
