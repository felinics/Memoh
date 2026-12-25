package wire_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestToolArgumentCutoff(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		config  llm.ProtocolConfig
		reason  string
		wantErr string
	}{
		{"chat/limit", llm.ChatCompletionsConfig{}, "length", ""},
		{"chat/stop", llm.ChatCompletionsConfig{}, "stop", "invalid_tool_arguments"},
		{"chat/tools", llm.ChatCompletionsConfig{}, "tool_calls", "invalid_tool_arguments"},
		{"chat/error", llm.ChatCompletionsConfig{}, "length", "stream_error"},
		{"messages/limit", llm.MessagesConfig{}, "max_tokens", ""},
		{"messages/stop", llm.MessagesConfig{}, "end_turn", "invalid_tool_arguments"},
		{"messages/tools", llm.MessagesConfig{}, "tool_use", "invalid_tool_arguments"},
		{"messages/error", llm.MessagesConfig{}, "max_tokens", "stream_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := newResponsesTestTarget(tc.config, "https://provider.invalid")
			client := &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
				return cutoffResponse(tc.config.Protocol(), tc.reason, tc.wantErr == "stream_error"), nil
			})}
			exec := wire.NewExecutor(wire.Options{HTTPClient: client})
			var completed []llm.FinishReason
			var usage llm.Usage
			var text string
			res, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, func(ev llm.StreamEvent) error {
				switch e := ev.(type) {
				case llm.OutputItemEvent:
					text += mustItem[llm.MessageItem](t, e.Item).Text
				case llm.UsageEvent:
					usage = e.Usage
				case llm.CompletedEvent:
					completed = append(completed, e.FinishReason)
				}
				return nil
			})
			if tc.wantErr != "" {
				if !isProtocolCode(err, tc.wantErr, false) || !llm.IsOutcomeUncertain(err) || len(completed) != 0 {
					t.Fatalf("got err=%v completed=%v, want %s without completion", err, completed, tc.wantErr)
				}
				return
			}
			if err != nil || text != "partial" || res.FinishReason != llm.FinishReasonMaxTokens ||
				len(completed) != 1 || completed[0] != llm.FinishReasonMaxTokens {
				t.Fatalf("expected partial text and max_tokens, got text=%q res=%+v completed=%v err=%v", text, res, completed, err)
			}
			for _, u := range []llm.Usage{usage, res.Usage} {
				if u.InputTokens == nil || *u.InputTokens != 7 || u.OutputTokens == nil || *u.OutputTokens != 11 {
					t.Fatalf("expected final usage, got %+v", u)
				}
			}
		})
	}
}

func cutoffResponse(protocol llm.Protocol, reason string, streamError bool) *http.Response {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "text/event-stream")
	if protocol == llm.ProtocolChatCompletions {
		writeSSE(w, "", `{"choices":[{"delta":{"content":"partial","tool_calls":[{"index":0,"id":"c1","function":{"name":"lookup","arguments":"{\"q\":"}}]}}]}`)
		writeSSE(w, "", `{"choices":[{"delta":{},"finish_reason":"`+reason+`"}]}`)
		writeSSE(w, "", `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":11}}`)
	} else {
		writeSSE(w, "message_start", `{"message":{"usage":{"input_tokens":7}}}`)
		writeSSE(w, "content_block_start", `{"index":0,"content_block":{"type":"text","text":"partial"}}`)
		writeSSE(w, "content_block_stop", `{"index":0}`)
		writeSSE(w, "content_block_start", `{"index":1,"content_block":{"type":"tool_use","id":"c1","name":"lookup","input":{}}}`)
		writeSSE(w, "content_block_delta", `{"index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`)
		writeSSE(w, "content_block_stop", `{"index":1}`)
		writeSSE(w, "message_delta", `{"delta":{"stop_reason":"`+reason+`"},"usage":{"output_tokens":11}}`)
	}
	switch {
	case streamError:
		writeSSE(w, "error", `{"type":"error","error":{"code":"stream_error","message":"failed"}}`)
	case protocol == llm.ProtocolChatCompletions:
		writeSSE(w, "", `[DONE]`)
	default:
		writeSSE(w, "message_stop", `{}`)
	}
	return w.Result()
}
