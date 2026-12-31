package wire_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

type catalogTransport func(*http.Request) (*http.Response, error)

type failOnReadBody struct {
	read bool
}

type blockingReadBody struct {
	done chan struct{}
}

func (f catalogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (b *failOnReadBody) Read([]byte) (int, error) {
	b.read = true
	return 0, errors.New("unexpected body read")
}

func (b *failOnReadBody) Close() error { return nil }

func (b *blockingReadBody) Read([]byte) (int, error) {
	<-b.done
	return 0, io.EOF
}

func (b *blockingReadBody) Close() error {
	select {
	case <-b.done:
	default:
		close(b.done)
	}
	return nil
}

func TestContextWindowSupplement(t *testing.T) {
	t.Parallel()

	const catalog = `{
		"other":{"models":{"exact":{"limit":{"context":999}}}},
		"source":{"models":{
			"exact":{"limit":{"context":8192}},
			"known":{"limit":{"context":999}},
			"short":{"limit":{"context":32}},
			"zero":{"limit":{"context":0}}
		}}
	}`
	var requests int
	client := &http.Client{Transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Method != http.MethodGet || req.URL.String() != "https://models.dev/api.json" ||
			req.Body != nil || len(req.Header) != 1 || req.Header.Get("Accept") != "application/json" {
			t.Error("expected only a public catalog GET without tenant data")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(catalog))}, nil
	})}
	exec := wire.NewExecutor(wire.Options{HTTPClient: client})
	models := []llm.ModelSpec{
		{ID: "known", ContextWindow: new(int64(4096))},
		{ID: "exact", MaxOutputTokens: new(int64(512))},
		{ID: "short", MaxOutputTokens: new(int64(256))},
		{ID: "zero"},
		{ID: "Exact"},
		{ID: "source/exact"},
	}
	if n, err := exec.FillContextWindows(t.Context(), "", models); err != nil || n != 0 || requests != 0 {
		t.Fatalf("plain refresh: count=%d, requests=%d, err=%v", n, requests, err)
	}
	if n, err := exec.FillContextWindows(t.Context(), "source", models); err != nil || n != 1 || requests != 1 {
		t.Fatalf("supplement: count=%d, requests=%d, err=%v", n, requests, err)
	}
	for i, want := range []int64{4096, 8192, 0, 0, 0, 0} {
		got := models[i].ContextWindow
		if (got == nil) != (want == 0) || (got != nil && *got != want) {
			t.Errorf("unexpected window for %q, want %d (0 means unknown)", models[i].ID, want)
		}
	}
	if n, err := exec.FillContextWindows(t.Context(), "source", models[:2]); err != nil || n != 0 || requests != 1 {
		t.Fatalf("complete catalog: count=%d, requests=%d, err=%v", n, requests, err)
	}
}

func TestFillModelMetadataResponsesGemini(t *testing.T) {
	t.Parallel()

	const catalog = `{
		"openai":{"models":{
			"gpt-5":{"limit":{"input":272000,"context":400000,"output":128000},"reasoning_options":[{"type":"effort","values":["low","high","ultra","low","persistent"]}]},
			"shared-model":{"limit":{"input":100000,"context":200000,"output":16000}}
		}},
		"google":{"models":{
			"gemini-2.5-pro":{"limit":{"input":1000000,"context":1048576,"output":65536},"reasoning_options":[{"type":"effort","values":["minimal","low","medium","high"]}]},
			"gemini-2.5-flash":{"limit":{"context":1048576,"output":65536},"reasoning_options":[{"type":"effort","values":["low","high"]}]},
			"shared-model":{"limit":{"input":999999,"context":999999,"output":99999}}
		}},
		"anthropic":{"models":{
			"claude-sonnet-4":{"limit":{"context":200000,"output":64000}}
		}},
		"deepseek":{"models":{
			"deepseek-chat":{"limit":{"context":128000,"output":8192},"reasoning_options":[{"type":"effort","values":["none","low","high","auto"]}]}
		}}
	}`

	var requests int
	exec := wire.NewExecutor(wire.Options{HTTPClient: &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(catalog))}, nil
	})}})

	models := []llm.ModelSpec{
		{ID: "gpt-5"},
		{ID: "gemini-2.5-pro"},
		{ID: "gemini-2.5-flash"},
		{ID: "claude-sonnet-4"},
		{ID: "deepseek-chat"},
		{ID: "shared-model"},
	}
	n, err := exec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", models)
	if err != nil || n != 6 || requests != 1 {
		t.Fatalf("auto FillModelMetadata: count=%d, requests=%d, err=%v", n, requests, err)
	}
	assertOptInt64(t, "gpt-5 context", models[0].ContextWindow, 272000)
	assertOptInt64(t, "gpt-5 output", models[0].MaxOutputTokens, 128000)
	assertEffort(t, "gpt-5 effort", models[0].Effort, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh, llm.ReasoningEffortMax}, llm.ReasoningEffortLow)
	assertOptTrue(t, "gpt-5 reasoning", models[0].SupportsReasoning)

	assertOptInt64(t, "gemini-2.5-pro context", models[1].ContextWindow, 1000000)
	assertOptInt64(t, "gemini-2.5-pro output", models[1].MaxOutputTokens, 65536)
	assertEffort(t, "gemini-2.5-pro effort", models[1].Effort, []llm.ReasoningEffort{llm.ReasoningEffortMinimal, llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh}, llm.ReasoningEffortMedium)
	assertOptTrue(t, "gemini-2.5-pro reasoning", models[1].SupportsReasoning)

	assertOptInt64(t, "gemini-2.5-flash context", models[2].ContextWindow, 1048576)
	assertOptInt64(t, "gemini-2.5-flash output", models[2].MaxOutputTokens, 65536)
	assertEffort(t, "gemini-2.5-flash effort", models[2].Effort, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}, llm.ReasoningEffortLow)

	assertOptInt64(t, "claude-sonnet-4 context", models[3].ContextWindow, 200000)
	assertOptInt64(t, "claude-sonnet-4 output", models[3].MaxOutputTokens, 64000)
	if models[3].Effort != nil || models[3].SupportsReasoning != nil {
		t.Errorf("claude-sonnet-4 should not invent effort: %+v", models[3])
	}

	assertOptInt64(t, "deepseek-chat context", models[4].ContextWindow, 128000)
	assertOptInt64(t, "deepseek-chat output", models[4].MaxOutputTokens, 8192)
	assertEffort(t, "deepseek-chat effort", models[4].Effort, []llm.ReasoningEffort{llm.ReasoningEffortNone, llm.ReasoningEffortLow, llm.ReasoningEffortHigh, llm.ReasoningEffortAuto}, llm.ReasoningEffortNone)

	// Primary partition wins over later fallback partitions.
	assertOptInt64(t, "shared-model context", models[5].ContextWindow, 100000)
	assertOptInt64(t, "shared-model output", models[5].MaxOutputTokens, 16000)

	// Calling again when complete triggers zero requests.
	if n, err = exec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", models[:2]); err != nil || n != 0 || requests != 1 {
		t.Fatalf("complete catalog should skip fetch: count=%d, requests=%d, err=%v", n, requests, err)
	}

	// Explicit source limits lookup strictly to that partition.
	scoped := []llm.ModelSpec{{ID: "gpt-5"}, {ID: "gemini-2.5-pro"}, {ID: "Gemini-2.5-Pro"}}
	n, err = exec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "google", scoped)
	if err != nil || n != 1 || requests != 2 {
		t.Fatalf("explicit source: count=%d, requests=%d, err=%v", n, requests, err)
	}
	if scoped[0].ContextWindow != nil || scoped[2].ContextWindow != nil {
		t.Errorf("explicit source leaked non-matching models: %+v", scoped)
	}
	assertOptInt64(t, "explicit google gemini-2.5-pro", scoped[1].ContextWindow, 1000000)
}

func TestResponsesStreamGeminiModel(t *testing.T) {
	t.Parallel()

	var captured map[string]any
	client := &http.Client{Transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		stream := strings.Join([]string{
			`event: response.output_text.delta`,
			`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg_1","delta":"ok"}`,
			``,
			`event: response.completed`,
			`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`,
			``,
			``,
		}, "\n")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(stream)),
		}, nil
	})}
	exec := wire.NewExecutor(wire.Options{HTTPClient: client})
	target := newResponsesTestTarget(llm.ResponsesConfig{DefaultModel: "gemini-2.5-pro"}, "https://tokenflux.invalid")
	var text strings.Builder
	res, err := exec.Stream(t.Context(), target, llm.StreamRequest{
		Model:           "gemini-2.5-pro",
		ReasoningEffort: llm.ReasoningEffortHigh,
		Input:           []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	}, func(ev llm.StreamEvent) error {
		if d, ok := ev.(llm.TextDeltaEvent); ok {
			text.WriteString(d.Text)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream(gemini-2.5-pro): %v", err)
	}
	if res.Model != "gemini-2.5-pro" || text.String() != "ok" {
		t.Fatalf("unexpected stream result: model=%q, text=%q", res.Model, text.String())
	}
	reason, _ := captured["reasoning"].(map[string]any)
	if captured["model"] != "gemini-2.5-pro" || reason["effort"] != "high" {
		t.Fatalf("unexpected outbound request: model=%v, reasoning=%v", captured["model"], captured["reasoning"])
	}
}

func TestFetchModelCatalogEmbeddedEffort(t *testing.T) {
	t.Parallel()

	target := newResponsesTestTarget(llm.ResponsesConfig{}, "https://tokenflux.invalid")
	const body = `{"data":[
		{"id":"gemini-embedded","effort":{"supported_levels":["low","high","ultra","low"],"default_level":"ultra"}},
		{"id":"gemini-default-only","effort":{"default_level":"medium"}},
		{"id":"gemini-null-effort","effort":null},
		{"id":"gemini-empty-effort","effort":{"supported_levels":[]}},
		{"id":"gemini-native-wins","default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low"}],"effort":{"supported_levels":["high"],"default_level":"high"}}
	]}`
	models, err := catalogExecutor(t, catalogReply{status: http.StatusOK, body: body}).FetchModelCatalog(t.Context(), target)
	if err != nil || len(models) != 5 {
		t.Fatalf("FetchModelCatalog: models=%+v, err=%v", models, err)
	}
	assertEffort(t, "gemini-embedded", models[0].Effort, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh, llm.ReasoningEffortMax}, llm.ReasoningEffortMax)
	assertOptTrue(t, "gemini-embedded reasoning", models[0].SupportsReasoning)
	assertEffort(t, "gemini-default-only", models[1].Effort, []llm.ReasoningEffort{llm.ReasoningEffortMedium}, llm.ReasoningEffortMedium)
	if models[2].Effort != nil || models[2].SupportsReasoning != nil {
		t.Errorf("gemini-null-effort should stay nil: %+v", models[2])
	}
	if models[3].Effort == nil || models[3].Effort.SupportedLevels == nil || len(models[3].Effort.SupportedLevels) != 0 {
		t.Errorf("gemini-empty-effort should preserve explicit empty list: %+v", models[3].Effort)
	}
	assertEffort(t, "gemini-native-wins", models[4].Effort, []llm.ReasoningEffort{llm.ReasoningEffortLow}, llm.ReasoningEffortLow)

	// Explicit empty effort from upstream must not be overwritten by FillModelMetadata.
	const ref = `{"google":{"models":{"gemini-empty-effort":{"limit":{"context":1048576,"output":65536},"reasoning_options":[{"type":"effort","values":["low","high"]}]}}}}`
	exec := catalogExecutor(t, catalogReply{status: http.StatusOK, body: ref})
	emptyOnly := []llm.ModelSpec{models[3]}
	n, err := exec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", emptyOnly)
	if err != nil || n != 1 || len(emptyOnly[0].Effort.SupportedLevels) != 0 {
		t.Fatalf("explicit empty effort overwritten: count=%d, effort=%+v, err=%v", n, emptyOnly[0].Effort, err)
	}

	for name, bad := range map[string]string{
		"string effort":  `{"data":[{"id":"m","effort":"high"}]}`,
		"null levels":    `{"data":[{"id":"m","effort":{"supported_levels":null}}]}`,
		"numeric levels": `{"data":[{"id":"m","effort":{"supported_levels":[1]}}]}`,
	} {
		if got, err := catalogExecutor(t, catalogReply{status: http.StatusOK, body: bad}).FetchModelCatalog(t.Context(), target); err == nil || got != nil {
			t.Errorf("%s: got models=%v, err=%v, want error", name, got, err)
		}
	}
}

func TestFillModelMetadataProtocolsAndAuthority(t *testing.T) {
	t.Parallel()

	const catalog = `{
		"openai":{"models":{
			"chat-m":{"limit":{"input":100000,"context":200000,"output":32000},"reasoning_options":[{"type":"effort","values":["low","medium","high","max","auto"]}]},
			"chat-nomed":{"limit":{"context":128000,"output":16000},"reasoning_options":[{"type":"effort","values":["auto","low","max"]}]},
			"dup":{"limit":{"context":64000,"output":4096},"reasoning_options":[{"type":"effort","values":["low","high"]}]},
			"partial-pair":{"limit":{"context":1000,"output":2000}},
			"too-large-out":{"limit":{"context":8192,"output":8192}},
			"too-small-ctx":{"limit":{"context":128,"output":1024}},
			"only-unsupported":{"reasoning_options":[{"type":"effort","values":["persistent","bogus"]}]}
		}},
		"deepseek":{"models":{
			"ds-m":{"limit":{"input":"ignored","context":128000,"output":16000},"reasoning_options":[{"type":"effort","values":["none","auto","low","high","max"]}]},
			"ds-nohigh":{"limit":{"context":64000,"output":8192},"reasoning_options":[{"type":"effort","values":["none","minimal","low"]}]}
		}},
		"google":{"models":{
			"gem-m":{"limit":{"input":false,"context":1048576,"output":65536},"reasoning_options":[{"type":"effort","values":["none","auto","low","medium","high","xhigh","max"]}]}
		}},
		"anthropic":{"models":{
			"msg-m":{"limit":{"input":[],"context":200000,"output":64000},"reasoning_options":"ignored"}
		}}
	}`
	page := catalogReply{status: http.StatusOK, body: catalog}

	// ChatCompletions prefers limit.input, collapses max->high, drops auto, defaults to medium else first.
	chatModels := []llm.ModelSpec{{ID: "chat-m"}, {ID: "chat-nomed"}, {ID: "dup"}, {ID: "dup"}}
	n, err := catalogExecutor(t, page).FillModelMetadata(t.Context(), llm.ProtocolChatCompletions, "", chatModels)
	if err != nil || n != 4 {
		t.Fatalf("chat: count=%d, err=%v", n, err)
	}
	assertOptInt64(t, "chat-m context", chatModels[0].ContextWindow, 100000)
	assertEffort(t, "chat-m effort", chatModels[0].Effort, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh}, llm.ReasoningEffortMedium)
	assertOptInt64(t, "chat-nomed context", chatModels[1].ContextWindow, 128000)
	assertEffort(t, "chat-nomed effort", chatModels[1].Effort, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}, llm.ReasoningEffortLow)
	if chatModels[2].ContextWindow == chatModels[3].ContextWindow || chatModels[2].MaxOutputTokens == chatModels[3].MaxOutputTokens ||
		&chatModels[2].Effort.SupportedLevels[0] == &chatModels[3].Effort.SupportedLevels[0] {
		t.Error("duplicate model entries must not share allocated pointers or slices")
	}

	// DeepSeek ignores invalid limit.input, drops none/auto, defaults to high else first.
	dsModels := []llm.ModelSpec{{ID: "ds-m"}, {ID: "ds-nohigh"}}
	n, err = catalogExecutor(t, page).FillModelMetadata(t.Context(), llm.ProtocolDeepSeekResponses, "", dsModels)
	if err != nil || n != 2 {
		t.Fatalf("deepseek: count=%d, err=%v", n, err)
	}
	assertOptInt64(t, "ds-m context", dsModels[0].ContextWindow, 128000)
	assertEffort(t, "ds-m effort", dsModels[0].Effort, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh, llm.ReasoningEffortMax}, llm.ReasoningEffortHigh)
	assertEffort(t, "ds-nohigh effort", dsModels[1].Effort, []llm.ReasoningEffort{llm.ReasoningEffortMinimal, llm.ReasoningEffortLow}, llm.ReasoningEffortMinimal)

	// Gemini Interactions ignores invalid limit.input, collapses xhigh/max->high, drops none/auto, leaves default empty.
	gemModels := []llm.ModelSpec{{ID: "gem-m"}}
	n, err = catalogExecutor(t, page).FillModelMetadata(t.Context(), llm.ProtocolGeminiInteractions, "", gemModels)
	if err != nil || n != 1 {
		t.Fatalf("gemini: count=%d, err=%v", n, err)
	}
	assertOptInt64(t, "gem-m context", gemModels[0].ContextWindow, 1048576)
	assertEffort(t, "gem-m effort", gemModels[0].Effort, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh}, "")

	// Messages ignores invalid limit.input and reasoning_options, never fills Effort, and skips fetch if limits exist.
	msgModels := []llm.ModelSpec{{ID: "msg-m"}}
	exec := catalogExecutor(t, page)
	n, err = exec.FillModelMetadata(t.Context(), llm.ProtocolMessages, "", msgModels)
	if err != nil || n != 1 {
		t.Fatalf("messages: count=%d, err=%v", n, err)
	}
	assertOptInt64(t, "msg-m context", msgModels[0].ContextWindow, 200000)
	assertOptInt64(t, "msg-m output", msgModels[0].MaxOutputTokens, 64000)
	if msgModels[0].Effort != nil || msgModels[0].SupportsReasoning != nil {
		t.Errorf("messages must not fill effort: %+v", msgModels[0])
	}
	if n, err = exec.FillModelMetadata(t.Context(), llm.ProtocolMessages, "", msgModels); err != nil || n != 0 {
		t.Fatalf("messages complete catalog should skip fetch: count=%d, err=%v", n, err)
	}

	// Upstream authority, limit consistency, and filled window count.
	existingEffort := &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortHigh}, DefaultLevel: llm.ReasoningEffortHigh}
	authModels := []llm.ModelSpec{
		{ID: "chat-m", ContextWindow: new(int64(50000)), MaxOutputTokens: new(int64(4096)), Effort: existingEffort},
		{ID: "chat-m", ContextWindow: new(int64(50000)), SupportsReasoning: new(false)},
		{ID: "partial-pair"},
		{ID: "too-large-out", ContextWindow: new(int64(4096))},
		{ID: "too-small-ctx", MaxOutputTokens: new(int64(512))},
		{ID: "only-unsupported"},
	}
	n, err = catalogExecutor(t, page).FillModelMetadata(t.Context(), llm.ProtocolResponses, "openai", authModels)
	if err != nil || n != 1 {
		t.Fatalf("authority: count=%d, err=%v", n, err)
	}
	assertOptInt64(t, "authoritative context", authModels[0].ContextWindow, 50000)
	assertOptInt64(t, "authoritative output", authModels[0].MaxOutputTokens, 4096)
	assertEffort(t, "authoritative effort", authModels[0].Effort, []llm.ReasoningEffort{llm.ReasoningEffortHigh}, llm.ReasoningEffortHigh)
	assertOptInt64(t, "filled output only", authModels[1].MaxOutputTokens, 32000)
	if authModels[1].Effort != nil || authModels[1].SupportsReasoning == nil || *authModels[1].SupportsReasoning {
		t.Errorf("supports_reasoning=false must block effort fill: %+v", authModels[1])
	}
	assertOptInt64(t, "partial-pair context", authModels[2].ContextWindow, 1000)
	if authModels[2].MaxOutputTokens != nil {
		t.Errorf("partial-pair must not fill output > context: %v", *authModels[2].MaxOutputTokens)
	}
	if authModels[3].MaxOutputTokens != nil {
		t.Errorf("too-large-out must stay nil: %v", *authModels[3].MaxOutputTokens)
	}
	if authModels[4].ContextWindow != nil {
		t.Errorf("too-small-ctx must stay nil: %v", *authModels[4].ContextWindow)
	}
	if authModels[5].Effort != nil || authModels[5].SupportsReasoning != nil {
		t.Errorf("only-unsupported must stay nil: %+v", authModels[5])
	}

	// ACP is a no-op; invalid protocol fails without making an HTTP call.
	noReqExec := catalogExecutor(t)
	if n, err := noReqExec.FillModelMetadata(t.Context(), llm.ProtocolACP, "openai", []llm.ModelSpec{{ID: "m"}}); err != nil || n != 0 {
		t.Fatalf("ACP should be a no-op: count=%d, err=%v", n, err)
	}
	if n, err := noReqExec.FillModelMetadata(t.Context(), llm.Protocol("unknown"), "", []llm.ModelSpec{{ID: "m"}}); err == nil || n != 0 {
		t.Fatalf("invalid protocol: count=%d, err=%v, want error", n, err)
	}
}

func TestFillModelMetadataTimeouts(t *testing.T) {
	t.Parallel()

	// Default executor uses an independent short deadline (< 60s default request timeout).
	var gotDeadline time.Time
	var hasDeadline bool
	defaultExec := wire.NewExecutor(wire.Options{HTTPClient: &http.Client{Transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
		gotDeadline, hasDeadline = req.Context().Deadline()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"openai":{"models":{}}}`))}, nil
	})}})
	if _, err := defaultExec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", []llm.ModelSpec{{ID: "m"}}); err != nil {
		t.Fatalf("deadline probe: %v", err)
	}
	if !hasDeadline || time.Until(gotDeadline) > 16*time.Second {
		t.Fatalf("expected independent short deadline <= 15s, has=%t remaining=%s", hasDeadline, time.Until(gotDeadline))
	}

	// Header stall respects shorter executor RequestTimeout.
	hdrExec := wire.NewExecutor(wire.Options{
		RequestTimeout: 40 * time.Millisecond,
		HTTPClient: &http.Client{Transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})},
	})
	models := []llm.ModelSpec{{ID: "m"}}
	if n, err := hdrExec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", models); !errors.Is(err, context.DeadlineExceeded) || n != 0 || models[0].ContextWindow != nil {
		t.Fatalf("header timeout: count=%d, err=%v, models=%+v", n, err, models)
	}

	// Body stall respects shorter StreamIdleTimeout.
	bodyExec := wire.NewExecutor(wire.Options{
		StreamIdleTimeout: 40 * time.Millisecond,
		HTTPClient: &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: &blockingReadBody{done: make(chan struct{})}}, nil
		})},
	})
	if n, err := bodyExec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", models); !errors.Is(err, context.DeadlineExceeded) || n != 0 || models[0].ContextWindow != nil {
		t.Fatalf("body timeout: count=%d, err=%v, models=%+v", n, err, models)
	}

	// Caller cancellation aborts cleanly.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if n, err := defaultExec.FillModelMetadata(ctx, llm.ProtocolResponses, "", models); !errors.Is(err, context.Canceled) || n != 0 || models[0].ContextWindow != nil {
		t.Fatalf("caller cancel: count=%d, err=%v, models=%+v", n, err, models)
	}

	// Shorter injected HTTPClient.Timeout is honored without mutating caller client.
	shortClient := &http.Client{
		Timeout: 40 * time.Millisecond,
		Transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}),
	}
	shortExec := wire.NewExecutor(wire.Options{HTTPClient: shortClient})
	if n, err := shortExec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", models); !errors.Is(err, context.DeadlineExceeded) || n != 0 {
		t.Fatalf("client timeout: count=%d, err=%v", n, err)
	}
	if shortClient.Timeout != 40*time.Millisecond {
		t.Errorf("caller HTTPClient.Timeout mutated to %s", shortClient.Timeout)
	}
}

func TestFillModelMetadataSecurity(t *testing.T) {
	t.Parallel()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	u, _ := url.Parse("https://models.dev/api.json")
	jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "secret-cookie", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}})

	var seenRequests int
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			t.Fatal("injected CheckRedirect must not run")
			return nil
		},
		Transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
			seenRequests++
			if len(req.Header) != 1 || req.Header.Get("Accept") != "application/json" || req.Header.Get("Cookie") != "" {
				t.Errorf("unexpected outbound headers: %v", req.Header)
			}
			if seenRequests == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Set-Cookie": {"tracker=1"}},
					Body:       io.NopCloser(strings.NewReader(`{"openai":{"models":{"m":{"limit":{"context":4096}}}}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": {"https://evil.invalid/api.json"}},
				Body:       io.NopCloser(strings.NewReader("redirect-secret")),
			}, nil
		}),
	}
	exec := wire.NewExecutor(wire.Options{HTTPClient: client})
	first := []llm.ModelSpec{{ID: "m"}}
	if n, err := exec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", first); err != nil || n != 1 {
		t.Fatalf("first fetch: count=%d, err=%v", n, err)
	}
	second := []llm.ModelSpec{{ID: "m"}}
	if n, err := exec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", second); err == nil || n != 0 || second[0].ContextWindow != nil || strings.Contains(err.Error(), "redirect-secret") {
		t.Fatalf("redirect fetch: count=%d, err=%v, models=%+v", n, err, second)
	}
	if seenRequests != 2 {
		t.Fatalf("expected exactly 2 requests (no redirect follow), got %d", seenRequests)
	}
	if client.Jar != jar {
		t.Error("caller HTTPClient.Jar was mutated")
	}

	// Oversized Content-Length must fail before reading the body.
	unread := &failOnReadBody{}
	bigExec := wire.NewExecutor(wire.Options{HTTPClient: &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: (32 << 20) + 1,
			Body:          unread,
		}, nil
	})}})
	if n, err := bigExec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", second); err == nil || n != 0 || unread.read {
		t.Fatalf("oversized Content-Length: count=%d, read=%t, err=%v", n, unread.read, err)
	}

	// Non-200 error must not leak upstream body text.
	errExec := catalogExecutor(t, catalogReply{status: http.StatusInternalServerError, body: "upstream-secret-text"})
	if n, err := errExec.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", second); err == nil || n != 0 || strings.Contains(err.Error(), "upstream-secret-text") {
		t.Fatalf("upstream 500: count=%d, err=%v", n, err)
	}

	// Streaming body exceeding 32 MiB without Content-Length fails cleanly.
	chunked := catalogExecutor(t, catalogReply{status: http.StatusOK, body: `{"openai":{"models":{"m":{"limit":{"context":4096}}}}}` + strings.Repeat(" ", 32<<20)})
	if n, err := chunked.FillModelMetadata(t.Context(), llm.ProtocolResponses, "", second); err == nil || n != 0 || second[0].ContextWindow != nil {
		t.Fatalf("chunked oversized: count=%d, err=%v, models=%+v", n, err, second)
	}
}

func TestFillModelMetadataParsingAndDegradation(t *testing.T) {
	t.Parallel()

	// Individual malformed rows degrade without blocking valid sibling rows.
	const mixed = `{
		"openai":{"models":{
			"valid":{"limit":{"context":8192,"output":2048},"reasoning_options":[{"values":"ignored","type":"other"},{"values":["low","high"],"type":"effort"}]},
			"bad-limit":{"limit":false},
			"zero-ctx":{"limit":{"context":0}},
			"neg-ctx":{"limit":{"context":-1}},
			"float-ctx":{"limit":{"context":1.5}},
			"overflow-ctx":{"limit":{"context":9223372036854775808}},
			"percent-overflow":{"limit":{"context":922337203685477580}},
			"bad-out":{"limit":{"context":8192,"output":"64"}},
			"null-input":{"limit":{"input":null,"context":8192}},
			"bad-opts":{"limit":{"context":8192},"reasoning_options":{}},
			"bad-effort-values":{"limit":{"context":8192},"reasoning_options":[{"type":"effort","values":"high"}]},
			"bad-effort-item":{"limit":{"context":8192},"reasoning_options":[{"type":"effort","values":["low",2]}]},
			"values-before-effort-bad":{"limit":{"context":8192},"reasoning_options":[{"values":"bad","type":"effort"}]},
			"dup-effort":{"limit":{"context":8192},"reasoning_options":[{"type":"effort","values":[]},{"type":"effort","values":["high"]}]},
			"primary-bad":{"limit":{"context":0}}
		}},
		"google":{"models":{
			"primary-bad":{"limit":{"context":99999}},
			"google-only":{"limit":{"context":65536}}
		}},
		"other":{"models":false}
	}`
	models := []llm.ModelSpec{
		{ID: "valid"},
		{ID: "bad-limit"},
		{ID: "zero-ctx"},
		{ID: "neg-ctx"},
		{ID: "float-ctx"},
		{ID: "overflow-ctx"},
		{ID: "percent-overflow"},
		{ID: "bad-out"},
		{ID: "null-input"},
		{ID: "bad-opts"},
		{ID: "bad-effort-values"},
		{ID: "bad-effort-item"},
		{ID: "values-before-effort-bad"},
		{ID: "dup-effort"},
		{ID: "primary-bad"},
		{ID: "google-only"},
	}
	n, err := catalogExecutor(t, catalogReply{status: http.StatusOK, body: mixed}).FillModelMetadata(t.Context(), llm.ProtocolResponses, "", models)
	if err != nil || n != 2 {
		t.Fatalf("mixed rows: count=%d, err=%v", n, err)
	}
	assertOptInt64(t, "valid context", models[0].ContextWindow, 8192)
	assertOptInt64(t, "valid output", models[0].MaxOutputTokens, 2048)
	assertEffort(t, "valid effort", models[0].Effort, []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}, llm.ReasoningEffortLow)
	for i := 1; i < len(models)-1; i++ {
		if models[i].ContextWindow != nil || models[i].MaxOutputTokens != nil || models[i].Effort != nil {
			t.Errorf("malformed/shadowed row %q should stay empty: %+v", models[i].ID, models[i])
		}
	}
	assertOptInt64(t, "google-only context", models[len(models)-1].ContextWindow, 65536)

	// Missing optional partitions in auto mode still fill available partitions.
	onlyGoogle := catalogReply{status: http.StatusOK, body: `{"google":{"models":{"gemini-2.5-pro":{"limit":{"context":1048576}}}}}`}
	gem := []llm.ModelSpec{{ID: "gemini-2.5-pro"}}
	if n, err := catalogExecutor(t, onlyGoogle).FillModelMetadata(t.Context(), llm.ProtocolResponses, "", gem); err != nil || n != 1 {
		t.Fatalf("partial partitions: count=%d, err=%v", n, err)
	}
	assertOptInt64(t, "gemini-2.5-pro fallback", gem[0].ContextWindow, 1048576)

	// Structural errors abort the whole fetch and leave models untouched.
	for name, body := range map[string]string{
		"non-object root":         `[]`,
		"missing models key":      `{"openai":{}}`,
		"invalid models value":    `{"openai":{"models":false}}`,
		"duplicate key in row":    `{"openai":{"models":{"m":{"limit":{"context":1,"context":2}}}}}`,
		"duplicate top-level key": `{"openai":{"models":{}},"openai":{"models":{}}}`,
		"invalid skipped suffix":  `{"openai":{"models":{"m":{"limit":{"context":8192}}}},"other":[}`,
		"trailing token":          `{"openai":{"models":{"m":{"limit":{"context":8192}}}}}{}`,
	} {
		probe := []llm.ModelSpec{{ID: "m"}}
		if n, err := catalogExecutor(t, catalogReply{status: http.StatusOK, body: body}).FillModelMetadata(t.Context(), llm.ProtocolResponses, "", probe); err == nil || n != 0 || probe[0].ContextWindow != nil {
			t.Errorf("%s: count=%d, err=%v, models=%+v, want error", name, n, err, probe)
		}
	}
}

func assertOptInt64(t *testing.T, label string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %d", label, got, want)
	}
}

func assertOptTrue(t *testing.T, label string, got *bool) {
	t.Helper()
	if got == nil || !*got {
		t.Errorf("%s = %v, want true", label, got)
	}
}

func assertEffort(t *testing.T, label string, got *llm.ModelEffort, wantLevels []llm.ReasoningEffort, wantDefault llm.ReasoningEffort) {
	t.Helper()
	if got == nil || got.DefaultLevel != wantDefault || !slices.Equal(got.SupportedLevels, wantLevels) {
		t.Errorf("%s = %+v, want levels=%v default=%q", label, got, wantLevels, wantDefault)
	}
}

func TestFetchUpstreamCatalogInputTokenLimitSplit(t *testing.T) {
	t.Parallel()

	// Gemini inputTokenLimit must map to InputTokenLimit and never populate ContextWindow.
	gemTarget := newResponsesTestTarget(llm.GeminiInteractionsConfig{}, "https://gemini.invalid")
	gemPage1 := catalogReply{
		status: http.StatusOK,
		body: `{"models":[` +
			`{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","inputTokenLimit":1048576,"outputTokenLimit":65536,"thinking":true,"supportedGenerationMethods":["generateContent"]},` +
			`{"name":"models/gemini-both","inputTokenLimit":1000000,"context_window":1048576,"outputTokenLimit":65536,"supportedGenerationMethods":["generateContent"]},` +
			`{"name":"models/gemini-inconsistent","inputTokenLimit":2000,"context_window":1000,"outputTokenLimit":512,"supportedGenerationMethods":["generateContent"]},` +
			`{"name":"models/gemini-paged","inputTokenLimit":100000,"outputTokenLimit":16384,"supportedGenerationMethods":["generateContent"]}` +
			`],"nextPageToken":"page-2"}`,
	}
	gemPage2 := catalogReply{
		status: http.StatusOK,
		body: `{"models":[` +
			`{"name":"models/gemini-paged","context_window":50000,"supportedGenerationMethods":["generateContent"]},` +
			`{"name":"models/gemini-paged","context_window":200000,"supportedGenerationMethods":["generateContent"]}` +
			`]}`,
	}
	gemCat, err := catalogExecutor(t, gemPage1, gemPage2).FetchUpstreamCatalog(t.Context(), gemTarget)
	if err != nil || len(gemCat.Models) != 4 {
		t.Fatalf("gemini FetchUpstreamCatalog: models=%+v, err=%v", gemCat.Models, err)
	}
	if gemCat.Models[0].ContextWindow != nil {
		t.Errorf("gemini-2.5-pro ContextWindow = %v, want nil", *gemCat.Models[0].ContextWindow)
	}
	assertOptInt64(t, "gemini-2.5-pro input", gemCat.Models[0].InputTokenLimit, 1048576)
	assertOptInt64(t, "gemini-2.5-pro output", gemCat.Models[0].MaxOutputTokens, 65536)
	assertOptInt64(t, "gemini-both context", gemCat.Models[1].ContextWindow, 1048576)
	assertOptInt64(t, "gemini-both input", gemCat.Models[1].InputTokenLimit, 1000000)
	assertOptInt64(t, "gemini-both output", gemCat.Models[1].MaxOutputTokens, 65536)
	assertOptInt64(t, "gemini-inconsistent context", gemCat.Models[2].ContextWindow, 1000)
	if gemCat.Models[2].InputTokenLimit != nil {
		t.Errorf("gemini-inconsistent InputTokenLimit = %v, want nil when > ContextWindow", *gemCat.Models[2].InputTokenLimit)
	}
	assertOptInt64(t, "gemini-paged context", gemCat.Models[3].ContextWindow, 200000)
	assertOptInt64(t, "gemini-paged input", gemCat.Models[3].InputTokenLimit, 100000)

	// Messages max_input_tokens must map to InputTokenLimit and never populate ContextWindow.
	msgTarget := newResponsesTestTarget(llm.MessagesConfig{}, "https://anthropic.invalid")
	msgBody := `{"data":[` +
		`{"id":"claude-sonnet-4","max_input_tokens":200000,"max_tokens":64000,"capabilities":{"tool_use":{"supported":true},"thinking":{"supported":true},"image_input":{"supported":true}}},` +
		`{"id":"claude-gateway","max_input_tokens":200000,"context_length":264000,"max_tokens":64000}` +
		`]}`
	msgCat, err := catalogExecutor(t, catalogReply{status: http.StatusOK, body: msgBody}).FetchUpstreamCatalog(t.Context(), msgTarget)
	if err != nil || len(msgCat.Models) != 2 {
		t.Fatalf("messages FetchUpstreamCatalog: models=%+v, err=%v", msgCat.Models, err)
	}
	if msgCat.Models[0].ContextWindow != nil {
		t.Errorf("claude-sonnet-4 ContextWindow = %v, want nil", *msgCat.Models[0].ContextWindow)
	}
	assertOptInt64(t, "claude-sonnet-4 input", msgCat.Models[0].InputTokenLimit, 200000)
	assertOptInt64(t, "claude-sonnet-4 output", msgCat.Models[0].MaxOutputTokens, 64000)
	assertOptTrue(t, "claude-sonnet-4 tools", msgCat.Models[0].SupportsTools)
	assertOptTrue(t, "claude-sonnet-4 reasoning", msgCat.Models[0].SupportsReasoning)
	assertOptTrue(t, "claude-sonnet-4 vision", msgCat.Models[0].SupportsVision)
	assertOptInt64(t, "claude-gateway context", msgCat.Models[1].ContextWindow, 264000)
	assertOptInt64(t, "claude-gateway input", msgCat.Models[1].InputTokenLimit, 200000)
	assertOptInt64(t, "claude-gateway output", msgCat.Models[1].MaxOutputTokens, 64000)

	// Context aliases (context_window, max_context_window, context_length, context, window) map to ContextWindow,
	// while non-numeric context payloads and override-only fields are safely ignored.
	openAITarget := newResponsesTestTarget(llm.ChatCompletionsConfig{}, "https://openai.invalid")
	openAIBody := `{"data":[` +
		`{"id":"m-ctx","context":128000,"input_token_limit":96000,"max_output_tokens":16384,"effective_context_window_percent":95,"auto_compaction_token_limit":"ignored"},` +
		`{"id":"m-win","window":65536,"top_provider":{"max_completion_tokens":8192}},` +
		`{"id":"m-obj-ctx","context":{"kind":"chat"},"context_length":32768}` +
		`]}`
	openAICat, err := catalogExecutor(t, catalogReply{status: http.StatusOK, body: openAIBody}).FetchUpstreamCatalog(t.Context(), openAITarget)
	if err != nil || len(openAICat.Models) != 3 {
		t.Fatalf("chat FetchUpstreamCatalog: models=%+v, err=%v", openAICat.Models, err)
	}
	assertOptInt64(t, "m-ctx context", openAICat.Models[0].ContextWindow, 128000)
	assertOptInt64(t, "m-ctx input", openAICat.Models[0].InputTokenLimit, 96000)
	assertOptInt64(t, "m-ctx output", openAICat.Models[0].MaxOutputTokens, 16384)
	if openAICat.Models[0].EffectiveContextWindowPercent != nil || openAICat.Models[0].AutoCompactionTokenLimit != nil {
		t.Errorf("m-ctx should not decode override-only compaction fields from upstream: %+v", openAICat.Models[0])
	}
	assertOptInt64(t, "m-win context", openAICat.Models[1].ContextWindow, 65536)
	assertOptInt64(t, "m-win output", openAICat.Models[1].MaxOutputTokens, 8192)
	assertOptInt64(t, "m-obj-ctx context", openAICat.Models[2].ContextWindow, 32768)
}

func TestFetchUpstreamCatalogEffortPresence(t *testing.T) {
	t.Parallel()

	respTarget := newResponsesTestTarget(llm.ResponsesConfig{}, "https://openai.invalid")
	respPage1 := catalogReply{
		status: http.StatusOK,
		body: `{"models":[` +
			`{"slug":"explicit-empty","supported_reasoning_levels":[]},` +
			`{"slug":"filtered-empty","supported_reasoning_levels":[{"effort":"persistent"}]},` +
			`{"slug":"filtered-default","supported_reasoning_levels":[{"effort":"high"},{"effort":"ultra"}],"default_reasoning_level":"persistent"},` +
			`{"slug":"default-only-filtered","default_reasoning_level":"persistent"},` +
			`{"slug":"default-only-auto","default_reasoning_level":"auto"},` +
			`{"slug":"embedded-empty","effort":{"supported_levels":[]}},` +
			`{"slug":"embedded-filtered","effort":{"supported_levels":["unknown"],"default_level":"persistent"}},` +
			`{"slug":"embedded-default-only","effort":{"default_level":"medium"}},` +
			`{"slug":"omitted"},` +
			`{"slug":"null-effort","effort":null}` +
			`],"next_cursor":"c2"}`,
	}
	respPage2 := catalogReply{
		status: http.StatusOK,
		body: `{"models":[` +
			`{"slug":"filtered-empty","effort":null},` +
			`{"slug":"omitted","supported_reasoning_levels":[{"effort":"high"}]}` +
			`]}`,
	}
	respCat, err := catalogExecutor(t, respPage1, respPage2).FetchUpstreamCatalog(t.Context(), respTarget)
	if err != nil || len(respCat.Models) != 10 {
		t.Fatalf("responses FetchUpstreamCatalog: models=%+v, err=%v", respCat.Models, err)
	}
	wantRespPresence := map[string]domain.EffortPresence{
		"explicit-empty":        {LevelsDeclared: true, DefaultDeclared: false},
		"filtered-empty":        {LevelsDeclared: true, DefaultDeclared: false},
		"filtered-default":      {LevelsDeclared: true, DefaultDeclared: true},
		"default-only-filtered": {LevelsDeclared: false, DefaultDeclared: true},
		"default-only-auto":     {LevelsDeclared: false, DefaultDeclared: true},
		"embedded-empty":        {LevelsDeclared: true, DefaultDeclared: false},
		"embedded-filtered":     {LevelsDeclared: true, DefaultDeclared: true},
		"embedded-default-only": {LevelsDeclared: false, DefaultDeclared: true},
		"omitted":               {LevelsDeclared: false, DefaultDeclared: false},
		"null-effort":           {LevelsDeclared: false, DefaultDeclared: false},
	}
	for id, want := range wantRespPresence {
		if got := respCat.Presence[id]; got != want {
			t.Errorf("responses presence[%q] = %+v, want %+v", id, got, want)
		}
	}
	if respCat.Models[0].Effort == nil || respCat.Models[0].Effort.SupportedLevels == nil || len(respCat.Models[0].Effort.SupportedLevels) != 0 {
		t.Errorf("explicit-empty effort = %+v, want non-nil empty SupportedLevels", respCat.Models[0].Effort)
	}
	if respCat.Models[1].Effort == nil || len(respCat.Models[1].Effort.SupportedLevels) != 0 {
		t.Errorf("filtered-empty effort = %+v, want empty normalized levels", respCat.Models[1].Effort)
	}
	assertEffort(t, "filtered-default", respCat.Models[2].Effort, []llm.ReasoningEffort{llm.ReasoningEffortHigh, llm.ReasoningEffortMax}, "")

	// DeepSeek preserves declaration presence even when normalization drops none/auto.
	dsTarget := newResponsesTestTarget(llm.DeepSeekResponsesConfig{}, "https://deepseek.invalid")
	dsBody := `{"data":[` +
		`{"id":"ds-filtered","effort":{"supported_levels":["none","auto"],"default_level":"auto"}},` +
		`{"id":"ds-empty","effort":{"supported_levels":[]}},` +
		`{"id":"ds-default-only","effort":{"default_level":"high"}},` +
		`{"id":"ds-omitted"}` +
		`]}`
	dsCat, err := catalogExecutor(t, catalogReply{status: http.StatusOK, body: dsBody}).FetchUpstreamCatalog(t.Context(), dsTarget)
	if err != nil || len(dsCat.Models) != 4 {
		t.Fatalf("deepseek FetchUpstreamCatalog: models=%+v, err=%v", dsCat.Models, err)
	}
	wantDSPresence := map[string]domain.EffortPresence{
		"ds-filtered":     {LevelsDeclared: true, DefaultDeclared: true},
		"ds-empty":        {LevelsDeclared: true, DefaultDeclared: false},
		"ds-default-only": {LevelsDeclared: false, DefaultDeclared: true},
		"ds-omitted":      {LevelsDeclared: false, DefaultDeclared: false},
	}
	for id, want := range wantDSPresence {
		if got := dsCat.Presence[id]; got != want {
			t.Errorf("deepseek presence[%q] = %+v, want %+v", id, got, want)
		}
	}
	if dsCat.Models[0].Effort == nil || len(dsCat.Models[0].Effort.SupportedLevels) != 0 || dsCat.Models[0].Effort.DefaultLevel != "" {
		t.Errorf("ds-filtered normalized effort = %+v, want empty levels and empty default", dsCat.Models[0].Effort)
	}

	// FetchModelCatalog remains a thin compatibility wrapper returning the same Models.
	wrappedModels, err := catalogExecutor(t, catalogReply{status: http.StatusOK, body: dsBody}).FetchModelCatalog(t.Context(), dsTarget)
	if err != nil || len(wrappedModels) != len(dsCat.Models) {
		t.Fatalf("FetchModelCatalog wrapper: models=%+v, err=%v", wrappedModels, err)
	}
	for i := range dsCat.Models {
		if !wrappedModels[i].Equal(dsCat.Models[i]) {
			t.Errorf("wrapper model[%d] = %+v, want %+v", i, wrappedModels[i], dsCat.Models[i])
		}
	}
}
