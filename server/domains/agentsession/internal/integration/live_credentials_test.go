//go:build live_sandbox

package integration_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

type liveProtocolSpec struct {
	name   string
	apiKey string
	cfg    llm.ProtocolConfig
}

// TestLLMRequestsLiveCredentials exercises real upstream LLM credentials stored encrypted in PG18,
// including ProbeProvider and a two-turn tool-calling round-trip.
//
// Run with -tags=live_sandbox, LLM_LIVE_TEST=1 and one or more API keys:
//   - OPENAI_API_KEY    (optional OPENAI_BASE_URL, OPENAI_MODEL)
//   - ANTHROPIC_API_KEY (optional ANTHROPIC_BASE_URL, ANTHROPIC_MODEL)
//   - GEMINI_API_KEY    (optional GEMINI_BASE_URL, GEMINI_MODEL)
//   - DEEPSEEK_API_KEY  (optional DEEPSEEK_BASE_URL, DEEPSEEK_MODEL)
//   - LLM_LIVE_ALLOW_INSECURE_BASE_URL=1 (optional, for local dev proxies / fake-IP TUN)
func TestLLMRequestsLiveCredentials(t *testing.T) {
	if os.Getenv("LLM_LIVE_TEST") != "1" {
		t.Fatal("set LLM_LIVE_TEST=1 to authorize requests to live model providers")
	}
	specs := collectLiveProtocolSpecs()
	if len(specs) == 0 {
		t.Fatal("LLM_LIVE_TEST=1 requires at least one of OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, or DEEPSEEK_API_KEY")
	}

	dbtest.RequirePostgres(t)
	testDB := sharedCluster.NewDatabase(t)
	rolePools := testDB.OpenRolePools(t)

	cursorKR, err := crypto.NewKeyringFromSecret("v1", testSecretKeyV1, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret: %v", err)
	}
	sealer, err := pagination.NewSealer(cursorKR)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}

	cfg := agentsession.DefaultConfig()
	cfg.SecretEncryptionKey = config.NewSecret(testSecretKeyV1)
	cfg.AllowInsecureCustomBaseURL = os.Getenv("LLM_LIVE_ALLOW_INSECURE_BASE_URL") == "1"
	mod := agentsession.New(cfg, agentsession.Dependencies{
		Pool:         rolePools.App,
		CursorSealer: sealer,
	})
	tenantID := uuid.NewV7()

	for _, spec := range specs {
		t.Run(spec.name, func(t *testing.T) {
			runLiveProtocolToolCallRoundTrip(t, mod, tenantID, spec)
		})
	}
}

func runLiveProtocolToolCallRoundTrip(t *testing.T, mod *agentsession.Module, tenantID uuid.UUID, spec liveProtocolSpec) {
	t.Helper()
	const wantCode = "MEMOH-LIVE-7391"

	ctx := modelAdmin(t.Context(), tenantID)
	created, err := mod.Providers().CreateProvider(ctx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "Live " + spec.name,
		Config:      spec.cfg,
		Secret:      crypto.NewBearer(spec.apiKey),
	})
	if err != nil {
		t.Fatalf("CreateProvider(%s): %v", spec.name, err)
	}
	if spec.cfg.Protocol() == llm.ProtocolDeepSeekResponses {
		if _, refreshErr := mod.Providers().RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
			TenantID: tenantID, ProviderID: created.ID,
		}); refreshErr != nil {
			t.Fatalf("RefreshModelCatalog(%s): %v", spec.name, refreshErr)
		}
	}
	probe, err := mod.Providers().ProbeProvider(ctx, llm.ProbeProviderInput{
		TenantID:   tenantID,
		ProviderID: created.ID,
	})
	if err != nil || !probe.OK {
		t.Fatalf("ProbeProvider(%s) failed: probe=%+v err=%v", spec.name, probe, err)
	}

	tools := []llm.ToolDefinition{{
		Name:        "lookup_vault_code",
		Description: "Looks up the exact secret vault code for a given city.",
		Parameters:  jsontext.Value(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
	}}
	history := make([]llm.InputItem, 0, 8)
	history = append(history, llm.MessageItem{
		Role: llm.RoleUser,
		Text: "Call lookup_vault_code for city \"tokyo\" and then reply with the exact vault code.",
	})

	var turn1Items []llm.InputItem
	res1, err := mod.Client().Stream(ctx, llm.StreamRequest{
		TenantID:     tenantID,
		ProviderID:   created.ID,
		SystemPrompt: "You MUST invoke lookup_vault_code first, then repeat the exact returned vault code.",
		Input:        history,
		Tools:        tools,
	}, func(ev llm.StreamEvent) error {
		if out, ok := ev.(llm.OutputItemEvent); ok {
			turn1Items = append(turn1Items, out.Item)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Client.Stream turn 1 (%s): %v", spec.name, err)
	}
	if res1.TTFT <= 0 {
		t.Fatalf("expected positive TTFT on turn 1 for %s: %+v", spec.name, res1)
	}

	var toolCalls []llm.ToolCallItem
	for _, it := range turn1Items {
		history = append(history, it)
		if tc, ok := it.(llm.ToolCallItem); ok {
			toolCalls = append(toolCalls, tc)
		}
	}
	if len(toolCalls) == 0 {
		t.Fatalf("expected at least one tool call from %s, got finish=%q items=%+v", spec.name, res1.FinishReason, turn1Items)
	}
	for _, tc := range toolCalls {
		var args struct {
			City string `json:"city"`
		}
		if decErr := json.Unmarshal(tc.Arguments, &args); decErr != nil {
			t.Fatalf("decode tool args for %s: %v (%s)", spec.name, decErr, string(tc.Arguments))
		}
		outBytes, _ := json.Marshal(map[string]string{"city": args.City, "vault_code": wantCode})
		history = append(history, llm.ToolResultItem{
			CallID: tc.CallID,
			Name:   tc.Name,
			Output: string(outBytes),
		})
	}

	var reply strings.Builder
	res2, err := mod.Client().Stream(ctx, llm.StreamRequest{
		TenantID:     tenantID,
		ProviderID:   created.ID,
		SystemPrompt: "Repeat the exact vault code returned by the tool.",
		Input:        history,
		Tools:        tools,
	}, func(ev llm.StreamEvent) error {
		if delta, ok := ev.(llm.TextDeltaEvent); ok {
			reply.WriteString(delta.Text)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Client.Stream turn 2 (%s): %v", spec.name, err)
	}
	if !strings.Contains(reply.String(), wantCode) || res2.TTFT <= 0 {
		t.Fatalf("turn 2 (%s) reply missing %q or zero TTFT: reply=%q res=%+v", spec.name, wantCode, reply.String(), res2)
	}
	t.Logf("target=%s protocol=%s model=%s turn1_ttft=%s turn2_ttft=%s usage=%+v reply=%q",
		spec.name, spec.cfg.Protocol(), res2.Model, res1.TTFT, res2.TTFT, res2.Usage, strings.TrimSpace(reply.String()))
}

func collectLiveProtocolSpecs() []liveProtocolSpec {
	var specs []liveProtocolSpec
	if key := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); key != "" {
		cfg := llm.ResponsesConfig{
			BaseURL:      strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")),
			DefaultModel: envOrDefault("OPENAI_MODEL", "gpt-4o-mini"),
		}
		specs = append(specs, liveProtocolSpec{name: "openai", apiKey: key, cfg: cfg})
	}
	if key := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")); key != "" {
		specs = append(specs, liveProtocolSpec{
			name:   "anthropic",
			apiKey: key,
			cfg: llm.MessagesConfig{
				BaseURL:      strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL")),
				DefaultModel: envOrDefault("ANTHROPIC_MODEL", "claude-3-5-haiku-latest"),
			},
		})
	}
	if key := strings.TrimSpace(os.Getenv("GEMINI_API_KEY")); key != "" {
		cfg := llm.GeminiInteractionsConfig{
			BaseURL:      strings.TrimSpace(os.Getenv("GEMINI_BASE_URL")),
			DefaultModel: envOrDefault("GEMINI_MODEL", "gemini-2.5-flash"),
		}
		specs = append(specs, liveProtocolSpec{name: "gemini", apiKey: key, cfg: cfg})
	}
	if key := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")); key != "" {
		cfg := llm.DeepSeekResponses(envOrDefault("DEEPSEEK_MODEL", "deepseek-flash"))
		cfg.BaseURL = strings.TrimSpace(os.Getenv("DEEPSEEK_BASE_URL"))
		specs = append(specs, liveProtocolSpec{name: "deepseek", apiKey: key, cfg: cfg})
	}
	return specs
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
