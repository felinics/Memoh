package wire

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestParseRetryAfterHeaderAndHTTPPropagation(t *testing.T) {
	t.Parallel()
	if d, at := parseRetryAfterHeader("12"); d != 12*time.Second || at != nil {
		t.Fatalf("seconds Retry-After = (%v, %v), want (12s, nil)", d, at)
	}
	if d, at := parseRetryAfterHeader("0"); d != 0 || at != nil {
		t.Fatalf("zero Retry-After = (%v, %v), want (0, nil)", d, at)
	}
	dateStr := "Mon, 28 Dec 2026 12:05:00 GMT"
	d, at := parseRetryAfterHeader(dateStr)
	if d != 0 || at == nil || at.UTC().Format(http.TimeFormat) != dateStr {
		t.Fatalf("HTTP-date Retry-After = (%v, %v), want %s", d, at, dateStr)
	}
	if d, at := parseRetryAfterHeader("not-a-date"); d != 0 || at != nil {
		t.Fatalf("invalid Retry-After = (%v, %v), want (0, nil)", d, at)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "9")
		w.Header().Set("X-Request-ID", "req_retry_9")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","param":"input","message":"slow down"}}`)
	}))
	defer srv.Close()

	exec := NewExecutor(Options{AllowInsecureCustomBaseURL: true, HTTPClient: srv.Client()})
	target := mustTestResponsesTarget(t, srv.URL)
	_, err := exec.Stream(t.Context(), target, llm.StreamRequest{
		Input: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	}, nil)
	pe, ok := errors.AsType[*llm.ProtocolError](err)
	if !ok || pe.StatusCode != http.StatusTooManyRequests || !pe.Retryable ||
		pe.RetryAfter != 9*time.Second || pe.RequestID != "req_retry_9" ||
		pe.ErrorType != "rate_limit_error" || pe.ErrorParam != "input" {
		t.Fatalf("unexpected ProtocolError: %#v", err)
	}
}

func TestResponsesPromptCacheKeyAndWebSocketV2IncrementalAndFallback(t *testing.T) {
	t.Parallel()
	var wsUpgrades, httpPosts atomic.Int32
	var frames []map[string]any

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			httpPosts.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get(responsesWebSocketBetaHeader) != responsesWebSocketBetaValue {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wsUpgrades.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		for turn := 1; turn <= 2; turn++ {
			_, raw, readErr := conn.Read(r.Context())
			if readErr != nil {
				return
			}
			var reqObj map[string]any
			if uErr := json.Unmarshal(raw, &reqObj); uErr != nil {
				return
			}
			frames = append(frames, reqObj)

			respID := "resp_ws_1"
			replyText := "first reply"
			if turn == 2 {
				respID = "resp_ws_2"
				replyText = "second reply"
			}
			events := []string{
				`{"type":"response.output_text.delta","output_index":0,"delta":"` + replyText + `"}`,
				`{"type":"response.completed","response":{"id":"` + respID + `","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + replyText + `"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
			}
			for _, ev := range events {
				if wErr := conn.Write(r.Context(), websocket.MessageText, []byte(ev)); wErr != nil {
					return
				}
			}
		}
	}))
	defer wsSrv.Close()

	exec := NewExecutor(Options{
		AllowInsecureCustomBaseURL: true,
		EnableResponsesWebSocket:   new(true),
		HTTPClient:                 wsSrv.Client(),
	})
	target := mustTestResponsesTarget(t, wsSrv.URL)
	sessionKey := "sess-ws-1"

	req1 := llm.StreamRequest{
		Model:               "gpt-5",
		SystemPrompt:        "be helpful",
		PromptCacheKey:      "cache-sess-1",
		ResponsesSessionKey: sessionKey,
		Input:               []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hello"}},
	}
	var got1 []llm.InputItem
	res1, err := exec.Stream(t.Context(), target, req1, func(ev llm.StreamEvent) error {
		if out, ok := ev.(llm.OutputItemEvent); ok {
			got1 = append(got1, out.Item)
		}
		return nil
	})
	if err != nil || res1.FinishReason != llm.FinishReasonStop || len(got1) != 1 {
		t.Fatalf("ws turn 1 = (%+v, %+v, %v)", res1, got1, err)
	}

	req2 := req1
	req2.Input = []llm.InputItem{
		llm.MessageItem{Role: llm.RoleUser, Text: "hello"},
		llm.MessageItem{Role: llm.RoleAssistant, Text: "first reply"},
		llm.MessageItem{Role: llm.RoleUser, Text: "follow up"},
	}
	res2, err := exec.Stream(t.Context(), target, req2, nil)
	if err != nil || res2.FinishReason != llm.FinishReasonStop {
		t.Fatalf("ws turn 2 = (%+v, %v)", res2, err)
	}
	if wsUpgrades.Load() != 1 || httpPosts.Load() != 0 || len(frames) != 2 {
		t.Fatalf("ws reuse failed: upgrades=%d httpPosts=%d frames=%d", wsUpgrades.Load(), httpPosts.Load(), len(frames))
	}
	if frames[0]["type"] != "response.create" || frames[0]["prompt_cache_key"] != "cache-sess-1" || frames[0]["previous_response_id"] != nil {
		t.Fatalf("unexpected frame 0: %+v", frames[0])
	}
	if frames[1]["previous_response_id"] != "resp_ws_1" {
		t.Fatalf("frame 1 missing previous_response_id: %+v", frames[1])
	}
	deltaInput, _ := frames[1]["input"].([]any)
	if len(deltaInput) != 1 {
		t.Fatalf("frame 1 expected incremental delta of 1 item, got %d: %+v", len(deltaInput), frames[1]["input"])
	}

	// Verify fallback to HTTP SSE when upstream rejects WebSocket upgrade with 404/405.
	var sseHits atomic.Int32
	var sseCacheKey string
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		sseHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		sseCacheKey, _ = body["prompt_cache_key"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sse\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"via sse\"}]}]}}\n\n")
	}))
	defer sseSrv.Close()

	sseExec := NewExecutor(Options{
		AllowInsecureCustomBaseURL: true,
		EnableResponsesWebSocket:   new(true),
		HTTPClient:                 sseSrv.Client(),
	})
	sseTarget := mustTestResponsesTarget(t, sseSrv.URL)
	sseRes, err := sseExec.Stream(t.Context(), sseTarget, llm.StreamRequest{
		Model:               "gpt-5",
		PromptCacheKey:      "cache-sse-1",
		ResponsesSessionKey: "sess-fallback",
		Input:               []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	}, nil)
	if err != nil || sseRes.FinishReason != llm.FinishReasonStop || sseHits.Load() != 1 || sseCacheKey != "cache-sse-1" {
		t.Fatalf("WS->SSE fallback failed: res=%+v hits=%d cacheKey=%q err=%v", sseRes, sseHits.Load(), sseCacheKey, err)
	}
}

func TestResponsesCompactRemoteV2Wire(t *testing.T) {
	t.Parallel()
	var sawBeta string
	var sawTrigger bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawBeta = r.Header.Get(headerCodexBetaFeatures)
		raw, _ := io.ReadAll(r.Body)
		sawTrigger = bytes.Contains(raw, []byte(`"type":"compaction_trigger"`))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w,
			"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"id\":\"cmp_1\",\"encrypted_content\":\"enc_v2_blob\"}}\n\n"+
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_cmp\",\"status\":\"completed\",\"usage\":{\"input_tokens\":100,\"output_tokens\":20,\"total_tokens\":120}}}\n\n",
		)
	}))
	defer srv.Close()

	exec := NewExecutor(Options{AllowInsecureCustomBaseURL: true, HTTPClient: srv.Client()})
	target := mustTestResponsesTarget(t, srv.URL)
	res, err := exec.CompactRemoteV2(t.Context(), target, llm.StreamRequest{
		Model:          "gpt-5",
		PromptCacheKey: "cache-cmp",
		Input:          []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "long history"}},
	})
	if err != nil || sawBeta != remoteCompactionV2Feature || !sawTrigger || res.ID != "cmp_1" || res.EncryptedContent != "enc_v2_blob" {
		t.Fatalf("CompactRemoteV2 = (%+v, beta=%q, trigger=%t, err=%v)", res, sawBeta, sawTrigger, err)
	}
}

func mustTestResponsesTarget(t *testing.T, baseURL string) domain.ResolvedTarget {
	t.Helper()
	cfg := llm.ResponsesConfig{BaseURL: baseURL, DefaultModel: "gpt-5"}
	ep, err := domain.ResolveEndpoint(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := spi.APIKeyCredential(crypto.NewBearer("sk-test-token-1234567890"))
	if err != nil {
		t.Fatal(err)
	}
	return domain.ResolvedTarget{
		ProviderID:     llm.NewProviderID(),
		Endpoint:       ep,
		EndpointDigest: ep.EndpointDigest(),
		Capabilities:   llm.CapabilitiesFor(cfg),
		Credential:     cred,
	}
}
