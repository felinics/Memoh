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
	maxModelOverrideClearFields  = 12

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
	fieldOverrideSetPrefix       = "model_settings.model_overrides.set"
	fieldOverrideSetDisplayName  = "model_settings.model_overrides.set.display_name"
	fieldOverrideSetEffortLevels = "model_settings.model_overrides.set.effort_levels"
	fieldOverrideSetDefault      = "model_settings.model_overrides.set.default_effort"
	fieldOverrideSetServiceTiers = "model_settings.model_overrides.set.service_tiers"
	fieldOverrideClear           = "model_settings.model_overrides.clear"
	fieldOverrideMember          = "model_settings.model_overrides.member"
)

const (
	fieldStateInherited fieldOverrideState = iota
	fieldStateSet
	fieldStateCleared
)

type fieldOverrideState uint8

type overrideRuleKey struct {
	pattern string
	literal bool
}

type projectedModelState struct {
	spec          llm.ModelSpec
	provenance    map[string]llm.ModelFieldSource
	cleared       map[llm.ModelOverrideClearField]bool
	disabled      bool
	levelsState   fieldOverrideState
	levelsVal     []llm.ReasoningEffort
	defaultState  fieldOverrideState
	defaultVal    llm.ReasoningEffort
	effortTouched bool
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
	rows := catalog.WithExtras()
	if rows == nil {
		return nil, nil
	}
	if settings == nil || len(settings.ModelOverrides) == 0 {
		return NormalizeAndValidateModels(protocol, rows)
	}
	out := make([]llm.ModelSpec, 0, len(rows))
	for _, row := range rows {
		st := newProjectedModelState(row, nil)
		if err := st.applyRules(protocol, settings.ModelOverrides); err != nil {
			return nil, err
		}
		if !st.disabled {
			out = append(out, st.spec)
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
	seen := make(map[overrideRuleKey]struct{}, len(rules))
	for _, rule := range rules {
		if err := validateOneModelOverrideRule(protocol, rule, seen); err != nil {
			return err
		}
	}
	return nil
}

func validateOneModelOverrideRule(protocol llm.Protocol, rule llm.ModelOverrideRule, seen map[overrideRuleKey]struct{}) error {
	if err := validateStrictModelToken(rule.Pattern, fieldOverridePattern, maxModelOverridePatternLen); err != nil {
		return err
	}
	key := overrideRuleKey{pattern: rule.Pattern, literal: rule.Literal}
	if _, dup := seen[key]; dup {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate model override pattern", fieldOverridePattern, apperr.ViolationDuplicate, "model_overrides patterns must be unique")
	}
	seen[key] = struct{}{}
	if err := validateRuleMemberAction(rule); err != nil {
		return err
	}
	if err := validateRuleLegacySetConflicts(rule); err != nil {
		return err
	}
	if !ruleHasAction(rule) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "model override rule must specify at least one action", fieldModelOverrides, apperr.ViolationRequired, "specify at least one override field, clear entry, or member action")
	}
	if err := validateOverrideLimits(rule.ContextWindow, rule.MaxOutputTokens); err != nil {
		return err
	}
	if err := validateOverrideEffort(protocol, rule.Effort); err != nil {
		return err
	}
	if err := validateOverrideServiceTiersField(protocol, rule.ServiceTiers, fieldOverrideServiceTiers); err != nil {
		return err
	}
	if err := validateOverrideSet(protocol, rule); err != nil {
		return err
	}
	return validateOverrideClear(protocol, rule)
}

func validateRuleMemberAction(rule llm.ModelOverrideRule) error {
	if !rule.Member.Valid() {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid model member action", fieldOverrideMember, apperr.ViolationInvalidEnum, "member action must be empty or disable")
	}
	if rule.Member == llm.ModelMemberActionDisable && !isExactRuleSelector(rule) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "disable action requires an exact model selector", fieldOverrideMember, apperr.ViolationNotAllowed, "disable is only allowed when literal is true or pattern contains no wildcard '*'")
	}
	return nil
}

func isExactRuleSelector(rule llm.ModelOverrideRule) bool {
	return rule.Literal || !strings.ContainsRune(rule.Pattern, '*')
}

func ruleHasAction(rule llm.ModelOverrideRule) bool {
	return rule.ContextWindow != nil ||
		rule.MaxOutputTokens != nil ||
		rule.Effort != nil ||
		len(rule.ServiceTiers) > 0 ||
		overrideSetHasField(rule.Set) ||
		len(rule.Clear) > 0 ||
		rule.Member != llm.ModelMemberActionNone
}

func overrideSetHasField(set *llm.ModelOverrideSet) bool {
	if set == nil {
		return false
	}
	return set.ContextWindow != nil ||
		set.InputTokenLimit != nil ||
		set.MaxOutputTokens != nil ||
		set.EffectiveContextWindowPercent != nil ||
		set.AutoCompactionTokenLimit != nil ||
		set.DisplayName != nil ||
		set.SupportsTools != nil ||
		set.SupportsReasoning != nil ||
		set.SupportsVision != nil ||
		set.EffortLevels != nil ||
		set.DefaultEffort != nil ||
		set.ServiceTiers != nil
}

func validateRuleLegacySetConflicts(rule llm.ModelOverrideRule) error {
	if rule.Set == nil {
		return nil
	}
	conflict := (rule.ContextWindow != nil && rule.Set.ContextWindow != nil) ||
		(rule.MaxOutputTokens != nil && rule.Set.MaxOutputTokens != nil) ||
		(len(rule.ServiceTiers) > 0 && rule.Set.ServiceTiers != nil) ||
		(rule.Effort != nil && len(rule.Effort.SupportedLevels) > 0 && rule.Set.EffortLevels != nil) ||
		(rule.Effort != nil && rule.Effort.DefaultLevel != "" && rule.Set.DefaultEffort != nil)
	if conflict {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "model override rule specifies the same field in both legacy and set forms", fieldOverrideSetPrefix, apperr.ViolationConflict, "specify each field once per rule")
	}
	return nil
}

func validateOverrideSet(protocol llm.Protocol, rule llm.ModelOverrideRule) error {
	set := rule.Set
	if set == nil {
		return nil
	}
	if err := validateTokenLimits(fieldOverrideSetPrefix, set.ContextWindow, set.InputTokenLimit, set.MaxOutputTokens); err != nil {
		return err
	}
	if err := validateCompactionLimits(fieldOverrideSetPrefix, set.EffectiveContextWindowPercent, set.AutoCompactionTokenLimit); err != nil {
		return err
	}
	if err := validateRuleCrossLimitBounds(rule); err != nil {
		return err
	}
	if err := validateOverrideSetDisplayName(set.DisplayName); err != nil {
		return err
	}
	if err := validateOverrideSetEffort(protocol, rule); err != nil {
		return err
	}
	return validateOverrideSetServiceTiers(protocol, set.ServiceTiers)
}

func validateRuleCrossLimitBounds(rule llm.ModelOverrideRule) error {
	ctx := rule.ContextWindow
	if ctx == nil && rule.Set != nil {
		ctx = rule.Set.ContextWindow
	}
	if ctx == nil {
		return nil
	}
	if rule.Set != nil && rule.Set.InputTokenLimit != nil && *rule.Set.InputTokenLimit > *ctx {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "input_token_limit must not exceed context_window", fieldOverrideSetPrefix+".input_token_limit", apperr.ViolationMaxValue, "must be <= context_window")
	}
	maxOut := rule.MaxOutputTokens
	field := fieldOverrideMaxOutputTokens
	if maxOut == nil && rule.Set != nil {
		maxOut = rule.Set.MaxOutputTokens
		field = fieldOverrideSetPrefix + ".max_output_tokens"
	}
	if maxOut != nil && *maxOut > *ctx {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must not exceed context_window", field, apperr.ViolationMaxValue, "must be <= context_window")
	}
	return nil
}

func validateOverrideSetDisplayName(raw *string) error {
	if raw == nil {
		return nil
	}
	name, err := validateOptionalDisplayName(*raw, fieldOverrideSetDisplayName)
	if err != nil {
		return err
	}
	if name == "" {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "display_name must not be empty", fieldOverrideSetDisplayName, apperr.ViolationRequired, "use clear display_name to remove display_name")
	}
	return nil
}

func validateOverrideSetEffort(protocol llm.Protocol, rule llm.ModelOverrideRule) error {
	set := rule.Set
	if set.EffortLevels == nil && set.DefaultEffort == nil {
		return nil
	}
	if protocol == llm.ProtocolMessages {
		field := fieldOverrideSetEffortLevels
		if set.EffortLevels == nil {
			field = fieldOverrideSetDefault
		}
		return apperr.FieldError(llm.CodeProviderInvalidInput, "Anthropic Messages does not support reasoning effort overrides", field, apperr.ViolationNotAllowed, "omit effort overrides for Anthropic Messages providers")
	}
	var canonLevels []llm.ReasoningEffort
	hasExplicitLevels := false
	if set.EffortLevels != nil {
		hasExplicitLevels = true
		var err error
		canonLevels, err = validateOverrideEffortLevelsField(protocol, *set.EffortLevels, fieldOverrideSetEffortLevels)
		if err != nil {
			return err
		}
	} else if rule.Effort != nil && len(rule.Effort.SupportedLevels) > 0 {
		hasExplicitLevels = true
		var err error
		canonLevels, err = validateOverrideEffortLevelsField(protocol, rule.Effort.SupportedLevels, fieldOverrideEffortLevels)
		if err != nil {
			return err
		}
	}
	return validateOverrideSetDefaultEffort(protocol, rule, hasExplicitLevels, canonLevels)
}

func validateOverrideSetDefaultEffort(
	protocol llm.Protocol,
	rule llm.ModelOverrideRule,
	hasExplicitLevels bool,
	canonLevels []llm.ReasoningEffort,
) error {
	var rawDefault llm.ReasoningEffort
	field := fieldOverrideSetDefault
	switch {
	case rule.Set.DefaultEffort != nil:
		rawDefault = *rule.Set.DefaultEffort
		if rawDefault == "" {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "default_effort must not be empty", field, apperr.ViolationRequired, "use clear default_effort to remove default_effort")
		}
	case rule.Effort != nil && rule.Effort.DefaultLevel != "":
		rawDefault = rule.Effort.DefaultLevel
		field = fieldOverrideEffortDefault
	default:
		return nil
	}
	canonDefault := catalogEffortLevel(protocol, rawDefault)
	if canonDefault == "" {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid effort default_level for protocol", field, apperr.ViolationInvalidEnum, "choose a reasoning effort supported by this protocol")
	}
	if hasExplicitLevels && !slices.Contains(canonLevels, canonDefault) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "effort default_level must be included in supported_levels", field, apperr.ViolationNotAllowed, "default_level must match one of supported_levels")
	}
	return nil
}

func validateOverrideSetServiceTiers(protocol llm.Protocol, tiers *[]llm.ServiceTier) error {
	if tiers == nil {
		return nil
	}
	if protocol != llm.ProtocolResponses {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "service_tiers override is only supported for OpenAI Responses", fieldOverrideSetServiceTiers, apperr.ViolationNotAllowed, "omit service_tiers for non-Responses providers")
	}
	if len(*tiers) == 0 {
		return nil
	}
	return validateOverrideServiceTiersField(protocol, *tiers, fieldOverrideSetServiceTiers)
}

func validateOverrideClear(protocol llm.Protocol, rule llm.ModelOverrideRule) error {
	if len(rule.Clear) == 0 {
		return nil
	}
	if len(rule.Clear) > maxModelOverrideClearFields {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "too many clear fields", fieldOverrideClear, apperr.ViolationMaxItems, "at most 12 clear fields are allowed")
	}
	seen := make(map[llm.ModelOverrideClearField]struct{}, len(rule.Clear))
	for _, f := range rule.Clear {
		if err := validateOneClearField(protocol, rule, f, seen); err != nil {
			return err
		}
	}
	return nil
}

func validateOneClearField(
	protocol llm.Protocol,
	rule llm.ModelOverrideRule,
	f llm.ModelOverrideClearField,
	seen map[llm.ModelOverrideClearField]struct{},
) error {
	if !f.Valid() {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid clear field", fieldOverrideClear, apperr.ViolationInvalidEnum, "choose a supported model metadata field to clear")
	}
	if _, dup := seen[f]; dup {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate clear field", fieldOverrideClear, apperr.ViolationDuplicate, "clear fields must be unique within a rule")
	}
	seen[f] = struct{}{}
	if protocol == llm.ProtocolMessages && (f == llm.ModelOverrideClearEffortLevels || f == llm.ModelOverrideClearDefaultEffort) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "Anthropic Messages does not support reasoning effort overrides", fieldOverrideClear, apperr.ViolationNotAllowed, "omit effort fields for Anthropic Messages providers")
	}
	if protocol != llm.ProtocolResponses && f == llm.ModelOverrideClearServiceTiers {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "service_tiers override is only supported for OpenAI Responses", fieldOverrideClear, apperr.ViolationNotAllowed, "omit service_tiers for non-Responses providers")
	}
	if ruleSetsField(rule, f) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "model override rule cannot both set and clear the same field", fieldOverrideClear, apperr.ViolationConflict, "remove the conflicting set or clear entry")
	}
	return nil
}

func ruleSetsField(rule llm.ModelOverrideRule, f llm.ModelOverrideClearField) bool {
	return ruleSetsLegacyField(rule, f) || overrideSetSetsField(rule.Set, f)
}

func ruleSetsLegacyField(rule llm.ModelOverrideRule, f llm.ModelOverrideClearField) bool {
	switch f {
	case llm.ModelOverrideClearContextWindow:
		return rule.ContextWindow != nil
	case llm.ModelOverrideClearMaxOutputTokens:
		return rule.MaxOutputTokens != nil
	case llm.ModelOverrideClearEffortLevels:
		return rule.Effort != nil && len(rule.Effort.SupportedLevels) > 0
	case llm.ModelOverrideClearDefaultEffort:
		return rule.Effort != nil && rule.Effort.DefaultLevel != ""
	case llm.ModelOverrideClearServiceTiers:
		return len(rule.ServiceTiers) > 0
	default:
		return false
	}
}

func overrideSetSetsField(set *llm.ModelOverrideSet, f llm.ModelOverrideClearField) bool {
	if set == nil {
		return false
	}
	switch f {
	case llm.ModelOverrideClearContextWindow:
		return set.ContextWindow != nil
	case llm.ModelOverrideClearInputTokenLimit:
		return set.InputTokenLimit != nil
	case llm.ModelOverrideClearMaxOutputTokens:
		return set.MaxOutputTokens != nil
	case llm.ModelOverrideClearEffectiveContextWindowPercent:
		return set.EffectiveContextWindowPercent != nil
	case llm.ModelOverrideClearAutoCompactionTokenLimit:
		return set.AutoCompactionTokenLimit != nil
	case llm.ModelOverrideClearDisplayName:
		return set.DisplayName != nil
	case llm.ModelOverrideClearSupportsTools:
		return set.SupportsTools != nil
	case llm.ModelOverrideClearSupportsReasoning:
		return set.SupportsReasoning != nil
	case llm.ModelOverrideClearSupportsVision:
		return set.SupportsVision != nil
	case llm.ModelOverrideClearEffortLevels:
		return set.EffortLevels != nil
	case llm.ModelOverrideClearDefaultEffort:
		return set.DefaultEffort != nil
	case llm.ModelOverrideClearServiceTiers:
		return set.ServiceTiers != nil
	default:
		return false
	}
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
	return validateOverrideEffortLevelsField(protocol, levels, fieldOverrideEffortLevels)
}

func validateOverrideEffortLevelsField(protocol llm.Protocol, levels []llm.ReasoningEffort, field string) ([]llm.ReasoningEffort, error) {
	if len(levels) > maxModelOverrideEffortLevels {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "too many supported_levels", field, apperr.ViolationMaxItems, "at most 8 reasoning effort levels are allowed")
	}
	if len(levels) == 0 {
		return nil, nil
	}
	canon := make([]llm.ReasoningEffort, 0, len(levels))
	for _, raw := range levels {
		level := catalogEffortLevel(protocol, raw)
		if level == "" {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid reasoning effort level for protocol", field, apperr.ViolationInvalidEnum, "choose reasoning effort levels supported by this protocol")
		}
		if slices.Contains(canon, level) {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate reasoning effort level", field, apperr.ViolationDuplicate, "supported_levels must be unique for this protocol")
		}
		canon = append(canon, level)
	}
	return canon, nil
}

func validateOverrideServiceTiersField(protocol llm.Protocol, tiers []llm.ServiceTier, field string) error {
	if len(tiers) == 0 {
		return nil
	}
	if protocol != llm.ProtocolResponses {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "service_tiers override is only supported for OpenAI Responses", field, apperr.ViolationNotAllowed, "omit service_tiers for non-Responses providers")
	}
	if len(tiers) > maxModelOverrideServiceTiers {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "too many service_tiers", field, apperr.ViolationMaxItems, "at most 3 explicit service tiers are allowed")
	}
	seen := make([]llm.ServiceTier, 0, len(tiers))
	for _, tier := range tiers {
		if !tier.IsExplicit() {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid service tier", field, apperr.ViolationInvalidEnum, "service_tiers must contain only priority, flex, or ultrafast")
		}
		if slices.Contains(seen, tier) {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "duplicate service tier", field, apperr.ViolationDuplicate, "service_tiers must be unique")
		}
		seen = append(seen, tier)
	}
	return nil
}

func newProjectedModelState(spec llm.ModelSpec, provenance map[string]llm.ModelFieldSource) projectedModelState {
	if provenance == nil {
		provenance = make(map[string]llm.ModelFieldSource)
	}
	return projectedModelState{
		spec:       spec.Clone(),
		provenance: provenance,
		cleared:    make(map[llm.ModelOverrideClearField]bool),
	}
}

func (st *projectedModelState) applyRules(protocol llm.Protocol, rules []llm.ModelOverrideRule) error {
	modelID := strings.TrimSpace(st.spec.ID)
	for _, rule := range rules {
		if !ruleMatchesModel(rule, modelID) {
			continue
		}
		st.applyOneRule(rule)
	}
	if !st.effortTouched {
		return nil
	}
	return st.finalizeEffort(protocol)
}

func (st *projectedModelState) applyOneRule(rule llm.ModelOverrideRule) {
	if rule.Member == llm.ModelMemberActionDisable {
		st.disabled = true
	}
	st.applyLegacyRuleFields(rule)
	st.applyOverrideSetFields(rule.Set)
	for _, clearField := range rule.Clear {
		st.applyClearField(clearField)
	}
}

func (st *projectedModelState) applyLegacyRuleFields(rule llm.ModelOverrideRule) {
	if rule.ContextWindow != nil {
		st.spec.ContextWindow = cloneOptionalInt64(rule.ContextWindow)
		st.markOverride(llm.ModelOverrideClearContextWindow)
	}
	if rule.MaxOutputTokens != nil {
		st.spec.MaxOutputTokens = cloneOptionalInt64(rule.MaxOutputTokens)
		st.markOverride(llm.ModelOverrideClearMaxOutputTokens)
	}
	if len(rule.ServiceTiers) > 0 {
		st.spec.ServiceTiers = slices.Clone(rule.ServiceTiers)
		st.markOverride(llm.ModelOverrideClearServiceTiers)
	}
	if rule.Effort == nil {
		return
	}
	if len(rule.Effort.SupportedLevels) > 0 {
		st.setEffortLevels(rule.Effort.SupportedLevels)
	}
	if rule.Effort.DefaultLevel != "" {
		st.setDefaultEffort(rule.Effort.DefaultLevel)
	}
}

func (st *projectedModelState) applyOverrideSetFields(set *llm.ModelOverrideSet) {
	if set == nil {
		return
	}
	st.applyOverrideSetLimits(set)
	st.applyOverrideSetMetadata(set)
	if set.EffortLevels != nil {
		st.setEffortLevels(*set.EffortLevels)
	}
	if set.DefaultEffort != nil {
		st.setDefaultEffort(*set.DefaultEffort)
	}
	if set.ServiceTiers != nil {
		if len(*set.ServiceTiers) == 0 {
			st.spec.ServiceTiers = nil
		} else {
			st.spec.ServiceTiers = slices.Clone(*set.ServiceTiers)
		}
		st.markOverride(llm.ModelOverrideClearServiceTiers)
	}
}

func (st *projectedModelState) applyOverrideSetLimits(set *llm.ModelOverrideSet) {
	if set.ContextWindow != nil {
		st.spec.ContextWindow = cloneOptionalInt64(set.ContextWindow)
		st.markOverride(llm.ModelOverrideClearContextWindow)
	}
	if set.InputTokenLimit != nil {
		st.spec.InputTokenLimit = cloneOptionalInt64(set.InputTokenLimit)
		st.markOverride(llm.ModelOverrideClearInputTokenLimit)
	}
	if set.MaxOutputTokens != nil {
		st.spec.MaxOutputTokens = cloneOptionalInt64(set.MaxOutputTokens)
		st.markOverride(llm.ModelOverrideClearMaxOutputTokens)
	}
	if set.EffectiveContextWindowPercent != nil {
		st.spec.EffectiveContextWindowPercent = new(*set.EffectiveContextWindowPercent)
		st.markOverride(llm.ModelOverrideClearEffectiveContextWindowPercent)
	}
	if set.AutoCompactionTokenLimit != nil {
		st.spec.AutoCompactionTokenLimit = cloneOptionalInt64(set.AutoCompactionTokenLimit)
		st.markOverride(llm.ModelOverrideClearAutoCompactionTokenLimit)
	}
}

func (st *projectedModelState) applyOverrideSetMetadata(set *llm.ModelOverrideSet) {
	if set.DisplayName != nil {
		st.spec.DisplayName = strings.TrimSpace(*set.DisplayName)
		st.markOverride(llm.ModelOverrideClearDisplayName)
	}
	if set.SupportsTools != nil {
		st.spec.SupportsTools = cloneOptionalBool(set.SupportsTools)
		st.markOverride(llm.ModelOverrideClearSupportsTools)
	}
	if set.SupportsReasoning != nil {
		st.spec.SupportsReasoning = cloneOptionalBool(set.SupportsReasoning)
		st.markOverride(llm.ModelOverrideClearSupportsReasoning)
	}
	if set.SupportsVision != nil {
		st.spec.SupportsVision = cloneOptionalBool(set.SupportsVision)
		st.markOverride(llm.ModelOverrideClearSupportsVision)
	}
}

func (st *projectedModelState) applyClearField(f llm.ModelOverrideClearField) {
	st.cleared[f] = true
	st.provenance[string(f)] = llm.ModelFieldSourceCleared
	switch f {
	case llm.ModelOverrideClearContextWindow:
		st.spec.ContextWindow = nil
	case llm.ModelOverrideClearInputTokenLimit:
		st.spec.InputTokenLimit = nil
	case llm.ModelOverrideClearMaxOutputTokens:
		st.spec.MaxOutputTokens = nil
	case llm.ModelOverrideClearEffectiveContextWindowPercent:
		st.spec.EffectiveContextWindowPercent = nil
	case llm.ModelOverrideClearAutoCompactionTokenLimit:
		st.spec.AutoCompactionTokenLimit = nil
	case llm.ModelOverrideClearDisplayName:
		st.spec.DisplayName = ""
	case llm.ModelOverrideClearSupportsTools:
		st.spec.SupportsTools = nil
	case llm.ModelOverrideClearSupportsReasoning:
		st.spec.SupportsReasoning = nil
	case llm.ModelOverrideClearSupportsVision:
		st.spec.SupportsVision = nil
	case llm.ModelOverrideClearEffortLevels:
		st.levelsState, st.levelsVal, st.effortTouched = fieldStateCleared, nil, true
	case llm.ModelOverrideClearDefaultEffort:
		st.defaultState, st.defaultVal, st.effortTouched = fieldStateCleared, "", true
	case llm.ModelOverrideClearServiceTiers:
		st.spec.ServiceTiers = nil
	}
}

func (st *projectedModelState) markOverride(f llm.ModelOverrideClearField) {
	delete(st.cleared, f)
	st.provenance[string(f)] = llm.ModelFieldSourceOverride
}

func (st *projectedModelState) setEffortLevels(levels []llm.ReasoningEffort) {
	st.levelsState = fieldStateSet
	if len(levels) == 0 {
		st.levelsVal = []llm.ReasoningEffort{}
	} else {
		st.levelsVal = slices.Clone(levels)
	}
	st.effortTouched = true
	delete(st.cleared, llm.ModelOverrideClearEffortLevels)
}

func (st *projectedModelState) setDefaultEffort(level llm.ReasoningEffort) {
	st.defaultState = fieldStateSet
	st.defaultVal = level
	st.effortTouched = true
	delete(st.cleared, llm.ModelOverrideClearDefaultEffort)
}

func (st *projectedModelState) finalizeEffort(protocol llm.Protocol) error {
	if err := st.resolveEffortMatrix(protocol); err != nil {
		return err
	}
	if st.spec.SupportsReasoning == nil &&
		!st.cleared[llm.ModelOverrideClearSupportsReasoning] &&
		(st.levelsState == fieldStateSet || st.defaultState == fieldStateSet) &&
		st.spec.Effort != nil && len(st.spec.Effort.SupportedLevels) > 0 {
		st.spec.SupportsReasoning = new(true)
		st.provenance[string(llm.ModelOverrideClearSupportsReasoning)] = llm.ModelFieldSourceBuiltin
	}
	return nil
}

func (st *projectedModelState) resolveEffortMatrix(protocol llm.Protocol) error {
	switch st.levelsState {
	case fieldStateSet:
		return st.resolveSetLevelsEffort(protocol)
	case fieldStateCleared:
		if st.defaultState == fieldStateSet {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "effort default_level is not in supported_levels", fieldOverrideEffortDefault, apperr.ViolationNotAllowed, "default_level cannot be set when effort_levels is cleared")
		}
		st.spec.Effort = nil
		st.provenance[string(llm.ModelOverrideClearEffortLevels)] = llm.ModelFieldSourceCleared
		if st.defaultState == fieldStateCleared {
			st.provenance[string(llm.ModelOverrideClearDefaultEffort)] = llm.ModelFieldSourceCleared
		} else {
			delete(st.provenance, string(llm.ModelOverrideClearDefaultEffort))
		}
		return nil
	default:
		return st.resolveInheritedLevelsEffort(protocol)
	}
}

func (st *projectedModelState) resolveSetLevelsEffort(protocol llm.Protocol) error {
	levels := slices.Clone(st.levelsVal)
	st.provenance[string(llm.ModelOverrideClearEffortLevels)] = llm.ModelFieldSourceOverride
	switch st.defaultState {
	case fieldStateSet:
		if !effortListContains(protocol, levels, st.defaultVal) {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "effort default_level is not in supported_levels", fieldOverrideEffortDefault, apperr.ViolationNotAllowed, "default_level must match one of the model supported_levels")
		}
		st.spec.Effort = &llm.ModelEffort{SupportedLevels: levels, DefaultLevel: st.defaultVal}
		st.provenance[string(llm.ModelOverrideClearDefaultEffort)] = llm.ModelFieldSourceOverride
		return nil
	case fieldStateCleared:
		st.spec.Effort = &llm.ModelEffort{SupportedLevels: levels}
		st.provenance[string(llm.ModelOverrideClearDefaultEffort)] = llm.ModelFieldSourceCleared
		return nil
	default:
		var inheritedDefault llm.ReasoningEffort
		if len(levels) > 0 && st.spec.Effort != nil && st.spec.Effort.DefaultLevel != "" &&
			effortListContains(protocol, levels, st.spec.Effort.DefaultLevel) {
			inheritedDefault = st.spec.Effort.DefaultLevel
		} else {
			delete(st.provenance, string(llm.ModelOverrideClearDefaultEffort))
		}
		st.spec.Effort = &llm.ModelEffort{SupportedLevels: levels, DefaultLevel: inheritedDefault}
		return nil
	}
}

func (st *projectedModelState) resolveInheritedLevelsEffort(protocol llm.Protocol) error {
	switch st.defaultState {
	case fieldStateCleared:
		if st.spec.Effort != nil {
			st.spec.Effort = &llm.ModelEffort{SupportedLevels: slices.Clone(st.spec.Effort.SupportedLevels)}
		}
		st.provenance[string(llm.ModelOverrideClearDefaultEffort)] = llm.ModelFieldSourceCleared
		return nil
	case fieldStateSet:
		if st.spec.Effort == nil || st.spec.Effort.SupportedLevels == nil {
			st.spec.Effort = &llm.ModelEffort{
				SupportedLevels: []llm.ReasoningEffort{st.defaultVal},
				DefaultLevel:    st.defaultVal,
			}
			st.provenance[string(llm.ModelOverrideClearEffortLevels)] = llm.ModelFieldSourceOverride
			st.provenance[string(llm.ModelOverrideClearDefaultEffort)] = llm.ModelFieldSourceOverride
			return nil
		}
		if !effortListContains(protocol, st.spec.Effort.SupportedLevels, st.defaultVal) {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "effort default_level is not in supported_levels", fieldOverrideEffortDefault, apperr.ViolationNotAllowed, "default_level must match one of the model supported_levels")
		}
		st.spec.Effort = &llm.ModelEffort{
			SupportedLevels: slices.Clone(st.spec.Effort.SupportedLevels),
			DefaultLevel:    st.defaultVal,
		}
		st.provenance[string(llm.ModelOverrideClearDefaultEffort)] = llm.ModelFieldSourceOverride
		return nil
	default:
		return nil
	}
}

func ruleMatchesModel(rule llm.ModelOverrideRule, modelID string) bool {
	if rule.Literal {
		return modelID == rule.Pattern
	}
	return matchesModelPattern(rule.Pattern, modelID)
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
