package transport

import (
	"context"
	"errors"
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
