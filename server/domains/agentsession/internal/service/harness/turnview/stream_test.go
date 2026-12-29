package turnview_test

import (
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestStreamFrameToolTimeoutAtRoundTripAndLegacyCompatibility(t *testing.T) {
	t.Parallel()

	deadline := time.Date(2026, 12, 25, 18, 30, 45, 987654321, time.UTC)
	event := op.Event{
		RequestIndex: 2,
		Content: op.Tool{
			InstanceID:    "inst-wait-1",
			Name:          domain.AwaitEventToolName,
			ArgumentsJSON: `{"events":["ask:1:answered"],"message":"wait","timeout":60}`,
			TimeoutAt:     &deadline,
		},
	}
	encoded, err := turnview.EncodeFrame(event)
	if err != nil {
		t.Fatalf("EncodeFrame: %v", err)
	}

	var got op.Event
	if err := turnview.EmitFrame(store.TurnFrame{Offset: "1-0", Payload: string(encoded)}, func(ev op.Event) error {
		got = ev
		return nil
	}); err != nil {
		t.Fatalf("EmitFrame new frame: %v", err)
	}
	tool, ok := got.Content.(op.Tool)
	if !ok {
		t.Fatalf("content type = %T, want op.Tool", got.Content)
	}
	if got.RequestIndex != 2 || got.Offset != "1-0" || tool.InstanceID != "inst-wait-1" {
		t.Fatalf("decoded event = %+v", got)
	}
	if tool.TimeoutAt == nil || !tool.TimeoutAt.Equal(deadline) {
		t.Fatalf("TimeoutAt = %v, want %v", tool.TimeoutAt, deadline)
	}

	// Legacy frames written before TimeoutAt existed must decode with nil TimeoutAt.
	legacyPayload := `{"request":1,"tool":{"InstanceID":"inst-legacy","Name":"await_event","ArgumentsJSON":"{\"message\":\"wait\",\"timeout\":30}","ResultJSON":"","IsError":false}}`
	var legacy op.Event
	if err := turnview.EmitFrame(store.TurnFrame{Offset: "2-0", Payload: legacyPayload}, func(ev op.Event) error {
		legacy = ev
		return nil
	}); err != nil {
		t.Fatalf("EmitFrame legacy frame: %v", err)
	}
	legacyTool, ok := legacy.Content.(op.Tool)
	if !ok {
		t.Fatalf("legacy content type = %T, want op.Tool", legacy.Content)
	}
	if legacyTool.InstanceID != "inst-legacy" || legacyTool.TimeoutAt != nil {
		t.Fatalf("legacy tool = %+v, want nil TimeoutAt", legacyTool)
	}
}

func TestVisibleCallProjectsUTCTimeoutAtOnlyForAwaitCalls(t *testing.T) {
	t.Parallel()

	loc := time.FixedZone("UTC+8", 8*3600)
	localDeadline := time.Date(2026, 12, 26, 2, 0, 0, 500000000, loc)
	awaitTool := turnview.VisibleCall(domain.PendingToolCall{
		InstanceID: "inst-await",
		Name:       domain.AwaitEventToolName,
		Kind:       domain.PendingCallKindAwaitEvent,
		Arguments:  []byte(`{"message":"wait","timeout":60}`),
		TimeoutAt:  &localDeadline,
	})
	if awaitTool.TimeoutAt == nil || !awaitTool.TimeoutAt.Equal(localDeadline.UTC()) || awaitTool.TimeoutAt.Location() != time.UTC {
		t.Fatalf("await VisibleCall TimeoutAt = %v, want UTC %v", awaitTool.TimeoutAt, localDeadline.UTC())
	}

	ordinaryTool := turnview.VisibleCall(domain.PendingToolCall{
		InstanceID: "inst-tool",
		Name:       "spawn_terminal",
		Kind:       domain.PendingCallKindTool,
		Arguments:  []byte(`{"cmd":"echo hi"}`),
	})
	if ordinaryTool.TimeoutAt != nil {
		t.Fatalf("ordinary tool TimeoutAt = %v, want nil", ordinaryTool.TimeoutAt)
	}

	settled := turnview.VisibleSettledCall(domain.PendingToolCall{
		InstanceID: "inst-await",
		Name:       domain.AwaitEventToolName,
		Kind:       domain.PendingCallKindAwaitEvent,
		Arguments:  []byte(`{"message":"wait","timeout":60}`),
		TimeoutAt:  &localDeadline,
	}, domain.ToolResult{Output: []byte(`{"status":"timed_out"}`)})
	if settled.TimeoutAt != nil || settled.ResultJSON != `{"status":"timed_out"}` {
		t.Fatalf("VisibleSettledCall = %+v, want nil TimeoutAt and ResultJSON preserved", settled)
	}
	encoded, err := turnview.EncodeFrame(op.Event{RequestIndex: 1, CommitIndex: 9, Content: settled})
	if err != nil {
		t.Fatalf("EncodeFrame(settled): %v", err)
	}
	var decoded op.Event
	if err := turnview.EmitFrame(store.TurnFrame{Offset: "3-0", Payload: string(encoded)}, func(ev op.Event) error {
		decoded = ev
		return nil
	}); err != nil {
		t.Fatalf("EmitFrame(settled): %v", err)
	}
	decodedTool, ok := decoded.Content.(op.Tool)
	if !ok || decodedTool.TimeoutAt != nil || decodedTool.ResultJSON != `{"status":"timed_out"}` {
		t.Fatalf("decoded settled frame = %+v, want op.Tool with nil TimeoutAt", decoded)
	}
}
