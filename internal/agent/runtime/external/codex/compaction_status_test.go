package codex

import (
	"testing"

	"github.com/felinics/memoh/internal/agent/event"
	"github.com/felinics/memoh/internal/agent/runtime/external"
)

func TestAutoCompactionStatus(t *testing.T) {
	turn, sink := newReplayTurn(t, external.PromptInput{})
	turn.setTurnID("current")
	const item = `{"threadId":"thread","turnId":"current","item":{"type":"contextCompaction","id":"c1"}}`
	const stale = `{"threadId":"thread","turnId":"old","item":{"type":"contextCompaction","id":"c1"}}`
	notify(t, turn, "item/started", stale)
	notify(t, turn, "item/started", item)
	notify(t, turn, "item/started", item)
	notify(t, turn, "error", `{"threadId":"thread","turnId":"current","willRetry":true,"error":{"message":"Reconnecting..."}}`)
	notify(t, turn, "item/completed", stale)
	notify(t, turn, "item/completed", item)
	notify(t, turn, "thread/compacted", `{"threadId":"thread","turnId":"current"}`)
	notify(t, turn, "item/completed", item)
	if output := finishReplay(turn); len(output) != 0 {
		t.Fatalf("transient compaction entered the transcript: %#v", output)
	}
	if len(sink.events) != 2 || sink.events[0].Type != event.RuntimeStatus || sink.events[0].Code != "compacting" ||
		sink.events[1].Type != event.RuntimeStatus || sink.events[1].Code != "" {
		t.Fatalf("want one compacting status followed by a clear, got %#v", sink.events)
	}
}

func TestAutoCompactionClearsOnTurnFailure(t *testing.T) {
	turn, sink := newReplayTurn(t, external.PromptInput{})
	turn.setTurnID("turn")
	notify(t, turn, "item/started", `{"threadId":"thread","turnId":"turn","item":{"type":"contextCompaction","id":"c2"}}`)
	notify(t, turn, "item/completed", `{"threadId":"thread","turnId":"turn","item":{"type":"contextCompaction","id":"c1"}}`)
	notify(t, turn, "thread/tokenUsage/updated", `{"threadId":"thread","turnId":"turn","tokenUsage":{"last":{},"total":{}}}`)
	notify(t, turn, "turn/completed", `{"threadId":"thread","turn":{"id":"turn","items":[],"status":"failed","error":{"message":"failed"}}}`)
	finishReplay(turn)
	if len(sink.events) != 3 || sink.events[0].Code != "compacting" ||
		sink.events[1].ProgressStatus != event.ProgressRuntimeActivity ||
		sink.events[2].Type != event.RuntimeStatus || sink.events[2].Code != "" {
		t.Fatalf("want compaction active until turn failure, got %#v", sink.events)
	}
}
