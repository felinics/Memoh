package domain_test

import (
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestDecodeProviderCatalogLegacyAndLayeredModes(t *testing.T) {
	t.Parallel()

	legacyCfg := []byte(`{"base_url":"https://gw.example.com/v1","default_model":"m1","model_settings":{"extra_model_ids":["extra-1"],"model_overrides":[{"pattern":"*","context_window":128000}],"extra_model_metadata":[{"id":"extra-1","max_output_tokens":8192}]}}`)

	// Legacy 3-argument call and 6-argument call with "{}" both decode as Legacy=true.
	for _, tc := range []struct {
		name   string
		models []byte
		want   llm.CatalogAdmissionMode
		call   func(models []byte) (domain.ProviderCatalog, error)
	}{
		{
			name:   "3-arg null open",
			models: []byte("null"),
			want:   llm.CatalogAdmissionOpen,
			call: func(m []byte) (domain.ProviderCatalog, error) {
				return domain.DecodeProviderCatalog(llm.ProtocolResponses, legacyCfg, m)
			},
		},
		{
			name:   "6-arg empty catalog",
			models: []byte("[]"),
			want:   llm.CatalogAdmissionEmpty,
			call: func(m []byte) (domain.ProviderCatalog, error) {
				return domain.DecodeProviderCatalog(llm.ProtocolResponses, legacyCfg, m, []byte("{}"), []byte("[]"), []byte("[]"))
			},
		},
		{
			name:   "6-arg restricted catalog",
			models: []byte(`[{"id":"m1","context_window":200000}]`),
			want:   llm.CatalogAdmissionRestricted,
			call: func(m []byte) (domain.ProviderCatalog, error) {
				return domain.DecodeProviderCatalogLayers(llm.ProtocolResponses, legacyCfg, m, nil, nil, nil)
			},
		},
	} {
		cat, err := tc.call(tc.models)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !cat.Legacy || cat.Settings == nil || !slices.Equal(cat.Settings.ExtraModelIDs, []string{"extra-1"}) || len(cat.ExtraMetadata) != 1 {
			t.Fatalf("%s: unexpected legacy catalog: %+v", tc.name, cat)
		}
		proj, err := domain.ProjectCatalog(cat)
		if err != nil {
			t.Fatalf("%s: ProjectCatalog: %v", tc.name, err)
		}
		if proj.ManagementState() != llm.CatalogManagementLegacy || proj.AdmissionMode() != tc.want {
			t.Fatalf("%s: state=%q admission=%q, want legacy/%q", tc.name, proj.ManagementState(), proj.AdmissionMode(), tc.want)
		}
	}

	// Layered version 1 uses independent three columns and ignores residual config_json.model_settings.
	refJSON, err := domain.MarshalCatalogReference(domain.CatalogReference{
		Version: domain.CatalogReferenceVersionLayered,
		Contributions: map[string]domain.ReferenceContribution{
			"m1": {Origin: domain.ModelOriginRemote, MaxOutputTokens: new(int64(16384))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	extraJSON, err := domain.MarshalExtraModelIDs([]string{"layered-extra"})
	if err != nil {
		t.Fatal(err)
	}
	overridesJSON, err := domain.MarshalModelOverrides([]llm.ModelOverrideRule{
		{Pattern: "layered-extra", Literal: true, Set: &llm.ModelOverrideSet{ContextWindow: new(int64(300000))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	layeredCat, err := domain.DecodeProviderCatalog(
		llm.ProtocolResponses,
		legacyCfg, // contains residual model_settings that must be ignored in layered mode
		[]byte(`[{"id":"m1","context_window":200000}]`),
		refJSON,
		extraJSON,
		overridesJSON,
	)
	if err != nil {
		t.Fatalf("DecodeProviderCatalog(layered): %v", err)
	}
	if layeredCat.Legacy || layeredCat.Settings == nil || !slices.Equal(layeredCat.Settings.ExtraModelIDs, []string{"layered-extra"}) || len(layeredCat.ExtraMetadata) != 0 {
		t.Fatalf("unexpected layered catalog: %+v", layeredCat)
	}
	layeredProj, err := domain.ProjectCatalog(layeredCat)
	if err != nil {
		t.Fatalf("ProjectCatalog(layered): %v", err)
	}
	if layeredProj.ManagementState() != llm.CatalogManagementLayered {
		t.Fatalf("ManagementState = %q, want layered", layeredProj.ManagementState())
	}
	m1, err := layeredProj.Resolve("m1")
	if err != nil || m1.MaxOutputTokens == nil || *m1.MaxOutputTokens != 16384 {
		t.Fatalf("Resolve(m1) = (%+v, %v)", m1, err)
	}
	ex, err := layeredProj.Resolve("layered-extra")
	if err != nil || ex.ContextWindow == nil || *ex.ContextWindow != 300000 {
		t.Fatalf("Resolve(layered-extra) = (%+v, %v)", ex, err)
	}

	// Fail-closed decoding checks.
	if _, err := domain.DecodeProviderCatalog(llm.ProtocolResponses, []byte(`{}`), []byte(`null`), []byte(`{}`)); !isErrCode(err, llm.CodeProviderStoreFailed) {
		t.Fatalf("invalid variadic arg count = %v, want %s", err, llm.CodeProviderStoreFailed)
	}
	badInputs := []struct {
		name      string
		proto     llm.Protocol
		cfg       []byte
		models    []byte
		ref       []byte
		extra     []byte
		overrides []byte
	}{
		{"unknown ref version", llm.ProtocolResponses, []byte(`{}`), []byte(`null`), []byte(`{"version":99}`), []byte(`[]`), []byte(`[]`)},
		{"corrupt ref json", llm.ProtocolResponses, []byte(`{}`), []byte(`null`), []byte(`{bad`), []byte(`[]`), []byte(`[]`)},
		{"null extra json", llm.ProtocolResponses, []byte(`{}`), []byte(`null`), []byte(`{"version":1}`), []byte(`null`), []byte(`[]`)},
		{"null overrides json", llm.ProtocolResponses, []byte(`{}`), []byte(`null`), []byte(`{"version":1}`), []byte(`[]`), []byte(`null`)},
		{"unknown member in models", llm.ProtocolResponses, []byte(`{}`), []byte(`[{"id":"m1","extra_unknown":1}]`), []byte(`{"version":1}`), []byte(`[]`), []byte(`[]`)},
		{"unknown member in overrides", llm.ProtocolResponses, []byte(`{}`), []byte(`null`), []byte(`{"version":1}`), []byte(`[]`), []byte(`[{"pattern":"*","unknown":1}]`)},
		{"ACP with layered ref", llm.ProtocolACP, []byte(`{"environment_id":"e1","command":"c1"}`), []byte(`null`), []byte(`{"version":1}`), []byte(`[]`), []byte(`[]`)},
		{"ACP with extra ids", llm.ProtocolACP, []byte(`{"environment_id":"e1","command":"c1"}`), []byte(`null`), []byte(`{}`), []byte(`["m1"]`), []byte(`[]`)},
	}
	for _, tc := range badInputs {
		if _, badErr := domain.DecodeProviderCatalogLayers(tc.proto, tc.cfg, tc.models, tc.ref, tc.extra, tc.overrides); !isErrCode(badErr, llm.CodeProviderStoreFailed) {
			t.Fatalf("%s: got %v, want %s", tc.name, badErr, llm.CodeProviderStoreFailed)
		}
	}
}

func TestProjectCatalogAdmissionEmptyOpenAndRestricted(t *testing.T) {
	t.Parallel()

	// 1. Authoritative empty catalog [] denies all models and takes precedence over extra_model_ids.
	emptyProj, err := domain.ProjectCatalog(domain.ProviderCatalog{
		Config: llm.ResponsesConfig{DefaultModel: "manual-1"},
		Base:   []llm.ModelSpec{},
		Settings: &llm.ModelSettings{
			ExtraModelIDs: []string{"manual-1"},
		},
		Reference: domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered},
	})
	if err != nil {
		t.Fatalf("ProjectCatalog(empty): %v", err)
	}
	if emptyProj.AdmissionMode() != llm.CatalogAdmissionEmpty ||
		emptyProj.DefaultModel() != "" ||
		emptyProj.EffectiveModels() == nil || len(emptyProj.EffectiveModels()) != 0 ||
		len(emptyProj.ProjectionInfo().KnownModels) != 0 {
		t.Fatalf("empty catalog must not resurrect extra models: mode=%q eff=%#v info=%+v", emptyProj.AdmissionMode(), emptyProj.EffectiveModels(), emptyProj.ProjectionInfo())
	}
	emptyHTTP := emptyProj.HTTPView()
	if emptyHTTP.Models == nil || len(emptyHTTP.Models) != 0 || emptyHTTP.DefaultModel != "" ||
		emptyHTTP.ModelSettings == nil || !slices.Equal(emptyHTTP.ModelSettings.ExtraModelIDs, []string{"manual-1"}) {
		t.Fatalf("empty catalog HTTPView must keep stored extra_model_ids without admitting models: %+v", emptyHTTP)
	}
	for _, req := range []string{"", "manual-1", "anything"} {
		if _, resolveErr := emptyProj.Resolve(req); !isErrCode(resolveErr, llm.CodeProviderInvalidInput) {
			t.Fatalf("empty catalog Resolve(%q) = %v, want invalid_input", req, resolveErr)
		}
	}

	// 2. Open catalog (nil base) keeps extra_model_ids as known candidates while admitting ad-hoc IDs
	// and applying wildcard overrides + exact disable rules to ad-hoc IDs.
	openProj, err := domain.ProjectCatalog(domain.ProviderCatalog{
		Config: llm.ResponsesConfig{BaseURL: "https://gw.example.com/v1", DefaultModel: "ad-hoc-default"},
		Base:   nil,
		Settings: &llm.ModelSettings{
			ExtraModelIDs: []string{"known-extra", "disabled-extra"},
			ModelOverrides: []llm.ModelOverrideRule{
				{Pattern: "vendor/*", Set: &llm.ModelOverrideSet{ContextWindow: new(int64(192000)), MaxOutputTokens: new(int64(16384))}},
				{Pattern: "disabled-extra", Literal: true, Member: llm.ModelMemberActionDisable},
				{Pattern: "vendor/blocked", Literal: true, Member: llm.ModelMemberActionDisable},
			},
		},
		Reference: domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered},
	})
	if err != nil {
		t.Fatalf("ProjectCatalog(open): %v", err)
	}
	if openProj.AdmissionMode() != llm.CatalogAdmissionOpen || openProj.DefaultModel() != "ad-hoc-default" {
		t.Fatalf("unexpected open mode/default: %q %q", openProj.AdmissionMode(), openProj.DefaultModel())
	}
	openHTTP := openProj.HTTPView()
	if openHTTP.Models != nil || openHTTP.Projection == nil || openHTTP.Projection.Admission != llm.CatalogAdmissionOpen || len(openHTTP.Projection.KnownModels) != 2 {
		t.Fatalf("open HTTPView must keep Models=nil and expose known extras in Projection: %+v", openHTTP)
	}
	if eff := openProj.EffectiveModels(); len(eff) != 1 || eff[0].ID != "known-extra" {
		t.Fatalf("open EffectiveModels = %+v, want [known-extra]", eff)
	}
	if !openProj.IsDisabled("disabled-extra") || !openProj.IsDisabled("vendor/blocked") || openProj.IsDisabled("vendor/allowed") {
		t.Fatalf("unexpected IsDisabled results on open catalog")
	}
	adHoc, err := openProj.Resolve("vendor/allowed")
	if err != nil || adHoc.ContextWindow == nil || *adHoc.ContextWindow != 192000 || *adHoc.MaxOutputTokens != 16384 {
		t.Fatalf("open catalog ad-hoc Resolve must apply wildcard override rules: (%+v, %v)", adHoc, err)
	}
	if _, resolveErr := openProj.Resolve("vendor/blocked"); !isErrCode(resolveErr, llm.CodeProviderInvalidInput) {
		t.Fatalf("open catalog Resolve(disabled ad-hoc) = %v, want invalid_input", resolveErr)
	}
	if _, resolveErr := openProj.Resolve("disabled-extra"); !isErrCode(resolveErr, llm.CodeProviderInvalidInput) {
		t.Fatalf("open catalog Resolve(disabled-extra) = %v, want invalid_input", resolveErr)
	}

	// 3. Restricted catalog hides disabled rows from EffectiveModels/HTTPView/Resolve while keeping them in KnownModels.
	restProj, err := domain.ProjectCatalog(domain.ProviderCatalog{
		Config: llm.ResponsesConfig{DefaultModel: "m-disabled"},
		Base:   []llm.ModelSpec{{ID: "m-active"}, {ID: "m-disabled"}},
		Settings: &llm.ModelSettings{
			ModelOverrides: []llm.ModelOverrideRule{
				{Pattern: "m-disabled", Member: llm.ModelMemberActionDisable},
			},
		},
		Reference: domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered},
	})
	if err != nil {
		t.Fatalf("ProjectCatalog(restricted): %v", err)
	}
	if restProj.AdmissionMode() != llm.CatalogAdmissionRestricted || restProj.DefaultModel() != "" ||
		len(restProj.EffectiveModels()) != 1 || restProj.EffectiveModels()[0].ID != "m-active" ||
		len(restProj.ProjectionInfo().KnownModels) != 2 {
		t.Fatalf("unexpected restricted projection: default=%q eff=%+v info=%+v", restProj.DefaultModel(), restProj.EffectiveModels(), restProj.ProjectionInfo())
	}
	if _, err := restProj.Resolve(""); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("disabled configured default must fail Resolve(\"\"): %v", err)
	}
	if _, err := restProj.Resolve("unlisted"); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("unlisted model on restricted catalog must fail: %v", err)
	}
}

func TestProjectCatalogPrecedenceClearProvenanceAndLiteralRules(t *testing.T) {
	t.Parallel()

	cat := domain.ProviderCatalog{
		Config: llm.ResponsesConfig{DefaultModel: "m1"},
		Base: []llm.ModelSpec{
			{
				ID:            "m1",
				ContextWindow: new(int64(400000)),
				ServiceTiers:  []llm.ServiceTier{llm.ServiceTierFlex},
			},
			{
				ID:     "m-empty-effort",
				Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{}},
			},
			{
				ID: "vendor/model*",
			},
			{
				ID: "vendor/model-1",
			},
		},
		Reference: domain.CatalogReference{
			Version: domain.CatalogReferenceVersionLayered,
			Presence: map[string]domain.EffortPresence{
				"m-empty-effort": {LevelsDeclared: true},
			},
			Contributions: map[string]domain.ReferenceContribution{
				"m1": {
					Origin:          domain.ModelOriginRemote,
					ContextWindow:   new(int64(128000)), // must lose to upstream
					InputTokenLimit: new(int64(272000)), // wins over builtin
					SupportsTools:   new(true),
					EffortLevels:    []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh},
					DefaultEffort:   llm.ReasoningEffortMedium,
				},
				"m-empty-effort": {
					Origin:        domain.ModelOriginRemote,
					EffortLevels:  []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh},
					DefaultEffort: llm.ReasoningEffortHigh,
				},
			},
		},
		Builtin: map[string]domain.ReferenceFields{
			"m1": {
				DisplayName:       new("Builtin Label"),
				InputTokenLimit:   new(int64(100000)), // loses to reference
				MaxOutputTokens:   new(int64(64000)),  // fills missing
				SupportsVision:    new(true),          // will be cleared by rule and must not resurrect
				SupportsReasoning: new(true),          // will be cleared by rule and must not resurrect
			},
			"m-empty-effort": {
				EffortLevels:  &[]string{"low", "high"},
				DefaultEffort: new("high"),
			},
		},
		Settings: &llm.ModelSettings{
			ModelOverrides: []llm.ModelOverrideRule{
				// Earlier rule sets display_name and max_output_tokens.
				{
					Pattern: "m1",
					Set: &llm.ModelOverrideSet{
						DisplayName:                   new("Override Label"),
						EffectiveContextWindowPercent: new(int32(85)),
						AutoCompactionTokenLimit:      new(int64(200000)),
						ServiceTiers:                  &[]llm.ServiceTier{llm.ServiceTierPriority},
					},
					Clear: []llm.ModelOverrideClearField{
						llm.ModelOverrideClearSupportsVision,
						llm.ModelOverrideClearSupportsReasoning,
					},
				},
				// Duplicate selector pattern with different literal flag is valid!
				{
					Pattern: "vendor/model*",
					Literal: false,
					Set:     &llm.ModelOverrideSet{ContextWindow: new(int64(100000))},
				},
				{
					Pattern: "vendor/model*",
					Literal: true,
					Set:     &llm.ModelOverrideSet{ContextWindow: new(int64(250000))},
				},
			},
		},
	}

	proj, err := domain.ProjectCatalog(cat)
	if err != nil {
		t.Fatalf("ProjectCatalog: %v", err)
	}

	m1, err := proj.Resolve("m1")
	if err != nil {
		t.Fatalf("Resolve(m1): %v", err)
	}
	if *m1.ContextWindow != 400000 ||
		*m1.InputTokenLimit != 272000 ||
		*m1.MaxOutputTokens != 64000 ||
		*m1.EffectiveContextWindowPercent != 85 ||
		*m1.AutoCompactionTokenLimit != 200000 ||
		m1.DisplayName != "Override Label" ||
		m1.SupportsTools == nil || !*m1.SupportsTools ||
		m1.SupportsVision != nil ||
		m1.SupportsReasoning != nil ||
		!slices.Equal(m1.ServiceTiers, []llm.ServiceTier{llm.ServiceTierPriority}) {
		t.Fatalf("unexpected m1 projected spec: %+v", m1)
	}

	info := proj.ProjectionInfo()
	prov := info.Provenance[0]
	wantProv := map[string]llm.ModelFieldSource{
		"context_window":                   llm.ModelFieldSourceUpstream,
		"input_token_limit":                llm.ModelFieldSourceReference,
		"max_output_tokens":                llm.ModelFieldSourceBuiltin,
		"display_name":                     llm.ModelFieldSourceOverride,
		"effective_context_window_percent": llm.ModelFieldSourceOverride,
		"auto_compaction_token_limit":      llm.ModelFieldSourceOverride,
		"supports_tools":                   llm.ModelFieldSourceReference,
		"supports_vision":                  llm.ModelFieldSourceCleared,
		"supports_reasoning":               llm.ModelFieldSourceCleared,
		"effort_levels":                    llm.ModelFieldSourceReference,
		"default_effort":                   llm.ModelFieldSourceReference,
		"service_tiers":                    llm.ModelFieldSourceOverride,
	}
	for field, want := range wantProv {
		if got := prov.Fields[field]; got != want {
			t.Errorf("provenance[%q] = %q, want %q", field, got, want)
		}
	}

	// Explicit empty effort on upstream must not be backfilled by reference or builtin.
	emptyEffort, err := proj.Resolve("m-empty-effort")
	if err != nil {
		t.Fatalf("Resolve(m-empty-effort): %v", err)
	}
	if emptyEffort.Effort == nil || emptyEffort.Effort.SupportedLevels == nil || len(emptyEffort.Effort.SupportedLevels) != 0 || emptyEffort.Effort.DefaultLevel != "" {
		t.Fatalf("explicit empty effort must stay empty without reference/builtin backfill: %+v", emptyEffort.Effort)
	}

	// Literal=true matches only the verbatim ID with '*', while Literal=false glob matched both.
	litModel, err := proj.Resolve("vendor/model*")
	if err != nil || *litModel.ContextWindow != 250000 {
		t.Fatalf("literal match = (%+v, %v), want 250000", litModel, err)
	}
	globModel, err := proj.Resolve("vendor/model-1")
	if err != nil || *globModel.ContextWindow != 100000 {
		t.Fatalf("glob match = (%+v, %v), want 100000", globModel, err)
	}
}

func TestProjectCatalogClearShieldsPriorOverrideAndWholeArrayReplacement(t *testing.T) {
	t.Parallel()

	emptyTiers := []llm.ServiceTier{}
	emptyLevels := []llm.ReasoningEffort{}
	proj, err := domain.ProjectCatalog(domain.ProviderCatalog{
		Config: llm.ResponsesConfig{},
		Base: []llm.ModelSpec{
			{
				ID:              "m1",
				ContextWindow:   new(int64(128000)),
				MaxOutputTokens: new(int64(16384)),
				ServiceTiers:    []llm.ServiceTier{llm.ServiceTierPriority, llm.ServiceTierFlex},
				Effort: &llm.ModelEffort{
					SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium},
					DefaultLevel:    llm.ReasoningEffortMedium,
				},
			},
			{
				ID: "m2",
				Effort: &llm.ModelEffort{
					SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh},
					DefaultLevel:    llm.ReasoningEffortHigh,
				},
			},
		},
		Builtin: map[string]domain.ReferenceFields{
			"m1": {MaxOutputTokens: new(int64(32768))},
		},
		Settings: &llm.ModelSettings{
			ModelOverrides: []llm.ModelOverrideRule{
				{
					Pattern: "*",
					Set: &llm.ModelOverrideSet{
						ContextWindow:   new(int64(256000)),
						MaxOutputTokens: new(int64(32768)),
					},
				},
				{
					Pattern: "m1",
					Set: &llm.ModelOverrideSet{
						ContextWindow: new(int64(4096)),
						ServiceTiers:  &emptyTiers,
						EffortLevels:  &emptyLevels,
					},
					// Clearing max_output_tokens shields both upstream (16384), builtin (32768), and earlier rule (32768),
					// allowing context_window to safely shrink to 4096!
					Clear: []llm.ModelOverrideClearField{llm.ModelOverrideClearMaxOutputTokens},
				},
				{
					Pattern: "m2",
					Clear:   []llm.ModelOverrideClearField{llm.ModelOverrideClearEffortLevels},
				},
			},
		},
		Reference: domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered},
	})
	if err != nil {
		t.Fatalf("ProjectCatalog: %v", err)
	}

	m1, err := proj.Resolve("m1")
	if err != nil {
		t.Fatalf("Resolve(m1): %v", err)
	}
	if *m1.ContextWindow != 4096 || m1.MaxOutputTokens != nil || len(m1.ServiceTiers) != 0 ||
		m1.Effort == nil || m1.Effort.SupportedLevels == nil || len(m1.Effort.SupportedLevels) != 0 || m1.Effort.DefaultLevel != "" {
		t.Fatalf("unexpected m1 after clear + empty slice set: %+v", m1)
	}

	m2, err := proj.Resolve("m2")
	if err != nil {
		t.Fatalf("Resolve(m2): %v", err)
	}
	if m2.Effort != nil {
		t.Fatalf("clearing effort_levels must remove effort menu: %+v", m2.Effort)
	}
}

func TestValidateModelSettingsUpgradedRuleEngine(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		protocol  llm.Protocol
		rules     []llm.ModelOverrideRule
		field     string
		violation string
	}{
		{
			name:      "disable on wildcard rejected",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "gpt-*", Member: llm.ModelMemberActionDisable}},
			field:     "model_settings.model_overrides.member",
			violation: apperr.ViolationNotAllowed,
		},
		{
			name:      "invalid member action",
			protocol:  llm.ProtocolResponses,
			rules:     []llm.ModelOverrideRule{{Pattern: "gpt-5", Member: llm.ModelMemberAction("hide")}},
			field:     "model_settings.model_overrides.member",
			violation: apperr.ViolationInvalidEnum,
		},
		{
			name:     "duplicate pattern and literal pair",
			protocol: llm.ProtocolResponses,
			rules: []llm.ModelOverrideRule{
				{Pattern: "gpt-*", Literal: true, Member: llm.ModelMemberActionDisable},
				{Pattern: "gpt-*", Literal: true, Set: &llm.ModelOverrideSet{ContextWindow: new(int64(1024))}},
			},
			field:     "model_settings.model_overrides.pattern",
			violation: apperr.ViolationDuplicate,
		},
		{
			name:     "same rule sets and clears same field",
			protocol: llm.ProtocolResponses,
			rules: []llm.ModelOverrideRule{{
				Pattern: "m1",
				Set:     &llm.ModelOverrideSet{ContextWindow: new(int64(64000))},
				Clear:   []llm.ModelOverrideClearField{llm.ModelOverrideClearContextWindow},
			}},
			field:     "model_settings.model_overrides.clear",
			violation: apperr.ViolationConflict,
		},
		{
			name:     "legacy shorthand conflicts with set",
			protocol: llm.ProtocolResponses,
			rules: []llm.ModelOverrideRule{{
				Pattern:       "m1",
				ContextWindow: new(int64(64000)),
				Set:           &llm.ModelOverrideSet{ContextWindow: new(int64(128000))},
			}},
			field:     "model_settings.model_overrides.set",
			violation: apperr.ViolationConflict,
		},
		{
			name:     "effective_context_window_percent out of range",
			protocol: llm.ProtocolResponses,
			rules: []llm.ModelOverrideRule{{
				Pattern: "m1",
				Set:     &llm.ModelOverrideSet{EffectiveContextWindowPercent: new(int32(101))},
			}},
			field:     "model_settings.model_overrides.set.effective_context_window_percent",
			violation: apperr.ViolationOutOfRange,
		},
		{
			name:     "auto_compaction_token_limit non-positive",
			protocol: llm.ProtocolResponses,
			rules: []llm.ModelOverrideRule{{
				Pattern: "m1",
				Set:     &llm.ModelOverrideSet{AutoCompactionTokenLimit: new(int64(0))},
			}},
			field:     "model_settings.model_overrides.set.auto_compaction_token_limit",
			violation: apperr.ViolationMinValue,
		},
		{
			name:     "input_token_limit exceeds context_window",
			protocol: llm.ProtocolResponses,
			rules: []llm.ModelOverrideRule{{
				Pattern: "m1",
				Set:     &llm.ModelOverrideSet{ContextWindow: new(int64(4096)), InputTokenLimit: new(int64(8192))},
			}},
			field:     "model_settings.model_overrides.set.input_token_limit",
			violation: apperr.ViolationMaxValue,
		},
		{
			name:     "clear effort on Messages rejected",
			protocol: llm.ProtocolMessages,
			rules: []llm.ModelOverrideRule{{
				Pattern: "claude-sonnet",
				Clear:   []llm.ModelOverrideClearField{llm.ModelOverrideClearEffortLevels},
			}},
			field:     "model_settings.model_overrides.clear",
			violation: apperr.ViolationNotAllowed,
		},
		{
			name:     "clear service_tiers on ChatCompletions rejected",
			protocol: llm.ProtocolChatCompletions,
			rules: []llm.ModelOverrideRule{{
				Pattern: "chat-m",
				Clear:   []llm.ModelOverrideClearField{llm.ModelOverrideClearServiceTiers},
			}},
			field:     "model_settings.model_overrides.clear",
			violation: apperr.ViolationNotAllowed,
		},
		{
			name:     "duplicate clear field",
			protocol: llm.ProtocolResponses,
			rules: []llm.ModelOverrideRule{{
				Pattern: "m1",
				Clear:   []llm.ModelOverrideClearField{llm.ModelOverrideClearDisplayName, llm.ModelOverrideClearDisplayName},
			}},
			field:     "model_settings.model_overrides.clear",
			violation: apperr.ViolationDuplicate,
		},
	}
	for _, tc := range cases {
		err := domain.ValidateModelSettings(tc.protocol, &llm.ModelSettings{ModelOverrides: tc.rules})
		if !isErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("%s: got %v, want %s", tc.name, err, llm.CodeProviderInvalidInput)
		}
		apperrtest.RequireViolation(t, err, tc.field, tc.violation)
	}

	// Literal=true permits disable even when pattern contains '*'.
	if err := domain.ValidateModelSettings(llm.ProtocolResponses, &llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{
			{Pattern: "vendor/model*", Literal: true, Member: llm.ModelMemberActionDisable},
		},
	}); err != nil {
		t.Fatalf("literal disable with '*' should be valid: %v", err)
	}
}

func TestResolvedTargetBindModelWithAndWithoutProjection(t *testing.T) {
	t.Parallel()

	ep, err := domain.ResolveEndpoint(llm.ResponsesConfig{BaseURL: "https://gw.example.com/v1", DefaultModel: "vendor/default"})
	if err != nil {
		t.Fatal(err)
	}
	proj, err := domain.ProjectCatalog(domain.ProviderCatalog{
		Config: llm.ResponsesConfig{BaseURL: "https://gw.example.com/v1", DefaultModel: "vendor/default"},
		Base:   nil, // open catalog
		Settings: &llm.ModelSettings{
			ModelOverrides: []llm.ModelOverrideRule{
				{Pattern: "vendor/*", Set: &llm.ModelOverrideSet{ContextWindow: new(int64(256000)), SupportsTools: new(false)}},
				{Pattern: "vendor/disabled", Literal: true, Member: llm.ModelMemberActionDisable},
			},
		},
		Reference: domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered},
	})
	if err != nil {
		t.Fatal(err)
	}

	target := domain.ResolvedTarget{
		Endpoint:   ep,
		Projection: &proj,
	}
	spec, err := target.BindModel("vendor/ad-hoc")
	if err != nil {
		t.Fatalf("BindModel(ad-hoc): %v", err)
	}
	if target.BoundModelID() != "vendor/ad-hoc" || spec.ContextWindow == nil || *spec.ContextWindow != 256000 || spec.SupportsTools == nil || *spec.SupportsTools {
		t.Fatalf("BindModel on open catalog must apply wildcard overrides: bound=%q spec=%+v", target.BoundModelID(), spec)
	}
	if _, bindErr := target.BindModel("vendor/disabled"); !isErrCode(bindErr, llm.CodeProviderInvalidInput) || target.BoundModelID() != "" {
		t.Fatalf("BindModel(disabled) = %v, bound=%q; want invalid_input and empty boundModelID", bindErr, target.BoundModelID())
	}

	// Legacy caller without Projection continues to resolve through Endpoint + Models.
	legacyTarget := domain.ResolvedTarget{
		Endpoint: ep,
		Models:   []llm.ModelSpec{{ID: "vendor/default", ContextWindow: new(int64(128000))}},
	}
	legacySpec, err := legacyTarget.BindModel("")
	if err != nil || legacySpec.ID != "vendor/default" || *legacySpec.ContextWindow != 128000 || legacyTarget.BoundModelID() != "vendor/default" {
		t.Fatalf("legacy BindModel without Projection = (%+v, %v, bound=%q)", legacySpec, err, legacyTarget.BoundModelID())
	}
}

func TestProjectCatalogFilteredEmptyEffortRuleOrderingAndImmutability(t *testing.T) {
	t.Parallel()

	origCtx := int64(200000)
	origMaxOut := int64(16384)
	builtinCtx := int64(128000)
	overrideCtx := int64(300000)
	cat := domain.ProviderCatalog{
		Config: llm.DeepSeekResponsesConfig{DefaultModel: "ds-filtered"},
		Base: []llm.ModelSpec{
			{
				ID:            "ds-filtered",
				ContextWindow: &origCtx,
				// "none" is filtered out by DeepSeek protocol rules; because upstream declared
				// supported_levels, neither reference nor builtin may backfill effort.
				Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortNone}},
			},
			{
				ID:              "ds-override",
				MaxOutputTokens: &origMaxOut,
			},
		},
		Reference: domain.CatalogReference{
			Version: domain.CatalogReferenceVersionLayered,
			Contributions: map[string]domain.ReferenceContribution{
				"ds-filtered": {
					Origin:        domain.ModelOriginRemote,
					EffortLevels:  []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh},
					DefaultEffort: llm.ReasoningEffortHigh,
				},
			},
		},
		Builtin: map[string]domain.ReferenceFields{
			"ds-filtered": {
				EffortLevels:  &[]string{"low", "high"},
				DefaultEffort: new("high"),
			},
			"ds-override": {
				ContextWindow: &builtinCtx,
			},
		},
		Settings: &llm.ModelSettings{
			ModelOverrides: []llm.ModelOverrideRule{
				// Earlier Clear then later Set: later Set wins.
				{Pattern: "ds-override", Clear: []llm.ModelOverrideClearField{llm.ModelOverrideClearContextWindow}},
				{Pattern: "ds-override", Literal: true, Set: &llm.ModelOverrideSet{ContextWindow: &overrideCtx}},
			},
		},
	}

	proj, err := domain.ProjectCatalog(cat)
	if err != nil {
		t.Fatalf("ProjectCatalog: %v", err)
	}
	// Mutate caller inputs after projection; projection must remain isolated.
	origCtx = 1
	origMaxOut = 1
	builtinCtx = 1
	overrideCtx = 1
	cat.Base[0].ID = "mutated"

	filtered, err := proj.Resolve("ds-filtered")
	if err != nil {
		t.Fatalf("Resolve(ds-filtered): %v", err)
	}
	if *filtered.ContextWindow != 200000 || filtered.Effort == nil || len(filtered.Effort.SupportedLevels) != 0 || filtered.Effort.DefaultLevel != "" {
		t.Fatalf("filtered-to-empty DeepSeek effort must not be backfilled: %+v", filtered)
	}
	overridden, err := proj.Resolve("ds-override")
	if err != nil {
		t.Fatalf("Resolve(ds-override): %v", err)
	}
	if *overridden.ContextWindow != 300000 || *overridden.MaxOutputTokens != 16384 {
		t.Fatalf("later Set after earlier Clear must win: %+v", overridden)
	}
	// Mutate returned outputs; internal projection state must remain unchanged.
	*overridden.ContextWindow = 999
	eff := proj.EffectiveModels()
	*eff[1].ContextWindow = 888
	again, err := proj.Resolve("ds-override")
	if err != nil || *again.ContextWindow != 300000 {
		t.Fatalf("output mutation leaked into projection: %+v, %v", again, err)
	}

	// Clearing effort_levels while setting default_effort in another rule fails closed.
	_, err = domain.ProjectCatalog(domain.ProviderCatalog{
		Config: llm.ResponsesConfig{},
		Base:   []llm.ModelSpec{{ID: "m1"}},
		Settings: &llm.ModelSettings{
			ModelOverrides: []llm.ModelOverrideRule{
				{Pattern: "*", Clear: []llm.ModelOverrideClearField{llm.ModelOverrideClearEffortLevels}},
				{Pattern: "m1", Set: &llm.ModelOverrideSet{DefaultEffort: new(llm.ReasoningEffortHigh)}},
			},
		},
	})
	apperrtest.RequireViolation(t, err, "model_settings.model_overrides.effort.default_level", apperr.ViolationNotAllowed)

	// Open catalog ad-hoc resolution applies builtin fallback, clears without builtin resurrection, and checks input_token_limit <= context_window.
	openProj, err := domain.ProjectCatalog(domain.ProviderCatalog{
		Config: llm.ResponsesConfig{BaseURL: "https://gw.example.com/v1"},
		Base:   nil,
		Builtin: map[string]domain.ReferenceFields{
			"ad-hoc": {
				ContextWindow:   new(int64(200000)),
				InputTokenLimit: new(int64(150000)),
			},
		},
		Settings: &llm.ModelSettings{
			ModelOverrides: []llm.ModelOverrideRule{
				{Pattern: "ad-hoc", Clear: []llm.ModelOverrideClearField{llm.ModelOverrideClearInputTokenLimit}},
				{Pattern: "*", Set: &llm.ModelOverrideSet{MaxOutputTokens: new(int64(16384))}},
			},
		},
		Reference: domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered},
	})
	if err != nil {
		t.Fatalf("ProjectCatalog(open builtin+clear): %v", err)
	}
	adHoc, err := openProj.Resolve("ad-hoc")
	if err != nil || *adHoc.ContextWindow != 200000 || adHoc.InputTokenLimit != nil || *adHoc.MaxOutputTokens != 16384 {
		t.Fatalf("open ad-hoc builtin+clear = (%+v, %v)", adHoc, err)
	}

	// Admin override on an unknown proxy can explicitly enforce supports_tools=false and restrictive effort levels.
	proxyProj, err := domain.ProjectCatalog(domain.ProviderCatalog{
		Config: llm.ResponsesConfig{BaseURL: "https://proxy.example.com/v1"},
		Base:   []llm.ModelSpec{{ID: "proxy-m"}},
		Reference: domain.CatalogReference{
			Version: domain.CatalogReferenceVersionLayered,
			Contributions: map[string]domain.ReferenceContribution{
				"proxy-m": {
					Origin:        domain.ModelOriginRemote,
					SupportsTools: new(false), // suppressed on unknown proxy
					EffortLevels:  []llm.ReasoningEffort{llm.ReasoningEffortLow},
				},
			},
		},
		Settings: &llm.ModelSettings{
			ModelOverrides: []llm.ModelOverrideRule{
				{
					Pattern: "proxy-m",
					Set: &llm.ModelOverrideSet{
						SupportsTools: new(false),
						EffortLevels:  &[]llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh},
						DefaultEffort: new(llm.ReasoningEffortHigh),
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ProjectCatalog(proxy override): %v", err)
	}
	pm, err := proxyProj.Resolve("proxy-m")
	if err != nil || pm.SupportsTools == nil || *pm.SupportsTools ||
		pm.Effort == nil || !slices.Equal(pm.Effort.SupportedLevels, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}) ||
		pm.Effort.DefaultLevel != llm.ReasoningEffortHigh {
		t.Fatalf("admin override on proxy must take effect: %+v, %v", pm, err)
	}
}
