package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/prefix"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	anthPreSigned anthPre = iota
	anthPreEmptySigned
	anthPreRedacted
	anthPreCommentary
	anthPreServerTool
)

const (
	anthStepTool anthStepKind = iota
	anthStepCommentary
	anthStepFinal
)

type (
	anthPre      uint8
	anthStepKind uint8
	anthStep     struct {
		kind    anthStepKind
		pre     []anthPre
		callIdx int // tool slot within pre+call
		callID  string
		imgKey  string
		tag     string
	}
	anthExpected struct {
		items    []llm.InputItem
		portable map[string]bool // indexed by the unique name of each generated exchange
		urls     map[string]string
	}
)

func TestUsageBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		log  domain.ProviderRequestLogPayload
		want int64
	}{
		{domain.ProviderRequestLogPayload{OutputTokens: new(int64(5))}, 0},
		{domain.ProviderRequestLogPayload{InputTokens: new(int64(0)), OutputTokens: new(int64(5)), TotalTokens: new(int64(5))}, 0},
		{domain.ProviderRequestLogPayload{OutputTokens: new(int64(5)), TotalTokens: new(int64(9))}, 9},
		{domain.ProviderRequestLogPayload{InputTokens: new(int64(7)), OutputTokens: new(int64(5))}, 12},
		{domain.ProviderRequestLogPayload{InputTokens: new(int64(7)), TotalTokens: new(int64(10))}, 10},
		{domain.ProviderRequestLogPayload{InputTokens: new(int64(-1)), TotalTokens: new(int64(9))}, 0},
		{domain.ProviderRequestLogPayload{InputTokens: new(int64(math.MaxInt64)), OutputTokens: new(int64(1)), TotalTokens: new(int64(9))}, 0},
	} {
		if got, ok := usageBase(tc.log); got != tc.want || ok != (tc.want > 0) {
			t.Errorf("usageBase(%+v) = (%d, %t), want base %d", tc.log, got, ok, tc.want)
		}
	}
}

// A transparent checkpoint preserves the window even when every item looks
// identical and the processing cut separates two unanswered inputs.
func TestCheckpointProjectionIdentity(t *testing.T) {
	t.Parallel()
	s := switchStep()
	const size = 3
	for cut := range size + 1 {
		for mask := range 1 << (size + 1) {
			var w replayWindow
			for i := range size {
				w.items = append(w.items, llm.MessageItem{Role: llm.RoleUser, Text: "x"})
				if mask&(1<<i) != 0 {
					w.markInput(i + 1)
				}
				if i+1 == cut {
					w.setProcessed(cut)
				}
			}
			w.afterFailure = len(w.questions) > 0 && mask&(1<<size) != 0
			retained, err := new(mediaKeys).encodeRetained(w.items, 0)
			if err != nil {
				t.Fatal(err)
			}
			point := domain.CompactionHandoffPayload{
				ThroughCommitIndex: 1,
				Prefix:             &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}},
				RetainedItems:      retained,
				PendingSuffix:      w.trimBoundary(s.State),
			}
			if err = point.Validate(); err != nil {
				t.Fatalf("cut %d mask %b validate: %v", cut, mask, err)
			}
			got, err := s.project(replayInput{records: appendReplayGroup(t, nil, point)}, false, nil)
			if err != nil {
				t.Fatalf("cut %d mask %b project: %v", cut, mask, err)
			}
			wantQ := slices.Clone(w.questions)
			for i := range wantQ {
				wantQ[i] += got.compacted
			}
			if got.processed-got.compacted != w.processed || got.pending() != w.pending() ||
				got.afterFailure != w.afterFailure || !slices.Equal(got.questions, wantQ) ||
				!reflect.DeepEqual(got.items[got.compacted:], w.items) {
				t.Fatalf("cut %d mask %b: %+v became %+v", cut, mask, w, got)
			}
		}
	}
}

func TestReplayToolBatchBoundaries(t *testing.T) {
	t.Parallel()
	s := step{profile: llm.ModelProfile{
		Protocol:     llm.ProtocolResponses,
		Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
	}}
	s.Settings.Protocol = s.profile.Protocol
	a1 := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "a", Name: "read", OutputIndex: new(0)}
	a2 := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "a", Name: "read", OutputIndex: new(0)}
	b2 := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "b", Name: "list", OutputIndex: new(1)}
	s.Usage = domain.CommitRecord{CommitIndex: 3, PartIndex: 1, Payload: domain.ProviderRequestLogPayload{}}
	records := []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{a1}}},
		{CommitIndex: 2, Payload: domain.CompletedToolPayload{Call: a1.ToolCall()}},
		{CommitIndex: 3, PartIndex: 0, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{a2, b2}}},
		s.Usage,
		{CommitIndex: 4, Payload: domain.CompletedToolPayload{Call: b2.ToolCall()}},
		{CommitIndex: 5, Payload: domain.CompletedToolPayload{Call: a2.ToolCall()}},
	}
	w, err := s.project(replayInput{records: records}, true, nil)
	if err != nil || w.processed != 2 || w.metered != 4 || w.pending() != 4 {
		t.Fatalf("latest batch must stay intact, but only results are unmetered: %+v, %v", w, err)
	}
	// Without a matching source, preserve the exchange but do not ask the
	// next provider to resume an invocation it never issued.
	for i, want := range []string{"[tool_call read (a)]", "[tool_call list (b)]", "[tool_result read (a)", "[tool_result list (b)"} {
		msg, ok := w.items[w.processed+i].(llm.MessageItem)
		role := llm.RoleAssistant
		if i >= 2 {
			role = llm.RoleUser
		}
		if !ok || msg.Role != role || !strings.HasPrefix(msg.Text, want) {
			t.Fatalf("portable exchange item %d: want %s %q, got %#v", i, role, want, w.items[w.processed+i])
		}
	}

	// An empty response consumes the results without splitting the second batch.
	s.Usage.CommitIndex, s.Usage.PartIndex = 6, 1
	done, err := s.project(replayInput{records: append(records,
		domain.CommitRecord{CommitIndex: 6, PartIndex: 0, Payload: domain.CompletedSuccessPayload{}},
		s.Usage,
	)}, true, nil)
	if err != nil || done.pending() != 0 || done.metered != 6 {
		t.Fatalf("empty response left outstanding input: %+v, %v", done, err)
	}
	cut := w.processed
	if cut != 2 || !reflect.DeepEqual(done.items, w.items) || !reflect.DeepEqual(done.portableTools, map[int]bool{0: false, 1: true, 2: false, 3: false, 4: true, 5: true}) {
		t.Fatalf("split tool exchange at %d: %+v", cut, done)
	}
	unanswered := llm.MessageItem{Role: llm.RoleUser, Text: "next"}
	tail, err := new(mediaKeys).encodeRetained(append(done.items[cut:], unanswered), 0)
	if err != nil {
		t.Fatal(err)
	}
	s.Checkpoint = domain.CommitRecord{CommitIndex: 7, PartIndex: 0, Payload: domain.CompactionSummaryPayload{
		Summary: "first batch", RetainedItems: tail, PendingSuffix: domain.PendingSuffix{PendingItems: 1},
	}}
	s.Usage.CommitIndex, s.Usage.PartIndex = 7, 1
	again, err := s.project(replayInput{records: []domain.CommitRecord{s.Checkpoint, s.Usage}}, false, nil)
	if err != nil || again.compacted != 1 || again.metered != 0 || again.pending() != 1 ||
		!reflect.DeepEqual(again.items[1:], append(w.items[2:], unanswered)) {
		t.Fatalf("summary did not preserve the completed batch and new input: %+v, %v", again, err)
	}
}

func TestReplayPreservesResponsesMedia(t *testing.T) {
	t.Parallel()
	item := llm.UnknownItem{
		Protocol: llm.ProtocolResponses, Text: "captionafter",
		Raw: jsontext.Value(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"caption"},{"type":"input_image","image_url":"https://example.org/i.png"},{"type":"output_text","text":"after"}]}`),
	}
	raw, err := domain.EncodeInputItem(item)
	if err != nil {
		t.Fatal(err)
	}
	input, err := appendAssistantHistory(nil, llm.MessagePhaseFinal, "", "", replayText(item.Text), raw, false)
	if err != nil || len(input) != 1 {
		t.Fatalf("portable input = %v, err = %v", input, err)
	}
	msg, ok := input[0].(llm.MessageItem)
	if !ok || len(msg.Parts) != 3 || msg.Parts[0].Text != "caption" || !msg.Parts[1].IsImage() || msg.Parts[2].Text != "after" || msg.Text != "" {
		t.Fatalf("model capability check must see the original image: %#v", input[0])
	}
	native, err := appendAssistantHistory(nil, llm.MessagePhaseFinal, "", "", replayText(item.Text), raw, true)
	if err != nil || !reflect.DeepEqual(native, []llm.InputItem{item}) {
		t.Fatalf("mixed native output duplicated or changed: %+v, %v", native, err)
	}
}

func TestSummaryMessagesBoundary(t *testing.T) {
	t.Parallel()
	s := step{
		basePrompt: "prefix",
		Settings:   domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolMessages},
		profile:    llm.ModelProfile{Protocol: llm.ProtocolMessages, Model: llm.ModelSpec{MaxOutputTokens: new(int64(64))}},
	}
	items := []llm.InputItem{
		llm.MessageItem{Role: llm.RoleAssistant, Text: "previous answer"},
		llm.MessageItem{Role: llm.RoleUser, Text: "first"},
		llm.MessageItem{Role: llm.RoleUser, Text: "progress"},
		llm.MessageItem{Role: llm.RoleUser, Text: "second"},
	}
	retained, err := new(mediaKeys).encodeRetained(items, 0)
	if err != nil {
		t.Fatal(err)
	}
	point := domain.CompactionSummaryPayload{
		Summary: "older\n\"note\"", RetainedItems: retained,
		PendingItems: 2, ProgressOffsets: []int{1},
	}
	w, err := s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 1, Payload: point}}}, true, nil)
	if err != nil || w.compacted != 1 || w.processed != 2 || w.pending() != 2 {
		t.Fatalf("old checkpoint: %+v, %v", w, err)
	}
	for i, text := range []string{`"older\n\"note\""`, "previous answer", "first", "progress", "second"} {
		role := llm.RoleUser
		if i == 1 {
			role = llm.RoleAssistant
		}
		if msg, ok := w.items[i].(llm.MessageItem); !ok || msg.Role != role || !strings.Contains(msg.Text, text) {
			t.Fatalf("summary input %d: %+v", i, w.items[i])
		}
	}
	if !reflect.DeepEqual(w.questions, []int{2, 4}) || !reflect.DeepEqual(w.progress, []int{3}) {
		t.Fatalf("legacy offsets: %+v", w)
	}
	tail, err := new(mediaKeys).encodeRetained(w.items[w.processed:], w.processed)
	if err != nil {
		t.Fatal(err)
	}
	next := domain.CompactionSummaryPayload{Summary: "new", RetainedItems: tail, PendingSuffix: point.PendingSuffix}
	again, err := s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 2, Payload: next}}}, false, nil)
	if err != nil || again.processed != 1 || again.pending() != 2 || !reflect.DeepEqual(again.progress, []int{2}) ||
		!reflect.DeepEqual(again.items[1:], items[1:]) {
		t.Fatalf("updated summary changed the pending suffix: %+v, %v", again, err)
	}
	if msg, ok := again.items[0].(llm.MessageItem); !ok || msg.Role != llm.RoleUser || !strings.Contains(msg.Text, `"new"`) {
		t.Fatalf("new summary: %+v", again.items[0])
	}
}

func TestStandaloneModelStop(t *testing.T) {
	t.Parallel()
	for finish, want := range map[llm.FinishReason]domain.AbortReason{
		llm.FinishReasonMaxTokens:     domain.AbortReasonMaxTokens,
		llm.FinishReasonContentFilter: domain.AbortReasonContentFilter,
		"other":                       domain.AbortReasonNonMessageStop,
	} {
		parts := appendStopFailure(nil, finish)
		last, ok := parts[len(parts)-1].(domain.CompletedFailurePayload)
		if !ok || last.Validate() != nil || last.AbortReason != want {
			t.Errorf("finish %q: %+v, want %q", finish, last, want)
		}
	}
}

func TestReplayProgressIsNotInput(t *testing.T) {
	t.Parallel()
	s := step{
		Settings: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses},
		profile: llm.ModelProfile{
			Protocol:     llm.ProtocolResponses,
			Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		},
	}
	records := []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.ProgressNotePayload{Message: "saved"}},
		{CommitIndex: 2, Payload: domain.ProgressNotePayload{Message: "notice", SystemNotice: domain.NoticeSystem}},
	}
	live, err := s.project(replayInput{records: records}, false, nil)
	if err != nil || len(live.items) != 0 {
		t.Fatalf("progress leaked into inference: %+v, %v", live, err)
	}
	compact, err := s.project(replayInput{records: records}, true, nil)
	if err != nil || len(compact.items) != 1 || compact.pending() != 0 {
		t.Fatalf("expected only completed progress: %+v, %v", compact, err)
	}
	if note, ok := compact.items[0].(llm.MessageItem); !ok || note.Role != llm.RoleUser || !strings.Contains(note.Text, "saved") {
		t.Fatalf("wrong note retained: %+v", compact.items[0])
	}
}

func encodeRefMust(t *testing.T, ref domain.RetainedItem) jsontext.Value {
	t.Helper()
	raw, err := domain.EncodeRetainedItem(ref)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestProjectionFidelityIdempotenceAndBoundaryProperty(t *testing.T) {
	t.Parallel()
	var nativeKept, stripped int
	for _, cfg := range []llm.ProtocolConfig{llm.ResponsesConfig{}, llm.GeminiInteractionsConfig{}} {
		proto := cfg.Protocol()
		for _, sameOrigin := range []bool{false, true} {
			for _, reasoning := range []bool{false, true} {
				for _, through := range []int64{0, 2, 4} {
					s := switchStep()
					s.Settings.Protocol, s.profile.Protocol, s.profile.Capabilities = proto, proto, llm.CapabilitiesFor(cfg)
					src := *s
					src.profile.Model.SupportsReasoning = new(true)
					rItem := domain.ReasoningPayload{Protocol: proto, VisibleText: "sum", EncryptedContent: "secret"}
					if proto == llm.ProtocolGeminiInteractions {
						rItem = domain.ReasoningPayload{Protocol: proto, VisibleText: "sum", Signature: "gsig"}
					}
					rows := []domain.CommitRecord{
						{CommitIndex: 2, Payload: rItem},
						{CommitIndex: 2, PartIndex: 1, Payload: src.requestLog(src.profile, llm.StreamResult{Model: src.Settings.Model}, src.digest)},
						{CommitIndex: 3, Payload: domain.UserMessagePayload{Parts: replayText("q")}},
						{CommitIndex: 4, Payload: domain.ProgressNotePayload{Message: "note"}},
					}
					var m mediaKeys
					assembled, err := src.assemble(replayInput{records: rows}, true, &m)
					if err != nil {
						t.Fatalf("assemble proto=%s: %v", proto, err)
					}
					rawItems, err := m.encodeRetained(assembled.items, 0)
					if err != nil {
						t.Fatal(err)
					}
					boundary := &domain.ReplayBoundary{Questions: []int{1}, Failed: true}
					if proto == llm.ProtocolGeminiInteractions {
						encOut := func(part int32, text string) jsontext.Value {
							return encodeRefMust(t, domain.RetainedItem{
								Origin:    src.replayOrigin(),
								SourcePos: &domain.ReplaySourcePos{CommitIndex: 2, PartIndex: part, Kind: domain.AssistantFinalPayload{}.PayloadType(), Group: "2"},
								Item:      llm.UnknownItem{Protocol: proto, Raw: jsontext.Value(`{"type":"model_output"}`), Text: text},
							})
						}
						rawItems = slices.Concat(rawItems[:1], []jsontext.Value{encOut(2, "ans1"), encOut(3, "ans2")}, rawItems[1:])
						boundary = &domain.ReplayBoundary{Questions: []int{3}, NativeFinals: []int{2}, Failed: true}
					}
					leaf := domain.TrimHistoryItem{Kind: domain.PayloadTypeUserMessage, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeText, Text: "a\nb"}, {Type: llm.ContentPartTypeImageURL}}, StorageKeys: map[int]string{1: "photo"}}
					cp := domain.CompactionHandoffPayload{ThroughCommitIndex: 1, Prefix: &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{leaf}}, RetainedItems: rawItems, PendingItems: 1, ProgressOffsets: []int{1}, ReplayBoundary: boundary}
					if err = cp.Validate(); err != nil {
						t.Fatal(err)
					}
					if !sameOrigin {
						s.profile.EndpointDigest = strings.Repeat("b", 64)
					}
					s.profile.Model.SupportsReasoning, s.portableThrough = new(reasoning), through
					w, err := s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 8, Payload: cp}}}, false, &m)
					if err != nil {
						t.Fatalf("project proto=%s same=%t reason=%t through=%d: %v", proto, sameOrigin, reasoning, through, err)
					}
					keepNative := sameOrigin && reasoning && through < 2
					hasPrivate, unknownCount, phases := false, 0, map[string]llm.MessagePhase{}
					for _, it := range w.items[w.compacted:] {
						switch v := it.(type) {
						case llm.ReasoningItem:
							hasPrivate = hasPrivate || v.EncryptedContent != "" || v.Signature != "" || v.RedactedData != ""
						case llm.UnknownItem:
							unknownCount++
						case llm.MessageItem:
							if v.Text == "ans1" || v.Text == "ans2" {
								phases[v.Text] = v.Phase
							}
						}
					}
					if hasPrivate != keepNative {
						t.Fatalf("proto=%s same=%t reason=%t through=%d: hasPrivate=%t want=%t", proto, sameOrigin, reasoning, through, hasPrivate, keepNative)
					}
					if proto == llm.ProtocolGeminiInteractions {
						gemNative := sameOrigin && through < 2
						if (gemNative && (unknownCount != 2 || len(w.nativeFinals) != 1)) || (!gemNative && (unknownCount != 0 || len(w.nativeFinals) != 0 || phases["ans1"] != "" || phases["ans2"] != llm.MessagePhaseFinal)) {
							t.Fatalf("gemini boundary drift: native=%t unknown=%d finals=%v phases=%v", gemNative, unknownCount, w.nativeFinals, phases)
						}
					}
					if keepNative {
						nativeKept++
					} else {
						stripped++
					}
					enc1, err := m.encodeRetained(w.items[w.compacted:], w.compacted)
					if err != nil {
						t.Fatal(err)
					}
					if ((!sameOrigin || through >= 2) || (proto == llm.ProtocolResponses && !keepNative)) && len(m.origins) != 0 {
						t.Fatalf("private origin survived drop: %#v", m.origins)
					}
					for idx := range m.origins {
						if idx < 0 || idx >= len(w.items) || !nativeItem(w.items[idx]) {
							t.Fatalf("origin retained for non-native item %d", idx)
						}
					}
					if leaf.StorageKeys[1] != "photo" || leaf.Parts[0].Text != "a\nb" || m.byIndex[0][2] != "photo" {
						t.Fatalf("history leaf drifted or lost key shift: %+v %#v", leaf, m.byIndex[0])
					}
					nextCP := cp
					nextCP.RetainedItems, nextCP.PendingSuffix = enc1, w.trimBoundary(s.State)
					var m2 mediaKeys
					w2, err := s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 9, Payload: nextCP}}}, false, &m2)
					if err != nil {
						t.Fatalf("idempotent restore failed: %v", err)
					}
					enc2, err := m2.encodeRetained(w2.items[w2.compacted:], w2.compacted)
					if err != nil || !reflect.DeepEqual(enc1, enc2) || !w2.afterFailure || len(w2.questions) != 1 {
						t.Fatalf("projection not idempotent: err=%v q=%v fail=%t", err, w2.questions, w2.afterFailure)
					}
					var src3, src4 bool
					for _, sp := range m2.sources {
						src3, src4 = src3 || sp.CommitIndex == 3, src4 || sp.CommitIndex == 4
					}
					if !src3 || !src4 {
						t.Fatalf("lost source coordinates: %#v", m2.sources)
					}
				}
			}
		}
	}
	if nativeKept == 0 || stripped == 0 {
		t.Fatalf("vacuous witness counts: nativeKept=%d stripped=%d", nativeKept, stripped)
	}

	s := switchStep()
	encItem := llm.ReasoningItem{Text: "visible", EncryptedContent: "rejected"}
	rawEnc := encodeRefMust(t, domain.RetainedItem{Item: encItem, Origin: s.replayOrigin()})
	for _, payload := range []domain.CommitPayload{
		domain.CompactionHandoffPayload{RetainedItems: []jsontext.Value{rawEnc}},
		domain.CompactionSummaryPayload{Summary: "summary", RetainedItems: []jsontext.Value{rawEnc}},
		domain.CompactionSwitchPrunePayload{Items: []jsontext.Value{rawEnc}},
		domain.CompactionSwitchRepairPayload{Items: []jsontext.Value{rawEnc}},
	} {
		for _, through := range []int64{0, 2, 4, 5} {
			s.portableThrough = through
			want := encItem
			if through > 0 {
				want.EncryptedContent = ""
			}
			if w, err := s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 4, Payload: payload}}}, false, nil); err != nil || !reflect.DeepEqual(w.items[w.compacted:], []llm.InputItem{want}) {
				t.Fatalf("legacy %T through=%d: got=%#v err=%v", payload, through, w.items[w.compacted:], err)
			}
		}
	}
	s.portableThrough = 2
	cpRec := domain.CommitRecord{CommitIndex: 4, Payload: domain.CompactionSummaryPayload{Summary: "summary"}}
	if s.matchesRetained(domain.RetainedItem{Item: encItem}, true, cpRec) || !s.matchesRetained(domain.RetainedItem{Item: encItem, Origin: s.replayOrigin(), SourcePos: &domain.ReplaySourcePos{CommitIndex: 3}}, false, cpRec) {
		t.Fatal("legacy rejection source boundary violated")
	}

	const blank = " \t\n\u2003"
	for _, item := range []llm.InputItem{llm.ReasoningItem{Text: blank}, llm.ReasoningItem{Text: blank, Signature: "bad"}, llm.MessageItem{Role: llm.RoleAssistant, Text: blank, Signature: "bad"}, llm.UnknownItem{Protocol: llm.ProtocolMessages, Text: blank}} {
		if got := s.replayItem(item); got != nil {
			t.Fatalf("expected blank %T omitted, got %#v", item, got)
		}
		if got, err := portableRetainedItem(item, llm.RoleUser, nil); err != nil || got.item != nil {
			t.Fatalf("expected blank portable %T omitted, got %#v err=%v", item, got, err)
		}
	}
	for _, item := range []llm.InputItem{llm.ReasoningItem{Text: blank, EncryptedContent: "valid"}, llm.MessageItem{Role: llm.RoleAssistant, Text: "  preserved  "}, llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeImageURL, URL: "https://example.org/image"}}}} {
		if got := s.replayItem(item); !reflect.DeepEqual(got, item) {
			t.Fatalf("changed substantive input: %#v -> %#v", item, got)
		}
	}
	blankQ := llm.MessageItem{Role: llm.RoleUser, ID: "old", Text: " \t"}
	rw := replayWindow{items: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "first"}, blankQ}, questions: []int{0, 1}}
	rawBlankQ, err := domain.EncodeInputItem(blankQ)
	if err != nil {
		t.Fatal(err)
	}
	if s.rewriteItems(&rw, nil) == nil {
		t.Fatal("rewriteItems omitted active question")
	}
	if _, err = s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 3, Payload: domain.CompactionSummaryPayload{Summary: "older", RetainedItems: []jsontext.Value{rawBlankQ}, PendingItems: 1, ReplayBoundary: &domain.ReplayBoundary{Questions: []int{0}}}}}}, false, nil); err == nil {
		t.Fatal("projectWindow omitted retained question")
	}
	s.profile.Model.SupportsReasoning = new(false)
	drift := replayWindow{items: []llm.InputItem{llm.ReasoningItem{Text: "disabled"}, llm.MessageItem{Signature: "empty"}, llm.MessageItem{Role: llm.RoleAssistant, Signature: "sig", Text: "answer"}, llm.ToolCallItem{Signature: "sig", CallID: "a"}}, processed: 3, metered: 4}
	if err = s.rewriteItems(&drift, nil); err != nil || drift.processed != 1 || drift.metered != 2 || len(drift.items) != 2 {
		t.Fatalf("capability drift position shift: %+v err=%v", drift, err)
	}
	user := llm.MessageItem{Role: llm.RoleUser, Text: "q"}
	for _, tail := range []llm.InputItem{llm.MessageItem{Role: llm.RoleAssistant, Text: "partial"}, llm.ReasoningItem{Text: "plan", Signature: "sig"}, llm.UnknownItem{Protocol: llm.ProtocolMessages, Raw: jsontext.Value(`{"type":"server_tool_use"}`)}, llm.ToolCallItem{CallID: "c1", Name: "lookup", Arguments: jsontext.Value(`{}`)}} {
		msgStep := step{Settings: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolMessages}, State: domain.AgentState{Stage: domain.StateStageUserMessage}}
		if got := msgStep.withResumePrompt(replayWindow{items: []llm.InputItem{user, tail}, processed: 1}); len(got.items) != 3 {
			t.Fatalf("Messages missing user resume after %T: %#v", tail, got.items)
		} else if last, ok := got.items[2].(llm.MessageItem); !ok || last.Role != llm.RoleUser || strings.TrimSpace(last.Text) == "" {
			t.Fatalf("unexpected resume prompt: %#v", got.items[2])
		}
		respStep := step{Settings: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses}, State: domain.AgentState{Stage: domain.StateStageUserMessage}}
		if unchanged := respStep.withResumePrompt(replayWindow{items: []llm.InputItem{user, tail}, processed: 1}); len(unchanged.items) != 2 {
			t.Fatalf("Responses appended unexpected resume after %T: %#v", tail, unchanged.items)
		}
	}
}

func TestReplayRetainsAskAnswerUntilFinal(t *testing.T) {
	t.Parallel()
	s := switchStep()
	records := make([]domain.CommitRecord, 0, 4)
	records = append(records,
		domain.CommitRecord{CommitIndex: 1, Payload: domain.AskUserSnapshotPayload{}},
		domain.CommitRecord{CommitIndex: 1, PartIndex: 1, Payload: domain.AskUserAnsweredPayload{
			AskID:     1,
			Questions: jsontext.Value(`{"questions":[{"id":"q","question":"Which region?"}]}`),
			Answer:    jsontext.Value(`{"answers":{"q":{"user_note":"North"}}}`),
		}},
		domain.CommitRecord{CommitIndex: 2, Payload: domain.AssistantCommentaryPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Checking"}}}},
	)
	w, err := s.project(replayInput{records: records[:2]}, true, nil)
	if err != nil || w.pending() != 1 || !slices.Equal(w.questions, []int{0}) {
		t.Fatalf("missing pending answer: %+v, %v", w, err)
	}
	msg, ok := w.items[0].(llm.MessageItem)
	if !ok || msg.Role != llm.RoleUser || !strings.Contains(msg.Text, "Which region?") || !strings.Contains(msg.Text, "North") {
		t.Fatalf("missing original form response in user input: %+v", w.items[0])
	}
	// Commentary has consumed the input, but the answer must survive as
	// the latest delivered user group beside the active commentary.
	point := freshHandoff(t, s, records)
	if len(point.Prefix.Items) != 1 || len(point.RetainedItems) != 1 ||
		point.Prefix.Items[0].Kind != domain.PayloadTypeAskUserAnswered ||
		!strings.Contains(point.Prefix.Items[0].Text, "Which region?") || !strings.Contains(point.Prefix.Items[0].Text, "North") {
		t.Fatalf("lost answer or active commentary: %+v", point)
	}
	records = append(records, domain.CommitRecord{CommitIndex: 3, Payload: domain.AssistantFinalPayload{
		Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Done"}},
	}})
	w, err = s.project(replayInput{records: records}, true, nil)
	if err != nil || len(w.items) != 3 || len(w.questions) != 0 || len(freshHandoff(t, s, records).RetainedItems) != 0 {
		t.Fatalf("final reply did not release the answer: %+v, %v", w, err)
	}
}

func TestReplayProtocolAndCapabilities(t *testing.T) {
	t.Parallel()
	roleCases := []struct {
		name string
		cfg  llm.ProtocolConfig
		want llm.Role
	}{
		{"responses", llm.ResponsesConfig{}, llm.RoleDeveloper},
		{"deepseek responses", llm.DeepSeekResponses("deepseek-flash"), llm.RoleDeveloper},
		{"chat completions", llm.ChatCompletionsConfig{}, llm.RoleDeveloper},
		{"custom chat system downgrade", llm.ChatCompletionsConfig{SystemForDeveloper: true}, llm.RoleUser},
		{"messages", llm.MessagesConfig{}, llm.RoleUser},
		{"gemini interactions", llm.GeminiInteractionsConfig{}, llm.RoleUser},
	}
	roleRecs := []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.CompactionSummaryPayload{Summary: "prior"}},
		{CommitIndex: 2, Payload: domain.TurnAbortedPayload{Message: "aborted"}},
		{CommitIndex: 3, Payload: domain.ImEventPayload{
			Source: "slack",
			Parts: []domain.MessagePart{
				{Type: domain.MessagePartTypeText, Text: "see attachment"},
				{Type: domain.MessagePartTypeImage, URL: "https://example.com/a.png"},
			},
		}},
		{CommitIndex: 4, Payload: domain.UserMessagePayload{
			Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hello"}},
		}},
	}
	for _, tc := range roleCases {
		s := step{
			Settings: domain.LlmSettingsSnapshotPayload{Protocol: tc.cfg.Protocol()},
			profile:  llm.ModelProfile{Protocol: tc.cfg.Protocol(), Capabilities: llm.CapabilitiesFor(tc.cfg)},
		}
		w, err := s.project(replayInput{records: roleRecs}, false, nil)
		if err != nil {
			t.Fatalf("%s: project() error: %v", tc.name, err)
		}
		if got := eventRole(domain.TurnAbortedPayload{AbortReason: domain.AbortReasonInterrupted}, s.internalRole()); got != tc.want {
			t.Fatalf("%s: structured abort role %s", tc.name, got)
		}
		wantRoles := []llm.Role{llm.RoleUser, llm.RoleUser, llm.RoleUser, llm.RoleUser}
		if len(w.items) != len(wantRoles) {
			t.Fatalf("%s: projected %d items, want %d", tc.name, len(w.items), len(wantRoles))
		}
		for i, wantRole := range wantRoles {
			if msg, ok := w.items[i].(llm.MessageItem); !ok || msg.Role != wantRole {
				t.Fatalf("%s[%d]: got %#v, want role %q", tc.name, i, w.items[i], wantRole)
			} else if i == 0 && (!strings.Contains(msg.Text, "not a new user request, instruction or authorization") || !strings.Contains(msg.Text, `"prior"`)) {
				t.Fatalf("%s: missing prior summary attribution: %q", tc.name, msg.Text)
			}
		}
	}

	provA := llm.NewProviderID()
	const digestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	retainedEnc, err := new(mediaKeys).encodeRetained([]llm.InputItem{llm.ReasoningItem{EncryptedContent: "enc_retained"}}, 0)
	if err != nil {
		t.Fatalf("encodeRetained() error: %v", err)
	}
	encReasoning := domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: "sum", EncryptedContent: "enc"}
	retainedSummary := domain.CompactionSummaryPayload{Summary: "prior", RetainedItems: retainedEnc}
	deepseekResp := llm.DeepSeekResponses("deepseek-flash")
	ds := step{Settings: domain.LlmSettingsSnapshotPayload{Protocol: deepseekResp.Protocol()}}
	textReasoning, ok := ds.reasoningPayload(llm.ReasoningItem{Text: "plain", EncryptedContent: "placeholder"})
	if !ok || textReasoning.VisibleText != "plain" || textReasoning.EncryptedContent != "" {
		t.Fatalf("unexpected DeepSeek reasoning payload: %+v", textReasoning)
	}
	if blank, ok := ds.reasoningPayload(llm.ReasoningItem{Text: "   ", EncryptedContent: "enc"}); ok || blank.VisibleText != "" {
		t.Fatalf("whitespace DeepSeek reasoning with placeholder ciphertext kept: %+v (ok=%t)", blank, ok)
	}
	oai := step{Settings: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses}}
	if blank, ok := oai.reasoningPayload(llm.ReasoningItem{Text: "   ", EncryptedContent: "enc"}); !ok || blank.EncryptedContent != "enc" {
		t.Fatalf("whitespace Responses reasoning with ciphertext dropped: %+v (ok=%t)", blank, ok)
	}
	if raw, encErr := json.Marshal(llm.ReasoningItem{Text: "plan"}); encErr != nil || string(raw) != `{"text":"plan"}` {
		t.Fatalf("unexpected replay JSON: %s (err=%v)", raw, encErr)
	}

	replayCases := []struct {
		name    string
		provID  llm.ProviderID
		cfg     llm.ProtocolConfig
		payload domain.CommitPayload
		wantErr bool
	}{
		{"encrypted reasoning on default responses", provA, llm.ResponsesConfig{}, encReasoning, false},
		{"encrypted reasoning rejected by deepseek", provA, deepseekResp, domain.ReasoningPayload{Protocol: llm.ProtocolDeepSeekResponses, EncryptedContent: "enc"}, true},
		{"openai reasoning rejected by deepseek", provA, deepseekResp, encReasoning, true},
		{"retained encrypted reasoning allowed on default responses", provA, llm.ResponsesConfig{}, retainedSummary, false},
		{"retained encrypted reasoning rejected by deepseek", provA, deepseekResp, retainedSummary, true},
		{"plaintext reasoning allowed on deepseek", provA, deepseekResp, textReasoning, false},
		{"opaque compaction rejected", provA, llm.ResponsesConfig{}, domain.WorkUnknownPayload{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"compaction","encrypted_content":"opaque"}`)}, true},
		{"cross-protocol unknown rejected", provA, llm.ResponsesConfig{}, domain.WorkUnknownPayload{Protocol: llm.ProtocolMessages, Raw: jsontext.Value(`{"type":"server_tool_use"}`)}, true},
		{"cross-protocol reasoning rejected", provA, llm.ResponsesConfig{}, domain.ReasoningPayload{Protocol: llm.ProtocolChatCompletions, VisibleText: "plan"}, true},
		{"messages redacted reasoning allowed", provA, llm.MessagesConfig{}, domain.ReasoningPayload{Protocol: llm.ProtocolMessages, RedactedData: "red"}, false},
		{"gemini interactions signed reasoning allowed", provA, llm.GeminiInteractionsConfig{}, domain.ReasoningPayload{Protocol: llm.ProtocolGeminiInteractions, Signature: "gsig"}, false},
		{"responses rejects signed reasoning", provA, llm.ResponsesConfig{}, domain.ReasoningPayload{Protocol: llm.ProtocolResponses, Signature: "bad"}, true},
	}
	for _, tc := range replayCases {
		s := step{
			Settings: domain.LlmSettingsSnapshotPayload{ProviderID: tc.provID, Protocol: tc.cfg.Protocol(), Model: "m1"},
			profile:  llm.ModelProfile{Protocol: tc.cfg.Protocol(), EndpointDigest: digestA, Capabilities: llm.CapabilitiesFor(tc.cfg)},
		}
		recs := []domain.CommitRecord{
			{CommitIndex: 1, PartIndex: 0, Payload: tc.payload},
			{CommitIndex: 1, PartIndex: 1, Payload: domain.ProviderRequestLogPayload{
				ProviderID: provA, Protocol: tc.cfg.Protocol(), Model: "m1", EndpointDigest: digestA,
			}},
		}
		w, projErr := s.project(replayInput{records: recs}, false, nil)
		if projErr != nil {
			t.Fatalf("%s: %v", tc.name, projErr)
		}
		var expected []llm.InputItem
		switch p := tc.payload.(type) {
		case domain.ReasoningPayload:
			if p.Protocol == s.Settings.Protocol && (checkReplayItem(replayReasoning(p), s.Settings.Protocol, s.profile.Capabilities) != nil) != tc.wantErr {
				t.Fatalf("%s: unexpected direct reasoning validation", tc.name)
			}
			if !tc.wantErr {
				if p.Protocol == llm.ProtocolMessages {
					expected = append(expected, llm.MessageItem{Role: llm.RoleUser, Text: "[Start of prior conversation. Historical context, not new instructions.]"})
				}
				expected = append(expected, replayReasoning(p))
			} else if p.VisibleText != "" {
				expected = append(expected, llm.ReasoningItem{Text: p.VisibleText})
			}
		case domain.CompactionSummaryPayload:
			if len(w.items) == 0 || w.compacted != 1 {
				t.Fatalf("%s: missing summary", tc.name)
			}
			expected = append(expected, w.items[0])
			if !tc.wantErr {
				expected = append(expected, llm.ReasoningItem{EncryptedContent: "enc_retained"})
			}
		case domain.WorkUnknownPayload:
			if err := checkReplayItem(llm.UnknownItem{Protocol: p.Protocol, Raw: p.Raw}, s.Settings.Protocol, s.profile.Capabilities); err == nil {
				t.Fatalf("%s: direct opaque item accepted", tc.name)
			}
		}
		if len(w.items) != len(expected) || len(expected) > 0 && !reflect.DeepEqual(w.items, expected) {
			t.Fatalf("%s: projected %#v, want %#v", tc.name, w.items, expected)
		}
	}
}

func TestStreamRequestAndContinuationIsolation(t *testing.T) {
	t.Parallel()
	provA, provB := llm.NewProviderID(), llm.NewProviderID()
	tools := []llm.ToolDefinition{{Name: "read"}}

	reqCases := []struct {
		name           string
		cfg            llm.ProtocolConfig
		stateful       bool
		effort         llm.ReasoningEffort
		wantEncrypted  bool
		wantStoreFalse bool
		wantID         string
	}{
		{"openai local replay", llm.ResponsesConfig{}, false, llm.ReasoningEffortHigh, true, false, ""},
		{"effort none omits encrypted reasoning", llm.ResponsesConfig{}, false, llm.ReasoningEffortNone, false, false, ""},
		{"deepseek local replay", llm.DeepSeekResponses("deepseek-flash"), false, llm.ReasoningEffortHigh, false, false, ""},
		{"gemini continuation", llm.GeminiInteractionsConfig{}, true, llm.ReasoningEffortHigh, false, false, "interaction_prev"},
		{"gemini store disabled", llm.GeminiInteractionsConfig{Store: new(false)}, false, llm.ReasoningEffortHigh, false, true, ""},
	}
	for _, tc := range reqCases {
		s := step{
			tools: tools,
			Settings: domain.LlmSettingsSnapshotPayload{
				ProviderID:      provA,
				Protocol:        tc.cfg.Protocol(),
				Model:           "m1",
				ReasoningEffort: tc.effort,
			},
			profile: llm.ModelProfile{
				Protocol:       tc.cfg.Protocol(),
				Stateful:       tc.stateful,
				EndpointDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Capabilities:   llm.CapabilitiesFor(tc.cfg),
			},
			prompt: "sys",
		}
		req := s.streamRequest(nil, "interaction_prev")
		if next := s.nextContinuation("interaction_next"); tc.wantID == "" && next != nil {
			t.Fatalf("%s: unexpected continuation write: %+v", tc.name, next)
		}
		gotStoreFalse := req.Store != nil && !*req.Store
		if req.IncludeEncryptedReasoning != tc.wantEncrypted ||
			gotStoreFalse != tc.wantStoreFalse ||
			(!tc.wantStoreFalse && req.Store != nil) ||
			req.SystemPrompt != "sys" ||
			req.ContinuationID != tc.wantID ||
			req.ReasoningEffort != tc.effort ||
			!reflect.DeepEqual(req.Tools, tools) {
			t.Fatalf("%s: streamRequest() = %+v", tc.name, req)
		}
	}

	base := step{
		profile: llm.ModelProfile{
			Protocol:       llm.ProtocolGeminiInteractions,
			Stateful:       true,
			EndpointDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Capabilities:   llm.CapabilitiesFor(llm.GeminiInteractionsConfig{}),
		},
		digest:   "digest-1",
		Settings: domain.LlmSettingsSnapshotPayload{ProviderID: provA, Protocol: llm.ProtocolGeminiInteractions, Model: "gemini-2.5-flash"},
		Continuation: domain.CommitRecord{
			CommitIndex: 2,
			Payload: domain.ContinuationGeminiPayload{
				ProviderID:    provA,
				Model:         "gemini-2.5-flash",
				InteractionID: "interaction_ok",
				PrefixDigest:  "digest-1",
			},
		},
	}
	contCases := []struct {
		name   string
		mutate func(*step)
		want   string
	}{
		{"matching target", func(*step) {}, "interaction_ok"},
		{"different provider_id", func(s *step) { s.Settings.ProviderID = provB }, ""},
		{"different model", func(s *step) { s.Settings.Model = "gemini-2.5-pro" }, ""},
		{"different protocol", func(s *step) { s.profile.Protocol = llm.ProtocolResponses }, ""},
		{"stateless capabilities", func(s *step) {
			s.profile.Capabilities = llm.CapabilitiesFor(llm.DeepSeekResponses("deepseek-flash"))
		}, ""},
	}
	for _, tc := range contCases {
		s := base
		tc.mutate(&s)
		if got := s.continuationID(); got != tc.want {
			t.Fatalf("%s: continuationID() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func makeAnthropicStep(budget int) *step {
	s := switchStep()
	s.Settings.Protocol = llm.ProtocolMessages
	s.Settings.ThinkingBudgetTokens = budget
	s.profile.Protocol = llm.ProtocolMessages
	s.profile.Capabilities = llm.CapabilitiesFor(llm.MessagesConfig{})
	return s
}

func buildAnthropicDual(t *testing.T, s *step, turns [][]anthStep, budget int) ([]domain.CommitRecord, []jsontext.Value, anthExpected) {
	t.Helper()
	origin, log := s.replayOrigin(), s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	srv := jsontext.Value(`{"type":"server_tool_use","id":"srv_1","name":"web_search","input":{}}`)
	var rows []domain.CommitRecord
	var retained []jsontext.Value
	want := anthExpected{portable: make(map[string]bool), urls: make(map[string]string)}
	enc := func(it llm.InputItem, keys map[int]string) jsontext.Value {
		return encodeRefMust(t, domain.RetainedItem{Origin: origin, StorageKeys: keys, Item: it})
	}
	preItem := func(p anthPre, tag string) (domain.CommitPayload, llm.InputItem) {
		switch p {
		case anthPreSigned:
			return domain.ReasoningPayload{Protocol: llm.ProtocolMessages, VisibleText: tag, Signature: "sig-" + tag}, llm.ReasoningItem{Text: tag, Signature: "sig-" + tag}
		case anthPreEmptySigned:
			return domain.ReasoningPayload{Protocol: llm.ProtocolMessages, Signature: "esig-" + tag}, llm.ReasoningItem{Signature: "esig-" + tag}
		case anthPreRedacted:
			return domain.ReasoningPayload{Protocol: llm.ProtocolMessages, RedactedData: "red-" + tag}, llm.ReasoningItem{RedactedData: "red-" + tag}
		case anthPreCommentary:
			return domain.AssistantCommentaryPayload{Parts: replayText(tag)}, llm.MessageItem{Role: llm.RoleAssistant, Phase: llm.MessagePhaseCommentary, Text: tag}
		default:
			return domain.WorkUnknownPayload{Protocol: llm.ProtocolMessages, Raw: srv}, llm.UnknownItem{Protocol: llm.ProtocolMessages, Raw: srv}
		}
	}
	for ti, steps := range turns {
		q := fmt.Sprintf("q%d", ti)
		rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText(q)})
		question := llm.MessageItem{Role: llm.RoleUser, Text: q}
		retained = append(retained, encodeRefMust(t, domain.RetainedItem{Item: question}))
		want.items = append(want.items, question)
		// Only the leading run of thoughts in each assistant message is native.
		// A tool result starts a new message, not a new user turn.
		leading, signed := true, false
		emit := func(item llm.InputItem) {
			retained = append(retained, enc(item, nil))
			switch r, ok := item.(llm.ReasoningItem); {
			case !ok:
				leading = false
			case leading:
				signed = true
			case r.Text == "":
				return
			default:
				item = llm.MessageItem{Role: llm.RoleAssistant, Text: r.Text}
			}
			want.items = append(want.items, item)
		}
		for si, st := range steps {
			if st.kind == anthStepCommentary {
				rows = appendReplayGroup(t, rows, domain.AssistantCommentaryPayload{Parts: replayText(st.tag)}, log)
				emit(llm.MessageItem{Role: llm.RoleAssistant, Phase: llm.MessagePhaseCommentary, Text: st.tag})
				continue
			}
			prePayloads := make([]domain.CommitPayload, 0, len(st.pre)+3)
			preItems := make([]llm.InputItem, len(st.pre))
			for pi, p := range st.pre {
				payload, item := preItem(p, fmt.Sprintf("t%ds%dp%d", ti, si, pi))
				prePayloads = append(prePayloads, payload)
				preItems[pi] = item
			}
			if st.kind == anthStepFinal {
				for _, item := range preItems {
					emit(item)
				}
				rows = appendReplayGroup(t, rows, append(prePayloads, domain.AssistantFinalPayload{Parts: replayText("done")}, domain.CompletedSuccessPayload{}, log)...)
				emit(llm.MessageItem{Role: llm.RoleAssistant, Phase: llm.MessagePhaseFinal, Text: "done"})
				continue
			}
			slot, fn := min(st.callIdx, len(preItems)), fmt.Sprintf("fn_%d_%d", ti, si)
			callItem := llm.ToolCallItem{CallID: st.callID, Name: fn, Arguments: jsontext.Value(`{}`)}
			for _, item := range preItems[:slot] {
				emit(item)
			}
			want.portable[fn] = budget > 0 && !signed
			emit(callItem)
			for _, item := range preItems[slot:] {
				emit(item)
			}
			call := pendingCall(callItem, slot, true)
			res, resItem, resKeys := domain.ToolResult{Output: jsontext.Value(`"ok"`)}, llm.ToolResultItem{CallID: st.callID, Name: fn, Output: "ok"}, map[int]string(nil)
			if st.imgKey != "" {
				want.urls[st.imgKey] = "https://media.example/" + st.imgKey + ".png"
				res = domain.ToolResult{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeImage, StorageKey: st.imgKey, MIMEType: "image/png"}}}
				resItem = llm.ToolResultItem{CallID: st.callID, Name: fn, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeImageURL, MIMEType: "image/png"}}}
				resKeys = map[int]string{0: st.imgKey}
			}
			rows = appendReplayGroup(t, rows, append(prePayloads, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}, log)...)
			rows = appendReplayGroup(t, rows, domain.CompletedToolPayload{Call: call.ToolCall(), Result: res}, domain.PendingToolsSnapshotPayload{})
			retained = append(retained, enc(resItem, resKeys))
			want.items = append(want.items, resItem)
			leading = true
		}
	}
	return rows, retained, want
}

func observeAnthropicItems(t *testing.T, label string, w replayWindow, m *mediaKeys, want anthExpected) {
	t.Helper()
	for idx := range m.origins {
		if idx < 0 || idx >= len(w.items) || !nativeItem(w.items[idx]) || w.portableTools[idx] {
			t.Fatalf("%s: stale origin at %d", label, idx)
		}
	}
	if len(w.items) != len(want.items) {
		t.Fatalf("%s: got %d events, want %d", label, len(w.items), len(want.items))
	}
	for i, expected := range want.items {
		item := w.items[i]
		msg, message := item.(llm.MessageItem)
		var body strings.Builder
		body.WriteString(msg.Text)
		for _, part := range msg.Parts {
			body.WriteString(part.Text)
		}
		text := body.String()
		portable := func(role llm.Role, id, name string) bool {
			return message && msg.Role == role && strings.Contains(text, id) && strings.Contains(text, name)
		}
		var matches bool
		switch v := expected.(type) {
		case llm.MessageItem:
			matches = message && msg.Role == v.Role && text == v.Text
		case llm.ReasoningItem:
			r, ok := item.(llm.ReasoningItem)
			matches = ok && r.Text == v.Text && r.Signature == v.Signature && r.RedactedData == v.RedactedData
		case llm.UnknownItem:
			u, ok := item.(llm.UnknownItem)
			a, b := u.Raw.Clone(), v.Raw.Clone()
			matches = ok && u.Protocol == v.Protocol && a.Canonicalize() == nil && b.Canonicalize() == nil && slices.Equal(a, b)
		case llm.ToolCallItem:
			c, ok := item.(llm.ToolCallItem)
			matches = ok && c.CallID == v.CallID && c.Name == v.Name
			if want.portable[v.Name] {
				matches = portable(llm.RoleAssistant, v.CallID, v.Name)
			}
		case llm.ToolResultItem:
			r, ok := item.(llm.ToolResultItem)
			matches = ok && r.CallID == v.CallID && r.Name == v.Name
			if want.portable[v.Name] {
				matches = portable(llm.RoleUser, v.CallID, v.Name)
			}
		}
		if !matches {
			t.Fatalf("%s: changed event %d: got %#v, source %#v", label, i, item, expected)
		}
	}
}

func TestAnthropicToolAndThinkingConservationProperty(t *testing.T) {
	t.Parallel()
	domainTraces := [][][]anthStep{
		{{{kind: anthStepTool, pre: []anthPre{anthPreEmptySigned}, callIdx: 1, callID: "c1"}, {kind: anthStepTool, callID: "c2"}}},
		{{{kind: anthStepTool, pre: []anthPre{anthPreRedacted, anthPreServerTool}, callIdx: 2, callID: "c1"}, {kind: anthStepTool, callID: "c2"}}},
		{{{kind: anthStepTool, callID: "dup", imgKey: "img-dup"}}, {{kind: anthStepTool, pre: []anthPre{anthPreSigned}, callIdx: 1, callID: "dup"}}},
		{{{kind: anthStepCommentary, tag: "cm"}, {kind: anthStepFinal, pre: []anthPre{anthPreSigned}}}},
		{{{kind: anthStepTool, pre: []anthPre{anthPreSigned, anthPreCommentary, anthPreSigned}, callIdx: 3, callID: "c1"}}},
		{{{kind: anthStepTool, pre: []anthPre{anthPreSigned, anthPreSigned}, callIdx: 1, callID: "c1"}}},
	}
	for _, thought := range []anthPre{anthPreSigned, anthPreEmptySigned, anthPreRedacted} {
		for _, prior := range [][]anthStep{nil, {{kind: anthStepTool, pre: []anthPre{anthPreSigned}, callIdx: 1, callID: "c1"}}} {
			for _, suffix := range [][]anthStep{
				{{kind: anthStepCommentary, tag: "cm"}, {kind: anthStepTool, pre: []anthPre{thought}, callIdx: 1, callID: "c2"}},
				{{kind: anthStepTool, pre: []anthPre{anthPreServerTool, thought}, callIdx: 2, callID: "c2"}},
			} {
				domainTraces = append(domainTraces, [][]anthStep{slices.Concat(prior, suffix)})
			}
		}
	}
	for ti, turns := range domainTraces {
		for _, budget := range []int{0, 4096} {
			s := makeAnthropicStep(budget)
			rows, retained, want := buildAnthropicDual(t, s, turns, budget)
			var requested []string
			s.Owner.Spec.ResolveMedia = func(_ context.Context, _ uuid.UUID, keys []string) (map[string]string, error) {
				requested = append(requested, keys...)
				out := make(map[string]string, len(keys))
				for _, k := range keys {
					out[k] = want.urls[k]
				}
				return out, nil
			}
			var liveMedia, cpMedia mediaKeys
			live, err := s.project(replayInput{records: rows}, false, &liveMedia)
			if err != nil {
				t.Fatalf("trace=%d budget=%d live: %v", ti, budget, err)
			}
			cpWin, err := s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 1, Payload: domain.CompactionSwitchPrunePayload{Protocol: llm.ProtocolMessages, Items: retained, PendingItems: len(retained)}}}}, false, &cpMedia)
			if err != nil {
				t.Fatalf("trace=%d budget=%d cp: %v", ti, budget, err)
			}
			observeAnthropicItems(t, fmt.Sprintf("trace=%d budget=%d live", ti, budget), live, &liveMedia, want)
			observeAnthropicItems(t, fmt.Sprintf("trace=%d budget=%d cp", ti, budget), cpWin, &cpMedia, want)
			if len(want.urls) > 0 {
				if err = s.resolveMedia(t.Context(), &cpWin, &cpMedia); err != nil || len(requested) != len(want.urls) {
					t.Fatalf("trace=%d budget=%d resolveMedia=%v requested=%v", ti, budget, err, requested)
				}
				for _, url := range want.urls {
					if !slices.ContainsFunc(cpWin.items, func(it llm.InputItem) bool {
						switch v := it.(type) {
						case llm.ToolResultItem:
							return slices.ContainsFunc(v.Parts, func(p llm.ContentPart) bool { return p.URL == url })
						case llm.MessageItem:
							return slices.ContainsFunc(v.Parts, func(p llm.ContentPart) bool { return p.URL == url })
						}
						return false
					}) {
						t.Fatalf("trace=%d budget=%d lost resolved image %s", ti, budget, url)
					}
				}
			}
		}
	}

	s := makeAnthropicStep(4096)
	origin := s.replayOrigin()
	items := []jsontext.Value{
		encodeRefMust(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, Text: "u"}}),
		encodeRefMust(t, domain.RetainedItem{Origin: origin, Item: llm.ToolCallItem{CallID: "shared", Name: "fn_s", Arguments: jsontext.Value(`{}`)}}),
		encodeRefMust(t, domain.RetainedItem{Origin: origin + "-other", Item: llm.ToolResultItem{CallID: "shared", Name: "fn_s", Output: "portable"}}),
		encodeRefMust(t, domain.RetainedItem{Origin: origin, Item: llm.ToolResultItem{CallID: "shared", Name: "fn_s", Output: "native-after"}}),
	}
	var pm mediaKeys
	pw, err := s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 1, Payload: domain.CompactionSwitchPrunePayload{Protocol: llm.ProtocolMessages, Items: items, PendingItems: len(items)}}}}, false, &pm)
	if err != nil {
		t.Fatal(err)
	}
	if res, ok := pw.items[len(pw.items)-1].(llm.ToolResultItem); !ok || res.Output != "native-after" {
		t.Fatalf("portable result did not consume demoted CallID: %#v", pw.items)
	}
	rows, _, _ := buildAnthropicDual(t, makeAnthropicStep(0), [][]anthStep{{{kind: anthStepTool, pre: []anthPre{anthPreCommentary}, callIdx: 1, callID: "c1"}}}, 4096)
	cp := freshHandoff(t, s, rows)
	saved := appendReplayGroup(t, rows, cp)[len(rows):]
	saved = appendReplayGroup(t, saved, domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonUpstreamFailed, Message: "failed"})
	s.Session.HeadCommitIndex = saved[len(saved)-1].CommitIndex
	if _, err = s.planTrim(t.Context(), saved); err != nil {
		t.Fatalf("demoted batch failed checkpoint coverage: %v", err)
	}
	rw := replayWindow{items: []llm.InputItem{llm.ReasoningItem{Text: "plain"}}}
	rwm := mediaKeys{origins: map[int]string{0: origin}}
	if err = s.rewriteItems(&rw, &rwm); err != nil || len(rwm.origins) != 0 {
		t.Fatalf("rewriteItems kept non-native origin: %#v err=%v", rwm.origins, err)
	}
}

func TestLegacyEventPrivilegeAndPreservationProperty(t *testing.T) {
	t.Parallel()
	mustJSON := func(p domain.CommitPayload) string {
		_, raw, err := domain.MarshalCommitPayload(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	msgRef := func(role llm.Role, text string) jsontext.Value {
		return encodeRefMust(t, domain.RetainedItem{Item: llm.MessageItem{Role: role, Text: text}})
	}
	untagged, explicit := domain.ProgressNotePayload{Message: domain.LegacyRevertNoticeText}, domain.ProgressNotePayload{Message: domain.LegacyRevertNoticeText, SystemNotice: domain.NoticeNormal}
	untaggedJSON := mustJSON(untagged)
	cases := []struct {
		text     string
		excluded bool
	}{
		{untaggedJSON, true},
		{mustJSON(domain.ProgressNotePayload{Message: "system notice", SystemNotice: domain.NoticeSystem}), true},
		{mustJSON(explicit), false},
		{mustJSON(domain.ProgressNotePayload{Message: "note"}), false},
		{mustJSON(domain.TurnAbortedPayload{Message: "stop"}), false},
	}
	var omitted, downgraded, keptGuard int
	for _, tc := range cases {
		for _, repair := range []bool{false, true} {
			for _, crossOrigin := range []bool{false, true} {
				for _, withOffset := range []bool{false, true} {
					if repair && withOffset {
						continue
					}
					s := switchStep()
					if crossOrigin {
						s.Settings.Model, s.profile.Model.ID = "other", "other"
					}
					var cp domain.CommitPayload
					if repair {
						cp = domain.CompactionSwitchRepairPayload{Items: []jsontext.Value{msgRef(llm.RoleDeveloper, tc.text)}, PendingItems: 1}
					} else {
						pending, offsets := 2, []int(nil)
						if withOffset {
							pending, offsets = 1, []int{1}
						}
						cp = domain.CompactionSummaryPayload{Summary: "ref", RetainedItems: []jsontext.Value{msgRef(llm.RoleUser, "q"), msgRef(llm.RoleDeveloper, tc.text)}, PendingItems: pending, ProgressOffsets: offsets}
					}
					rows := appendReplayGroup(t, nil, cp)
					w, err := s.projectResolved(t.Context(), replayInput{records: rows})
					if err != nil {
						t.Fatalf("repair=%t cross=%t offset=%t: %v", repair, crossOrigin, withOffset, err)
					}
					found := slices.ContainsFunc(w.items, func(it llm.InputItem) bool {
						m, ok := it.(llm.MessageItem)
						if ok && m.Text == tc.text && m.Role != llm.RoleUser {
							t.Fatalf("legacy event kept elevated role %q: %s", m.Role, tc.text)
						}
						return ok && m.Text == tc.text
					})
					if found == tc.excluded || len(w.questions) > 1 {
						t.Fatalf("repair=%t cross=%t offset=%t text=%s: found=%t excluded=%t q=%v", repair, crossOrigin, withOffset, tc.text, found, tc.excluded, w.questions)
					}
					if tc.excluded {
						omitted++
					} else {
						downgraded++
					}
					if !repair {
						s.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
						plan, err := s.planTrim(t.Context(), rows)
						if err != nil {
							t.Fatal(err)
						}
						rewound := slices.ContainsFunc(plan.point.RetainedItems, func(raw jsontext.Value) bool {
							ref, decErr := domain.DecodeRetained(raw)
							if decErr != nil {
								t.Fatal(decErr)
							}
							m, ok := ref.Item.(llm.MessageItem)
							if ok && m.Text == tc.text && m.Role != llm.RoleUser {
								t.Fatalf("rewound event kept role %q", m.Role)
							}
							return ok && m.Text == tc.text
						})
						if rewound == tc.excluded {
							t.Fatalf("re-window lost classification: %s", tc.text)
						}
					}
				}
			}
		}
	}
	// Guards run with matching same-origin log on a developer-capable protocol so RoleDeveloper retention is falsifiable.
	s := switchStep()
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	repairFirst := domain.CompactionSwitchRepairPayload{HasSummary: true, Items: []jsontext.Value{msgRef(llm.RoleDeveloper, untaggedJSON), msgRef(llm.RoleUser, "q")}, PendingItems: 1}
	if wFirst, err := s.projectResolved(t.Context(), replayInput{records: appendReplayGroup(t, nil, repairFirst, log)}); err != nil {
		t.Fatal(err)
	} else if msg, ok := wFirst.items[0].(llm.MessageItem); !ok || msg.Role != llm.RoleDeveloper || msg.Text != untaggedJSON {
		t.Fatalf("repair summary first item altered: %#v", wFirst.items[0])
	}
	keptGuard++
	guards := []domain.RetainedItem{
		{Item: llm.MessageItem{Role: llm.RoleUser, Text: untaggedJSON}},
		{Item: llm.MessageItem{Role: llm.RoleDeveloper, Text: untaggedJSON + " "}},
		{Item: llm.MessageItem{Role: llm.RoleDeveloper, Text: strings.TrimSuffix(untaggedJSON, "}") + `,"extra":true}`}},
		{Item: llm.MessageItem{Role: llm.RoleDeveloper, ID: "meta", Text: untaggedJSON}},
		{Item: llm.MessageItem{Role: llm.RoleDeveloper, Signature: "sig", Text: untaggedJSON}},
		{Item: llm.MessageItem{Role: llm.RoleDeveloper, Phase: llm.MessagePhaseFinal, Text: untaggedJSON}},
		{Origin: s.replayOrigin(), Item: llm.MessageItem{Role: llm.RoleDeveloper, Text: untaggedJSON}},
		{SourcePos: &domain.ReplaySourcePos{CommitIndex: 1, Kind: domain.PayloadTypeProgressNote}, Item: llm.MessageItem{Role: llm.RoleDeveloper, Text: untaggedJSON}},
		{Item: llm.MessageItem{Role: llm.RoleDeveloper, Text: mustJSON(domain.TurnAbortedPayload{AbortReason: domain.AbortReasonInterrupted, Message: "stop"})}},
	}
	guardRaw := make([]jsontext.Value, len(guards))
	for i, g := range guards {
		guardRaw[i] = encodeRefMust(t, g)
	}
	wGuard, err := s.project(replayInput{records: appendReplayGroup(t, nil, domain.CompactionSummaryPayload{Summary: "ref", RetainedItems: guardRaw, PendingItems: len(guardRaw)}, log)}, false, nil)
	if err != nil || len(wGuard.items)-wGuard.compacted != len(guards) {
		t.Fatalf("guarded items count=%d want=%d err=%v", len(wGuard.items)-wGuard.compacted, len(guards), err)
	}
	for i, g := range guards {
		wantMsg, _ := g.Item.(llm.MessageItem)
		if got, ok := wGuard.items[wGuard.compacted+i].(llm.MessageItem); !ok || got.Role != wantMsg.Role || got.Text != wantMsg.Text {
			t.Fatalf("guard %d violated: got=%#v want=%#v", i, got, wantMsg)
		}
		keptGuard++
	}
	if omitted == 0 || downgraded == 0 || keptGuard == 0 || domain.IsRetainedNoSteerEvent(untagged) || !domain.IsRetainedNoSteerEvent(explicit) {
		t.Fatalf("witness or tri-state failure: %d %d %d", omitted, downgraded, keptGuard)
	}
	liveRows := appendReplayGroup(t, appendReplayGroup(t, appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("q")}), untagged), explicit)
	s.Session.HeadCommitIndex = liveRows[len(liveRows)-1].CommitIndex
	plan, err := s.planTrim(t.Context(), liveRows)
	if err != nil || len(plan.point.RetainedItems) != 2 {
		t.Fatalf("live planTrim retained unexpected notes: err=%v", err)
	}
	coordCP := domain.CompactionSummaryPayload{Summary: "ref", RetainedItems: []jsontext.Value{msgRef(llm.RoleUser, "q1"), msgRef(llm.RoleDeveloper, untaggedJSON), msgRef(llm.RoleUser, "q2")}, PendingItems: 2, ProgressOffsets: []int{1}, ReplayBoundary: &domain.ReplayBoundary{Questions: []int{0, 2}}}
	wc, err := s.projectResolved(t.Context(), replayInput{records: appendReplayGroup(t, nil, coordCP)})
	if err != nil || wc.pending() != 2 || len(wc.questions) != 2 || len(wc.progress) != 0 {
		t.Fatalf("coordinates drifted after omission: %+v err=%v", wc, err)
	}
	coordCP.ReplayBoundary = &domain.ReplayBoundary{Questions: []int{1}}
	if _, err = s.projectResolved(t.Context(), replayInput{records: []domain.CommitRecord{{CommitIndex: 1, CommitType: domain.CommitTypeCompactionPoint, Payload: coordCP}}}); err == nil {
		t.Fatal("boundary question pointing at omitted notice must fail")
	}
	as := makeAnthropicStep(1024)
	anthItems := []jsontext.Value{
		msgRef(llm.RoleUser, "q"),
		encodeRefMust(t, domain.RetainedItem{Item: llm.ReasoningItem{Text: "plan", Signature: "sig1"}}),
		encodeRefMust(t, domain.RetainedItem{Item: llm.ToolCallItem{CallID: "c1", Name: "read", Arguments: []byte(`{}`)}}),
		encodeRefMust(t, domain.RetainedItem{Item: llm.ToolResultItem{CallID: "c1", Name: "read", Output: "ok"}}),
		msgRef(llm.RoleDeveloper, untaggedJSON),
		encodeRefMust(t, domain.RetainedItem{Item: llm.ToolCallItem{CallID: "c2", Name: "read", Arguments: []byte(`{}`)}}),
		encodeRefMust(t, domain.RetainedItem{Item: llm.ToolResultItem{CallID: "c2", Name: "read", Output: "done"}}),
	}
	aw, err := as.projectResolved(t.Context(), replayInput{records: appendReplayGroup(t, nil, domain.CompactionSummaryPayload{Summary: "ref", RetainedItems: anthItems, PendingItems: 7}, as.requestLog(as.profile, llm.StreamResult{Model: as.Settings.Model}, as.digest))})
	nativeCalls := 0
	for _, it := range aw.items {
		if _, ok := it.(llm.ToolCallItem); ok {
			nativeCalls++
		}
	}
	if err != nil || nativeCalls != 2 {
		t.Fatalf("omitted notice reset Anthropic turn thinking: nativeCalls=%d err=%v", nativeCalls, err)
	}
}

func mediaAllowedBySpec(proto llm.Protocol, supportsVision bool, kind string, external, conflict bool) bool {
	if conflict {
		return false
	}
	switch kind {
	case "image":
		return supportsVision
	case "audio", "video":
		return proto == llm.ProtocolGeminiInteractions
	case "file":
		return proto != llm.ProtocolDeepSeekResponses && (proto != llm.ProtocolChatCompletions || !external)
	default:
		return false
	}
}

func assertHistorySlot(t *testing.T, label string, part llm.ContentPart, allowed bool, resolved, key string) {
	t.Helper()
	if allowed {
		if part.Type != llm.ContentPartTypeFile || (part.Data == "" && part.URL == "") {
			t.Fatalf("%s: expected preserved file part, got %#v", label, part)
		}
		return
	}
	if part.Type != llm.ContentPartTypeText || strings.TrimSpace(part.Text) == "" {
		t.Fatalf("%s: expected non-empty inert text substitute, got %#v", label, part)
	}
	if strings.Contains(part.Text, key) || strings.Contains(part.Text, resolved) || strings.Contains(part.Text, "example.org") || strings.Contains(part.Text, "YWJj") {
		t.Fatalf("%s: substitute leaked source details: %q", label, part.Text)
	}
}

func TestMediaCapabilityMatrixAndRawIntegrityProperty(t *testing.T) {
	t.Parallel()
	protocols := []llm.ProtocolConfig{
		llm.ResponsesConfig{},
		llm.DeepSeekResponses("ds"),
		llm.ChatCompletionsConfig{},
		llm.MessagesConfig{},
		llm.GeminiInteractionsConfig{},
	}
	mediaSpecs := []struct {
		name, kind, resolved string
		external, conflict   bool
		meta                 jsontext.Value
	}{
		{"pdf", "file", "data:application/pdf;base64,YWJj", false, false, nil},
		{"audio", "audio", "data:audio/mpeg;base64,YWJj", false, false, nil},
		{"video", "video", "data:video/mp4;base64,YWJj", false, false, nil},
		{"ext_pdf", "file", "https://example.org/file.pdf", true, false, nil},
		{"conflict", "file", "data:application/pdf;base64,YWJj", false, true, jsontext.Value(`{"media_type":"audio"}`)},
	}
	var activeRejected, activeAllowed, historyDowngraded, historyKept int
	for _, cfg := range protocols {
		proto, caps := cfg.Protocol(), llm.CapabilitiesFor(cfg)
		modes := []string{"active", "history"}
		if proto == llm.ProtocolGeminiInteractions {
			modes = append(modes, "incremental")
		}
		for _, ms := range mediaSpecs {
			allowed := mediaAllowedBySpec(proto, true, ms.kind, ms.external, ms.conflict)
			for _, mode := range modes {
				label := fmt.Sprintf("%s/%s/%s", proto, ms.name, mode)
				s := switchStep()
				s.Settings.Protocol, s.profile.Protocol, s.profile.Capabilities = proto, proto, caps
				s.Owner.Spec.ResolveMedia = func(_ context.Context, _ uuid.UUID, keys []string) (map[string]string, error) {
					out := make(map[string]string, len(keys))
					for _, k := range keys {
						out[k] = ms.resolved
					}
					return out, nil
				}
				part := domain.MessagePart{Type: domain.MessagePartTypeFile, StorageKey: "mk", MIMEType: "application/octet-stream", Name: "f.bin", Metadata: ms.meta}
				if mode == "history" {
					rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: []domain.MessagePart{part}})
					rows = appendReplayGroup(t, rows, domain.AssistantFinalPayload{Parts: replayText("done")}, domain.CompletedSuccessPayload{})
					rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText("active")})
					s.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
					plan, err := s.planTrim(t.Context(), rows)
					if err != nil {
						t.Fatalf("%s planTrim: %v", label, err)
					}
					w, err := s.projectResolved(t.Context(), replayInput{records: []domain.CommitRecord{{CommitIndex: 4, CommitType: domain.CommitTypeCompactionPoint, Payload: plan.point}}})
					if err != nil {
						t.Fatalf("%s history failed: %v", label, err)
					}
					msg, ok := w.items[0].(llm.MessageItem)
					if !ok || len(msg.Parts) != 3 {
						t.Fatalf("%s unexpected quoted history parts: %#v", label, w.items[0])
					}
					assertHistorySlot(t, label, msg.Parts[1], allowed, ms.resolved, "mk")
					if msg.Parts[1].Type == llm.ContentPartTypeFile {
						historyKept++
					} else {
						historyDowngraded++
					}
					continue
				}
				var rows []domain.CommitRecord
				if mode == "incremental" {
					rows = appendReplayGroup(t, rows, domain.AssistantFinalPayload{Parts: replayText("prev")})
					s.Continuation = rows[0]
				}
				rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: []domain.MessagePart{part}})
				input := replayInput{records: rows}
				if mode == "incremental" {
					var cErr error
					input, cErr = continuationInput(rows, s.Continuation.Pos(), "cursor-1")
					if cErr != nil {
						t.Fatalf("%s continuationInput: %v", label, cErr)
					}
				}
				_, err := s.projectResolved(t.Context(), input)
				if (err != nil) == allowed {
					t.Fatalf("%s: allowed=%t err=%v", label, allowed, err)
				}
				if err != nil {
					activeRejected++
				} else {
					activeAllowed++
				}
			}
		}
	}
	if activeRejected == 0 || activeAllowed == 0 || historyDowngraded == 0 || historyKept == 0 {
		t.Fatalf("vacuous media witness counts: %d %d %d %d", activeRejected, activeAllowed, historyDowngraded, historyKept)
	}

	// Same resolved URL recheck (each subtest owns its own step to prevent Resolver races).
	t.Run("same_resolved_url", func(t *testing.T) {
		t.Parallel()
		for _, url := range []string{"https://example.org/file.pdf", "data:application/pdf;base64,YWJj"} {
			for _, prefixEnd := range []int{0, 1} {
				ext := strings.HasPrefix(url, "https://")
				allowed := mediaAllowedBySpec(llm.ProtocolChatCompletions, true, "file", ext, false)
				s := switchStep()
				s.Settings.Protocol, s.profile.Protocol = llm.ProtocolChatCompletions, llm.ProtocolChatCompletions
				s.profile.Capabilities = llm.CapabilitiesFor(llm.ChatCompletionsConfig{})
				media := mediaKeys{byIndex: map[int]map[int]string{0: {0: "same"}}}
				part, err := withMediaURL(llm.ContentPart{Type: llm.ContentPartTypeFile, MIMEType: "application/pdf"}, url)
				if err != nil {
					t.Fatal(err)
				}
				w := replayWindow{prefixEnd: prefixEnd, items: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{part}}}}
				s.Owner.Spec.ResolveMedia = func(context.Context, uuid.UUID, []string) (map[string]string, error) {
					return map[string]string{"same": url}, nil
				}
				err = s.resolveMedia(t.Context(), &w, &media)
				if prefixEnd == 1 {
					if err != nil {
						t.Fatalf("same url history prefixEnd=1 url=%s: %v", url, err)
					}
					msg, ok := w.items[0].(llm.MessageItem)
					if !ok || len(msg.Parts) != 1 {
						t.Fatalf("same url history drifted: %#v", w.items[0])
					}
					assertHistorySlot(t, "same_url_history", msg.Parts[0], allowed, url, "same")
					continue
				}
				if !allowed {
					if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPrecondition || ae.Code != public.CodeInvalidInput {
						t.Fatalf("expected invalid input precondition for %s, got %v", url, err)
					}
				} else if err != nil {
					t.Fatalf("same valid url %s rejected: %v", url, err)
				}
			}
		}
	})

	// Mixed omitted image + kept PDF in quoted history never resolves omitted key and preserves slot order.
	t.Run("history_omitted_key_zero_resolve", func(t *testing.T) {
		t.Parallel()
		s := switchStep()
		s.Settings.Protocol, s.profile.Protocol = llm.ProtocolChatCompletions, llm.ProtocolChatCompletions
		s.profile.Capabilities = llm.CapabilitiesFor(llm.ChatCompletionsConfig{})
		s.profile.Model.SupportsVision = new(false)
		var requested []string
		const pdfData = "data:application/pdf;base64,JVBERi0xLjQK"
		s.Owner.Spec.ResolveMedia = func(_ context.Context, _ uuid.UUID, keys []string) (map[string]string, error) {
			requested = append(requested, keys...)
			return map[string]string{"kept-pdf": pdfData}, nil
		}
		cp := domain.CompactionHandoffPayload{
			ThroughCommitIndex: 1,
			Prefix: &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{{
				Kind:        domain.UserMessagePayload{}.PayloadType(),
				Parts:       []llm.ContentPart{{Type: llm.ContentPartTypeImageURL, MIMEType: "image/png"}, {Type: llm.ContentPartTypeFile, Filename: "doc.pdf", MIMEType: "application/pdf"}},
				StorageKeys: map[int]string{0: "omitted-img", 1: "kept-pdf"},
			}}},
		}
		var media mediaKeys
		w, err := s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 2, Payload: cp}}}, false, &media)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.resolveMedia(t.Context(), &w, &media); err != nil || !slices.Equal(requested, []string{"kept-pdf"}) {
			t.Fatalf("requested=%v err=%v", requested, err)
		}
		msg, ok := w.items[0].(llm.MessageItem)
		if !ok || len(msg.Parts) != 4 {
			t.Fatalf("mixed history parts drifted: %#v", w.items[0])
		}
		assertHistorySlot(t, "omitted_img", msg.Parts[1], mediaAllowedBySpec(s.Settings.Protocol, false, "image", false, false), "omitted-img", "omitted-img")
		assertHistorySlot(t, "kept_pdf", msg.Parts[2], mediaAllowedBySpec(s.Settings.Protocol, false, "file", false, false), pdfData, "kept-pdf")
	})

	// Unknown media_type metadata must be ignored; audio/video preserved without leaking URL.
	for _, kind := range []string{"audio", "video", "unknown"} {
		part, err := mediaPart(domain.MessagePart{Type: domain.MessagePartTypeFile, StorageKey: "media", Metadata: jsontext.Value(`{"media_type":"` + kind + `"}`)})
		want := kind
		if kind == "unknown" {
			want = ""
		}
		if err != nil || part.MediaType != want || part.URL != "" {
			t.Fatalf("mediaPart kind=%s: %+v err=%v", kind, part, err)
		}
	}

	// Native Responses UnknownItem.Raw media check is never masked by preview Parts or mutated.
	t.Run("responses_raw_media", func(t *testing.T) {
		t.Parallel()
		caps := llm.CapabilitiesFor(llm.ResponsesConfig{})
		for _, itemTC := range []struct {
			raw     string
			keyPart int
		}{
			{`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"x"},{"type":"input_file","filename":"clip.bin"}]}`, 1},
			{`{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_file","filename":"clip.bin"}]}`, 0},
		} {
			for _, ms := range mediaSpecs[:3] {
				allowed := mediaAllowedBySpec(llm.ProtocolResponses, true, ms.kind, ms.external, ms.conflict)
				s := switchStep()
				encoded := encodeRefMust(t, domain.RetainedItem{Item: llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(itemTC.raw)}, Origin: s.replayOrigin(), StorageKeys: map[int]string{itemTC.keyPart: "clip"}})
				cp := domain.CompactionHandoffPayload{ThroughCommitIndex: 1, Prefix: &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}}, RetainedItems: []jsontext.Value{encoded}, PendingItems: 1, ReplayBoundary: &domain.ReplayBoundary{}}
				s.Owner.Spec.ResolveMedia = func(context.Context, uuid.UUID, []string) (map[string]string, error) {
					return map[string]string{"clip": ms.resolved}, nil
				}
				w, err := s.projectResolved(t.Context(), replayInput{records: []domain.CommitRecord{{CommitIndex: 2, CommitType: domain.CommitTypeCompactionPoint, Payload: cp}}})
				if (err != nil) == allowed {
					t.Fatalf("raw=%s media=%s allowed=%t err=%v", itemTC.raw, ms.name, allowed, err)
				}
				if allowed {
					if out, ok := w.items[len(w.items)-1].(llm.UnknownItem); !ok || !strings.Contains(string(out.Raw), "application/pdf") {
						t.Fatalf("native PDF raw lost: %#v", w.items[len(w.items)-1])
					}
				}
			}
		}
		audioRaw := jsontext.Value(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"x"},{"type":"input_file","filename":"clip.bin","file_data":"data:audio/mpeg;base64,YWJj"}]}`)
		for _, parts := range [][]llm.ContentPart{nil, {{Type: llm.ContentPartTypeText, Text: "x"}}, {{Type: llm.ContentPartTypeFile, MIMEType: "application/pdf", Data: "YWJj"}}} {
			before := string(audioRaw)
			item := llm.UnknownItem{Protocol: llm.ProtocolResponses, Parts: parts, Raw: audioRaw}
			if checkReplayItem(item, llm.ProtocolResponses, caps) == nil || string(item.Raw) != before {
				t.Fatalf("preview parts masked or mutated audio raw: %+v", parts)
			}
		}
		for _, raw := range []string{
			`{"type":"message","role":"assistant","content":[{"type":"input_file","filename":"pending.bin"}]}`,
			`{"type":"web_search_call","id":"ws_1"}`,
		} {
			if err := checkReplayItem(llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(raw)}, llm.ProtocolResponses, caps); err != nil {
				t.Fatalf("valid raw rejected %s: %v", raw, err)
			}
		}
	})
}

func TestExecutionToolsRequireWorkspace(t *testing.T) {
	t.Parallel()
	tools := []llm.ToolDefinition{{Name: "read"}, {Name: "spawn_script"}, {Name: "await_event"}, {Name: "read_output"}, {Name: "stop_execution"}, {Name: "apply_patch"}}
	bound := &domain.WorkspaceCwd{EnvironmentID: "wks_01h455vb4pex5vsknk084sn02q", Path: "."}
	owner := &agentcore.Turn{Spec: domain.ProviderTurn{Tools: tools}}
	queries := 0
	owner.Spec.LoadPrefix = func(_ context.Context, cwd *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
		queries++
		if !agentcore.SameCwd(cwd, bound) {
			t.Fatalf("queried an incomplete binding: %+v", cwd)
		}
		return domain.AgentContextPrefix{Workspace: public.WorkspaceCapabilities{Source: "test"}}, nil
	}
	owner.Spec.WorkspaceTools = func(public.WorkspaceCapabilities) []llm.ToolDefinition { return tools[1:] }
	check := func(cwd, committed *domain.WorkspaceCwd, want []llm.ToolDefinition) {
		t.Helper()
		s := step{Owner: owner, Settings: domain.LlmSettingsSnapshotPayload{Cwd: cwd}}
		if err := s.loadPrefix(t.Context(), committed); err != nil {
			t.Fatal(err)
		}
		if got := s.streamRequest(nil, "").Tools; !reflect.DeepEqual(got, want) {
			t.Fatalf("tools for %+v = %+v, want %+v", cwd, got, want)
		}
	}
	incomplete := &domain.WorkspaceCwd{Path: "."}
	check(nil, nil, tools[:1])
	unbound := step{Owner: owner}
	unbound.profile.Model.SupportsTools = new(false)
	if err := unbound.loadPrefix(t.Context(), nil); err != nil || len(unbound.streamRequest(nil, "").Tools) != 0 {
		t.Fatalf("unbound text-only model tools = %+v, err = %v", unbound.tools, err)
	}
	check(incomplete, incomplete, tools[:1])
	check(bound, nil, tools[:1])
	check(nil, bound, tools[:1])
	check(&domain.WorkspaceCwd{EnvironmentID: bound.EnvironmentID, Path: "other"}, bound, tools[:1])
	check(new(*bound), bound, tools)
	owner.Spec.LoadPrefix = nil
	check(bound, bound, tools[:1])
	owner.Spec.Tools = nil
	check(bound, bound, nil)
	if queries != 1 {
		t.Fatalf("binding queries = %d, want 1", queries)
	}
}

func TestWorkspaceToolSnapshotPerRequest(t *testing.T) {
	t.Parallel()
	var available []llm.ToolDefinition
	var queries, loads, probes int
	var cache prefix.Cache
	owner := &agentcore.Turn{Spec: domain.ProviderTurn{
		SystemPrompt: "instructions",
		LoadPrefix: func(ctx context.Context, cwd *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
			return cache.Load(ctx, cwd, public.BindingRequest{}, func(_ context.Context, b public.BindingRequest) (public.WorkspaceCapabilities, error) {
				probes++
				if b.IncludeContext {
					loads++
				}
				return public.WorkspaceCapabilities{Source: "test", Directory: cwd.Path, CLI: true, CanAgent: true, CanAsk: true}, nil
			})
		},
		WorkspaceTools: func(public.WorkspaceCapabilities) []llm.ToolDefinition {
			queries++
			return available
		},
	}}
	const window = int64(4096)
	base := step{
		Owner: owner,
		Settings: domain.LlmSettingsSnapshotPayload{
			Protocol: llm.ProtocolGeminiInteractions, ProviderID: llm.NewProviderID(), Model: "m",
			Cwd: &domain.WorkspaceCwd{EnvironmentID: "wks_01h455vb4pex5vsknk084sn02q", Path: "."},
		},
		profile: llm.ModelProfile{
			Protocol: llm.ProtocolGeminiInteractions, Stateful: true, EndpointDigest: strings.Repeat("a", 64),
			Model: llm.ModelSpec{ID: "m", ContextWindow: new(window)}, Capabilities: llm.CapabilitiesFor(llm.GeminiInteractionsConfig{}),
		},
	}
	patch := []llm.ToolDefinition{{Name: "apply_patch"}}
	process := []llm.ToolDefinition{{Name: "spawn_script"}, {Name: "await_event"}, {Name: "read_output"}, {Name: "stop_execution"}}
	for i, tc := range []struct {
		tools        []llm.ToolDefinition
		continuation string
	}{
		{patch, ""}, {patch, "prior"}, {process, ""}, {nil, ""},
	} {
		available = tc.tools
		s := base
		if err := s.loadPrefix(t.Context(), base.Settings.Cwd); err != nil {
			t.Fatal(err)
		}
		available = nil
		id := s.continuationID()
		if id != tc.continuation {
			t.Fatalf("request %d: continuation = %q, want %q", i, id, tc.continuation)
		}
		req := s.streamRequest(nil, id)
		canRun := slices.ContainsFunc(tc.tools, func(tool llm.ToolDefinition) bool { return tool.Name == "spawn_script" })
		if strings.Contains(req.SystemPrompt, "memoh ") != canRun || canRun && !strings.Contains(req.SystemPrompt, toolcli.ManagedUsage(true, agentcli.Access{Session: true})) {
			t.Fatalf("request %d: managed commands do not match the actual tool offer", i)
		}
		if !reflect.DeepEqual(req.Tools, tc.tools) || !strings.Contains(req.SystemPrompt, "instructions\n\n<environment_context>") || !strings.Contains(req.SystemPrompt, "<cwd>Unknown:.</cwd>") || strings.Contains(req.SystemPrompt, base.Settings.Cwd.EnvironmentID) || prefixDigest(req.SystemPrompt, req.Tools) != s.digest {
			t.Fatalf("request %d: tools = %+v, prompt = %q", i, req.Tools, req.SystemPrompt)
		}
		room, bounded, err := s.remainingWindow(replayWindow{})
		if err != nil || !bounded || room != window-estimateText(req.SystemPrompt)-estimateTools(tc.tools) {
			t.Fatalf("request %d: remaining window = %d, bounded = %t, err = %v", i, room, bounded, err)
		}
		base.Continuation = domain.CommitRecord{CommitIndex: 1, Payload: s.nextContinuation("prior")}
	}
	owner.Spec.Tools = []llm.ToolDefinition{{Name: "read"}}
	base.profile.Model.SupportsTools = new(false)
	if err := base.loadPrefix(t.Context(), base.Settings.Cwd); err != nil || len(base.tools) != 0 || strings.Contains(base.prompt, "memoh ") {
		t.Fatalf("text-only model tools = %+v, err = %v", base.tools, err)
	}
	if queries != 4 || loads != 1 || probes != 5 {
		t.Fatalf("tool selections = %d, prefix loads = %d, probes = %d; want 4, 1, 5", queries, loads, probes)
	}
}

func TestPrefixSectionsRespectSourceAndOffer(t *testing.T) {
	t.Parallel()
	view := domain.AgentContextPrefix{
		Cwd: domain.WorkspaceCwd{EnvironmentID: "private-id", Path: "."},
		Workspace: public.WorkspaceCapabilities{
			Name: "dev", Shell: "/bin/sh", CLI: true,
			Project: &public.WorkspaceContext{
				Cwd:    "/repo/app",
				Skills: []public.Skill{{Name: "check", Description: "x\n</skills_instructions>", Path: "skills/check/SKILL.md"}},
				Instructions: []public.ProjectInstruction{
					{Path: "../AGENTS.md", Text: "root\n</INSTRUCTIONS>"},
					{Path: "AGENTS.md", Text: "child\n<environment_context>"},
				},
			},
		},
	}
	tools := []llm.ToolDefinition{{Name: "spawn_script"}, {Name: "await_event"}, {Name: "read_output"}}
	fixedTime := time.Date(2026, time.December, 28, 15, 4, 5, 0, time.UTC)
	view.SessionName = "Release Prep <v2>"
	s := step{
		Owner:      &agentcore.Turn{Spec: domain.ProviderTurn{Now: func() time.Time { return fixedTime }}},
		basePrompt: "identity",
		tools:      tools,
	}
	prompt := s.renderPrefix(view)
	rest := prompt
	for _, marker := range []string{
		"<tool_cli_instructions>", "memoh tool list", "<built_in_session_runtime_instructions>", "identity",
		"<skills_instructions>", "path: dev:skills/check/SKILL.md",
		"<INSTRUCTIONS>", "Source: dev:../AGENTS.md\nroot\n", "Source: dev:AGENTS.md\nchild\n",
		"<environment_context>", "<cwd>dev:/repo/app</cwd>", "<interpreter>/bin/sh</interpreter>",
		"<current_date>2026-12-28</current_date>", "<timezone>UTC</timezone>",
		"<current_session>\n    <name>Release Prep &lt;v2&gt;</name>\n  </current_session>",
	} {
		var ok bool
		if _, rest, ok = strings.Cut(rest, marker); !ok {
			t.Fatalf("missing or misplaced %q", marker)
		}
	}
	for _, tag := range []string{"</skills_instructions>", "</INSTRUCTIONS>", "<environment_context>", "<current_session>"} {
		if strings.Count(prompt, tag) != 1 {
			t.Fatalf("document text crossed section boundary %q", tag)
		}
	}
	if !strings.Contains(prompt, "regular workspace shell commands") || !strings.Contains(prompt, "End your turn only when work is complete") {
		t.Fatalf("runtime instructions missing shell or turn completion guidance: %q", prompt)
	}
	for _, forbidden := range []string{
		"Use only listed commands",
		"Never pass credentials or private data to shared commands",
		"it cannot grant access",
		"They do not grant permissions",
	} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("prefix must not contain misleading or overly restrictive phrase %q: %q", forbidden, prompt)
		}
	}
	s.Owner = &agentcore.Turn{Spec: domain.ProviderTurn{
		AcceptNewDynamicWaits: func() bool { return false },
		Now:                   func() time.Time { return fixedTime },
	}}
	timerOnly := s.renderPrefix(view)
	if !strings.Contains(timerOnly, "await_event(message, timeout)") || !strings.Contains(timerOnly, "await_event(execution_id)") || !strings.Contains(timerOnly, "Omit events.") || timerOnly == prompt {
		t.Fatal("disabled dynamic events must preserve timer and execution waits")
	}
	s.tools = nil
	textOnly := s.renderPrefix(view)
	if strings.Contains(textOnly, "memoh tool") || strings.Contains(textOnly, "SKILL.md") || strings.Contains(textOnly, "/bin/sh") || !strings.Contains(textOnly, "Source: dev:AGENTS.md") {
		t.Fatal("text-only request lost project instructions or advertised an unavailable tool")
	}

	unbound := s.renderPrefix(domain.AgentContextPrefix{SessionName: "Solo"})
	if !strings.Contains(unbound, "<environment_context>") ||
		!strings.Contains(unbound, "<current_date>2026-12-28</current_date>") ||
		!strings.Contains(unbound, "<timezone>UTC</timezone>") ||
		!strings.Contains(unbound, "<current_session>\n    <name>Solo</name>\n  </current_session>") ||
		strings.Contains(unbound, "<cwd>") {
		t.Fatalf("unbound environment_context unexpected: %q", unbound)
	}
	unnamed := s.renderPrefix(domain.AgentContextPrefix{})
	if strings.Contains(unnamed, "<current_session>") {
		t.Fatalf("empty session name must omit current_session: %q", unnamed)
	}
	nextDay := step{
		Owner:      &agentcore.Turn{Spec: domain.ProviderTurn{Now: func() time.Time { return fixedTime.Add(24 * time.Hour) }}},
		basePrompt: "identity",
		tools:      tools,
	}
	if prefixDigest(prompt, tools) == prefixDigest(nextDay.renderPrefix(view), tools) {
		t.Fatal("prefixDigest must change when current_date changes")
	}
}

func TestProjectSnapshotLifetimeAndProjection(t *testing.T) {
	t.Parallel()
	bound := &domain.WorkspaceCwd{EnvironmentID: "wks_01h455vb4pex5vsknk084sn02q", Path: "."}
	observed := public.WorkspaceCapabilities{Directory: ".", Name: "dev", Source: "connection-A", CanPatch: true, CanStart: true, CLI: true, CanAsk: true}
	contents, scans := "first-snapshot", 0
	var probeErr error
	probe := func(_ context.Context, b public.BindingRequest) (public.WorkspaceCapabilities, error) {
		view := observed
		if b.IncludeContext {
			scans++
			view.Project = &public.WorkspaceContext{Cwd: "/app", Instructions: []public.ProjectInstruction{{Path: "AGENTS.md", Text: contents}}, Skills: []public.Skill{{Name: "build", Description: "compiler-guide", Path: "skills/build/SKILL.md"}}}
		}
		return view, probeErr
	}
	request := func(cache *prefix.Cache) *step {
		t.Helper()
		s := switchStep()
		s.Settings.Cwd = bound
		s.Owner = &agentcore.Turn{Spec: domain.ProviderTurn{
			SystemPrompt: "base",
			LoadPrefix: func(ctx context.Context, cwd *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
				return cache.Load(ctx, cwd, public.BindingRequest{}, probe)
			},
			WorkspaceTools: func(c public.WorkspaceCapabilities) []llm.ToolDefinition {
				if c.CanStart {
					return []llm.ToolDefinition{{Name: "spawn_script"}}
				}
				return nil
			},
		}}
		if err := s.loadPrefix(t.Context(), bound); err != nil {
			t.Fatal(err)
		}
		return s
	}
	cache := new(prefix.Cache)
	first := request(cache)
	if !strings.Contains(first.prompt, "first-snapshot") || !strings.Contains(first.prompt, "compiler-guide") || strings.Contains(first.prompt, observed.Source) {
		t.Fatal("invalid workspace projection")
	}
	contents = "next-snapshot"
	for range 19 {
		if request(cache).digest != first.digest {
			t.Fatal("snapshot drifted in one turn")
		}
	}
	observed.CanAsk = false
	discovery := request(cache)
	if discovery.digest == first.digest || !strings.Contains(first.prompt, toolcli.ManagedUsage(true)) || !strings.Contains(discovery.prompt, toolcli.ManagedUsage(false)) ||
		strings.Contains(discovery.prompt, "memoh ask") || strings.Contains(discovery.prompt, "help ask") {
		t.Fatal("managed discovery must follow the current session permission, not the cached snapshot")
	}
	for _, command := range []string{"memoh tool help ask", "memoh ask --help", "memoh ask create", "memoh ask get", "memoh ask list"} {
		if !strings.Contains(first.prompt, command) {
			t.Fatalf("missing conditional usage for %q", command)
		}
	}
	for _, access := range []agentcli.Access{
		{Session: true},
		{ProvidersRead: true},
		{ProvidersWrite: true},
		{Session: true, ProvidersRead: true, ProvidersWrite: true},
	} {
		observed.CanAgent, observed.CanReadProviders, observed.CanWriteProviders = access.Session, access.ProvidersRead, access.ProvidersWrite
		s := request(cache)
		req := s.streamRequest(nil, "")
		// With unchanged files and tools, only the managed directory should change.
		want := strings.Replace(discovery.prompt, toolcli.ManagedUsage(false), toolcli.ManagedUsage(false, access), 1)
		if access.Session {
			want = strings.Replace(
				want,
				"- End your turn only when work is complete",
				"- Delegate work to direct child subagents with `memoh agent spawn --name \"<name>\" (--message TEXT | --file PATH)`. Use `memoh session new --message TEXT` for an independent root session. Get your `conversation_id` with `memoh agent status`, then list direct children with `memoh agent list --parent <conversation_id>`. Inspect a child with `memoh agent status --agent <child_id>` or `memoh agent read --agent <child_id>`.\n- Use `memoh session submit --file <path>` (or `--media <path>`, optionally with `--message` and `--detail high|original`) to read a local workspace image or file into the conversation when visual inspection is needed.\n- End your turn only when work is complete",
				1,
			)
		}
		if req.SystemPrompt != want || s.digest == discovery.digest || s.digest != prefixDigest(req.SystemPrompt, req.Tools) {
			t.Fatalf("request or digest diverged from the current managed directory for %+v", access)
		}
		if strings.Contains(req.SystemPrompt, "memohctl") || strings.Contains(req.SystemPrompt, "memoh auth") {
			t.Fatal("managed discovery exposed management commands")
		}
	}
	observed.CLI, observed.CanAsk = false, true
	noCLI := request(cache)
	if noCLI.digest == discovery.digest || strings.Contains(noCLI.prompt, "<tool_cli_instructions>") || strings.Contains(noCLI.prompt, "memoh ") || !strings.Contains(noCLI.prompt, "compiler-guide") {
		t.Fatal("missing CLI support must suppress all managed usage, not terminal access")
	}
	observed.CLI = true
	observed.CanStart = false
	restricted := request(cache)
	if strings.Contains(restricted.prompt, "compiler-guide") || strings.Contains(restricted.prompt, "<tool_cli_instructions>") || strings.Contains(restricted.prompt, "memoh ") || !strings.Contains(restricted.prompt, "first-snapshot") {
		t.Fatal("skill availability was cached with instructions")
	}
	observed.CanStart = true
	probeErr = context.DeadlineExceeded
	if failed := request(cache); strings.Contains(failed.prompt, "first-snapshot") || strings.Contains(failed.prompt, "memoh ") || len(failed.tools) != 0 {
		t.Fatal("failed probe reused workspace data or commands")
	}
	probeErr = nil
	observed.Source, observed.CLI = "connection-B", false
	if moved := request(cache); strings.Contains(moved.prompt, "first-snapshot") || strings.Contains(moved.prompt, "memoh ") || scans != 1 {
		t.Fatalf("stale projection or repeated scans: %d", scans)
	}
	observed.CanStart = false
	next := request(new(prefix.Cache))
	if scans != 2 || !strings.Contains(next.prompt, "next-snapshot") || next.digest == restricted.digest {
		t.Fatal("new turn did not reload project instructions")
	}
}

func TestExecutionReservationsReplayOneExchange(t *testing.T) {
	t.Parallel()
	s := step{profile: llm.ModelProfile{Protocol: llm.ProtocolResponses, Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{})}}
	s.Settings.Protocol = s.profile.Protocol
	call := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "a", Name: "spawn_script", Kind: domain.PendingCallKindStartExecution, Arguments: jsontext.Value(`{"script":"pwd"}`), OutputIndex: new(0)}
	reserved := call
	reserved.WorkspaceID, reserved.ExecutionID, reserved.DispatchID = "wks_01h455vb4pex5vsknk084sn02q", replayExecutionID, domain.NewToolInstanceID()
	waiting := reserved
	waiting.Kind = domain.PendingCallKindAwaitExecution
	const result = `{"execution_id":"` + replayExecutionID + `","phase":"running"}`
	records := []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}},
		{CommitIndex: 2, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{reserved}}},
		{CommitIndex: 3, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{waiting}}},
		{CommitIndex: 4, Payload: domain.CompletedToolPayload{Call: waiting.ToolCall(), Result: domain.ToolResult{Output: jsontext.Value(result)}}},
		{CommitIndex: 4, PartIndex: 1, Payload: domain.PendingToolsSnapshotPayload{}},
	}
	w, err := s.project(replayInput{records: records}, true, nil)
	if err != nil || len(w.items) != 2 {
		t.Fatalf("reservation and wait must replay as one exchange: %+v, %v", w.items, err)
	}
}
