package llmprovider

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func geminiStep() *step {
	s := switchStep()
	s.Settings.Protocol, s.profile.Protocol = llm.ProtocolGeminiInteractions, llm.ProtocolGeminiInteractions
	s.profile.Capabilities = llm.CapabilitiesFor(llm.GeminiInteractionsConfig{})
	return s
}

func freshHandoff(t *testing.T, s *step, rows []domain.CommitRecord) domain.CompactionHandoffPayload {
	t.Helper()
	s.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
	plan, err := s.planTrim(t.Context(), rows)
	if err != nil || !plan.hasBusiness || !plan.fresh || plan.point.Prefix == nil || plan.point.ReplayBoundary == nil || plan.point.Summary != "" {
		t.Fatalf("expected newly closed history: business=%t fresh=%t, %v", plan.hasBusiness, plan.fresh, err)
	}
	if err := plan.point.Validate(); err != nil {
		t.Fatal(err)
	}
	return plan.point
}

func TestCompactGeminiFinalAndActiveCommentary(t *testing.T) {
	t.Parallel()
	native := llm.UnknownItem{
		Protocol: llm.ProtocolGeminiInteractions, Text: "answer",
		Raw: []byte(`{"type":"model_output","signature":"out","content":[{"type":"text","text":"answer","annotations":[{"id":1}]}]}`),
	}
	for _, toolCount := range []int{1, 2} {
		s := geminiStep()
		answer, err := s.unknownPayload(native, llm.FinishReasonStop)
		if _, final := answer.(domain.AssistantFinalPayload); err != nil || !final {
			t.Fatalf("native stop: %T, %v", answer, err)
		}
		log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
		rows := appendReplayGroup(t, appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("question")}), answer, domain.CompletedSuccessPayload{}, log)
		closed := freshHandoff(t, s, rows)
		if _, raw, mErr := domain.MarshalCommitPayload(closed); mErr != nil || len(closed.RetainedItems) != 0 || len(closed.Prefix.Items) != 2 || !strings.Contains(string(raw), native.Text) || strings.Contains(string(raw), "annotations") {
			t.Fatalf("native final leaked opaque data or kept active work: %s, %v", raw, mErr)
		}
		rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText("next")})
		out := make([]llm.InputItem, 1, 1+toolCount)
		out[0] = native
		for i := range toolCount {
			out = append(out, llm.ToolCallItem{CallID: fmt.Sprintf("c%d", i), Name: "read", Arguments: []byte(`{}`)})
		}
		parts, calls, err := s.collectOutput(out, llm.FinishReasonToolCalls)
		if err != nil || len(calls) != toolCount {
			t.Fatalf("tool output: %+v, %v", calls, err)
		}
		rows = appendReplayGroup(t, rows, append(parts, domain.PendingToolsSnapshotPayload{Calls: calls}, log)...)
		for i, call := range slices.Backward(calls) {
			rows = appendReplayGroup(t, rows, domain.CompletedToolPayload{Call: call.ToolCall(), Result: domain.ToolResult{Output: []byte(`"ok"`)}}, domain.PendingToolsSnapshotPayload{Calls: calls[:i]})
		}
		p := freshHandoff(t, s, rows)
		wantRetained := 1 + 2*toolCount
		if len(p.RetainedItems) != wantRetained || p.PendingItems != wantRetained || len(p.ReplayBoundary.NativeFinals) != 0 || len(p.ReplayBoundary.Questions) != 0 {
			t.Fatalf("toolCount=%d: commentary not kept with exchange: %+v", toolCount, p)
		}
		saved := appendReplayGroup(t, rows, p, domain.ResumePayload{Reason: domain.ResumeReasonUserRequest})[len(rows):]
		s.Checkpoint = saved[0]
		if w, wErr := s.projectResolved(t.Context(), replayInput{records: saved}); wErr != nil || w.pending() != wantRetained || !reflect.DeepEqual(w.items[len(w.items)-wantRetained], native) {
			t.Fatalf("toolCount=%d: same-origin commentary lost native data: %+v, %v", toolCount, w, wErr)
		}
		s.Settings.Model, s.profile.Model.ID = "other", "other"
		if input, cpErr := replayTarget(s, saved).Checkpoint(t.Context(), false, nil, saved[0].CommitIndex); cpErr != nil || input.Payload != nil {
			t.Fatalf("portable replay wrote switch checkpoint: %T, %v", input.Payload, cpErr)
		}
		portable, err := s.projectResolved(t.Context(), replayInput{records: saved})
		base := len(portable.items) - wantRetained
		wantTools := make(map[int]bool, 2*toolCount)
		for i := range toolCount {
			wantTools[base+1+i], wantTools[base+1+toolCount+i] = false, true
		}
		if err != nil || portable.pending() != wantRetained || base < 0 {
			t.Fatalf("portable replay: %+v, %v", portable, err)
		}
		if msg, ok := portable.items[base].(llm.MessageItem); !ok || msg.Role != llm.RoleAssistant || msg.Text != native.Text || msg.Phase == llm.MessagePhaseFinal || !reflect.DeepEqual(portable.portableTools, wantTools) {
			t.Fatalf("toolCount=%d: portable commentary or tool pairing changed: %+v", toolCount, portable)
		}
	}
}

func TestCompactUnconsumedQuestions(t *testing.T) {
	t.Parallel()
	for _, qCount := range []int{1, 3} {
		s := switchStep()
		log := s.requestLog(s.profile, llm.StreamResult{Model: "main"}, s.digest)
		rows := appendReplayGroup(t, appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("old")}), domain.AssistantFinalPayload{Parts: replayText("answered")}, domain.CompletedSuccessPayload{}, log)
		priorPos := rows[len(rows)-1].Pos()
		wantQ, wantProg := make([]int, 0, qCount), make([]int, 0, qCount-1)
		for i := range qCount {
			if i > 0 {
				wantProg = append(wantProg, len(wantQ)+len(wantProg))
				rows = appendReplayGroup(t, rows, domain.ProgressNotePayload{Message: "same"})
			}
			wantQ = append(wantQ, len(wantQ)+len(wantProg))
			rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText("same")})
		}
		failure := domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonUpstreamFailed, Message: "failed"}
		// A usage receipt records an attempt, not consumption. This also holds
		// when unfinished assistant output precedes the pending questions.
		start := len(rows) - len(wantQ) - len(wantProg)
		open := appendReplayGroup(t, slices.Clone(rows[:start]), domain.AssistantCommentaryPayload{Parts: replayText("working")}, log)
		for _, input := range rows[start:] {
			open = appendReplayGroup(t, open, input.Payload)
		}
		before := freshHandoff(t, s, open)
		failed := appendReplayGroup(t, open, failure, log)
		parked := freshHandoff(t, s, failed)
		if !parked.ReplayBoundary.Failed || !reflect.DeepEqual(parked.RetainedItems, before.RetainedItems) ||
			!slices.Equal(parked.ReplayBoundary.Questions, before.ReplayBoundary.Questions) || len(parked.RetainedItems) != 1+len(wantQ)+len(wantProg) {
			t.Fatalf("failure changed active work: before=%+v after=%+v", before, parked)
		}
		closed := freshHandoff(t, s, appendReplayGroup(t, failed, domain.CompletedSuccessPayload{}, log))
		if len(closed.RetainedItems) != 0 || len(closed.Prefix.Items) != len(before.Prefix.Items)+len(before.RetainedItems) {
			t.Fatalf("successful stop did not release the active suffix: %+v", closed)
		}
		start = len(rows)
		rows = appendReplayGroup(t, rows, domain.FailureNoticePayload{Message: failure.Message}, failure)
		s.State = domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{}, 0, rows[start:])
		if !s.State.CanResume(domain.ResumeReasonUserRequest) {
			t.Fatal("not a resumable failure")
		}
		p := freshHandoff(t, s, rows)
		if p.ThroughCommitIndex != priorPos.CommitIndex || p.ThroughPartIndex != priorPos.PartIndex || p.PendingItems != len(wantQ) || !slices.Equal(p.ProgressOffsets, wantProg) || !slices.Equal(p.ReplayBoundary.Questions, wantQ) || !p.ReplayBoundary.Failed {
			t.Fatalf("qCount=%d: parked questions/progress merged: %+v", qCount, p)
		}
		s.State = domain.AgentState{Stage: domain.StateStageResuming, ResumeReason: domain.ResumeReasonUserRequest}
		for _, history := range [][]domain.CommitRecord{rows, appendReplayGroup(t, slices.Clone(rows), domain.ResumePayload{Reason: domain.ResumeReasonUserRequest})} {
			if resumed := freshHandoff(t, s, history); resumed.ReplayBoundary.Failed || !slices.Equal(resumed.ReplayBoundary.Questions, wantQ) || !reflect.DeepEqual(resumed.RetainedItems, p.RetainedItems) {
				t.Fatalf("qCount=%d: resume changed active inputs: %+v", qCount, resumed)
			}
		}
		saved := appendReplayGroup(t, rows, p, domain.ResumePayload{Reason: domain.ResumeReasonUserRequest})[len(rows):]
		s.Checkpoint, s.Session.HeadCommitIndex = saved[0], saved[0].CommitIndex
		if plan, err := s.planTrim(t.Context(), saved); err != nil || plan.fresh || !plan.hasBusiness {
			t.Fatalf("unchanged handoff became compactable: %+v, %v", plan, err)
		}
		saved = appendReplayGroup(t, saved, domain.AssistantFinalPayload{Parts: replayText("done")}, domain.CompletedSuccessPayload{}, log)
		s.State = domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{}, 0, saved[len(saved)-3:])
		if done := freshHandoff(t, s, saved); len(done.RetainedItems) != 0 || len(done.ReplayBoundary.Questions) != 0 || done.ReplayBoundary.Failed || len(done.Prefix.Items) != len(p.Prefix.Items)+len(wantQ)+len(wantProg)+1 {
			t.Fatalf("qCount=%d: answer did not release every occurrence once: %+v", qCount, done)
		}
	}
}

func TestCompactHandoffReplayBudget(t *testing.T) {
	t.Parallel()
	ceilTokens := func(s string) int64 { return (3*int64(len(s)) + 9) / 10 }
	for _, config := range []llm.ProtocolConfig{llm.ChatCompletionsConfig{}, llm.ResponsesConfig{}, llm.MessagesConfig{}, llm.DeepSeekResponsesConfig{}, llm.GeminiInteractionsConfig{}} {
		s := switchStep()
		s.Settings.Protocol, s.profile.Protocol = config.Protocol(), config.Protocol()
		s.profile.Capabilities = llm.CapabilitiesFor(config)
		if config.Protocol() == llm.ProtocolDeepSeekResponses {
			s.Settings.ReasoningEffort = llm.ReasoningEffortHigh
			s.profile.Model.Effort = &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortHigh}, DefaultLevel: llm.ReasoningEffortHigh}
		}
		s.profile.Model.MaxOutputTokens = new(int64(64))
		s.prompt = "instructions"
		tool := llm.ToolDefinition{Name: "read", Description: "read a file", Parameters: []byte(`{"type":"object"}`)}
		s.tools = []llm.ToolDefinition{tool}
		rows := appendReplayGroup(t, appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("past")}), domain.AssistantFinalPayload{Parts: replayText("done")}, domain.CompletedSuccessPayload{}, s.requestLog(s.profile, llm.StreamResult{Model: "main"}, s.digest))
		rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText("active")})
		p := freshHandoff(t, s, rows)
		w, err := s.projectResolved(t.Context(), replayInput{records: appendReplayGroup(t, rows, p)[len(rows):]})
		guideIdx := len(p.Prefix.Items)
		guideRole := llm.RoleUser
		if config.Protocol() == llm.ProtocolResponses || config.Protocol() == llm.ProtocolChatCompletions {
			guideRole = llm.RoleDeveloper
		}
		if err != nil || len(w.items) != guideIdx+1+len(p.RetainedItems) || w.pending() != 1 {
			t.Fatalf("%s projection: %d items, %v", config.Protocol(), len(w.items), err)
		}
		if guide, ok := w.items[guideIdx].(llm.MessageItem); !ok || guide.Role != guideRole {
			t.Fatalf("%s guidance role: %+v, want %s", config.Protocol(), w.items[guideIdx], guideRole)
		}
		// Compute budget independently from raw UTF-8 byte lengths instead of production estimators.
		fixed := ceilTokens(s.prompt) + ceilTokens(tool.Name) + ceilTokens(tool.Description) + ceilTokens(string(tool.Parameters))
		for i, item := range w.items {
			msg, ok := item.(llm.MessageItem)
			if !ok || (i < guideIdx && msg.Role == llm.RoleDeveloper) {
				t.Fatalf("%s unexpected or privileged item %d: %+v", config.Protocol(), i, item)
			}
			fixed += 8 + ceilTokens(msg.Text)
		}
		if config.Protocol() == llm.ProtocolMessages {
			fixed += 64
		}
		s.profile.Model.ContextWindow = new(fixed)
		if _, err = s.fitReplacement(t.Context(), &trimPlan{point: p}, replaceRule{}); err == nil {
			t.Fatalf("%s accepted zero remaining room", config.Protocol())
		} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPrecondition || ae.Code != llm.CodeContextWindowExceeded {
			t.Fatalf("%s unexpected zero-room error: %v", config.Protocol(), err)
		}
		s.profile.Model.ContextWindow = new(fixed + 1)
		if _, err := s.fitReplacement(t.Context(), &trimPlan{point: p}, replaceRule{}); err != nil {
			t.Fatalf("%s rejected one remaining token: %v", config.Protocol(), err)
		}
	}
}

func TestCompactPreservesIntent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		state domain.AgentState
		want  domain.CommitPayload
	}{
		{"new input", domain.AgentState{Stage: domain.StateStageUserMessage}, domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}},
		{"between tool calls", domain.AgentState{Stage: domain.StateStageToolCompleted}, domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}},
		{"handing off", domain.AgentState{Stage: domain.StateStageResuming, ResumeReason: domain.ResumeReasonHandoff}, domain.ResumePayload{Reason: domain.ResumeReasonHandoff}},
		{"completed", domain.AgentState{Stage: domain.StateStageCompletedSuccess}, domain.CompletedSuccessPayload{}},
		{"failed", domain.AgentState{Stage: domain.StateStageCompletedFailure, FailureReason: "original failure"}, domain.CompletedSuccessPayload{}},
	} {
		explicit := new(tc.state.CanRequestLLM())
		for _, resume := range []*bool{nil, explicit} {
			if got, err := compactDecision(tc.state, resume); err != nil || got != tc.want {
				t.Errorf("%s, preserve=%t: got %+v, %v; want %+v", tc.name, resume == nil, got, err, tc.want)
			}
		}
	}
	for _, stage := range []domain.StateStage{domain.StateStageAwaitPending, domain.StateStageToolPending} {
		_, _, err := (&Provider{}).prepareFromSnapshot(t.Context(), &agentcore.Snapshot{State: domain.AgentState{Stage: stage}}, false, true)
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != public.CodeInvalidInput {
			t.Errorf("%s: compaction with pending tools: %v", stage, err)
		}
	}
}
