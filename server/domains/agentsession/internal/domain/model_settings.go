package domain

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	maxExtraModelIDs             = 128
	maxModelOverrides            = 128
	maxModelOverridePatternLen   = maxTokenLen
	maxModelOverrideEffortLevels = 8
	maxModelOverrideServiceTiers = 3

	fieldProtocol                = "protocol"
	fieldModelSettings           = "model_settings"
	fieldExtraModelIDs           = "model_settings.extra_model_ids"
	fieldModelOverrides          = "model_settings.model_overrides"
	fieldOverridePattern         = "model_settings.model_overrides.pattern"
	fieldOverrideContextWindow   = "model_settings.model_overrides.context_window"
	fieldOverrideMaxOutputTokens = "model_settings.model_overrides.max_output_tokens"
	fieldOverrideEffort          = "model_settings.model_overrides.effort"
	fieldOverrideEffortLevels    = "model_settings.model_overrides.effort.supported_levels"
	fieldOverrideEffortDefault   = "model_settings.model_overrides.effort.default_level"
	fieldOverrideServiceTiers    = "model_settings.model_overrides.service_tiers"
)

type modelOverridePatch struct {
	contextWindow   *int64
	maxOutputTokens *int64
	effortLevels    []llm.ReasoningEffort
	defaultLevel    llm.ReasoningEffort
	serviceTiers    []llm.ServiceTier
	hasEffort       bool
}

// ValidateModelSettings strictly checks provider-level catalog settings against protocol rules.
// A nil settings pointer is valid for every protocol. An empty non-nil value is allowed so callers
// can clear stored settings uniformly, including on ACP providers.
func ValidateModelSettings(protocol llm.Protocol, settings *llm.ModelSettings) error {
	if settings == nil {
		return nil
	}
	if !protocol.Valid() {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "unsupported LLM protocol", fieldProtocol, apperr.ViolationInvalidEnum, "unsupported LLM protocol")
	}
	if protocol == llm.ProtocolACP {
		if len(settings.ExtraModelIDs) > 0 || len(settings.ModelOverrides) > 0 {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "ACP providers must not configure model_settings", fieldModelSettings, apperr.ViolationNotAllowed, "extra_model_ids and model_overrides must be empty for ACP providers")
		}
		return nil
	}
	if err := validateExtraModelIDs(protocol, settings.ExtraModelIDs); err != nil {
		return err
	}
	return validateModelOverrideRules(protocol, settings.ModelOverrides)
}

// ApplyModelSettings validates settings, appends missing extra_model_ids after models,
// applies matching model_overrides per field in order (last match wins), and finishes
// with NormalizeAndValidateModels without mutating any caller-owned inputs.
func ApplyModelSettings(protocol llm.Protocol, models []llm.ModelSpec, settings *llm.ModelSettings) ([]llm.ModelSpec, error) {
	return applyModelSettings(protocol, ProviderCatalog{Base: models, Settings: settings})
}

func applyModelSettings(protocol llm.Protocol, catalog ProviderCatalog) ([]llm.ModelSpec, error) {
	settings := catalog.Settings
	if err := ValidateModelSettings(protocol, settings); err != nil {
		return nil, err
	}
	out := catalog.WithExtras()
	if settings != nil && len(settings.ModelOverrides) > 0 {
		out = slices.Clone(out)
		for i := range out {
			if err := applyModelOverrideRules(protocol, &out[i], settings.ModelOverrides); err != nil {
				return nil, err
			}
		}
	}
	return NormalizeAndValidateModels(protocol, out)
}

func validateExtraModelIDs(protocol llm.Protocol, ids []string) error {
	if len(ids) > maxExtraModelIDs {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "too many extra_model_ids", fieldExtraModelIDs, apperr.ViolationMaxItems, "at most 128 extra model IDs are allowed")
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if err := validateOneExtraModelID(protocol, id, seen); err != nil {
			return err
		}
	}
	return nil
}

func validateOneExtraModelID(protocol llm.Protocol, id string, seen map[string]struct{}) error {
	if err := validateStrictModelToken(id, fieldExtraModelIDs, maxTokenLen); err != nil {
		return err
	}
	if strings.ContainsRune(id, '*') {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "extra model ID must not contain wildcard '*'", fieldExtraModelIDs, apperr.ViolationInvalidFormat, "wildcard '*' is not allowed in extra_model_ids")
	}
	if protocol == llm.ProtocolGeminiInteractions {
		if strings.HasPrefix(id, "models/") || strings.ContainsRune(id, '/') {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "Gemini extra model ID must be a single segment", fieldExtraModelIDs, apperr.ViolationInvalidFormat, "omit 'models/' prefix and '/' separators for Gemini Interactions")
		}
		if strings.ContainsFunc(id, unicode.IsSpace) {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "Gemini extra model ID must not contain whitespace", fieldExtraModelIDs, apperr.ViolationInvalidFormat, "whitespace is not allowed in Gemini extra_model_ids")
		}
	}
	if _, dup := seen[id]; dup {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate extra model ID", fieldExtraModelIDs, apperr.ViolationDuplicate, "extra_model_ids must be unique")
	}
	seen[id] = struct{}{}
	return nil
}

func validateModelOverrideRules(protocol llm.Protocol, rules []llm.ModelOverrideRule) error {
	if len(rules) > maxModelOverrides {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "too many model_overrides rules", fieldModelOverrides, apperr.ViolationMaxItems, "at most 128 model override rules are allowed")
	}
	seen := make(map[string]struct{}, len(rules))
	for _, rule := range rules {
		if err := validateOneModelOverrideRule(protocol, rule, seen); err != nil {
			return err
		}
	}
	return nil
}

func validateOneModelOverrideRule(protocol llm.Protocol, rule llm.ModelOverrideRule, seen map[string]struct{}) error {
	if err := validateStrictModelToken(rule.Pattern, fieldOverridePattern, maxModelOverridePatternLen); err != nil {
		return err
	}
	if _, dup := seen[rule.Pattern]; dup {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate model override pattern", fieldOverridePattern, apperr.ViolationDuplicate, "model_overrides patterns must be unique")
	}
	seen[rule.Pattern] = struct{}{}
	if rule.ContextWindow == nil && rule.MaxOutputTokens == nil && rule.Effort == nil && len(rule.ServiceTiers) == 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "model override rule must specify at least one field", fieldModelOverrides, apperr.ViolationRequired, "set context_window, max_output_tokens, effort, or service_tiers")
	}
	if err := validateOverrideLimits(rule.ContextWindow, rule.MaxOutputTokens); err != nil {
		return err
	}
	if err := validateOverrideEffort(protocol, rule.Effort); err != nil {
		return err
	}
	return validateOverrideServiceTiers(protocol, rule.ServiceTiers)
}

func validateStrictModelToken(raw, field string, maxLen int) error {
	if !utf8.ValidString(raw) || strings.ContainsFunc(raw, unicode.IsControl) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid "+field, field, apperr.ViolationInvalidCharacters, "must be valid UTF-8 without control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return apperr.FieldError(llm.CodeProviderInvalidInput, field+" is required", field, apperr.ViolationRequired, "must not be empty or blank")
	}
	if raw != trimmed {
		return apperr.FieldError(llm.CodeProviderInvalidInput, field+" must not have leading or trailing whitespace", field, apperr.ViolationInvalidFormat, "remove leading or trailing whitespace")
	}
	if len(raw) > maxLen {
		return apperr.FieldError(llm.CodeProviderInvalidInput, field+" exceeds maximum length", field, apperr.ViolationMaxLength, "exceeds maximum allowed length")
	}
	return nil
}

func validateOverrideLimits(contextWindow, maxOutputTokens *int64) error {
	if contextWindow != nil && *contextWindow <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "context_window must be positive", fieldOverrideContextWindow, apperr.ViolationMinValue, "must be > 0")
	}
	if maxOutputTokens != nil && *maxOutputTokens <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must be positive", fieldOverrideMaxOutputTokens, apperr.ViolationMinValue, "must be > 0")
	}
	if contextWindow != nil && maxOutputTokens != nil && *maxOutputTokens > *contextWindow {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must not exceed context_window", fieldOverrideMaxOutputTokens, apperr.ViolationMaxValue, "must be <= context_window")
	}
	return nil
}

func validateOverrideEffort(protocol llm.Protocol, effort *llm.ModelEffort) error {
	if effort == nil {
		return nil
	}
	if protocol == llm.ProtocolMessages {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "Anthropic Messages does not support reasoning effort overrides", fieldOverrideEffort, apperr.ViolationNotAllowed, "omit effort overrides for Anthropic Messages providers")
	}
	if len(effort.SupportedLevels) == 0 && effort.DefaultLevel == "" {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "effort override must specify supported_levels or default_level", fieldOverrideEffort, apperr.ViolationRequired, "set supported_levels, default_level, or both")
	}
	canonLevels, err := validateOverrideEffortLevels(protocol, effort.SupportedLevels)
	if err != nil {
		return err
	}
	if effort.DefaultLevel == "" {
		return nil
	}
	canonDefault := catalogEffortLevel(protocol, effort.DefaultLevel)
	if canonDefault == "" {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid effort default_level for protocol", fieldOverrideEffortDefault, apperr.ViolationInvalidEnum, "choose a reasoning effort supported by this protocol")
	}
	if len(canonLevels) > 0 && !slices.Contains(canonLevels, canonDefault) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "effort default_level must be included in supported_levels", fieldOverrideEffortDefault, apperr.ViolationNotAllowed, "default_level must match one of supported_levels")
	}
	return nil
}

func validateOverrideEffortLevels(protocol llm.Protocol, levels []llm.ReasoningEffort) ([]llm.ReasoningEffort, error) {
	if len(levels) > maxModelOverrideEffortLevels {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "too many supported_levels", fieldOverrideEffortLevels, apperr.ViolationMaxItems, "at most 8 reasoning effort levels are allowed")
	}
	if len(levels) == 0 {
		return nil, nil
	}
	canon := make([]llm.ReasoningEffort, 0, len(levels))
	for _, raw := range levels {
		level := catalogEffortLevel(protocol, raw)
		if level == "" {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid reasoning effort level for protocol", fieldOverrideEffortLevels, apperr.ViolationInvalidEnum, "choose reasoning effort levels supported by this protocol")
		}
		if slices.Contains(canon, level) {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate reasoning effort level", fieldOverrideEffortLevels, apperr.ViolationDuplicate, "supported_levels must be unique for this protocol")
		}
		canon = append(canon, level)
	}
	return canon, nil
}

func validateOverrideServiceTiers(protocol llm.Protocol, tiers []llm.ServiceTier) error {
	if len(tiers) == 0 {
		return nil
	}
	if protocol != llm.ProtocolResponses {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "service_tiers override is only supported for OpenAI Responses", fieldOverrideServiceTiers, apperr.ViolationNotAllowed, "omit service_tiers for non-Responses providers")
	}
	if len(tiers) > maxModelOverrideServiceTiers {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "too many service_tiers", fieldOverrideServiceTiers, apperr.ViolationMaxItems, "at most 3 explicit service tiers are allowed")
	}
	seen := make([]llm.ServiceTier, 0, len(tiers))
	for _, tier := range tiers {
		if !tier.IsExplicit() {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid service tier", fieldOverrideServiceTiers, apperr.ViolationInvalidEnum, "service_tiers must contain only priority, flex, or ultrafast")
		}
		if slices.Contains(seen, tier) {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate service tier", fieldOverrideServiceTiers, apperr.ViolationDuplicate, "service_tiers must be unique")
		}
		seen = append(seen, tier)
	}
	return nil
}

func applyModelOverrideRules(protocol llm.Protocol, spec *llm.ModelSpec, rules []llm.ModelOverrideRule) error {
	modelID := strings.TrimSpace(spec.ID)
	var patch modelOverridePatch
	matched := false
	for _, rule := range rules {
		if !matchesModelPattern(rule.Pattern, modelID) {
			continue
		}
		matched = true
		patch.merge(rule)
	}
	if !matched {
		return nil
	}
	if patch.contextWindow != nil {
		spec.ContextWindow = cloneOptionalInt64(patch.contextWindow)
	}
	if patch.maxOutputTokens != nil {
		spec.MaxOutputTokens = cloneOptionalInt64(patch.maxOutputTokens)
	}
	if len(patch.serviceTiers) > 0 {
		spec.ServiceTiers = slices.Clone(patch.serviceTiers)
	}
	if patch.hasEffort {
		return applyEffortPatch(protocol, spec, patch.effortLevels, patch.defaultLevel)
	}
	return nil
}

func (p *modelOverridePatch) merge(rule llm.ModelOverrideRule) {
	if rule.ContextWindow != nil {
		p.contextWindow = rule.ContextWindow
	}
	if rule.MaxOutputTokens != nil {
		p.maxOutputTokens = rule.MaxOutputTokens
	}
	if len(rule.ServiceTiers) > 0 {
		p.serviceTiers = rule.ServiceTiers
	}
	if rule.Effort == nil {
		return
	}
	p.hasEffort = true
	if len(rule.Effort.SupportedLevels) > 0 {
		p.effortLevels = rule.Effort.SupportedLevels
	}
	if rule.Effort.DefaultLevel != "" {
		p.defaultLevel = rule.Effort.DefaultLevel
	}
}

func applyEffortPatch(protocol llm.Protocol, spec *llm.ModelSpec, levelsOverride []llm.ReasoningEffort, defaultOverride llm.ReasoningEffort) error {
	next, err := resolveMergedEffort(protocol, spec.Effort, levelsOverride, defaultOverride)
	if err != nil {
		return err
	}
	spec.Effort = next
	if spec.SupportsReasoning == nil && next != nil && len(next.SupportedLevels) > 0 {
		spec.SupportsReasoning = new(true)
	}
	return nil
}

func resolveMergedEffort(protocol llm.Protocol, current *llm.ModelEffort, levelsOverride []llm.ReasoningEffort, defaultOverride llm.ReasoningEffort) (*llm.ModelEffort, error) {
	switch {
	case len(levelsOverride) > 0 && defaultOverride != "":
		if !effortListContains(protocol, levelsOverride, defaultOverride) {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "effort default_level is not in supported_levels", fieldOverrideEffortDefault, apperr.ViolationNotAllowed, "default_level must match one of the model supported_levels")
		}
		return &llm.ModelEffort{
			SupportedLevels: slices.Clone(levelsOverride),
			DefaultLevel:    defaultOverride,
		}, nil
	case len(levelsOverride) > 0:
		defaultLevel := llm.ReasoningEffort("")
		if current != nil && current.DefaultLevel != "" {
			if effortListContains(protocol, levelsOverride, current.DefaultLevel) {
				defaultLevel = current.DefaultLevel
			}
		}
		return &llm.ModelEffort{
			SupportedLevels: slices.Clone(levelsOverride),
			DefaultLevel:    defaultLevel,
		}, nil
	case current == nil || current.SupportedLevels == nil:
		return &llm.ModelEffort{
			SupportedLevels: []llm.ReasoningEffort{defaultOverride},
			DefaultLevel:    defaultOverride,
		}, nil
	default:
		if !effortListContains(protocol, current.SupportedLevels, defaultOverride) {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "effort default_level is not in supported_levels", fieldOverrideEffortDefault, apperr.ViolationNotAllowed, "default_level must match one of the model supported_levels")
		}
		return &llm.ModelEffort{
			SupportedLevels: slices.Clone(current.SupportedLevels),
			DefaultLevel:    defaultOverride,
		}, nil
	}
}

func effortListContains(protocol llm.Protocol, levels []llm.ReasoningEffort, target llm.ReasoningEffort) bool {
	canonTarget := catalogEffortLevel(protocol, target)
	if canonTarget == "" {
		return false
	}
	for _, raw := range levels {
		if catalogEffortLevel(protocol, raw) == canonTarget {
			return true
		}
	}
	return false
}

// matchesModelPattern matches modelID against a case-sensitive, full-string anchored
// glob where '*' is the only wildcard and matches any byte sequence, including '/'.
func matchesModelPattern(pattern, modelID string) bool {
	p, s := 0, 0
	starIndex, matchIndex := -1, 0
	for s < len(modelID) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			starIndex = p
			matchIndex = s
			p++
		case p < len(pattern) && pattern[p] == modelID[s]:
			p++
			s++
		case starIndex != -1:
			p = starIndex + 1
			matchIndex++
			s = matchIndex
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}
