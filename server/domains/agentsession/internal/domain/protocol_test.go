package domain_test

import (
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestContextWindowEligibility(t *testing.T) {
	t.Parallel()
	for _, window := range []*int64{nil, new(int64(-1)), new(int64(0)), new(int64(32768)), new(int64(128000)), new(int64(200000)), new(int64(255999)), new(int64(256000)), new(int64(1000000))} {
		err := domain.ValidateContextWindowEligible(llm.ModelSpec{ContextWindow: window})
		eligible := window == nil || *window > 0
		if (err == nil) != eligible || err != nil && !isErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("window=%v: eligible=%t, err=%v", window, eligible, err)
		}
	}
}

func TestLegacySummaryModelSurvivesCatalogAndConnectionChanges(t *testing.T) {
	t.Parallel()
	cfg := llm.DeepSeekResponses("old")
	cfg.CompactionStrategy = &llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto, SummaryModel: "legacy"}
	for _, models := range [][]llm.ModelSpec{nil, {{ID: "old"}, {ID: "legacy"}}} {
		if err := domain.ValidateProviderAggregate(cfg, models, llm.AuthModeAPIKey, true, true); err != nil {
			t.Fatalf("legacy selection should not require a default effort: %v", err)
		}
	}
	before, err := domain.ResolveEndpoint(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []llm.ProtocolConfig{
		domain.ReconcileModelChoices(cfg, []llm.ModelSpec{{ID: "other"}}),
		domain.ClearInheritedModelChoices(cfg, before),
	} {
		ep, err := domain.ResolveEndpoint(next)
		if err != nil || ep.DefaultModel != "" || ep.CompactionStrategy.SummaryModel != "legacy" {
			t.Fatalf("unexpected model choices: %+v, %v", ep, err)
		}
	}
}

func TestProtocolConfigPointerSafetyDefaultsAndACP(t *testing.T) {
	t.Parallel()

	var typedNil *llm.ResponsesConfig
	if p := (llm.Provider{Config: typedNil}).Protocol(); p != "" {
		t.Fatalf("Provider.Protocol() on typed-nil = %q, want empty", p)
	}
	if caps := llm.CapabilitiesFor(typedNil); caps.Transport != "" {
		t.Fatalf("CapabilitiesFor(typed-nil) = %+v, want zero", caps)
	}
	if _, err := domain.NormalizeAndValidateProtocolConfig(typedNil, false); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("NormalizeAndValidateProtocolConfig(typed-nil) = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	if _, err := domain.MarshalProtocolConfig(typedNil); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("MarshalProtocolConfig(typed-nil) = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	if _, err := domain.ResolveEndpoint(typedNil); err == nil {
		t.Fatal("ResolveEndpoint(typed-nil) must fail")
	}

	ptrCfg := &llm.ResponsesConfig{DefaultModel: "gpt-5"}
	if p := (llm.Provider{Config: ptrCfg}).Protocol(); p != llm.ProtocolResponses {
		t.Fatalf("Provider.Protocol() on non-nil pointer = %q, want responses", p)
	}
	norm, err := domain.NormalizeAndValidateProtocolConfig(ptrCfg, false)
	if err != nil {
		t.Fatalf("NormalizeAndValidateProtocolConfig(&ResponsesConfig) = %v", err)
	}
	got, ok := norm.(llm.ResponsesConfig)
	if !ok || got.DefaultModel != "gpt-5" {
		t.Fatalf("normalized config = %#v, want gpt-5", norm)
	}
	ep, err := domain.ResolveEndpoint(ptrCfg)
	if err != nil || ep.Protocol != llm.ProtocolResponses || ep.BaseURL != domain.DefaultOpenAIBaseURL {
		t.Fatalf("ResolveEndpoint(&ResponsesConfig) = (%+v, %v)", ep, err)
	}
	if _, wireErr := domain.UnmarshalProtocolConfig(llm.ProtocolResponses, []byte(`{"wire_mode":"responses"}`)); !isErrCode(wireErr, llm.CodeProviderStoreFailed) {
		t.Fatalf("UnmarshalProtocolConfig with unknown wire_mode = %v, want %s", wireErr, llm.CodeProviderStoreFailed)
	}
	if _, unkProtoErr := domain.UnmarshalProtocolConfig(llm.Protocol("unknown"), []byte(`{}`)); !isErrCode(unkProtoErr, llm.CodeProviderStoreFailed) {
		t.Fatalf("UnmarshalProtocolConfig(unknown) = %v, want %s", unkProtoErr, llm.CodeProviderStoreFailed)
	}

	// ACP branch normalizes cleanly, rejects HTTP endpoint resolution, and rejects invalid launch fields.
	acpIn := llm.ACPConfig{
		EnvironmentID:          " env-macbook ",
		Command:                " agy-acp ",
		Args:                   []string{"--stdio"},
		DefaultConfigOverrides: map[string]string{" model ": "gemini-4-neon"},
	}
	acpNorm, err := domain.NormalizeAndValidateProtocolConfig(&acpIn, false)
	if err != nil {
		t.Fatalf("NormalizeAndValidateProtocolConfig(ACP) = %v", err)
	}
	acpCfg, ok := acpNorm.(llm.ACPConfig)
	if !ok || acpCfg.EnvironmentID != "env-macbook" || acpCfg.Command != "agy-acp" || acpCfg.DefaultConfigOverrides["model"] != "gemini-4-neon" {
		t.Fatalf("unexpected normalized ACPConfig: %#v", acpNorm)
	}
	if _, epErr := domain.ResolveEndpoint(acpCfg); !isErrCode(epErr, llm.CodeTransportUnsupported) {
		t.Fatalf("ResolveEndpoint(ACP) = %v, want %s", epErr, llm.CodeTransportUnsupported)
	}
	rawACP, err := domain.MarshalProtocolConfig(acpCfg)
	if err != nil {
		t.Fatalf("MarshalProtocolConfig(ACP): %v", err)
	}
	decodedACP, err := domain.UnmarshalProtocolConfig(llm.ProtocolACP, rawACP)
	if err != nil || decodedACP.Protocol() != llm.ProtocolACP {
		t.Fatalf("UnmarshalProtocolConfig(ACP) = (%#v, %v)", decodedACP, err)
	}
	if _, unkErr := domain.UnmarshalProtocolConfig(llm.ProtocolACP, []byte(`{"environment_id":"e1","command":"c1","unknown":1}`)); unkErr == nil {
		t.Fatal("expected unknown JSON member rejection for ACPConfig")
	}

	badACPs := []llm.ACPConfig{
		{EnvironmentID: "", Command: "agy"},
		{EnvironmentID: "env-1", Command: ""},
		{EnvironmentID: "env\x001", Command: "agy"},
		{EnvironmentID: "env-1", Command: "agy", Args: []string{"bad\x00arg"}},
		{EnvironmentID: "env-1", Command: "agy", DefaultConfigOverrides: map[string]string{"a": "1", strings.TrimSpace("a") + " ": "2"}},
		{EnvironmentID: "env-1", Command: "agy", DefaultConfigOverrides: map[string]string{"k": "val\x00"}},
	}
	for i, bad := range badACPs {
		if _, badErr := domain.NormalizeAndValidateProtocolConfig(bad, false); !isErrCode(badErr, llm.CodeProviderInvalidInput) {
			t.Fatalf("badACP[%d] = %v, want %s", i, badErr, llm.CodeProviderInvalidInput)
		}
	}
}

func TestCapabilitiesProjectionMatrix(t *testing.T) {
	t.Parallel()

	openAI := llm.ProviderCapabilities{
		Transport:                  llm.TransportHTTP,
		SupportsEncryptedReasoning: true,
		SupportsDeveloperRole:      true,
	}
	cases := []struct {
		name string
		cfg  llm.ProtocolConfig
		want llm.ProviderCapabilities
	}{
		{"OpenAI Responses", llm.ResponsesConfig{}, openAI},
		{"explicit protocol wins over URL", llm.ResponsesConfig{BaseURL: llm.DeepSeekBaseURL}, openAI},
		{"DeepSeek Responses", llm.DeepSeekResponses("deepseek-v4-pro"), llm.ProviderCapabilities{Transport: llm.TransportHTTP, SupportsDeveloperRole: true}},
		{"custom Chat Completions", llm.ChatCompletionsConfig{BaseURL: "https://proxy.example.com/v1"}, llm.ProviderCapabilities{Transport: llm.TransportHTTP, SupportsDeveloperRole: true}},
		{"developer mapped to system", llm.ChatCompletionsConfig{BaseURL: "https://proxy.example.com/v1", SystemForDeveloper: true}, llm.ProviderCapabilities{Transport: llm.TransportHTTP}},
		{"messages", llm.MessagesConfig{}, llm.ProviderCapabilities{Transport: llm.TransportHTTP}},
		{"gemini_interactions", llm.GeminiInteractionsConfig{}, llm.ProviderCapabilities{Transport: llm.TransportHTTP, SupportsContinuation: true, SupportsStore: true}},
		{"acp device-bound", llm.ACPConfig{EnvironmentID: "e1", Command: "agy"}, llm.ProviderCapabilities{Transport: llm.TransportDeviceACP, SupportsContinuation: true}},
	}
	for _, tc := range cases {
		if got := llm.CapabilitiesFor(tc.cfg); got != tc.want {
			t.Errorf("%s: CapabilitiesFor = %+v, want %+v", tc.name, got, tc.want)
		}
	}

	dsResp := llm.DeepSeekResponses("deepseek-v4-pro")
	if ep, err := domain.ResolveEndpoint(dsResp); err != nil || ep.IsCustomBaseURL || ep.BaseURL != llm.DeepSeekBaseURL || ep.DefaultModel != dsResp.DefaultModel {
		t.Fatalf("default DeepSeek endpoint = (%+v, %v)", ep, err)
	}
	dsResp.BaseURL = "https://proxy.example.com/v1"
	if got := llm.CapabilitiesFor(dsResp); got != (llm.ProviderCapabilities{Transport: llm.TransportHTTP, SupportsDeveloperRole: true}) {
		t.Fatalf("overridden DeepSeekResponses capabilities = %+v", got)
	}
	if ep, err := domain.ResolveEndpoint(dsResp); err != nil || !ep.IsCustomBaseURL || ep.BaseURL != dsResp.BaseURL || ep.Protocol != llm.ProtocolDeepSeekResponses {
		t.Fatalf("custom DeepSeek endpoint = (%+v, %v)", ep, err)
	}

	protocolCases := []struct {
		protocol llm.Protocol
		want     bool
	}{
		{llm.ProtocolResponses, true},
		{llm.ProtocolDeepSeekResponses, true},
		{llm.ProtocolChatCompletions, true},
		{llm.ProtocolMessages, true},
		{llm.ProtocolGeminiInteractions, true},
		{llm.ProtocolACP, true},
		{"", false},
		{llm.Protocol("openai"), false},
		{llm.Protocol("deepseek"), false},
	}
	for _, tc := range protocolCases {
		if got := tc.protocol.Valid(); got != tc.want {
			t.Errorf("Protocol(%q).Valid() = %v, want %v", tc.protocol, got, tc.want)
		}
	}
}

func TestProviderAggregateAuthAndCatalogInvariants(t *testing.T) {
	t.Parallel()

	officialHTTP := llm.ResponsesConfig{DefaultModel: "gpt-5"}
	explicitOfficialHTTP := llm.ResponsesConfig{BaseURL: domain.DefaultOpenAIBaseURL, DefaultModel: "gpt-5"}
	customHTTP := llm.ResponsesConfig{BaseURL: "https://gateway.example.com/v1", DefaultModel: "gpt-5"}
	acpCfg := llm.ACPConfig{EnvironmentID: "env-1", Command: "agy"}
	validModels := []llm.ModelSpec{{ID: "gpt-5", ContextWindow: new(int64(128000)), MaxOutputTokens: new(int64(8192))}}

	// Full auth legality matrix checks.
	if err := domain.ValidateProviderAggregate(officialHTTP, validModels, llm.AuthModeAPIKey, true, true); err != nil {
		t.Fatalf("official APIKey enabled+secret must pass: %v", err)
	}
	if err := domain.ValidateProviderAggregate(officialHTTP, nil, llm.AuthModeAPIKey, false, false); err != nil {
		t.Fatalf("official APIKey disabled without secret must pass: %v", err)
	}
	if err := domain.ValidateProviderAggregate(officialHTTP, nil, llm.AuthModeAPIKey, false, true); !isErrCode(err, llm.CodeMissingSecret) {
		t.Fatalf("official APIKey enabled without secret = %v, want %s", err, llm.CodeMissingSecret)
	}
	if err := domain.ValidateProviderAggregate(customHTTP, nil, llm.AuthModeNone, false, true); err != nil {
		t.Fatalf("custom HTTP None without secret must pass: %v", err)
	}
	if err := domain.ValidateProviderAggregate(customHTTP, nil, llm.AuthModeNone, true, true); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("custom HTTP None with secret = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	if err := domain.ValidateProviderAggregate(officialHTTP, nil, llm.AuthModeNone, false, true); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("official HTTP None = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	if err := domain.ValidateProviderAggregate(explicitOfficialHTTP, nil, llm.AuthModeNone, false, true); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("explicit official URL None = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	if err := domain.ValidateProviderAggregate(acpCfg, nil, llm.AuthModeNone, false, true); err != nil {
		t.Fatalf("ACP None without secret must pass: %v", err)
	}
	if err := domain.ValidateProviderAggregate(acpCfg, nil, llm.AuthModeAPIKey, true, true); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("ACP APIKey = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	if err := domain.ValidateProviderAggregate(acpCfg, nil, llm.AuthModeNone, true, true); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("ACP None with secret = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	if err := domain.ValidateProviderAggregate(customHTTP, nil, llm.AuthModeOAuth, false, false); !isErrCode(err, llm.CodeAuthUnsupported) {
		t.Fatalf("OAuth reserved = %v, want %s", err, llm.CodeAuthUnsupported)
	}

	// Only the default model must belong to the catalog.
	otherModels := []llm.ModelSpec{{ID: "gpt-4.1"}}
	if err := domain.ValidateProviderAggregate(officialHTTP, otherModels, llm.AuthModeAPIKey, true, true); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("default_model missing from non-empty catalog = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	for _, mode := range []llm.CompactionStrategyMode{
		llm.CompactionStrategyAuto,
		llm.CompactionStrategyDisabled,
	} {
		cfg := llm.ResponsesConfig{
			DefaultModel:       "gpt-5",
			CompactionStrategy: &llm.CompactionStrategy{Mode: mode, SummaryModel: "missing-summary"},
		}
		if err := domain.ValidateProviderAggregate(cfg, validModels, llm.AuthModeAPIKey, true, true); err != nil {
			t.Fatalf("legacy summary_model rejected for mode %q: %v", mode, err)
		}
	}

	// Catalog validation edge cases.
	badCatalogs := [][]llm.ModelSpec{
		{{ID: ""}},
		{{ID: "m1"}, {ID: "m1"}},
		{{ID: "m1", ContextWindow: new(int64(0))}},
		{{ID: "m1", MaxOutputTokens: new(int64(-1))}},
		{{ID: "m1", ContextWindow: new(int64(4096)), MaxOutputTokens: new(int64(8192))}},
	}
	for i, bad := range badCatalogs {
		if _, err := domain.NormalizeAndValidateModels(llm.ProtocolResponses, bad); !isErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("badCatalog[%d] = %v, want %s", i, err, llm.CodeProviderInvalidInput)
		}
	}
	if _, err := domain.NormalizeAndValidateModels(llm.ProtocolACP, validModels); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("ACP with models = %v, want %s", err, llm.CodeProviderInvalidInput)
	}

	// Effective model resolution respects non-empty catalog while allowing uncatalogued providers.
	if m, err := domain.ResolveEffectiveModel("custom-x", llm.HTTPModelCatalog{}); err != nil || m.ID != "custom-x" {
		t.Fatalf("uncatalogued override = (%q, %v)", m.ID, err)
	}
	catalog := llm.HTTPModelCatalog{DefaultModel: "gpt-5", Models: validModels}
	if m, err := domain.ResolveEffectiveModel("", catalog); err != nil || m.ID != "gpt-5" {
		t.Fatalf("catalogued default = (%q, %v)", m.ID, err)
	}
	if _, err := domain.ResolveEffectiveModel("unlisted", catalog); !isErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("unlisted model against catalog = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
}

func TestSecretEnvelopeAndModelValidation(t *testing.T) {
	t.Parallel()

	kr, err := crypto.NewKeyring("k1", []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	tenantID := uuid.NewV7()
	providerID := llm.NewProviderID()

	// Round-trip versioned envelope and reject wrong AAD / corrupted / OAuth payload.
	ct, hint, err := domain.EncryptProviderSecret(kr, tenantID, providerID, crypto.NewBearer("sk-valid-secret-9999"))
	if err != nil || hint != "...9999" || len(ct) == 0 {
		t.Fatalf("EncryptProviderSecret = (len=%d, %q, %v)", len(ct), hint, err)
	}
	resolved, err := domain.DecryptProviderSecret(kr, tenantID, providerID, ct)
	if key, ok := resolved.APIKey(); err != nil || !ok || key.Reveal() != "sk-valid-secret-9999" {
		t.Fatalf("credential round trip failed: %v", err)
	}

	if cred, aadErr := domain.DecryptProviderSecret(kr, uuid.NewV7(), providerID, ct); !isErrCode(aadErr, llm.CodeProviderStoreFailed) || cred.Mode() != "" {
		t.Fatal("credential not bound to tenant")
	}
	if cred, aadErr := domain.DecryptProviderSecret(kr, tenantID, llm.NewProviderID(), ct); !isErrCode(aadErr, llm.CodeProviderStoreFailed) || cred.Mode() != "" {
		t.Fatal("credential not bound to provider")
	}
	if _, corruptErr := domain.DecryptProviderSecret(kr, tenantID, providerID, []byte("not-json")); !isErrCode(corruptErr, llm.CodeProviderStoreFailed) {
		t.Fatalf("corrupted ciphertext = %v, want %s", corruptErr, llm.CodeProviderStoreFailed)
	}

	// Sealed envelope with reserved kind=oauth must return CodeAuthUnsupported.
	oauthEnv, err := kr.Encrypt("llmrequests.provider.credential.v1", []byte(`{"version":1,"kind":"oauth"}`), tenantID.String()+"\x00"+providerID.UUID().String())
	if err != nil {
		t.Fatalf("encrypt synthetic oauth envelope: %v", err)
	}
	oauthCT, marshalErr := json.Marshal(oauthEnv)
	if marshalErr != nil {
		t.Fatalf("marshal synthetic oauth envelope: %v", marshalErr)
	}
	if _, oauthErr := domain.DecryptProviderSecret(kr, tenantID, providerID, oauthCT); !isErrCode(oauthErr, llm.CodeAuthUnsupported) {
		t.Fatalf("oauth envelope decrypt = %v, want %s", oauthErr, llm.CodeAuthUnsupported)
	}

	// Blank secret without keyring succeeds (used by AuthModeNone without encryption configured).
	if ctNil, h, nilErr := domain.EncryptProviderSecret(nil, tenantID, providerID, crypto.Bearer{}); nilErr != nil || ctNil != nil || h != "" {
		t.Fatalf("empty secret without keyring = (%v, %q, %v)", ctNil, h, nilErr)
	}

	for _, badKey := range []string{"sk-bad\r\nX-Injected: 1", "sk-bad\x00key", strings.Repeat("a", 4097)} {
		if _, _, encErr := domain.EncryptProviderSecret(kr, tenantID, providerID, crypto.NewBearer(badKey)); !isErrCode(encErr, llm.CodeProviderInvalidInput) {
			t.Fatal("invalid credential was not rejected with the expected code")
		}
	}

	for _, badModel := range []string{"gpt-5\r\n", "model\x00", strings.Repeat("m", 129)} {
		if _, modErr := domain.ValidateModelName(badModel, "model"); !isErrCode(modErr, llm.CodeProviderInvalidInput) {
			t.Fatalf("ValidateModelName(%q...) = %v, want %s", badModel[:min(12, len(badModel))], modErr, llm.CodeProviderInvalidInput)
		}
	}
}

func TestStoreCompactionStrategyAndCachedACPOptions(t *testing.T) {
	t.Parallel()

	// Both automatic and manual summaries can use a custom model.
	if _, err := domain.NormalizeAndValidateProtocolConfig(llm.ResponsesConfig{
		CompactionStrategy: &llm.CompactionStrategy{
			Mode:         llm.CompactionStrategyAuto,
			SummaryModel: "gpt-5-mini",
		},
	}, false); err != nil {
		t.Fatalf("Responses with auto CompactionStrategy failed: %v", err)
	}
	if _, err := domain.NormalizeAndValidateProtocolConfig(llm.DeepSeekResponsesConfig{
		CompactionStrategy: &llm.CompactionStrategy{
			Mode:         llm.CompactionStrategyDisabled,
			SummaryModel: "deepseek-flash",
		},
	}, false); err != nil {
		t.Fatalf("DeepSeek with disabled CompactionStrategy and SummaryModel failed: %v", err)
	}
	if _, err := domain.NormalizeAndValidateProtocolConfig(llm.GeminiInteractionsConfig{
		Store:              new(true),
		CompactionStrategy: &llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto, SummaryModel: "gemini-2.5-flash-lite"},
	}, false); err != nil {
		t.Fatalf("Gemini Interactions with Store and a custom summary model failed: %v", err)
	}
	if _, err := domain.UnmarshalProtocolConfig(llm.ProtocolResponses, []byte(`{"disable_native_compact":true}`)); !isErrCode(err, llm.CodeProviderStoreFailed) {
		t.Fatalf("UnmarshalProtocolConfig with removed disable_native_compact = %v, want %s", err, llm.CodeProviderStoreFailed)
	}

	invalidConfigs := []llm.ProtocolConfig{
		llm.ChatCompletionsConfig{},
		llm.ResponsesConfig{CompactionStrategy: &llm.CompactionStrategy{Mode: llm.CompactionStrategyMode("native")}},
		llm.ResponsesConfig{CompactionStrategy: &llm.CompactionStrategy{Mode: llm.CompactionStrategyMode("summary")}},
		llm.ResponsesConfig{CompactionStrategy: &llm.CompactionStrategy{Mode: llm.CompactionStrategyMode("bogus")}},
		llm.ResponsesConfig{CompactionStrategy: &llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto, SummaryModel: "bad\r\nmodel"}},
		llm.ACPConfig{EnvironmentID: "env-1", Command: "agy", CachedConfigOptions: []llm.ACPConfigOption{{ID: ""}}},
		llm.ACPConfig{EnvironmentID: "env-1", Command: "agy", CachedConfigOptions: []llm.ACPConfigOption{{ID: "dup"}, {ID: "dup"}}},
		llm.ACPConfig{EnvironmentID: "env-1", Command: "agy", CachedConfigOptions: []llm.ACPConfigOption{{
			ID:      "model",
			Choices: []llm.ACPConfigChoice{{Value: "a"}, {Value: "a"}},
		}}},
	}
	for i, bad := range invalidConfigs {
		if _, err := domain.NormalizeAndValidateProtocolConfig(bad, false); !isErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("invalidConfigs[%d] = %v, want %s", i, err, llm.CodeProviderInvalidInput)
		}
	}

	// Valid ACP cached_config_options normalizes cleanly and survives JSON round-trip.
	normACP, err := domain.NormalizeAndValidateProtocolConfig(llm.ACPConfig{
		EnvironmentID: "env-1",
		Command:       "agy",
		CachedConfigOptions: []llm.ACPConfigOption{
			{
				ID:           " model ",
				Name:         " Model ",
				Category:     " model ",
				CurrentValue: " neon ",
				Choices:      []llm.ACPConfigChoice{{Value: " neon ", Name: " Neon ", Description: " High quality "}},
			},
		},
	}, false)
	if err != nil {
		t.Fatalf("valid ACP cached_config_options failed: %v", err)
	}
	gotACP, ok := normACP.(llm.ACPConfig)
	if !ok || len(gotACP.CachedConfigOptions) != 1 || gotACP.CachedConfigOptions[0].ID != "model" || gotACP.CachedConfigOptions[0].Choices[0].Value != "neon" {
		t.Fatalf("unexpected normalized ACP cached_config_options: %#v", normACP)
	}
}

func isErrCode(err error, want string) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == want
}
