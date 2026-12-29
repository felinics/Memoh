package wire

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
)

type idleTransport struct{ body *blockingReadCloser }

func (tr idleTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       tr.body,
	}, nil
}

func idleStream(t *testing.T, timeout time.Duration, body *blockingReadCloser, cfg llm.ProtocolConfig, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
	t.Helper()
	exec := NewExecutor(Options{HTTPClient: &http.Client{Transport: idleTransport{body}}, StreamIdleTimeout: timeout})
	target := domain.ResolvedTarget{
		Endpoint:     domain.ResolvedEndpoint{Protocol: cfg.Protocol(), BaseURL: "https://provider.invalid", DefaultModel: "test-model"},
		Capabilities: llm.CapabilitiesFor(cfg),
		Credential:   spi.NoCredential(),
	}
	var req llm.StreamRequest
	if cfg.Protocol() == llm.ProtocolDeepSeekResponses {
		req.ReasoningEffort = llm.ReasoningEffortHigh
	}
	return exec.Stream(t.Context(), target, req, onEvent)
}

func TestSSEPartitionAndTerminalInvariance(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		read := func(chunks ...string) (llm.StreamResult, []llm.StreamEvent) {
			body := newBlockingReadCloser()
			for _, chunk := range chunks {
				body.chunks <- []byte(chunk)
			}
			var events []llm.StreamEvent
			res, err := idleStream(t, time.Second, body, llm.ChatCompletionsConfig{}, func(ev llm.StreamEvent) error {
				events = append(events, ev)
				return nil
			})
			if err != nil || res.FinishReason == "" {
				t.Fatalf("incomplete stream: %+v, %v", res, err)
			}
			return res, events
		}
		const stream = `data: {"choices":[{"delta":{"content":"x"}}]}` + "\n\ndata: [DONE]\n\n"
		want, events := read(stream)
		for i := 1; i < len(stream); i++ {
			got, split := read(stream[:i], stream[i:]+stream)
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(split, events) {
				t.Fatalf("split at byte %d: (%+v, %+v), want (%+v, %+v)", i, got, split, want, events)
			}
		}
	})
}

func TestSSEIdleTimeoutWithoutProgress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, chunk string }{
		{"comment", ": keep-alive\n\n"},
		{"partial event", "data: {"},
		{"empty data", "data:  \n\n"},
		{"ping event", "event: ping\ndata: {}\n\n"},
		{"ping payload", "data: {\"type\":\"ping\"}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				body := newBlockingReadCloser()
				const timeout = 2 * time.Second
				start := time.Now()
				for _, delay := range []time.Duration{750 * time.Millisecond, 1500 * time.Millisecond} {
					time.AfterFunc(delay, func() { body.chunks <- []byte(tc.chunk) })
				}
				res, err := idleStream(t, timeout, body, llm.MessagesConfig{}, nil)
				if res.TTFT != 0 {
					t.Error("keepalive counted as first event")
				}
				pe, ok := errors.AsType[*llm.ProtocolError](err)
				if !ok || pe.Code != codeStreamIdleTimeout || !pe.Retryable || !pe.OutcomeUncertain || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected uncertain retryable idle timeout, got %v", err)
				}
				if elapsed := time.Since(start); elapsed != timeout {
					t.Fatalf("timed out after %v, want %v", elapsed, timeout)
				}
			})
		})
	}
}

func TestSSEIdleTimeoutResetsOnProgressAndExcludesConsumer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		body := newBlockingReadCloser()
		for i, data := range []string{
			`{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_stop"}`,
		} {
			delay := time.Duration(i+1) * 1500 * time.Millisecond
			if i >= 2 {
				delay += 3 * time.Second
			}
			time.AfterFunc(delay, func() { body.chunks <- []byte("data: " + data + "\n\n") })
		}
		var events int
		res, err := idleStream(t, 2*time.Second, body, llm.MessagesConfig{}, func(ev llm.StreamEvent) error {
			events++
			if _, ok := ev.(llm.TextDeltaEvent); ok {
				time.Sleep(3 * time.Second)
			}
			return nil
		})
		if err != nil || events != 3 || res.TTFT != 1500*time.Millisecond || res.Elapsed != 9*time.Second {
			t.Fatalf("result=%+v err=%v events=%d", res, err, events)
		}
	})
}

func TestSSEIdleTimeoutKeepsRemainingBudgetAcrossPing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		body := newBlockingReadCloser()
		start := time.Now()
		time.AfterFunc(time.Second, func() { body.chunks <- []byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n") })
		time.AfterFunc(2*time.Second, func() {
			body.chunks <- []byte("event: ping\ndata: {\"choices\":[{\"delta\":{\"content\":\"y\"}}]}\n\n")
		})
		res, err := idleStream(t, 2*time.Second, body, llm.ChatCompletionsConfig{}, func(ev llm.StreamEvent) error {
			if ev == (llm.TextDeltaEvent{OutputIndex: 1, Text: "y"}) {
				time.Sleep(3 * time.Second)
			}
			return nil
		})
		// One second to first progress, two seconds of reads, three seconds in the handler.
		if elapsed := time.Since(start); elapsed != 6*time.Second || res.TTFT != time.Second || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v after %v, want idle timeout after 6s", err, elapsed)
		}
	})
}

func TestSSEIdleTimeoutRequiresInteractionStatusChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		initial    string
		progressAt time.Duration
	}{
		{"in_progress", 0},
		{"queued", 20 * time.Second},
	} {
		t.Run(tc.initial, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				body := newBlockingReadCloser()
				start := time.Now()
				body.chunks <- []byte(`data: {"event_type":"interaction.created","interaction":{"status":"` + tc.initial + `"}}` + "\n\n")
				const update = `data: {"event_type":"interaction.status_update","status":"in_progress"}`
				for i, frame := range []string{
					update, update,
					"event: interaction.status_update\ndata: {}",
					`data: {"event_type":"interaction.status_update","interaction":{"status":" IN_PROGRESS "}}`,
					": keep-alive\n\nevent: interaction.status_update\ndata: null",
				} {
					time.AfterFunc(time.Duration(i+1)*20*time.Second, func() { body.chunks <- []byte(frame + "\n\n") })
				}
				res, err := idleStream(t, defaultStreamIdleTimeout, body, llm.GeminiInteractionsConfig{}, nil)
				want := tc.progressAt + defaultStreamIdleTimeout
				if elapsed := time.Since(start); elapsed != want || res.TTFT != 0 || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("got %v after %v, want idle timeout after %v", err, elapsed, want)
				}
			})
		})
	}
}

func TestSSEIdleTimeoutOnRepeatedInteractionCreation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		body := newBlockingReadCloser()
		start := time.Now()
		const frame = `data: {"event_type":"interaction.created","interaction":{"id":"int_42"}}` + "\n\n"
		for i := 1; i <= 3; i++ {
			time.AfterFunc(time.Duration(i)*30*time.Second, func() { body.chunks <- []byte(frame) })
		}
		res, err := idleStream(t, defaultStreamIdleTimeout, body, llm.GeminiInteractionsConfig{}, nil)
		if !errors.Is(err, context.DeadlineExceeded) || res.TTFT != 30*time.Second || time.Since(start) != res.TTFT+defaultStreamIdleTimeout {
			t.Fatalf("repeated creation: first=%v, elapsed=%v, err=%v", res.TTFT, time.Since(start), err)
		}
	})
}

func TestSSEIdleTimeoutIgnoresEmptyProtocolEvents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		config  llm.ProtocolConfig
		initial string
		empty   string
	}{
		{"gemini ping", llm.GeminiInteractionsConfig{}, `{"event_type":"interaction.created","interaction":{"id":"int_42"}}`, `{"event_type":"ping"}`},
		{"gemini text", llm.GeminiInteractionsConfig{}, `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`, `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":""}}`},
		{"chat", llm.ChatCompletionsConfig{}, `{"choices":[{"delta":{"content":"a"}}]}`, `{"choices":[{"delta":{}}]}`},
		{"responses status", llm.ResponsesConfig{}, `{"type":"response.in_progress"}`, `{"type":"response.in_progress"}`},
		{"responses text", llm.ResponsesConfig{}, `{"type":"response.output_text.delta","delta":"a"}`, `{"type":"response.output_text.delta","delta":""}`},
		{"deepseek reasoning", llm.DeepSeekResponsesConfig{}, `{"type":"response.reasoning_text.delta","delta":"a"}`, `{"type":"response.reasoning_text.delta","delta":""}`},
		{"messages text", llm.MessagesConfig{}, `{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				body := newBlockingReadCloser()
				const timeout = 2 * time.Second
				start := time.Now()
				for i, data := range []string{tc.initial, tc.empty, tc.empty} {
					time.AfterFunc(time.Duration(i+1)*750*time.Millisecond, func() { body.chunks <- []byte("data: " + data + "\n\n") })
				}
				res, err := idleStream(t, timeout, body, tc.config, nil)
				if !errors.Is(err, context.DeadlineExceeded) || res.TTFT != 750*time.Millisecond || time.Since(start) != res.TTFT+timeout {
					t.Fatalf("first=%v elapsed=%v err=%v", res.TTFT, time.Since(start), err)
				}
			})
		})
	}
}
