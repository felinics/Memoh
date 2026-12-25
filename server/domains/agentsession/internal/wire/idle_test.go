package wire

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tmaxmax/go-sse"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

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
				exec := Executor{streamIdleTimeout: 2 * time.Second}
				start := time.Now()
				for _, delay := range []time.Duration{750 * time.Millisecond, 1500 * time.Millisecond} {
					time.AfterFunc(delay, func() { body.chunks <- []byte(tc.chunk) })
				}
				err := exec.readSSEStream(t.Context(), llm.ProtocolMessages, body, start, nil, func(time.Duration) {
					t.Error("keepalive counted as first event")
				}, func(sse.Event) error { return nil })
				pe, ok := errors.AsType[*llm.ProtocolError](err)
				if !ok || pe.Code != codeStreamIdleTimeout || !pe.Retryable || !pe.OutcomeUncertain || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected uncertain retryable idle timeout, got %v", err)
				}
				if elapsed := time.Since(start); elapsed != exec.streamIdleTimeout {
					t.Fatalf("timed out after %v, want %v", elapsed, exec.streamIdleTimeout)
				}
			})
		})
	}
}

func TestSSEIdleTimeoutResetsOnProgressAndExcludesConsumer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		body := newBlockingReadCloser()
		exec := Executor{streamIdleTimeout: 2 * time.Second}
		send := func(data string) {
			time.AfterFunc(1500*time.Millisecond, func() { body.chunks <- []byte("data: " + data + "\n\n") })
		}
		send(`{"type":"message_start"}`)
		var events, first int
		err := exec.readSSEStream(t.Context(), llm.ProtocolMessages, body, time.Now(), nil, func(time.Duration) {
			first++
		}, func(ev sse.Event) error {
			events++
			if ev.Data == sseDoneToken {
				return errStreamDone
			}
			time.Sleep(3 * time.Second)
			if events == 1 {
				send(`{"type":"message_delta"}`)
			} else {
				send(sseDoneToken)
			}
			return nil
		})
		if err != nil || events != 3 || first != 1 {
			t.Fatalf("got err=%v, events=%d, first callbacks=%d; want nil, 3, 1", err, events, first)
		}
	})
}

func TestSSEIdleTimeoutKeepsRemainingBudgetAcrossPing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		body := newBlockingReadCloser()
		exec := Executor{streamIdleTimeout: 2 * time.Second}
		start := time.Now()
		time.AfterFunc(time.Second, func() { body.chunks <- []byte("data: {\"type\":\"message_start\"}\n\n") })
		time.AfterFunc(2*time.Second, func() { body.chunks <- []byte("event: ping\ndata: {}\n\n") })
		err := exec.readSSEStream(t.Context(), llm.ProtocolMessages, body, start, nil, nil, func(ev sse.Event) error {
			if ev.Type == "ping" {
				time.Sleep(3 * time.Second)
			}
			return nil
		})
		// One second to first progress, two seconds of reads, three seconds in the handler.
		if elapsed := time.Since(start); elapsed != 6*time.Second || !errors.Is(err, context.DeadlineExceeded) {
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
				exec := Executor{streamIdleTimeout: defaultStreamIdleTimeout}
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
				err := exec.readSSEStream(t.Context(), llm.ProtocolGeminiInteractions, body, start, nil, nil, func(sse.Event) error { return nil })
				want := tc.progressAt + exec.streamIdleTimeout
				if elapsed := time.Since(start); elapsed != want || !errors.Is(err, context.DeadlineExceeded) {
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
		exec := Executor{streamIdleTimeout: defaultStreamIdleTimeout}
		start := time.Now()
		const frame = `data: {"event_type":"interaction.created","interaction":{"id":"int_42"}}` + "\n\n"
		for i := 1; i <= 3; i++ {
			time.AfterFunc(time.Duration(i)*30*time.Second, func() { body.chunks <- []byte(frame) })
		}
		var state geminiInteractionsState
		var first time.Duration
		err := exec.readSSEStream(t.Context(), llm.ProtocolGeminiInteractions, body, start, nil, func(d time.Duration) {
			first = d
		}, func(ev sse.Event) error { return state.handleEvent(ev, func(llm.StreamEvent) error { return nil }) })
		if !errors.Is(err, context.DeadlineExceeded) || first != 30*time.Second || time.Since(start) != first+exec.streamIdleTimeout {
			t.Fatalf("repeated creation: first=%v, elapsed=%v, err=%v", first, time.Since(start), err)
		}
	})
}

func TestSSEIdleTimeoutIgnoresEmptyProtocolEvents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		protocol llm.Protocol
		initial  string
		empty    string
	}{
		{"gemini ping", llm.ProtocolGeminiInteractions, `{"event_type":"interaction.created","interaction":{"id":"int_42"}}`, `{"event_type":"ping"}`},
		{"gemini text", llm.ProtocolGeminiInteractions, `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`, `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":""}}`},
		{"chat", llm.ProtocolChatCompletions, `{"choices":[{"delta":{"content":"a"}}]}`, `{"choices":[{"delta":{}}]}`},
		{"responses status", llm.ProtocolResponses, `{"type":"response.in_progress"}`, `{"type":"response.in_progress"}`},
		{"responses text", llm.ProtocolResponses, `{"type":"response.output_text.delta","delta":"a"}`, `{"type":"response.output_text.delta","delta":""}`},
		{"deepseek reasoning", llm.ProtocolDeepSeekResponses, `{"type":"response.reasoning_text.delta","delta":"a"}`, `{"type":"response.reasoning_text.delta","delta":""}`},
		{"messages text", llm.ProtocolMessages, `{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				body := newBlockingReadCloser()
				exec := Executor{streamIdleTimeout: 2 * time.Second}
				start := time.Now()
				for i, data := range []string{tc.initial, tc.empty, tc.empty} {
					time.AfterFunc(time.Duration(i+1)*750*time.Millisecond, func() { body.chunks <- []byte("data: " + data + "\n\n") })
				}
				var first time.Duration
				err := exec.readSSEStream(t.Context(), tc.protocol, body, start, nil, func(d time.Duration) { first = d }, func(sse.Event) error { return nil })
				if !errors.Is(err, context.DeadlineExceeded) || first != 750*time.Millisecond || time.Since(start) != first+exec.streamIdleTimeout {
					t.Fatalf("first=%v elapsed=%v err=%v", first, time.Since(start), err)
				}
			})
		})
	}
}
