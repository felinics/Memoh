package domain_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func trimRaw(t *testing.T, ref domain.RetainedItem) jsontext.Value {
	t.Helper()
	raw, err := domain.EncodeRetainedItem(ref)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// The envelope is extensible. Its nested records are closed, and an absent
// prefix (legacy) and a present empty history must remain distinguishable.
func TestHandoffEncodingDomain(t *testing.T) {
	t.Parallel()
	const envelope = `{"type":"CompactionPoint.Handoff","through_commit_index":2,"future":true`
	const empty = `,"prefix":{"items":[]},"replay_boundary":{}`
	decode := func(body string) (domain.CommitPayload, error) {
		return domain.UnmarshalCommitPayload(domain.CommitTypeCompactionPoint, []byte(envelope+body+`}`))
	}
	for _, body := range []string{``, empty, `,"prefix":{"items":[{"kind":"legacy","text":"a"}]},"replay_boundary":{}`} {
		v, err := decode(body)
		p, ok := v.(domain.CompactionHandoffPayload)
		if err != nil || !ok || (p.Prefix != nil) != (body != "") || p.Prefix != nil && (p.Prefix.Items == nil || p.ReplayBoundary == nil) {
			t.Fatalf("presence not preserved for %s: %+v, %v", body, v, err)
		}
	}
	for _, body := range []string{
		`,"prefix":null`, `,"prefix":{"items":[]}`, empty + `,"summary":"s"`, empty + `,"pending_items":1`,
		strings.Replace(empty, `"items":[]`, ``, 1), strings.Replace(empty, `[]`, `null`, 1),
		strings.Replace(empty, `[]`, `[],"items":[]`, 1), strings.Replace(empty, `{}`, `null`, 1),
		strings.Replace(empty, `{}`, `{"questions":[null]}`, 1) + `,"pending_items":1,"retained_items":[{"message":{"role":"user","text":"q"}}]`,
		strings.Replace(empty, `{}`, `{"future":1}`, 1), strings.Replace(empty, `[]`, `[],"future":1`, 1),
	} {
		if _, err := decode(body); err == nil {
			t.Errorf("accepted ambiguous boundary %s", body)
		}
	}
	for _, field := range []string{`"source_pos":null`, `"parts":null`, `"prompt":"private"`, `"text":null`} {
		content := `"text":"a"`
		if field == `"text":null` {
			content = `"parts":[{"type":"text","text":"a"}]`
		}
		leaf := `[{"kind":"legacy",` + content + `,` + field + `}]`
		if _, err := decode(strings.Replace(empty, `[]`, leaf, 1)); err == nil {
			t.Errorf("accepted invalid leaf %s", leaf)
		}
	}
}

// For every cut, questions are an ordered subset of user positions excluding
// notes. Only legacy checkpoints can refer to already consumed questions.
func TestBoundaryIsAnOrderedPartition(t *testing.T) {
	t.Parallel()
	user := llm.MessageItem{Role: llm.RoleUser, Text: "q"}
	q := trimRaw(t, domain.RetainedItem{Item: user})
	final := llm.UnknownItem{Protocol: llm.ProtocolGeminiInteractions, Raw: jsontext.Value(`{"type":"model_output"}`)}
	media := trimRaw(t, domain.RetainedItem{
		Item:        llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeFile, MediaType: "audio"}}},
		StorageKeys: map[int]string{0: "key"}, SourcePos: &domain.ReplaySourcePos{CommitIndex: 3, Kind: domain.PayloadTypeUserMessage},
	})
	items := []jsontext.Value{trimRaw(t, domain.RetainedItem{Item: final}), q, q, q, q}
	p := domain.CompactionHandoffPayload{ThroughCommitIndex: 5, RetainedItems: items}
	for _, prefix := range []*domain.TrimCompactionPrefix{nil, {Items: []domain.TrimHistoryItem{}}} {
		p.Prefix = prefix
		for cut := 0; cut <= len(items); cut++ {
			p.PendingSuffix = domain.PendingSuffix{PendingItems: len(items) - cut, ReplayBoundary: &domain.ReplayBoundary{}}
			// Rotate the keyed question with the suffix, never into its progress slot.
			items[1], items[2] = q, q
			if cut == 0 {
				items[2] = media
			} else {
				items[1] = media
			}
			if cut+1 < len(items) {
				p.ProgressOffsets, p.PendingItems = []int{1}, p.PendingItems-1
			}
			eligible := func(i int) bool {
				return i > 0 && i < len(items) && i != cut+1 && (prefix == nil || i >= cut)
			}
			for i := -1; i <= len(items); i++ {
				for j := -1; j <= len(items); j++ {
					p.ReplayBoundary.Questions = []int{i, j}
					want := i < j && eligible(i) && eligible(j)
					if err := p.Validate(); (err == nil) != want {
						t.Fatalf("prefix=%t cut=%d questions=%v: want valid=%t, got %v", prefix != nil, cut, p.ReplayBoundary.Questions, want, err)
					}
				}
				p.ReplayBoundary = &domain.ReplayBoundary{NativeFinals: []int{i}}
				if err := p.Validate(); (err == nil) != (i == 0 && cut > 0) {
					t.Fatalf("cut=%d native final=%d: %v", cut, i, err)
				}
				p.ReplayBoundary = &domain.ReplayBoundary{}
			}
		}
	}
	p.PendingSuffix = domain.PendingSuffix{PendingItems: 1, ReplayBoundary: &domain.ReplayBoundary{Failed: true}}
	if p.Validate() == nil {
		t.Fatal("failure without a question")
	}
	p.ReplayBoundary.Questions = []int{len(items) - 1}
	p.ReplayBoundary.NativeFinals = []int{0, 0}
	if p.Validate() == nil {
		t.Fatal("duplicate final")
	}
	p.ReplayBoundary.NativeFinals = []int{0}
	for _, kind := range []string{string(domain.CommitTypeAssistantMessageFinal), string(domain.CommitTypeWorkUnknown)} {
		items[0] = trimRaw(t, domain.RetainedItem{Item: final, SourcePos: &domain.ReplaySourcePos{CommitIndex: 1, Kind: kind}})
		if (p.Validate() == nil) != (kind == string(domain.CommitTypeAssistantMessageFinal)) {
			t.Errorf("final identity changed for %s", kind)
		}
	}
	items[0] = trimRaw(t, domain.RetainedItem{Item: final})
	for _, ref := range []domain.RetainedItem{
		{Item: llm.MessageItem{Role: llm.RoleUser, ID: "id", Text: "q"}},
		{Item: llm.MessageItem{Role: llm.RoleUser, Signature: "sig", Text: "q"}},
		{Item: llm.MessageItem{Role: llm.RoleUser, Phase: llm.MessagePhaseFinal, Text: "q"}},
		{Item: llm.MessageItem{Role: llm.RoleDeveloper, Text: "q"}},
		{Item: user, Origin: "origin"},
		{Item: user, PortableTool: true},
		{Item: final},
		{Item: user, SourcePos: &domain.ReplaySourcePos{CommitIndex: 4, Kind: domain.PayloadTypeTurnAborted}},
	} {
		items[len(items)-1] = trimRaw(t, ref)
		if p.Validate() == nil {
			t.Errorf("non-question accepted: %+v", ref)
		}
	}
}

func TestValidQuestionEventInputs(t *testing.T) {
	t.Parallel()
	lead := trimRaw(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, Text: "lead"}})
	for _, kind := range []string{
		domain.PayloadTypeSchedule,
		domain.PayloadTypeImEvent,
		domain.PayloadTypeExecutionUpdated,
		domain.PayloadTypeDynamicEventObserved,
	} {
		src := &domain.ReplaySourcePos{CommitIndex: 2, Kind: kind}
		valid := domain.RetainedItem{
			Item:      llm.MessageItem{Role: llm.RoleUser, Text: "input"},
			SourcePos: src,
		}
		if !valid.ValidQuestion(false) || !valid.ValidQuestion(true) {
			t.Fatalf("%s valid input rejected", kind)
		}
		okCheckpoint := domain.CompactionHandoffPayload{
			ThroughCommitIndex: 1,
			Prefix:             &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}},
			RetainedItems:      []jsontext.Value{trimRaw(t, valid)},
			PendingItems:       1,
			ReplayBoundary:     &domain.ReplayBoundary{Questions: []int{0}},
		}
		if err := okCheckpoint.Validate(); err != nil {
			t.Fatalf("%s valid checkpoint rejected: %v", kind, err)
		}
		for _, bad := range []domain.RetainedItem{
			{Item: llm.MessageItem{Role: llm.RoleUser, Text: " \t\n"}, SourcePos: src},
			{Item: llm.MessageItem{Role: llm.RoleDeveloper, Text: "input"}, SourcePos: src},
			{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "input"}, SourcePos: src},
		} {
			if bad.ValidQuestion(false) || bad.ValidQuestion(true) {
				t.Errorf("%s invalid question accepted: %+v", kind, bad)
			}
		}
		for _, meta := range []domain.RetainedItem{
			{Item: llm.MessageItem{Role: llm.RoleUser, ID: "id", Text: "input"}, SourcePos: src},
			{Item: llm.MessageItem{Role: llm.RoleUser, Signature: "sig", Text: "input"}, SourcePos: src},
			{Item: llm.MessageItem{Role: llm.RoleUser, Phase: llm.MessagePhaseFinal, Text: "input"}, SourcePos: src},
			{Item: llm.MessageItem{Role: llm.RoleUser, Text: "input"}, Origin: "origin", SourcePos: src},
		} {
			if !meta.ValidQuestion(false) || meta.ValidQuestion(true) {
				t.Errorf("%s transport metadata check failed: %+v", kind, meta)
			}
		}
		asProgress := domain.CompactionHandoffPayload{
			ThroughCommitIndex: 1,
			Prefix:             &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}},
			RetainedItems:      []jsontext.Value{lead, trimRaw(t, valid)},
			PendingItems:       1,
			ProgressOffsets:    []int{1},
			ReplayBoundary:     &domain.ReplayBoundary{Questions: []int{1}},
		}
		if err := asProgress.Validate(); err == nil || !strings.Contains(err.Error(), "invalid replay question") {
			t.Fatalf("%s progress offset accepted as question: %v", kind, err)
		}
	}
}

func TestHistoryIsAnInertRoundTrip(t *testing.T) {
	t.Parallel()
	items := []domain.TrimHistoryItem{
		{
			Kind: domain.PayloadTypeUserMessage,
			Parts: []llm.ContentPart{
				{Type: llm.ContentPartTypeText, Text: "caption"},
				{Type: llm.ContentPartTypeFile, MediaType: "video"},
			},
			StorageKeys: map[int]string{1: "key"},
			SourcePos:   &domain.ReplaySourcePos{CommitIndex: 1, Kind: domain.PayloadTypeUserMessage},
		},
		{
			Kind: domain.PayloadTypeImEvent,
			Parts: []llm.ContentPart{
				{Type: llm.ContentPartTypeText, Text: "origin"},
				{Type: llm.ContentPartTypeFile},
			},
			StorageKeys: map[int]string{1: "event-key"},
			SourcePos:   &domain.ReplaySourcePos{CommitIndex: 2, Kind: domain.PayloadTypeImEvent},
		},
		{Kind: string(domain.CommitTypeWorkCompletedTool), ToolName: "apply_patch"},
		{Kind: string(domain.CommitTypeWorkCompletedTool), ToolName: "spawn_script", ToolTitle: "Run unit tests"},
		{Kind: domain.PayloadTypeSubagentCompleted, Outcome: domain.CompletionOutcomeFailure},
		{Kind: domain.PayloadTypeProgressNote, Text: domain.LegacyRevertNoticeText},
		{Kind: domain.PayloadTypeProgressNote, Text: "note"},
		{Kind: domain.PayloadTypeSchedule, Text: "schedule"},
		{Kind: domain.PayloadTypeAskUserAnswered, Text: "answer"},
		{Kind: domain.PayloadTypeSubagentAsk, Text: "ask"},
		{Kind: domain.PayloadTypeSubagentCreated, Text: "child"},
		{Kind: string(domain.CommitTypeAssistantMessageCommentary), Text: "comment"},
		{Kind: string(domain.CommitTypeAssistantMessageFinal), Text: "final"},
		{Kind: domain.TrimHistoryLegacy, Text: "legacy"},
	}
	for n := range len(items) + 1 {
		p := domain.CompactionHandoffPayload{
			ThroughCommitIndex: int64(len(items)),
			Prefix:             &domain.TrimCompactionPrefix{Items: items[:n]},
			ReplayBoundary:     &domain.ReplayBoundary{},
		}
		ct, raw, err := domain.MarshalCommitPayload(p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := domain.UnmarshalCommitPayload(ct, raw)
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("round trip changed prefix of length %d: %+v, %v", n, got, err)
		}
	}
	for _, bad := range []domain.TrimHistoryItem{
		{Kind: string(domain.CommitTypeWorkCompletedTool), ToolName: "unknown"},
		{Kind: string(domain.CommitTypeWorkCompletedTool), ToolName: "spawn_script", ToolTitle: "bad\ntitle"},
		{Kind: string(domain.CommitTypeWorkCompletedTool), ToolName: "spawn_script", ToolTitle: "  untrimmed  "},
		{Kind: string(domain.CommitTypeWorkCompletedTool), ToolName: "spawn_terminal", Text: "arguments"},
		{Kind: domain.PayloadTypeProgressNote, Text: "note", ToolTitle: "unexpected"},
		{Kind: domain.PayloadTypeSubagentCompleted, Text: "missing outcome"},
		{Kind: domain.PayloadTypeTurnAborted, Text: "control"},
		{Kind: domain.PayloadTypeImEvent},
		{Kind: domain.PayloadTypeImEvent, Text: "event", ToolTitle: "unexpected"},
		{Kind: domain.PayloadTypeUserMessage, Parts: items[0].Parts, StorageKeys: map[int]string{-1: "key"}},
		{Kind: domain.PayloadTypeUserMessage, Parts: items[0].Parts, StorageKeys: map[int]string{0: "key"}},
		{Kind: domain.PayloadTypeUserMessage, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeFile, URL: "temporary"}}, StorageKeys: map[int]string{0: "key"}},
		{Kind: domain.PayloadTypeUserMessage, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeFile, MediaType: "video", MIMEType: "audio/wav"}}, StorageKeys: map[int]string{0: "key"}},
	} {
		if bad.Validate() == nil {
			t.Errorf("non-inert history: %+v", bad)
		}
	}
}

func TestSourceSlotsInjectiveAndToolOwnershipFunctional(t *testing.T) {
	t.Parallel()
	call := domain.ReplaySourcePos{CommitIndex: 2, Kind: string(domain.CommitTypeSnapshotPendingTools), Group: "a", InstanceID: "i", ToolName: "await_event"}
	encode := func(src domain.ReplaySourcePos) jsontext.Value {
		return trimRaw(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, Text: "portable"}, PortableTool: true, SourcePos: &src})
	}
	for mask := range 64 {
		result := call
		result.Kind = string(domain.CommitTypeWorkCompletedTool)
		result.CommitIndex += int64(mask & 1)
		result.Slot = mask >> 1 & 1
		result.Group = []string{call.Group, "b"}[mask>>2&1]
		result.InstanceID = []string{call.InstanceID, "j"}[mask>>3&1]
		result.ToolName = []string{call.ToolName, "apply_patch"}[mask>>4&1]
		result.PartIndex = int32(mask >> 5)
		samePart := call.CommitIndex == result.CommitIndex && call.PartIndex == result.PartIndex
		want := (!samePart || call.Slot != result.Slot) && (!samePart || call.Group == result.Group) &&
			(call.InstanceID != result.InstanceID || call.Group == result.Group && call.ToolName == result.ToolName)
		// Moving a completed occurrence across the cut cannot reset its identity.
		p := domain.CompactionHandoffPayload{
			ThroughCommitIndex: result.CommitIndex, Prefix: &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}},
			RetainedItems: []jsontext.Value{encode(call), encode(result)}, ReplayBoundary: &domain.ReplayBoundary{},
		}
		for cut, src := range []domain.ReplaySourcePos{{}, call, result} {
			if cut > 0 {
				src.Kind = string(domain.CommitTypeWorkCompletedTool)
				p.Prefix.Items = append(p.Prefix.Items, domain.TrimHistoryItem{Kind: src.Kind, ToolName: src.ToolName, SourcePos: &src})
				p.RetainedItems = p.RetainedItems[1:]
			}
			if err := p.Validate(); (err == nil) != want {
				t.Fatalf("cut=%d sources=%+v/%+v valid=%t: %v", cut, call, result, want, err)
			}
		}
	}
	const pos = `"commit_index":1,"part_index":0,"slot":0,"kind":"IndexEvent.Steer.UserMessage"`
	for _, source := range []string{
		`null`, `{}`, `{` + strings.Replace(pos, `:1`, `:0`, 1) + `}`,
		`{` + strings.Replace(pos, `:0`, `:-1`, 1) + `}`, `{` + pos + `,"group":null}`, `{` + pos + `,"raw":{}}`,
	} {
		raw := jsontext.Value(`{"item":{"message":{"role":"user","text":"q"}},"source_pos":` + source + `}`)
		if _, err := domain.DecodeRetained(raw); err == nil {
			t.Errorf("accepted source %s", source)
		}
	}
}

func TestNoticeEncodingIsBijective(t *testing.T) {
	t.Parallel()
	const tag = `"type":"IndexEvent.NoSteer.ProgressNote",`
	for state, flag := range map[domain.NoticeState]string{domain.NoticeUnset: ``, domain.NoticeNormal: `,"system_notice":false`, domain.NoticeSystem: `,"system_notice":true`} {
		for _, text := range []string{"working", "History reverted.", "History reverted. ", "\"quoted\"\n\u8fdb\u5ea6"} {
			note := domain.ProgressNotePayload{Message: text, SystemNotice: state}
			body := fmt.Sprintf(`"message":%q%s`, text, flag)
			ct, raw, err := domain.MarshalCommitPayload(note)
			if err != nil || string(raw) != "{"+tag+body+"}" {
				t.Fatalf("non-canonical notice %+v: %s, %v", note, raw, err)
			}
			got, err := domain.UnmarshalCommitPayload(ct, raw)
			var direct domain.ProgressNotePayload
			if err != nil || got != note || json.Unmarshal(raw, &direct) != nil || direct != note {
				t.Fatalf("lost notice identity: %s", raw)
			}
			plain, err := json.Marshal(note)
			if err != nil || string(plain) != "{"+body+"}" {
				t.Fatalf("payload and envelope disagree: %s / %s", plain, raw)
			}
			keep := state == domain.NoticeNormal || state == domain.NoticeUnset && text != "History reverted."
			if note.ExcludedFromTrim() == keep || domain.IsRetainedNoSteerEvent(note) != keep {
				t.Fatalf("inconsistent membership: %s", raw)
			}
		}
	}
	for _, bad := range []string{`null`, `"false"`, `0`, `{}`, `[]`} {
		if _, err := domain.UnmarshalCommitPayload(domain.CommitTypeIndexEventNoSteer, []byte(`{`+tag+`"message":"x","system_notice":`+bad+`}`)); err == nil {
			t.Fatalf("accepted system_notice=%s", bad)
		}
	}
	for i := range 256 {
		s := domain.NoticeState(i)
		if slices.Contains([]domain.NoticeState{domain.NoticeUnset, domain.NoticeNormal, domain.NoticeSystem}, s) {
			continue
		}
		bad := domain.ProgressNotePayload{Message: "x", SystemNotice: s}
		_, _, registered := domain.MarshalCommitPayload(bad)
		_, direct := json.Marshal(bad)
		if bad.Validate() == nil || registered == nil || direct == nil {
			t.Fatalf("accepted undefined notice state %d", s)
		}
	}
}

func TestLegacyPendingSuffixBoundaryAndNativeNUL(t *testing.T) {
	t.Parallel()
	q := trimRaw(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, Text: "q"}})
	items := []jsontext.Value{q, q}
	// All legacy fields omitted stays nil (infer); explicit zero yields non-nil empty boundary.
	if b := (domain.PendingSuffix{}).EffectiveReplayBoundary(); b != nil {
		t.Fatalf("omitted legacy suffix returned %+v, want nil", b)
	}
	if b := (domain.PendingSuffix{UnansweredAt: new(0)}).EffectiveReplayBoundary(); b == nil || len(b.Questions) != 0 || b.Failed {
		t.Fatalf("explicit zero returned %+v, want non-nil empty", b)
	}
	// Positive 1-based legacy positions convert to 0-based, retaining both and Failed.
	legacy := domain.PendingSuffix{PendingItems: 1, UnansweredAt: new(1), PendingUserAt: 2, AfterFailure: true}
	want := &domain.ReplayBoundary{Questions: []int{0, 1}, Failed: true}
	if got := legacy.EffectiveReplayBoundary(); !reflect.DeepEqual(got, want) {
		t.Fatalf("EffectiveReplayBoundary() = %+v, want %+v", got, want)
	}
	// Legacy switch_prune and equivalent ReplayBoundary validate identically and round-trip JSON.
	pOld := domain.CompactionSwitchPrunePayload{Items: items, PendingSuffix: legacy}
	pNew := domain.CompactionSwitchPrunePayload{Items: items, PendingItems: 1, ReplayBoundary: want}
	if err := pOld.Validate(); err != nil {
		t.Fatalf("valid legacy switch_prune rejected: %v", err)
	}
	if err := pNew.Validate(); err != nil {
		t.Fatalf("equivalent replay_boundary rejected: %v", err)
	}
	if _, raw, err := domain.MarshalCommitPayload(domain.CompactionSwitchPrunePayload{Items: items, UnansweredAt: new(0)}); err != nil || !strings.Contains(string(raw), `"unanswered_at":0`) {
		t.Fatalf("explicit zero lost on marshal: %s, %v", raw, err)
	}
	// Reject contradictory, out-of-range, empty-anchor, and summary-question encodings.
	bad := []domain.CommitPayload{
		domain.CompactionSwitchPrunePayload{Items: items, PendingItems: 1, UnansweredAt: new(1), ReplayBoundary: &domain.ReplayBoundary{Questions: []int{0}}},
		domain.CompactionSwitchPrunePayload{Items: items, PendingItems: 1, AfterFailure: true, ReplayBoundary: &domain.ReplayBoundary{Questions: []int{1}}},
		domain.CompactionSwitchPrunePayload{Items: items, PendingItems: 1, PendingUserAt: 2, ReplayBoundary: &domain.ReplayBoundary{Questions: []int{1}}},
		domain.CompactionSwitchPrunePayload{Items: items, PendingItems: 1, AfterFailure: true, UnansweredAt: new(0)},
		domain.CompactionSwitchPrunePayload{Items: items, PendingItems: 1, PendingUserAt: 2},
		domain.CompactionSwitchPrunePayload{Items: items, PendingItems: 1, UnansweredAt: new(2), PendingUserAt: 2},
		domain.CompactionSwitchPrunePayload{Items: items, PendingItems: 1, UnansweredAt: new(3)},
		domain.CompactionSwitchPrunePayload{Items: items, PendingItems: 1, UnansweredAt: new(1), PendingUserAt: -1},
		domain.CompactionSwitchPrunePayload{Items: []jsontext.Value{trimRaw(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, ID: "id"}})}, PendingItems: 1, UnansweredAt: new(1)},
		domain.CompactionSwitchRepairPayload{HasSummary: true, Items: items, PendingItems: 1, UnansweredAt: new(1)},
		domain.CompactionSummaryPayload{Summary: "s", RetainedItems: items, PendingItems: 1, UnansweredAt: new(1), AfterFailure: true},
		domain.CompactionHandoffPayload{ThroughCommitIndex: 1, RetainedItems: items, PendingItems: 1, UnansweredAt: new(1), AfterFailure: true},
		domain.CompactionHandoffPayload{ThroughCommitIndex: 1, Prefix: &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}}, RetainedItems: items, PendingItems: 1, UnansweredAt: new(1)},
		domain.CompactionHandoffPayload{ThroughCommitIndex: 1, Prefix: &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}}, RetainedItems: items, PendingItems: 1, ReplayBoundary: &domain.ReplayBoundary{Questions: []int{1}}, AfterFailure: true},
	}
	for i, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("bad[%d] %T unexpectedly accepted: %+v", i, p, p)
		}
	}
	// Preserve native NUL rejection across DecodeRetained item kinds.
	for _, item := range []llm.InputItem{
		llm.MessageItem{Role: llm.RoleAssistant, Signature: "sig", Text: "a\x00b"},
		llm.MessageItem{Role: llm.RoleAssistant, Signature: "sig", Parts: []llm.ContentPart{{Type: llm.ContentPartTypeText, Text: "a\x00b"}}},
		llm.ReasoningItem{Signature: "sig", Text: "a\x00b"},
		llm.ToolCallItem{CallID: "c\x00", Name: "f", Arguments: jsontext.Value(`{}`)},
		llm.ToolResultItem{CallID: "c", Name: "f\x00", Output: "ok"},
		llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"k":"a\u0000b"}`)},
	} {
		if _, err := domain.EncodeRetainedItem(domain.RetainedItem{Item: item}); !errors.Is(err, domain.ErrNativeNUL) {
			t.Errorf("%T did not reject native NUL: %v", item, err)
		}
	}
}
