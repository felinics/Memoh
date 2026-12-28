package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/prefix"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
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
			w.afterFailure = w.unansweredAt != 0 && mask&(1<<size) != 0
			want := w
			want.items = slices.Clone(w.items)
			point, err := s.rewriteWindow(&w, new(mediaKeys))
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.projectWindow(replayInput{records: appendReplayGroup(t, nil, point)}, nil)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("cut %d mask %b: %+v became %+v, %v", cut, mask, want, got, err)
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

	// An empty response consumes the results. The budget still cuts inside the second batch.
	s.Usage.CommitIndex, s.Usage.PartIndex = 6, 1
	done, err := s.project(replayInput{records: append(records,
		domain.CommitRecord{CommitIndex: 6, PartIndex: 0, Payload: domain.CompletedSuccessPayload{}},
		s.Usage,
	)}, true, nil)
	if err != nil || done.pending() != 0 || done.metered != 6 {
		t.Fatalf("empty response left outstanding input: %+v, %v", done, err)
	}
	s.profile.Model.ContextWindow = new(estimateText(summaryInstruction) + estimateItems(done.items[:5]))
	prefix, cut, err := s.compactionInput(done, s.profile)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := []llm.InputItem{w.items[0], w.items[1]}
	if cut != 2 || !reflect.DeepEqual(prefix, wantPrefix) {
		t.Fatalf("split tool exchange at %d: %+v", cut, prefix)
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

func TestSummaryPreservesResponsesMedia(t *testing.T) {
	t.Parallel()
	item := llm.UnknownItem{
		Protocol: llm.ProtocolResponses, Text: "caption",
		Raw: jsontext.Value(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"caption"},{"type":"input_image","image_url":"https://example.org/i.png"}]}`),
	}
	s := step{Settings: domain.LlmSettingsSnapshotPayload{Model: "main"}}
	target := llm.ModelProfile{Model: llm.ModelSpec{ID: "summary", SupportsVision: new(false)}}
	input, n, err := s.compactionInput(replayWindow{items: []llm.InputItem{item}, processed: 1}, target)
	if err != nil || n != 1 || len(input) != 1 {
		t.Fatalf("summary input = %v, consumed = %d, err = %v", input, n, err)
	}
	msg, ok := input[0].(llm.MessageItem)
	if !ok || len(msg.Parts) != 2 || msg.Parts[0].Text != "caption" || !msg.Parts[1].IsImage() {
		t.Fatalf("model capability check must see the original image: %#v", input[0])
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
	req := s.summaryRequest(w.items[:w.processed], s.profile)
	if req.SystemPrompt != "prefix\n\n"+summaryInstruction || len(req.Input) != 4 {
		t.Fatalf("summary request: %+v", req)
	}
	for i, text := range []string{"start of prior conversation", `"older\n\"note\""`, "previous answer", "end of prior conversation"} {
		role := llm.RoleUser
		if i == 2 {
			role = llm.RoleAssistant
		}
		if msg, ok := req.Input[i].(llm.MessageItem); !ok || msg.Role != role || !strings.Contains(msg.Text, text) {
			t.Fatalf("summary input %d: %+v", i, req.Input[i])
		}
	}
	size := int64(64) + estimateText(req.SystemPrompt) + estimateItems(req.Input)
	s.profile.Model.ContextWindow = &size
	_, cut, err := s.compactionInput(w, s.profile)
	if err != nil || cut != w.processed {
		t.Fatalf("exact budget: cut %d, %v", cut, err)
	}
	size--
	if _, short, shortErr := s.compactionInput(w, s.profile); shortErr != nil || short >= cut {
		t.Fatalf("underestimated summary envelope: cut %d, %v", short, shortErr)
	}
	tail, err := encodeTail(w, cut, new(mediaKeys))
	if err != nil {
		t.Fatal(err)
	}
	next := domain.CompactionSummaryPayload{Summary: "new", RetainedItems: tail.items, PendingSuffix: tail.PendingSuffix}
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
		{CommitIndex: 2, Payload: domain.ProgressNotePayload{Message: "notice", SystemNotice: true}},
	}
	live, err := s.project(replayInput{records: records}, false, nil)
	if err != nil || len(live.items) != 0 {
		t.Fatalf("progress leaked into inference: %+v, %v", live, err)
	}
	compact, err := s.project(replayInput{records: records}, true, nil)
	if err != nil || len(compact.items) != 1 || compact.pending() != 0 {
		t.Fatalf("expected only completed progress: %+v, %v", compact, err)
	}
	if note, ok := compact.items[0].(llm.MessageItem); !ok || !strings.Contains(note.Text, "saved") {
		t.Fatalf("wrong note retained: %+v", compact.items[0])
	}
}

func TestReplayRetainsAskAnswerUntilFinal(t *testing.T) {
	t.Parallel()
	s := step{Settings: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses}}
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
	w, err := s.project(replayInput{records: records}, true, nil)
	if err != nil || len(w.items) != 2 || w.processed != 2 || w.compactable() != 0 {
		t.Fatalf("commentary must not release the answer for compaction: %+v, %v", w, err)
	}
	msg, ok := w.items[0].(llm.MessageItem)
	if !ok || msg.Role != llm.RoleUser || !strings.Contains(msg.Text, "Which region?") || !strings.Contains(msg.Text, "North") {
		t.Fatalf("missing original form response in user input: %+v", w.items[0])
	}
	records = append(records, domain.CommitRecord{CommitIndex: 3, Payload: domain.AssistantFinalPayload{
		Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Done"}},
	}})
	w, err = s.project(replayInput{records: records}, true, nil)
	if err != nil || w.compactable() != 3 {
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
		wantRoles := []llm.Role{llm.RoleUser, tc.want, llm.RoleUser, llm.RoleUser}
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
		_, projErr := s.project(replayInput{records: recs}, false, nil)
		if (projErr != nil) != tc.wantErr {
			t.Fatalf("%s: project() err = %v, wantErr = %t", tc.name, projErr, tc.wantErr)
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
		if err := s.loadPrefix(t.Context(), committed, true); err != nil {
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
	if err := unbound.loadPrefix(t.Context(), nil, true); err != nil || len(unbound.streamRequest(nil, "").Tools) != 0 {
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
		if err := s.loadPrefix(t.Context(), base.Settings.Cwd, true); err != nil {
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
	available = process
	if err := base.loadPrefix(t.Context(), base.Settings.Cwd, false); err != nil || len(base.tools) != 0 {
		t.Fatalf("summary tools = %+v, err = %v", base.tools, err)
	}
	owner.Spec.Tools = []llm.ToolDefinition{{Name: "read"}}
	base.profile.Model.SupportsTools = new(false)
	if err := base.loadPrefix(t.Context(), base.Settings.Cwd, true); err != nil || len(base.tools) != 0 || strings.Contains(base.prompt, "memoh ") {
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
	s := step{basePrompt: "identity", tools: tools}
	prompt := s.renderPrefix(view)
	rest := prompt
	for _, marker := range []string{"<tool_cli_instructions>", "memoh tool list", "<built_in_session_runtime_instructions>", "identity", "<skills_instructions>", "path: dev:skills/check/SKILL.md", "<INSTRUCTIONS>", "Source: dev:../AGENTS.md\nroot\n", "Source: dev:AGENTS.md\nchild\n", "<environment_context>", "<cwd>dev:/repo/app</cwd>", "<interpreter>/bin/sh</interpreter>"} {
		var ok bool
		if _, rest, ok = strings.Cut(rest, marker); !ok {
			t.Fatalf("missing or misplaced %q", marker)
		}
	}
	for _, tag := range []string{"</skills_instructions>", "</INSTRUCTIONS>", "<environment_context>"} {
		if strings.Count(prompt, tag) != 1 {
			t.Fatalf("document text crossed section boundary %q", tag)
		}
	}
	s.Owner = &agentcore.Turn{Spec: domain.ProviderTurn{AcceptNewDynamicWaits: func() bool { return false }}}
	timerOnly := s.renderPrefix(view)
	if !strings.Contains(timerOnly, "await_event(message, timeout)") || !strings.Contains(timerOnly, "await_event(execution_id)") || !strings.Contains(timerOnly, "Omit events.") || timerOnly == prompt {
		t.Fatal("disabled dynamic events must preserve timer and execution waits")
	}
	s.tools = nil
	textOnly := s.renderPrefix(view)
	if strings.Contains(textOnly, "memoh tool") || strings.Contains(textOnly, "SKILL.md") || strings.Contains(textOnly, "/bin/sh") || !strings.Contains(textOnly, "Source: dev:AGENTS.md") {
		t.Fatal("text-only request lost project instructions or advertised an unavailable tool")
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
		if err := s.loadPrefix(t.Context(), bound, true); err != nil {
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
	summary := first.summaryRequest(nil, first.profile)
	if summary.SystemPrompt != "base\n\n"+summaryInstruction || len(summary.Tools) != 0 {
		t.Fatal("summary inherited workspace data")
	}
}

func TestExecutionReservationsReplayOneExchange(t *testing.T) {
	t.Parallel()
	s := step{profile: llm.ModelProfile{Protocol: llm.ProtocolResponses, Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{})}}
	s.Settings.Protocol = s.profile.Protocol
	call := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "a", Name: "spawn_script", Kind: domain.PendingCallKindStartExecution, Arguments: jsontext.Value(`{"cmd":"pwd"}`), OutputIndex: new(0)}
	reserved := call
	reserved.WorkspaceID, reserved.ExecutionID, reserved.DispatchID = "wks_01h455vb4pex5vsknk084sn02q", "exec_01h455vb4pex5vsknk084sn02q", domain.NewToolInstanceID()
	waiting := reserved
	waiting.Kind = domain.PendingCallKindAwaitExecution
	records := []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}},
		{CommitIndex: 2, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{reserved}}},
		{CommitIndex: 3, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{waiting}}},
		{CommitIndex: 4, Payload: domain.CompletedToolPayload{Call: waiting.ToolCall(), Result: domain.ToolResult{Output: jsontext.Value(`{"phase":"running"}`)}}},
		{CommitIndex: 4, PartIndex: 1, Payload: domain.PendingToolsSnapshotPayload{}},
	}
	w, err := s.project(replayInput{records: records}, true, nil)
	if err != nil || len(w.items) != 2 {
		t.Fatalf("reservation and wait must replay as one exchange: %+v, %v", w.items, err)
	}
}
