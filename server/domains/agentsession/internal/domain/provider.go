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

const (
	minEffectiveContextPercent = 1
	maxEffectiveContextPercent = 100
	// Keep headroom for percentage scaling without int64 overflow.
	maxSafeContextWindow = int64(^uint64(0)>>1) / maxEffectiveContextPercent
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
	if err := validateModelSpecLimits(spec, "models"); err != nil {
		return llm.ModelSpec{}, err
	}
	spec.ID, spec.DisplayName = id, displayName
	return CloneModelSpec(spec), nil
}

// ReconcileModelChoices clears a retired default without choosing a replacement.
func ReconcileModelChoices(cfg llm.ProtocolConfig, models []llm.ModelSpec) llm.ProtocolConfig {
	return mapDefaultModel(cfg, func(model string) string {
		return retainedModelID(models, model)
	})
}

// ClearInheritedModelChoices drops an unchanged default when a connection changes.
func ClearInheritedModelChoices(cfg llm.ProtocolConfig, before ResolvedEndpoint) llm.ProtocolConfig {
	return mapDefaultModel(cfg, func(model string) string {
		if model == before.DefaultModel {
			return ""
		}
		return model
	})
}

func mapDefaultModel(cfg llm.ProtocolConfig, update func(string) string) llm.ProtocolConfig {
	switch c := cfg.(type) {
	case llm.ResponsesConfig:
		c.DefaultModel = update(c.DefaultModel)
		return c
	case llm.DeepSeekResponsesConfig:
		c.DefaultModel = update(c.DefaultModel)
		return c
	case llm.ChatCompletionsConfig:
		c.DefaultModel = update(c.DefaultModel)
		return c
	case llm.MessagesConfig:
		c.DefaultModel = update(c.DefaultModel)
		return c
	case llm.GeminiInteractionsConfig:
		c.DefaultModel = update(c.DefaultModel)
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

// CloneModelSpec isolates catalog constraints from both resolvers and profile readers.
func CloneModelSpec(spec llm.ModelSpec) llm.ModelSpec {
	return spec.Clone()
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

func validateModelSpecLimits(spec llm.ModelSpec, prefix string) error {
	if err := validateTokenLimits(prefix, spec.ContextWindow, spec.InputTokenLimit, spec.MaxOutputTokens); err != nil {
		return err
	}
	return validateCompactionLimits(prefix, spec.EffectiveContextWindowPercent, spec.AutoCompactionTokenLimit)
}

func validateTokenLimits(prefix string, ctxWindow, inputLimit, maxOut *int64) error {
	if ctxWindow != nil && *ctxWindow <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "context_window must be positive", prefix+".context_window", apperr.ViolationMinValue, "must be > 0")
	}
	if inputLimit != nil && *inputLimit <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "input_token_limit must be positive", prefix+".input_token_limit", apperr.ViolationMinValue, "must be > 0")
	}
	if maxOut != nil && *maxOut <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must be positive", prefix+".max_output_tokens", apperr.ViolationMinValue, "must be > 0")
	}
	if ctxWindow != nil && inputLimit != nil && *inputLimit > *ctxWindow {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "input_token_limit must not exceed context_window", prefix+".input_token_limit", apperr.ViolationMaxValue, "must be <= context_window")
	}
	if ctxWindow != nil && maxOut != nil && *maxOut > *ctxWindow {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must not exceed context_window", prefix+".max_output_tokens", apperr.ViolationMaxValue, "must be <= context_window")
	}
	return nil
}

func validateCompactionLimits(prefix string, effectivePercent *int32, autoCompaction *int64) error {
	if effectivePercent != nil && (*effectivePercent < minEffectiveContextPercent || *effectivePercent > maxEffectiveContextPercent) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "effective_context_window_percent must be between 1 and 100", prefix+".effective_context_window_percent", apperr.ViolationOutOfRange, "must be between 1 and 100")
	}
	if autoCompaction != nil && *autoCompaction <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "auto_compaction_token_limit must be positive", prefix+".auto_compaction_token_limit", apperr.ViolationMinValue, "must be > 0")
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
	return nil
}

// ValidateContextWindowEligible allows unknown or any positive context window,
// rejecting only invalid non-positive explicit values.
func ValidateContextWindowEligible(spec llm.ModelSpec) error {
	if spec.ContextWindow != nil && *spec.ContextWindow <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "context_window must be positive",
			"model", apperr.ViolationMinValue, "context_window must be positive when specified")
	}
	if spec.InputTokenLimit != nil && *spec.InputTokenLimit <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "input_token_limit must be positive",
			"model", apperr.ViolationMinValue, "input_token_limit must be positive when specified")
	}
	return nil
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
	catalog := ep.ListModels(p.Models)
	catalog.ModelSettings = p.ModelSettings
	return catalog, nil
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
