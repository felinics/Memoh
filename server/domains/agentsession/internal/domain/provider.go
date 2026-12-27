package domain

import (
	"bytes"
	"encoding/json/v2"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// DefaultAuthMode returns the canonical default authentication policy for protocol when omitted on CreateProvider.
func DefaultAuthMode(protocol llm.Protocol) llm.AuthMode {
	if protocol == llm.ProtocolACP {
		return llm.AuthModeNone
	}
	return llm.AuthModeAPIKey
}

// NormalizeAndValidateModels validates and clones a provider's 1:N model catalog.
// ACP providers must declare an empty catalog because peer option selection is delegated to the ACP client.
func NormalizeAndValidateModels(protocol llm.Protocol, models []llm.ModelSpec) ([]llm.ModelSpec, error) {
	if protocol == llm.ProtocolACP {
		if len(models) > 0 {
			return nil, apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"ACP providers must not declare a local model catalog",
				"models",
				apperr.ViolationNotAllowed,
				"models must be empty for ACP providers",
			)
		}
		return nil, nil
	}
	// Only an absent catalog permits custom IDs.
	if models == nil {
		return nil, nil
	}
	out := make([]llm.ModelSpec, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, spec := range models {
		norm, err := normalizeOneModelSpec(spec, seen)
		if err != nil {
			return nil, err
		}
		NormalizeModelEffort(protocol, norm.Effort)
		norm.ServiceTiers = normalizeServiceTiers(protocol, norm.ServiceTiers)
		out = append(out, norm)
	}
	return out, nil
}

// NormalizeModelEffort filters a newly decoded or deep-cloned menu in place.
// The caller must own both the menu and its levels.
func NormalizeModelEffort(protocol llm.Protocol, e *llm.ModelEffort) {
	if e == nil {
		return
	}
	levels := e.SupportedLevels[:0]
	for _, advertised := range e.SupportedLevels {
		level := catalogEffortLevel(protocol, advertised)
		if level != "" && !slices.Contains(levels, level) {
			levels = append(levels, level)
		}
	}
	e.SupportedLevels = levels
	e.DefaultLevel = catalogEffortLevel(protocol, e.DefaultLevel)
	if !slices.Contains(levels, e.DefaultLevel) {
		e.DefaultLevel = ""
	}
}

// Collapse levels that produce the same request before deduplicating the menu
// or checking its default. Auto means following the provider's default.
func catalogEffortLevel(protocol llm.Protocol, level llm.ReasoningEffort) llm.ReasoningEffort {
	if level == llm.ReasoningEffortAuto && protocol != llm.ProtocolResponses {
		return ""
	}
	if llm.ValidateReasoning(protocol, level, 0) != nil {
		return ""
	}
	return WireEffortLevel(protocol, level)
}

// WireEffortLevel maps a validated effort to the level sent by the protocol.
func WireEffortLevel(protocol llm.Protocol, level llm.ReasoningEffort) llm.ReasoningEffort {
	if protocol == llm.ProtocolChatCompletions && level == llm.ReasoningEffortMax {
		return llm.ReasoningEffortHigh
	}
	if protocol == llm.ProtocolGeminiInteractions &&
		(level == llm.ReasoningEffortXHigh || level == llm.ReasoningEffortMax) {
		return llm.ReasoningEffortHigh
	}
	return level
}

func normalizeServiceTiers(protocol llm.Protocol, tiers []llm.ServiceTier) []llm.ServiceTier {
	if protocol != llm.ProtocolResponses {
		return nil
	}
	out := tiers[:0]
	for _, tier := range tiers {
		if tier.IsExplicit() && !slices.Contains(out, tier) {
			out = append(out, tier)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeOneModelSpec(spec llm.ModelSpec, seen map[string]struct{}) (llm.ModelSpec, error) {
	id, err := ValidateModelName(spec.ID, "models.id")
	if err != nil {
		return llm.ModelSpec{}, err
	}
	if id == "" {
		return llm.ModelSpec{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"model id is required",
			"models.id",
			apperr.ViolationRequired,
			"model id must not be empty",
		)
	}
	if _, dup := seen[id]; dup {
		return llm.ModelSpec{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"duplicate model id in provider catalog",
			"models.id",
			apperr.ViolationNotAllowed,
			"model ids must be unique within a provider",
		)
	}
	seen[id] = struct{}{}

	displayName, err := validateOptionalDisplayName(spec.DisplayName, "models.display_name")
	if err != nil {
		return llm.ModelSpec{}, err
	}
	if err := validateModelLimits(spec.ContextWindow, spec.MaxOutputTokens); err != nil {
		return llm.ModelSpec{}, err
	}
	spec.ID, spec.DisplayName = id, displayName
	return CloneModelSpec(spec), nil
}

// ReconcileModelChoices clears retired choices without selecting a replacement
// or touching the model recorded in an existing conversation.
func ReconcileModelChoices(cfg llm.ProtocolConfig, models []llm.ModelSpec) llm.ProtocolConfig {
	return mapModelChoices(cfg, func(model, summary string) (string, string) {
		if !summaryModelAvailable(cfg.Protocol(), models, summary) {
			summary = ""
		}
		return retainedModelID(models, model), summary
	})
}

// ClearInheritedModelChoices drops unchanged selections when a connection changes.
// A newly selected default may still match the previous summary model, or vice versa.
func ClearInheritedModelChoices(cfg llm.ProtocolConfig, before ResolvedEndpoint) llm.ProtocolConfig {
	return mapModelChoices(cfg, func(model, summary string) (string, string) {
		if model == before.DefaultModel {
			model = ""
		}
		if summary == before.CompactionStrategy.SummaryModel {
			summary = ""
		}
		return model, summary
	})
}

func mapModelChoices(cfg llm.ProtocolConfig, update func(string, string) (string, string)) llm.ProtocolConfig {
	reconcile := func(id *string, strategy **llm.CompactionStrategy) {
		if *strategy == nil {
			*id, _ = update(*id, "")
			return
		}
		next := **strategy
		*id, next.SummaryModel = update(*id, next.SummaryModel)
		*strategy = &next
	}
	switch c := cfg.(type) {
	case llm.ResponsesConfig:
		reconcile(&c.DefaultModel, &c.CompactionStrategy)
		return c
	case llm.DeepSeekResponsesConfig:
		reconcile(&c.DefaultModel, &c.CompactionStrategy)
		return c
	case llm.ChatCompletionsConfig:
		reconcile(&c.DefaultModel, &c.CompactionStrategy)
		return c
	case llm.MessagesConfig:
		reconcile(&c.DefaultModel, &c.CompactionStrategy)
		return c
	case llm.GeminiInteractionsConfig:
		reconcile(&c.DefaultModel, &c.CompactionStrategy)
		return c
	default:
		return cfg
	}
}

func retainedModelID(models []llm.ModelSpec, id string) string {
	if id != "" && slices.ContainsFunc(models, func(m llm.ModelSpec) bool { return m.ID == id }) {
		return id
	}
	return ""
}

// An implicit summary uses the active model's reasoning selection. A dedicated
// DeepSeek model must be able to run without borrowing that selection.
func summaryModelAvailable(protocol llm.Protocol, models []llm.ModelSpec, id string) bool {
	if id == "" {
		return true
	}
	i := slices.IndexFunc(models, func(m llm.ModelSpec) bool { return m.ID == id })
	if i < 0 {
		return false
	}
	if protocol != llm.ProtocolDeepSeekResponses {
		return true
	}
	_, err := models[i].ResolveDeepSeekEffort("")
	return err == nil
}

// CloneModelSpec isolates catalog constraints from both resolvers and profile readers.
func CloneModelSpec(spec llm.ModelSpec) llm.ModelSpec {
	spec.ContextWindow = cloneOptionalInt64(spec.ContextWindow)
	spec.MaxOutputTokens = cloneOptionalInt64(spec.MaxOutputTokens)
	spec.SupportsTools = cloneOptionalBool(spec.SupportsTools)
	spec.SupportsReasoning = cloneOptionalBool(spec.SupportsReasoning)
	spec.SupportsVision = cloneOptionalBool(spec.SupportsVision)
	spec.ServiceTiers = slices.Clone(spec.ServiceTiers)
	if spec.Effort != nil {
		effort := *spec.Effort
		effort.SupportedLevels = slices.Clone(effort.SupportedLevels)
		spec.Effort = &effort
	}
	return spec
}

func validateOptionalDisplayName(raw, field string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid "+field, field, apperr.ViolationInvalidFormat, errMsgInvalidInputFmt)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if utf8.RuneCountInString(trimmed) > maxDisplayNameLen {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, field+" exceeds maximum length", field, apperr.ViolationMaxLength, "must be at most 120 characters")
	}
	return trimmed, nil
}

func validateModelLimits(ctxWindow, maxOut *int64) error {
	if ctxWindow != nil && *ctxWindow <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "context_window must be positive", "models.context_window", apperr.ViolationMinValue, "must be > 0")
	}
	if maxOut != nil && *maxOut <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must be positive", "models.max_output_tokens", apperr.ViolationMinValue, "must be > 0")
	}
	if ctxWindow != nil && maxOut != nil && *maxOut > *ctxWindow {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must not exceed context_window", "models.max_output_tokens", apperr.ViolationMaxValue, "must be <= context_window")
	}
	return nil
}

// MarshalModels preserves the difference between no catalog and an empty one.
func MarshalModels(models []llm.ModelSpec) ([]byte, error) {
	if models == nil {
		return []byte("null"), nil
	}
	raw, err := json.Marshal(models)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to encode provider models")
	}
	return raw, nil
}

// UnmarshalModels strictly decodes persisted models_json bytes into a ModelSpec slice.
func UnmarshalModels(raw []byte) ([]llm.ModelSpec, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var out []llm.ModelSpec
	if err := json.Unmarshal(trimmed, &out, json.RejectUnknownMembers(true)); err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored provider models")
	}
	return out, nil
}

// ValidateProviderAggregate checks the complete provider state before persistence.
func ValidateProviderAggregate(
	cfg llm.ProtocolConfig,
	models []llm.ModelSpec,
	authMode llm.AuthMode,
	hasSecret bool,
	enabled bool,
) error {
	val, ok := llm.CanonicalProtocolConfig(cfg)
	if !ok {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "protocol_config is required", "protocol_config", apperr.ViolationRequired, "protocol_config is required")
	}
	if !authMode.Valid() {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid auth_mode", "auth_mode", apperr.ViolationInvalidEnum, "auth_mode must be api_key, none, or oauth")
	}
	if authMode == llm.AuthModeOAuth {
		return apperr.New(apperr.KindPrecondition, llm.CodeAuthUnsupported, "OAuth provider authentication is not yet supported")
	}
	if val.Protocol() == llm.ProtocolACP {
		return validateACPAggregate(models, authMode, hasSecret)
	}
	ep, err := ResolveEndpoint(val)
	if err != nil {
		return err
	}
	return ep.ValidateHTTPAggregate(models, authMode, hasSecret, enabled)
}

func validateACPAggregate(models []llm.ModelSpec, authMode llm.AuthMode, hasSecret bool) error {
	if authMode != llm.AuthModeNone {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "ACP providers must use auth_mode=none", "auth_mode", apperr.ViolationNotAllowed, "ACP authentication is managed on the bound device")
	}
	if hasSecret {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "ACP providers cannot store an API key", "api_key", apperr.ViolationNotAllowed, "remove api_key for ACP providers")
	}
	if len(models) > 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "ACP providers must not declare a local model catalog", "models", apperr.ViolationNotAllowed, "models must be empty for ACP providers")
	}
	return nil
}

// ValidateHTTPAggregate checks the catalog and credentials against the endpoint used for dispatch.
func (ep ResolvedEndpoint) ValidateHTTPAggregate(
	models []llm.ModelSpec,
	authMode llm.AuthMode,
	hasSecret bool,
	enabled bool,
) error {
	if err := ep.validateModelChoices(models); err != nil {
		return err
	}
	switch authMode {
	case llm.AuthModeAPIKey:
		if enabled && !hasSecret {
			return apperr.New(
				apperr.KindPrecondition,
				llm.CodeMissingSecret,
				"enabled api_key provider requires an API key",
			)
		}
		return nil
	case llm.AuthModeNone:
		if hasSecret {
			return apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"auth_mode=none cannot store an API key",
				"clear_secret",
				apperr.ViolationNotAllowed,
				"clear stored secret explicitly when switching to auth_mode=none",
			)
		}
		if !ep.IsCustomBaseURL {
			return apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"auth_mode=none requires a custom non-default base_url",
				"base_url",
				apperr.ViolationRequired,
				"default protocol endpoints require authentication",
			)
		}
		return nil
	default:
		return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid auth_mode", "auth_mode", apperr.ViolationInvalidEnum, "unsupported auth_mode")
	}
}

func (ep ResolvedEndpoint) validateModelChoices(models []llm.ModelSpec) error {
	if models != nil && retainedModelID(models, ep.DefaultModel) != ep.DefaultModel {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "default_model must exist in provider model catalog",
			"default_model", apperr.ViolationNotAllowed, "default_model must match one of the configured models")
	}
	if models == nil && ep.Protocol != llm.ProtocolDeepSeekResponses {
		return nil
	}
	if summaryModelAvailable(ep.Protocol, models, ep.CompactionStrategy.SummaryModel) {
		return nil
	}
	const field = "compaction_strategy.summary_model"
	if ep.Protocol == llm.ProtocolDeepSeekResponses {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "DeepSeek summary model requires a valid default reasoning level",
			field, apperr.ViolationNotAllowed, "choose a catalog model with a supported default level or omit summary_model")
	}
	return apperr.FieldError(llm.CodeProviderInvalidInput, field+" must exist in provider model catalog",
		field, apperr.ViolationNotAllowed, field+" must match one of the configured models")
}

// ListModels projects one saved connection, including disabled providers for management.
func ListModels(p llm.Provider) (llm.ModelCatalog, error) {
	cfg, _ := llm.CanonicalProtocolConfig(p.Config)
	if acp, ok := cfg.(llm.ACPConfig); ok {
		result := llm.ACPModelCatalog{DefaultModel: acp.DefaultConfigOverrides["model"]}
		for i := range acp.CachedConfigOptions {
			if acp.CachedConfigOptions[i].ID == "model" {
				result.ModelOption = &acp.CachedConfigOptions[i]
				break
			}
		}
		return result, nil
	}
	ep, err := ResolveEndpoint(cfg)
	if err != nil {
		return nil, err
	}
	return ep.ListModels(p.Models), nil
}

// ListModels derives the HTTP selection view from the same facts used at dispatch.
func (ep ResolvedEndpoint) ListModels(models []llm.ModelSpec) llm.HTTPModelCatalog {
	return llm.HTTPModelCatalog{DefaultModel: ep.DefaultModel, Models: models}
}

// ResolveEffectiveModel selects the exact ID and its capabilities together.
// Only an omitted ID may use the default. Catalog order never implies a preference.
func ResolveEffectiveModel(reqModel string, catalog llm.HTTPModelCatalog) (llm.ModelSpec, error) {
	model, err := ValidateModelName(reqModel, "model")
	if err != nil {
		return llm.ModelSpec{}, err
	}
	if model == "" {
		model, err = ValidateModelName(catalog.DefaultModel, "model")
		if err != nil {
			return llm.ModelSpec{}, err
		}
	}
	if model == "" {
		return llm.ModelSpec{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"model is required when provider has no default_model",
			"model",
			apperr.ViolationRequired,
			"model is required",
		)
	}
	if catalog.Models == nil {
		return llm.ModelSpec{ID: model}, nil
	}
	for _, spec := range catalog.Models {
		if spec.ID == model {
			return spec, nil
		}
	}
	return llm.ModelSpec{}, apperr.FieldError(
		llm.CodeProviderInvalidInput,
		"model is not in provider model catalog",
		"model",
		apperr.ViolationNotAllowed,
		"model must match an entry in provider models",
	)
}

func cloneOptionalInt64(v *int64) *int64 {
	if v == nil {
		return nil
	}
	return new(*v)
}

func cloneOptionalBool(v *bool) *bool {
	if v == nil {
		return nil
	}
	return new(*v)
}
