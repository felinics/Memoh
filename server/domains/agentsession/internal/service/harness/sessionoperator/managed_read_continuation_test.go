package sessionoperator

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clikit/readbody"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestManagedBodyAcrossParts(t *testing.T) {
	conversation := uuid.NewV7().String()
	reasoning := strings.Repeat("\u20ac", managedMaxFieldBytes)
	text := strings.Repeat("\x01", managedMaxFieldBytes) + strings.Repeat("\U0001f600", 20000)
	records := []domain.CommitRecord{
		{CommitIndex: 7, PartIndex: 0, CommitType: domain.CommitTypeWorkReasoning, Payload: domain.ReasoningPayload{
			VisibleText: reasoning, EncryptedContent: "private-replay",
		}},
		{CommitIndex: 7, PartIndex: 1, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{
			Call: domain.ToolCall{Name: "apply_patch", Arguments: []byte(`{"patch":"private-patch"}`)},
		}},
		{CommitIndex: 7, PartIndex: 2, CommitType: domain.CommitTypeAssistantMessageFinal, Payload: domain.AssistantFinalPayload{
			Signature: "private-signature",
		}},
		{CommitIndex: 7, PartIndex: 3, CommitType: domain.CommitTypeAssistantMessageFinal, Payload: domain.AssistantFinalPayload{
			Parts: []domain.MessagePart{
				{Type: domain.MessagePartTypeText, Text: text[:20]},
				{Type: domain.MessagePartTypeImage, StorageKey: "private-key"},
				{Type: domain.MessagePartTypeText, Text: text[20:]},
			},
		}},
	}
	parts := managedBodyParts(records)
	var gotReasoning, gotText strings.Builder
	for next, n := "7", 0; next != ""; n++ {
		if n > 20 {
			t.Fatal("body cursor did not terminate")
		}
		chunk := readManagedChunk(t, conversation, next, parts)
		switch {
		case chunk.Part == 0 && chunk.Field == "reasoning" && gotText.Len() == 0 && chunk.Offset == gotReasoning.Len():
			gotReasoning.WriteString(chunk.Data)
		case chunk.Part == 3 && chunk.Field == "text" && chunk.Offset == gotText.Len():
			gotText.WriteString(chunk.Data)
		default:
			t.Fatalf("unexpected part, field or offset: %d %s %d", chunk.Part, chunk.Field, chunk.Offset)
		}
		next = chunk.NextBody
	}
	if gotReasoning.String() != reasoning || gotText.String() != text {
		t.Fatal("reassembled bodies differ from visible history")
	}
}

func readManagedChunk(t *testing.T, conversation, token string, parts []readbody.Part) readbody.Chunk {
	t.Helper()
	cursor, err := readbody.Parse(token)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := managedBodyJSON(cursor, conversation, 0, parts)
	if err != nil || len(raw) > managedMaxReplyBytes || bytes.Contains(raw, []byte("private-")) {
		t.Fatalf("invalid managed reply: %d bytes, %v", len(raw), err)
	}
	var chunk readbody.Chunk
	if err := json.Unmarshal(raw, &chunk); err != nil {
		t.Fatal(err)
	}
	if chunk.Commit != 7 || chunk.Revision != 0 || chunk.Data == "" || len(chunk.Data) > managedMaxFieldBytes || !utf8.ValidString(chunk.Data) {
		t.Fatal("invalid body chunk")
	}
	return chunk
}

func TestManagedBodyPreviewStopsAtFieldEnd(t *testing.T) {
	conversation := uuid.NewV7().String()
	text := strings.Repeat("a", managedMaxFieldBytes-1) + "\U0001f600" + strings.Repeat("b", managedMaxFieldBytes)
	item := managedRecord{Pos: &managedPosition{CommitIndex: 7, PartIndex: 4}, Text: text}
	item.previewBody(conversation, 0)
	raw, err := managedHistoryRecordsJSON(op.HistoryHead{}, []managedRecord{item}, nil, false)
	if err != nil || len(raw) > managedMaxReplyBytes || !bytes.Contains(raw, []byte(`"next_body"`)) {
		t.Fatalf("preview missing cursor: %v", err)
	}
	if item.Text != text[:managedMaxFieldBytes-1] {
		t.Fatal("preview split a rune or added a display suffix")
	}
	parts := []readbody.Part{{Index: 4, Field: "text", Text: text}, {Index: 5, Field: "text", Text: "another item"}}
	second := readManagedChunk(t, conversation, item.NextBody, parts)
	last := readManagedChunk(t, conversation, second.NextBody, parts)
	if last.NextBody != "" || item.Text+second.Data+last.Data != text {
		t.Fatal("preview continuation lost or repeated data")
	}
	cursor, err := readbody.Parse(item.NextBody)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := managedBodyJSON(cursor, conversation, 1, parts); err == nil || data != nil {
		t.Fatal("read crossed a revert")
	}
	if data, err := managedBodyJSON(cursor, uuid.NewV7().String(), 0, parts); err == nil || data != nil {
		t.Fatal("read crossed conversations")
	}
	for _, invalid := range [][]readbody.Part{
		parts[1:],
		{{Index: 4, Text: item.Text}},
		{{Index: 4, Text: item.Text[1:] + "\U0001f600"}},
	} {
		if data, err := managedBodyJSON(cursor, conversation, 0, invalid); err == nil || data != nil {
			t.Fatal("accepted a missing part, exhausted field or mid-rune position")
		}
	}
}

func TestManagedReadRejectsOversizedSingleRecord(t *testing.T) {
	item := managedRecord{Tools: make([]managedTool, 8)}
	for i := range item.Tools {
		item.Tools[i].Result = strings.Repeat("x", managedMaxFieldBytes)
	}
	raw, err := managedHistoryRecordsJSON(op.HistoryHead{}, []managedRecord{item}, nil, false)
	if err != nil || len(raw) > managedMaxReplyBytes {
		t.Fatalf("expected truncated single record within budget: %d bytes, %v", len(raw), err)
	}
	if bytes.Contains(raw, []byte("xxxx")) {
		t.Fatal("truncated single record leaked tool result payload")
	}
	var page struct {
		Items []managedRecord `json:"items"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || !page.Items[0].Truncated || !strings.Contains(page.Items[0].Text, "8 tools") || len(page.Items[0].Tools) != 8 {
		t.Fatalf("unexpected truncated single record: %+v", page.Items)
	}
	if data, err := boundedManagedRead(raw, nil); err != nil || !bytes.Equal(data, raw) {
		t.Fatalf("rejected truncated history response: %d bytes, %v", len(data), err)
	}
	oversized := bytes.Repeat([]byte("x"), managedMaxReplyBytes+1)
	if data, err := boundedManagedRead(oversized, nil); err == nil || data != nil {
		t.Fatal("returned an oversized history response")
	}
}
