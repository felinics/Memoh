package llmprovider

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestManualCompactError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cause error
		kind  apperr.Kind
		code  string
	}{
		{errNoCompactableHistory, apperr.KindPrecondition, public.CodeInvalidInput},
		{errIncompleteSummary, apperr.KindDependency, llm.CodeUpstreamFailed},
	} {
		err := manualCompactError(tc.cause)
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Kind != tc.kind || ae.Code != tc.code || !errors.Is(err, tc.cause) {
			t.Fatalf("manual compaction error %v: got %v, want %s/%s with original cause", tc.cause, err, tc.kind, tc.code)
		}
	}
	for _, cause := range []error{
		nil, context.Canceled, context.DeadlineExceeded, domain.ErrDispatchCheckFailed, domain.ErrDispatchYielded,
		store.ErrTurnLeaseLost, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "write failed"),
		&llm.ProtocolError{Retryable: true}, errors.New("unknown failure"),
	} {
		if got := manualCompactError(cause); !errors.Is(got, cause) || !errors.Is(cause, got) {
			t.Fatalf("manual compaction changed %v to %v", cause, got)
		}
	}
}

func geminiStep() *step {
	s := switchStep()
	s.Settings.Protocol, s.profile.Protocol = llm.ProtocolGeminiInteractions, llm.ProtocolGeminiInteractions
	s.profile.Capabilities = llm.CapabilitiesFor(llm.GeminiInteractionsConfig{})
	return s
}

func TestCompactRetainedGeminiFinal(t *testing.T) {
	t.Parallel()
	s := geminiStep()
	s.Settings.ProviderID = llm.NewProviderID()
	text := func(v string) []domain.MessagePart {
		return []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: v}}
	}
	native := llm.UnknownItem{
		Protocol: s.Settings.Protocol, Text: "answer",
		Raw: []byte(`{"type":"model_output","signature":"out","content":[{"type":"text","text":"answer","annotations":[{"id":1}]}]}`),
	}
	answer, err := s.unknownPayload(native, llm.FinishReasonStop)
	if _, final := answer.(domain.AssistantFinalPayload); err != nil || !final {
		t.Fatalf("native stop: %T, %v", answer, err)
	}
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: text(strings.Repeat("old ", 128))})
	rows = appendReplayGroup(t, rows, domain.AssistantFinalPayload{Parts: text("done")}, domain.CompletedSuccessPayload{}, log)
	rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: text("question")})
	rows = appendReplayGroup(t, rows, answer, domain.CompletedSuccessPayload{}, log)
	t.Run("answered", func(t *testing.T) {
		checkRetainedGeminiFinal(t, s, rows, native, 0)
	})
	rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: text("next")})
	// The same native output can be commentary. A second batch consumes
	// the first exchange without answering the new question.
	call := llm.ToolCallItem{CallID: "a", Name: "read", Arguments: []byte(`{}`)}
	next := llm.ToolCallItem{CallID: "b", Name: "list", Arguments: []byte(`{}`)}
	for _, output := range [][]llm.InputItem{{native, call}, {next}} {
		parts, calls, collectErr := s.collectOutput(output, llm.FinishReasonToolCalls)
		if collectErr != nil {
			t.Fatal(collectErr)
		}
		rows = appendReplayGroup(t, rows, append(parts, domain.PendingToolsSnapshotPayload{Calls: calls}, log)...)
		result := domain.CompletedToolPayload{Call: calls[0].ToolCall(), Result: domain.ToolResult{Output: []byte(`"ok"`)}}
		rows = appendReplayGroup(t, rows, result, domain.PendingToolsSnapshotPayload{})
	}
	t.Run("followed by tools", func(t *testing.T) {
		checkRetainedGeminiFinal(t, s, rows, native, 2)
	})
}

func checkRetainedGeminiFinal(t *testing.T, s *step, rows []domain.CommitRecord, native llm.UnknownItem, pending int) {
	t.Helper()
	w, media, err := s.compactWindow(&windowHistory{records: rows})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(w.items[3], native) || pending != 0 && !reflect.DeepEqual(w.items[5], native) {
		t.Fatal("answer and tool commentary must replay as the same signed native item")
	}
	small := s.profile
	small.Model.ID = "summary"
	small.Model.ContextWindow = new(estimateText(summaryInstruction) + estimateItems(w.items[:2]) + 2)
	opts := compactOptions{resume: pending != 0}
	first, err := s.prepareSummary(w, small, opts)
	if err != nil || first.consumed != 2 {
		t.Fatalf("first slice: %d, %v", first.consumed, err)
	}
	tail, err := encodeTail(w, first.consumed, media)
	if err != nil {
		t.Fatal(err)
	}
	point := domain.CompactionSummaryPayload{Summary: "older", RetainedItems: tail.items, PendingSuffix: tail.PendingSuffix}
	var decision domain.CommitPayload = domain.CompletedSuccessPayload{}
	if opts.resume {
		decision = domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}
	}
	checkpoint := appendReplayGroup(t, rows, point, decision, s.requestLog(small, llm.StreamResult{Model: small.Model.ID}, s.digest))[len(rows):]
	restored, _, err := s.compactWindow(&windowHistory{records: checkpoint})
	if err != nil || !reflect.DeepEqual(restored.items[1:], w.items[2:]) {
		t.Fatalf("native answer unavailable after first slice: %v", err)
	}
	second, err := s.prepareSummary(restored, small, opts)
	if err != nil || second.consumed != 3 || restored.pending() != pending {
		t.Fatalf("second slice must consume the answer but not the next question: %d, %v", second.consumed, err)
	}

	// Switch models on the same provider, then read the saved portable checkpoint.
	r := Replay{target: *s, history: windowHistory{records: checkpoint}}
	target := &r.target
	target.Checkpoint = checkpoint[0]
	target.State = domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{}, 0, checkpoint)
	target.Settings.Model, target.profile.Model.ID = "other", "other"
	switched, err := r.Checkpoint(t.Context(), false, nil)
	if err != nil || !domain.IsTransparentSwitchCheckpoint(switched.Payload) {
		t.Fatalf("model switch: %T, %v", switched.Payload, err)
	}
	group := []domain.CommitPayload{target.Settings, switched.Payload}
	if opts.resume {
		group = append(group, decision)
	}
	saved := appendReplayGroup(t, checkpoint, group...)[len(checkpoint):]
	target.Checkpoint = saved[1]
	portable, _, err := target.compactWindow(&windowHistory{records: saved[1:]})
	if err != nil {
		t.Fatalf("restore switch checkpoint: %v", err)
	}
	if !reflect.DeepEqual(portable.items[2], llm.MessageItem{Role: llm.RoleAssistant, Phase: llm.MessagePhaseFinal, Text: native.Text}) {
		t.Fatalf("portable answer: %+v", portable.items[2])
	}
	after, err := target.prepareSummary(portable, small, opts)
	if err != nil || after.consumed != 3 || portable.pending() != pending || !reflect.DeepEqual(after.request.Input, second.request.Input) {
		t.Fatalf("summary after switch: consumed=%d pending=%d input=%+v, %v", after.consumed, portable.pending(), after.request.Input, err)
	}
	if pending != 0 {
		direct, err := target.projectWindow(replayInput{records: rows}, nil)
		if err != nil || portable.compactable() != 3 || len(portable.items) != 9 || !reflect.DeepEqual(portable.items[5:], direct.items[6:]) ||
			!reflect.DeepEqual(portable.portableTools, map[int]bool{5: false, 6: true, 7: false, 8: true}) {
			t.Fatalf("switch changed the unanswered tool batches: %+v, %v", portable, err)
		}
	}
}

func TestCompactUnansweredTurn(t *testing.T) {
	t.Parallel()
	s := geminiStep()
	text := func(v string) []domain.MessagePart {
		return []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: v}}
	}
	comment, payloadErr := s.unknownPayload(llm.UnknownItem{Text: "checking", Raw: []byte(`{"type":"model_output","signature":"out","content":"checking"}`)}, llm.FinishReasonToolCalls)
	if payloadErr != nil {
		t.Fatal(payloadErr)
	}
	batch := switchHistory()[2:]
	for i := range batch {
		batch[i].CommitIndex += 3
	}
	batch[0].PartIndex = 1
	s.Usage = domain.CommitRecord{CommitIndex: 6, PartIndex: 2, Payload: s.requestLog(s.profile, llm.StreamResult{Model: "main", Usage: llm.Usage{TotalTokens: new(int64(73))}}, s.digest)}
	rows := make([]domain.CommitRecord, 0, 7+len(batch))
	rows = append(rows,
		domain.CommitRecord{CommitIndex: 1, Payload: domain.UserMessagePayload{Parts: text("old")}},
		domain.CommitRecord{CommitIndex: 2, Payload: domain.AssistantFinalPayload{Parts: text("answered")}},
		domain.CommitRecord{CommitIndex: 3, Payload: domain.UserMessagePayload{Parts: text("question")}},
		domain.CommitRecord{CommitIndex: 4, Payload: domain.ProgressNotePayload{Message: "saved"}},
		domain.CommitRecord{CommitIndex: 5, Payload: domain.AssistantCommentaryPayload{Parts: text("starting")}},
		domain.CommitRecord{CommitIndex: 6, Payload: comment}, batch[0], s.Usage)
	rows = append(rows, batch[1:]...)
	for _, open := range [][]domain.CommitRecord{rows[2:5], append([]domain.CommitRecord{rows[2]}, rows[5:10]...)} {
		live, err := s.projectWindow(replayInput{records: open}, nil)
		if err != nil || s.canAutoCompact(live) || len(live.items) == 0 || !reflect.DeepEqual(live.items[0], llm.MessageItem{Role: llm.RoleUser, Text: "question"}) {
			t.Fatalf("unanswered request alone: %+v, %v", live, err)
		}
		if _, _, err := s.compactWindow(&windowHistory{records: open}); !errors.Is(err, errNoCompactableHistory) {
			t.Errorf("summary of an unanswered turn: %v", err)
		}
	}
	w, media, err := s.compactWindow(&windowHistory{records: rows})
	if err != nil || w.pending() != 6 || w.metered != 8 {
		t.Fatalf("unconsumed batch and follow-up: %+v, %v", w, err)
	}
	if room, _, roomErr := s.remainingWindow(w); roomErr != nil || room != 1024-73-estimateItems(w.items[8:]) {
		t.Fatalf("measured prefix charged twice: room=%d, %v", room, roomErr)
	}
	part, err := s.prepareSummary(w, s.profile, compactOptions{automatic: true, resume: true})
	if err != nil || part.consumed != 2 || len(part.request.Input) != 2 || part.replayLimit != 1024-1-estimateItems(w.items[2:]) {
		t.Fatalf("summary consumed %d, input=%v limit=%d, %v", part.consumed, part.request.Input, part.replayLimit, err)
	}
	tail, err := encodeTail(w, part.consumed, media)
	if err != nil {
		t.Fatal(err)
	}
	point := domain.CompactionSummaryPayload{Summary: "old answer", RetainedItems: tail.items, PendingSuffix: tail.PendingSuffix}
	if err = point.Validate(); err != nil {
		t.Fatal(err)
	}
	rows = []domain.CommitRecord{
		{CommitIndex: 11, Payload: point},
		{CommitIndex: 11, PartIndex: 1, Payload: domain.CompletedSuccessPayload{}},
		{CommitIndex: 11, PartIndex: 2, Payload: s.Usage.Payload},
		{CommitIndex: 12, Payload: domain.AssistantFinalPayload{Parts: text("done")}},
	}
	again, err := s.projectWindow(replayInput{records: rows[:3]}, nil)
	if err != nil || !reflect.DeepEqual(again.items[1:], w.items[2:]) || again.pending() != 6 || s.canAutoCompact(again) {
		t.Fatalf("checkpoint changed or reopened the unanswered turn: %+v, %v", again, err)
	}
	done, _, err := s.compactWindow(&windowHistory{records: rows})
	if err != nil || done.pending() != 0 || !s.canAutoCompact(done) {
		t.Fatalf("answer did not release the turn: %+v, %v", done, err)
	}
}

func TestSummarySliceOutputRoom(t *testing.T) {
	t.Parallel()
	s := step{
		profile: llm.ModelProfile{
			Protocol: llm.ProtocolChatCompletions,
			Model:    llm.ModelSpec{ID: "main", ContextWindow: new(int64(1024))},
		},
		Owner: &agentcore.Turn{},
	}
	w := replayWindow{processed: 4, items: []llm.InputItem{
		llm.MessageItem{Role: llm.RoleUser, Text: strings.Repeat("abcd", 256)},
		llm.MessageItem{Role: llm.RoleAssistant, Text: "one"},
		llm.MessageItem{Role: llm.RoleUser, Text: strings.Repeat("efgh", 256)},
		llm.MessageItem{Role: llm.RoleAssistant, Text: "two"},
		llm.MessageItem{Role: llm.RoleUser, Text: strings.Repeat("ijkl", 512)},
	}}
	full := estimateText(summaryInstruction) + estimateItems(w.items[:w.processed])
	for _, tc := range []struct {
		protocol llm.Protocol
		spare    int64
		cut, cap int
	}{
		{llm.ProtocolChatCompletions, 0, 2, 0},
		{llm.ProtocolChatCompletions, 64, 4, 64},
		{llm.ProtocolResponses, 0, 2, 0},
		{llm.ProtocolResponses, 15, 2, 0},
		{llm.ProtocolResponses, 16, 4, 16},
	} {
		target := llm.ModelProfile{Protocol: tc.protocol, Model: llm.ModelSpec{
			ID: "summary", ContextWindow: new(full + tc.spare), MaxOutputTokens: new(int64(128)),
		}}
		part, err := s.prepareSummary(w, target, compactOptions{automatic: true, resume: true})
		if err != nil || part.consumed != tc.cut || len(part.request.Input) != tc.cut ||
			part.request.MaxOutputTokens != tc.cap || (part.replayLimit > 0) != (tc.cut == w.processed) {
			t.Errorf("%s with %d spare: cut=%d input=%d cap=%d replay=%d err=%v",
				tc.protocol, tc.spare, part.consumed, len(part.request.Input), part.request.MaxOutputTokens, part.replayLimit, err)
		}
	}
}

func TestFinalSummaryReplayBudget(t *testing.T) {
	t.Parallel()
	s := step{
		prompt: "instructions", profile: llm.ModelProfile{
			Protocol: llm.ProtocolMessages,
			Model:    llm.ModelSpec{ID: "main", MaxOutputTokens: new(int64(64))},
		},
		Owner: &agentcore.Turn{},
	}
	s.tools = []llm.ToolDefinition{{Name: "read", Description: "read a file"}}
	w := replayWindow{processed: 2, items: []llm.InputItem{
		llm.MessageItem{Role: llm.RoleUser, Text: strings.Repeat("past", 128)},
		llm.MessageItem{Role: llm.RoleAssistant, Text: "done"},
		llm.MessageItem{Role: llm.RoleUser, Text: strings.Repeat("next", 4096)},
	}}
	target := llm.ModelProfile{Protocol: llm.ProtocolResponses, Model: llm.ModelSpec{ID: "summary"}}
	wrapper, err := s.summaryReplayCost("")
	if err != nil {
		t.Fatal(err)
	}
	fixed := estimateText(s.prompt) + estimateTools(s.tools) + 64 + estimateItem(w.items[2]) + wrapper + 1
	s.profile.Model.ContextWindow = new(fixed + 15)
	auto := compactOptions{resume: true, automatic: true}
	if _, shortErr := s.prepareSummary(w, target, auto); !errors.Is(shortErr, errNoCompactableHistory) {
		t.Fatalf("automatic summary below the protocol minimum: %v", shortErr)
	}
	manual, err := s.prepareSummary(w, target, compactOptions{resume: true})
	if err != nil || manual.request.MaxOutputTokens != 0 || manual.replayLimit != 0 {
		t.Fatalf("manual resume inherited the automatic limit: %d, %d, %v", manual.request.MaxOutputTokens, manual.replayLimit, err)
	}
	s.profile.Model.ContextWindow = new(fixed + 16)
	part, err := s.prepareSummary(w, target, auto)
	if err != nil || part.request.MaxOutputTokens != 16 || part.replayLimit != wrapper+16 {
		t.Fatalf("exact automatic budget: cap=%d replay=%d err=%v", part.request.MaxOutputTokens, part.replayLimit, err)
	}
	if err := s.checkSummaryReplay(strings.Repeat("a", 64), part.replayLimit); err != nil {
		t.Fatalf("exact replay: %v", err)
	}
	if err := s.checkSummaryReplay(strings.Repeat("\\", 64), part.replayLimit); !errors.Is(err, errSummaryTooLarge) {
		t.Fatalf("escaped replay over budget: %v", err)
	}
}
