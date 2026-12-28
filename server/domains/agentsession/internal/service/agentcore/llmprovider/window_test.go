package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestPreflightReusesRawHistory(t *testing.T) {
	t.Parallel()
	s := switchStep()
	s.profile.Compaction = llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto, SummaryModel: "unavailable"}
	s.profile.Model.SupportsVision = new(true)
	rows := appendReplayGroup(t, appendReplayGroup(t, appendReplayGroup(t, nil, domain.AssistantFinalPayload{Parts: replayText("done")}),
		domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeImage, StorageKey: "photo"}}}),
		domain.ProgressNotePayload{Message: "saved"})
	s.Session.HeadCommitIndex = 3
	history := windowHistory{records: rows}
	// No reader, model resolver or store is available for a second pass.
	w, media, err := s.prepareInput(t.Context(), "", &history)
	if err != nil {
		t.Fatal(err)
	}
	if index, preflightErr := s.preflightWindow(t.Context(), w, &history); preflightErr != nil || index != 0 {
		t.Fatalf("short window compacted: %d, %v", index, preflightErr)
	}
	p := freshHandoff(t, s, history.records)
	if len(p.RetainedItems) != 2 || !slices.Equal(p.ProgressOffsets, []int{1}) || !slices.Equal(p.ReplayBoundary.Questions, []int{0}) || !strings.Contains(string(p.RetainedItems[1]), "saved") {
		t.Fatalf("retained media and progress: %+v", p)
	}
	if item, dErr := domain.DecodeRetained(p.RetainedItems[0]); dErr != nil || item.StorageKeys[0] != "photo" || item.SourcePos == nil || item.SourcePos.CommitIndex != 2 {
		t.Fatalf("lost media source: %+v, %v", item, dErr)
	}
	if _, err = s.fitReplacement(t.Context(), &trimPlan{point: p}, replaceRule{}); err == nil {
		t.Fatal("selected storage key accepted without a resolver")
	}
	calls := 0
	s.Owner.Spec.ResolveMedia = func(_ context.Context, _ uuid.UUID, keys []string) (map[string]string, error) {
		calls++
		if !slices.Equal(keys, []string{"photo"}) {
			t.Fatalf("unexpected keys: %v", keys)
		}
		return map[string]string{"photo": "https://example.com/temporary"}, nil
	}
	input, err := s.finishWindow(t.Context(), w, &media)
	if err != nil || len(input.items) != 2 || input.pending() != 1 || calls != 1 {
		t.Fatalf("ordinary replay: %+v, calls=%d, %v", input, calls, err)
	}
	if msg, ok := input.items[1].(llm.MessageItem); !ok || len(msg.Parts) != 1 || msg.Parts[0].URL != "https://example.com/temporary" {
		t.Fatalf("ordinary replay did not resolve image: %+v", input.items[1])
	}
	if _, err = s.fitReplacement(t.Context(), &trimPlan{point: p}, replaceRule{}); err != nil || calls != 2 {
		t.Fatalf("selected media should resolve in one batch: calls=%d, %v", calls, err)
	}
	if _, raw, mErr := domain.MarshalCommitPayload(freshHandoff(t, s, history.records)); mErr != nil || strings.Contains(string(raw), "temporary") || !strings.Contains(string(raw), "photo") || calls != 2 {
		t.Fatalf("planning resolved or persisted a temporary URL: %s, calls=%d, %v", raw, calls, mErr)
	}
}

func TestPreflightWindowLaws(t *testing.T) {
	t.Parallel()
	// Split text parts round once: remaining=1 skips compaction; two extra bytes drop remaining to 0.
	boundary := func(extra string) (int64, int64, error) {
		s := switchStep()
		s.profile.Compaction.Mode = llm.CompactionStrategyAuto
		s.prompt = strings.Repeat("p", 853300)
		parts := append(replayText("a"), replayText("b")...)
		if extra != "" {
			parts = append(parts, replayText(extra)...)
		}
		rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: parts})
		s.Session.HeadCommitIndex = 1
		w, _, err := s.assembleWindow(replayInput{records: rows})
		if err != nil {
			t.Fatal(err)
		}
		resumed := s.withResumePrompt(w)
		rem, bounded, err := s.remainingWindow(resumed)
		if err != nil || !bounded {
			t.Fatalf("remainingWindow bounded=%t err=%v", bounded, err)
		}
		idx, preErr := s.preflightWindow(t.Context(), resumed, &windowHistory{records: rows})
		return rem, idx, preErr
	}
	if rem, idx, err := boundary(""); rem != 1 || idx != 0 || err != nil {
		t.Fatalf("remaining=1 boundary: rem=%d idx=%d err=%v", rem, idx, err)
	}
	if rem, idx, err := boundary("cc"); rem != 0 || idx != 0 || err != nil {
		t.Fatalf("remaining=0 unshrinkable boundary: rem=%d idx=%d err=%v", rem, idx, err)
	}
	// Measured overflow skips replacement when the quoted prefix saves no local space (no ResolveMedia).
	s := switchStep()
	s.profile.Compaction.Mode = llm.CompactionStrategyAuto
	s.profile.Model.SupportsVision = new(true)
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model, Usage: llm.Usage{TotalTokens: new(int64(256000))}}, s.digest)
	rows := appendReplayGroup(t, appendReplayGroup(t, appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText(strings.Repeat("abcd", 25000))}),
		domain.AssistantFinalPayload{Parts: replayText("done")}, log),
		domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeImage, StorageKey: "photo"}}})
	s.Usage, s.Session.HeadCommitIndex = rows[2], 3
	w, _, err := s.assembleWindow(replayInput{records: rows})
	if err != nil {
		t.Fatal(err)
	}
	resumed := s.withResumePrompt(w)
	if fits, fitErr := s.fitsWindow(resumed); fitErr != nil || fits {
		t.Fatalf("measured overflow did not trigger preflight: fits=%t err=%v", fits, fitErr)
	}
	cost := estimateItems(resumed.items)
	if idx, preErr := s.preflightWindow(t.Context(), resumed, &windowHistory{records: rows}); preErr != nil || idx != 0 || cost < 30000 || cost >= 32000 {
		t.Fatalf("unexpected preflight result: idx=%d cost=%d err=%v", idx, cost, preErr)
	}
	if _, err = s.fitReplacement(t.Context(), &trimPlan{point: freshHandoff(t, s, rows)}, replaceRule{policy: shrinkRequireSaving, baseline: cost}); !errors.Is(err, errNoCompactableHistory) {
		t.Fatalf("larger quoted prefix must fail before resolving media: %v", err)
	}
	// Closed unreplayable media permits assembly and feasible trimming even when checkReplay rejects it.
	closed := switchStep()
	closed.profile.Compaction.Mode = llm.CompactionStrategyAuto
	closedRows := appendReplayGroup(t, appendReplayGroup(t, appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeFile, URL: "https://example.org/clip.mp3", MIMEType: "audio/mpeg", Metadata: []byte(`{"media_type":"audio"}`)}}}),
		domain.AssistantFinalPayload{Parts: replayText("past")}, domain.CompletedSuccessPayload{}),
		domain.UserMessagePayload{Parts: replayText("active")})
	closed.Session.HeadCommitIndex = closedRows[len(closedRows)-1].CommitIndex
	cw, _, err := closed.assembleWindow(replayInput{records: closedRows})
	if err != nil || checkReplay(cw.items, closed.Settings, closed.profile.Capabilities) == nil {
		t.Fatalf("expected assembly to pass and checkReplay to reject closed audio: %v", err)
	}
	closed.prompt = strings.Repeat("p", 853350)
	if fits, fitErr := closed.fitsWindow(closed.withResumePrompt(cw)); fitErr != nil || fits {
		t.Fatalf("expected overflow before trim: fits=%t err=%v", fits, fitErr)
	}
	closed.prompt = ""
	if _, err := closed.fitReplacement(t.Context(), &trimPlan{point: freshHandoff(t, closed, closedRows)}, replaceRule{}); err != nil {
		t.Fatalf("feasible trim blocked by closed unreplayable media: %v", err)
	}
	// Gemini continuation without valid usage is unbounded regardless of delta size.
	if rem, bounded, err := geminiStep().remainingWindow(replayWindow{continuationID: "cont-1", items: []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: strings.Repeat("x", 1024)}}}); err != nil || bounded || rem != 0 {
		t.Fatalf("unmetered continuation remainingWindow=(%d,%t,%v), want (0,false,nil)", rem, bounded, err)
	}
}

func TestSwitchRejectionWindowScope(t *testing.T) {
	t.Parallel()
	s := switchStep()
	raw, err := domain.EncodeRetainedItem(domain.RetainedItem{Item: llm.ReasoningItem{EncryptedContent: "rejected"}, Origin: s.replayOrigin()})
	if err != nil {
		t.Fatal(err)
	}
	prior := []domain.CommitRecord{{CommitIndex: 4, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionHandoffPayload{ThroughCommitIndex: 3, RetainedItems: []jsontext.Value{raw}}}}
	s.Checkpoint, s.Session.HeadCommitIndex = prior[0], 4
	if point, cpErr := replayTarget(s, prior).Checkpoint(t.Context(), false, nil, 4); cpErr != nil || point.Payload != nil {
		t.Fatalf("single-window switch rebuilt checkpoint: %+v, %v", point, cpErr)
	}
	s.Checkpoint, s.Session.HeadCommitIndex = domain.CommitRecord{}, 4
	plan, err := s.planTrim(t.Context(), []domain.CommitRecord{
		{CommitIndex: 1, CommitType: domain.CommitTypeCompletedSuccess, Payload: domain.CompletedSuccessPayload{}},
		{CommitIndex: 2, CommitType: domain.CommitTypeWorkReasoning, Payload: domain.ReasoningPayload{Protocol: s.Settings.Protocol, EncryptedContent: "rejected"}},
		{CommitIndex: 3, CommitType: domain.CommitTypeContinuation, Payload: domain.ContinuationInvalidPayload{PortableThrough: 2}},
		{CommitIndex: 4, CommitType: domain.CommitTypeAssistantMessageFinal, Payload: domain.AssistantFinalPayload{Parts: replayText("closed")}},
		{CommitIndex: 4, PartIndex: 1, CommitType: domain.CommitTypeCompletedSuccess, Payload: domain.CompletedSuccessPayload{}},
	})
	if err != nil {
		t.Fatalf("planTrim failed: %v", err)
	}
	if _, marshaled, mErr := domain.MarshalCommitPayload(plan.point); mErr != nil || strings.Contains(string(marshaled), "rejected") {
		t.Fatalf("rejected ciphertext leaked into handoff: %s (%v)", marshaled, mErr)
	}
}

func TestSummaryRetainsMainModelOrigin(t *testing.T) {
	t.Parallel()
	s := switchStep()
	s.profile.Compaction.SummaryModel = "summary"
	log := domain.CommitRecord{CommitIndex: 2, Payload: s.requestLog(s.profile, llm.StreamResult{Model: "summary"}, s.digest)}
	legacy := domain.CompactionSummaryPayload{Summary: "prior", RetainedItems: []jsontext.Value{
		jsontext.Value(`{"message":{"role":"assistant","id":"original","text":"answer"}}`),
		jsontext.Value(`{"message":{"role":"user","text":"next"}}`),
	}, PendingItems: 1}
	s.Checkpoint = domain.CommitRecord{CommitIndex: 2, PartIndex: 1, Payload: legacy}
	wrapped, err := domain.EncodeRetainedItem(domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleAssistant, ID: "original", Text: "answer"}, Origin: s.replayOrigin()})
	if err != nil {
		t.Fatal(err)
	}
	for _, settingsAt := range []int64{1, 3} {
		// After a settings change, the wrapper must suffice without a store lookup.
		if settingsAt > s.Checkpoint.CommitIndex {
			legacy.RetainedItems[0], s.Checkpoint.Payload = wrapped, legacy
		}
		s.SettingsAt = settingsAt
		rows, fErr := s.fromCheckpoint(t.Context(), nil, []domain.CommitRecord{log, s.Checkpoint})
		if fErr != nil {
			t.Fatal(fErr)
		}
		for _, tc := range []struct{ model, id string }{{"main", "original"}, {"summary", ""}} {
			s.Settings.Model, s.profile.Model.ID = tc.model, tc.model
			input, pErr := s.projectResolved(t.Context(), replayInput{records: rows})
			if pErr != nil || len(input.items) != 3 || input.pending() != 1 {
				t.Fatalf("%s replay: %+v, %v", tc.model, input, pErr)
			}
			if msg, ok := input.items[1].(llm.MessageItem); !ok || msg.ID != tc.id || msg.Text != "answer" {
				t.Errorf("%s inherited wrong origin: %+v", tc.model, input.items[1])
			}
		}
	}
}

func TestSwitchACPProgressWithoutHistory(t *testing.T) {
	t.Parallel()
	s := switchStep()
	rows := []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolACP}},
		{CommitIndex: 1, PartIndex: 1, Payload: domain.UserMessagePayload{Parts: replayText("question")}},
		{CommitIndex: 2, Payload: domain.ProgressNotePayload{Message: "saved"}},
		{CommitIndex: 3, Payload: s.Settings},
		{CommitIndex: 4, Payload: domain.ProgressNotePayload{Message: "ordinary HTTP note"}},
	}
	if point, err := replayTarget(s, rows[:3:3]).Checkpoint(t.Context(), true, nil, 2); err != nil || point.Payload != nil {
		t.Fatalf("empty prefix produced a handoff: %T, %v", point.Payload, err)
	}
	for _, mode := range []llm.CompactionStrategyMode{llm.CompactionStrategyAuto, llm.CompactionStrategyDisabled} {
		reader := switchStep()
		reader.Settings, reader.profile.Compaction.Mode = s.Settings, mode
		reader.Session.HeadCommitIndex, reader.Session.TurnOpen = 4, true
		reader.Owner.Spec.EnableTurnCache, reader.Owner.Spec.Fence = true, reader.Session.Fence()
		reader.Owner.SeedFromHistoryRead(reader.Snapshot, rows)
		w, _, err := reader.prepareInput(t.Context(), "", &windowHistory{})
		if err != nil || len(w.items) != 2 || w.pending() != 1 || !slices.Equal(w.progress, []int{1}) || !slices.Equal(w.questions, []int{0}) {
			t.Fatalf("%s replay: %+v, %v", mode, w, err)
		}
		for i, text := range []string{"question", "saved"} {
			if msg, ok := w.items[i].(llm.MessageItem); !ok || msg.Role != llm.RoleUser || !strings.Contains(msg.Text, text) {
				t.Fatalf("%s item %d: %+v", mode, i, w.items[i])
			}
		}
	}
}

func TestWindowMediaResolutionFailure(t *testing.T) {
	t.Parallel()
	s := switchStep()
	stop := errors.New("media unavailable")
	s.Owner.Spec.ResolveMedia = func(context.Context, uuid.UUID, []string) (map[string]string, error) { return nil, stop }
	if _, err := s.projectResolved(t.Context(), replayInput{records: appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeImage, StorageKey: "photo"}}})}); !errors.Is(err, stop) {
		t.Fatalf("lost media resolver failure: %v", err)
	}
}

func TestWindowMeasuredToolOutput(t *testing.T) {
	t.Parallel()
	ceilTokens := func(s string) int64 { return (3*int64(len(s)) + 9) / 10 }
	for _, inputOnly := range []bool{false, true} {
		s := geminiStep()
		usage := llm.Usage{InputTokens: new(int64(73)), TotalTokens: new(int64(73))}
		if !inputOnly {
			usage.OutputTokens, usage.TotalTokens = new(int64(9)), new(int64(82))
		}
		call := pendingCall(llm.ToolCallItem{CallID: "a", Name: "read", Arguments: []byte(`{}`)}, 0, true)
		rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("question")})
		rows = appendReplayGroup(t, rows, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}, s.requestLog(s.profile, llm.StreamResult{Model: "main", Usage: usage}, s.digest))
		s.Usage = rows[len(rows)-1]
		rows = appendReplayGroup(t, rows, domain.CompletedToolPayload{Call: call.ToolCall(), Result: domain.ToolResult{Output: []byte(`"ok"`)}}, domain.PendingToolsSnapshotPayload{})
		rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText("follow-up")})
		s.Session.HeadCommitIndex = 4
		w, _, err := s.prepareInput(t.Context(), "", &windowHistory{records: rows})
		if err != nil || len(w.items) != 4 || w.pending() != 3 || !slices.Equal(w.questions, []int{3}) {
			t.Fatalf("active batch and follow-up: %+v, %v", w, err)
		}
		// Compute unmetered tail independently: call (read/{}), result (read/ok), user (follow-up).
		callTok := 8 + ceilTokens("read") + ceilTokens(`{}`)
		resTok := 8 + ceilTokens("read") + ceilTokens("ok")
		userTok := 8 + ceilTokens("follow-up")
		want := 256000 - 82 - resTok - userTok
		if inputOnly {
			want = 256000 - 73 - callTok - resTok - userTok
		}
		if room, bounded, err := s.remainingWindow(w); err != nil || !bounded || room != want {
			t.Fatalf("inputOnly=%v: remaining=%d, want %d, err=%v", inputOnly, room, want, err)
		}
	}
}

func TestWindowLegacyHandoffWithoutGuidance(t *testing.T) {
	t.Parallel()
	s := switchStep()
	p := domain.CompactionHandoffPayload{ThroughCommitIndex: 1, PendingItems: 1, RetainedItems: []jsontext.Value{jsontext.Value(`{"message":{"role":"user","text":"next"}}`)}}
	rows := appendReplayGroup(t, []domain.CommitRecord{{CommitIndex: 1}}, p)[1:]
	s.Checkpoint = rows[0]
	if w, err := s.projectResolved(t.Context(), replayInput{records: rows}); err != nil || len(w.items) != 1 || w.pending() != 1 || !slices.Equal(w.questions, []int{0}) {
		t.Fatalf("legacy handoff gained guidance or lost input: %+v, %v", w, err)
	} else if msg, ok := w.items[0].(llm.MessageItem); !ok || msg.Role != llm.RoleUser || msg.Text != "next" {
		t.Fatalf("legacy handoff changed input: %+v", w.items[0])
	}
}
