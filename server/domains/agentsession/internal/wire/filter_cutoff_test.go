package wire_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestFilteredToolArguments(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		config llm.ProtocolConfig
		reason string
	}{
		{llm.ChatCompletionsConfig{}, "content_filter"},
		{llm.MessagesConfig{}, "refusal"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			target := newResponsesTestTarget(tc.config, "https://provider.invalid")
			client := &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
				return cutoffResponse(tc.config.Protocol(), tc.reason, false), nil
			})}
			exec := wire.NewExecutor(wire.Options{HTTPClient: client})
			var usage llm.Usage
			var completed []llm.FinishReason
			res, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, func(ev llm.StreamEvent) error {
				switch e := ev.(type) {
				case llm.OutputItemEvent:
					if _, ok := e.Item.(llm.ToolCallItem); ok {
						t.Fatal("filtered tool call was delivered")
					}
				case llm.UsageEvent:
					usage = e.Usage
				case llm.CompletedEvent:
					completed = append(completed, e.FinishReason)
				}
				return nil
			})
			if err != nil || res.FinishReason != llm.FinishReasonContentFilter ||
				len(completed) != 1 || completed[0] != llm.FinishReasonContentFilter {
				t.Fatalf("expected content_filter, got res=%+v completed=%v err=%v", res, completed, err)
			}
			for _, u := range []llm.Usage{usage, res.Usage} {
				if u.InputTokens == nil || *u.InputTokens != 7 || u.OutputTokens == nil || *u.OutputTokens != 11 {
					t.Fatalf("expected final usage, got %+v", u)
				}
			}
		})
	}
}

func TestChatToolHeaderCutoff(t *testing.T) {
	t.Parallel()

	target := newResponsesTestTarget(llm.ChatCompletionsConfig{}, "https://provider.invalid")
	for _, tc := range []struct {
		reason string
		want   llm.FinishReason
	}{
		{"length", llm.FinishReasonMaxTokens},
		{"content_filter", llm.FinishReasonContentFilter},
		{"refusal", llm.FinishReasonContentFilter},
		{"stop", ""},
		{"tool_calls", ""},
	} {
		for missing, call := range map[string]string{
			"id":   `{"index":0,"function":{"name":"lookup","arguments":"{}"}}`,
			"name": `{"index":0,"id":"c1","function":{"arguments":"{}"}}`,
		} {
			t.Run(tc.reason+"/missing_"+missing, func(t *testing.T) {
				client := &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					w.Header().Set("Content-Type", "text/event-stream")
					writeSSE(w, "", `{"choices":[{"delta":{"tool_calls":[`+call+`]}}]}`)
					writeSSE(w, "", `{"choices":[{"delta":{},"finish_reason":"`+tc.reason+`"}]}`)
					writeSSE(w, "", `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":11}}`)
					writeSSE(w, "", `[DONE]`)
					return w.Result(), nil
				})}
				exec := wire.NewExecutor(wire.Options{HTTPClient: client})
				var usage llm.Usage
				var completed []llm.FinishReason
				res, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, func(ev llm.StreamEvent) error {
					switch e := ev.(type) {
					case llm.OutputItemEvent:
						t.Fatalf("unexpected output item: %T", e.Item)
					case llm.UsageEvent:
						usage = e.Usage
					case llm.CompletedEvent:
						completed = append(completed, e.FinishReason)
					}
					return nil
				})
				if tc.want == "" {
					if !isProtocolCode(err, "invalid_tool_call", false) || len(completed) != 0 {
						t.Fatalf("expected invalid_tool_call without completion, got err=%v completed=%v", err, completed)
					}
					return
				}
				if err != nil || res.FinishReason != tc.want || len(completed) != 1 || completed[0] != tc.want {
					t.Fatalf("expected %s, got res=%+v completed=%v err=%v", tc.want, res, completed, err)
				}
				for _, u := range []llm.Usage{usage, res.Usage} {
					if u.InputTokens == nil || *u.InputTokens != 7 || u.OutputTokens == nil || *u.OutputTokens != 11 {
						t.Fatalf("expected final usage, got %+v", u)
					}
				}
			})
		}
	}
}

func TestChatRefusalConflictsWithNormalToolCompletion(t *testing.T) {
	t.Parallel()

	target := newResponsesTestTarget(llm.ChatCompletionsConfig{}, "https://provider.invalid")
	for _, reason := range []string{"stop", "tool_calls"} {
		client := &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, "", `{"choices":[{"delta":{"refusal":"declined","tool_calls":[{"index":0,"id":"c1","function":{"name":"lookup","arguments":"{}"}}]}}]}`)
			writeSSE(w, "", `{"choices":[{"delta":{},"finish_reason":"`+reason+`"}]}`)
			writeSSE(w, "", `[DONE]`)
			return w.Result(), nil
		})}
		exec := wire.NewExecutor(wire.Options{HTTPClient: client})
		if _, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, nil); !isProtocolCode(err, "protocol_violation", false) {
			t.Fatalf("%s with refusal and a tool call: got %v, want protocol_violation", reason, err)
		}
	}
}
