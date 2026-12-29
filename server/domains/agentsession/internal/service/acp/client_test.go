package acp_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/acp"
)

type fakeACPSession struct {
	inCh    chan string
	outCh   chan string
	closed  chan struct{}
	closeMu sync.Once
}

func newFakeACPSession(handler func(req map[string]any, emit func(any))) *fakeACPSession {
	f := &fakeACPSession{
		inCh:   make(chan string, 32),
		outCh:  make(chan string, 32),
		closed: make(chan struct{}),
	}
	emit := func(v any) {
		raw, _ := json.Marshal(v)
		select {
		case f.outCh <- string(raw):
		case <-f.closed:
		}
	}
	go func() {
		for {
			select {
			case line := <-f.inCh:
				var obj map[string]any
				if json.Unmarshal([]byte(line), &obj) == nil {
					handler(obj, emit)
				}
			case <-f.closed:
				return
			}
		}
	}()
	return f
}

func (f *fakeACPSession) SendLine(ctx context.Context, line string) error {
	select {
	case f.inCh <- line:
		return nil
	case <-f.closed:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeACPSession) RecvLine(ctx context.Context) (string, error) {
	select {
	case line := <-f.outCh:
		return line, nil
	case <-f.closed:
		return "", io.EOF
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (f *fakeACPSession) Close(_ context.Context) error {
	f.closeMu.Do(func() { close(f.closed) })
	return nil
}

func TestACPClientProbeResumeAndPromptStreaming(t *testing.T) {
	t.Parallel()
	permApproved := make(chan struct{}, 1)
	sess := newFakeACPSession(func(req map[string]any, emit func(any)) {
		method, _ := req["method"].(string)
		id := req["id"]
		switch method {
		case "initialize":
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentCapabilities": map[string]any{
						"loadSession": true,
						"sessionCapabilities": map[string]any{
							"resume":       true,
							"systemPrompt": map[string]any{"modes": []string{"append"}},
						},
					},
				},
			})
		case "session/new":
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"sessionId": "ext_sess_1",
					"configOptions": []map[string]any{
						{
							"id":           "model",
							"name":         "Model",
							"category":     "model",
							"currentValue": "claude-sonnet-4-5",
							"options": []map[string]any{
								{"value": "claude-sonnet-4-5", "name": "Claude Sonnet 4.5"},
								{"value": "claude-opus-4-1", "name": "Claude Opus 4.1"},
							},
						},
					},
				},
			})
		case "session/resume":
			// Simulate fallback to session/load.
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
		case "session/load":
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"sessionId": "ext_sess_1"},
			})
		case "session/set_config_option":
			emit(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
		case "session/prompt":
			// Emit reverse permission request, thought chunk, tool call, message chunks, and final result.
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      "perm_1",
				"method":  "session/request_permission",
				"params": map[string]any{
					"options": []map[string]any{{"optionId": "allow_always"}},
				},
			})
			emit(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "ext_sess_1",
					"update": map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"content":       map[string]any{"type": "text", "text": "thinking..."},
					},
				},
			})
			emit(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "ext_sess_1",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "Hello from ACP!"},
					},
				},
			})
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"stopReason": "end_turn",
					"usage":      map[string]any{"inputTokens": 42, "outputTokens": 12, "totalTokens": 54},
				},
			})
		case "session/close":
			emit(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
		default:
			if id == "perm_1" {
				select {
				case permApproved <- struct{}{}:
				default:
				}
			}
		}
	})

	cli := acp.NewClient(t.Context(), sess)
	defer func() { _ = cli.Close(t.Context()) }()

	opened, err := cli.NewSession(t.Context(), ".", "Be concise.")
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if opened.ExternalSessionID != "ext_sess_1" || len(opened.ConfigOptions) != 1 || !opened.SystemPromptApplied {
		t.Fatalf("unexpected open result: %+v", opened)
	}

	resumed, err := cli.ResumeSession(t.Context(), "ext_sess_1", ".", "")
	if err != nil || resumed.ExternalSessionID != "ext_sess_1" {
		t.Fatalf("ResumeSession fallback to load failed: (%+v, %v)", resumed, err)
	}

	var thoughts, texts strings.Builder
	cli.SetUpdateHandler(func(u acp.SessionUpdate) error {
		switch u.UpdateType {
		case "agent_thought_chunk":
			thoughts.WriteString(acp.ExtractUpdateText(u.Raw))
		case "agent_message_chunk":
			texts.WriteString(acp.ExtractUpdateText(u.Raw))
		}
		return nil
	})

	res, err := cli.Prompt(t.Context(), "ext_sess_1", []acp.PromptPart{{Type: "text", Text: "hi"}})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if res.StopReason != "end_turn" || res.Usage.TotalTokens == nil || *res.Usage.TotalTokens != 54 {
		t.Fatalf("unexpected prompt result: %+v", res)
	}
	if thoughts.String() != "thinking..." || texts.String() != "Hello from ACP!" {
		t.Fatalf("unexpected streamed chunks: thoughts=%q texts=%q", thoughts.String(), texts.String())
	}
	select {
	case <-permApproved:
	case <-time.After(2 * time.Second):
		t.Fatal("expected reverse permission request to be answered")
	}
}

func TestACPClientCooperativeCancelAndTimeoutPoisoning(t *testing.T) {
	t.Parallel()

	t.Run("waits_for_cancelled_ack", func(t *testing.T) {
		t.Parallel()
		var promptID atomic.Value
		cancelSeen := make(chan struct{}, 1)
		sess := newFakeACPSession(func(req map[string]any, emit func(any)) {
			switch req["method"] {
			case "session/prompt":
				promptID.Store(req["id"])
			case "session/cancel":
				select {
				case cancelSeen <- struct{}{}:
				default:
				}
				emit(map[string]any{
					"jsonrpc": "2.0",
					"id":      promptID.Load(),
					"result":  map[string]any{"stopReason": "cancelled"},
				})
			}
		})
		cli := acp.NewClient(t.Context(), sess)
		defer func() { _ = cli.Close(t.Context()) }()
		cli.SetCancelAckTimeout(2 * time.Second)

		promptCtx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		res, err := cli.Prompt(promptCtx, "ext_1", []acp.PromptPart{{Type: "text", Text: "work"}})
		if !errors.Is(err, context.Canceled) || errors.Is(err, acp.ErrCancelTimeout) || res.StopReason != "cancelled" {
			t.Fatalf("Prompt cancel = (%+v, %v), want cancelled ack without timeout", res, err)
		}
		select {
		case <-cancelSeen:
		default:
			t.Fatal("expected session/cancel notification to be sent")
		}
	})

	t.Run("closes_poisoned_bridge_on_cancel_timeout", func(t *testing.T) {
		t.Parallel()
		sess := newFakeACPSession(func(req map[string]any, _ func(any)) {
			// Ignore session/prompt and session/cancel to trigger bounded timeout.
			_ = req
		})
		cli := acp.NewClient(t.Context(), sess)
		cli.SetCancelAckTimeout(80 * time.Millisecond)

		promptCtx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
		_, err := cli.Prompt(promptCtx, "ext_1", []acp.PromptPart{{Type: "text", Text: "hang"}})
		if !errors.Is(err, context.Canceled) || !errors.Is(err, acp.ErrCancelTimeout) {
			t.Fatalf("Prompt timeout cancel err = %v, want Canceled + ErrCancelTimeout", err)
		}
		select {
		case <-sess.closed:
		case <-time.After(time.Second):
			t.Fatal("expected poisoned ACP bridge to be closed after cancel timeout")
		}
	})
}

func TestACPClientCompactCapabilityAndEmptyStopReason(t *testing.T) {
	t.Parallel()
	sess := newFakeACPSession(func(req map[string]any, emit func(any)) {
		id := req["id"]
		switch req["method"] {
		case "initialize":
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"protocolVersion": 1},
			})
		case "session/new":
			emit(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "ext_2",
					"update": map[string]any{
						"sessionUpdate":     "available_commands_update",
						"availableCommands": []map[string]any{{"name": "/compact"}},
					},
				},
			})
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"sessionId": "ext_2"},
			})
		case "session/prompt":
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{},
			})
		}
	})
	cli := acp.NewClient(t.Context(), sess)
	defer func() { _ = cli.Close(t.Context()) }()
	if _, err := cli.NewSession(t.Context(), ".", ""); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if !cli.SupportsCompact() {
		t.Fatal("expected SupportsCompact() == true after available_commands_update")
	}
	res, err := cli.Prompt(t.Context(), "ext_2", []acp.PromptPart{{Type: "text", Text: "hi"}})
	if err != nil || res.StopReason != "" {
		t.Fatalf("Prompt with missing stopReason = (%+v, %v), want empty StopReason", res, err)
	}
}

func TestProbeDetailedCapturesCapabilitiesAndOptionTypes(t *testing.T) {
	t.Parallel()
	sess := newFakeACPSession(func(req map[string]any, emit func(any)) {
		id := req["id"]
		switch req["method"] {
		case "initialize":
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentCapabilities": map[string]any{
						"loadSession": true,
						"sessionCapabilities": map[string]any{
							"resume":       true,
							"systemPrompt": map[string]any{"modes": []any{"append"}},
						},
					},
				},
			})
		case "session/new":
			emit(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"sessionId":         "ext_probe_1",
					"availableCommands": []any{map[string]any{"name": "/compact"}, map[string]any{"name": "/help"}},
					"configOptions": []any{
						map[string]any{
							"id":           "model",
							"name":         "Model",
							"category":     "model",
							"currentValue": "claude-sonnet-4-5",
							"options": []any{
								map[string]any{"value": "claude-sonnet-4-5", "name": "Claude Sonnet 4.5"},
							},
						},
						map[string]any{
							"id":           "thought_level",
							"name":         "Thinking",
							"category":     "reasoning",
							"type":         "select",
							"currentValue": "medium",
							"options": []any{
								map[string]any{"value": "low", "name": "Low"},
								map[string]any{"value": "medium", "name": "Medium"},
								map[string]any{"value": "high", "name": "High"},
							},
						},
					},
				},
			})
		case "session/close":
			emit(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
		}
	})
	details, err := acp.ProbeDetailed(t.Context(), sess, ".")
	if err != nil {
		t.Fatalf("ProbeDetailed: %v", err)
	}
	if details.Capabilities.ProtocolVersion != 1 ||
		!details.Capabilities.SupportsLoadSession ||
		!details.Capabilities.SupportsResumeSession ||
		!details.Capabilities.SupportsSystemPromptAppend ||
		!details.Capabilities.SupportsCompact {
		t.Fatalf("unexpected capabilities: %+v", details.Capabilities)
	}
	if len(details.Capabilities.AvailableCommands) != 2 {
		t.Fatalf("available commands = %v, want 2 entries", details.Capabilities.AvailableCommands)
	}
	if len(details.Options) != 2 || details.Options[0].Type != "select" || details.Options[1].ID != "thought_level" || len(details.Options[1].Choices) != 3 {
		t.Fatalf("unexpected probed options: %+v", details.Options)
	}
}
