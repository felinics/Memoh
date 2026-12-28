package domain_test

import (
	"encoding/json/jsontext"
	"reflect"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestSwitchSummaryValidation(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"type":"CompactionPoint.SwitchRepair","items":[{"message":{"role":"user","text":"pending"}}],"pending_items":1}`)
	payload, err := domain.UnmarshalCommitPayload(domain.CommitTypeCompactionPoint, raw)
	point, ok := payload.(domain.CompactionSwitchRepairPayload)
	if err != nil || !ok || point.HasSummary || point.PendingItems != 1 {
		t.Fatalf("legacy checkpoint = %+v, %v", payload, err)
	}
	point.HasSummary = true
	if _, _, err = domain.MarshalCommitPayload(point); err == nil {
		t.Fatal("accepted a summary overlapping the unanswered suffix")
	}
	point.PendingItems = 0
	point.ReplayBoundary = &domain.ReplayBoundary{Questions: []int{0}}
	if point.Validate() == nil {
		t.Fatal("accepted a legacy summary as an active question")
	}
	point.HasSummary = false
	if err = point.Validate(); err != nil {
		t.Fatalf("legacy questions may precede the pending suffix: %v", err)
	}
	point.HasSummary = true
	point.ReplayBoundary = nil
	for _, first := range []string{
		`{"message":{"role":"assistant","text":"answer"}}`,
		`{"message":{"role":"user","text":"answer","phase":"final"}}`,
		`{"reasoning":{"text":"thought"}}`,
		`{"portable_tool":true,"item":{"message":{"role":"user","text":"result"}}}`,
	} {
		point.Items[0] = jsontext.Value(first)
		if _, _, err = domain.MarshalCommitPayload(point); err == nil {
			t.Errorf("accepted non-summary prefix: %s", first)
		}
	}
}

func TestRetainedItemRoundTrip(t *testing.T) {
	t.Parallel()
	msg := llm.MessageItem{Role: llm.RoleUser, Text: "hello"}
	reason := llm.ReasoningItem{Text: "plan", Signature: "sig"}
	call := llm.ToolCallItem{CallID: "c1", Name: "read", Arguments: jsontext.Value(`{"a":1}`)}
	res := llm.ToolResultItem{CallID: "c1", Name: "read", Output: "ok"}
	unk := llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"message","content":[{"type":"input_image"}]}`)}
	toolSrc := &domain.ReplaySourcePos{CommitIndex: 2, Kind: string(domain.CommitTypeWorkCompletedTool)}
	for _, tc := range []struct{ val, ptr domain.RetainedItem }{
		{domain.RetainedItem{Item: msg}, domain.RetainedItem{Item: &msg}},
		{domain.RetainedItem{Item: reason, Origin: "orig"}, domain.RetainedItem{Item: &reason, Origin: "orig"}},
		{domain.RetainedItem{Item: call}, domain.RetainedItem{Item: &call}},
		{domain.RetainedItem{Item: res}, domain.RetainedItem{Item: &res}},
		{domain.RetainedItem{Item: unk, StorageKeys: map[int]string{0: "img"}}, domain.RetainedItem{Item: &unk, StorageKeys: map[int]string{0: "img"}}},
		{domain.RetainedItem{Item: msg, PortableTool: true, SourcePos: toolSrc}, domain.RetainedItem{Item: &msg, PortableTool: true, SourcePos: toolSrc}},
	} {
		for _, in := range []domain.RetainedItem{tc.val, tc.ptr} {
			raw, err := domain.EncodeRetainedItem(in)
			if err != nil {
				t.Fatalf("encode %#v: %v", in, err)
			}
			got, err := domain.DecodeRetained(raw)
			if err != nil || !reflect.DeepEqual(got, tc.val) {
				t.Fatalf("round-trip %s: got %#v, want %#v, err %v", raw, got, tc.val, err)
			}
		}
	}
	var (
		nilMsg    *llm.MessageItem
		nilReason *llm.ReasoningItem
		nilCall   *llm.ToolCallItem
		nilRes    *llm.ToolResultItem
		nilUnk    *llm.UnknownItem
	)
	for _, bad := range []domain.RetainedItem{
		{Item: nilMsg},
		{Item: nilReason},
		{Item: nilCall},
		{Item: nilRes},
		{Item: nilUnk},
		{Item: msg, StorageKeys: map[int]string{}},
		{Item: llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeImageURL}}}, StorageKeys: map[int]string{-1: "k"}},
		{Item: msg, Origin: "   "},
		{Item: msg, PortableTool: true, Origin: "orig"},
		{Item: msg, PortableTool: true, SourcePos: &domain.ReplaySourcePos{CommitIndex: 2, Kind: domain.PayloadTypeUserMessage}},
		{Item: msg, SourcePos: &domain.ReplaySourcePos{CommitIndex: 0, Kind: domain.PayloadTypeUserMessage}},
		{Item: msg, SourcePos: &domain.ReplaySourcePos{CommitIndex: 1, Slot: -1, Kind: domain.PayloadTypeUserMessage}},
		{Item: msg, SourcePos: &domain.ReplaySourcePos{CommitIndex: 1, Kind: "unknown.kind"}},
	} {
		if raw, err := domain.EncodeRetainedItem(bad); err == nil {
			t.Errorf("encoded invalid %+v: %s", bad, raw)
		}
	}
	for _, raw := range []string{
		`null`,
		`{"message":null}`,
		`{"message":{"role":"user","text":"hi","extra":1}}`,
		`{"message":{"role":"user","text":"hi"},"extra":1}`,
		`{"item":{"message":{"role":"user","text":"hi"}}}`,
		`{"item":{"message":{"role":"user","text":"hi"}},"origin":"   "}`,
		`{"item":{"message":{"role":"user","text":"hi"}},"origin":null}`,
		`{"item":{"message":{"role":"user","text":"hi"}},"portable_tool":false}`,
		`{"item":{"message":{"role":"user","text":"hi"}},"source_pos":null}`,
		`{"item":{"message":{"role":"user","text":"hi"}},"storage_keys":null}`,
		`{"item":{"message":{"role":"user","text":"hi"}},"storage_keys":{}}`,
		`{"item":{"message":{"role":"user","parts":[{"type":"image_url"}]}},"storage_keys":{"01":"k"}}`,
		`{"item":{"message":{"role":"user","parts":[{"type":"image_url"}]}},"storage_keys":{"-1":"k"}}`,
		`{"item":{"message":{"role":"user","parts":[{"type":"image_url"}]}},"storage_keys":{"0":" "}}`,
		`{"item":{"message":{"role":"user","parts":[{"type":"image_url"}]}},"storage_keys":{"0":null}}`,
	} {
		if _, err := domain.DecodeRetained(jsontext.Value(raw)); err == nil {
			t.Errorf("accepted invalid retained JSON: %s", raw)
		}
	}
}
