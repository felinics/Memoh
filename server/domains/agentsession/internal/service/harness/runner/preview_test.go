package runner

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

type previewMachine struct {
	domain.AgentStateMachine
	delta string
	err   error
}

func (m previewMachine) RequestLLM(_ context.Context, onDelta domain.DeltaHandler) (int64, error) {
	if m.delta != "" {
		if err := onDelta(40, llm.TextDeltaEvent{OutputIndex: 7, Text: m.delta}); err != nil {
			return 0, err
		}
	}
	return 41, m.err
}

func TestPreviewRequestBoundary(t *testing.T) {
	t.Parallel()
	delta := op.Event{RequestIndex: 3, Content: op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 7, Text: "partial"}}
	boundary := op.Event{RequestIndex: 3, CommitIndex: 41, Content: op.RequestCommitted{}}
	for _, tc := range []struct {
		machine previewMachine
		want    []op.Event
	}{
		{previewMachine{delta: "partial"}, []op.Event{delta, boundary}},
		{previewMachine{}, []op.Event{boundary}},
		{previewMachine{delta: "partial", err: context.Canceled}, []op.Event{delta}},
	} {
		var got []op.Event
		err := streamReply(t.Context(), tc.machine, 3, func(_ context.Context, event op.Event) error {
			got = append(got, event)
			return nil
		})
		if !errors.Is(err, tc.machine.err) || !slices.Equal(got, tc.want) {
			t.Errorf("stream events = %#v, %v; want %#v, %v", got, err, tc.want, tc.machine.err)
		}
	}
}

func TestPreviewReplay(t *testing.T) {
	t.Parallel()
	for _, event := range []op.Event{
		{RequestIndex: 2, Content: op.TextDelta{OutputIndex: 8, Text: "text"}},
		{RequestIndex: 2, Content: op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 8, Text: "text"}},
		{RequestIndex: 2, CommitIndex: 41, Content: op.RequestCommitted{}},
		{RequestIndex: 2, Content: op.Tool{InstanceID: "instance"}},
		{RequestIndex: 2, CommitIndex: 47, Content: op.Tool{InstanceID: "instance", ResultJSON: "{}"}},
	} {
		payload, err := turnview.EncodeFrame(event)
		if err != nil {
			t.Fatal(err)
		}
		frame := store.TurnFrame{Offset: "15-2", Payload: string(payload)}
		var got op.Event
		err = turnview.EmitFrame(frame, func(e op.Event) error { got = e; return nil })
		event.Offset = frame.Offset
		if err != nil || got != event {
			t.Errorf("replayed %#v, %v; want %#v", got, err, event)
		}
	}
}
