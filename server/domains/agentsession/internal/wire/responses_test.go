package wire

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tmaxmax/go-sse"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func newTestResponsesState(protocol llm.Protocol) *responsesStreamState {
	return &responsesStreamState{
		protocol:          protocol,
		callByItemID:      make(map[string]responsesCallMeta),
		callByOutputIndex: make(map[int]responsesCallMeta),
		callByCallID:      make(map[string]responsesCallMeta),
		previewSlots:      newPreviewSlotAllocator(),
		reasoningPreviews: make(map[int]*reasoningOutputPreview),
		doneByIndex:       make(map[int]llm.InputItem),
		seenCallIDs:       make(map[string]struct{}),
	}
}

func runResponsesEvents(t *testing.T, protocol llm.Protocol, events []sse.Event) ([]llm.StreamEvent, error) {
	t.Helper()
	state := newTestResponsesState(protocol)
	var out []llm.StreamEvent
	emit := func(ev llm.StreamEvent) error {
		out = append(out, ev)
		return nil
	}
	for _, ev := range events {
		if err := state.handleEvent(ev, nil, emit); err != nil {
			if errors.Is(err, errStreamDone) {
				return out, nil
			}
			return out, err
		}
	}
	return out, nil
}

func reasoningDeltasOf(events []llm.StreamEvent) []llm.ReasoningDeltaEvent {
	var out []llm.ReasoningDeltaEvent
	for _, ev := range events {
		if d, ok := ev.(llm.ReasoningDeltaEvent); ok {
			out = append(out, d)
		}
	}
	return out
}

func TestDecodeResponsesReasoningItemTextSelection(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		protocol llm.Protocol
		item     responsesWireItem
		wantText string
		wantEnc  string
	}{
		{
			name:     "openai prefers nonblank summary joined by double newline",
			protocol: llm.ProtocolResponses,
			item: responsesWireItem{
				ID:               "rs_1",
				EncryptedContent: "enc",
				Summary: []responsesContentPart{
					{Type: "summary_text", Text: new("A")},
					{Type: "other", Text: new("ignored")},
					{Type: "summary_text", Text: new("B")},
				},
				Content: []byte(`[{"type":"reasoning_text","text":"C"}]`),
			},
			wantText: "A\n\nB",
			wantEnc:  "enc",
		},
		{
			name:     "openai falls back to content when summary is blank",
			protocol: llm.ProtocolResponses,
			item: responsesWireItem{
				ID: "rs_2",
				Summary: []responsesContentPart{
					{Type: "summary_text", Text: new(" ")},
					{Type: "summary_text", Text: new("\t")},
				},
				Content: []byte(`[{"type":"reasoning_text","text":"A"},{"type":"unknown","text":"x"},{"type":"text","text":"B"}]`),
			},
			wantText: "A\n\nB",
		},
		{
			name:     "openai preserves empty and whitespace parts within selected summary",
			protocol: llm.ProtocolResponses,
			item: responsesWireItem{
				ID: "rs_3",
				Summary: []responsesContentPart{
					{Type: "summary_text", Text: new("")},
					{Type: "summary_text", Text: new("S")},
					{Type: "summary_text", Text: new(" ")},
				},
				Content: []byte(`[{"type":"reasoning_text","text":"C"}]`),
			},
			wantText: "\n\nS\n\n ",
		},
		{
			name:     "openai preserves duplicate and padded content parts",
			protocol: llm.ProtocolResponses,
			item: responsesWireItem{
				ID:      "rs_4",
				Content: []byte(`[{"type":"reasoning_text","text":" A "},{"type":"text","text":" "},{"type":"output_text","text":" A "}]`),
			},
			wantText: " A " + "\n\n \n\n" + " A ",
		},
		{
			name:     "deepseek ignores summary and encrypted content",
			protocol: llm.ProtocolDeepSeekResponses,
			item: responsesWireItem{
				ID:               "ds_1",
				EncryptedContent: "placeholder",
				Summary: []responsesContentPart{
					{Type: "summary_text", Text: new("sum")},
				},
				Content: []byte(`[{"type":"reasoning_text","text":"strict"},{"type":"unknown_block","text":"extra"},{"type":"output_text","text":"fb"}]`),
			},
			wantText: "strict\n\nfb",
			wantEnc:  "",
		},
	} {
		got := decodeResponsesReasoningItem(tc.protocol, tc.item)
		if got.ID != tc.item.ID || got.Text != tc.wantText || got.EncryptedContent != tc.wantEnc {
			t.Errorf("%s: got %+v, want ID=%q Text=%q EncryptedContent=%q", tc.name, got, tc.item.ID, tc.wantText, tc.wantEnc)
		}
	}
}

func TestResponsesReasoningPreviewIncrementalAndTail(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		protocol llm.Protocol
		events   []sse.Event
		want     []llm.ReasoningDeltaEvent
	}{
		{
			name:     "part added delta text done item done",
			protocol: llm.ProtocolResponses,
			events: []sse.Event{
				{Type: "response.reasoning_summary_part.added", Data: `{"output_index":0,"item_id":"rs_1","summary_index":0,"part":{"type":"summary_text","text":"A"}}`},
				{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_1","summary_index":0,"delta":"B"}`},
				{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rs_1","summary_index":0,"text":"ABC"}`},
				{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"ABC"}]}}`},
			},
			want: []llm.ReasoningDeltaEvent{
				{OutputIndex: 0, Text: "A"},
				{OutputIndex: 0, Text: "B"},
				{OutputIndex: 0, Text: "C"},
			},
		},
		{
			name:     "utf8 prefix tail across done and item done",
			protocol: llm.ProtocolResponses,
			events: []sse.Event{
				{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_u","summary_index":0,"delta":"\u7532"}`},
				{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rs_u","summary_index":0,"text":"\u7532\u4e59"}`},
				{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_u","summary":[{"type":"summary_text","text":"\u7532\u4e59\u4e19"}]}}`},
			},
			want: []llm.ReasoningDeltaEvent{
				{OutputIndex: 0, Text: "\u7532"},
				{OutputIndex: 0, Text: "\u4e59"},
				{OutputIndex: 0, Text: "\u4e19"},
			},
		},
		{
			name:     "repeated delta not deduplicated and shorter snapshot ignored",
			protocol: llm.ProtocolResponses,
			events: []sse.Event{
				{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_r","summary_index":0,"delta":"A"}`},
				{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_r","summary_index":0,"delta":"A"}`},
				{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rs_r","summary_index":0,"text":"A"}`},
				{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_r","summary":[{"type":"summary_text","text":"AA"}]}}`},
			},
			want: []llm.ReasoningDeltaEvent{
				{OutputIndex: 0, Text: "A"},
				{OutputIndex: 0, Text: "A"},
			},
		},
		{
			name:     "non-prefix snapshot stops preview tail",
			protocol: llm.ProtocolResponses,
			events: []sse.Event{
				{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_c","summary_index":0,"delta":"abc"}`},
				{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rs_c","summary_index":0,"text":"xyz"}`},
				{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_c","summary":[{"type":"summary_text","text":"xyz1"}]}}`},
			},
			want: []llm.ReasoningDeltaEvent{
				{OutputIndex: 0, Text: "abc"},
			},
		},
	}
	for _, tc := range cases {
		events, err := runResponsesEvents(t, tc.protocol, tc.events)
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		if got := reasoningDeltasOf(events); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}

	// Callback error must not advance emitted offset.
	state := newTestResponsesState(llm.ProtocolResponses)
	boom := errors.New("emit failed")
	if err := state.handleEvent(sse.Event{
		Type: "response.reasoning_summary_text.delta",
		Data: `{"output_index":0,"item_id":"rs_e","summary_index":0,"delta":"ab"}`,
	}, nil, func(llm.StreamEvent) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("expected callback error, got %v", err)
	}
	var retried []llm.StreamEvent
	if err := state.handleEvent(sse.Event{
		Type: "response.reasoning_summary_text.done",
		Data: `{"output_index":0,"item_id":"rs_e","summary_index":0,"text":"abc"}`,
	}, nil, func(ev llm.StreamEvent) error {
		retried = append(retried, ev)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(retried); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "abc"}}) {
		t.Fatalf("retry deltas = %+v, want [abc]", got)
	}
}

func TestResponsesReasoningPreviewPartsOrderingAndTerminal(t *testing.T) {
	t.Parallel()

	// Out-of-order parts wait for earlier unfinished part, then join once with double newline.
	events, err := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_o","summary_index":0,"delta":"A"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_o","summary_index":1,"delta":"B"}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rs_o","summary_index":0,"text":"A1"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_o","summary":[{"type":"summary_text","text":"A1"},{"type":"summary_text","text":"B"}]}}`},
		{Type: "response.completed", Data: `{"response":{"status":"completed"}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: "1\n\nB"},
	}) {
		t.Fatalf("ordered deltas = %+v", got)
	}

	// Leading empty/whitespace part is buffered with the first non-whitespace chunk.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_part.added", Data: `{"output_index":0,"item_id":"rs_w","summary_index":0,"part":{"type":"summary_text","text":""}}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_w","summary_index":0,"delta":" "}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rs_w","summary_index":0,"text":" "}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_w","summary_index":1,"delta":"S"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_w","summary":[{"type":"summary_text","text":" "},{"type":"summary_text","text":"S"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: " \n\nS"},
	}) {
		t.Fatalf("whitespace buffered deltas = %+v", got)
	}

	// Terminal-only completed frame emits reasoning preview once matching final item.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"rs_t","summary":[{"type":"summary_text","text":"A"},{"type":"summary_text","text":"B"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "A\n\nB"}}) {
		t.Fatalf("terminal-only deltas = %+v", got)
	}

	// Delta-only followed by completed frame emits only unsent tail.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_d","summary_index":0,"delta":"A"}`},
		{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"rs_d","summary":[{"type":"summary_text","text":"AB"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: "B"},
	}) {
		t.Fatalf("delta+terminal deltas = %+v", got)
	}

	// Late growth of part 0 after part 1 has already emitted stops preview instead of reordering,
	// while the completed history item still carries the authoritative rewritten text.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rs_lg","summary_index":0,"text":"A"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_lg","summary_index":1,"delta":"B"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_lg","summary":[{"type":"summary_text","text":"AX"},{"type":"summary_text","text":"B"}]}}`},
		{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"rs_lg","summary":[{"type":"summary_text","text":"AX"},{"type":"summary_text","text":"B"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: "\n\nB"},
	}) {
		t.Fatalf("late growth deltas = %+v", got)
	}
	var completedItems []llm.InputItem
	for _, ev := range events {
		if oe, ok := ev.(llm.OutputItemEvent); ok {
			completedItems = append(completedItems, oe.Item)
		}
	}
	if len(completedItems) != 1 {
		t.Fatalf("late growth output items = %+v", completedItems)
	}
	if r, ok := completedItems[0].(llm.ReasoningItem); !ok || r.Text != "AX\n\nB" {
		t.Fatalf("late growth history item = %+v, want AX\\n\\nB", completedItems[0])
	}

	// Duplicate output_item.done still returns protocol error.
	if _, dupErr := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_dup","summary":[{"type":"summary_text","text":"A"}]}}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_dup","summary":[{"type":"summary_text","text":"A"}]}}`},
	}); dupErr == nil || !strings.Contains(dupErr.Error(), "duplicate output_index") {
		t.Fatalf("expected duplicate output_index error, got %v", dupErr)
	}
}

func TestResponsesReasoningPreviewSourcePriority(t *testing.T) {
	t.Parallel()

	// OpenAI holds content candidate until done; nonblank summary wins and suppresses content.
	events, err := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_text.delta", Data: `{"output_index":0,"item_id":"rs_p","content_index":0,"delta":"raw"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_p","summary_index":0,"delta":"pub"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_p","summary":[{"type":"summary_text","text":"pub"}],"content":[{"type":"reasoning_text","text":"raw"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "pub"}}) {
		t.Fatalf("summary-over-content deltas = %+v", got)
	}

	// OpenAI blank summary falls back to buffered content at output_item.done.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_text.delta", Data: `{"output_index":0,"item_id":"rs_fb","content_index":0,"delta":"raw"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_fb","summary_index":0,"delta":"  "}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_fb","summary":[{"type":"summary_text","text":"  "}],"content":[{"type":"reasoning_text","text":"raw"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "raw"}}) {
		t.Fatalf("fallback deltas = %+v", got)
	}

	// Unselected content conflict must not taint already-selected summary preview.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_sc","summary_index":0,"delta":"sum1"}`},
		{Type: "response.reasoning_text.delta", Data: `{"output_index":0,"item_id":"rs_sc","content_index":0,"delta":"raw1"}`},
		{Type: "response.reasoning_text.done", Data: `{"output_index":0,"item_id":"rs_sc","content_index":0,"text":"conflict"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_sc","summary_index":0,"delta":"sum2"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_sc","summary":[{"type":"summary_text","text":"sum1sum2"}],"content":[{"type":"reasoning_text","text":"conflict"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "sum1"},
		{OutputIndex: 0, Text: "sum2"},
	}) {
		t.Fatalf("summary tainted by content conflict: %+v", got)
	}

	// Conflicting all-blank summary must not block fallback to valid content at done.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_bt","summary_index":0,"delta":" "}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rs_bt","summary_index":0,"text":"\t"}`},
		{Type: "response.reasoning_text.delta", Data: `{"output_index":0,"item_id":"rs_bt","content_index":0,"delta":"valid"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_bt","summary":[{"type":"summary_text","text":"\t"}],"content":[{"type":"reasoning_text","text":"valid"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "valid"}}) {
		t.Fatalf("blank summary conflict blocked content fallback: %+v", got)
	}

	// DeepSeek ignores summary events without allocating a slot and emits content immediately.
	events, err = runResponsesEvents(t, llm.ProtocolDeepSeekResponses, []sse.Event{
		{Type: "response.reasoning_summary_part.added", Data: `{"item_id":"ds_ignored","summary_index":0,"part":{"type":"summary_text","text":"sum"}}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"ds_ignored","summary_index":0,"delta":"sum"}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"item_id":"ds_ignored","summary_index":0,"text":"sum"}`},
		{Type: "response.reasoning_text.delta", Data: `{"item_id":"ds_real","content_index":0,"delta":"chain"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "chain"}}) {
		t.Fatalf("deepseek deltas = %+v", got)
	}
}

func TestResponsesPreviewSlotAllocationAndNegativeIndexes(t *testing.T) {
	t.Parallel()

	// Omitted output_index separates reasoning/message, multiple IDs, closed anonymous slots, and late explicit collisions.
	events, err := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"delta":"anon1"}`},
		{Type: "response.output_text.delta", Data: `{"delta":"msg1"}`},
		{Type: "response.output_item.done", Data: `{"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"anon1"}]}}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"delta":"anon2"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"rs_id","delta":"byid"}`},
		{Type: "response.output_text.delta", Data: `{"output_index":0,"item_id":"msg_late","delta":"late"}`},
		{Type: "response.output_text.delta", Data: `{"output_index":0,"delta":"late2"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "anon1"},
		{OutputIndex: 2, Text: "anon2"},
		{OutputIndex: 3, Text: "byid"},
	}) {
		t.Fatalf("slot reasoning deltas = %+v", got)
	}
	var texts []llm.TextDeltaEvent
	for _, ev := range events {
		if d, ok := ev.(llm.TextDeltaEvent); ok {
			texts = append(texts, d)
		}
	}
	if !slices.Equal(texts, []llm.TextDeltaEvent{
		{OutputIndex: 1, Text: "msg1"},
		{OutputIndex: 4, Text: "late"},
		{OutputIndex: 4, Text: "late2"},
	}) {
		t.Fatalf("slot text deltas = %+v", texts)
	}

	for _, tc := range []struct {
		name string
		ev   sse.Event
		want string
	}{
		{"negative summary_index", sse.Event{Type: "response.reasoning_summary_text.delta", Data: `{"summary_index":-1,"delta":"x"}`}, "negative reasoning summary_index"},
		{"negative content_index", sse.Event{Type: "response.reasoning_text.done", Data: `{"content_index":-1,"text":"x"}`}, "negative reasoning content_index"},
		{"negative part added summary_index", sse.Event{Type: "response.reasoning_summary_part.added", Data: `{"summary_index":-2,"part":{"type":"summary_text","text":"x"}}`}, "negative reasoning summary_index"},
		{"negative output_index", sse.Event{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":-1,"delta":"x"}`}, "negative reasoning output_index"},
	} {
		if _, negErr := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{tc.ev}); negErr == nil || !strings.Contains(negErr.Error(), tc.want) {
			t.Errorf("%s: got %v, want substring %q", tc.name, negErr, tc.want)
		}
	}

	// New output_item.added must not hijack an existing open anonymous slot.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.output_text.delta", Data: `{"delta":"anon"}`},
		{Type: "response.output_item.added", Data: `{"output_index":1,"item":{"type":"message","id":"msg_1"}}`},
		{Type: "response.output_text.delta", Data: `{"output_index":1,"item_id":"msg_1","delta":"named"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	texts = nil
	for _, ev := range events {
		if d, ok := ev.(llm.TextDeltaEvent); ok {
			texts = append(texts, d)
		}
	}
	if !slices.Equal(texts, []llm.TextDeltaEvent{
		{OutputIndex: 0, Text: "anon"},
		{OutputIndex: 1, Text: "named"},
	}) {
		t.Fatalf("added hijacked anonymous slot: %+v", texts)
	}

	// Unindexed added(id="r1") followed by anonymous delta and done(id="r1") emits only delta + tail without duplication.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.output_item.added", Data: `{"item":{"type":"reasoning","id":"r1"}}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"delta":"A"}`},
		{Type: "response.output_item.done", Data: `{"item":{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"AB"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: "B"},
	}) {
		t.Fatalf("unindexed added + anon delta duplicated preview: %+v", got)
	}

	// Reusing the same item_id across reasoning and message must allocate distinct preview slots.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"shared","delta":"r"}`},
		{Type: "response.output_text.delta", Data: `{"item_id":"shared","delta":"t"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "r"}}) {
		t.Fatalf("cross-type reasoning slot = %+v", got)
	}
	texts = nil
	for _, ev := range events {
		if d, ok := ev.(llm.TextDeltaEvent); ok {
			texts = append(texts, d)
		}
	}
	if !slices.Equal(texts, []llm.TextDeltaEvent{{OutputIndex: 1, Text: "t"}}) {
		t.Fatalf("cross-type message slot = %+v", texts)
	}
}

func TestResponsesReasoningSparseLargePartIndexes(t *testing.T) {
	t.Parallel()

	prevMaxIdx := strconv.Itoa(math.MaxInt - 1)
	maxIdx := strconv.Itoa(math.MaxInt)

	// Authoritative empty output_item.done drops unemitted sparse candidates.
	events, err := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_sp","summary_index":` + prevMaxIdx + `,"delta":"mid"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_sp","summary_index":` + maxIdx + `,"delta":"end"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_sp","summary":[]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); len(got) != 0 {
		t.Fatalf("authoritative empty done should drop unemitted sparse parts, got %+v", got)
	}

	// Incomplete terminal without output flushes sparse large indexes cleanly without overflowing.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_sp","summary_index":` + prevMaxIdx + `,"delta":"mid"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_sp","summary_index":` + maxIdx + `,"delta":"end"}`},
		{Type: "response.incomplete", Data: `{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "mid\n\nend"}}) {
		t.Fatalf("incomplete sparse large indexes = %+v", got)
	}
}

func assertPreviewBijection(t *testing.T, a *previewSlotAllocator) {
	t.Helper()
	wantIDs := 0
	wantNative := 0
	for slot, meta := range a.slots {
		if meta.itemID != "" {
			wantIDs++
			if got, ok := a.byItemID[previewSlotKey{kind: meta.kind, itemID: meta.itemID}]; !ok || got != slot {
				t.Fatalf("byItemID mismatch for slot %d (%+v): got %d ok=%v", slot, meta, got, ok)
			}
		}
		if meta.nativeIdx != nil {
			wantNative++
			if got, ok := a.byNative[previewNativeKey{kind: meta.kind, index: *meta.nativeIdx}]; !ok || got != slot {
				t.Fatalf("byNative mismatch for slot %d (%+v): got %d ok=%v", slot, meta, got, ok)
			}
		}
	}
	if len(a.byItemID) != wantIDs || len(a.byNative) != wantNative {
		t.Fatalf("bijection cardinality mismatch: byItemID=%d want=%d byNative=%d want=%d", len(a.byItemID), wantIDs, len(a.byNative), wantNative)
	}
}

func textDeltasOf(events []llm.StreamEvent) []llm.TextDeltaEvent {
	var out []llm.TextDeltaEvent
	for _, ev := range events {
		if d, ok := ev.(llm.TextDeltaEvent); ok {
			out = append(out, d)
		}
	}
	return out
}

func TestResponsesSlotBijectionInvariants(t *testing.T) {
	t.Parallel()

	// S1 (I -> N) and S2 (N -> I) and S3 (IN -> empty -> IN) bind on finalize without duplication.
	for name, seq := range map[string][]sse.Event{
		"I_to_N": {
			{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"r1","delta":"A"}`},
			{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"AB"}]}}`},
		},
		"N_to_I": {
			{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"delta":"A"}`},
			{Type: "response.output_item.done", Data: `{"item":{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"AB"}]}}`},
		},
		"IN_anon_IN": {
			{Type: "response.output_item.added", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r1"}}`},
			{Type: "response.reasoning_summary_text.delta", Data: `{"delta":"A"}`},
			{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"AB"}]}}`},
		},
	} {
		state := newTestResponsesState(llm.ProtocolResponses)
		var out []llm.StreamEvent
		for _, ev := range seq {
			if err := state.handleEvent(ev, nil, func(e llm.StreamEvent) error { out = append(out, e); return nil }); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			assertPreviewBijection(t, state.previewSlots)
		}
		if got := reasoningDeltasOf(out); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "A"}, {OutputIndex: 0, Text: "B"}}) {
			t.Fatalf("%s: got %+v", name, got)
		}
	}

	// S5: conflicting closed slot does not mutate live slots or break bijection.
	state := newTestResponsesState(llm.ProtocolResponses)
	var out []llm.StreamEvent
	emit := func(e llm.StreamEvent) error { out = append(out, e); return nil }
	for _, ev := range []sse.Event{
		{Type: "response.output_item.done", Data: `{"item":{"type":"reasoning","id":"r_closed","summary":[{"type":"summary_text","text":"done"}]}}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"delta":"live"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"r_closed","output_index":0,"delta":"bad"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"delta":"-ok"}`},
	} {
		if err := state.handleEvent(ev, nil, emit); err != nil {
			t.Fatal(err)
		}
		assertPreviewBijection(t, state.previewSlots)
	}
	if got := reasoningDeltasOf(out); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "done"},
		{OutputIndex: 1, Text: "live"},
		{OutputIndex: 1, Text: "-ok"},
	}) {
		t.Fatalf("S5 deltas = %+v", got)
	}

	// S6: same native index across reasoning and message does not leak slots.
	state = newTestResponsesState(llm.ProtocolResponses)
	out = nil
	for _, ev := range []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"delta":"r"}`},
		{Type: "response.output_text.delta", Data: `{"output_index":0,"delta":"m1"}`},
		{Type: "response.output_text.delta", Data: `{"output_index":0,"delta":"m2"}`},
		{Type: "response.output_text.delta", Data: `{"output_index":0,"delta":"m3"}`},
	} {
		if err := state.handleEvent(ev, nil, emit); err != nil {
			t.Fatal(err)
		}
		assertPreviewBijection(t, state.previewSlots)
	}
	if got := textDeltasOf(out); !slices.Equal(got, []llm.TextDeltaEvent{
		{OutputIndex: 1, Text: "m1"},
		{OutputIndex: 1, Text: "m2"},
		{OutputIndex: 1, Text: "m3"},
	}) {
		t.Fatalf("S6 message deltas = %+v", got)
	}

	// S7 (reasoning): both-emitted complementary slots close and taint both without leaking buffered parts.
	state = newTestResponsesState(llm.ProtocolResponses)
	out = nil
	for _, ev := range []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"rb","delta":"A"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"delta":"B"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"rb","summary_index":1,"delta":"buf"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rb","summary":[{"type":"summary_text","text":"AB"},{"type":"summary_text","text":"buf"}]}}`},
	} {
		if err := state.handleEvent(ev, nil, emit); err != nil {
			t.Fatal(err)
		}
		assertPreviewBijection(t, state.previewSlots)
	}
	if got := reasoningDeltasOf(out); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 1, Text: "B"},
	}) {
		t.Fatalf("S7 reasoning deltas = %+v", got)
	}

	// S8: complementary merge migrates unemitted part from drop to keep without dropping it.
	state = newTestResponsesState(llm.ProtocolResponses)
	out = nil
	for _, ev := range []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"rm","summary_index":1,"delta":"B"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"summary_index":0,"delta":"A"}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"item_id":"rm","output_index":0,"summary_index":0,"text":"A"}`},
	} {
		if err := state.handleEvent(ev, nil, emit); err != nil {
			t.Fatal(err)
		}
		assertPreviewBijection(t, state.previewSlots)
	}
	if got := reasoningDeltasOf(out); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 1, Text: "A"},
		{OutputIndex: 1, Text: "\n\nB"},
	}) {
		t.Fatalf("S8 migrated deltas = %+v", got)
	}
}

func TestResponsesReasoningProjectionAndPartDoneInvariants(t *testing.T) {
	t.Parallel()

	// P1: out-of-order unemitted summary replaced by blank summary at done falls back to content.
	events, err := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"p1","summary_index":1,"delta":"S"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"p1","summary":[{"type":"summary_text","text":""},{"type":"summary_text","text":" "}],"content":[{"type":"reasoning_text","text":"C"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "C"}}) {
		t.Fatalf("P1 deltas = %+v", got)
	}

	// P2: unemitted OpenAI content snapshot replaces candidate before done.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_text.delta", Data: `{"output_index":0,"item_id":"p2","content_index":0,"delta":"raw"}`},
		{Type: "response.reasoning_text.done", Data: `{"output_index":0,"item_id":"p2","content_index":0,"text":"replaced"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"p2","content":[{"type":"reasoning_text","text":"replaced"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "replaced"}}) {
		t.Fatalf("P2 deltas = %+v", got)
	}

	// P3: replacing unemitted part 2 after part 0 emitted does not taint preview.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"p3","summary_index":0,"delta":"A"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"p3","summary_index":2,"delta":"draft"}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"p3","summary_index":2,"text":"final"}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"p3","summary_index":0,"text":"A"}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"p3","summary_index":1,"text":"B"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: "\n\nB\n\nfinal"},
	}) {
		t.Fatalf("P3 deltas = %+v", got)
	}

	// P5: failed first emit must not lock source or advance cursor, allowing source switch on done.
	state := newTestResponsesState(llm.ProtocolResponses)
	boom := errors.New("boom")
	if failErr := state.handleEvent(sse.Event{
		Type: "response.reasoning_summary_text.delta",
		Data: `{"output_index":0,"item_id":"p5","summary_index":0,"delta":"sum"}`,
	}, nil, func(llm.StreamEvent) error { return boom }); !errors.Is(failErr, boom) {
		t.Fatalf("P5 expected boom, got %v", failErr)
	}
	var retried []llm.StreamEvent
	if retryErr := state.handleEvent(sse.Event{
		Type: "response.output_item.done",
		Data: `{"output_index":0,"item":{"type":"reasoning","id":"p5","summary":[{"type":"summary_text","text":""}],"content":[{"type":"reasoning_text","text":"fallback"}]}}`,
	}, nil, func(ev llm.StreamEvent) error { retried = append(retried, ev); return nil }); retryErr != nil {
		t.Fatal(retryErr)
	}
	if got := reasoningDeltasOf(retried); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "fallback"}}) {
		t.Fatalf("P5 deltas = %+v", got)
	}

	// P6: response.reasoning_summary_part.done tails missing bytes and releases following part.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"p6","summary_index":0,"delta":"A"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"p6","summary_index":1,"delta":"C"}`},
		{Type: "response.reasoning_summary_part.done", Data: `{"output_index":0,"item_id":"p6","summary_index":0,"part":{"type":"summary_text","text":"AB"}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: "B\n\nC"},
	}) {
		t.Fatalf("P6 deltas = %+v", got)
	}
}

func TestResponsesTerminalReconciliationPreviewInvariants(t *testing.T) {
	t.Parallel()

	// T1: DeepSeek omitted reasoning [r0,m1,r2] -> [m1,r2] must not re-emit r2 preview (with or without r2 ID).
	for name, r2 := range map[string]string{
		"named":   `{"type":"reasoning","id":"r2","content":[{"type":"reasoning_text","text":"two"}]}`,
		"unnamed": `{"type":"reasoning","content":[{"type":"reasoning_text","text":"two"}]}`,
	} {
		events, omErr := runResponsesEvents(t, llm.ProtocolDeepSeekResponses, []sse.Event{
			{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r0","content":[{"type":"reasoning_text","text":"zero"}]}}`},
			{Type: "response.output_item.done", Data: `{"output_index":1,"item":{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"msg"}]}}`},
			{Type: "response.output_item.done", Data: `{"output_index":2,"item":` + r2 + `}`},
			{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"msg"}]},` + r2 + `]}}`},
		})
		if omErr != nil {
			t.Fatalf("T1 (%s): %v", name, omErr)
		}
		if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
			{OutputIndex: 0, Text: "zero"},
			{OutputIndex: 2, Text: "two"},
		}) {
			t.Fatalf("T1 (%s) deltas = %+v", name, got)
		}
	}

	// T2: done("A") -> incomplete("AB") tails only "B" on original closed slot.
	events, err := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"A"}]}}`},
		{Type: "response.incomplete", Data: `{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"AB"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: "B"},
	}) {
		t.Fatalf("T2 deltas = %+v", got)
	}

	// T3: truncated function_call before reasoning keeps pre-filter original index 1.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"r0","delta":"zero"}`},
		{Type: "response.incomplete", Data: `{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","id":"fc","call_id":"c1","name":"ls","arguments":"{"},{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"one"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "zero"},
		{OutputIndex: 1, Text: "one"},
	}) {
		t.Fatalf("T3 deltas = %+v", got)
	}

	// T4a: completed without output does not flush pure unemitted candidate.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_text.delta", Data: `{"output_index":0,"item_id":"cand","content_index":0,"delta":"unemitted"}`},
		{Type: "response.completed", Data: `{"response":{"status":"completed"}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); len(got) != 0 {
		t.Fatalf("T4a completed without output flushed unemitted candidate: %+v", got)
	}

	// T4b: incomplete without output flushes open slots in ascending slot order.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_text.delta", Data: `{"output_index":2,"item_id":"r2","content_index":0,"delta":"two"}`},
		{Type: "response.reasoning_text.delta", Data: `{"output_index":0,"item_id":"r0","content_index":0,"delta":"zero"}`},
		{Type: "response.incomplete", Data: `{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "zero"},
		{OutputIndex: 2, Text: "two"},
	}) {
		t.Fatalf("T4b incomplete without output deltas = %+v", got)
	}
}

func TestResponsesReasoningSummaryConflictAndClosedAndMixedIdentity(t *testing.T) {
	t.Parallel()

	// Unemitted whitespace summary replaced by non-blank summary emits Summary and never falls back to raw content.
	events, err := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_text.delta", Data: `{"output_index":0,"item_id":"rs_s1","content_index":0,"delta":"raw"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_s1","summary_index":0,"delta":" "}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_s1","summary":[{"type":"summary_text","text":"Summary"}],"content":[{"type":"reasoning_text","text":"raw"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "Summary"}}) {
		t.Fatalf("summary replacement deltas = %+v", got)
	}

	// Emitted summary followed by conflicting summary stops preview without falling back to content.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_text.delta", Data: `{"output_index":0,"item_id":"rs_s2","content_index":0,"delta":"raw"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rs_s2","summary_index":0,"delta":"S"}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rs_s2","summary_index":0,"text":"conflict"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rs_s2","summary":[{"type":"summary_text","text":"conflict"}],"content":[{"type":"reasoning_text","text":"raw"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "S"}}) {
		t.Fatalf("conflicting emitted summary fell back to content: %+v", got)
	}

	// Closed reasoning item ignores late deltas and does not re-emit on completed.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"A"}]}}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"r1","summary_index":0,"delta":"B"}`},
		{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"A"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "A"}}) {
		t.Fatalf("closed item accepted late delta: %+v", got)
	}

	// Mixed identity (unindexed named added + indexed unnamed delta + indexed named done) emits only A and B without duplicating AB.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.output_item.added", Data: `{"item":{"type":"reasoning","id":"r1"}}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"summary_index":0,"delta":"A"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"AB"}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 1, Text: "A"},
		{OutputIndex: 1, Text: "B"},
	}) {
		t.Fatalf("mixed identity deltas = %+v", got)
	}

	// Both-emitted mixed-identity message deltas must continue appending on the unified native slot without drops.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.output_text.delta", Data: `{"item_id":"m1","delta":"A"}`},
		{Type: "response.output_text.delta", Data: `{"output_index":0,"delta":"B"}`},
		{Type: "response.output_text.delta", Data: `{"item_id":"m1","output_index":0,"delta":"C"}`},
		{Type: "response.output_text.delta", Data: `{"item_id":"m1","output_index":0,"delta":"D"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	var texts []llm.TextDeltaEvent
	for _, ev := range events {
		if d, ok := ev.(llm.TextDeltaEvent); ok {
			texts = append(texts, d)
		}
	}
	if !slices.Equal(texts, []llm.TextDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 1, Text: "B"},
		{OutputIndex: 1, Text: "C"},
		{OutputIndex: 1, Text: "D"},
	}) {
		t.Fatalf("both-emitted mixed-identity message deltas = %+v", texts)
	}
}

func TestResponsesRound2ConvergenceInvariants(t *testing.T) {
	t.Parallel()

	// P1-1: reserve exact terminal slot hits before greedily binding unmatched plans.
	events, err := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"r1","delta":"B"}`},
		{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"A"}]},{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"BC"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "B"},
		{OutputIndex: 1, Text: "A"},
		{OutputIndex: 0, Text: "C"},
	}) {
		t.Fatalf("P1-1 deltas = %+v", got)
	}

	// P1-2: authoritative output_item.done drops unemitted buffered part 2 deleted by upstream.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"r_auth","summary_index":0,"delta":"A"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"r_auth","summary_index":2,"delta":"draft"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r_auth","summary":[{"type":"summary_text","text":"A"},{"type":"summary_text","text":"B"}]}}`},
		{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"r_auth","summary":[{"type":"summary_text","text":"A"},{"type":"summary_text","text":"B"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: "\n\nB"},
	}) {
		t.Fatalf("P1-2 deltas = %+v", got)
	}

	// P2-1: unemitted whitespace candidate on same part during complementary merge must not taint emitted slot.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"r","summary_index":0,"delta":"A"}`},
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"summary_index":0,"delta":" "}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"item_id":"r","output_index":0,"summary_index":0,"text":"A B"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A B"}]}}`},
		{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A B"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: " B"},
	}) {
		t.Fatalf("P2-1 deltas = %+v", got)
	}

	// P2-2a: unindexed anonymous done("A") -> incomplete(["AB"]) tails only "B" on the same slot.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.output_item.done", Data: `{"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"A"}]}}`},
		{Type: "response.incomplete", Data: `{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"AB"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
		{OutputIndex: 0, Text: "B"},
	}) {
		t.Fatalf("P2-2a deltas = %+v", got)
	}

	// P2-2b: done(index=0, id="old") -> incomplete[0](id="new") must not append to the closed "old" slot.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"old","summary":[{"type":"summary_text","text":"A"}]}}`},
		{Type: "response.incomplete", Data: `{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning","id":"new","summary":[{"type":"summary_text","text":"AB"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
	}) {
		t.Fatalf("P2-2b deltas = %+v", got)
	}

	// P2-2c: tainted closed item must not bypass taint via incomplete terminal tailing.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"item_id":"rt","summary_index":0,"delta":"A"}`},
		{Type: "response.reasoning_summary_text.done", Data: `{"output_index":0,"item_id":"rt","summary_index":0,"text":"X"}`},
		{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"rt","summary":[{"type":"summary_text","text":"X"}]}}`},
		{Type: "response.incomplete", Data: `{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning","id":"rt","summary":[{"type":"summary_text","text":"AB"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "A"},
	}) {
		t.Fatalf("P2-2c deltas = %+v", got)
	}
}

func TestResponsesRound3CompositeConvergence(t *testing.T) {
	t.Parallel()

	// A: reserve both complementary slots so an unmatched earlier item cannot steal either slot.
	events, err := runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"r1","delta":"B"}`},
		{Type: "response.reasoning_summary_part.added", Data: `{"output_index":1,"summary_index":0,"part":{"type":"summary_text","text":""}}`},
		{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"A"}]},{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"BC"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "B"},
		{OutputIndex: 2, Text: "A"},
		{OutputIndex: 0, Text: "C"},
	}) {
		t.Fatalf("A deltas = %+v", got)
	}

	// B: merging an unemitted non-empty candidate on the same part pauses streaming until a snapshot resolves it.
	for _, tc := range []struct {
		name string
		tail []sse.Event
		want []llm.ReasoningDeltaEvent
	}{
		{
			name: "item done only",
			tail: []sse.Event{
				{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A B"}]}}`},
				{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A B"}]}]}}`},
			},
			want: []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "A"}, {OutputIndex: 0, Text: " B"}},
		},
		{
			name: "text done resolves ambiguity",
			tail: []sse.Event{
				{Type: "response.reasoning_summary_text.done", Data: `{"item_id":"r","output_index":0,"summary_index":0,"text":"A B"}`},
				{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A B"}]}}`},
				{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A B"}]}]}}`},
			},
			want: []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "A"}, {OutputIndex: 0, Text: " B"}},
		},
		{
			name: "part done resolves ambiguity",
			tail: []sse.Event{
				{Type: "response.reasoning_summary_part.done", Data: `{"item_id":"r","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":"A B"}}`},
				{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A B"}]}}`},
				{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A B"}]}]}}`},
			},
			want: []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "A"}, {OutputIndex: 0, Text: " B"}},
		},
		{
			name: "genuine prefix conflict taints preview",
			tail: []sse.Event{
				{Type: "response.reasoning_summary_text.done", Data: `{"item_id":"r","output_index":0,"summary_index":0,"text":"XYZ"}`},
				{Type: "response.output_item.done", Data: `{"output_index":0,"item":{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"XYZ"}]}}`},
				{Type: "response.completed", Data: `{"response":{"status":"completed","output":[{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"XYZ"}]}]}}`},
			},
			want: []llm.ReasoningDeltaEvent{{OutputIndex: 0, Text: "A"}},
		},
	} {
		seq := append([]sse.Event{
			{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"r","summary_index":0,"delta":"A"}`},
			{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":0,"summary_index":0,"delta":" "}`},
			{Type: "response.reasoning_summary_text.delta", Data: `{"item_id":"r","output_index":0,"summary_index":0,"delta":"B"}`},
		}, tc.tail...)
		bEvents, bErr := runResponsesEvents(t, llm.ProtocolResponses, seq)
		if bErr != nil {
			t.Fatalf("B (%s): %v", tc.name, bErr)
		}
		if got := reasoningDeltasOf(bEvents); !slices.Equal(got, tc.want) {
			t.Fatalf("B (%s) deltas = %+v, want %+v", tc.name, got, tc.want)
		}
	}

	// C: unindexed done fallback must honor reserved slots and exact native index compatibility.
	events, err = runResponsesEvents(t, llm.ProtocolResponses, []sse.Event{
		{Type: "response.reasoning_summary_text.delta", Data: `{"output_index":1,"item_id":"r","delta":"A"}`},
		{Type: "response.output_item.done", Data: `{"item":{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A"}]}}`},
		{Type: "response.incomplete", Data: `{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"AX"}]},{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"AB"}]}]}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasoningDeltasOf(events); !slices.Equal(got, []llm.ReasoningDeltaEvent{
		{OutputIndex: 1, Text: "A"},
		{OutputIndex: 0, Text: "AX"},
		{OutputIndex: 1, Text: "B"},
	}) {
		t.Fatalf("C deltas = %+v", got)
	}
}
