package wire_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestResponsesWireAndStreamErrors(t *testing.T) {
	t.Parallel()

	releaseHangingStream := make(chan struct{})
	var capturedBody map[string]any
	var capturedAuth, capturedOrg string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		capturedOrg = r.Header.Get("Openai-Organization")
		raw, _ := io.ReadAll(r.Body)
		capturedBody = nil
		_ = json.Unmarshal(raw, &capturedBody)

		switch r.URL.Path {
		case "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_01"}}`)
			writeSSE(w, "response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","delta":"Plan "}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"Plan "}],"encrypted_content":"enc_blob_v1"}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_raw","summary":[],"content":[{"type":"reasoning_text","text":"Raw chain"}]}}`)
			writeSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","delta":"Checking..."}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"msg_1","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking..."}]}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"msg_2","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Final"}]}}`)
			writeSSE(w, "response.output_item.added", `{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","call_id":"call_9","name":"lookup"}}`)
			writeSSE(w, "response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"q\":\"go\"}"}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_1","call_id":"call_9","name":"lookup","arguments":"{\"q\":\"go\"}"}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"compaction","encrypted_content":"cmp_opaque"}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_01","status":"completed","usage":{"input_tokens":100,"output_tokens":40,"total_tokens":140,"input_tokens_details":{"cached_tokens":20},"output_tokens_details":{"reasoning_tokens":12}}}}`)
			select {
			case <-releaseHangingStream:
			case <-r.Context().Done():
			}
		case "/msgdecode/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"m_u","role":"user","content":[{"type":"input_text","text":"keep this user turn"}]}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"m_a","role":"assistant","content":"assistant summary"}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"m_empty","role":"assistant","content":""}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"m_null","role":"user","content":null}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"m_missing","role":"user"}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","id":"m_notext","role":"user","content":[{"type":"input_text"}]}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_msgdec","status":"completed","usage":{"input_tokens":500,"output_tokens":50,"total_tokens":550}}}`)
		case "/err/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "error", `{"type":"error","code":"invalid_prompt","message":"Invalid input"}`)
		case "/trunc/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_trunc"}}`)
			writeSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","delta":"partial"}`)
		case "/incomplete/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.incomplete", `{"type":"response.incomplete","response":{"id":"resp_inc","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`)
		case "/badargs/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_bad","call_id":"call_bad","name":"lookup","arguments":123}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(releaseHangingStream)
		srv.Close()
	})

	exec := wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: true, HTTPClient: srv.Client()})
	target := domain.ResolvedTarget{
		ProviderID: llm.NewProviderID(),
		Endpoint: domain.ResolvedEndpoint{
			Protocol:     llm.ProtocolResponses,
			BaseURL:      srv.URL + "/v1",
			DefaultModel: "gpt-5.2",
			Organization: "org_test",
		},
		Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		Credential:   mustAPIKeyCred(t, "sk-openai-test-key"),
	}

	var items []llm.InputItem
	res, err := exec.Stream(t.Context(), target, llm.StreamRequest{
		SystemPrompt:    "Be concise.",
		ReasoningEffort: llm.ReasoningEffortHigh,
		Input: []llm.InputItem{
			llm.MessageItem{Role: llm.RoleUser, Text: "hi"},
			llm.ReasoningItem{ID: "rs_0", EncryptedContent: "enc_0"},
			llm.MessageItem{Role: llm.RoleAssistant, Phase: llm.MessagePhaseFinal, Text: "prev final"},
		},
		Tools: []llm.ToolDefinition{{Name: "lookup", Parameters: jsontext.Value(`{"type":"object"}`)}},
	}, func(ev llm.StreamEvent) error {
		if out, ok := ev.(llm.OutputItemEvent); ok {
			items = append(items, out.Item)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream(responses): %v", err)
	}
	if capturedAuth != "Bearer sk-openai-test-key" || capturedOrg != "org_test" {
		t.Fatalf("unexpected headers: auth=%q org=%q", capturedAuth, capturedOrg)
	}
	if _, previous := capturedBody["previous_response_id"]; previous || capturedBody["store"] != false {
		t.Fatalf("OpenAI must send store=false without a remote cursor: %+v", capturedBody)
	}
	if reqInput, ok := capturedBody["input"].([]any); !ok || len(reqInput) != 3 {
		t.Fatalf("unexpected Responses input length: %+v", capturedBody["input"])
	} else {
		rsObj, _ := reqInput[1].(map[string]any)
		if summary, hasSummary := rsObj["summary"].([]any); !hasSummary || len(summary) != 0 {
			t.Fatalf("encrypted-only reasoning item must always emit empty summary array [], got %+v", rsObj)
		}
		msgObj, _ := reqInput[2].(map[string]any)
		if msgObj["phase"] != "final_answer" {
			t.Fatalf("MessagePhaseFinal must encode as phase=final_answer, got %+v", msgObj)
		}
	}
	if res.ContinuationID != "" || res.FinishReason != llm.FinishReasonToolCalls ||
		res.Usage.CachedTokens == nil || *res.Usage.CachedTokens != 20 ||
		res.Usage.ReasoningTokens == nil || *res.Usage.ReasoningTokens != 12 ||
		res.TTFT <= 0 {
		t.Fatalf("unexpected StreamResult: %+v", res)
	}

	if len(items) != 6 ||
		mustItem[llm.ReasoningItem](t, items[0]).EncryptedContent != "enc_blob_v1" ||
		mustItem[llm.ReasoningItem](t, items[1]).Text != "Raw chain" ||
		mustItem[llm.MessageItem](t, items[2]).Phase != llm.MessagePhaseCommentary ||
		mustItem[llm.MessageItem](t, items[3]).Phase != llm.MessagePhaseFinal ||
		mustItem[llm.ToolCallItem](t, items[4]).CallID != "call_9" ||
		mustItem[llm.UnknownItem](t, items[5]).Protocol != llm.ProtocolResponses ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, items[5]).Raw), "cmp_opaque") {
		t.Fatalf("unexpected decoded Responses output items: %+v", items)
	}

	if _, replayErr := exec.Stream(t.Context(), target, llm.StreamRequest{Input: []llm.InputItem{
		items[4], llm.ToolResultItem{CallID: "call_9", Output: `{"hit":1}`},
	}}, nil); replayErr != nil {
		t.Fatalf("Stream(responses tool exchange): %v", replayErr)
	}
	if in, _ := capturedBody["input"].([]any); len(in) != 2 || capturedBody["store"] != false {
		t.Fatalf("unexpected tool-result Responses payload: %+v", capturedBody)
	} else if call, _ := in[0].(map[string]any); call["type"] != "function_call" || call["call_id"] != "call_9" {
		t.Fatalf("unexpected function_call item: %+v", call)
	} else if out, _ := in[1].(map[string]any); out["type"] != "function_call_output" || out["call_id"] != "call_9" {
		t.Fatalf("unexpected function_call_output item: %+v", out)
	}

	// A provider can emit an opaque item that is not legal as input.
	capturedBody = nil
	if _, replayErr := exec.Stream(t.Context(), target, llm.StreamRequest{Input: items[5:]}, nil); !isAppErrCode(replayErr, llm.CodeProviderInvalidInput) || capturedBody != nil {
		t.Fatalf("raw compaction UnknownItem on Responses = (err=%v, body=%+v), want %s before HTTP", replayErr, capturedBody, llm.CodeProviderInvalidInput)
	}

	// Verify Responses message decoding preserves valid user/assistant messages (including explicit "") and keeps null/missing/malformed content lossless as UnknownItem.
	msgDecodeTarget := target
	msgDecodeTarget.Endpoint.BaseURL = srv.URL + "/msgdecode"
	var msgDecodeItems []llm.InputItem
	msgDecodeRes, err := exec.Stream(t.Context(), msgDecodeTarget, llm.StreamRequest{}, func(ev llm.StreamEvent) error {
		if out, ok := ev.(llm.OutputItemEvent); ok {
			msgDecodeItems = append(msgDecodeItems, out.Item)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream(responses msgdecode): %v", err)
	}
	if len(msgDecodeItems) != 6 ||
		mustItem[llm.MessageItem](t, msgDecodeItems[0]).Role != llm.RoleUser ||
		mustItem[llm.MessageItem](t, msgDecodeItems[0]).Text != "keep this user turn" ||
		mustItem[llm.MessageItem](t, msgDecodeItems[1]).Role != llm.RoleAssistant ||
		mustItem[llm.MessageItem](t, msgDecodeItems[1]).Text != "assistant summary" ||
		mustItem[llm.MessageItem](t, msgDecodeItems[2]).Role != llm.RoleAssistant ||
		mustItem[llm.MessageItem](t, msgDecodeItems[2]).Text != "" ||
		mustItem[llm.UnknownItem](t, msgDecodeItems[3]).Protocol != llm.ProtocolResponses ||
		mustItem[llm.UnknownItem](t, msgDecodeItems[4]).Protocol != llm.ProtocolResponses ||
		mustItem[llm.UnknownItem](t, msgDecodeItems[5]).Protocol != llm.ProtocolResponses ||
		msgDecodeRes.Usage.TotalTokens == nil || *msgDecodeRes.Usage.TotalTokens != 550 {
		t.Fatalf("unexpected decoded Responses message items/usage: res=%+v items=%+v", msgDecodeRes, msgDecodeItems)
	}

	// Replay the encrypted output, not the plaintext-only item or either upstream ID.
	if _, err := exec.Stream(t.Context(), target, llm.StreamRequest{Input: items[:2]}, nil); err != nil {
		t.Fatalf("Stream(encrypted replay): %v", err)
	}
	if in, _ := capturedBody["input"].([]any); len(in) != 1 {
		t.Fatalf("unexpected replayed reasoning: %+v", in)
	} else if r, _ := in[0].(map[string]any); r["encrypted_content"] != "enc_blob_v1" || r["id"] != nil {
		t.Fatalf("expected encrypted reasoning without an item ID: %+v", r)
	}

	errTarget := target
	errTarget.Endpoint.BaseURL = srv.URL + "/err"
	if _, sseErr := exec.Stream(t.Context(), errTarget, llm.StreamRequest{}, nil); !isProtocolCode(sseErr, "invalid_prompt", false) || llm.IsContinuationExpired(sseErr) {
		t.Fatalf("expected a non-retryable Responses SSE error, got %v", sseErr)
	}

	truncTarget := target
	truncTarget.Endpoint.BaseURL = srv.URL + "/trunc"
	if truncRes, truncErr := exec.Stream(t.Context(), truncTarget, llm.StreamRequest{}, nil); !isProtocolCode(truncErr, "stream_truncated", true) ||
		truncRes.ContinuationID != "" || truncRes.TTFT <= 0 {
		t.Fatalf("expected retryable stream_truncated with partial metadata on premature Responses EOF, got res=%+v err=%v", truncRes, truncErr)
	}

	incTarget := target
	incTarget.Endpoint.BaseURL = srv.URL + "/incomplete"
	if incRes, incErr := exec.Stream(t.Context(), incTarget, llm.StreamRequest{}, nil); incErr != nil || incRes.FinishReason != llm.FinishReasonMaxTokens {
		t.Fatalf("expected response.incomplete(max_output_tokens) -> max_tokens, got res=%+v err=%v", incRes, incErr)
	}

	badArgsTarget := target
	badArgsTarget.Endpoint.BaseURL = srv.URL + "/badargs"
	if _, badErr := exec.Stream(t.Context(), badArgsTarget, llm.StreamRequest{}, nil); !isProtocolCode(badErr, "invalid_tool_arguments", false) {
		t.Fatalf("expected non-retryable invalid_tool_arguments for non-string function_call arguments, got %v", badErr)
	}

	// The same gateway and model use a different wire format only by protocol.
	dsTarget := target
	dsTarget.Endpoint.Protocol = llm.ProtocolDeepSeekResponses
	dsTarget.Capabilities = llm.CapabilitiesFor(llm.DeepSeekResponsesConfig{})
	items = nil
	if trRes, trErr := exec.Stream(t.Context(), dsTarget, llm.StreamRequest{
		SystemPrompt:    "Be concise.",
		ReasoningEffort: llm.ReasoningEffortHigh,
		MaxOutputTokens: 256,
		Tools:           []llm.ToolDefinition{{Name: "lookup", Parameters: jsontext.Value(`{"type":"object"}`)}},
		Input: []llm.InputItem{
			llm.ReasoningItem{ID: "rs_omit", Text: "plain chain"},
			llm.ToolCallItem{CallID: "a", Name: "lookup"},
			llm.ToolResultItem{CallID: "a", Output: "first"},
			llm.ToolCallItem{CallID: "b", Name: "lookup"},
			llm.ToolResultItem{CallID: "b", Output: "second"},
			llm.MessageItem{Role: llm.RoleAssistant, Phase: llm.MessagePhaseFinal, Text: "ok"},
			llm.MessageItem{Role: llm.RoleUser, Text: "ping"},
		},
	}, func(ev llm.StreamEvent) error {
		if out, ok := ev.(llm.OutputItemEvent); ok {
			items = append(items, out.Item)
		}
		return nil
	}); trErr != nil || trRes.ContinuationID != "" {
		t.Fatalf("DeepSeek Responses dispatch failed: res=%+v err=%v", trRes, trErr)
	}
	if capturedAuth != "Bearer sk-openai-test-key" || capturedOrg != "" {
		t.Fatal("DeepSeek must send only bearer authentication")
	}
	if len(items) != 6 || mustItem[llm.ReasoningItem](t, items[0]).EncryptedContent != "" ||
		mustItem[llm.ReasoningItem](t, items[1]).Text != "Raw chain" ||
		mustItem[llm.UnknownItem](t, items[5]).Protocol != llm.ProtocolDeepSeekResponses {
		t.Fatalf("unexpected DeepSeek output: %+v", items)
	}
	reason, _ := capturedBody["reasoning"].(map[string]any)
	in, _ := capturedBody["input"].([]any)
	if len(capturedBody) != 8 || capturedBody["model"] != "gpt-5.2" || capturedBody["stream"] != true ||
		capturedBody["max_output_tokens"] != float64(256) ||
		capturedBody["instructions"] != "Be concise." || capturedBody["tools"] == nil || capturedBody["tool_choice"] != "auto" ||
		len(reason) != 1 || reason["effort"] != "high" || len(in) != 7 {
		t.Fatalf("unexpected DeepSeek request: %+v", capturedBody)
	}
	body, marshalErr := json.Marshal(in)
	if marshalErr != nil {
		t.Fatalf("marshal DeepSeek history: %v", marshalErr)
	}
	if !strings.Contains(string(body), "reasoning_text") || strings.Contains(string(body), "rs_omit") ||
		strings.Contains(string(body), `"phase"`) || strings.Contains(string(body), `"summary"`) {
		t.Fatalf("unexpected DeepSeek history: %s", body)
	}
	for i, id := range []string{"a", "b"} {
		call, _ := in[1+2*i].(map[string]any)
		result, _ := in[2+2*i].(map[string]any)
		if call["type"] != "function_call" || call["call_id"] != id || call["arguments"] != "{}" ||
			result["type"] != "function_call_output" || result["call_id"] != id || result["output"] != []string{"first", "second"}[i] {
			t.Fatalf("unexpected DeepSeek tool order: %+v", in)
		}
	}
}

func TestChatCompletionsWireReasoningOrderedToolsAndErrors(t *testing.T) {
	t.Parallel()

	var capturedMessages []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1/chat/completions":
			var body struct {
				Messages []map[string]any `json:"messages"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			capturedMessages = body.Messages

			writeSSE(w, "", `{"choices":[{"delta":{"reasoning_content":"step 1 "}}]}`)
			writeSSE(w, "", `{"choices":[{"delta":{"content":"answer"}}]}`)
			writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"b","arguments":"{\"k\":"}},{"index":0,"id":"c1","function":{"name":"a","arguments":"{}"}}]}}]}`)
			writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}`)
			writeSSE(w, "", `{"choices":[],"usage":{"prompt_tokens":30,"completion_tokens":15,"prompt_cache_hit_tokens":10,"completion_tokens_details":{"reasoning_tokens":7}}}`)
			writeSSE(w, "", `[DONE]`)
		case "/err/chat/completions":
			writeSSE(w, "", `{"error":{"type":"rate_limit_error","message":"upstream overloaded"}}`)
		case "/trunc/chat/completions":
			writeSSE(w, "", `{"choices":[{"delta":{"content":"cut off"}}]}`)
		case "/badargs/chat/completions":
			writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_bad","function":{"name":"broken","arguments":"{\"k\":"}}]},"finish_reason":"tool_calls"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/nullargs/chat/completions":
			writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_null","function":{"name":"broken","arguments":null}}]},"finish_reason":"tool_calls"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/emptyargs/chat/completions":
			writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_empty","function":{"name":"broken","arguments":""}}]},"finish_reason":"tool_calls"}]}`)
			writeSSE(w, "", `[DONE]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: true, HTTPClient: srv.Client()})
	target := domain.ResolvedTarget{
		ProviderID: llm.NewProviderID(),
		Endpoint: domain.ResolvedEndpoint{
			Protocol:     llm.ProtocolChatCompletions,
			BaseURL:      srv.URL + "/v1",
			DefaultModel: "custom-model",
		},
		Capabilities: llm.CapabilitiesFor(llm.ChatCompletionsConfig{}),
		Credential:   mustAPIKeyCred(t, "sk-chat-test"),
	}

	var outputItems []llm.InputItem
	res, err := exec.Stream(t.Context(), target, llm.StreamRequest{
		SystemPrompt: "sys",
		Input: []llm.InputItem{
			llm.MessageItem{Role: llm.RoleUser, Text: "q"},
			llm.ReasoningItem{Text: "prior_think"},
			llm.ToolCallItem{CallID: "prev_c", Name: "f", Arguments: jsontext.Value(`{"x":1}`)},
			llm.ToolResultItem{CallID: "prev_c", Output: "ok"},
		},
	}, func(ev llm.StreamEvent) error {
		if out, ok := ev.(llm.OutputItemEvent); ok {
			outputItems = append(outputItems, out.Item)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream(chat_completions): %v", err)
	}
	if len(capturedMessages) != 4 || capturedMessages[2]["role"] != "assistant" || capturedMessages[2]["reasoning_content"] != "prior_think" {
		t.Fatalf("unexpected coalesced chat messages: %+v", capturedMessages)
	}
	if res.FinishReason != llm.FinishReasonToolCalls ||
		res.Usage.CachedTokens == nil || *res.Usage.CachedTokens != 10 ||
		res.Usage.ReasoningTokens == nil || *res.Usage.ReasoningTokens != 7 {
		t.Fatalf("unexpected ChatCompletions result: %+v", res)
	}
	if len(outputItems) != 4 ||
		mustItem[llm.ReasoningItem](t, outputItems[0]).Text != "step 1 " ||
		mustItem[llm.MessageItem](t, outputItems[1]).Text != "answer" ||
		mustItem[llm.ToolCallItem](t, outputItems[2]).CallID != "c1" ||
		mustItem[llm.ToolCallItem](t, outputItems[3]).CallID != "c2" ||
		string(mustItem[llm.ToolCallItem](t, outputItems[3]).Arguments) != `{"k":2}` {
		t.Fatalf("unexpected ChatCompletions output items: %+v", outputItems)
	}

	errTarget := target
	errTarget.Endpoint.BaseURL = srv.URL + "/err"
	if _, err := exec.Stream(t.Context(), errTarget, llm.StreamRequest{}, nil); !isProtocolCode(err, "rate_limit_error", true) {
		t.Fatalf("expected retryable rate_limit_error on Chat in-stream error, got %v", err)
	}

	truncTarget := target
	truncTarget.Endpoint.BaseURL = srv.URL + "/trunc"
	if _, err := exec.Stream(t.Context(), truncTarget, llm.StreamRequest{}, nil); !isProtocolCode(err, "stream_truncated", true) {
		t.Fatalf("expected retryable stream_truncated on Chat premature EOF, got %v", err)
	}

	for _, badPath := range []string{"/badargs", "/nullargs", "/emptyargs"} {
		badTarget := target
		badTarget.Endpoint.BaseURL = srv.URL + badPath
		if _, badErr := exec.Stream(t.Context(), badTarget, llm.StreamRequest{}, nil); !isProtocolCode(badErr, "invalid_tool_arguments", false) {
			t.Fatalf("%s: expected non-retryable invalid_tool_arguments, got %v", badPath, badErr)
		}
	}
}

func TestAnthropicMessagesWireThinkingSignatureCacheAndGuards(t *testing.T) {
	t.Parallel()

	var gotKey, gotVer, gotBeta string
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1/messages":
			gotKey = r.Header.Get("X-Api-Key")
			gotVer = r.Header.Get("Anthropic-Version")
			gotBeta = r.Header.Get("Anthropic-Beta")
			raw, _ := io.ReadAll(r.Body)
			capturedBody = nil
			_ = json.Unmarshal(raw, &capturedBody)

			writeSSE(w, "message_start", `{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":40,"cache_creation_input_tokens":5}}}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"init "}}`)
			writeSSE(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"deep"}}`)
			writeSSE(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"red_xyz"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":1}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"calc"}}`)
			writeSSE(w, "content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"n\":7}"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":2}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_init","name":"ping","input":{"k":1}}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":3}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":4,"content_block":{"type":"text","text":"head"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":4}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":5,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"q":"go"}}}`)
			writeSSE(w, "content_block_delta", `{"type":"content_block_delta","index":5,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":5}`)
			writeSSE(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"input_tokens":12,"cache_read_input_tokens":42,"cache_creation_input_tokens":6,"output_tokens":25}}`)
			writeSSE(w, "message_stop", `{"type":"message_stop"}`)
		case "/trunc/v1/messages":
			writeSSE(w, "message_start", `{"type":"message_start","message":{"usage":{"input_tokens":10}}}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"half"}}`)
		case "/nilerr/v1/messages":
			writeSSE(w, "error", `{"type":"error"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: true, HTTPClient: srv.Client()})
	target := domain.ResolvedTarget{
		ProviderID: llm.NewProviderID(),
		Endpoint: domain.ResolvedEndpoint{
			Protocol:     llm.ProtocolMessages,
			BaseURL:      srv.URL,
			DefaultModel: "claude-sonnet-4-5",
			APIVersion:   "2023-06-01",
			BetaHeaders:  []string{"interleaved-thinking-2025-05-14"},
		},
		Capabilities: llm.CapabilitiesFor(llm.MessagesConfig{}),
		Credential:   mustAPIKeyCred(t, "sk-ant-test"),
	}

	unsigned := &llm.ReasoningItem{Text: "unsigned", Signature: " \t"}
	if _, err := exec.Stream(t.Context(), target, llm.StreamRequest{Input: []llm.InputItem{unsigned}}, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) || capturedBody != nil {
		t.Fatalf("unsigned-only input must fail before HTTP: %v, %+v", err, capturedBody)
	}
	var items []llm.InputItem
	var textDeltas, reasoningDeltas []string
	var toolDeltaCallIDs []string
	res, err := exec.Stream(t.Context(), target, llm.StreamRequest{
		SystemPrompt:         "sys",
		ThinkingBudgetTokens: 2048,
		Input: []llm.InputItem{
			llm.MessageItem{Role: llm.RoleUser, Text: "go"},
			unsigned,
			llm.ReasoningItem{Text: "old", Signature: "sig_0"},
			llm.ReasoningItem{Text: "unsigned", EncryptedContent: "not-a-signature"},
			llm.ReasoningItem{RedactedData: "red_0"},
			llm.UnknownItem{Protocol: llm.ProtocolMessages, Raw: jsontext.Value(`{"type":"server_tool_use","id":"srv_prev","name":"web_search","input":{"q":"prev"}}`)},
			llm.ToolCallItem{CallID: "toolu_0", Name: "calc", Arguments: jsontext.Value(`{"n":1}`)},
			llm.ToolResultItem{CallID: "toolu_0", Output: "1", IsError: false},
		},
	}, func(ev llm.StreamEvent) error {
		switch e := ev.(type) {
		case llm.OutputItemEvent:
			items = append(items, e.Item)
		case llm.TextDeltaEvent:
			textDeltas = append(textDeltas, e.Text)
		case llm.ReasoningDeltaEvent:
			reasoningDeltas = append(reasoningDeltas, e.Text)
		case llm.ToolCallDeltaEvent:
			toolDeltaCallIDs = append(toolDeltaCallIDs, e.CallID)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream(anthropic): %v", err)
	}
	if gotKey != "sk-ant-test" || gotVer != "2023-06-01" || gotBeta != "interleaved-thinking-2025-05-14" {
		t.Fatalf("unexpected Anthropic headers: key=%q ver=%q beta=%q", gotKey, gotVer, gotBeta)
	}
	if capturedBody["thinking"] == nil || capturedBody["system"] == nil || capturedBody["max_tokens"] != float64(2048+4096) {
		t.Fatalf("expected thinking, cached system, and auto-scaled max_tokens=6144 in request: %+v", capturedBody)
	}
	// Verify same-protocol UnknownItem replayed as raw JSON object (never base64 string).
	if msgs, ok := capturedBody["messages"].([]any); !ok || len(msgs) < 2 {
		t.Fatalf("unexpected Anthropic messages payload: %+v", capturedBody["messages"])
	} else {
		assistantMsg, _ := msgs[1].(map[string]any)
		blocks, _ := assistantMsg["content"].([]any)
		if len(blocks) != 4 {
			t.Fatalf("expected 4 coalesced assistant blocks including opaque server_tool_use, got %+v", blocks)
		}
		signed, _ := blocks[0].(map[string]any)
		redacted, _ := blocks[1].(map[string]any)
		if signed["signature"] != "sig_0" || signed["thinking"] != "old" || redacted["type"] != "redacted_thinking" || redacted["data"] != "red_0" {
			t.Fatalf("unexpected native thinking blocks: %+v", blocks)
		}
		opaqueBlk, ok := blocks[2].(map[string]any)
		if !ok || opaqueBlk["type"] != "server_tool_use" || opaqueBlk["id"] != "srv_prev" {
			t.Fatalf("expected Anthropic UnknownItem to replay as raw JSON object, got %#v", blocks[2])
		}
	}
	if res.FinishReason != llm.FinishReasonToolCalls ||
		res.Usage.InputTokens == nil || *res.Usage.InputTokens != 60 ||
		res.Usage.CachedTokens == nil || *res.Usage.CachedTokens != 42 ||
		res.Usage.CacheCreationTokens == nil || *res.Usage.CacheCreationTokens != 6 ||
		res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 25 {
		t.Fatalf("unexpected Anthropic usage/result: %+v", res)
	}
	if len(textDeltas) != 1 || textDeltas[0] != "head" || len(reasoningDeltas) != 2 || reasoningDeltas[0] != "init " || reasoningDeltas[1] != "deep" {
		t.Fatalf("expected initial content_block_start text/thinking deltas, got text=%v reasoning=%v", textDeltas, reasoningDeltas)
	}
	for _, cid := range toolDeltaCallIDs {
		if cid == "srvtoolu_1" {
			t.Fatalf("unknown server_tool_use block must not emit client ToolCallDelta: %v", toolDeltaCallIDs)
		}
	}
	if len(items) != 6 ||
		mustItem[llm.ReasoningItem](t, items[0]).Text != "init deep" ||
		mustItem[llm.ReasoningItem](t, items[0]).Signature != "sig_abc" ||
		mustItem[llm.ReasoningItem](t, items[1]).RedactedData != "red_xyz" ||
		mustItem[llm.ToolCallItem](t, items[2]).CallID != "toolu_1" ||
		mustItem[llm.ToolCallItem](t, items[3]).CallID != "toolu_init" ||
		string(mustItem[llm.ToolCallItem](t, items[3]).Arguments) != `{"k":1}` ||
		mustItem[llm.MessageItem](t, items[4]).Text != "head" ||
		mustItem[llm.UnknownItem](t, items[5]).Protocol != llm.ProtocolMessages ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, items[5]).Raw), "srvtoolu_1") {
		t.Fatalf("unexpected Anthropic output items: %+v", items)
	}

	// Thinking budget guards: negative, below 1024 minimum, and max_output_tokens <= budget.
	for _, tc := range []llm.StreamRequest{
		{MaxOutputTokens: 2048, ThinkingBudgetTokens: 2048},
		{ThinkingBudgetTokens: 512},
		{ThinkingBudgetTokens: -1},
		{MaxOutputTokens: -10},
	} {
		if _, badErr := exec.Stream(t.Context(), target, tc, nil); !isAppErrCode(badErr, llm.CodeProviderInvalidInput) {
			t.Fatalf("expected %s for Anthropic token bounds %+v, got %v", llm.CodeProviderInvalidInput, tc, badErr)
		}
	}

	truncTarget := target
	truncTarget.Endpoint.BaseURL = srv.URL + "/trunc"
	if truncRes, truncErr := exec.Stream(t.Context(), truncTarget, llm.StreamRequest{}, nil); !isProtocolCode(truncErr, "stream_truncated", true) ||
		truncRes.Usage.InputTokens == nil || *truncRes.Usage.InputTokens != 10 || truncRes.TTFT <= 0 {
		t.Fatalf("expected retryable stream_truncated with partial usage/TTFT on Anthropic premature EOF, got res=%+v err=%v", truncRes, truncErr)
	}

	// Nil nested error body must return ProtocolError cleanly without panicking.
	nilErrTarget := target
	nilErrTarget.Endpoint.BaseURL = srv.URL + "/nilerr"
	if _, nilErr := exec.Stream(t.Context(), nilErrTarget, llm.StreamRequest{}, nil); !isProtocolCode(nilErr, "", false) {
		t.Fatalf("expected non-panicking ProtocolError on Anthropic empty error event, got %v", nilErr)
	}
}

func TestGeminiInteractionsWire(t *testing.T) {
	t.Parallel()

	var interactBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Goog-Api-Key") != "AIza-test-key" {
			http.Error(w, "missing header key", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("key") != "" {
			http.Error(w, "API key must never be sent in query string", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1beta/interactions":
			raw, _ := io.ReadAll(r.Body)
			interactBody = nil
			_ = json.Unmarshal(raw, &interactBody)
			writeSSE(w, "interaction.created", `{"event_type":"interaction.created","interaction":{"id":"int_42"}}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"thought"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"thinking"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"gsig_1"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"hello gemini"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":1}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":2,"step":{"id":"call_int_1","type":"function_call","name":"search","arguments":{}}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"{\"q\":\"go\"}"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":2}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_42","status":"requires_action","usage":{"total_input_tokens":12,"total_output_tokens":8,"total_cached_tokens":4,"total_thought_tokens":3,"total_tokens":23}}}`)
		case "/trunc/v1beta/interactions":
			writeSSE(w, "interaction.created", `{"event_type":"interaction.created","interaction":{"id":"int_cut"}}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"incomplete"}}`)
		case "/nilerr/v1beta/interactions":
			writeSSE(w, "error", `{"event_type":"error"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: true, HTTPClient: srv.Client()})

	// 1. Interactions API: incremental continuation verifies emitted items + signature, rejects non-user role & nil items.
	intTarget := domain.ResolvedTarget{
		ProviderID: llm.NewProviderID(),
		Endpoint: domain.ResolvedEndpoint{
			Protocol:     llm.ProtocolGeminiInteractions,
			BaseURL:      srv.URL,
			DefaultModel: "gemini-2.5-flash",
		},
		Capabilities: llm.CapabilitiesFor(llm.GeminiInteractionsConfig{}),
		Credential:   mustAPIKeyCred(t, "AIza-test-key"),
	}
	var intItems []llm.InputItem
	intRes, err := exec.Stream(t.Context(), intTarget, llm.StreamRequest{
		ContinuationID: "int_41",
		Input:          []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	}, func(ev llm.StreamEvent) error {
		if out, ok := ev.(llm.OutputItemEvent); ok {
			intItems = append(intItems, out.Item)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream(gemini interactions): %v", err)
	}
	if intRes.ContinuationID != "int_42" || intRes.FinishReason != llm.FinishReasonToolCalls ||
		intRes.Usage.CachedTokens == nil || *intRes.Usage.CachedTokens != 4 ||
		intRes.Usage.ReasoningTokens == nil || *intRes.Usage.ReasoningTokens != 3 ||
		intRes.Usage.OutputTokens == nil || *intRes.Usage.OutputTokens != 11 ||
		len(intItems) != 3 ||
		mustItem[llm.ReasoningItem](t, intItems[0]).Text != "thinking" ||
		mustItem[llm.ReasoningItem](t, intItems[0]).Signature != "gsig_1" ||
		mustItem[llm.MessageItem](t, intItems[1]).Text != "hello gemini" ||
		mustItem[llm.ToolCallItem](t, intItems[2]).CallID != "call_int_1" ||
		string(mustItem[llm.ToolCallItem](t, intItems[2]).Arguments) != `{"q":"go"}` {
		t.Fatalf("unexpected Gemini Interactions result/items: res=%+v items=%+v", intRes, intItems)
	}
	for _, badCont := range []llm.InputItem{
		llm.MessageItem{Role: llm.RoleAssistant, Text: "illegal"},
		llm.MessageItem{Role: llm.Role("system"), Text: "illegal"},
		llm.ReasoningItem{Text: "illegal"},
		nil,
	} {
		if _, badContErr := exec.Stream(t.Context(), intTarget, llm.StreamRequest{
			ContinuationID: "int_42",
			Input:          []llm.InputItem{badCont},
		}, nil); !isAppErrCode(badContErr, llm.CodeProviderInvalidInput) {
			t.Fatalf("expected %s under ContinuationID for %+v, got %v", llm.CodeProviderInvalidInput, badCont, badContErr)
		}
	}
	if _, contErr := exec.Stream(t.Context(), intTarget, llm.StreamRequest{ContinuationID: "int_42", Input: []llm.InputItem{llm.ToolResultItem{CallID: "call_int_1", Name: "search", Output: `{"hit":1}`, IsError: true}}}, nil); contErr != nil {
		t.Fatalf("Stream(gemini interactions tool-result continuation): %v", contErr)
	}
	if steps, _ := interactBody["input"].([]any); len(steps) != 1 || interactBody["previous_interaction_id"] != "int_42" {
		t.Fatalf("unexpected tool-result Interactions payload: %+v", interactBody)
	} else if st, _ := steps[0].(map[string]any); st["type"] != "function_result" || st["call_id"] != "call_int_1" || st["is_error"] != true {
		t.Fatalf("unexpected function_result step: %+v", st)
	}

	// 2. A blank continuation ID replays full history, including only native opaque steps.
	if _, replayErr := exec.Stream(t.Context(), intTarget, llm.StreamRequest{
		ContinuationID: "   ",
		Input: []llm.InputItem{
			llm.MessageItem{Role: llm.RoleUser, Text: "find"},
			llm.ReasoningItem{Text: "plan", Signature: "gsig_0"},
			llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"compaction"}`)},
			llm.UnknownItem{Protocol: llm.ProtocolGeminiInteractions, Raw: jsontext.Value(`{"type":"google_search_result","data":"ok"}`)},
			llm.ToolCallItem{CallID: "c1", Name: "search", Arguments: jsontext.Value(`{"q":"memoh"}`), Signature: "gsig_c1"},
			llm.ToolResultItem{CallID: "c1", Name: "search", Output: "ok"},
		},
	}, nil); replayErr != nil {
		t.Fatalf("Stream(gemini interactions full replay): %v", replayErr)
	}
	if _, sentPrev := interactBody["previous_interaction_id"]; sentPrev {
		t.Fatalf("whitespace continuation_id must be omitted from previous_interaction_id, got %+v", interactBody)
	}
	if steps, ok := interactBody["input"].([]any); !ok || len(steps) != 5 {
		t.Fatalf("expected 5 step_list entries on full Interactions replay (preserving same-protocol UnknownItem, skipping foreign), got %+v", interactBody["input"])
	} else {
		fcStep, _ := steps[3].(map[string]any)
		if _, hasSig := fcStep["signature"]; hasSig {
			t.Fatalf("expected Interactions function_call step to omit the thought signature, got %+v", fcStep)
		}
	}
	for _, badFull := range []llm.InputItem{
		llm.MessageItem{Role: llm.Role("system"), Text: "bad"},
		nil,
	} {
		if _, badErr := exec.Stream(t.Context(), intTarget, llm.StreamRequest{Input: []llm.InputItem{badFull}}, nil); !isAppErrCode(badErr, llm.CodeProviderInvalidInput) {
			t.Fatalf("expected %s on Interactions full replay for %+v, got %v", llm.CodeProviderInvalidInput, badFull, badErr)
		}
	}

	truncIntTarget := intTarget
	truncIntTarget.Endpoint.BaseURL = srv.URL + "/trunc"
	if _, truncErr := exec.Stream(t.Context(), truncIntTarget, llm.StreamRequest{}, nil); !isProtocolCode(truncErr, "stream_truncated", true) {
		t.Fatalf("expected retryable stream_truncated on Gemini Interactions premature EOF, got %v", truncErr)
	}
	nilErrIntTarget := intTarget
	nilErrIntTarget.Endpoint.BaseURL = srv.URL + "/nilerr"
	if _, nilErr := exec.Stream(t.Context(), nilErrIntTarget, llm.StreamRequest{}, nil); !isProtocolCode(nilErr, "", false) {
		t.Fatalf("expected non-panicking ProtocolError on Interactions empty error event, got %v", nilErr)
	}
}

func TestWireErrorsConsumerAbortStrictArgsAndSSRF(t *testing.T) {
	t.Parallel()

	var leakedAuthOnRedirect string
	redirectTargetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuthOnRedirect = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(redirectTargetSrv.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/expired/responses":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"previous_response_not_found","message":"previous_response_id resp_old not found"}}`))
		case "/rate/responses":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"slow down"}}`))
		case "/dirtycode/responses":
			w.WriteHeader(http.StatusBadRequest)
			longCode := "bad\r\n code " + strings.Repeat("x", 90)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":"dirty code"}}`, longCode)
		case "/utf8code/responses":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`, strings.Repeat("é", 70), strings.Repeat("é", 600))
		case "/redir/responses":
			http.Redirect(w, r, redirectTargetSrv.URL+"/steal", http.StatusTemporaryRedirect)
		case "/stream/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","delta":"hello"}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_ok","status":"completed"}}`)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: true, HTTPClient: srv.Client()})
	expiredTarget := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolResponses, BaseURL: srv.URL + "/expired", DefaultModel: "gpt-5"},
		Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		Credential:   mustAPIKeyCred(t, "sk-test"),
	}
	if _, err := exec.Stream(t.Context(), expiredTarget, llm.StreamRequest{}, nil); !isProtocolCode(err, "previous_response_not_found", false) || llm.IsContinuationExpired(err) || hasContinuationUnsupported(err) {
		t.Fatalf("Responses 404 must stay an ordinary upstream error, got %v", err)
	}

	rateTarget := expiredTarget
	rateTarget.Endpoint.BaseURL = srv.URL + "/rate"
	if _, err := exec.Stream(t.Context(), rateTarget, llm.StreamRequest{}, nil); !llm.IsRetryableProtocolError(err) {
		t.Fatalf("expected retryable ProtocolError for 429, got %v", err)
	}

	sentinel := errors.New("consumer stopped stream")
	streamTarget := expiredTarget
	streamTarget.Endpoint.BaseURL = srv.URL + "/stream"
	abortRes, cbErr := exec.Stream(t.Context(), streamTarget, llm.StreamRequest{}, func(llm.StreamEvent) error {
		return sentinel
	})
	if ce, ok := errors.AsType[*domain.ConsumerError](cbErr); !ok || !errors.Is(ce, sentinel) || abortRes.TTFT <= 0 || abortRes.FinishReason != "" {
		t.Fatalf("expected *domain.ConsumerError wrapping sentinel with partial TTFT, got res=%+v err=%v", abortRes, cbErr)
	}

	// Verify uniform negative token bounds and nil InputItem validation across all HTTP protocols.
	for _, proto := range []llm.Protocol{
		llm.ProtocolResponses,
		llm.ProtocolDeepSeekResponses,
		llm.ProtocolChatCompletions,
		llm.ProtocolMessages,
		llm.ProtocolGeminiInteractions,
	} {
		checkTarget := streamTarget
		checkTarget.Endpoint.Protocol = proto
		for _, negReq := range []llm.StreamRequest{{MaxOutputTokens: -1}, {ThinkingBudgetTokens: -1}, {Input: []llm.InputItem{nil}}} {
			if proto == llm.ProtocolDeepSeekResponses {
				negReq.ReasoningEffort = llm.ReasoningEffortLow
			}
			if _, negErr := exec.Stream(t.Context(), checkTarget, negReq, nil); !isAppErrCode(negErr, llm.CodeProviderInvalidInput) {
				t.Fatalf("protocol=%s req=%+v: expected %s, got %v", proto, negReq, llm.CodeProviderInvalidInput, negErr)
			}
		}
	}

	// Verify upstream error codes and messages are sanitized and rune-bounded (including multi-byte UTF-8).
	dirtyTarget := expiredTarget
	dirtyTarget.Endpoint.BaseURL = srv.URL + "/dirtycode"
	if _, dirtyErr := exec.Stream(t.Context(), dirtyTarget, llm.StreamRequest{}, nil); dirtyErr == nil {
		t.Fatal("expected ProtocolError for /dirtycode")
	} else if pe, ok := errors.AsType[*llm.ProtocolError](dirtyErr); !ok || utf8.RuneCountInString(pe.Code) != 64 || strings.ContainsAny(pe.Code, "\r\n ") || !strings.HasPrefix(pe.Code, "badcode") {
		t.Fatalf("expected sanitized 64-rune ASCII error code, got %+v", pe)
	}
	utf8Target := expiredTarget
	utf8Target.Endpoint.BaseURL = srv.URL + "/utf8code"
	if _, utf8Err := exec.Stream(t.Context(), utf8Target, llm.StreamRequest{}, nil); utf8Err == nil {
		t.Fatal("expected ProtocolError for /utf8code")
	} else if pe, ok := errors.AsType[*llm.ProtocolError](utf8Err); !ok ||
		utf8.RuneCountInString(pe.Code) != 64 ||
		utf8.RuneCountInString(pe.Message) != 512 ||
		!utf8.ValidString(pe.Message) {
		t.Fatalf("expected exact 64-rune code and valid 512-rune message, got codeRunes=%d msgRunes=%d validUTF8=%v err=%+v",
			utf8.RuneCountInString(pe.Code), utf8.RuneCountInString(pe.Message), utf8.ValidString(pe.Message), pe)
	}

	// Verify built-in HTTP clients disable redirects so API credentials are never forwarded across redirect hops.
	noRedirectExec := wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: true})
	redirTarget := expiredTarget
	redirTarget.Endpoint.BaseURL = srv.URL + "/redir"
	if _, redirErr := noRedirectExec.Stream(t.Context(), redirTarget, llm.StreamRequest{}, nil); redirErr == nil {
		t.Fatal("expected 307 redirect to fail without following")
	}
	if leakedAuthOnRedirect != "" {
		t.Fatalf("redirect target received leaked Authorization header: %q", leakedAuthOnRedirect)
	}

	for _, badArgs := range []jsontext.Value{jsontext.Value(`null`), jsontext.Value(`[1,2]`), jsontext.Value(`{"broken":`)} {
		if _, err := exec.Stream(t.Context(), streamTarget, llm.StreamRequest{
			Input: []llm.InputItem{llm.ToolCallItem{CallID: "c1", Name: "f", Arguments: badArgs}},
		}, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("expected %s for invalid caller tool args %q, got %v", llm.CodeProviderInvalidInput, string(badArgs), err)
		}
	}

	strictExec := wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: false})
	ssrfTarget := domain.ResolvedTarget{
		ProviderID: llm.NewProviderID(),
		Endpoint: domain.ResolvedEndpoint{
			Protocol:        llm.ProtocolResponses,
			BaseURL:         srv.URL,
			IsCustomBaseURL: true,
			DefaultModel:    "gpt-5",
		},
		Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		Credential:   mustAPIKeyCred(t, "sk-test"),
	}
	if _, err := strictExec.Stream(t.Context(), ssrfTarget, llm.StreamRequest{}, nil); err == nil {
		t.Fatal("expected strict executor to reject custom loopback base_url")
	}
}

func TestStreamTerminalConsistency(t *testing.T) {
	t.Parallel()
	const (
		textStep    = `{"event_type":"step.start","index":0,"step":{"type":"model_output","content":"ok"}}`
		toolStep    = `{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"c1","name":"lookup","arguments":{}}}`
		stepStop    = `{"event_type":"step.stop","index":0}`
		chatTool    = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"lookup","arguments":"{}"}}]}}]}`
		length      = `{"choices":[{"delta":{},"finish_reason":"length"}]}`
		stop        = `{"choices":[{"delta":{},"finish_reason":"stop"}]}`
		block       = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"c1","name":"lookup","input":{}}}`
		blockStop   = `{"type":"content_block_stop","index":0}`
		limit       = `{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`
		endTurn     = `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`
		toolUse     = `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`
		messageStop = `{"type":"message_stop"}`
	)
	for _, tc := range []struct {
		name   string
		config llm.ProtocolConfig
		frames []string
		valid  bool
	}{
		{"gemini/completed with error", llm.GeminiInteractionsConfig{}, []string{
			textStep, stepStop,
			`{"event_type":"interaction.completed","interaction":{"id":"i","status":"completed"},"error":{"message":"failed"}}`,
		}, false},
		{"gemini/requires action with nested error", llm.GeminiInteractionsConfig{}, []string{
			toolStep, stepStop,
			`{"event_type":"interaction.completed","interaction":{"id":"i","status":"requires_action","error":{"message":"failed"}}}`,
		}, false},
		{"chat/limit then stop", llm.ChatCompletionsConfig{}, []string{chatTool, length, stop, "[DONE]"}, false},
		{"messages/limit then end", llm.MessagesConfig{}, []string{block, blockStop, limit, endTurn, messageStop}, false},
		{"messages/limit then tool", llm.MessagesConfig{}, []string{block, blockStop, limit, toolUse, messageStop}, false},
		{"gemini/clean action", llm.GeminiInteractionsConfig{}, []string{
			toolStep, stepStop,
			`{"event_type":"interaction.completed","interaction":{"id":"i","status":"requires_action","error":null,"usage":{"total_output_tokens":7}}}`,
		}, true},
		{"chat/repeated stop and usage", llm.ChatCompletionsConfig{}, []string{
			chatTool, stop, stop,
			`{"choices":[],"usage":{"completion_tokens":7}}`, "[DONE]",
		}, true},
		{"messages/repeated stop and usage", llm.MessagesConfig{}, []string{
			block, blockStop, toolUse, toolUse,
			`{"type":"message_delta","usage":{"output_tokens":7}}`, messageStop,
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "text/event-stream")
			for _, frame := range tc.frames {
				writeSSE(w, "", frame)
			}
			exec := catalogExecutor(t, catalogReply{status: http.StatusOK, header: w.Header(), body: w.Body.String()})
			target := newResponsesTestTarget(tc.config, "https://provider.invalid")
			var tools int
			var completed []llm.FinishReason
			var usage llm.Usage
			res, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, func(ev llm.StreamEvent) error {
				switch e := ev.(type) {
				case llm.OutputItemEvent:
					if _, ok := e.Item.(llm.ToolCallItem); ok {
						tools++
					}
				case llm.CompletedEvent:
					completed = append(completed, e.FinishReason)
				case llm.UsageEvent:
					usage = e.Usage
				}
				return nil
			})
			if !tc.valid {
				if !isProtocolCode(err, "protocol_violation", false) || !llm.IsOutcomeUncertain(err) || res.FinishReason != "" || len(completed) != 0 || tools != 0 {
					t.Fatalf("conflicting terminal: finish=%q completed=%v tools=%d err=%v", res.FinishReason, completed, tools, err)
				}
				return
			}
			if err != nil || res.FinishReason != llm.FinishReasonToolCalls || tools != 1 || len(completed) != 1 || completed[0] != res.FinishReason ||
				usage.OutputTokens == nil || *usage.OutputTokens != 7 || res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 7 {
				t.Fatalf("clean terminal: result=%+v completed=%v tools=%d usage=%+v err=%v", res, completed, tools, usage, err)
			}
		})
	}
}

func TestCrossAdapterCanonicalValidationAndEdgeCases(t *testing.T) {
	t.Parallel()

	var lastRequest map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastRequest = nil
		_ = json.Unmarshal(raw, &lastRequest)
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1/responses":
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"r1","status":"completed"}}`)
		case "/v1/chat/completions":
			writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"lookup","arguments":"{\"a\":"}}]}}]}`)
			writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"stop"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/v1/messages":
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"Plan","signature":"sig_init"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
			writeSSE(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, "message_stop", `{"type":"message_stop"}`)
		case "/v1beta/interactions":
			writeGeminiTextResponse(w)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{HTTPClient: srv.Client(), AllowInsecureCustomBaseURL: true})
	allTargets := []domain.ResolvedTarget{
		{ProviderID: llm.NewProviderID(), Endpoint: domain.ResolvedEndpoint{Protocol: llm.ProtocolResponses, BaseURL: srv.URL + "/v1", DefaultModel: "gpt-5"}, Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}), Credential: mustAPIKeyCred(t, "sk")},
		{ProviderID: llm.NewProviderID(), Endpoint: domain.ResolvedEndpoint{Protocol: llm.ProtocolChatCompletions, BaseURL: srv.URL + "/v1", DefaultModel: "custom-model"}, Capabilities: llm.CapabilitiesFor(llm.ChatCompletionsConfig{}), Credential: mustAPIKeyCred(t, "sk")},
		{ProviderID: llm.NewProviderID(), Endpoint: domain.ResolvedEndpoint{Protocol: llm.ProtocolMessages, BaseURL: srv.URL, DefaultModel: "claude"}, Capabilities: llm.CapabilitiesFor(llm.MessagesConfig{}), Credential: mustAPIKeyCred(t, "sk")},
		{ProviderID: llm.NewProviderID(), Endpoint: domain.ResolvedEndpoint{Protocol: llm.ProtocolGeminiInteractions, BaseURL: srv.URL, DefaultModel: "gemini-2.5-flash"}, Capabilities: llm.CapabilitiesFor(llm.GeminiInteractionsConfig{}), Credential: mustAPIKeyCred(t, "sk")},
		newResponsesTestTarget(llm.DeepSeekResponsesConfig{}, srv.URL+"/v1"),
	}

	var typedNilMsg *llm.MessageItem
	nanTemp := math.NaN()
	infTemp := math.Inf(1)

	for _, tgt := range allTargets {
		var effort llm.ReasoningEffort
		if tgt.Endpoint.Protocol == llm.ProtocolDeepSeekResponses {
			effort = llm.ReasoningEffortLow
		}
		// Pointer-valued MessageItem must be normalized and sent (never silently dropped).
		if _, err := exec.Stream(t.Context(), tgt, llm.StreamRequest{
			ReasoningEffort: effort,
			Input:           []llm.InputItem{&llm.MessageItem{Role: llm.RoleUser, Text: "ptr-msg"}},
		}, nil); err != nil {
			t.Fatalf("%s pointer MessageItem failed: %v", tgt.Endpoint.Protocol, err)
		}
		bodyBytes, marshalErr := json.Marshal(lastRequest)
		if marshalErr != nil {
			t.Fatalf("%s marshal pointer MessageItem request: %v", tgt.Endpoint.Protocol, marshalErr)
		}
		if !strings.Contains(string(bodyBytes), "ptr-msg") {
			t.Fatalf("%s silently dropped pointer MessageItem: %s", tgt.Endpoint.Protocol, string(bodyBytes))
		}
		// Typed-nil InputItem, invalid role, NaN/Inf temperature, invalid reasoning_effort, and bad model must fail with CodeInvalidInput.
		badReqs := []llm.StreamRequest{
			{Input: []llm.InputItem{typedNilMsg}},
			{Input: []llm.InputItem{llm.MessageItem{Role: llm.Role("system"), Text: "inject"}}},
			{Input: []llm.InputItem{llm.MessageItem{Role: llm.Role("observer"), Text: "bad"}}},
			{Temperature: &nanTemp},
			{Temperature: &infTemp},
			{ReasoningEffort: llm.ReasoningEffort("turbo")},
			{Model: "bad\r\nmodel"},
		}
		for i, bad := range badReqs {
			if bad.ReasoningEffort == "" {
				bad.ReasoningEffort = effort
			}
			if _, err := exec.Stream(t.Context(), tgt, bad, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) {
				t.Fatalf("%s badReq[%d] = %v, want %s", tgt.Endpoint.Protocol, i, err, llm.CodeProviderInvalidInput)
			}
		}
	}

	// Chat Completions: ToolName populated on delta chunks 2..N and finish_reason="stop" with tool_calls normalizes to tool_calls.
	var chatDeltaNames []string
	chatRes, err := exec.Stream(t.Context(), allTargets[1], llm.StreamRequest{
		Input: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "call"}},
	}, func(ev llm.StreamEvent) error {
		if td, ok := ev.(llm.ToolCallDeltaEvent); ok {
			chatDeltaNames = append(chatDeltaNames, td.ToolName)
		}
		return nil
	})
	if err != nil || chatRes.FinishReason != llm.FinishReasonToolCalls || len(chatDeltaNames) != 2 || chatDeltaNames[0] != "lookup" || chatDeltaNames[1] != "lookup" {
		t.Fatalf("chat tool_calls edge case failed: res=%+v names=%v err=%v", chatRes, chatDeltaNames, err)
	}

	// Anthropic: content_block_start initial signature preserved on thinking block.
	var antItems []llm.InputItem
	if _, err := exec.Stream(t.Context(), allTargets[2], llm.StreamRequest{
		Input: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "think"}},
	}, func(ev llm.StreamEvent) error {
		if oi, ok := ev.(llm.OutputItemEvent); ok {
			antItems = append(antItems, oi.Item)
		}
		return nil
	}); err != nil || len(antItems) != 1 || mustItem[llm.ReasoningItem](t, antItems[0]).Signature != "sig_init" {
		t.Fatalf("anthropic initial signature not preserved: items=%+v err=%v", antItems, err)
	}

	// Gemini Interactions continuation-only request omits "input".
	if _, err := exec.Stream(t.Context(), allTargets[3], llm.StreamRequest{ContinuationID: "int_0"}, nil); err != nil {
		t.Fatalf("gemini interactions continuation-only failed: %v", err)
	}
	if _, hasInput := lastRequest["input"]; hasInput {
		t.Fatalf("gemini interactions continuation-only must omit 'input', got %+v", lastRequest)
	}
}

func TestCapabilitiesGatingKeylessHeadersAndDuplicateChatCallIDs(t *testing.T) {
	t.Parallel()

	var hitCount int
	var lastHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount++
		lastHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1/responses":
			writeSSE(w, "response.created", `{"type":"response.created","response":{"id":"ds_resp_ignored"}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"ds_resp_ignored","status":"completed"}}`)
		case "/v1/chat/completions":
			writeSSE(w, "", `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/dup/chat/completions":
			writeSSE(w, "", `{"choices":[{"delta":{"content":"partial","tool_calls":[{"index":0,"id":"dup_1","function":{"name":"a","arguments":"{}"}},{"index":1,"id":"dup_1","function":{"name":"b","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/v1/messages":
			writeSSE(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, "message_stop", `{"type":"message_stop"}`)
		case "/v1beta/interactions":
			writeGeminiTextResponse(w)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{HTTPClient: srv.Client(), AllowInsecureCustomBaseURL: true})

	// 1. Both Responses protocols reject remote state before HTTP and ignore upstream response IDs.
	for _, cfg := range []llm.ProtocolConfig{llm.ResponsesConfig{}, llm.DeepSeekResponsesConfig{}} {
		target := newResponsesTestTarget(cfg, srv.URL+"/v1")
		before := hitCount
		if _, err := exec.Stream(t.Context(), target, llm.StreamRequest{ContinuationID: "resp_1"}, nil); !isAppErrCode(err, llm.CodeContinuationUnsupported) {
			t.Fatalf("%s ContinuationID = %v, want %s", cfg.Protocol(), err, llm.CodeContinuationUnsupported)
		}
		if _, err := exec.Stream(t.Context(), target, llm.StreamRequest{Store: new(true)}, nil); !isAppErrCode(err, llm.CodeStoreUnsupported) {
			t.Fatalf("%s Store = %v, want %s", cfg.Protocol(), err, llm.CodeStoreUnsupported)
		}
		if hitCount != before {
			t.Fatalf("capability-rejected %s requests must issue zero HTTP calls", cfg.Protocol())
		}
		var sawContinuation bool
		res, err := exec.Stream(t.Context(), target, llm.StreamRequest{
			ReasoningEffort: llm.ReasoningEffortLow,
			Input:           []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
		}, func(ev llm.StreamEvent) error {
			if _, ok := ev.(llm.ContinuationEvent); ok {
				sawContinuation = true
			}
			return nil
		})
		if err != nil || sawContinuation || res.ContinuationID != "" {
			t.Fatalf("%s must suppress continuation: res=%+v sawCont=%v err=%v", cfg.Protocol(), res, sawContinuation, err)
		}
		if got := lastHeaders.Get("Authorization"); got != "" {
			t.Fatalf("keyless %s sent Authorization header %q", cfg.Protocol(), got)
		}
	}

	// 2. Keyless AuthModeNone omits auth headers across Chat Completions, Anthropic, and Gemini.
	keylessTargets := []struct {
		target     domain.ResolvedTarget
		authHeader string
	}{
		{
			domain.ResolvedTarget{ProviderID: llm.NewProviderID(), Endpoint: domain.ResolvedEndpoint{Protocol: llm.ProtocolChatCompletions, BaseURL: srv.URL + "/v1", IsCustomBaseURL: true, DefaultModel: "local-m"}, Capabilities: llm.CapabilitiesFor(llm.ChatCompletionsConfig{}), Credential: spi.NoCredential()},
			"Authorization",
		},
		{
			domain.ResolvedTarget{ProviderID: llm.NewProviderID(), Endpoint: domain.ResolvedEndpoint{Protocol: llm.ProtocolMessages, BaseURL: srv.URL, IsCustomBaseURL: true, DefaultModel: "local-c"}, Capabilities: llm.CapabilitiesFor(llm.MessagesConfig{}), Credential: spi.NoCredential()},
			"x-api-key",
		},
		{
			newGeminiInteractionsTestTarget(srv.URL),
			"x-goog-api-key",
		},
	}
	for _, tc := range keylessTargets {
		if _, err := exec.Stream(t.Context(), tc.target, llm.StreamRequest{
			Input: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
		}, nil); err != nil {
			t.Fatalf("keyless %s failed: %v", tc.target.Endpoint.Protocol, err)
		}
		if got := lastHeaders.Get(tc.authHeader); got != "" {
			t.Fatalf("keyless %s sent unexpected %s=%q", tc.target.Endpoint.Protocol, tc.authHeader, got)
		}
	}

	// 3. Chat Completions rejects duplicate finalized tool call IDs before emitting any OutputItemEvent or CompletedEvent.
	dupChatTarget := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolChatCompletions, BaseURL: srv.URL + "/dup", IsCustomBaseURL: true, DefaultModel: "custom-model"},
		Capabilities: llm.CapabilitiesFor(llm.ChatCompletionsConfig{}),
		Credential:   spi.NoCredential(),
	}
	var finalizedEmitted int
	_, dupErr := exec.Stream(t.Context(), dupChatTarget, llm.StreamRequest{
		Input: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	}, func(ev llm.StreamEvent) error {
		switch ev.(type) {
		case llm.OutputItemEvent, llm.CompletedEvent:
			finalizedEmitted++
		}
		return nil
	})
	if !isProtocolCode(dupErr, "duplicate_tool_call_id", false) || finalizedEmitted != 0 {
		t.Fatalf("expected non-retryable duplicate_tool_call_id with 0 finalized events, got err=%v emitted=%d", dupErr, finalizedEmitted)
	}

	// 4. Non-HTTP ACP capabilities fail closed in Executor with zero outbound HTTP calls.
	acpHitsBefore := hitCount
	acpTarget := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Capabilities: llm.CapabilitiesFor(llm.ACPConfig{EnvironmentID: "env-1", Command: "agy"}),
		Credential:   spi.NoCredential(),
	}
	if _, err := exec.Stream(t.Context(), acpTarget, llm.StreamRequest{}, nil); !isAppErrCode(err, llm.CodeTransportUnsupported) {
		t.Fatalf("ACP Stream = %v, want %s", err, llm.CodeTransportUnsupported)
	}
	if hitCount != acpHitsBefore {
		t.Fatalf("ACP executor gate leaked %d HTTP calls", hitCount-acpHitsBefore)
	}
}

func TestWireErrorBodiesDuplicateCallIDsAndAnthropicFinishNormalization(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/err-type/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "error", `{"type":"error","error":{"type":"server_error","code":null,"message":"upstream overloaded"}}`)
		case "/err-failed/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.failed", `{"type":"response.failed","response":{"error":{"type":"rate_limit_error","message":"slow down"}}}`)
		case "/err-num/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "error", `{"type":"error","error":{"code":500,"message":"internal gateway error"}}`)
		case "/dup/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_1","call_id":"dup_call","name":"a","arguments":"{}"}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_2","call_id":"dup_call","name":"b","arguments":"{}"}}`)
		case "/tool-endturn/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu_1","name":"lookup","input":{}}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
			writeSSE(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, "message_stop", `{"type":"message_stop"}`)
		case "/dup/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu_dup","name":"a","input":{}}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu_dup","name":"b","input":{}}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":1}`)
		case "/array-err/v1beta/interactions":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`[{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{HTTPClient: srv.Client(), AllowInsecureCustomBaseURL: true})
	mkRespTarget := func(prefix string) domain.ResolvedTarget {
		return newResponsesTestTarget(llm.ResponsesConfig{}, srv.URL+prefix)
	}
	req := llm.StreamRequest{Input: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}}}

	// 1. Responses SSE error preserves error.type for retryability and accepts numeric error.code cleanly.
	if _, err := exec.Stream(t.Context(), mkRespTarget("/err-type"), req, nil); !isProtocolCode(err, "server_error", true) {
		t.Fatalf("Responses error.type server_error = %v, want retryable server_error", err)
	}
	if _, err := exec.Stream(t.Context(), mkRespTarget("/err-failed"), req, nil); !isProtocolCode(err, "rate_limit_error", true) {
		t.Fatalf("Responses response.failed rate_limit_error = %v, want retryable rate_limit_error", err)
	}
	if _, err := exec.Stream(t.Context(), mkRespTarget("/err-num"), req, nil); !isProtocolCode(err, "500", false) {
		t.Fatalf("Responses numeric error.code = %v, want structured ProtocolError code 500", err)
	}
	if _, err := exec.Stream(t.Context(), mkRespTarget("/dup"), req, nil); !isProtocolCode(err, "duplicate_tool_call_id", false) {
		t.Fatalf("Responses duplicate call_id = %v, want duplicate_tool_call_id", err)
	}

	// 2. Anthropic normalizes tool_use + end_turn to FinishReasonToolCalls and rejects duplicate call IDs.
	anthRes, err := exec.Stream(t.Context(), domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolMessages, BaseURL: srv.URL + "/tool-endturn", IsCustomBaseURL: true, DefaultModel: "claude-haiku-4.5"},
		Capabilities: llm.CapabilitiesFor(llm.MessagesConfig{}),
		Credential:   spi.NoCredential(),
	}, req, nil)
	if err != nil || anthRes.FinishReason != llm.FinishReasonToolCalls {
		t.Fatalf("Anthropic tool_use+end_turn = (%+v, %v), want FinishReasonToolCalls", anthRes, err)
	}
	if _, err := exec.Stream(t.Context(), domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolMessages, BaseURL: srv.URL + "/dup", IsCustomBaseURL: true, DefaultModel: "claude-haiku-4.5"},
		Capabilities: llm.CapabilitiesFor(llm.MessagesConfig{}),
		Credential:   spi.NoCredential(),
	}, req, nil); !isProtocolCode(err, "duplicate_tool_call_id", false) {
		t.Fatalf("Anthropic duplicate call_id = %v, want duplicate_tool_call_id", err)
	}

	// 3. Gemini JSON-array HTTP error unwraps code and message cleanly.
	_, gemErr := exec.Stream(t.Context(), newGeminiInteractionsTestTarget(srv.URL+"/array-err"), req, nil)
	pe, ok := errors.AsType[*llm.ProtocolError](gemErr)
	if !ok || pe.Protocol != llm.ProtocolGeminiInteractions || pe.Code != "RESOURCE_EXHAUSTED" || pe.Message != "Quota exceeded" || !pe.Retryable {
		t.Fatalf("Gemini array HTTP error = %#v, want retryable RESOURCE_EXHAUSTED / Quota exceeded", gemErr)
	}
}

func TestResponsesReconciliationAndMultimodal(t *testing.T) {
	t.Parallel()

	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capturedBody = nil
		_ = json.Unmarshal(raw, &capturedBody)
		switch r.URL.Path {
		case "/reconcile/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_rec"}}`)
			writeSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"call_idx","name":"lookup"}}`)
			writeSSE(w, "response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"q\":\"ok\"}"}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"call_idx","name":"lookup","arguments":"{\"q\":\"ok\"}"}}`)
			// Index 1 omitted from output_item.done, supplied only in response.completed.response.output.
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_rec","status":"completed","output":[{"type":"function_call","id":"fc_0","call_id":"call_idx","name":"lookup","arguments":"{\"q\":\"ok\"}"},{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"reconciled"}]}]}}`)
		case "/conflict/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_0","role":"assistant","content":[{"type":"output_text","text":"streamed"}]}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_c","status":"completed","output":[{"type":"message","id":"msg_0","role":"assistant","content":[{"type":"output_text","text":"tampered"}]}]}}`)
		case "/badstatus/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_f","status":"failed"}}`)
		case "/emptycall/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_no_call_id","name":"lookup","arguments":"{}"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{HTTPClient: srv.Client(), AllowInsecureCustomBaseURL: true})
	mkTarget := func(cfg llm.ProtocolConfig, prefix string) domain.ResolvedTarget {
		return newResponsesTestTarget(cfg, srv.URL+prefix)
	}

	// 1. Reconciles missing output_index from response.completed, honors store=false,
	//    include encrypted reasoning, reasoning.summary, RoleDeveloper, and multimodal parts.
	var items []llm.InputItem
	var sawCont bool
	var toolDeltas []string
	res, err := exec.Stream(t.Context(), mkTarget(llm.ResponsesConfig{}, "/reconcile"), llm.StreamRequest{
		ReasoningEffort:           llm.ReasoningEffortHigh,
		IncludeEncryptedReasoning: true,
		ReasoningSummary:          "detailed",
		Input: []llm.InputItem{
			llm.MessageItem{Role: llm.RoleDeveloper, Text: "dev rules"},
			llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{
				{Type: llm.ContentPartTypeText, Text: "look"},
				{Type: llm.ContentPartTypeImageURL, URL: "https://example.com/a.png"},
				{Type: llm.ContentPartTypeImageBase64, MIMEType: "image/png", Data: "AAAA"},
				{Type: llm.ContentPartTypeFile, Filename: "doc.pdf", MIMEType: "application/pdf", Data: "BBBB"},
			}},
			llm.ReasoningItem{Text: "plaintext-only-skipped-for-openai"},
		},
	}, func(ev llm.StreamEvent) error {
		switch e := ev.(type) {
		case llm.OutputItemEvent:
			items = append(items, e.Item)
		case llm.ContinuationEvent:
			sawCont = true
		case llm.ToolCallDeltaEvent:
			toolDeltas = append(toolDeltas, e.ArgumentsDelta)
		}
		return nil
	})
	if err != nil || sawCont || res.ContinuationID != "" {
		t.Fatalf("reconcile + store=false failed: res=%+v sawCont=%v err=%v", res, sawCont, err)
	}
	if len(toolDeltas) == 0 || toolDeltas[len(toolDeltas)-1] != `{"q":"ok"}` {
		t.Fatalf("expected output_index delta lookup, got %v", toolDeltas)
	}
	if len(items) != 2 || mustItem[llm.ToolCallItem](t, items[0]).CallID != "call_idx" || mustItem[llm.MessageItem](t, items[1]).Text != "reconciled" {
		t.Fatalf("expected reconciled items [ToolCall, Message], got %+v", items)
	}
	if inc, _ := capturedBody["include"].([]any); len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
		t.Fatalf("expected include=[reasoning.encrypted_content], got %+v", capturedBody["include"])
	}
	if rObj, _ := capturedBody["reasoning"].(map[string]any); rObj["summary"] != "detailed" {
		t.Fatalf("expected reasoning.summary=detailed, got %+v", capturedBody["reasoning"])
	}
	// Plaintext-only ReasoningItem omitted for OpenAI -> input has developer + user (2 items).
	if inArr, _ := capturedBody["input"].([]any); len(inArr) != 2 {
		t.Fatalf("expected 2 OpenAI Responses inputs (omitting plaintext reasoning), got %+v", capturedBody["input"])
	}

	// OpenAI omits summary-only reasoning and replays encrypted reasoning without old IDs.
	if _, err := exec.Stream(t.Context(), mkTarget(llm.ResponsesConfig{}, "/reconcile"), llm.StreamRequest{
		Input: []llm.InputItem{
			llm.ReasoningItem{ID: "rs_plain_id", Text: "summary-only"},
			llm.ReasoningItem{ID: "rs_enc_id", Text: "enc-summary", EncryptedContent: "enc_val"},
		},
	}, nil); err != nil {
		t.Fatalf("Stateless encrypted Responses stream failed: %v", err)
	}
	if inArr, _ := capturedBody["input"].([]any); len(inArr) != 1 {
		t.Fatalf("expected 1 replayed encrypted reasoning item on Stateless Responses, got %+v", capturedBody["input"])
	}
	bodyBytes, marshalErr := json.Marshal(capturedBody)
	if marshalErr != nil {
		t.Fatalf("marshal Stateless Responses request: %v", marshalErr)
	}
	if !strings.Contains(string(bodyBytes), "enc_val") || strings.Contains(string(bodyBytes), "rs_plain_id") || strings.Contains(string(bodyBytes), "rs_enc_id") {
		t.Fatalf("Stateless Responses must drop summary-only reasoning and omit old id on encrypted replay, got %s", string(bodyBytes))
	}

	// 2. Full replay keeps reasoning and commentary in their original slots.
	// A new reasoning item after the results starts a separate batch.
	if _, err := exec.Stream(t.Context(), mkTarget(llm.DeepSeekResponsesConfig{}, "/reconcile"), llm.StreamRequest{
		ReasoningEffort: llm.ReasoningEffortLow,
		Input: []llm.InputItem{
			llm.ToolCallItem{CallID: "a", Name: "lookup"},
			llm.ReasoningItem{Text: "ds-chain"},
			llm.ToolCallItem{CallID: "b", Name: "lookup"},
			llm.MessageItem{Role: llm.RoleAssistant, Phase: llm.MessagePhaseCommentary, Text: "Checking"},
			llm.ToolResultItem{CallID: "a", Output: "first"},
			llm.ToolResultItem{CallID: "b", Output: "second"},
			llm.ReasoningItem{Text: "next"},
			llm.ToolCallItem{CallID: "a", Name: "lookup"},
			llm.ToolResultItem{CallID: "a", Output: "third"},
		},
	}, nil); err != nil {
		t.Fatalf("DeepSeek Responses reasoning replay failed: %v", err)
	}
	wantInput := jsontext.Value(`[
		{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},
		{"type":"reasoning","content":[{"type":"reasoning_text","text":"ds-chain"}]},
		{"type":"function_call","call_id":"b","name":"lookup","arguments":"{}"},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checking"}]},
		{"type":"function_call_output","call_id":"a","output":"first"},
		{"type":"function_call_output","call_id":"b","output":"second"},
		{"type":"reasoning","content":[{"type":"reasoning_text","text":"next"}]},
		{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"a","output":"third"}
	]`)
	if got, err := json.Marshal(capturedBody["input"]); err != nil || !domain.JSONValuesEqualLossless(got, wantInput) {
		t.Fatalf("unexpected DeepSeek replay: %s (err=%v)", got, err)
	}

	// 3. Conflict in response.completed output, failed status on response.completed, and missing call_id all fail.
	if _, err := exec.Stream(t.Context(), mkTarget(llm.ResponsesConfig{}, "/conflict"), llm.StreamRequest{}, nil); !isProtocolCode(err, "protocol_violation", false) {
		t.Fatalf("conflicting response.completed output = %v, want protocol_violation", err)
	}
	if _, err := exec.Stream(t.Context(), mkTarget(llm.ResponsesConfig{}, "/badstatus"), llm.StreamRequest{}, nil); !isProtocolCode(err, "protocol_violation", false) {
		t.Fatalf("response.completed status=failed = %v, want protocol_violation", err)
	}
	if _, err := exec.Stream(t.Context(), mkTarget(llm.ResponsesConfig{}, "/emptycall"), llm.StreamRequest{}, nil); !isProtocolCode(err, "invalid_tool_call", false) {
		t.Fatalf("missing call_id = %v, want invalid_tool_call", err)
	}
}

func TestGeminiInteractionsStateMachineHardening(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/ordered/v1beta/interactions":
			writeSSE(w, "interaction.created", `{"event_type":"interaction.created","interaction":{"id":"int_ord"}}`)
			writeSSE(w, "interaction.status_update", `{"event_type":"interaction.status_update","interaction_id":"int_ord","status":"in_progress","usage":{"total_input_tokens":10}}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"thought","summary":[{"text":"init-"}]}}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":1,"step":{"type":"model_output","content":[{"text":"head-"}]}}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":2,"step":{"type":"google_search_result","data":"opaque"}}`)
			// Stop index 1 and 2 BEFORE index 0 to test strict ascending index ordering; use real top-level metadata.total_usage.
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"tail"},"metadata":{"total_usage":{"total_output_tokens":7}}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":1}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":2}`)
			// Nested thought_summary.content.text + idempotent duplicate thought_signature.
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"deep"}}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig_same"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig_same"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0,"usage":{"total_thought_tokens":3}}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_ord","status":"completed"}}`)
		case "/sigconflict/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"thought"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig_a"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig_b"}}`)
		case "/noindex/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","step":{"type":"model_output"}}`)
		case "/dupidx/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`)
		case "/idchange/v1beta/interactions":
			writeSSE(w, "interaction.created", `{"event_type":"interaction.created","interaction":{"id":"int_1"}}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_2","status":"completed"}}`)
		case "/unclosed/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_u","status":"completed"}}`)
		case "/reqaction0/v1beta/interactions":
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_r","status":"requires_action"}}`)
		case "/failedstatus/v1beta/interactions":
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_f","status":"failed"}}`)
		case "/argsconflict/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"id":"c1","type":"function_call","name":"search","arguments":{"q":"a"}}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"q\":\"b\"}"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
		case "/emptycall/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"function_call","name":"search","arguments":{}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{HTTPClient: srv.Client(), AllowInsecureCustomBaseURL: true})
	mkTarget := func(prefix string) domain.ResolvedTarget {
		return newGeminiInteractionsTestTarget(srv.URL + prefix)
	}

	// 1. Out-of-order step.stop emits in strict ascending index order, merges cumulative usage, preserves unknown steps, and honors store=false.
	var items []llm.InputItem
	var sawCont bool
	res, err := exec.Stream(t.Context(), mkTarget("/ordered"), llm.StreamRequest{
		Store: new(false),
		Input: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "go"}},
	}, func(ev llm.StreamEvent) error {
		switch e := ev.(type) {
		case llm.OutputItemEvent:
			items = append(items, e.Item)
		case llm.ContinuationEvent:
			sawCont = true
		}
		return nil
	})
	if err != nil || sawCont || res.ContinuationID != "" ||
		res.Usage.InputTokens == nil || *res.Usage.InputTokens != 10 ||
		res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 10 ||
		res.Usage.ReasoningTokens == nil || *res.Usage.ReasoningTokens != 3 ||
		res.Usage.TotalTokens != nil {
		t.Fatalf("ordered Interactions stream failed: res=%+v sawCont=%v err=%v", res, sawCont, err)
	}
	if len(items) != 3 {
		t.Fatalf("unexpected ordered Interactions output count: %+v", items)
	}
	if got := mustItem[llm.ReasoningItem](t, items[0]); got.Text != "init-deep" || got.Signature != "sig_same" {
		t.Fatalf("unexpected ordered reasoning item: %+v", got)
	}
	if mustItem[llm.MessageItem](t, items[1]).Text != "head-tail" ||
		mustItem[llm.UnknownItem](t, items[2]).Protocol != llm.ProtocolGeminiInteractions {
		t.Fatalf("unexpected ordered Interactions output items: %+v", items)
	}

	// 2. store=false + continuation_id fails locally before HTTP.
	if _, err := exec.Stream(t.Context(), mkTarget("/ordered"), llm.StreamRequest{
		Store:          new(false),
		ContinuationID: "int_prev",
	}, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("store=false + continuation_id = %v, want %s", err, llm.CodeProviderInvalidInput)
	}

	// 3. Protocol violation / truncation / invalid tool error matrix.
	errCases := []struct {
		prefix    string
		code      string
		retryable bool
	}{
		{"/sigconflict", "protocol_violation", false},
		{"/noindex", "protocol_violation", false},
		{"/dupidx", "protocol_violation", false},
		{"/idchange", "protocol_violation", false},
		{"/unclosed", "stream_truncated", true},
		{"/reqaction0", "protocol_violation", false},
		{"/failedstatus", "interaction_failed", true},
		{"/argsconflict", "invalid_tool_arguments", false},
		{"/emptycall", "invalid_tool_call", false},
	}
	for _, tc := range errCases {
		if _, err := exec.Stream(t.Context(), mkTarget(tc.prefix), llm.StreamRequest{}, nil); !isProtocolCode(err, tc.code, tc.retryable) {
			t.Fatalf("%s: got %v, want code=%s retryable=%v", tc.prefix, err, tc.code, tc.retryable)
		}
	}
}

func TestAnthropicChatGeminiParityIdleTimeoutAndContextWindow(t *testing.T) {
	t.Parallel()

	releaseIdle := make(chan struct{})
	var lastChatBody, lastAnthBody, lastGeminiBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/idle/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-releaseIdle:
			case <-r.Context().Done():
			}
		case "/ctx/v1/responses":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"input too long"}}`))
		case "/v1/chat/completions":
			_ = json.Unmarshal(raw, &lastChatBody)
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "", `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/badcall/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/v1/messages":
			_ = json.Unmarshal(raw, &lastAnthBody)
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "ping", `{"type":"ping"}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
			writeSSE(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, "message_stop", `{"type":"message_stop"}`)
		case "/unclosed/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"open"}}`)
			writeSSE(w, "message_stop", `{"type":"message_stop"}`)
		case "/ctx/v1/messages":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`))
		case "/v1beta/interactions":
			_ = json.Unmarshal(raw, &lastGeminiBody)
			w.Header().Set("Content-Type", "text/event-stream")
			writeGeminiTextResponse(w)
		case "/badcall/v1beta/interactions":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"c1","name":"","arguments":{}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(releaseIdle)
		srv.Close()
	})

	exec := wire.NewExecutor(wire.Options{
		HTTPClient:                 srv.Client(),
		AllowInsecureCustomBaseURL: true,
		StreamIdleTimeout:          80 * time.Millisecond,
	})
	multimodalInput := []llm.InputItem{
		llm.MessageItem{Role: llm.RoleDeveloper, Text: "dev"},
		llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{
			{Type: llm.ContentPartTypeText, Text: "see"},
			{Type: llm.ContentPartTypeImageURL, URL: "https://example.com/x.png"},
			{Type: llm.ContentPartTypeImageBase64, MIMEType: "image/png", Data: "AAAA"},
		}},
	}

	// 1. StreamIdleTimeout on an accepted 200 SSE stream marks OutcomeUncertain=true.
	idleTarget := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolResponses, BaseURL: srv.URL + "/idle/v1", IsCustomBaseURL: true, DefaultModel: "gpt-5"},
		Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		Credential:   spi.NoCredential(),
	}
	if _, err := exec.Stream(t.Context(), idleTarget, llm.StreamRequest{}, nil); !isProtocolCode(err, "stream_idle_timeout", true) || !llm.IsOutcomeUncertain(err) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("idle stream = %v, want retryable stream_idle_timeout with uncertain outcome and deadline cause", err)
	}

	// 2. ContextWindowExceeded detection across Responses and Messages.
	ctxOpenAI := idleTarget
	ctxOpenAI.Endpoint.BaseURL = srv.URL + "/ctx/v1"
	if _, err := exec.Stream(t.Context(), ctxOpenAI, llm.StreamRequest{}, nil); !llm.IsContextWindowExceeded(err) {
		t.Fatalf("OpenAI context_length_exceeded = %v, want IsContextWindowExceeded", err)
	}
	ctxAnth := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolMessages, BaseURL: srv.URL + "/ctx", IsCustomBaseURL: true, DefaultModel: "claude"},
		Capabilities: llm.CapabilitiesFor(llm.MessagesConfig{}),
		Credential:   spi.NoCredential(),
	}
	if _, err := exec.Stream(t.Context(), ctxAnth, llm.StreamRequest{}, nil); !llm.IsContextWindowExceeded(err) {
		t.Fatalf("Anthropic prompt too long = %v, want IsContextWindowExceeded", err)
	}

	// 3. Chat Completions forwards reasoning_effort, preserves developer role when SupportsDeveloperRole=true, encodes multimodal, and rejects empty tool call ID.
	chatTarget := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolChatCompletions, BaseURL: srv.URL + "/v1", IsCustomBaseURL: true, DefaultModel: "custom-model"},
		Capabilities: llm.CapabilitiesFor(llm.ChatCompletionsConfig{}),
		Credential:   spi.NoCredential(),
	}
	if _, err := exec.Stream(t.Context(), chatTarget, llm.StreamRequest{ReasoningEffort: llm.ReasoningEffortMedium, Input: multimodalInput}, nil); err != nil {
		t.Fatalf("Chat Completions multimodal + reasoning_effort failed: %v", err)
	}
	if lastChatBody["reasoning_effort"] != "medium" {
		t.Fatalf("expected reasoning_effort=medium in Chat Completions body, got %+v", lastChatBody)
	}
	if msgs, _ := lastChatBody["messages"].([]any); len(msgs) == 0 {
		t.Fatalf("expected Chat Completions messages, got %+v", lastChatBody)
	} else if m0, _ := msgs[0].(map[string]any); m0["role"] != "developer" {
		t.Fatalf("expected default Chat Completions to preserve developer role, got %+v", m0)
	}
	badChatTarget := chatTarget
	badChatTarget.Endpoint.BaseURL = srv.URL + "/badcall/v1"
	if _, err := exec.Stream(t.Context(), badChatTarget, llm.StreamRequest{}, nil); !isProtocolCode(err, "invalid_tool_call", false) {
		t.Fatalf("Chat empty tool_call id = %v, want invalid_tool_call", err)
	}

	// 4. Anthropic: skips ping for TTFT, rejects thinking+temp!=1.0, rejects unclosed blocks at message_stop.
	anthTarget := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolMessages, BaseURL: srv.URL, IsCustomBaseURL: true, DefaultModel: "claude"},
		Capabilities: llm.CapabilitiesFor(llm.MessagesConfig{}),
		Credential:   spi.NoCredential(),
	}
	if res, err := exec.Stream(t.Context(), anthTarget, llm.StreamRequest{Input: multimodalInput}, nil); err != nil || res.TTFT <= 0 || lastAnthBody["messages"] == nil {
		t.Fatalf("Anthropic multimodal stream failed: res=%+v err=%v", res, err)
	}
	if _, err := exec.Stream(t.Context(), anthTarget, llm.StreamRequest{ThinkingBudgetTokens: 2048, Temperature: new(0.5)}, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("Anthropic thinking + temperature=0.5 = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	unclosedAnth := anthTarget
	unclosedAnth.Endpoint.BaseURL = srv.URL + "/unclosed"
	if _, err := exec.Stream(t.Context(), unclosedAnth, llm.StreamRequest{}, nil); !isProtocolCode(err, "stream_truncated", true) {
		t.Fatalf("Anthropic unclosed block at message_stop = %v, want stream_truncated", err)
	}

	// 5. Gemini Interactions forwards thinking_level and rejects empty function_call.name.
	if _, err := exec.Stream(t.Context(), newGeminiInteractionsTestTarget(srv.URL), llm.StreamRequest{ReasoningEffort: llm.ReasoningEffortHigh, Input: multimodalInput}, nil); err != nil {
		t.Fatalf("Gemini Interactions multimodal + thinking_level failed: %v", err)
	}
	if config, _ := lastGeminiBody["generation_config"].(map[string]any); config["thinking_level"] != "high" {
		t.Fatalf("expected thinking_level=high in Interactions request, got %+v", lastGeminiBody)
	}
	if _, err := exec.Stream(t.Context(), newGeminiInteractionsTestTarget(srv.URL+"/badcall"), llm.StreamRequest{}, nil); !isProtocolCode(err, "invalid_tool_call", false) {
		t.Fatalf("Gemini Interactions empty function_call.name = %v, want invalid_tool_call", err)
	}
}

func TestResponsesCrossReviewHardening(t *testing.T) {
	t.Parallel()

	var lastReq map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastReq = nil
		_ = json.Unmarshal(raw, &lastReq)
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/ooo/responses":
			// done(index=1, B) arrives before terminal output=[A, B]; consumer must see [A, B] in order.
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"B"}]}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"r_ooo","status":"completed","output":[{"type":"message","id":"m0","role":"assistant","content":[{"type":"output_text","text":"A"}]},{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"B"}]}]}}`)
		case "/dupidx/responses":
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"m0","role":"assistant","content":[{"type":"output_text","text":"A"}]}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"m0","role":"assistant","content":[{"type":"output_text","text":"B"}]}}`)
		case "/oob/responses":
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":2,"item":{"type":"message","id":"m2","role":"assistant","content":[{"type":"output_text","text":"C"}]}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"r_oob","status":"completed","output":[{"type":"message","id":"m0","role":"assistant","content":[{"type":"output_text","text":"A"}]}]}}`)
		case "/emptyoutput/responses":
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc1","call_id":"c1","name":"op","arguments":"{}"}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"r_empty","status":"completed","output":[]}}`)
		case "/errorarray/responses":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`[{"error":{"code":"invalid_encrypted_content"}}]`))
		case "/outputarray/responses":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`[{"error":{"code":"invalid_encrypted_content"}},{"output":[{"type":"message","role":"assistant"}]}]`))
		case "/pingthenerr/responses":
			writeSSE(w, "ping", `{"type":"ping"}`)
			writeSSE(w, "", `{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"Cannot replay reasoning"}`)
		case "/bigint/responses":
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc1","call_id":"c1","name":"op","arguments":"{\"id\":9007199254740992}"}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"r_big","status":"completed","output":[{"type":"function_call","id":"fc1","call_id":"c1","name":"op","arguments":"{\"id\":9007199254740993}"}]}}`)
		case "/bareerr/responses":
			writeSSE(w, "", `{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"Cannot replay reasoning"}`)
		case "/outputhttp/responses":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_encrypted_content"},"output":[{"type":"message","role":"assistant"}]}`))
		case "/outputsse/responses":
			writeSSE(w, "error", `{"type":"error","code":"invalid_encrypted_content","response":{"output":[{"type":"message","role":"assistant"}]}}`)
		case "/otherparam/responses":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"unsupported_parameter","param":"temperature","message":"Unsupported parameter: 'previous_response_id'."}}`))
		case "/errorafter/responses":
			writeSSE(w, "response.created", `{"type":"response.created","response":{"id":"r_started"}}`)
			writeSSE(w, "error", `{"type":"error","code":"invalid_encrypted_content"}`)
		case "/emptystream/responses":
			// Accepted 200 SSE stream closing with no events.
		case "/eofbeforefirst/responses":
			w.Header().Set("Content-Length", "64")
			w.WriteHeader(http.StatusOK)
		case "/corruptafter/responses":
			writeSSE(w, "response.created", `{"type":"response.created","response":{"id":"r_ok"}}`)
			writeSSE(w, "response.output_text.delta", `{not-valid-json`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{HTTPClient: srv.Client(), AllowInsecureCustomBaseURL: true})
	mkResp := func(cfg llm.ProtocolConfig, prefix string) domain.ResolvedTarget {
		return newResponsesTestTarget(cfg, srv.URL+prefix)
	}

	var oooItems []llm.InputItem
	if _, err := exec.Stream(t.Context(), mkResp(llm.ResponsesConfig{}, "/ooo"), llm.StreamRequest{ReasoningEffort: llm.ReasoningEffortAuto}, func(ev llm.StreamEvent) error {
		if oi, ok := ev.(llm.OutputItemEvent); ok {
			oooItems = append(oooItems, oi.Item)
		}
		return nil
	}); err != nil || len(oooItems) != 2 || mustItem[llm.MessageItem](t, oooItems[0]).Text != "A" || mustItem[llm.MessageItem](t, oooItems[1]).Text != "B" {
		t.Fatalf("Responses out-of-order reconciliation failed: items=%+v err=%v", oooItems, err)
	}
	if _, hasReasoning := lastReq["reasoning"]; hasReasoning {
		t.Fatalf("expected Responses auto effort to omit reasoning, got %+v", lastReq["reasoning"])
	}

	dsCfg := llm.DeepSeekResponsesConfig{}
	if _, err := exec.Stream(t.Context(), mkResp(dsCfg, "/ooo"), llm.StreamRequest{ReasoningEffort: llm.ReasoningEffortLow, IncludeEncryptedReasoning: true}, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("DeepSeek IncludeEncryptedReasoning = %v, want %s", err, llm.CodeProviderInvalidInput)
	}
	lastReq = nil
	for _, effort := range []llm.ReasoningEffort{"", llm.ReasoningEffortAuto, llm.ReasoningEffortNone} {
		if _, err := exec.Stream(t.Context(), mkResp(dsCfg, "/ooo"), llm.StreamRequest{ReasoningEffort: effort}, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) || lastReq != nil {
			t.Fatalf("DeepSeek effort=%q = %v, want %s before HTTP", effort, err, llm.CodeProviderInvalidInput)
		}
	}
	for _, invalid := range []llm.InputItem{
		llm.ReasoningItem{ID: "rs_enc", EncryptedContent: "enc_1"},
		llm.ReasoningItem{Text: "sum", EncryptedContent: "enc_1"},
		llm.UnknownItem{Protocol: llm.ProtocolDeepSeekResponses, Raw: jsontext.Value(`{"type":"reasoning","summary":[]}`)},
		llm.ToolCallItem{CallID: "c1", Name: "lookup"},
		llm.ToolResultItem{CallID: "c1", Output: "unmatched"},
	} {
		if _, err := exec.Stream(t.Context(), mkResp(dsCfg, "/ooo"), llm.StreamRequest{
			ReasoningEffort: llm.ReasoningEffortLow,
			Input:           []llm.InputItem{invalid},
		}, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("DeepSeek invalid input %+v = %v, want %s", invalid, err, llm.CodeProviderInvalidInput)
		}
	}
	if _, err := exec.Stream(t.Context(), mkResp(dsCfg, "/ooo"), llm.StreamRequest{
		ReasoningEffort: llm.ReasoningEffortMax,
		Input:           []llm.InputItem{llm.ReasoningItem{ID: "rs_should_omit", Text: "chain"}},
	}, nil); err != nil {
		t.Fatalf("DeepSeek reasoning replay failed: %v", err)
	}
	if reason, _ := lastReq["reasoning"].(map[string]any); len(lastReq) != 4 || lastReq["model"] == nil ||
		lastReq["input"] == nil || lastReq["stream"] != true || len(reason) != 1 || reason["effort"] != "max" {
		t.Fatalf("expected only model, input, stream and resolved DeepSeek effort, got %+v", lastReq)
	}
	bodyStr, marshalErr := json.Marshal(lastReq)
	if marshalErr != nil {
		t.Fatalf("marshal DeepSeek reasoning replay request: %v", marshalErr)
	}
	if strings.Contains(string(bodyStr), "rs_should_omit") {
		t.Fatalf("DeepSeek reasoning replay must omit id, got %s", string(bodyStr))
	}

	for _, pfx := range []string{"/dupidx", "/oob", "/emptyoutput", "/bigint"} {
		var leakedOutputs int
		if _, err := exec.Stream(t.Context(), mkResp(llm.ResponsesConfig{}, pfx), llm.StreamRequest{}, func(ev llm.StreamEvent) error {
			if _, ok := ev.(llm.OutputItemEvent); ok {
				leakedOutputs++
			}
			return nil
		}); !isProtocolCode(err, "protocol_violation", false) || leakedOutputs != 0 {
			t.Fatalf("Responses %s = (err=%v, leakedOutputs=%d), want protocol_violation with 0 emitted output items", pfx, err, leakedOutputs)
		}
	}
	for _, cfg := range []llm.ProtocolConfig{llm.ResponsesConfig{}, dsCfg} {
		for _, pfx := range []string{"/bareerr", "/pingthenerr", "/errorarray", "/otherparam", "/errorafter", "/outputhttp", "/outputsse", "/outputarray"} {
			_, err := exec.Stream(t.Context(), mkResp(cfg, pfx), llm.StreamRequest{ReasoningEffort: llm.ReasoningEffortLow}, nil)
			pe, ok := errors.AsType[*llm.ProtocolError](err)
			uncertain := pfx == "/errorafter" || strings.HasPrefix(pfx, "/output")
			rejected := cfg.Protocol() == llm.ProtocolResponses && !uncertain && pfx != "/otherparam"
			if !ok || pe.Protocol != cfg.Protocol() || pe.ContinuationExpired || pe.ContinuationUnsupported || pe.Retryable ||
				pe.OutcomeUncertain != uncertain || pe.EncryptedContentRejected != rejected {
				t.Fatalf("%s %s = %+v, want uncertain=%t encrypted rejection=%t", cfg.Protocol(), pfx, err, uncertain, rejected)
			}
		}
	}
	for _, pfx := range []string{"/emptystream", "/eofbeforefirst"} {
		if _, err := exec.Stream(t.Context(), mkResp(llm.ResponsesConfig{}, pfx), llm.StreamRequest{}, nil); !isProtocolCode(err, "stream_truncated", true) || !llm.IsOutcomeUncertain(err) {
			t.Fatalf("Responses %s = %v, want retryable stream_truncated with OutcomeUncertain=true", pfx, err)
		}
	}
	if _, err := exec.Stream(t.Context(), mkResp(llm.ResponsesConfig{}, "/corruptafter"), llm.StreamRequest{}, nil); !llm.IsOutcomeUncertain(err) {
		t.Fatalf("post-acceptance decode error = %v, want OutcomeUncertain=true", err)
	}
}

func TestGeminiInteractionsCrossReviewHardening(t *testing.T) {
	t.Parallel()

	var lastReq map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastReq = nil
		_ = json.Unmarshal(raw, &lastReq)
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/emptycomp/v1beta/interactions":
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_e","status":"completed"}}`)
		case "/toolcomp/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"id":"c1","type":"function_call","name":"f","arguments":{}}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_t","status":"completed"}}`)
		case "/baddelta/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{}"}}`)
		case "/mediaonly/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"caption"},{"type":"image","uri":"https://example.com/out.png"}]}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_m","status":"completed"}}`)
		case "/streammedia/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output","step_seq":9007199254740993,"content":"see "}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"now","sequence":9007199254740995}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"text_annotation_delta","annotations":[]}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"text_annotation_delta","annotations":[{"source":"doc1"}]}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"image","data":"iVBORw==","mime_type":"image/png"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_sm","status":"completed"}}`)
		case "/emptystartdelta/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"see","sequence":9007199254740993}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"image","data":"iVBORw==","mime_type":"image/png"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_esd","status":"completed"}}`)
		case "/emptyannnoop/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"steady"}]}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"text_annotation_delta","annotations":[]}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_ea","status":"completed"}}`)
		case "/initinvalidmedia/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"ok"},{"type":"image"}]}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_iim","status":"completed"}}`)
		case "/missingann/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"ok"}]}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"text_annotation_delta"}}`)
		case "/orphanann/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"text_annotation_delta","annotations":[{}]}}`)
		case "/emptymedia/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"image"}}`)
		case "/statusconflict/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"ok"}]}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","status":"failed","interaction":{"id":"int_sc","status":"completed"}}`)
		case "/updateconflict/v1beta/interactions":
			writeSSE(w, "interaction.status_update", `{"event_type":"interaction.status_update","status":"in_progress","interaction":{"id":"int_uc","status":"requires_continuation"}}`)
		case "/nostoreid/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"ok"}]}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"status":"completed"}}`)
		case "/modelnotfound/v1beta/interactions":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"models/unknown is not found for API version v1beta."}}`))
		case "/entitynotfound/v1beta/interactions":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"Requested entity was not found."}}`))
		case "/tokenlimit/v1beta/interactions":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"The input token count exceeds the maximum input token limit."}}`))
		case "/contunsup/v1beta/interactions":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Unsupported parameter: 'previous_interaction_id'.","details":[{"fieldViolations":[{"field":"previous_interaction_id"}]}]}}`))
		case "/contunsupsse/v1beta/interactions":
			writeSSE(w, "error", `{"event_type":"error","error":{"code":400,"status":"INVALID_ARGUMENT","message":"previous_interaction_id is not supported for this account"}}`)
		case "/otherparam/v1beta/interactions":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Unsupported parameter: 'previous_interaction_id'.","details":[{"fieldViolations":[{"field":"temperature"}]}]}}`))
		case "/genericbadarg/v1beta/interactions":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"previous_interaction_id cannot be combined with invalid tools"}}`))
		case "/contunsupafter/v1beta/interactions":
			writeSSE(w, "interaction.created", `{"event_type":"interaction.created","interaction":{"id":"int_started","status":"in_progress"}}`)
			writeSSE(w, "error", `{"event_type":"error","error":{"code":400,"status":"INVALID_ARGUMENT","message":"Unsupported parameter: 'previous_interaction_id'."}}`)
		case "/emptystream/v1beta/interactions":
			// Accepted 200 SSE stream closing with no events.
		case "/eofbeforefirst/v1beta/interactions":
			w.Header().Set("Content-Length", "64")
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{HTTPClient: srv.Client(), AllowInsecureCustomBaseURL: true})
	mkInt := func(prefix string) domain.ResolvedTarget {
		return newGeminiInteractionsTestTarget(srv.URL + prefix)
	}
	for _, pfx := range []string{"/emptycomp", "/toolcomp", "/baddelta", "/statusconflict", "/updateconflict", "/orphanann", "/emptymedia", "/initinvalidmedia", "/missingann"} {
		if _, err := exec.Stream(t.Context(), mkInt(pfx), llm.StreamRequest{}, nil); !isProtocolCode(err, "protocol_violation", false) {
			t.Fatalf("Interactions %s = %v, want protocol_violation", pfx, err)
		}
	}
	var emptyStartItems []llm.InputItem
	if _, err := exec.Stream(t.Context(), mkInt("/emptystartdelta"), llm.StreamRequest{}, func(ev llm.StreamEvent) error {
		if oi, ok := ev.(llm.OutputItemEvent); ok {
			emptyStartItems = append(emptyStartItems, oi.Item)
		}
		return nil
	}); err != nil || len(emptyStartItems) != 1 ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, emptyStartItems[0]).Raw), `"sequence":9007199254740993`) ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, emptyStartItems[0]).Raw), "iVBORw==") {
		t.Fatalf("empty model_output start + text delta extra fields + media failed: items=%+v err=%v", emptyStartItems, err)
	}
	var emptyAnnItems []llm.InputItem
	if _, err := exec.Stream(t.Context(), mkInt("/emptyannnoop"), llm.StreamRequest{}, func(ev llm.StreamEvent) error {
		if oi, ok := ev.(llm.OutputItemEvent); ok {
			emptyAnnItems = append(emptyAnnItems, oi.Item)
		}
		return nil
	}); err != nil || len(emptyAnnItems) != 1 || mustItem[llm.MessageItem](t, emptyAnnItems[0]).Text != "steady" {
		t.Fatalf("empty annotations array should be accepted as no-op, got items=%+v err=%v", emptyAnnItems, err)
	}
	if _, err := exec.Stream(t.Context(), mkInt("/nostoreid"), llm.StreamRequest{Store: new(true)}, nil); !isProtocolCode(err, "protocol_violation", false) {
		t.Fatalf("Interactions store=true without id = %v, want protocol_violation", err)
	}
	var mediaItems []llm.InputItem
	if _, err := exec.Stream(t.Context(), mkInt("/mediaonly"), llm.StreamRequest{}, func(ev llm.StreamEvent) error {
		if oi, ok := ev.(llm.OutputItemEvent); ok {
			mediaItems = append(mediaItems, oi.Item)
		}
		return nil
	}); err != nil || len(mediaItems) != 1 ||
		mustItem[llm.UnknownItem](t, mediaItems[0]).Protocol != llm.ProtocolGeminiInteractions ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, mediaItems[0]).Raw), "caption") ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, mediaItems[0]).Raw), "https://example.com/out.png") {
		t.Fatalf("mixed text+media model_output preservation failed: items=%+v err=%v", mediaItems, err)
	}
	var streamMediaItems []llm.InputItem
	if _, err := exec.Stream(t.Context(), mkInt("/streammedia"), llm.StreamRequest{}, func(ev llm.StreamEvent) error {
		if oi, ok := ev.(llm.OutputItemEvent); ok {
			streamMediaItems = append(streamMediaItems, oi.Item)
		}
		return nil
	}); err != nil || len(streamMediaItems) != 1 ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, streamMediaItems[0]).Raw), "see now") ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, streamMediaItems[0]).Raw), "doc1") ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, streamMediaItems[0]).Raw), "iVBORw==") ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, streamMediaItems[0]).Raw), "9007199254740993") ||
		!strings.Contains(string(mustItem[llm.UnknownItem](t, streamMediaItems[0]).Raw), `"sequence":9007199254740995`) ||
		strings.Contains(string(mustItem[llm.UnknownItem](t, streamMediaItems[0]).Raw), "text_annotation_delta") {
		t.Fatalf("streamed media + string start + delta extra fields + annotation merge + bigint preservation failed: items=%+v err=%v", streamMediaItems, err)
	}
	if bg, hasBG := lastReq["background"]; !hasBG || bg != false {
		t.Fatalf("expected explicit background=false in Interactions request, got %+v", lastReq)
	}
	if _, err := exec.Stream(t.Context(), mkInt("/modelnotfound"), llm.StreamRequest{ContinuationID: "int_prev"}, nil); llm.IsContinuationExpired(err) {
		t.Fatalf("generic model 404 NOT_FOUND must NOT classify as ContinuationExpired, got %v", err)
	}
	if _, err := exec.Stream(t.Context(), mkInt("/entitynotfound"), llm.StreamRequest{ContinuationID: "int_prev"}, nil); !llm.IsContinuationExpired(err) {
		t.Fatalf("Gemini Interactions entity 404 NOT_FOUND with ContinuationID must classify as ContinuationExpired, got %v", err)
	}
	if _, err := exec.Stream(t.Context(), mkInt("/entitynotfound"), llm.StreamRequest{}, nil); llm.IsContinuationExpired(err) {
		t.Fatalf("Gemini Interactions entity 404 NOT_FOUND without ContinuationID must NOT classify as ContinuationExpired, got %v", err)
	}
	if _, err := exec.Stream(t.Context(), mkInt("/tokenlimit"), llm.StreamRequest{}, nil); !llm.IsContextWindowExceeded(err) {
		t.Fatalf("Gemini input token limit error = %v, want ContextWindowExceeded", err)
	}
	for _, pfx := range []string{"/contunsup", "/contunsupsse"} {
		if _, err := exec.Stream(t.Context(), mkInt(pfx), llm.StreamRequest{ContinuationID: "int_prev"}, nil); !hasContinuationUnsupported(err) || llm.IsContinuationExpired(err) || llm.IsOutcomeUncertain(err) || llm.IsRetryableProtocolError(err) {
			t.Fatalf("Gemini %s continuation rejection = %v, want ContinuationUnsupported=true only", pfx, err)
		}
		if _, err := exec.Stream(t.Context(), mkInt(pfx), llm.StreamRequest{}, nil); hasContinuationUnsupported(err) || llm.IsContinuationExpired(err) || llm.IsOutcomeUncertain(err) {
			t.Fatalf("Gemini %s without ContinuationID = %v, want all continuation/uncertain flags false", pfx, err)
		}
	}
	for _, pfx := range []string{"/otherparam", "/genericbadarg"} {
		if _, err := exec.Stream(t.Context(), mkInt(pfx), llm.StreamRequest{ContinuationID: "int_prev"}, nil); hasContinuationUnsupported(err) || llm.IsContinuationExpired(err) || llm.IsOutcomeUncertain(err) {
			t.Fatalf("Gemini %s = %v, want ContinuationUnsupported=false ContinuationExpired=false OutcomeUncertain=false", pfx, err)
		}
	}
	if _, err := exec.Stream(t.Context(), mkInt("/contunsupafter"), llm.StreamRequest{ContinuationID: "int_prev"}, nil); hasContinuationUnsupported(err) || llm.IsContinuationExpired(err) || !llm.IsOutcomeUncertain(err) {
		t.Fatalf("Gemini post-start continuation rejection = %v, want OutcomeUncertain=true and continuation flags false", err)
	}
	for _, pfx := range []string{"/emptystream", "/eofbeforefirst"} {
		if _, err := exec.Stream(t.Context(), mkInt(pfx), llm.StreamRequest{}, nil); !isProtocolCode(err, "stream_truncated", true) || !llm.IsOutcomeUncertain(err) {
			t.Fatalf("Gemini %s = %v, want retryable stream_truncated with OutcomeUncertain=true", pfx, err)
		}
	}
}

func TestErrorBodyTimeoutAnthropicDuplicateBlocksAndChatDeveloperFallback(t *testing.T) {
	t.Parallel()

	releaseSlowErr := make(chan struct{})
	var lastChatBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/slowerr/responses":
			w.WriteHeader(http.StatusInternalServerError)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-releaseSlowErr:
			case <-r.Context().Done():
			}
		case "/dupblk/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"f"}}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"overwrite"}}`)
		case "/unkstop/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":9}`)
		case "/missingidx/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"f"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop"}`)
		case "/badfin/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"lookup","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/v1/chat/completions":
			_ = json.Unmarshal(raw, &lastChatBody)
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "", `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/wsid/v1beta/interactions":
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"   ","name":"search","arguments":{}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(releaseSlowErr)
		srv.Close()
	})

	exec := wire.NewExecutor(wire.Options{
		HTTPClient:                 srv.Client(),
		AllowInsecureCustomBaseURL: true,
		StreamIdleTimeout:          80 * time.Millisecond,
	})

	// 1. Stalled non-2xx error body times out cleanly as an explicit retryable rejection (OutcomeUncertain=false).
	if _, err := exec.Stream(t.Context(), domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolResponses, BaseURL: srv.URL + "/slowerr", IsCustomBaseURL: true, DefaultModel: "gpt-5"},
		Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		Credential:   spi.NoCredential(),
	}, llm.StreamRequest{}, nil); !isProtocolCode(err, "stream_idle_timeout", true) || llm.IsOutcomeUncertain(err) {
		t.Fatalf("stalled 500 error body = %v, want retryable stream_idle_timeout with OutcomeUncertain=false", err)
	}

	// 2. Anthropic rejects duplicate content_block_start, unknown content_block_stop, and missing index.
	for _, pfx := range []string{"/dupblk", "/unkstop", "/missingidx"} {
		if _, err := exec.Stream(t.Context(), domain.ResolvedTarget{
			ProviderID:   llm.NewProviderID(),
			Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolMessages, BaseURL: srv.URL + pfx, IsCustomBaseURL: true, DefaultModel: "claude"},
			Capabilities: llm.CapabilitiesFor(llm.MessagesConfig{}),
			Credential:   spi.NoCredential(),
		}, llm.StreamRequest{}, nil); !isProtocolCode(err, "protocol_violation", false) {
			t.Fatalf("Anthropic %s = %v, want protocol_violation", pfx, err)
		}
	}
	// Chat Completions finalize errors after stream acceptance must carry OutcomeUncertain=true.
	if _, err := exec.Stream(t.Context(), domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolChatCompletions, BaseURL: srv.URL + "/badfin/v1", IsCustomBaseURL: true, DefaultModel: "custom-model"},
		Capabilities: llm.CapabilitiesFor(llm.ChatCompletionsConfig{}),
		Credential:   spi.NoCredential(),
	}, llm.StreamRequest{}, nil); !isProtocolCode(err, "invalid_tool_arguments", false) || !llm.IsOutcomeUncertain(err) {
		t.Fatalf("Chat finalize error = %v, want invalid_tool_arguments with OutcomeUncertain=true", err)
	}

	// 3. SystemForDeveloper on a custom Chat Completions endpoint downgrades plain-text RoleDeveloper to system,
	//    rejects non-text RoleDeveloper before HTTP, preserves multimodal user/assistant parts, and rejects same-protocol UnknownItem.
	customChat := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolChatCompletions, BaseURL: srv.URL + "/v1", IsCustomBaseURL: true, DefaultModel: "custom-model"},
		Capabilities: llm.CapabilitiesFor(llm.ChatCompletionsConfig{SystemForDeveloper: true}),
		Credential:   spi.NoCredential(),
	}
	if _, err := exec.Stream(t.Context(), customChat, llm.StreamRequest{
		Input: []llm.InputItem{
			llm.MessageItem{Role: llm.RoleDeveloper, Text: "dev"},
			llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeImageURL, URL: "https://example.com/u.png"}}},
			llm.MessageItem{Role: llm.RoleAssistant, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeImageURL, URL: "https://example.com/a.png"}}},
		},
	}, nil); err != nil {
		t.Fatalf("SystemForDeveloper Chat developer+multimodal failed: %v", err)
	}
	msgs, _ := lastChatBody["messages"].([]any)
	m0, _ := msgs[0].(map[string]any)
	m1, _ := msgs[1].(map[string]any)
	m2, _ := msgs[2].(map[string]any)
	if len(msgs) != 3 || m0["role"] != "system" || m1["role"] != "user" {
		t.Fatalf("expected SystemForDeveloper RoleDeveloper downgraded to system and user preserved, got %+v", lastChatBody["messages"])
	}
	if _, isArr := m1["content"].([]any); !isArr {
		t.Fatalf("expected multimodal user message preserved as content array, got %+v", msgs[1])
	}
	if _, isArr := m2["content"].([]any); !isArr {
		t.Fatalf("expected multimodal assistant message preserved as content array, got %+v", msgs[2])
	}
	lastChatBody = nil
	if _, err := exec.Stream(t.Context(), customChat, llm.StreamRequest{
		Input: []llm.InputItem{
			llm.MessageItem{Role: llm.RoleDeveloper, Parts: []llm.ContentPart{
				{Type: llm.ContentPartTypeText, Text: "rule"},
				{Type: llm.ContentPartTypeImageURL, URL: "https://example.com/dev.png"},
			}},
		},
	}, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) || lastChatBody != nil {
		t.Fatalf("SystemForDeveloper non-text RoleDeveloper = (err=%v, sentBody=%v), want %s before HTTP", err, lastChatBody, llm.CodeProviderInvalidInput)
	}
	if _, err := exec.Stream(t.Context(), customChat, llm.StreamRequest{
		Input: []llm.InputItem{llm.UnknownItem{Protocol: llm.ProtocolChatCompletions, Raw: jsontext.Value(`{"k":1}`)}},
	}, nil); !isAppErrCode(err, llm.CodeProviderInvalidInput) {
		t.Fatalf("same-protocol UnknownItem on ChatCompletions = %v, want %s", err, llm.CodeProviderInvalidInput)
	}

	// 4. Gemini Interactions rejects whitespace-only function_call.id.
	if _, err := exec.Stream(t.Context(), newGeminiInteractionsTestTarget(srv.URL+"/wsid"), llm.StreamRequest{}, nil); !isProtocolCode(err, "invalid_tool_call", false) {
		t.Fatalf("Gemini Interactions whitespace function_call.id = %v, want invalid_tool_call", err)
	}
}

func mustAPIKeyCred(t *testing.T, key string) spi.ResolvedCredential {
	t.Helper()
	cred, err := spi.APIKeyCredential(crypto.NewBearer(key))
	if err != nil {
		t.Fatalf("APIKeyCredential: %v", err)
	}
	return cred
}

func mustItem[T llm.InputItem](t *testing.T, item llm.InputItem) T {
	t.Helper()
	got, ok := item.(T)
	if !ok {
		var zero T
		t.Fatalf("expected item of type %T, got %T (%+v)", zero, item, item)
	}
	return got
}

func isProtocolCode(err error, wantCode string, wantRetryable bool) bool {
	pe, ok := errors.AsType[*llm.ProtocolError](err)
	return ok && pe.Code == wantCode && pe.Retryable == wantRetryable
}

func hasContinuationUnsupported(err error) bool {
	pe, ok := errors.AsType[*llm.ProtocolError](err)
	return ok && pe.ContinuationUnsupported
}

func isAppErrCode(err error, wantCode string) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == wantCode
}

func newResponsesTestTarget(cfg llm.ProtocolConfig, baseURL string) domain.ResolvedTarget {
	return domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: cfg.Protocol(), BaseURL: baseURL, IsCustomBaseURL: true, DefaultModel: "test-model"},
		Capabilities: llm.CapabilitiesFor(cfg),
		Credential:   spi.NoCredential(),
	}
}

func newGeminiInteractionsTestTarget(baseURL string) domain.ResolvedTarget {
	return domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolGeminiInteractions, BaseURL: baseURL, IsCustomBaseURL: true, DefaultModel: "gemini-2.5-flash"},
		Capabilities: llm.CapabilitiesFor(llm.GeminiInteractionsConfig{}),
		Credential:   spi.NoCredential(),
	}
}

func writeGeminiTextResponse(w http.ResponseWriter) {
	writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"ok"}]}}`)
	writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
	writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"int_1","status":"completed"}}`)
}

func writeSSE(w http.ResponseWriter, eventType, data string) {
	if eventType != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", eventType)
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestReasoningVisibilityAndOutputIndexAcrossProtocols(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/openai/responses":
			writeSSE(w, "response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":2,"delta":"sum"}`)
			writeSSE(w, "response.reasoning_text.delta", `{"type":"response.reasoning_text.delta","output_index":3,"delta":"raw"}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_sum","summary":[{"type":"summary_text","text":"pub"}],"encrypted_content":"enc_1"}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning","id":"rs_mix","summary":[{"type":"summary_text","text":"pub"},{"type":"other","text":"x"}]}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":2,"item":{"type":"reasoning","id":"rs_blank","summary":[{"type":"summary_text","text":"  \n"}]}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":3,"item":{"type":"reasoning","id":"rs_fb","summary":[],"content":[{"type":"reasoning_text","text":"fallback"}]}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"status":"completed"}}`)
		case "/openai-neg/responses":
			writeSSE(w, "response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":-1,"delta":"bad"}`)
		case "/deepseek/responses":
			writeSSE(w, "response.reasoning_text.delta", `{"type":"response.reasoning_text.delta","output_index":1,"delta":"ds"}`)
			writeSSE(w, "response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":2,"delta":"sum"}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"ds_ok","content":[{"type":"reasoning_text","text":"strict"},{"type":"text","text":""}]}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning","id":"ds_mix","content":[{"type":"reasoning_text","text":"strict"},{"type":"output_text","text":"fb"}]}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":2,"item":{"type":"reasoning","id":"ds_fb","content":[{"type":"text","text":"fb"}]}}`)
			writeSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":3,"item":{"type":"reasoning","id":"ds_blank","content":[{"type":"reasoning_text","text":"   "}]}}`)
			writeSSE(w, "response.completed", `{"type":"response.completed","response":{"status":"completed"}}`)
		case "/anthropic/v1/messages":
			writeSSE(w, "message_start", `{"type":"message_start"}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","text":"leak","thinking":"init"}}`)
			writeSSE(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":" more"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":"   "}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":1}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"redacted_thinking","data":"red"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":2}`)
			writeSSE(w, "content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"text","text":"msg","thinking":"leak"}}`)
			writeSSE(w, "content_block_stop", `{"type":"content_block_stop","index":3}`)
			writeSSE(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
			writeSSE(w, "message_stop", `{"type":"message_stop"}`)
		case "/chat/chat/completions":
			writeSSE(w, "", `{"choices":[{"delta":{"reasoning_content":"ext"}}]}`)
			writeSSE(w, "", `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
			writeSSE(w, "", `[DONE]`)
		case "/gemini/v1beta/interactions":
			writeSSE(w, "step.start", `{"event_type":"step.start","index":0,"step":{"type":"thought","summary":[{"type":"text","text":"s1"},{"text":"s2"}]}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"s3"}}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"s4"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":0}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":1,"step":{"type":"thought","summary":"ok"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":1,"delta":{"type":"thought_summary","thought":"raw"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":1}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":2,"step":{"type":"thought","content":"fb"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":2}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":3,"step":{"type":"thought","summary":"ok"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":3,"delta":{"type":"thought_summary","content":{"type":"thought","text":"x"}}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":3}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":4,"step":{"type":"thought","summary":"ok"}}`)
			writeSSE(w, "step.delta", `{"event_type":"step.delta","index":4,"delta":{"type":"text","text":"x"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":4}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":5,"step":{"type":"thought","signature":"sig_only"}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":5}`)
			writeSSE(w, "step.start", `{"event_type":"step.start","index":6,"step":{"type":"model_output","content":[{"type":"text","text":"done"}]}}`)
			writeSSE(w, "step.stop", `{"event_type":"step.stop","index":6}`)
			writeSSE(w, "interaction.completed", `{"event_type":"interaction.completed","interaction":{"id":"i1","status":"completed"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	exec := wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: true, HTTPClient: srv.Client()})
	collect := func(target domain.ResolvedTarget, req llm.StreamRequest) ([]llm.ReasoningDeltaEvent, []llm.TextDeltaEvent, []llm.InputItem, error) {
		var deltas []llm.ReasoningDeltaEvent
		var texts []llm.TextDeltaEvent
		var items []llm.InputItem
		_, err := exec.Stream(t.Context(), target, req, func(ev llm.StreamEvent) error {
			switch e := ev.(type) {
			case llm.ReasoningDeltaEvent:
				deltas = append(deltas, e)
			case llm.TextDeltaEvent:
				texts = append(texts, e)
			case llm.OutputItemEvent:
				items = append(items, e.Item)
			}
			return nil
		})
		return deltas, texts, items, err
	}

	deltas, _, items, err := collect(newResponsesTestTarget(llm.ResponsesConfig{}, srv.URL+"/openai"), llm.StreamRequest{})
	if err != nil || len(deltas) != 4 ||
		deltas[0] != (llm.ReasoningDeltaEvent{OutputIndex: 2, Text: "sum"}) ||
		deltas[1] != (llm.ReasoningDeltaEvent{OutputIndex: 0, Text: "pub"}) ||
		deltas[2] != (llm.ReasoningDeltaEvent{OutputIndex: 1, Text: "pub"}) ||
		deltas[3] != (llm.ReasoningDeltaEvent{OutputIndex: 3, Text: "fallback"}) {
		t.Fatalf("openai deltas = %+v, err = %v", deltas, err)
	}
	if len(items) != 4 ||
		mustItem[llm.ReasoningItem](t, items[0]).Text != "pub" || mustItem[llm.ReasoningItem](t, items[0]).EncryptedContent != "enc_1" ||
		mustItem[llm.ReasoningItem](t, items[1]).Text != "pub" ||
		mustItem[llm.ReasoningItem](t, items[2]).Text != "" ||
		mustItem[llm.ReasoningItem](t, items[3]).Text != "fallback" {
		t.Fatalf("openai items = %+v", items)
	}

	if _, _, _, negErr := collect(newResponsesTestTarget(llm.ResponsesConfig{}, srv.URL+"/openai-neg"), llm.StreamRequest{}); negErr == nil || !strings.Contains(negErr.Error(), "negative reasoning output_index") {
		t.Fatalf("expected negative reasoning output_index error, got %v", negErr)
	}

	deltas, _, items, err = collect(newResponsesTestTarget(llm.DeepSeekResponsesConfig{}, srv.URL+"/deepseek"), llm.StreamRequest{ReasoningEffort: llm.ReasoningEffortHigh})
	if err != nil || len(deltas) != 3 ||
		deltas[0] != (llm.ReasoningDeltaEvent{OutputIndex: 1, Text: "ds"}) ||
		deltas[1] != (llm.ReasoningDeltaEvent{OutputIndex: 0, Text: "strict\n\n"}) ||
		deltas[2] != (llm.ReasoningDeltaEvent{OutputIndex: 2, Text: "fb"}) {
		t.Fatalf("deepseek deltas = %+v, err = %v", deltas, err)
	}
	if len(items) != 4 ||
		mustItem[llm.ReasoningItem](t, items[0]).Text != "strict\n\n" ||
		mustItem[llm.ReasoningItem](t, items[1]).Text != "strict\n\nfb" ||
		mustItem[llm.ReasoningItem](t, items[2]).Text != "fb" ||
		mustItem[llm.ReasoningItem](t, items[3]).Text != "   " {
		t.Fatalf("deepseek items = %+v", items)
	}

	antTarget := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolMessages, BaseURL: srv.URL + "/anthropic", IsCustomBaseURL: true, DefaultModel: "claude"},
		Capabilities: llm.CapabilitiesFor(llm.MessagesConfig{}),
		Credential:   spi.NoCredential(),
	}
	deltas, _, items, err = collect(antTarget, llm.StreamRequest{})
	if err != nil || len(deltas) != 3 ||
		deltas[0] != (llm.ReasoningDeltaEvent{OutputIndex: 0, Text: "init"}) ||
		deltas[1] != (llm.ReasoningDeltaEvent{OutputIndex: 0, Text: " more"}) ||
		deltas[2] != (llm.ReasoningDeltaEvent{OutputIndex: 1, Text: "   "}) {
		t.Fatalf("anthropic deltas = %+v, err = %v", deltas, err)
	}
	if len(items) != 4 ||
		mustItem[llm.ReasoningItem](t, items[0]).Text != "init more" ||
		mustItem[llm.ReasoningItem](t, items[1]).Text != "   " ||
		mustItem[llm.ReasoningItem](t, items[2]).RedactedData != "red" || mustItem[llm.ReasoningItem](t, items[2]).Text != "" ||
		mustItem[llm.MessageItem](t, items[3]).Text != "msg" {
		t.Fatalf("anthropic items = %+v", items)
	}

	chatTarget := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolChatCompletions, BaseURL: srv.URL + "/chat", IsCustomBaseURL: true, DefaultModel: "m"},
		Capabilities: llm.CapabilitiesFor(llm.ChatCompletionsConfig{}),
		Credential:   spi.NoCredential(),
	}
	deltas, texts, items, err := collect(chatTarget, llm.StreamRequest{})
	if err != nil || len(deltas) != 1 || deltas[0] != (llm.ReasoningDeltaEvent{OutputIndex: 0, Text: "ext"}) {
		t.Fatalf("chat deltas = %+v, err = %v", deltas, err)
	}
	if len(texts) != 1 || texts[0] != (llm.TextDeltaEvent{OutputIndex: 1, Text: "ok"}) {
		t.Fatalf("chat texts = %+v", texts)
	}
	if len(items) != 2 || mustItem[llm.ReasoningItem](t, items[0]).Text != "ext" || mustItem[llm.MessageItem](t, items[1]).Text != "ok" {
		t.Fatalf("chat items = %+v", items)
	}

	deltas, _, items, err = collect(newGeminiInteractionsTestTarget(srv.URL+"/gemini"), llm.StreamRequest{})
	wantGem := []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "s1\n\ns2"},
		{OutputIndex: 0, Text: "s3"},
		{OutputIndex: 0, Text: "s4"},
		{OutputIndex: 1, Text: "ok"},
		{OutputIndex: 1, Text: "raw"},
		{OutputIndex: 2, Text: "fb"},
		{OutputIndex: 3, Text: "ok"},
		{OutputIndex: 4, Text: "ok"},
		{OutputIndex: 4, Text: "x"},
	}
	if err != nil || len(deltas) != len(wantGem) {
		t.Fatalf("gemini deltas = %+v, want %+v, err = %v", deltas, wantGem, err)
	}
	for i := range wantGem {
		if deltas[i] != wantGem[i] {
			t.Fatalf("gemini delta[%d] = %+v, want %+v", i, deltas[i], wantGem[i])
		}
	}
	if len(items) != 7 ||
		mustItem[llm.ReasoningItem](t, items[0]).Text != "s1\n\ns2s3s4" ||
		mustItem[llm.ReasoningItem](t, items[1]).Text != "okraw" ||
		mustItem[llm.ReasoningItem](t, items[2]).Text != "fb" ||
		mustItem[llm.ReasoningItem](t, items[3]).Text != "ok" ||
		mustItem[llm.ReasoningItem](t, items[4]).Text != "okx" ||
		mustItem[llm.ReasoningItem](t, items[5]).Text != "" || mustItem[llm.ReasoningItem](t, items[5]).Signature != "sig_only" {
		t.Fatalf("gemini items = %+v", items)
	}
}
