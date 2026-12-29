package transport

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"uuid"

	"google.golang.org/protobuf/proto"

	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

type providerUpdateStub struct {
	llm.Service
	input    llm.UpdateProviderInput
	discover bool
}

type modelSettingsStub struct {
	llm.Service
	createIn llm.CreateProviderInput
	updateIn llm.UpdateProviderInput
	provider llm.Provider
	page     llm.ProviderPage
	catalog  llm.ModelCatalog
}

func (s *providerUpdateStub) UpdateProvider(_ context.Context, in llm.UpdateProviderInput) (llm.Provider, bool, error) {
	s.input = in
	return llm.Provider{ID: in.ProviderID, DisplayName: "Saved", Config: llm.ResponsesConfig{}}, s.discover, nil
}

func TestUpdateProviderForwardsDiscoveryDecision(t *testing.T) {
	t.Parallel()
	tenant, id := uuid.NewV7(), llm.NewProviderID()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenant, public.PermProvidersWrite)
	for _, discover := range []bool{false, true} {
		svc := &providerUpdateStub{discover: discover}
		got, err := NewHandler(svc).UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{ProviderId: id.String(), Enabled: new(true)})
		if err != nil || svc.input.TenantID != tenant || svc.input.ProviderID != id {
			t.Fatalf("update target = %v/%v, err = %v", svc.input.TenantID, svc.input.ProviderID, err)
		}
		if got.GetProvider().GetDisplayName() != "Saved" || got.GetDiscoverModels() != discover {
			t.Fatalf("update response = %v, want saved provider and discover_models=%t", got, discover)
		}
	}
}

func TestFromProtoPolymorphicValidationAndACL(t *testing.T) {
	t.Parallel()

	// Reject nil payload on every Create and Update protocol_config branch as well as omitted Create config.
	for _, req := range []*llmrequestsv1.CreateProviderRequest{
		{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{}},
		{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_DeepSeekResponses{}},
		{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_ChatCompletions{}},
		{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Messages{}},
		{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_GeminiInteractions{}},
		{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Acp{}},
		{},
	} {
		_, err := fromProtoCreateProtocolConfig(req)
		requireInvalidInput(t, "create nil protocol_config", err)
	}

	pid := llm.NewProviderID().String()
	for _, req := range []*llmrequestsv1.UpdateProviderRequest{
		{ProviderId: pid, ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_Responses{}},
		{ProviderId: pid, ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_DeepSeekResponses{}},
		{ProviderId: pid, ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_ChatCompletions{}},
		{ProviderId: pid, ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_Messages{}},
		{ProviderId: pid, ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_GeminiInteractions{}},
		{ProviderId: pid, ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_Acp{}},
	} {
		_, err := buildUpdateProviderInput(uuid.NewV7(), req)
		requireInvalidInput(t, "update nil protocol_config", err)
	}

	// The list filter accepts UNSPECIFIED as no filter, maps each protocol, and rejects unknown values.
	for _, tc := range []struct {
		in   llmrequestsv1.Protocol
		want llm.Protocol
	}{
		{llmrequestsv1.Protocol_PROTOCOL_UNSPECIFIED, ""},
		{llmrequestsv1.Protocol_PROTOCOL_RESPONSES, llm.ProtocolResponses},
		{llmrequestsv1.Protocol_PROTOCOL_DEEP_SEEK_RESPONSES, llm.ProtocolDeepSeekResponses},
		{llmrequestsv1.Protocol_PROTOCOL_CHAT_COMPLETIONS, llm.ProtocolChatCompletions},
		{llmrequestsv1.Protocol_PROTOCOL_MESSAGES, llm.ProtocolMessages},
		{llmrequestsv1.Protocol_PROTOCOL_GEMINI_INTERACTIONS, llm.ProtocolGeminiInteractions},
		{llmrequestsv1.Protocol_PROTOCOL_ACP, llm.ProtocolACP},
	} {
		got, err := fromProtoProtocolFilter(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("fromProtoProtocolFilter(%v) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	_, err := fromProtoProtocolFilter(llmrequestsv1.Protocol(99))
	requireInvalidInput(t, "unknown protocol filter", err)

	// AuthMode ACL accepts UNSPECIFIED on Create, maps explicit modes, and rejects invalid/UNSPECIFIED on Update.
	if mode, modeErr := fromProtoCreateAuthMode(llmrequestsv1.AuthMode_AUTH_MODE_UNSPECIFIED); modeErr != nil || mode != "" {
		t.Fatalf("fromProtoCreateAuthMode(UNSPECIFIED) = (%q, %v), want (\"\", nil)", mode, modeErr)
	}
	for _, tc := range []struct {
		in   llmrequestsv1.AuthMode
		want llm.AuthMode
	}{
		{llmrequestsv1.AuthMode_AUTH_MODE_API_KEY, llm.AuthModeAPIKey},
		{llmrequestsv1.AuthMode_AUTH_MODE_NONE, llm.AuthModeNone},
		{llmrequestsv1.AuthMode_AUTH_MODE_OAUTH, llm.AuthModeOAuth},
	} {
		if got, e := fromProtoCreateAuthMode(tc.in); e != nil || got != tc.want {
			t.Fatalf("fromProtoCreateAuthMode(%v) = (%q, %v), want %q", tc.in, got, e, tc.want)
		}
		if got, e := fromProtoUpdateAuthMode(tc.in); e != nil || got != tc.want {
			t.Fatalf("fromProtoUpdateAuthMode(%v) = (%q, %v), want %q", tc.in, got, e, tc.want)
		}
	}
	_, err = fromProtoCreateAuthMode(llmrequestsv1.AuthMode(99))
	requireInvalidInput(t, "unknown create auth_mode", err)
	_, err = fromProtoUpdateAuthMode(llmrequestsv1.AuthMode_AUTH_MODE_UNSPECIFIED)
	requireInvalidInput(t, "unspecified update auth_mode", err)
	_, err = fromProtoUpdateAuthMode(llmrequestsv1.AuthMode(99))
	requireInvalidInput(t, "unknown update auth_mode", err)

	// UpdateProviderRequest distinguishes omitted vs explicit empty model_catalog.
	omitIn, err := buildUpdateProviderInput(uuid.NewV7(), &llmrequestsv1.UpdateProviderRequest{ProviderId: pid})
	if err != nil || omitIn.Models != nil || omitIn.AuthMode != nil || omitIn.Config != nil {
		t.Fatalf("omitted update fields = (%+v, %v), want nil Models/AuthMode/Config", omitIn, err)
	}
	emptyIn, err := buildUpdateProviderInput(uuid.NewV7(), &llmrequestsv1.UpdateProviderRequest{
		ProviderId: pid, ModelCatalog: &llmrequestsv1.ModelCatalog{},
	})
	if err != nil || emptyIn.Models == nil || len(*emptyIn.Models) != 0 {
		t.Fatalf("empty model_catalog = (%+v, %v)", emptyIn, err)
	}

	// SecretUpdate ACL enforces mutual exclusion and maps keep, replace, and clear transitions.
	_, err = fromProtoSecretUpdate(new("sk-key"), true)
	requireInvalidInput(t, "mutually exclusive secret update", err)
	for _, tc := range []struct {
		apiKey      *string
		clearSecret bool
		wantKind    llm.SecretUpdateKind
		wantSecret  string
	}{
		{nil, false, llm.SecretUpdateKeep, ""},
		{new("   "), false, llm.SecretUpdateKeep, ""},
		{new("sk-new"), false, llm.SecretUpdateReplace, "sk-new"},
		{nil, true, llm.SecretUpdateClear, ""},
	} {
		u, secErr := fromProtoSecretUpdate(tc.apiKey, tc.clearSecret)
		if secErr != nil || u.Kind() != tc.wantKind || u.Secret().Reveal() != tc.wantSecret {
			t.Fatalf("fromProtoSecretUpdate(%v, %v) = (%+v, %v), want kind=%v secret=%q", tc.apiKey, tc.clearSecret, u, secErr, tc.wantKind, tc.wantSecret)
		}
	}

	for _, mode := range []llmrequestsv1.CompactionStrategyMode{2, 3, 99} {
		_, err = fromProtoCreateProtocolConfig(&llmrequestsv1.CreateProviderRequest{
			ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Messages{
				Messages: &llmrequestsv1.MessagesProviderConfig{
					CompactionStrategy: &llmrequestsv1.CompactionStrategy{Mode: mode},
				},
			},
		})
		requireInvalidInput(t, "invalid compaction_strategy.mode", err)
	}
}

func TestProtocolConfigAndCapabilitiesRoundTrip(t *testing.T) {
	t.Parallel()

	httpTransport := llmrequestsv1.ProviderTransport_PROVIDER_TRANSPORT_HTTP
	acpTransport := llmrequestsv1.ProviderTransport_PROVIDER_TRANSPORT_DEVICE_ACP
	openAIResponsesCaps := &llmrequestsv1.ProviderCapabilities{
		Transport: httpTransport, SupportsEncryptedReasoning: true, SupportsDeveloperRole: true,
	}

	roundTrip := func(name string, req *llmrequestsv1.CreateProviderRequest, wantProto llm.Protocol, auth llm.AuthMode, wantCaps *llmrequestsv1.ProviderCapabilities) *llmrequestsv1.LlmProvider {
		t.Helper()
		cfg, err := fromProtoCreateProtocolConfig(req)
		if err != nil || cfg.Protocol() != wantProto {
			t.Fatalf("%s: fromProtoCreateProtocolConfig = (%#v, %v), want %q", name, cfg, err, wantProto)
		}
		out := toProtoProvider(llm.Provider{
			ID: llm.NewProviderID(), TenantID: uuid.NewV7(), Config: cfg,
			AuthMode: auth, Enabled: true,
		})
		if out.GetAuthMode() != toProtoAuthMode(auth) {
			t.Fatalf("%s: unexpected metadata auth=%v", name, out.GetAuthMode())
		}
		assertProtoEqual(t, name+" capabilities", out.GetCapabilities(), wantCaps)
		return out
	}

	respCfg := &llmrequestsv1.ResponsesProviderConfig{
		BaseUrl: "https://api.example.com/v1", DefaultModel: "gpt-5", Organization: "org-1",
		CompactionStrategy: &llmrequestsv1.CompactionStrategy{Mode: llmrequestsv1.CompactionStrategyMode_COMPACTION_STRATEGY_MODE_AUTO, SummaryModel: "gpt-5-mini"},
	}
	assertProtoEqual(t, "responses", roundTrip("responses", &llmrequestsv1.CreateProviderRequest{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{Responses: respCfg}}, llm.ProtocolResponses, llm.AuthModeAPIKey, openAIResponsesCaps).GetResponses(), respCfg)

	deepSeekCfg := &llmrequestsv1.DeepSeekResponsesProviderConfig{
		BaseUrl: "https://api.example.com/v1", DefaultModel: "deepseek-flash",
		CompactionStrategy: &llmrequestsv1.CompactionStrategy{Mode: llmrequestsv1.CompactionStrategyMode_COMPACTION_STRATEGY_MODE_DISABLED},
	}
	assertProtoEqual(t, "deep_seek_responses", roundTrip("deep_seek_responses", &llmrequestsv1.CreateProviderRequest{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_DeepSeekResponses{DeepSeekResponses: deepSeekCfg}}, llm.ProtocolDeepSeekResponses, llm.AuthModeAPIKey, &llmrequestsv1.ProviderCapabilities{Transport: httpTransport, SupportsDeveloperRole: true}).GetDeepSeekResponses(), deepSeekCfg)

	chatCfg := &llmrequestsv1.ChatCompletionsProviderConfig{
		BaseUrl: "https://api.example.com/v1", DefaultModel: "custom-model", Organization: "org-chat", SystemForDeveloper: true,
	}
	assertProtoEqual(t, "chat_completions", roundTrip("chat_completions", &llmrequestsv1.CreateProviderRequest{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_ChatCompletions{ChatCompletions: chatCfg}}, llm.ProtocolChatCompletions, llm.AuthModeAPIKey, &llmrequestsv1.ProviderCapabilities{Transport: httpTransport}).GetChatCompletions(), chatCfg)

	msgCfg := &llmrequestsv1.MessagesProviderConfig{DefaultModel: "claude-sonnet-4-5", ApiVersion: "2023-06-01", BetaHeaders: []string{"prompt-caching-2024-07-31"}}
	assertProtoEqual(t, "messages", roundTrip("messages", &llmrequestsv1.CreateProviderRequest{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Messages{Messages: msgCfg}}, llm.ProtocolMessages, llm.AuthModeAPIKey, &llmrequestsv1.ProviderCapabilities{Transport: httpTransport}).GetMessages(), msgCfg)

	gemInterCfg := &llmrequestsv1.GeminiInteractionsProviderConfig{DefaultModel: "gemini-2.5-pro", Store: new(true)}
	assertProtoEqual(t, "gemini_interactions", roundTrip("gemini_interactions", &llmrequestsv1.CreateProviderRequest{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_GeminiInteractions{GeminiInteractions: gemInterCfg}}, llm.ProtocolGeminiInteractions, llm.AuthModeAPIKey, &llmrequestsv1.ProviderCapabilities{Transport: httpTransport, SupportsContinuation: true, SupportsStore: true}).GetGeminiInteractions(), gemInterCfg)

	acpCfg := &llmrequestsv1.AcpProviderConfig{
		EnvironmentId: "macbook", Command: "agy", Args: []string{"--acp"},
		DefaultConfigOverrides: map[string]string{"model": "gemini-4-neon"},
		CachedConfigOptions: []*llmrequestsv1.AcpConfigOption{{
			Id: "reasoning", Name: "Reasoning", Category: "thinking", CurrentValue: "high",
			Choices: []*llmrequestsv1.AcpConfigChoice{{Value: "high", Name: "High", Description: "Deep reasoning"}},
		}},
	}
	assertProtoEqual(t, "acp", roundTrip("acp", &llmrequestsv1.CreateProviderRequest{ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Acp{Acp: acpCfg}}, llm.ProtocolACP, llm.AuthModeNone, &llmrequestsv1.ProviderCapabilities{Transport: acpTransport, SupportsContinuation: true}).GetAcp(), acpCfg)

	// Update zero-value ChatCompletions and pointer ProtocolConfig preserve canonical config and capability mapping.
	chatUpdateIn, err := buildUpdateProviderInput(uuid.NewV7(), &llmrequestsv1.UpdateProviderRequest{
		ProviderId:     llm.NewProviderID().String(),
		ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_ChatCompletions{ChatCompletions: &llmrequestsv1.ChatCompletionsProviderConfig{}},
	})
	if err != nil || chatUpdateIn.Config.Protocol() != llm.ProtocolChatCompletions {
		t.Fatalf("zero ChatCompletions update = (%+v, %v)", chatUpdateIn.Config, err)
	}
	zeroChatOut := toProtoProvider(llm.Provider{ID: llm.NewProviderID(), TenantID: uuid.NewV7(), Config: chatUpdateIn.Config, AuthMode: llm.AuthModeAPIKey, Enabled: true})
	assertProtoEqual(t, "zero chat capabilities", zeroChatOut.GetCapabilities(), &llmrequestsv1.ProviderCapabilities{Transport: httpTransport, SupportsDeveloperRole: true})

	ptrOut := toProtoProvider(llm.Provider{
		ID: llm.NewProviderID(), TenantID: uuid.NewV7(), Config: &llm.ResponsesConfig{DefaultModel: "gpt-5"},
		AuthMode: llm.AuthModeAPIKey, HasSecret: true, Enabled: true,
	})
	assertProtoEqual(t, "pointer responses config", ptrOut.GetResponses(), &llmrequestsv1.ResponsesProviderConfig{DefaultModel: "gpt-5"})
	assertProtoEqual(t, "pointer responses capabilities", ptrOut.GetCapabilities(), openAIResponsesCaps)
}

func requireInvalidInput(t *testing.T, label string, err error) {
	t.Helper()
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeProviderInvalidInput {
		t.Fatalf("%s: expected %s, got %v", label, llm.CodeProviderInvalidInput, err)
	}
}

func assertProtoEqual(t *testing.T, label string, got, want proto.Message) {
	t.Helper()
	if !proto.Equal(got, want) {
		t.Fatalf("%s: got %+v, want %+v", label, got, want)
	}
}

func (s *modelSettingsStub) CreateProvider(_ context.Context, in llm.CreateProviderInput) (llm.Provider, error) {
	s.createIn = in
	out := s.provider
	if out.ID.IsZero() {
		out.ID = llm.NewProviderID()
	}
	if out.Config == nil {
		out.Config = in.Config
	}
	return out, nil
}

func (s *modelSettingsStub) UpdateProvider(_ context.Context, in llm.UpdateProviderInput) (llm.Provider, bool, error) {
	s.updateIn = in
	return s.provider, false, nil
}

func (s *modelSettingsStub) GetProvider(context.Context, uuid.UUID, llm.ProviderID) (llm.Provider, error) {
	return s.provider, nil
}

func (s *modelSettingsStub) ListProviders(context.Context, llm.ListProvidersParams) (llm.ProviderPage, error) {
	return s.page, nil
}

func (s *modelSettingsStub) ListModels(context.Context, uuid.UUID, llm.ProviderID) (llm.ModelCatalog, error) {
	return s.catalog, nil
}

func TestModelSettingsCreateAndUpdatePreserveRawValues(t *testing.T) {
	t.Parallel()
	tenant, pid := uuid.NewV7(), llm.NewProviderID()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenant, public.PermProvidersWrite)

	rawProto := &llmrequestsv1.ModelSettings{
		ExtraModelIds: []string{"Vendor/Alpha", " Vendor/Alpha ", "Vendor/Alpha", ""},
		ModelOverrides: []*llmrequestsv1.ModelOverrideRule{
			{
				Pattern:         "Vendor/*",
				ContextWindow:   new(int64(-1)),
				MaxOutputTokens: new(int64(0)),
				Effort: &llmrequestsv1.ModelEffort{
					SupportedLevels: []string{"bad", "low", "low"},
					DefaultLevel:    "unknown",
				},
				ServiceTiers: []string{"priority", "bogus", ""},
			},
			{
				Pattern: "Vendor/*",
				Effort:  &llmrequestsv1.ModelEffort{},
			},
		},
	}
	wantDomain := &llm.ModelSettings{
		ExtraModelIDs: []string{"Vendor/Alpha", " Vendor/Alpha ", "Vendor/Alpha", ""},
		ModelOverrides: []llm.ModelOverrideRule{
			{
				Pattern:         "Vendor/*",
				ContextWindow:   new(int64(-1)),
				MaxOutputTokens: new(int64(0)),
				Effort: &llm.ModelEffort{
					SupportedLevels: []llm.ReasoningEffort{"bad", "low", "low"},
					DefaultLevel:    "unknown",
				},
				ServiceTiers: []llm.ServiceTier{"priority", "bogus", ""},
			},
			{
				Pattern: "Vendor/*",
				Effort:  &llm.ModelEffort{},
			},
		},
	}
	resolvedModels := []llm.ModelSpec{{ID: "Vendor/Alpha", ContextWindow: new(int64(256000))}}

	// CreateProvider forwards raw non-Responses service_tiers and invalid rules untouched,
	// and echoes the domain-resolved models separately from model_settings.
	svc := &modelSettingsStub{
		provider: llm.Provider{
			ID:            pid,
			TenantID:      tenant,
			Config:        llm.MessagesConfig{DefaultModel: "claude-sonnet-4-5"},
			Models:        resolvedModels,
			ModelSettings: wantDomain,
			AuthMode:      llm.AuthModeAPIKey,
			Enabled:       true,
		},
	}
	createResp, err := NewHandler(svc).CreateProvider(ctx, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Proxy",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Messages{
			Messages: &llmrequestsv1.MessagesProviderConfig{DefaultModel: "claude-sonnet-4-5"},
		},
		ModelSettings: rawProto,
	})
	if err != nil {
		t.Fatalf("CreateProvider unexpected error: %v", err)
	}
	if !reflect.DeepEqual(svc.createIn.ModelSettings, wantDomain) {
		t.Fatalf("CreateProvider ModelSettings = %#v, want %#v", svc.createIn.ModelSettings, wantDomain)
	}
	assertProtoEqual(t, "create response model_settings", createResp.GetProvider().GetModelSettings(), rawProto)
	assertProtoEqual(t, "create response resolved model", createResp.GetProvider().GetModels()[0], &llmrequestsv1.ModelSpec{
		Id: "Vendor/Alpha", ContextWindow: new(int64(256000)),
	})

	// CreateProvider also forwards non-nil model_settings on ACP so the domain validates it.
	acpSvc := &modelSettingsStub{}
	if _, err = NewHandler(acpSvc).CreateProvider(ctx, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "ACP",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Acp{
			Acp: &llmrequestsv1.AcpProviderConfig{EnvironmentId: "wks_1", Command: "agent"},
		},
		ModelSettings: &llmrequestsv1.ModelSettings{ExtraModelIds: []string{"m1"}},
	}); err != nil {
		t.Fatalf("CreateProvider ACP unexpected error: %v", err)
	}
	if acpSvc.createIn.ModelSettings == nil || !reflect.DeepEqual(acpSvc.createIn.ModelSettings.ExtraModelIDs, []string{"m1"}) {
		t.Fatalf("CreateProvider ACP ModelSettings = %#v, want [m1]", acpSvc.createIn.ModelSettings)
	}

	// UpdateProvider distinguishes omitted (nil) from explicit empty (&ModelSettings{}) and raw rules.
	omitIn, err := buildUpdateProviderInput(tenant, &llmrequestsv1.UpdateProviderRequest{ProviderId: pid.String()})
	if err != nil || omitIn.ModelSettings != nil {
		t.Fatalf("omitted model_settings = (%#v, %v), want (nil, nil)", omitIn.ModelSettings, err)
	}
	emptyIn, err := buildUpdateProviderInput(tenant, &llmrequestsv1.UpdateProviderRequest{
		ProviderId:    pid.String(),
		ModelSettings: &llmrequestsv1.ModelSettings{},
	})
	if err != nil || emptyIn.ModelSettings == nil || len(emptyIn.ModelSettings.ExtraModelIDs) != 0 || len(emptyIn.ModelSettings.ModelOverrides) != 0 {
		t.Fatalf("empty model_settings = (%#v, %v), want non-nil empty struct", emptyIn.ModelSettings, err)
	}
	updateSvc := &modelSettingsStub{
		provider: llm.Provider{
			ID:            pid,
			TenantID:      tenant,
			Config:        llm.ResponsesConfig{},
			ModelSettings: &llm.ModelSettings{},
		},
	}
	updateResp, err := NewHandler(updateSvc).UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId:    pid.String(),
		ModelSettings: rawProto,
	})
	if err != nil {
		t.Fatalf("UpdateProvider unexpected error: %v", err)
	}
	if !reflect.DeepEqual(updateSvc.updateIn.ModelSettings, wantDomain) {
		t.Fatalf("UpdateProvider ModelSettings = %#v, want %#v", updateSvc.updateIn.ModelSettings, wantDomain)
	}
	if updateResp.GetProvider().GetModelSettings() == nil {
		t.Fatal("UpdateProvider response dropped non-nil empty model_settings")
	}

	// Reject nil items inside model_overrides on both Create and Update instead of silently dropping them.
	for _, tc := range []struct {
		name string
		in   *llmrequestsv1.ModelSettings
	}{
		{"only nil", &llmrequestsv1.ModelSettings{ModelOverrides: []*llmrequestsv1.ModelOverrideRule{nil}}},
		{"nil after valid rule", &llmrequestsv1.ModelSettings{ModelOverrides: []*llmrequestsv1.ModelOverrideRule{{Pattern: "a/*"}, nil}}},
	} {
		_, err = fromProtoModelSettings(tc.in)
		requireInvalidInput(t, "fromProtoModelSettings "+tc.name, err)
		_, err = buildUpdateProviderInput(tenant, &llmrequestsv1.UpdateProviderRequest{ProviderId: pid.String(), ModelSettings: tc.in})
		requireInvalidInput(t, "update "+tc.name, err)
		_, err = NewHandler(&modelSettingsStub{}).CreateProvider(ctx, &llmrequestsv1.CreateProviderRequest{
			ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{Responses: &llmrequestsv1.ResponsesProviderConfig{}},
			ModelSettings:  tc.in,
		})
		requireInvalidInput(t, "create "+tc.name, err)
	}
}

func TestModelSettingsReadAndCatalogProjection(t *testing.T) {
	t.Parallel()
	tenant, pid := uuid.NewV7(), llm.NewProviderID()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenant, public.PermProvidersRead)

	settings := &llm.ModelSettings{
		ExtraModelIDs: []string{"custom/model"},
		ModelOverrides: []llm.ModelOverrideRule{{
			Pattern:         "custom/*",
			ContextWindow:   new(int64(128000)),
			MaxOutputTokens: new(int64(8192)),
			Effort:          &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{"low", "high"}, DefaultLevel: "high"},
			ServiceTiers:    []llm.ServiceTier{"priority"},
		}},
	}
	wantProto := &llmrequestsv1.ModelSettings{
		ExtraModelIds: []string{"custom/model"},
		ModelOverrides: []*llmrequestsv1.ModelOverrideRule{{
			Pattern:         "custom/*",
			ContextWindow:   new(int64(128000)),
			MaxOutputTokens: new(int64(8192)),
			Effort:          &llmrequestsv1.ModelEffort{SupportedLevels: []string{"low", "high"}, DefaultLevel: "high"},
			ServiceTiers:    []string{"priority"},
		}},
	}
	p := llm.Provider{
		ID:            pid,
		TenantID:      tenant,
		Config:        llm.ResponsesConfig{DefaultModel: "custom/model"},
		Models:        []llm.ModelSpec{{ID: "custom/model", ContextWindow: new(int64(128000))}},
		ModelSettings: settings,
		Enabled:       true,
	}
	pEmpty := llm.Provider{
		ID:            llm.NewProviderID(),
		TenantID:      tenant,
		Config:        llm.ResponsesConfig{},
		ModelSettings: &llm.ModelSettings{},
	}
	pNil := llm.Provider{
		ID:       llm.NewProviderID(),
		TenantID: tenant,
		Config:   llm.ResponsesConfig{},
	}
	svc := &modelSettingsStub{
		provider: p,
		page:     llm.ProviderPage{Items: []llm.Provider{p, pEmpty, pNil}},
		catalog: llm.HTTPModelCatalog{
			DefaultModel:  "custom/model",
			Models:        p.Models,
			ModelSettings: settings,
		},
	}
	h := NewHandler(svc)

	getResp, err := h.GetProvider(ctx, &llmrequestsv1.GetProviderRequest{ProviderId: pid.String()})
	if err != nil {
		t.Fatalf("GetProvider error: %v", err)
	}
	assertProtoEqual(t, "GetProvider model_settings", getResp.GetProvider().GetModelSettings(), wantProto)

	listResp, err := h.ListProviders(ctx, &llmrequestsv1.ListProvidersRequest{})
	if err != nil || len(listResp.GetItems()) != 3 {
		t.Fatalf("ListProviders = (%d items, %v)", len(listResp.GetItems()), err)
	}
	assertProtoEqual(t, "ListProviders[0] model_settings", listResp.GetItems()[0].GetModelSettings(), wantProto)
	if listResp.GetItems()[1].GetModelSettings() == nil {
		t.Fatal("ListProviders[1] dropped non-nil empty model_settings")
	}
	if listResp.GetItems()[2].GetModelSettings() != nil {
		t.Fatalf("ListProviders[2] synthesized model_settings: %+v", listResp.GetItems()[2].GetModelSettings())
	}

	// HTTP catalog returns model_settings alongside resolved models, even when models is nil.
	catResp, err := h.GetModelCatalog(ctx, &llmrequestsv1.GetModelCatalogRequest{ProviderId: pid.String()})
	if err != nil {
		t.Fatalf("GetModelCatalog HTTP error: %v", err)
	}
	assertProtoEqual(t, "GetModelCatalog HTTP model_settings", catResp.GetHttp().GetModelSettings(), wantProto)
	assertProtoEqual(t, "GetModelCatalog HTTP model", catResp.GetHttp().GetCatalog().GetModels()[0], &llmrequestsv1.ModelSpec{
		Id: "custom/model", ContextWindow: new(int64(128000)),
	})

	svc.catalog = llm.HTTPModelCatalog{ModelSettings: &llm.ModelSettings{}}
	emptyCatResp, err := h.GetModelCatalog(ctx, &llmrequestsv1.GetModelCatalogRequest{ProviderId: pid.String()})
	if err != nil {
		t.Fatalf("GetModelCatalog empty HTTP error: %v", err)
	}
	if emptyCatResp.GetHttp().GetCatalog() != nil || emptyCatResp.GetHttp().GetModelSettings() == nil {
		t.Fatalf("GetModelCatalog empty HTTP = %+v, want nil catalog and non-nil empty model_settings", emptyCatResp.GetHttp())
	}

	// ACP catalog stays free of model_settings.
	svc.catalog = llm.ACPModelCatalog{DefaultModel: "acp-model"}
	acpCatResp, err := h.GetModelCatalog(ctx, &llmrequestsv1.GetModelCatalogRequest{ProviderId: pid.String()})
	if err != nil {
		t.Fatalf("GetModelCatalog ACP error: %v", err)
	}
	if acpCatResp.GetAcp() == nil || acpCatResp.GetHttp() != nil {
		t.Fatalf("GetModelCatalog ACP = %+v", acpCatResp)
	}
}
