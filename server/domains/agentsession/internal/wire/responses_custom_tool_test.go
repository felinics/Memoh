package wire

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
)

func writeTestSSE(w http.ResponseWriter, event, data string) {
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestResponsesFreeformCustomApplyPatchRoundTrip(t *testing.T) {
	t.Parallel()
	const patchText = "*** Begin Patch\n*** Add File: hello.txt\n+world\n*** End Patch\n"

	patchTool := llm.ToolDefinition{
		Name:        "apply_patch",
		Description: "JSON fallback description",
		Parameters:  jsontext.Value(`{"type":"object","properties":{"patch":{"type":"string"}},"required":["patch"]}`),
		Custom: &llm.CustomToolFormat{
			Type:       "grammar",
			Syntax:     "lark",
			Definition: "start: /(.+)/",
		},
		CustomDescription: "FREEFORM apply_patch",
	}

	// 1. Outgoing OpenAI Responses request encodes custom tool & replays custom_tool_call/output.
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeTestSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`)
		writeTestSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"ct_1","type":"custom_tool_call","call_id":"call_freeform_1","name":"apply_patch"}}`)
		writeTestSSE(w, "response.custom_tool_call_input.delta", `{"type":"response.custom_tool_call_input.delta","output_index":0,"item_id":"ct_1","call_id":"call_freeform_1","delta":"*** Begin Patch\n"}`)
		writeTestSSE(w, "response.custom_tool_call_input.done", `{"type":"response.custom_tool_call_input.done","output_index":0,"item_id":"ct_1","call_id":"call_freeform_1","input":"*** Begin Patch\n*** Add File: hello.txt\n+world\n*** End Patch\n"}`)
		writeTestSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"ct_1","type":"custom_tool_call","call_id":"call_freeform_1","name":"apply_patch","input":"*** Begin Patch\n*** Add File: hello.txt\n+world\n*** End Patch\n"}}`)
		writeTestSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"id":"ct_1","type":"custom_tool_call","call_id":"call_freeform_1","name":"apply_patch","input":"*** Begin Patch\n*** Add File: hello.txt\n+world\n*** End Patch\n"}]}}`)
	}))
	defer srv.Close()

	target := domain.ResolvedTarget{
		ProviderID:   llm.NewProviderID(),
		Endpoint:     domain.ResolvedEndpoint{Protocol: llm.ProtocolResponses, BaseURL: srv.URL + "/v1", IsCustomBaseURL: true, DefaultModel: "gpt-5.4"},
		Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		Credential:   spi.NoCredential(),
	}
	exec := NewExecutor(Options{HTTPClient: srv.Client()})
	prevArgs, _ := json.Marshal(map[string]string{"patch": patchText})
	var deltas []llm.ToolCallDeltaEvent
	var outputs []llm.InputItem
	_, err := exec.Stream(t.Context(), target, llm.StreamRequest{
		Model: "gpt-5.4",
		Tools: []llm.ToolDefinition{patchTool},
		Input: []llm.InputItem{
			llm.MessageItem{Role: llm.RoleUser, Text: "edit file"},
			llm.ToolCallItem{CallID: "call_prev", Name: "apply_patch", Arguments: prevArgs},
			llm.ToolResultItem{CallID: "call_prev", Name: "apply_patch", Output: `{"changes":[]}`},
		},
	}, func(ev llm.StreamEvent) error {
		switch v := ev.(type) {
		case llm.ToolCallDeltaEvent:
			deltas = append(deltas, v)
		case llm.OutputItemEvent:
			outputs = append(outputs, v.Item)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	// Check tool wire definition emitted as type=custom with grammar.
	rawTools, _ := captured["tools"].([]any)
	if len(rawTools) != 1 {
		t.Fatalf("expected 1 tool in request, got %+v", captured["tools"])
	}
	toolObj, _ := rawTools[0].(map[string]any)
	if toolObj["type"] != "custom" || toolObj["name"] != "apply_patch" || toolObj["description"] != "FREEFORM apply_patch" {
		t.Fatalf("unexpected custom tool definition: %+v", toolObj)
	}
	if _, hasParams := toolObj["parameters"]; hasParams {
		t.Fatalf("custom tool must not include JSON function parameters: %+v", toolObj)
	}

	// Check input replay emitted custom_tool_call and custom_tool_call_output.
	rawInput, _ := captured["input"].([]any)
	if len(rawInput) != 3 {
		t.Fatalf("expected 3 input items, got %d", len(rawInput))
	}
	prevCall, _ := rawInput[1].(map[string]any)
	prevOut, _ := rawInput[2].(map[string]any)
	if prevCall["type"] != "custom_tool_call" || prevCall["input"] != patchText {
		t.Fatalf("unexpected replayed custom_tool_call: %+v", prevCall)
	}
	if prevOut["type"] != "custom_tool_call_output" || prevOut["call_id"] != "call_prev" {
		t.Fatalf("unexpected replayed custom_tool_call_output: %+v", prevOut)
	}

	// Check streamed delta and decoded ToolCallItem normalized into {"patch": ...}.
	if len(deltas) < 2 || deltas[1].ArgumentsDelta != "*** Begin Patch\n" {
		t.Fatalf("unexpected custom tool deltas: %+v", deltas)
	}
	if len(outputs) != 1 {
		t.Fatalf("expected 1 output item, got %+v", outputs)
	}
	tc, ok := outputs[0].(llm.ToolCallItem)
	if !ok || tc.CallID != "call_freeform_1" || tc.Name != "apply_patch" {
		t.Fatalf("unexpected decoded tool call: %#v", outputs[0])
	}
	parsedPatch, parseErr := domain.ParsePatchArguments(tc.Arguments)
	if parseErr != nil || parsedPatch != patchText {
		t.Fatalf("ParsePatchArguments(%s) = (%q, %v), want %q", tc.Arguments, parsedPatch, parseErr, patchText)
	}

	// 2. DeepSeek Responses falls back to standard function tool.
	dsBody, err := buildResponsesRequest(llm.ProtocolDeepSeekResponses, llm.CapabilitiesFor(llm.DeepSeekResponsesConfig{}), llm.StreamRequest{
		Model:           "deepseek-chat",
		ReasoningEffort: llm.ReasoningEffortHigh,
		Tools:           []llm.ToolDefinition{patchTool},
		Input:           []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatalf("buildResponsesRequest DeepSeek: %v", err)
	}
	rawDS, _ := json.Marshal(dsBody)
	if !strings.Contains(string(rawDS), `"type":"function"`) || strings.Contains(string(rawDS), `"type":"custom"`) {
		t.Fatalf("DeepSeek must use standard function tool fallback, got: %s", rawDS)
	}
}
