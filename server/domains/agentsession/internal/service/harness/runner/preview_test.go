package runner

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

type multiDeltaMachine struct {
	domain.AgentStateMachine
	events []struct {
		head  int64
		event llm.StreamEvent
	}
	err error
}

type previewMachine struct {
	domain.AgentStateMachine
	delta string
	err   error
}

func (m multiDeltaMachine) RequestLLM(_ context.Context, onDelta domain.DeltaHandler) (int64, error) {
	for _, item := range m.events {
		if err := onDelta(item.head, item.event); err != nil {
			return 0, err
		}
	}
	return 41, m.err
}

func (m previewMachine) RequestLLM(_ context.Context, onDelta domain.DeltaHandler) (int64, error) {
	if m.delta != "" {
		if err := onDelta(40, llm.TextDeltaEvent{OutputIndex: 7, Text: m.delta}); err != nil {
			return 0, err
		}
	}
	return 41, m.err
}

func TestPreviewTextDeltaCoalescing(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", previewFlushBytes)
	m := multiDeltaMachine{
		events: []struct {
			head  int64
			event llm.StreamEvent
		}{
			{40, llm.TextDeltaEvent{OutputIndex: 0, Text: "first"}},
			{40, llm.TextDeltaEvent{OutputIndex: 0, Text: " a"}},
			{40, llm.TextDeltaEvent{OutputIndex: 0, Text: " b"}},
			{40, llm.TextDeltaEvent{OutputIndex: 1, Text: "other-idx"}},
			{40, llm.TextDeltaEvent{OutputIndex: 1, Text: big}},
			{40, llm.TextDeltaEvent{OutputIndex: 1, Text: "tail"}},
		},
	}
	var got []op.Event
	err := streamReply(t.Context(), m, 2, func(_ context.Context, event op.Event) error {
		got = append(got, event)
		return nil
	})
	if err != nil {
		t.Fatalf("streamReply: %v", err)
	}
	want := []op.Event{
		{RequestIndex: 2, Content: op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 0, Text: "first"}},
		{RequestIndex: 2, Content: op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 0, Text: " a b"}},
		{RequestIndex: 2, Content: op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 1, Text: "other-idx" + big}},
		{RequestIndex: 2, Content: op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 1, Text: "tail"}},
		{RequestIndex: 2, CommitIndex: 41, Content: op.RequestCommitted{}},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("coalesced events = %#v\nwant = %#v", got, want)
	}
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
	// Verify buffered tail flush behavior on non-cancel error vs canceled context.
	sentinel := errors.New("upstream failed")
	pair := []struct {
		head  int64
		event llm.StreamEvent
	}{
		{40, llm.TextDeltaEvent{OutputIndex: 7, Text: "first"}},
		{40, llm.TextDeltaEvent{OutputIndex: 7, Text: "tail"}},
	}
	var flushed []op.Event
	if err := streamReply(t.Context(), multiDeltaMachine{events: pair, err: sentinel}, 3, func(_ context.Context, ev op.Event) error {
		flushed = append(flushed, ev)
		return nil
	}); !errors.Is(err, sentinel) || len(flushed) != 2 || flushed[1].Content != (op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 7, Text: "tail"}) {
		t.Fatalf("non-cancel error did not flush buffered tail: %#v, err=%v", flushed, err)
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	var dropped []op.Event
	err := streamReply(canceledCtx, multiDeltaMachine{events: pair, err: context.Canceled}, 3, func(_ context.Context, ev op.Event) error {
		dropped = append(dropped, ev)
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || len(dropped) != 1 {
		t.Fatalf("canceled context should not flush buffered tail: %#v, err=%v", dropped, err)
	}
}

func TestPreviewLegacyToolFrame(t *testing.T) {
	t.Parallel()
	// Use a stored payload rather than the current encoder to test replay across upgrades.
	const payload = `{"request":2,"commit":9,"tool":{"InstanceID":"call-7","Name":"lookup","ArgumentsJSON":"[7]","ResultJSON":"false","IsError":true}}`
	frame := store.TurnFrame{Offset: "123-4", Payload: payload}
	var got op.Event
	if err := turnview.EmitFrame(frame, func(event op.Event) error {
		got = event
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := op.Tool{InstanceID: "call-7", Name: "lookup", ArgumentsJSON: "[7]", ResultJSON: "false", IsError: true}
	if got.RequestIndex != 2 || got.CommitIndex != 9 || got.Offset != frame.Offset || !reflect.DeepEqual(got.Content, want) {
		t.Fatalf("legacy tool replay: %+v", got)
	}
	const wantFrame = `{"request":2,"commit":9,"tool":{"InstanceID":"call-7","Name":"lookup","ArgumentsJSON":"[7]","ResultJSON":"false","IsError":true,"TimeoutAt":null}}`
	encoded, err := turnview.EncodeFrame(got)
	if err != nil || string(encoded) != wantFrame {
		t.Fatalf("tool frame: got %s, err=%v, want %s", encoded, err, wantFrame)
	}
}

func TestPreviewReplay(t *testing.T) {
	t.Parallel()
	for _, event := range []op.Event{
		{RequestIndex: 2, Content: op.TextDelta{OutputIndex: 8, Text: "text"}},
		{RequestIndex: 2, Content: op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 8, Text: "text"}},
		{RequestIndex: 2, Content: op.ReasoningDelta{RequestBaseCommitIndex: 40, OutputIndex: 3, Text: "plan"}},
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
		if err != nil || !reflect.DeepEqual(got, event) {
			t.Errorf("replayed %#v, %v; want %#v", got, err, event)
		}
	}
	// Legacy text frames without a reasoning field continue to decode as TextDelta.
	var legacy op.Event
	if err := turnview.EmitFrame(store.TurnFrame{Offset: "16-0", Payload: `{"request":1,"base":4,"output":2,"text":"old"}`}, func(e op.Event) error {
		legacy = e
		return nil
	}); err != nil || legacy != (op.Event{RequestIndex: 1, Offset: "16-0", Content: op.TextDelta{RequestBaseCommitIndex: 4, OutputIndex: 2, Text: "old"}}) {
		t.Fatalf("legacy frame = %#v, err = %v", legacy, err)
	}
	// Frames mixing reasoning with text, tool, or commit must be rejected.
	for _, bad := range []string{
		`{"request":1,"text":"a","reasoning":"b"}`,
		`{"request":1,"commit":9,"reasoning":"b"}`,
		`{"request":1,"reasoning":"b","tool":{"instance_id":"i"}}`,
		`{"request":1,"commit":9,"text":"a","reasoning":"b"}`,
		`{"request":1,"text":"a","reasoning":"b","tool":{"instance_id":"i"}}`,
	} {
		if err := turnview.EmitFrame(store.TurnFrame{Offset: "17-0", Payload: bad}, func(op.Event) error { return nil }); err == nil {
			t.Errorf("expected error for mixed reasoning frame %s", bad)
		}
	}
}

func TestPreviewReasoningCoalescingOrderingAndFiltering(t *testing.T) {
	t.Parallel()
	m := multiDeltaMachine{
		events: []struct {
			head  int64
			event llm.StreamEvent
		}{
			{40, llm.ReasoningDeltaEvent{OutputIndex: 0, Text: "  \n\t"}},
			{40, llm.TextDeltaEvent{OutputIndex: 1, Text: "t1"}},
			{40, llm.TextDeltaEvent{OutputIndex: 1, Text: "t2"}},
			{40, llm.ReasoningDeltaEvent{OutputIndex: 2, Text: "  \n"}},
			{40, llm.ReasoningDeltaEvent{OutputIndex: 0, Text: "plan"}},
			{40, llm.ReasoningDeltaEvent{OutputIndex: 0, Text: "  "}},
			{40, llm.ReasoningDeltaEvent{OutputIndex: 0, Text: "\nmore"}},
			{40, llm.ReasoningDeltaEvent{OutputIndex: 2, Text: "  "}},
			{40, llm.ReasoningDeltaEvent{OutputIndex: 2, Text: "next"}},
			{41, llm.ReasoningDeltaEvent{OutputIndex: 2, Text: "rebased"}},
			{41, llm.TextDeltaEvent{OutputIndex: 1, Text: "t3"}},
		},
	}
	var got []op.Event
	if err := streamReply(t.Context(), m, 5, func(_ context.Context, event op.Event) error {
		got = append(got, event)
		return nil
	}); err != nil {
		t.Fatalf("streamReply: %v", err)
	}
	want := []op.Event{
		{RequestIndex: 5, Content: op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 1, Text: "t1"}},
		{RequestIndex: 5, Content: op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 1, Text: "t2"}},
		{RequestIndex: 5, Content: op.ReasoningDelta{RequestBaseCommitIndex: 40, OutputIndex: 0, Text: "plan"}},
		{RequestIndex: 5, Content: op.ReasoningDelta{RequestBaseCommitIndex: 40, OutputIndex: 0, Text: "  \nmore"}},
		{RequestIndex: 5, Content: op.ReasoningDelta{RequestBaseCommitIndex: 40, OutputIndex: 2, Text: "next"}},
		{RequestIndex: 5, Content: op.ReasoningDelta{RequestBaseCommitIndex: 41, OutputIndex: 2, Text: "rebased"}},
		{RequestIndex: 5, Content: op.TextDelta{RequestBaseCommitIndex: 41, OutputIndex: 1, Text: "t3"}},
		{RequestIndex: 5, CommitIndex: 41, Content: op.RequestCommitted{}},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got = %#v\nwant = %#v", got, want)
	}
}

func TestPreviewChunkSizeAndUTF8Boundaries(t *testing.T) {
	t.Parallel()

	// F1: 1023 buffered bytes + 65536-byte delta stay <= 65536 per emitted frame and keep tail batched with RequestCommitted.
	buf1023 := strings.Repeat("a", previewFlushBytes-1)
	full64k := strings.Repeat("b", maxPreviewChunkBytes)
	m := multiDeltaMachine{
		events: []struct {
			head  int64
			event llm.StreamEvent
		}{
			{40, llm.TextDeltaEvent{OutputIndex: 0, Text: "i"}},
			{40, llm.TextDeltaEvent{OutputIndex: 0, Text: buf1023}},
			{40, llm.TextDeltaEvent{OutputIndex: 0, Text: full64k}},
			{40, llm.TextDeltaEvent{OutputIndex: 0, Text: "tail"}},
		},
	}
	var batches [][]op.Event
	var joined strings.Builder
	err := streamReplyBatch(t.Context(), m, 7, func(_ context.Context, events ...op.Event) error {
		batches = append(batches, slices.Clone(events))
		for _, ev := range events {
			if td, ok := ev.Content.(op.TextDelta); ok {
				if len(td.Text) > maxPreviewChunkBytes || !utf8.ValidString(td.Text) {
					t.Fatalf("invalid text chunk len=%d valid=%v", len(td.Text), utf8.ValidString(td.Text))
				}
				joined.WriteString(td.Text)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if joined.String() != "i"+buf1023+full64k+"tail" {
		t.Fatalf("reassembled text len=%d, want %d", joined.Len(), 1+len(buf1023)+len(full64k)+4)
	}
	last := batches[len(batches)-1]
	if len(last) != 2 || last[0].Content != (op.TextDelta{RequestBaseCommitIndex: 40, OutputIndex: 0, Text: "tail"}) || last[1].Content != (op.RequestCommitted{}) {
		t.Fatalf("final batch = %#v, want [tail, RequestCommitted]", last)
	}

	// F2: 4-byte UTF-8 rune spanning byte 65536 splits on rune boundary and reasoning whitespace check runs before chunking.
	utf8Source := strings.Repeat("c", maxPreviewChunkBytes-2) + "\U0001F600" + "end"
	spaceFirst := strings.Repeat(" ", maxPreviewChunkBytes) + "plan"
	m2 := multiDeltaMachine{
		events: []struct {
			head  int64
			event llm.StreamEvent
		}{
			{40, llm.ReasoningDeltaEvent{OutputIndex: 1, Text: spaceFirst}},
			{40, llm.TextDeltaEvent{OutputIndex: 0, Text: utf8Source}},
		},
	}
	var gotText, gotReason strings.Builder
	err = streamReplyBatch(t.Context(), m2, 8, func(_ context.Context, events ...op.Event) error {
		for _, ev := range events {
			switch c := ev.Content.(type) {
			case op.TextDelta:
				if len(c.Text) > maxPreviewChunkBytes || !utf8.ValidString(c.Text) {
					t.Fatalf("invalid utf8 text chunk len=%d valid=%v", len(c.Text), utf8.ValidString(c.Text))
				}
				gotText.WriteString(c.Text)
			case op.ReasoningDelta:
				if len(c.Text) > maxPreviewChunkBytes || !utf8.ValidString(c.Text) {
					t.Fatalf("invalid utf8 reasoning chunk len=%d valid=%v", len(c.Text), utf8.ValidString(c.Text))
				}
				gotReason.WriteString(c.Text)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotText.String() != utf8Source {
		t.Fatalf("utf8 text mismatch: got len=%d want len=%d", gotText.Len(), len(utf8Source))
	}
	if gotReason.String() != spaceFirst {
		t.Fatalf("reasoning leading spaces >64k mismatch: got len=%d want len=%d", gotReason.Len(), len(spaceFirst))
	}
}
