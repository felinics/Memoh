package application

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/felinics/memoh/internal/agent/event"
	"github.com/felinics/memoh/internal/agent/runtime/external"
	"github.com/felinics/memoh/internal/apperror"
)

func TestCodexAutoCompactionTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		messages := &recordingMessageService{}
		service := newACPLifecycleService(t, &recordingACPPrompter{}, messages, &recordingContextLifecycleStore{})
		driver := noticeTestDriver{kind: "codex", prompt: func(ctx context.Context, input external.PromptInput) (external.PromptResult, error) {
			input.Sink.EmitStreamEvent(event.StreamEvent{Type: event.RuntimeStatus, Code: "compacting"})
			input.Sink.EmitStreamEvent(event.StreamEvent{Type: event.Progress, ProgressStatus: event.ProgressRuntimeActivity})
			time.Sleep(6 * time.Minute)
			synctest.Wait()
			if ctx.Err() != nil {
				t.Fatalf("compaction interrupted by model idle timeout: %v", context.Cause(ctx))
			}
			// New activity during a retry must not renew the absolute bound.
			input.Sink.EmitStreamEvent(event.StreamEvent{Type: event.Progress, ProgressStatus: event.ProgressRuntimeActivity})
			time.Sleep(9 * time.Minute)
			synctest.Wait()
			if got := apperror.CodeOf(context.Cause(ctx)); got != "agent.compaction_timeout" {
				t.Fatalf("compaction timeout = %q", got)
			}
			// Codex reports an interrupted partial turn without a driver error.
			return external.PromptResult{AgentTurnID: "turn"}, nil
		}}
		events := make(chan WSStreamEvent, 32)
		outcome, err := service.streamRuntimeWS(t.Context(), driver, ChatRequest{
			BotID: lifecycleTestBotID, ThreadID: lifecycleTestSessionID, RunID: lifecycleTestRunID, Query: "test",
		}, events, make(chan struct{}), true)
		if err != nil {
			t.Fatal(err)
		}
		const want = "agent.compaction_timeout"
		var failure, terminal string
		for _, ev := range drainAgentEvents(t, events) {
			if ev.Type == event.Error {
				failure = ev.Code
			}
			if ev.IsTerminal() {
				terminal = ev.Code
			}
		}
		if failure != want || terminal != want || outcome.ErrorCode() != want {
			t.Fatalf("failure = %q, terminal = %q, outcome = %q", failure, terminal, outcome.ErrorCode())
		}
		if len(messages.persisted) == 0 || messages.persisted[len(messages.persisted)-1].Metadata["error_code"] != want {
			t.Fatal("missing compaction failure in history")
		}
	})
}
