package domain_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestValidateModelSettingsProtocolsAndNil(t *testing.T) {
	t.Parallel()

	for _, proto := range []llm.Protocol{
		llm.ProtocolResponses,
		llm.ProtocolDeepSeekResponses,
		llm.ProtocolChatCompletions,
		llm.ProtocolMessages,
		llm.ProtocolGeminiInteractions,
		llm.ProtocolACP,
		llm.Protocol("unknown"),
	} {
		if err := domain.ValidateModelSettings(proto, nil); err != nil {
			t.Fatalf("protocol=%q with nil settings failed: %v", proto, err)
		}
	}

	if err := domain.ValidateModelSettings(llm.Protocol("unknown"), &llm.ModelSettings{}); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("unknown protocol with empty non-nil settings = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	if err := domain.ValidateModelSettings(llm.ProtocolACP, &llm.ModelSettings{}); err != nil {
		t.Fatalf("ACP with empty settings must allow clear: %v", err)
	}
	for _, bad := range []*llm.ModelSettings{
		{ExtraModelIDs: []string{"m1"}},
		{ModelOverrides: []llm.ModelOverrideRule{{Pattern: "*", ContextWindow: new(int64(128000))}}},
	} {
		err := domain.ValidateModelSettings(llm.ProtocolACP, bad)
		if !isErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("ACP non-empty settings = %v, want %s", err, llm.CodeProviderInvalidInput)
		}
		apperrtest.RequireViolation(t, err, "model_settings", apperr.ViolationNotAllowed)
	}
}

func TestValidateModelSettingsExtraIDsAndBounds(t *testing.T) {
	t.Parallel()

	valid := &llm.ModelSettings{
		ExtraModelIDs: []string{"custom-a", "vendor/model-b", "VENDOR/MODEL-B", strings.Repeat("m", 128)},
	}
	for _, proto := range []llm.Protocol{
		llm.ProtocolResponses,
		llm.ProtocolDeepSeekResponses,
		llm.ProtocolChatCompletions,
		llm.ProtocolMessages,
	} {
		if err := domain.ValidateModelSettings(proto, valid); err != nil {
			t.Fatalf("valid extra_model_ids rejected on %q: %v", proto, err)
		}
	}

	badCommon := []struct {
		name      string
		ids       []string
		violation string
	}{
		{"empty", []string{""}, apperr.ViolationRequired},
		{"blank", []string{"   "}, apperr.ViolationRequired},
		{"leading space", []string{" gpt-5"}, apperr.ViolationInvalidFormat},
		{"trailing space", []string{"gpt-5 "}, apperr.ViolationInvalidFormat},
		{"control char", []string{"gpt-5\n"}, apperr.ViolationInvalidCharacters},
		{"nul char", []string{"gpt\x005"}, apperr.ViolationInvalidCharacters},
		{"invalid utf8", []string{"gpt-\xff"}, apperr.ViolationInvalidCharacters},
		{"too long", []string{strings.Repeat("a", 129)}, apperr.ViolationMaxLength},
		{"wildcard", []string{"gpt-*"}, apperr.ViolationInvalidFormat},
		{"duplicate", []string{"dup", "dup"}, apperr.ViolationDuplicate},
	}
	for _, tc := range badCommon {
		err := domain.ValidateModelSettings(llm.ProtocolResponses, &llm.ModelSettings{ExtraModelIDs: tc.ids})
		if !isErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("%s: got %v, want %s", tc.name, err, llm.CodeProviderInvalidInput)
		}
		apperrtest.RequireViolation(t, err, "model_settings.extra_model_ids", tc.violation)
	}

	tooManyIDs := make([]string, 129)
	for i := range tooManyIDs {
		tooManyIDs[i] = fmt.Sprintf("m-%d", i)
	}
	err := domain.ValidateModelSettings(llm.ProtocolResponses, &llm.ModelSettings{ExtraModelIDs: tooManyIDs})
	apperrtest.RequireViolation(t, err, "model_settings.extra_model_ids", apperr.ViolationMaxItems)

	if err := domain.ValidateModelSettings(llm.ProtocolGeminiInteractions, &llm.ModelSettings{ExtraModelIDs: []string{"gemini-2.5-flash"}}); err != nil {
		t.Fatalf("valid Gemini extra ID rejected: %v", err)
	}
	for _, bad := range []string{"models/gemini-2.5-flash", "google/gemini-2.5-flash", "gemini 2.5"} {
		gErr := domain.ValidateModelSettings(llm.ProtocolGeminiInteractions, &llm.ModelSettings{ExtraModelIDs: []string{bad}})
		apperrtest.RequireViolation(t, gErr, "model_settings.extra_model_ids", apperr.ViolationInvalidFormat)
	}
}

func TestValidateModelSettingsOverrideRules(t *testing.T) {
	t.Parallel()

	tooManyRules := make([]llm.ModelOverrideRule, 129)
	for i := range tooManyRules {
		tooManyRules[i] = llm.ModelOverrideRule{Pattern: fmt.Sprintf("p-%d", i), ContextWindow: new(int64(1024))}
	}
	apperrtest.RequireViolation(
		t,
		domain.ValidateModelSettings(llm.ProtocolResponses, &llm.ModelSettings{ModelOverrides: tooManyRules}),
		"model_settings.model_overrides",
		apperr.ViolationMaxItems,
	)

	cases := []struct {
		name      string
		protocol  llm.Protocol
		rules     []llm.ModelOverrideRule
		field     string
		violation string
	}{
		{
			name:      "blank pattern",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "  ", ContextWindow: new(int64(1024))}},
			field:     "model_settings.model_overrides.pattern",
			violation: apperr.ViolationRequired,
		},
		{
			name:      "padded pattern",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: " gpt-*", ContextWindow: new(int64(1024))}},
			field:     "model_settings.model_overrides.pattern",
			violation: apperr.ViolationInvalidFormat,
		},
		{
			name:      "pattern too long",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: strings.Repeat("a", 129), ContextWindow: new(int64(1024))}},
			field:     "model_settings.model_overrides.pattern",
			violation: apperr.ViolationMaxLength,
		},
		{
			name:      "control char pattern",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "gpt-\t*", ContextWindow: new(int64(1024))}},
			field:     "model_settings.model_overrides.pattern",
			violation: apperr.ViolationInvalidCharacters,
		},
		{
			name:      "duplicate pattern",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "gpt-*", ContextWindow: new(int64(1024))}, {Pattern: "gpt-*", MaxOutputTokens: new(int64(512))}},
			field:     "model_settings.model_overrides.pattern",
			violation: apperr.ViolationDuplicate,
		},
		{
			name:      "empty rule",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*"}},
			field:     "model_settings.model_overrides",
			violation: apperr.ViolationRequired,
		},
		{
			name:      "non-positive context window",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", ContextWindow: new(int64(0))}},
			field:     "model_settings.model_overrides.context_window",
			violation: apperr.ViolationMinValue,
		},
		{
			name:      "non-positive max output",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", MaxOutputTokens: new(int64(-1))}},
			field:     "model_settings.model_overrides.max_output_tokens",
			violation: apperr.ViolationMinValue,
		},
		{
			name:      "max output exceeds context window",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", ContextWindow: new(int64(4096)), MaxOutputTokens: new(int64(8192))}},
			field:     "model_settings.model_overrides.max_output_tokens",
			violation: apperr.ViolationMaxValue,
		},
		{
			name:      "service tiers on deepseek",
			protocol:  llm.ProtocolDeepSeekResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", ServiceTiers: []llm.ServiceTier{llm.ServiceTierPriority}}},
			field:     "model_settings.model_overrides.service_tiers",
			violation: apperr.ViolationNotAllowed,
		},
		{
			name:      "service tiers on chat completions",
			protocol:  llm.ProtocolChatCompletions,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", ServiceTiers: []llm.ServiceTier{llm.ServiceTierFlex}}},
			field:     "model_settings.model_overrides.service_tiers",
			violation: apperr.ViolationNotAllowed,
		},
		{
			name:      "default service tier rejected",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", ServiceTiers: []llm.ServiceTier{llm.ServiceTierDefault}}},
			field:     "model_settings.model_overrides.service_tiers",
			violation: apperr.ViolationInvalidEnum,
		},
		{
			name:      "duplicate service tier",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", ServiceTiers: []llm.ServiceTier{llm.ServiceTierPriority, llm.ServiceTierPriority}}},
			field:     "model_settings.model_overrides.service_tiers",
			violation: apperr.ViolationDuplicate,
		},
		{
			name:      "too many service tiers",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", ServiceTiers: []llm.ServiceTier{llm.ServiceTierPriority, llm.ServiceTierFlex, llm.ServiceTierUltrafast, llm.ServiceTierPriority}}},
			field:     "model_settings.model_overrides.service_tiers",
			violation: apperr.ViolationMaxItems,
		},
		{
			name:      "effort on messages",
			protocol:  llm.ProtocolMessages,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{DefaultLevel: llm.ReasoningEffortHigh}}},
			field:     "model_settings.model_overrides.effort",
			violation: apperr.ViolationNotAllowed,
		},
		{
			name:      "empty effort override",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{}}},
			field:     "model_settings.model_overrides.effort",
			violation: apperr.ViolationRequired,
		},
		{
			name:      "default outside rule supported levels",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow}, DefaultLevel: llm.ReasoningEffortHigh}}},
			field:     "model_settings.model_overrides.effort.default_level",
			violation: apperr.ViolationNotAllowed,
		},
		{
			name:      "auto rejected on deepseek",
			protocol:  llm.ProtocolDeepSeekResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{DefaultLevel: llm.ReasoningEffortAuto}}},
			field:     "model_settings.model_overrides.effort.default_level",
			violation: apperr.ViolationInvalidEnum,
		},
		{
			name:      "none rejected on deepseek",
			protocol:  llm.ProtocolDeepSeekResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortNone}}}},
			field:     "model_settings.model_overrides.effort.supported_levels",
			violation: apperr.ViolationInvalidEnum,
		},
		{
			name:      "auto rejected on chat completions",
			protocol:  llm.ProtocolChatCompletions,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortAuto}}}},
			field:     "model_settings.model_overrides.effort.supported_levels",
			violation: apperr.ViolationInvalidEnum,
		},
		{
			name:      "collapsed duplicate high and max on chat completions",
			protocol:  llm.ProtocolChatCompletions,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortHigh, llm.ReasoningEffortMax}}}},
			field:     "model_settings.model_overrides.effort.supported_levels",
			violation: apperr.ViolationDuplicate,
		},
		{
			name:      "collapsed duplicate xhigh and max on gemini",
			protocol:  llm.ProtocolGeminiInteractions,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortXHigh, llm.ReasoningEffortMax}}}},
			field:     "model_settings.model_overrides.effort.supported_levels",
			violation: apperr.ViolationDuplicate,
		},
		{
			name:      "none rejected on gemini",
			protocol:  llm.ProtocolGeminiInteractions,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{DefaultLevel: llm.ReasoningEffortNone}}},
			field:     "model_settings.model_overrides.effort.default_level",
			violation: apperr.ViolationInvalidEnum,
		},
		{
			name:      "too many supported levels",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "*", Effort: &llm.ModelEffort{SupportedLevels: make([]llm.ReasoningEffort, 9)}}},
			field:     "model_settings.model_overrides.effort.supported_levels",
			violation: apperr.ViolationMaxItems,
		},
	}
	for _, tc := range cases {
		err := domain.ValidateModelSettings(tc.protocol, &llm.ModelSettings{ModelOverrides: tc.rules})
		if !isErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("%s: got %v, want %s", tc.name, err, llm.CodeProviderInvalidInput)
		}
		apperrtest.RequireViolation(t, err, tc.field, tc.violation)
	}

	// Case-sensitive distinct patterns and canonical effort match are valid.
	valid := &llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "GPT-*", ContextWindow: new(int64(256000))},
			{Pattern: "gpt-*", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMax}, DefaultLevel: llm.ReasoningEffortHigh}},
		},
	}
	if err := domain.ValidateModelSettings(llm.ProtocolChatCompletions, valid); err != nil {
		t.Fatalf("valid canonical chat completions rule rejected: %v", err)
	}
}

func TestApplyModelSettingsOrderGlobbingAndImmutability(t *testing.T) {
	t.Parallel()

	// nil catalog stays nil when no extra models are added, even with rules present.
	nilOut, err := domain.ApplyModelSettings(llm.ProtocolResponses, nil, &llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{{Pattern: "*", ContextWindow: new(int64(100000))}},
	})
	if err != nil || nilOut != nil {
		t.Fatalf("nil catalog with rules only = (%v, %v), want (nil, nil)", nilOut, err)
	}

	// Empty catalog stays non-nil empty when no extras are configured.
	emptyOut, err := domain.ApplyModelSettings(llm.ProtocolResponses, []llm.ModelSpec{}, &llm.ModelSettings{})
	if err != nil || emptyOut == nil || len(emptyOut) != 0 {
		t.Fatalf("empty catalog = (%#v, %v), want non-nil empty slice", emptyOut, err)
	}

	// nil catalog with extra_model_ids becomes an authoritative list containing those extras.
	fromNil, err := domain.ApplyModelSettings(llm.ProtocolResponses, nil, &llm.ModelSettings{
		ExtraModelIDs: []string{"vendor/custom-1"},
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "vendor/*", ContextWindow: new(int64(200000)), ServiceTiers: []llm.ServiceTier{llm.ServiceTierPriority}},
		},
	})
	if err != nil || len(fromNil) != 1 || fromNil[0].ID != "vendor/custom-1" || fromNil[0].ContextWindow == nil || *fromNil[0].ContextWindow != 200000 {
		t.Fatalf("nil catalog with extra_model_ids = (%+v, %v)", fromNil, err)
	}

	origWindow := int64(128000)
	origMaxOut := int64(8192)
	ruleWindowA := int64(256000)
	ruleWindowB := int64(512000)
	ruleMaxOut := int64(32768)
	base := []llm.ModelSpec{
		{
			ID:              "openai/gpt-6-sol",
			DisplayName:     "GPT-6 Sol",
			ContextWindow:   &origWindow,
			MaxOutputTokens: &origMaxOut,
			ServiceTiers:    []llm.ServiceTier{llm.ServiceTierFlex},
		},
		{
			ID:            "openai/GPT-6-sol",
			ContextWindow: new(int64(64000)),
		},
	}
	settings := &llm.ModelSettings{
		ExtraModelIDs: []string{"openai/gpt-6-sol", "relay/extra-1", "relay/extra-2"},
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "*", ContextWindow: &ruleWindowA, MaxOutputTokens: &ruleMaxOut, ServiceTiers: []llm.ServiceTier{llm.ServiceTierPriority}},
			{Pattern: "openai/gpt-*", ContextWindow: &ruleWindowB},
			{Pattern: "openai/gpt-6-sol", ServiceTiers: []llm.ServiceTier{llm.ServiceTierFlex, llm.ServiceTierUltrafast}},
			{Pattern: "relay/extra-*", ContextWindow: new(int64(192000))},
			{Pattern: "gpt-6-sol", ContextWindow: new(int64(1))}, // Must not match prefixed ID.
		},
	}

	got, err := domain.ApplyModelSettings(llm.ProtocolResponses, base, settings)
	if err != nil {
		t.Fatalf("ApplyModelSettings: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len(got) = %d, want 4: %+v", len(got), got)
	}
	if got[0].ID != "openai/gpt-6-sol" || got[0].DisplayName != "GPT-6 Sol" ||
		*got[0].ContextWindow != 512000 || *got[0].MaxOutputTokens != 32768 ||
		!slices.Equal(got[0].ServiceTiers, []llm.ServiceTier{llm.ServiceTierFlex, llm.ServiceTierUltrafast}) {
		t.Fatalf("unexpected got[0]: %+v", got[0])
	}
	// Case-sensitive glob: uppercase GPT does not match lowercase openai/gpt-*.
	if got[1].ID != "openai/GPT-6-sol" || *got[1].ContextWindow != 256000 || *got[1].MaxOutputTokens != 32768 ||
		!slices.Equal(got[1].ServiceTiers, []llm.ServiceTier{llm.ServiceTierPriority}) {
		t.Fatalf("unexpected got[1]: %+v", got[1])
	}
	if got[2].ID != "relay/extra-1" || got[2].DisplayName != "" || *got[2].ContextWindow != 192000 ||
		got[3].ID != "relay/extra-2" || *got[3].ContextWindow != 192000 {
		t.Fatalf("unexpected extra entries: %+v, %+v", got[2], got[3])
	}

	// Mutating outputs must not affect caller inputs or settings.
	*got[0].ContextWindow = 999
	*got[0].MaxOutputTokens = 111
	got[0].ServiceTiers[0] = llm.ServiceTierDefault
	if origWindow != 128000 || origMaxOut != 8192 || ruleWindowA != 256000 || ruleWindowB != 512000 || ruleMaxOut != 32768 {
		t.Fatalf("caller scalar inputs mutated")
	}
	if settings.ModelOverrides[2].ServiceTiers[0] != llm.ServiceTierFlex {
		t.Fatalf("settings ServiceTiers mutated: %+v", settings.ModelOverrides[2].ServiceTiers)
	}
	if base[0].ServiceTiers[0] != llm.ServiceTierFlex {
		t.Fatalf("base ServiceTiers mutated: %+v", base[0].ServiceTiers)
	}
}

func TestApplyModelSettingsEffortCombinations(t *testing.T) {
	t.Parallel()

	// Missing reasoning metadata allows manual default-only config (seeds single supported level)
	// and fills SupportsReasoning when previously nil.
	dsModels := []llm.ModelSpec{{ID: "custom-ds"}}
	dsOut, err := domain.ApplyModelSettings(llm.ProtocolDeepSeekResponses, dsModels, &llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "custom-ds", Effort: &llm.ModelEffort{DefaultLevel: llm.ReasoningEffortHigh}},
		},
	})
	if err != nil {
		t.Fatalf("manual default-only effort on missing DeepSeek metadata failed: %v", err)
	}
	if dsOut[0].SupportsReasoning == nil || !*dsOut[0].SupportsReasoning ||
		dsOut[0].Effort == nil || dsOut[0].Effort.DefaultLevel != llm.ReasoningEffortHigh ||
		!slices.Equal(dsOut[0].Effort.SupportedLevels, []llm.ReasoningEffort{llm.ReasoningEffortHigh}) {
		t.Fatalf("unexpected DeepSeek effort result: %+v", dsOut[0])
	}

	// Setting default in an earlier rule and supported_levels in a later rule merges per field before validation.
	merged, err := domain.ApplyModelSettings(llm.ProtocolResponses, []llm.ModelSpec{{
		ID: "gpt-6",
		Effort: &llm.ModelEffort{
			SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium},
			DefaultLevel:    llm.ReasoningEffortLow,
		},
	}}, &llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "*", Effort: &llm.ModelEffort{DefaultLevel: llm.ReasoningEffortHigh}},
			{Pattern: "gpt-6", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}}},
		},
	})
	if err != nil {
		t.Fatalf("per-field effort merge failed: %v", err)
	}
	if merged[0].Effort == nil || merged[0].Effort.DefaultLevel != llm.ReasoningEffortHigh ||
		!slices.Equal(merged[0].Effort.SupportedLevels, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}) {
		t.Fatalf("unexpected merged effort: %+v", merged[0].Effort)
	}

	// Setting supported_levels alone keeps a compatible inherited default and drops an incompatible one.
	narrowed, err := domain.ApplyModelSettings(llm.ProtocolResponses, []llm.ModelSpec{
		{ID: "keep", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh}, DefaultLevel: llm.ReasoningEffortHigh}},
		{ID: "drop", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium}, DefaultLevel: llm.ReasoningEffortMedium}},
	}, &llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "*", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}}},
		},
	})
	if err != nil {
		t.Fatalf("levels-only override failed: %v", err)
	}
	if narrowed[0].Effort.DefaultLevel != llm.ReasoningEffortHigh || narrowed[1].Effort.DefaultLevel != "" {
		t.Fatalf("unexpected defaults after narrowing: keep=%+v drop=%+v", narrowed[0].Effort, narrowed[1].Effort)
	}

	// Cross-rule incompatible supported_levels and default_level must fail instead of dropping default_level.
	for _, rules := range [][]llm.ModelOverrideRule{
		{
			{Pattern: "*", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium}}},
			{Pattern: "m", Effort: &llm.ModelEffort{DefaultLevel: llm.ReasoningEffortHigh}},
		},
		{
			{Pattern: "*", Effort: &llm.ModelEffort{DefaultLevel: llm.ReasoningEffortHigh}},
			{Pattern: "m", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium}}},
		},
	} {
		_, crossErr := domain.ApplyModelSettings(llm.ProtocolResponses, []llm.ModelSpec{{ID: "m"}}, &llm.ModelSettings{ModelOverrides: rules})
		apperrtest.RequireViolation(t, crossErr, "model_settings.model_overrides.effort.default_level", apperr.ViolationNotAllowed)
	}

	// Default-only override outside an explicit supported_levels list (or explicit empty list) fails.
	for _, spec := range []llm.ModelSpec{
		{ID: "m", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium}, DefaultLevel: llm.ReasoningEffortLow}},
		{ID: "m", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{}}},
	} {
		_, specErr := domain.ApplyModelSettings(llm.ProtocolResponses, []llm.ModelSpec{spec}, &llm.ModelSettings{
			ModelOverrides: []llm.ModelOverrideRule{
				{Pattern: "m", Effort: &llm.ModelEffort{DefaultLevel: llm.ReasoningEffortHigh}},
			},
		})
		apperrtest.RequireViolation(t, specErr, "model_settings.model_overrides.effort.default_level", apperr.ViolationNotAllowed)
	}

	// Explicit SupportsReasoning=false is preserved so session checks are never downgraded.
	noReason, err := domain.ApplyModelSettings(llm.ProtocolResponses, []llm.ModelSpec{{
		ID:                "non-reasoner",
		SupportsReasoning: new(false),
	}}, &llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "non-reasoner", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}, DefaultLevel: llm.ReasoningEffortHigh}},
		},
	})
	if err != nil {
		t.Fatalf("applying effort on supports_reasoning=false failed: %v", err)
	}
	if noReason[0].SupportsReasoning == nil || *noReason[0].SupportsReasoning {
		t.Fatalf("supports_reasoning=false must not be flipped to true: %+v", noReason[0])
	}

	// Merged context_window / max_output_tokens violation is rejected by NormalizeAndValidateModels.
	_, err = domain.ApplyModelSettings(llm.ProtocolResponses, []llm.ModelSpec{{
		ID:              "tight",
		ContextWindow:   new(int64(128000)),
		MaxOutputTokens: new(int64(16384)),
	}}, &llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "tight", ContextWindow: new(int64(4096))},
		},
	})
	apperrtest.RequireViolation(t, err, "models.max_output_tokens", apperr.ViolationMaxValue)

	// Canonicalization on Chat Completions collapses max to high cleanly.
	chatOut, err := domain.ApplyModelSettings(llm.ProtocolChatCompletions, []llm.ModelSpec{{ID: "chat-m"}}, &llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "chat-m", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMax}, DefaultLevel: llm.ReasoningEffortHigh}},
		},
	})
	if err != nil {
		t.Fatalf("chat canonical effort apply failed: %v", err)
	}
	if !slices.Equal(chatOut[0].Effort.SupportedLevels, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}) ||
		chatOut[0].Effort.DefaultLevel != llm.ReasoningEffortHigh {
		t.Fatalf("unexpected canonical chat effort: %+v", chatOut[0].Effort)
	}
}
