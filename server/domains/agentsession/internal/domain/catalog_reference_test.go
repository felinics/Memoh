package domain_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestCatalogReferenceMarshalUnmarshalAndFailClosed(t *testing.T) {
	t.Parallel()

	for _, raw := range [][]byte{nil, []byte(""), []byte("  "), []byte("{}")} {
		ref, err := domain.UnmarshalCatalogReference(raw)
		if err != nil || ref.Version != domain.CatalogReferenceVersionLegacy {
			t.Fatalf("UnmarshalCatalogReference(%q) = (%+v, %v), want legacy version 0", raw, ref, err)
		}
	}

	legacyBytes, err := domain.MarshalCatalogReference(domain.CatalogReference{})
	if err != nil || string(legacyBytes) != "{}" {
		t.Fatalf("MarshalCatalogReference(legacy) = (%q, %v), want {}", legacyBytes, err)
	}

	layered := domain.CatalogReference{
		Version:        domain.CatalogReferenceVersionLayered,
		EndpointDigest: "digest-1",
		Presence: map[string]domain.EffortPresence{
			"m1": {LevelsDeclared: true},
		},
		Contributions: map[string]domain.ReferenceContribution{
			"m1": {
				Origin:          domain.ModelOriginRemote,
				DisplayName:     new("Model One"),
				ContextWindow:   new(int64(400000)),
				InputTokenLimit: new(int64(272000)),
				MaxOutputTokens: new(int64(128000)),
				SupportsTools:   new(true),
				EffortLevels:    []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh},
				DefaultEffort:   llm.ReasoningEffortHigh,
			},
		},
	}
	encoded, err := domain.MarshalCatalogReference(layered)
	if err != nil {
		t.Fatalf("MarshalCatalogReference(layered): %v", err)
	}
	decoded, err := domain.UnmarshalCatalogReference(encoded)
	if err != nil {
		t.Fatalf("UnmarshalCatalogReference(layered): %v", err)
	}
	if decoded.Version != 1 || decoded.EndpointDigest != "digest-1" ||
		!decoded.Presence["m1"].LevelsDeclared ||
		decoded.Contributions["m1"].Origin != domain.ModelOriginRemote ||
		*decoded.Contributions["m1"].InputTokenLimit != 272000 ||
		decoded.FilledContextWindows() != 1 {
		t.Fatalf("unexpected decoded layered reference: %+v", decoded)
	}

	for _, bad := range [][]byte{
		[]byte("null"),
		[]byte("[]"),
		[]byte("{bad"),
		[]byte(`{"version":2}`),
		[]byte(`{"version":-1}`),
		[]byte(`{"version":1,"unknown_field":true}`),
		[]byte(`{"version":0,"endpoint_digest":"stale"}`),
		[]byte(`{"version":1,"contributions":{"m1":{"origin":"invalid"}}}`),
	} {
		if _, badErr := domain.UnmarshalCatalogReference(bad); !isErrCode(badErr, llm.CodeProviderStoreFailed) {
			t.Fatalf("UnmarshalCatalogReference(%q) = %v, want %s", bad, badErr, llm.CodeProviderStoreFailed)
		}
	}
}

func TestReconcileReferenceFourStatesAndCarryOverBoundaries(t *testing.T) {
	t.Parallel()

	officialEP, err := domain.ResolveEndpoint(llm.ResponsesConfig{})
	if err != nil {
		t.Fatal(err)
	}
	otherEP, err := domain.ResolveEndpoint(llm.ResponsesConfig{BaseURL: "https://other.example.com/v1"})
	if err != nil {
		t.Fatal(err)
	}

	initial := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: officialEP,
		Upstream: domain.UpstreamCatalog{
			Models: []llm.ModelSpec{
				{ID: "remote-hit"},
				{ID: "remote-miss"},
				{ID: "remote-row-fail"},
				{ID: "remote-conflict", ContextWindow: new(int64(4096))},
			},
		},
		ExtraModelIDs: []string{"extra-keep", "extra-to-remote"},
		Result: domain.ReferenceResult{
			"remote-hit":      {ContextWindow: new(int64(200000)), InputTokenLimit: new(int64(180000)), MaxOutputTokens: new(int64(16384))},
			"remote-row-fail": {ContextWindow: new(int64(128000)), MaxOutputTokens: new(int64(8192))},
			"remote-conflict": {ContextWindow: new(int64(400000)), InputTokenLimit: new(int64(8192)), MaxOutputTokens: new(int64(8192))},
			"extra-keep":      {ContextWindow: new(int64(64000))},
			"extra-to-remote": {ContextWindow: new(int64(96000))},
			"unlisted-ref":    {ContextWindow: new(int64(999999))},
		},
	})
	if initial.Version != 1 || initial.EndpointDigest != officialEP.EndpointDigest() {
		t.Fatalf("unexpected reference header: %+v", initial)
	}
	if _, exists := initial.Contributions["unlisted-ref"]; exists {
		t.Fatal("unlisted reference model must never be stored")
	}
	if _, exists := initial.Contributions["remote-miss"]; exists {
		t.Fatal("missing reference row must not be stored")
	}
	if c := initial.Contributions["remote-conflict"]; !c.IsEmpty() {
		t.Fatalf("conflicting limits against upstream context_window must be dropped: %+v", c)
	}
	if c := initial.Contributions["remote-hit"]; c.Origin != domain.ModelOriginRemote || *c.ContextWindow != 200000 || *c.InputTokenLimit != 180000 || *c.MaxOutputTokens != 16384 {
		t.Fatalf("unexpected remote-hit contribution: %+v", c)
	}
	if c := initial.Contributions["extra-keep"]; c.Origin != domain.ModelOriginExtra || *c.ContextWindow != 64000 {
		t.Fatalf("unexpected extra-keep contribution: %+v", c)
	}

	// Per-row failure (ok && nil), authoritative miss (!ok), upstream newly declaring a field,
	// and fresh hit omitting a previously contributed field.
	next := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: officialEP,
		Upstream: domain.UpstreamCatalog{
			Models: []llm.ModelSpec{
				{ID: "remote-hit", ContextWindow: new(int64(256000))}, // newly declared upstream
				{ID: "remote-row-fail"},                               // nil entry -> carry over
				{ID: "extra-to-remote"},                               // origin switched extra -> remote
			},
		},
		ExtraModelIDs: []string{"extra-keep"}, // authoritative miss -> withdraw
		Previous:      initial,
		Result: domain.ReferenceResult{
			"remote-hit":      {ContextWindow: new(int64(200000)), InputTokenLimit: new(int64(180000))}, // MaxOutputTokens omitted -> withdrawn
			"remote-row-fail": nil,                                                                      // per-row failure -> carry over
			"extra-to-remote": nil,                                                                      // origin mismatch -> must NOT carry over
		},
	})
	if c := next.Contributions["remote-hit"]; c.ContextWindow != nil || c.MaxOutputTokens != nil || c.InputTokenLimit == nil || *c.InputTokenLimit != 180000 {
		t.Fatalf("remote-hit must withdraw newly upstream-declared and omitted fields: %+v", c)
	}
	if c := next.Contributions["remote-row-fail"]; c.ContextWindow == nil || *c.ContextWindow != 128000 || *c.MaxOutputTokens != 8192 {
		t.Fatalf("remote-row-fail must carry over on ok && val==nil: %+v", c)
	}
	if _, exists := next.Contributions["extra-to-remote"]; exists {
		t.Fatal("origin switch extra -> remote must not carry over old contribution")
	}
	if _, exists := next.Contributions["extra-keep"]; exists {
		t.Fatal("authoritative miss (!ok) must withdraw old contribution")
	}

	// Whole-fetch failure on the same connection keeps still-missing non-conflicting fields only.
	failedSame := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: officialEP,
		Upstream: domain.UpstreamCatalog{
			Models: []llm.ModelSpec{
				{ID: "remote-row-fail", ContextWindow: new(int64(4096))}, // now conflicts with old max_output 8192
			},
		},
		ExtraModelIDs: []string{"extra-keep"},
		Previous:      initial,
		Err:           errors.New("reference unavailable"),
	})
	if _, exists := failedSame.Contributions["remote-row-fail"]; exists {
		t.Fatalf("carried-over contribution must drop newly declared context_window and conflicting max_output_tokens: %+v", failedSame.Contributions["remote-row-fail"])
	}
	if c := failedSame.Contributions["extra-keep"]; c.ContextWindow == nil || *c.ContextWindow != 64000 {
		t.Fatalf("same-connection whole failure must preserve same-origin extra contribution: %+v", c)
	}

	// Whole-fetch failure on a DIFFERENT connection identity must carry over nothing.
	failedOther := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: otherEP,
		Upstream: domain.UpstreamCatalog{
			Models: []llm.ModelSpec{{ID: "remote-row-fail"}},
		},
		ExtraModelIDs: []string{"extra-keep"},
		Previous:      initial,
		Err:           errors.New("reference unavailable"),
	})
	if len(failedOther.Contributions) != 0 {
		t.Fatalf("different connection digest must not carry over contributions: %+v", failedOther.Contributions)
	}
}

func TestReconcileReferenceProtocolBoundariesAndProxySafety(t *testing.T) {
	t.Parallel()

	// 1. Official Responses: ultra -> max, disabled is never mapped to auto.
	respEP, err := domain.ResolveEndpoint(llm.ResponsesConfig{})
	if err != nil {
		t.Fatal(err)
	}
	respRef := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: respEP,
		Upstream: domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "gpt-5"}, {ID: "gpt-5-dis"}}},
		Result: domain.ReferenceResult{
			"gpt-5": {
				SupportsTools: new(false),
				EffortLevels:  &[]string{"low", "high", "ultra", "disabled"},
				DefaultEffort: new("ultra"),
			},
			"gpt-5-dis": {
				EffortLevels:  &[]string{"low", "disabled"},
				DefaultEffort: new("disabled"),
			},
		},
	})
	if c := respRef.Contributions["gpt-5"]; c.SupportsTools == nil || *c.SupportsTools ||
		!slices.Equal(c.EffortLevels, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh, llm.ReasoningEffortMax}) ||
		c.DefaultEffort != llm.ReasoningEffortMax {
		t.Fatalf("unexpected official Responses contribution: %+v", c)
	}
	if c := respRef.Contributions["gpt-5-dis"]; !slices.Equal(c.EffortLevels, []llm.ReasoningEffort{llm.ReasoningEffortLow}) || c.DefaultEffort != "" {
		t.Fatalf("disabled must never map to auto on Responses: %+v", c)
	}

	// 2. Official DeepSeek: strips none/auto/disabled and guarantees a non-none/non-auto default.
	dsEP, err := domain.ResolveEndpoint(llm.DeepSeekResponsesConfig{})
	if err != nil {
		t.Fatal(err)
	}
	dsRef := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: dsEP,
		Upstream: domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "ds-1"}, {ID: "ds-2"}}},
		Result: domain.ReferenceResult{
			"ds-1": {EffortLevels: &[]string{"none", "auto", "low", "high"}, DefaultEffort: new("auto")},
			"ds-2": {EffortLevels: &[]string{"none", "auto", "disabled"}},
		},
	})
	if c := dsRef.Contributions["ds-1"]; !slices.Equal(c.EffortLevels, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}) || c.DefaultEffort != llm.ReasoningEffortHigh {
		t.Fatalf("unexpected DeepSeek contribution: %+v", c)
	}
	if _, exists := dsRef.Contributions["ds-2"]; exists {
		t.Fatalf("DeepSeek model with only none/auto/disabled must not store effort: %+v", dsRef.Contributions["ds-2"])
	}

	// 3. Chat Completions (non-custom trusted endpoint): max -> high, auto stripped.
	chatTrustedEP := domain.ResolvedEndpoint{
		Protocol:        llm.ProtocolChatCompletions,
		BaseURL:         "https://trusted.example.com/v1",
		IsCustomBaseURL: false,
	}
	chatRef := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: chatTrustedEP,
		Upstream: domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "chat-1"}}},
		Result: domain.ReferenceResult{
			"chat-1": {EffortLevels: &[]string{"auto", "low", "max", "high"}, DefaultEffort: new("max")},
		},
	})
	if c := chatRef.Contributions["chat-1"]; !slices.Equal(c.EffortLevels, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}) || c.DefaultEffort != llm.ReasoningEffortHigh {
		t.Fatalf("unexpected Chat Completions contribution: %+v", c)
	}

	// 4. Official Anthropic Messages: never populates effort (retains thinking_budget_tokens), keeps limits & capabilities.
	msgEP, err := domain.ResolveEndpoint(llm.MessagesConfig{})
	if err != nil {
		t.Fatal(err)
	}
	msgRef := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: msgEP,
		Upstream: domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "claude-sonnet"}}},
		Result: domain.ReferenceResult{
			"claude-sonnet": {
				ContextWindow:     new(int64(200000)),
				SupportsReasoning: new(true),
				EffortLevels:      &[]string{"low", "high"},
				DefaultEffort:     new("high"),
			},
		},
	})
	if c := msgRef.Contributions["claude-sonnet"]; *c.ContextWindow != 200000 || c.SupportsReasoning == nil || !*c.SupportsReasoning || len(c.EffortLevels) != 0 || c.DefaultEffort != "" {
		t.Fatalf("Messages must not populate reasoning effort: %+v", c)
	}

	// 5. Official Gemini: xhigh/max collapse to high, none/auto stripped, omitted default stays empty.
	gemEP, err := domain.ResolveEndpoint(llm.GeminiInteractionsConfig{})
	if err != nil {
		t.Fatal(err)
	}
	gemRef := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: gemEP,
		Upstream: domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "gemini-2.5-pro"}}},
		Result: domain.ReferenceResult{
			"gemini-2.5-pro": {EffortLevels: &[]string{"none", "auto", "low", "xhigh", "max"}},
		},
	})
	if c := gemRef.Contributions["gemini-2.5-pro"]; !slices.Equal(c.EffortLevels, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}) || c.DefaultEffort != "" {
		t.Fatalf("unexpected Gemini contribution: %+v", c)
	}

	// 6. Unknown third-party proxy: false capabilities and restrictive effort sets never auto-upgrade to hard blocks.
	proxyEP, err := domain.ResolveEndpoint(llm.ResponsesConfig{BaseURL: "https://proxy.example.com/v1"})
	if err != nil || !proxyEP.IsCustomBaseURL {
		t.Fatalf("expected custom proxy endpoint: %+v, %v", proxyEP, err)
	}
	proxyRef := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: proxyEP,
		Upstream: domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "proxy-m"}}},
		Result: domain.ReferenceResult{
			"proxy-m": {
				ContextWindow:     new(int64(128000)),
				SupportsTools:     new(false),
				SupportsReasoning: new(false),
				SupportsVision:    new(true),
				EffortLevels:      &[]string{"low", "medium"},
				DefaultEffort:     new("medium"),
			},
		},
	})
	c := proxyRef.Contributions["proxy-m"]
	if c.ContextWindow == nil || *c.ContextWindow != 128000 ||
		c.SupportsTools != nil || c.SupportsReasoning != nil ||
		c.SupportsVision == nil || !*c.SupportsVision ||
		len(c.EffortLevels) != 0 || c.DefaultEffort != "" {
		t.Fatalf("unknown proxy must suppress false capabilities and restrictive effort levels: %+v", c)
	}

	// 7. Unknown Gemini proxy accepts a non-restrictive full effort menu while rejecting a restrictive subset.
	gemProxyEP, err := domain.ResolveEndpoint(llm.GeminiInteractionsConfig{BaseURL: "https://gem-proxy.example.com"})
	if err != nil || !gemProxyEP.IsCustomBaseURL {
		t.Fatalf("expected custom Gemini proxy endpoint: %+v, %v", gemProxyEP, err)
	}
	gemProxyRef := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: gemProxyEP,
		Upstream: domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "full"}, {ID: "subset"}}},
		Result: domain.ReferenceResult{
			"full":   {EffortLevels: &[]string{"minimal", "low", "medium", "high"}},
			"subset": {EffortLevels: &[]string{"low", "high"}},
		},
	})
	if len(gemProxyRef.Contributions["full"].EffortLevels) != 4 {
		t.Fatalf("non-restrictive full Gemini effort menu should be accepted on proxy: %+v", gemProxyRef.Contributions["full"])
	}
	if len(gemProxyRef.Contributions["subset"].EffortLevels) != 0 {
		t.Fatalf("restrictive Gemini effort subset must be suppressed on proxy: %+v", gemProxyRef.Contributions["subset"])
	}
}

func TestReconcileReferenceEffortPresenceOmittedVsDeclared(t *testing.T) {
	t.Parallel()

	officialEP, err := domain.ResolveEndpoint(llm.ResponsesConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ref := domain.ReconcileReference(domain.ReconcileReferenceInput{
		Endpoint: officialEP,
		Upstream: domain.UpstreamCatalog{
			Models: []llm.ModelSpec{
				{ID: "explicit-empty"},
				{ID: "default-only", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortHigh}, DefaultLevel: llm.ReasoningEffortHigh}},
				{ID: "levels-only", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}}},
			},
			Presence: map[string]domain.EffortPresence{
				"explicit-empty": {LevelsDeclared: true},
				"default-only":   {LevelsDeclared: false, DefaultDeclared: true},
				"levels-only":    {LevelsDeclared: true, DefaultDeclared: false},
			},
		},
		Result: domain.ReferenceResult{
			"explicit-empty": {EffortLevels: &[]string{"low", "high"}, DefaultEffort: new("high")},
			"default-only":   {EffortLevels: &[]string{"low", "medium", "high"}, DefaultEffort: new("low")},
			"levels-only":    {EffortLevels: &[]string{"low", "medium", "high"}, DefaultEffort: new("high")},
		},
	})
	if _, exists := ref.Contributions["explicit-empty"]; exists {
		t.Fatalf("explicit empty upstream effort must not be backfilled: %+v", ref.Contributions["explicit-empty"])
	}
	if c := ref.Contributions["default-only"]; !slices.Equal(c.EffortLevels, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh}) || c.DefaultEffort != "" {
		t.Fatalf("default-only upstream should accept compatible levels without overwriting default: %+v", c)
	}
	if c := ref.Contributions["levels-only"]; len(c.EffortLevels) != 0 || c.DefaultEffort != llm.ReasoningEffortHigh {
		t.Fatalf("levels-only upstream should accept compatible reference default without overwriting levels: %+v", c)
	}
}
