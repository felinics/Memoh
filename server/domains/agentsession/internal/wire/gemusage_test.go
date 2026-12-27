package wire

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"testing"

	"github.com/tmaxmax/go-sse"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestGeminiInteractionsUsage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, usage, want string }{
		{"empty snapshot", "", `{}`},
		{"invalid counts", `"total_input_tokens":-1,"total_output_tokens":7,"total_thought_tokens":-1,"total_tokens":-1`, `{"output_tokens":7}`},
		{
			"reported total", `"total_input_tokens":10,"total_output_tokens":7,"total_thought_tokens":3,"total_tokens":24`,
			`{"input_tokens":10,"output_tokens":10,"reasoning_tokens":3,"total_tokens":24}`,
		},
		{"missing input", `"total_output_tokens":7,"total_thought_tokens":3`, `{"output_tokens":10,"reasoning_tokens":3}`},
		{"missing output", `"total_input_tokens":10,"total_thought_tokens":3`, `{"input_tokens":10,"reasoning_tokens":3}`},
		{"missing thoughts", `"total_input_tokens":10,"total_output_tokens":7`, `{"input_tokens":10,"output_tokens":7,"total_tokens":17}`},
		{
			"zero visible", `"total_input_tokens":0,"total_output_tokens":0,"total_thought_tokens":3`,
			`{"input_tokens":0,"output_tokens":3,"reasoning_tokens":3,"total_tokens":3}`,
		},
		{"zero counts", `"total_output_tokens":0,"total_thought_tokens":0,"total_tokens":0`, `{"output_tokens":0,"reasoning_tokens":0,"total_tokens":0}`},
		{"output overflow", `"total_input_tokens":0,"total_output_tokens":9223372036854775807,"total_thought_tokens":1`, `{"input_tokens":0,"reasoning_tokens":1}`},
		{
			"total overflow", `"total_input_tokens":9223372036854775807,"total_output_tokens":0,"total_thought_tokens":1`,
			`{"input_tokens":9223372036854775807,"output_tokens":1,"reasoning_tokens":1}`,
		},
	} {
		var state geminiInteractionsState
		snapshot := sse.Event{Type: "interaction.status_update", Data: `{"usage":{` + tc.usage + `}}`}
		for range 2 {
			if err := state.handleEvent(snapshot, func(llm.StreamEvent) error { return nil }); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
		}
		got, err := json.Marshal(state.usage())
		if err != nil || !domain.JSONValuesEqualLossless(got, jsontext.Value(tc.want)) {
			t.Errorf("%s: usage = %s, want %s (err: %v)", tc.name, got, tc.want, err)
		}
	}
}

func TestGeminiInteractionsOrderedContent(t *testing.T) {
	t.Parallel()

	state := geminiInteractionsState{
		steps:            make(map[int]*geminiInteractStepState),
		completedItems:   make(map[int]llm.InputItem),
		completedIndices: make(map[int]bool),
	}
	var events []llm.StreamEvent
	for _, ev := range []sse.Event{
		{Type: "step.start", Data: `{"index":0,"step":{"type":"thought","summary":"plan","signature":"sig"}}`},
		{Type: "step.start", Data: `{"index":1,"step":{"type":"model_output","signature":"out","content":[{"text":"A"},{"type":"image","uri":"https://example.com/a"},{"text":"B"}]}}`},
		{Type: "step.delta", Data: `{"index":1,"delta":{"type":"text","text":"C"}}`},
		{Type: "step.delta", Data: `{"index":1,"delta":{"type":"text_annotation_delta","annotations":[{"id":1}]}}`},
		{Type: "step.stop", Data: `{"index":1}`},
		{Type: "step.stop", Data: `{"index":0}`},
	} {
		if err := state.handleEvent(ev, func(event llm.StreamEvent) error {
			events = append(events, event)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(events) != 5 || events[0] != (llm.ReasoningDeltaEvent{OutputIndex: 0, Text: "plan"}) ||
		events[1] != (llm.TextDeltaEvent{OutputIndex: 1, Text: "AB"}) || events[2] != (llm.TextDeltaEvent{OutputIndex: 1, Text: "C"}) ||
		events[3] != (llm.OutputItemEvent{Item: llm.ReasoningItem{Text: "plan", Signature: "sig"}}) {
		t.Fatalf("unexpected stream: %+v", events)
	}
	output, ok := events[4].(llm.OutputItemEvent)
	item, native := output.Item.(llm.UnknownItem)
	wantRaw := jsontext.Value(`{"type":"model_output","signature":"out","content":[{"type":"text","text":"A"},{"type":"image","uri":"https://example.com/a"},{"type":"text","text":"BC","annotations":[{"id":1}]}]}`)
	wantParts := []llm.ContentPart{
		{Type: llm.ContentPartTypeText, Text: "A"},
		{Type: llm.ContentPartTypeImageURL, URL: "https://example.com/a"},
		{Type: llm.ContentPartTypeText, Text: "BC"},
	}
	if !ok || !native || item.Text != "ABC" || !slices.Equal(item.Parts, wantParts) || !domain.JSONValuesEqualLossless(item.Raw, wantRaw) {
		t.Fatalf("unexpected model output: %+v, raw: %s", events[4], item.Raw)
	}
}

func TestGeminiThoughtConcatenatesPartsAndDeltas(t *testing.T) {
	t.Parallel()

	state := geminiInteractionsState{
		steps:            make(map[int]*geminiInteractStepState),
		completedItems:   make(map[int]llm.InputItem),
		completedIndices: make(map[int]bool),
	}
	var deltas []llm.ReasoningDeltaEvent
	var items []llm.InputItem
	emit := func(ev llm.StreamEvent) error {
		switch e := ev.(type) {
		case llm.ReasoningDeltaEvent:
			deltas = append(deltas, e)
		case llm.OutputItemEvent:
			items = append(items, e.Item)
		}
		return nil
	}
	for _, ev := range []sse.Event{
		{Type: "step.start", Data: `{"index":0,"step":{"type":"thought","content":[{"type":"text","text":"raw"},{"type":"image","uri":"https://example.com/x"},{"text":"tail"}]}}`},
		{Type: "step.delta", Data: `{"index":0,"delta":{"type":"thought_summary","text":"-more"}}`},
		{Type: "step.delta", Data: `{"index":0,"delta":{"type":"thought_signature","signature":"sig"}}`},
		{Type: "step.stop", Data: `{"index":0}`},
	} {
		if err := state.handleEvent(ev, emit); err != nil {
			t.Fatal(err)
		}
	}
	wantDeltas := []llm.ReasoningDeltaEvent{
		{OutputIndex: 0, Text: "raw\n\ntail"},
		{OutputIndex: 0, Text: "-more"},
	}
	if !slices.Equal(deltas, wantDeltas) {
		t.Fatalf("deltas = %+v, want %+v", deltas, wantDeltas)
	}
	if len(items) != 1 {
		t.Fatalf("items = %+v, want 1 item", items)
	}
	got, ok := items[0].(llm.ReasoningItem)
	if !ok || got.Text != "raw\n\ntail-more" || got.Signature != "sig" {
		t.Fatalf("unexpected thought item: %+v", items[0])
	}
}
