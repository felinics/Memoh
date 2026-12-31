package transport

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
	"uuid"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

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
	createIn  llm.CreateProviderInput
	updateIn  llm.UpdateProviderInput
	refreshIn llm.RefreshModelCatalogInput
	provider  llm.Provider
	page      llm.ProviderPage
	catalog   llm.ModelCatalog
	refresh   llm.RefreshModelCatalogResult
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
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindInvalidInput || ae.Code != llm.CodeProviderInvalidInput {
		t.Fatalf("%s: expected KindInvalidInput/%s, got %v", label, llm.CodeProviderInvalidInput, err)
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

func (s *modelSettingsStub) RefreshModelCatalog(_ context.Context, in llm.RefreshModelCatalogInput) (llm.RefreshModelCatalogResult, error) {
	s.refreshIn = in
	return s.refresh, nil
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

func TestModelSpecAndOverrideRulePresenceAndRoundTrip(t *testing.T) {
	t.Parallel()

	// ModelSpec preserves all new token/compaction limits and nil vs explicit false booleans across wire round-trip.
	inSpecs := []*llmrequestsv1.ModelSpec{
		{
			Id:                            "gpt-5",
			DisplayName:                   "GPT-5",
			ContextWindow:                 new(int64(400000)),
			InputTokenLimit:               new(int64(272000)),
			MaxOutputTokens:               new(int64(128000)),
			EffectiveContextWindowPercent: new(int32(85)),
			AutoCompactionTokenLimit:      new(int64(220000)),
			SupportsTools:                 new(false),
			SupportsReasoning:             new(true),
			SupportsVision:                nil,
			Effort: &llmrequestsv1.ModelEffort{
				SupportedLevels: []string{"low", "high"},
				DefaultLevel:    "high",
			},
			ServiceTiers: []string{"priority"},
		},
		{
			Id:                            "minimal-zero",
			InputTokenLimit:               new(int64(0)),
			EffectiveContextWindowPercent: new(int32(0)),
			AutoCompactionTokenLimit:      new(int64(0)),
			SupportsTools:                 nil,
			SupportsReasoning:             new(false),
			SupportsVision:                new(false),
		},
	}
	domainSpecs, err := fromProtoModelSpecs(inSpecs)
	if err != nil {
		t.Fatalf("fromProtoModelSpecs unexpected error: %v", err)
	}
	// Mutating caller pointers after conversion must not alias domain specs.
	*inSpecs[0].InputTokenLimit = 999
	if domainSpecs[0].InputTokenLimit == nil || *domainSpecs[0].InputTokenLimit != 272000 {
		t.Fatalf("InputTokenLimit aliased or lost: %v", domainSpecs[0].InputTokenLimit)
	}
	if domainSpecs[0].SupportsTools == nil || *domainSpecs[0].SupportsTools != false {
		t.Fatalf("explicit false SupportsTools lost: %v", domainSpecs[0].SupportsTools)
	}
	if domainSpecs[0].SupportsVision != nil {
		t.Fatalf("omitted SupportsVision became non-nil: %v", *domainSpecs[0].SupportsVision)
	}
	if domainSpecs[1].SupportsTools != nil || domainSpecs[1].SupportsReasoning == nil || *domainSpecs[1].SupportsReasoning != false {
		t.Fatalf("minimal-zero booleans = tools:%v reasoning:%v", domainSpecs[1].SupportsTools, domainSpecs[1].SupportsReasoning)
	}
	*inSpecs[0].InputTokenLimit = 272000

	outSpecs := toProtoModelSpecs(domainSpecs)
	for i := range inSpecs {
		assertProtoEqual(t, "ModelSpec round-trip", outSpecs[i], inSpecs[i])
	}

	// ModelOverrideRule round-trips legacy rules, new rules, all 12 clear fields, disable action,
	// omitted vs explicit empty slices (&[]T{}), explicit false booleans, and explicit empty strings.
	allClearProto := []llmrequestsv1.ModelOverrideClearField{
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_CONTEXT_WINDOW,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_INPUT_TOKEN_LIMIT,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_MAX_OUTPUT_TOKENS,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_EFFECTIVE_CONTEXT_WINDOW_PERCENT,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_AUTO_COMPACTION_TOKEN_LIMIT,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_DISPLAY_NAME,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_SUPPORTS_TOOLS,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_SUPPORTS_REASONING,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_SUPPORTS_VISION,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_EFFORT_LEVELS,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_DEFAULT_EFFORT,
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_SERVICE_TIERS,
	}
	allClearDomain := []llm.ModelOverrideClearField{
		llm.ModelOverrideClearContextWindow,
		llm.ModelOverrideClearInputTokenLimit,
		llm.ModelOverrideClearMaxOutputTokens,
		llm.ModelOverrideClearEffectiveContextWindowPercent,
		llm.ModelOverrideClearAutoCompactionTokenLimit,
		llm.ModelOverrideClearDisplayName,
		llm.ModelOverrideClearSupportsTools,
		llm.ModelOverrideClearSupportsReasoning,
		llm.ModelOverrideClearSupportsVision,
		llm.ModelOverrideClearEffortLevels,
		llm.ModelOverrideClearDefaultEffort,
		llm.ModelOverrideClearServiceTiers,
	}

	settingsProto := &llmrequestsv1.ModelSettings{
		ExtraModelIds: []string{"custom/exact*id"},
		ModelOverrides: []*llmrequestsv1.ModelOverrideRule{
			{
				Pattern:         "legacy/*",
				ContextWindow:   new(int64(128000)),
				MaxOutputTokens: new(int64(8192)),
				Effort:          &llmrequestsv1.ModelEffort{SupportedLevels: []string{"low", "high"}, DefaultLevel: "high"},
				ServiceTiers:    []string{"priority"},
			},
			{
				Pattern: "custom/exact*id",
				Literal: true,
				Set: &llmrequestsv1.ModelOverrideSet{
					ContextWindow:                 new(int64(400000)),
					InputTokenLimit:               new(int64(272000)),
					MaxOutputTokens:               new(int64(128000)),
					EffectiveContextWindowPercent: new(int32(90)),
					AutoCompactionTokenLimit:      new(int64(200000)),
					DisplayName:                   new(""),
					SupportsTools:                 new(false),
					SupportsReasoning:             new(true),
					SupportsVision:                nil,
					EffortLevels:                  &llmrequestsv1.EffortLevels{},
					DefaultEffort:                 new(""),
					ServiceTiers:                  &llmrequestsv1.ServiceTierList{},
				},
				Clear:  allClearProto,
				Member: llmrequestsv1.ModelMemberAction_MODEL_MEMBER_ACTION_DISABLE,
			},
			{
				Pattern: "omitted-vs-populated",
				Set: &llmrequestsv1.ModelOverrideSet{
					EffortLevels:  nil,
					DefaultEffort: new("medium"),
					ServiceTiers:  &llmrequestsv1.ServiceTierList{Values: []string{"priority", "flex"}},
				},
			},
			{
				Pattern: "empty-set",
				Set:     &llmrequestsv1.ModelOverrideSet{},
			},
		},
	}

	wireBytes, err := proto.Marshal(settingsProto)
	if err != nil {
		t.Fatalf("proto.Marshal ModelSettings error: %v", err)
	}
	var decodedProto llmrequestsv1.ModelSettings
	if err = proto.Unmarshal(wireBytes, &decodedProto); err != nil {
		t.Fatalf("proto.Unmarshal ModelSettings error: %v", err)
	}

	domainSettings, err := fromProtoModelSettings(&decodedProto)
	if err != nil {
		t.Fatalf("fromProtoModelSettings unexpected error: %v", err)
	}
	if len(domainSettings.ModelOverrides) != 4 {
		t.Fatalf("override count = %d, want 4", len(domainSettings.ModelOverrides))
	}

	legacyRule := domainSettings.ModelOverrides[0]
	if legacyRule.Literal || legacyRule.Set != nil || len(legacyRule.Clear) != 0 || legacyRule.Member != llm.ModelMemberActionNone {
		t.Fatalf("legacy rule gained unexpected new fields: %+v", legacyRule)
	}

	fullRule := domainSettings.ModelOverrides[1]
	if !fullRule.Literal || fullRule.Member != llm.ModelMemberActionDisable {
		t.Fatalf("full rule literal/member = (%t, %q), want (true, disable)", fullRule.Literal, fullRule.Member)
	}
	if !reflect.DeepEqual(fullRule.Clear, allClearDomain) {
		t.Fatalf("full rule clear = %#v, want %#v", fullRule.Clear, allClearDomain)
	}
	if fullRule.Set == nil {
		t.Fatal("full rule set is nil")
	}
	if fullRule.Set.DisplayName == nil || *fullRule.Set.DisplayName != "" {
		t.Fatalf("explicit empty DisplayName lost: %v", fullRule.Set.DisplayName)
	}
	if fullRule.Set.SupportsTools == nil || *fullRule.Set.SupportsTools != false {
		t.Fatalf("explicit false SupportsTools lost: %v", fullRule.Set.SupportsTools)
	}
	if fullRule.Set.SupportsReasoning == nil || *fullRule.Set.SupportsReasoning != true {
		t.Fatalf("explicit true SupportsReasoning lost: %v", fullRule.Set.SupportsReasoning)
	}
	if fullRule.Set.SupportsVision != nil {
		t.Fatalf("omitted SupportsVision became non-nil: %v", *fullRule.Set.SupportsVision)
	}
	if fullRule.Set.EffortLevels == nil || *fullRule.Set.EffortLevels == nil || len(*fullRule.Set.EffortLevels) != 0 {
		t.Fatalf("explicit empty EffortLevels = %#v, want &[]ReasoningEffort{}", fullRule.Set.EffortLevels)
	}
	if fullRule.Set.DefaultEffort == nil || *fullRule.Set.DefaultEffort != "" {
		t.Fatalf("explicit empty DefaultEffort lost: %v", fullRule.Set.DefaultEffort)
	}
	if fullRule.Set.ServiceTiers == nil || *fullRule.Set.ServiceTiers == nil || len(*fullRule.Set.ServiceTiers) != 0 {
		t.Fatalf("explicit empty ServiceTiers = %#v, want &[]ServiceTier{}", fullRule.Set.ServiceTiers)
	}

	omittedRule := domainSettings.ModelOverrides[2]
	if omittedRule.Set == nil || omittedRule.Set.EffortLevels != nil {
		t.Fatalf("omitted EffortLevels = %#v, want nil", omittedRule.Set)
	}
	if omittedRule.Set.ServiceTiers == nil || !reflect.DeepEqual(*omittedRule.Set.ServiceTiers, []llm.ServiceTier{"priority", "flex"}) {
		t.Fatalf("populated ServiceTiers = %#v", omittedRule.Set.ServiceTiers)
	}

	emptySetRule := domainSettings.ModelOverrides[3]
	if emptySetRule.Set == nil {
		t.Fatal("non-nil empty ModelOverrideSet became nil")
	}

	roundTrippedProto := toProtoModelSettings(domainSettings)
	roundTrippedBytes, err := proto.Marshal(roundTrippedProto)
	if err != nil {
		t.Fatalf("proto.Marshal round-tripped settings error: %v", err)
	}
	var finalProto llmrequestsv1.ModelSettings
	if err = proto.Unmarshal(roundTrippedBytes, &finalProto); err != nil {
		t.Fatalf("proto.Unmarshal round-tripped settings error: %v", err)
	}
	assertProtoEqual(t, "ModelSettings wire round-trip", &finalProto, settingsProto)
	if finalProto.GetModelOverrides()[1].GetSet().GetEffortLevels() == nil {
		t.Fatal("wire round-trip dropped empty EffortLevels presence")
	}
	if finalProto.GetModelOverrides()[1].GetSet().GetServiceTiers() == nil {
		t.Fatal("wire round-trip dropped empty ServiceTierList presence")
	}
	if finalProto.GetModelOverrides()[2].GetSet().GetEffortLevels() != nil {
		t.Fatal("wire round-trip synthesized omitted EffortLevels")
	}
}

func TestCatalogStateProjectionAndNullVsEmptyCatalog(t *testing.T) {
	t.Parallel()
	tenant, pid := uuid.NewV7(), llm.NewProviderID()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenant, public.PermProvidersRead)
	createdAt := time.Date(2026, 12, 31, 10, 20, 30, 123456000, time.UTC)
	updatedAt := time.Date(2026, 12, 31, 11, 22, 33, 654321000, time.FixedZone("UTC+8", 8*3600))

	// Null catalog (open) vs empty authoritative catalog (empty) on Provider view and CatalogState mapping.
	openProv := toProtoProvider(llm.Provider{
		ID: pid, TenantID: tenant, Config: llm.ResponsesConfig{},
		Models: nil, CatalogState: llm.CatalogManagementLegacy,
		CreatedAt: createdAt, UpdatedAt: updatedAt,
	})
	if openProv.GetHasModelCatalog() || openProv.GetCatalogState() != llmrequestsv1.CatalogManagementState_CATALOG_MANAGEMENT_STATE_LEGACY {
		t.Fatalf("openProv catalog flags = (has=%t, state=%v)", openProv.GetHasModelCatalog(), openProv.GetCatalogState())
	}
	if got := openProv.GetUpdatedAt().AsTime(); !got.Equal(updatedAt) || got.Nanosecond() != 654321000 {
		t.Fatalf("openProv UpdatedAt = %v (ns=%d), want %v (ns=654321000)", got, got.Nanosecond(), updatedAt)
	}

	emptyProv := toProtoProvider(llm.Provider{
		ID: pid, TenantID: tenant, Config: llm.ResponsesConfig{},
		Models: []llm.ModelSpec{}, CatalogState: llm.CatalogManagementLayered,
	})
	if !emptyProv.GetHasModelCatalog() || len(emptyProv.GetModels()) != 0 || emptyProv.GetCatalogState() != llmrequestsv1.CatalogManagementState_CATALOG_MANAGEMENT_STATE_LAYERED {
		t.Fatalf("emptyProv = (has=%t, models=%d, state=%v)", emptyProv.GetHasModelCatalog(), len(emptyProv.GetModels()), emptyProv.GetCatalogState())
	}

	acpProv := toProtoProvider(llm.Provider{
		ID: pid, TenantID: tenant, Config: llm.ACPConfig{EnvironmentID: "wks_1", Command: "agent"},
	})
	if acpProv.GetHasModelCatalog() || acpProv.GetCatalogState() != llmrequestsv1.CatalogManagementState_CATALOG_MANAGEMENT_STATE_UNSPECIFIED {
		t.Fatalf("acpProv = (has=%t, state=%v)", acpProv.GetHasModelCatalog(), acpProv.GetCatalogState())
	}

	// GetModelCatalog distinguishes null catalog (open) from empty authoritative catalog (empty),
	// and maps Projection admission, management_state, known_models, and all provenance sources.
	svc := &modelSettingsStub{
		catalog: llm.HTTPModelCatalog{
			DefaultModel: "gpt-5",
			Models:       nil,
			Projection: &llm.CatalogProjectionInfo{
				Admission:       llm.CatalogAdmissionOpen,
				ManagementState: llm.CatalogManagementLayered,
				KnownModels: []llm.ModelSpec{
					{
						ID:              "gpt-5",
						ContextWindow:   new(int64(400000)),
						InputTokenLimit: new(int64(272000)),
						SupportsTools:   new(false),
					},
				},
				Provenance: []llm.ModelFieldProvenance{
					{
						ModelID: "gpt-5",
						Fields: map[string]llm.ModelFieldSource{
							"context_window":    llm.ModelFieldSourceUpstream,
							"input_token_limit": llm.ModelFieldSourceReference,
							"max_output_tokens": llm.ModelFieldSourceBuiltin,
							"supports_tools":    llm.ModelFieldSourceOverride,
							"service_tiers":     llm.ModelFieldSourceCleared,
						},
					},
				},
			},
		},
	}
	h := NewHandler(svc)
	openCatResp, err := h.GetModelCatalog(ctx, &llmrequestsv1.GetModelCatalogRequest{ProviderId: pid.String()})
	if err != nil {
		t.Fatalf("GetModelCatalog open error: %v", err)
	}
	if openCatResp.GetHttp().GetCatalog() != nil {
		t.Fatalf("open catalog synthesized non-nil catalog: %+v", openCatResp.GetHttp().GetCatalog())
	}
	wantOpenProj := &llmrequestsv1.CatalogProjectionInfo{
		Admission:       llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_OPEN,
		ManagementState: llmrequestsv1.CatalogManagementState_CATALOG_MANAGEMENT_STATE_LAYERED,
		KnownModels: []*llmrequestsv1.ModelSpec{
			{
				Id:              "gpt-5",
				ContextWindow:   new(int64(400000)),
				InputTokenLimit: new(int64(272000)),
				SupportsTools:   new(false),
			},
		},
		Provenance: []*llmrequestsv1.ModelFieldProvenance{
			{
				ModelId: "gpt-5",
				Fields: map[string]llmrequestsv1.ModelFieldSource{
					"context_window":    llmrequestsv1.ModelFieldSource_MODEL_FIELD_SOURCE_UPSTREAM,
					"input_token_limit": llmrequestsv1.ModelFieldSource_MODEL_FIELD_SOURCE_REFERENCE,
					"max_output_tokens": llmrequestsv1.ModelFieldSource_MODEL_FIELD_SOURCE_BUILTIN,
					"supports_tools":    llmrequestsv1.ModelFieldSource_MODEL_FIELD_SOURCE_OVERRIDE,
					"service_tiers":     llmrequestsv1.ModelFieldSource_MODEL_FIELD_SOURCE_CLEARED,
				},
			},
		},
	}
	assertProtoEqual(t, "open catalog projection", openCatResp.GetHttp().GetProjection(), wantOpenProj)

	// Authoritative empty catalog sets non-nil empty ModelCatalog and EMPTY projection admission.
	svc.catalog = llm.HTTPModelCatalog{
		Models: []llm.ModelSpec{},
		Projection: &llm.CatalogProjectionInfo{
			Admission:       llm.CatalogAdmissionEmpty,
			ManagementState: llm.CatalogManagementLayered,
		},
	}
	emptyCatResp, err := h.GetModelCatalog(ctx, &llmrequestsv1.GetModelCatalogRequest{ProviderId: pid.String()})
	if err != nil {
		t.Fatalf("GetModelCatalog empty error: %v", err)
	}
	if emptyCatResp.GetHttp().GetCatalog() == nil || len(emptyCatResp.GetHttp().GetCatalog().GetModels()) != 0 {
		t.Fatalf("empty authoritative catalog = %+v, want non-nil empty ModelCatalog", emptyCatResp.GetHttp().GetCatalog())
	}
	if emptyCatResp.GetHttp().GetProjection().GetAdmission() != llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_EMPTY {
		t.Fatalf("empty catalog admission = %v, want EMPTY", emptyCatResp.GetHttp().GetProjection().GetAdmission())
	}

	// Restricted catalog with legacy management state maps RESTRICTED + LEGACY.
	svc.catalog = llm.HTTPModelCatalog{
		Models: []llm.ModelSpec{{ID: "gpt-5"}},
		Projection: &llm.CatalogProjectionInfo{
			Admission:       llm.CatalogAdmissionRestricted,
			ManagementState: llm.CatalogManagementLegacy,
		},
	}
	restrictedResp, err := h.GetModelCatalog(ctx, &llmrequestsv1.GetModelCatalogRequest{ProviderId: pid.String()})
	if err != nil {
		t.Fatalf("GetModelCatalog restricted error: %v", err)
	}
	if restrictedResp.GetHttp().GetProjection().GetAdmission() != llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_RESTRICTED ||
		restrictedResp.GetHttp().GetProjection().GetManagementState() != llmrequestsv1.CatalogManagementState_CATALOG_MANAGEMENT_STATE_LEGACY {
		t.Fatalf("restricted projection = %+v", restrictedResp.GetHttp().GetProjection())
	}
}

func TestUpdateAndRefreshCatalogFieldsTimestampsAndEnumFailClosed(t *testing.T) {
	t.Parallel()
	tenant, pid := uuid.NewV7(), llm.NewProviderID()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenant, public.PermProvidersWrite)
	microTime := time.Date(2026, 12, 31, 14, 25, 36, 987654000, time.UTC)
	microTimeOffset := microTime.In(time.FixedZone("UTC+8", 8*3600))

	// UpdateProvider maps ExpectedUpdatedAt with microsecond fidelity and CatalogAdmission changes.
	for _, tc := range []struct {
		protoMode llmrequestsv1.CatalogAdmissionMode
		wantMode  llm.CatalogAdmissionMode
	}{
		{llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_OPEN, llm.CatalogAdmissionOpen},
		{llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_EMPTY, llm.CatalogAdmissionEmpty},
		{llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_RESTRICTED, llm.CatalogAdmissionRestricted},
	} {
		in, err := buildUpdateProviderInput(tenant, &llmrequestsv1.UpdateProviderRequest{
			ProviderId:        pid.String(),
			ExpectedUpdatedAt: timestamppb.New(microTimeOffset),
			CatalogAdmission:  &llmrequestsv1.CatalogAdmissionChange{Mode: tc.protoMode},
		})
		if err != nil {
			t.Fatalf("buildUpdateProviderInput(%v) unexpected error: %v", tc.protoMode, err)
		}
		if in.ExpectedUpdatedAt == nil || !in.ExpectedUpdatedAt.Equal(microTime) || in.ExpectedUpdatedAt.Nanosecond() != 987654000 || in.ExpectedUpdatedAt.Location() != time.UTC {
			t.Fatalf("ExpectedUpdatedAt = %v, want %v UTC with microseconds", in.ExpectedUpdatedAt, microTime)
		}
		if in.CatalogAdmission == nil || *in.CatalogAdmission != tc.wantMode {
			t.Fatalf("CatalogAdmission = %v, want %q", in.CatalogAdmission, tc.wantMode)
		}
	}

	// Omitted ExpectedUpdatedAt and CatalogAdmission remain nil.
	omittedUpdate, err := buildUpdateProviderInput(tenant, &llmrequestsv1.UpdateProviderRequest{ProviderId: pid.String()})
	if err != nil || omittedUpdate.ExpectedUpdatedAt != nil || omittedUpdate.CatalogAdmission != nil {
		t.Fatalf("omitted update concurrency/admission = (%+v, %v)", omittedUpdate, err)
	}

	// RefreshModelCatalog maps operation, microsecond expected_updated_at, confirmation, preview, and status.
	previewTime := time.Date(2026, 12, 31, 16, 40, 50, 246810000, time.FixedZone("UTC-5", -5*3600))
	svc := &modelSettingsStub{
		refresh: llm.RefreshModelCatalogResult{
			Provider: llm.Provider{
				ID:           pid,
				TenantID:     tenant,
				Config:       llm.ResponsesConfig{DefaultModel: "gpt-5"},
				CatalogState: llm.CatalogManagementLayered,
				UpdatedAt:    microTime,
			},
			FilledContextWindows: 2,
			Status:               llm.CatalogRefreshStatusPreviewReady,
			Preview: &llm.CatalogTakeoverPreview{
				PreviewToken:         "tok_preview_1",
				ExpectedUpdatedAt:    previewTime,
				RemovedModelIDs:      []string{"legacy-a"},
				AddedModelIDs:        []string{"gpt-5"},
				ChangedModelIDs:      []string{"gpt-4.1"},
				LegacyManualModelIDs: []string{"manual-x"},
				DefaultModelChanged:  true,
			},
		},
	}
	h := NewHandler(svc)
	refreshResp, err := h.RefreshModelCatalog(ctx, &llmrequestsv1.RefreshModelCatalogRequest{
		ProviderId:        pid.String(),
		ModelsDevSource:   "openai",
		Operation:         llmrequestsv1.CatalogRefreshOperation_CATALOG_REFRESH_OPERATION_CONFIRM_TAKEOVER,
		ExpectedUpdatedAt: timestamppb.New(microTimeOffset),
		Confirmation: &llmrequestsv1.CatalogTakeoverConfirmation{
			PreviewToken:  "tok_preview_1",
			ExtraModelIds: []string{"manual-x"},
			ModelOverrides: []*llmrequestsv1.ModelOverrideRule{
				{
					Pattern: "manual-x",
					Literal: true,
					Set: &llmrequestsv1.ModelOverrideSet{
						InputTokenLimit: new(int64(128000)),
						EffortLevels:    &llmrequestsv1.EffortLevels{},
					},
					Clear:  []llmrequestsv1.ModelOverrideClearField{llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_SERVICE_TIERS},
					Member: llmrequestsv1.ModelMemberAction_MODEL_MEMBER_ACTION_DISABLE,
				},
			},
			AdmissionMode: llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_RESTRICTED,
		},
	})
	if err != nil {
		t.Fatalf("RefreshModelCatalog unexpected error: %v", err)
	}
	if svc.refreshIn.Operation != llm.CatalogRefreshOperationConfirmTakeover {
		t.Fatalf("RefreshModelCatalog operation = %q, want confirm_takeover", svc.refreshIn.Operation)
	}
	if svc.refreshIn.ExpectedUpdatedAt == nil || !svc.refreshIn.ExpectedUpdatedAt.Equal(microTime) || svc.refreshIn.ExpectedUpdatedAt.Nanosecond() != 987654000 {
		t.Fatalf("RefreshModelCatalog ExpectedUpdatedAt = %v, want %v", svc.refreshIn.ExpectedUpdatedAt, microTime)
	}
	if svc.refreshIn.Confirmation == nil || svc.refreshIn.Confirmation.PreviewToken != "tok_preview_1" ||
		svc.refreshIn.Confirmation.AdmissionMode != llm.CatalogAdmissionRestricted ||
		len(svc.refreshIn.Confirmation.ModelOverrides) != 1 ||
		svc.refreshIn.Confirmation.ModelOverrides[0].Set == nil ||
		svc.refreshIn.Confirmation.ModelOverrides[0].Set.EffortLevels == nil ||
		*svc.refreshIn.Confirmation.ModelOverrides[0].Set.EffortLevels == nil ||
		len(*svc.refreshIn.Confirmation.ModelOverrides[0].Set.EffortLevels) != 0 {
		t.Fatalf("RefreshModelCatalog Confirmation = %#v", svc.refreshIn.Confirmation)
	}
	if refreshResp.GetStatus() != llmrequestsv1.CatalogRefreshStatus_CATALOG_REFRESH_STATUS_PREVIEW_READY {
		t.Fatalf("RefreshModelCatalog status = %v, want PREVIEW_READY", refreshResp.GetStatus())
	}
	if refreshResp.GetProvider().GetCatalogState() != llmrequestsv1.CatalogManagementState_CATALOG_MANAGEMENT_STATE_LAYERED {
		t.Fatalf("RefreshModelCatalog provider catalog_state = %v, want LAYERED", refreshResp.GetProvider().GetCatalogState())
	}
	wantPreview := &llmrequestsv1.CatalogTakeoverPreview{
		PreviewToken:         "tok_preview_1",
		ExpectedUpdatedAt:    timestamppb.New(previewTime.UTC()),
		RemovedModelIds:      []string{"legacy-a"},
		AddedModelIds:        []string{"gpt-5"},
		ChangedModelIds:      []string{"gpt-4.1"},
		LegacyManualModelIds: []string{"manual-x"},
		DefaultModelChanged:  true,
	}
	assertProtoEqual(t, "RefreshModelCatalog preview", refreshResp.GetPreview(), wantPreview)
	if got := refreshResp.GetPreview().GetExpectedUpdatedAt().AsTime(); !got.Equal(previewTime) || got.Nanosecond() != 246810000 {
		t.Fatalf("preview ExpectedUpdatedAt = %v (ns=%d), want %v (ns=246810000)", got, got.Nanosecond(), previewTime)
	}

	// All CatalogRefreshOperation and CatalogRefreshStatus enum values map cleanly.
	for _, tc := range []struct {
		in   llmrequestsv1.CatalogRefreshOperation
		want llm.CatalogRefreshOperation
	}{
		{llmrequestsv1.CatalogRefreshOperation_CATALOG_REFRESH_OPERATION_UNSPECIFIED, llm.CatalogRefreshOperationUnspecified},
		{llmrequestsv1.CatalogRefreshOperation_CATALOG_REFRESH_OPERATION_DISCOVER, llm.CatalogRefreshOperationDiscover},
		{llmrequestsv1.CatalogRefreshOperation_CATALOG_REFRESH_OPERATION_SUPPLEMENT, llm.CatalogRefreshOperationSupplement},
		{llmrequestsv1.CatalogRefreshOperation_CATALOG_REFRESH_OPERATION_PREVIEW_TAKEOVER, llm.CatalogRefreshOperationPreviewTakeover},
		{llmrequestsv1.CatalogRefreshOperation_CATALOG_REFRESH_OPERATION_CONFIRM_TAKEOVER, llm.CatalogRefreshOperationConfirmTakeover},
	} {
		got, opErr := fromProtoCatalogRefreshOperation(tc.in)
		if opErr != nil || got != tc.want {
			t.Fatalf("fromProtoCatalogRefreshOperation(%v) = (%q, %v), want %q", tc.in, got, opErr, tc.want)
		}
	}
	for _, tc := range []struct {
		in   llm.CatalogRefreshStatus
		want llmrequestsv1.CatalogRefreshStatus
	}{
		{llm.CatalogRefreshStatusUnspecified, llmrequestsv1.CatalogRefreshStatus_CATALOG_REFRESH_STATUS_UNSPECIFIED},
		{llm.CatalogRefreshStatusApplied, llmrequestsv1.CatalogRefreshStatus_CATALOG_REFRESH_STATUS_APPLIED},
		{llm.CatalogRefreshStatusTakeoverRequired, llmrequestsv1.CatalogRefreshStatus_CATALOG_REFRESH_STATUS_TAKEOVER_REQUIRED},
		{llm.CatalogRefreshStatusPreviewReady, llmrequestsv1.CatalogRefreshStatus_CATALOG_REFRESH_STATUS_PREVIEW_READY},
	} {
		if got := toProtoCatalogRefreshStatus(tc.in); got != tc.want {
			t.Fatalf("toProtoCatalogRefreshStatus(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	// Confirmation allows omitted AdmissionMode (UNSPECIFIED -> "") and zero preview timestamp stays nil.
	svc.refresh.Preview = &llm.CatalogTakeoverPreview{PreviewToken: "tok_zero_ts"}
	zeroTSResp, err := h.RefreshModelCatalog(ctx, &llmrequestsv1.RefreshModelCatalogRequest{
		ProviderId: pid.String(),
		Confirmation: &llmrequestsv1.CatalogTakeoverConfirmation{
			PreviewToken:  "tok_zero_ts",
			AdmissionMode: llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_UNSPECIFIED,
		},
	})
	if err != nil {
		t.Fatalf("RefreshModelCatalog confirmation unspecified admission error: %v", err)
	}
	if svc.refreshIn.Confirmation == nil || svc.refreshIn.Confirmation.AdmissionMode != "" {
		t.Fatalf("confirmation unspecified admission = %#v, want empty", svc.refreshIn.Confirmation)
	}
	if zeroTSResp.GetPreview().GetExpectedUpdatedAt() != nil {
		t.Fatalf("zero ExpectedUpdatedAt synthesized timestamp: %v", zeroTSResp.GetPreview().GetExpectedUpdatedAt())
	}

	// Fail closed with InvalidArgument on every unknown enum, unspecified required enum, nil rule, and invalid timestamp.
	for _, badClear := range []llmrequestsv1.ModelOverrideClearField{
		llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_UNSPECIFIED,
		llmrequestsv1.ModelOverrideClearField(13),
		llmrequestsv1.ModelOverrideClearField(99),
		llmrequestsv1.ModelOverrideClearField(-1),
	} {
		badSettings := &llmrequestsv1.ModelSettings{
			ModelOverrides: []*llmrequestsv1.ModelOverrideRule{{Pattern: "m1", Clear: []llmrequestsv1.ModelOverrideClearField{badClear}}},
		}
		_, err = fromProtoModelSettings(badSettings)
		requireInvalidInput(t, "bad clear field in model_settings", err)
		_, err = h.RefreshModelCatalog(ctx, &llmrequestsv1.RefreshModelCatalogRequest{
			ProviderId: pid.String(),
			Confirmation: &llmrequestsv1.CatalogTakeoverConfirmation{
				ModelOverrides: badSettings.GetModelOverrides(),
			},
		})
		requireInvalidInput(t, "bad clear field in confirmation", err)
	}
	for _, badMember := range []llmrequestsv1.ModelMemberAction{
		llmrequestsv1.ModelMemberAction(2),
		llmrequestsv1.ModelMemberAction(99),
		llmrequestsv1.ModelMemberAction(-1),
	} {
		_, err = fromProtoModelSettings(&llmrequestsv1.ModelSettings{
			ModelOverrides: []*llmrequestsv1.ModelOverrideRule{{Pattern: "m1", Member: badMember}},
		})
		requireInvalidInput(t, "bad member action in model_settings", err)
		_, err = h.RefreshModelCatalog(ctx, &llmrequestsv1.RefreshModelCatalogRequest{
			ProviderId: pid.String(),
			Confirmation: &llmrequestsv1.CatalogTakeoverConfirmation{
				ModelOverrides: []*llmrequestsv1.ModelOverrideRule{{Pattern: "m1", Member: badMember}},
			},
		})
		requireInvalidInput(t, "bad member action in confirmation", err)
	}
	for _, badAdmission := range []llmrequestsv1.CatalogAdmissionMode{
		llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_UNSPECIFIED,
		llmrequestsv1.CatalogAdmissionMode(4),
		llmrequestsv1.CatalogAdmissionMode(99),
		llmrequestsv1.CatalogAdmissionMode(-1),
	} {
		_, err = buildUpdateProviderInput(tenant, &llmrequestsv1.UpdateProviderRequest{
			ProviderId:       pid.String(),
			CatalogAdmission: &llmrequestsv1.CatalogAdmissionChange{Mode: badAdmission},
		})
		requireInvalidInput(t, "bad update catalog_admission", err)
	}
	for _, badConfirmAdmission := range []llmrequestsv1.CatalogAdmissionMode{
		llmrequestsv1.CatalogAdmissionMode(4),
		llmrequestsv1.CatalogAdmissionMode(99),
		llmrequestsv1.CatalogAdmissionMode(-1),
	} {
		_, err = h.RefreshModelCatalog(ctx, &llmrequestsv1.RefreshModelCatalogRequest{
			ProviderId:   pid.String(),
			Confirmation: &llmrequestsv1.CatalogTakeoverConfirmation{AdmissionMode: badConfirmAdmission},
		})
		requireInvalidInput(t, "bad confirmation admission_mode", err)
	}
	for _, badOp := range []llmrequestsv1.CatalogRefreshOperation{
		llmrequestsv1.CatalogRefreshOperation(5),
		llmrequestsv1.CatalogRefreshOperation(99),
		llmrequestsv1.CatalogRefreshOperation(-1),
	} {
		_, err = h.RefreshModelCatalog(ctx, &llmrequestsv1.RefreshModelCatalogRequest{
			ProviderId: pid.String(),
			Operation:  badOp,
		})
		requireInvalidInput(t, "bad refresh operation", err)
	}
	_, err = h.RefreshModelCatalog(ctx, &llmrequestsv1.RefreshModelCatalogRequest{
		ProviderId: pid.String(),
		Confirmation: &llmrequestsv1.CatalogTakeoverConfirmation{
			ModelOverrides: []*llmrequestsv1.ModelOverrideRule{nil},
		},
	})
	requireInvalidInput(t, "nil rule in confirmation", err)
	for _, badTS := range []*timestamppb.Timestamp{
		{Seconds: 100, Nanos: 1_000_000_000},
		{Seconds: 100, Nanos: -1},
	} {
		_, err = buildUpdateProviderInput(tenant, &llmrequestsv1.UpdateProviderRequest{
			ProviderId:        pid.String(),
			ExpectedUpdatedAt: badTS,
		})
		requireInvalidInput(t, "invalid update expected_updated_at", err)
		_, err = h.RefreshModelCatalog(ctx, &llmrequestsv1.RefreshModelCatalogRequest{
			ProviderId:        pid.String(),
			ExpectedUpdatedAt: badTS,
		})
		requireInvalidInput(t, "invalid refresh expected_updated_at", err)
	}
}
