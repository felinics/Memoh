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
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func switchStep() *step {
	s := &step{Owner: &agentcore.Turn{}}
	s.Settings = domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "main"}
	s.profile = llm.ModelProfile{
		Protocol: llm.ProtocolResponses, Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		EndpointDigest: strings.Repeat("a", 64), Model: llm.ModelSpec{ID: "main", ContextWindow: new(int64(256000))},
	}
	return s
}

func appendReplayGroup(t *testing.T, rows []domain.CommitRecord, group ...domain.CommitPayload) []domain.CommitRecord {
	t.Helper()
	if err := domain.ValidateCommitGroup(group); err != nil {
		t.Fatal(err)
	}
	index := int64(1)
	if len(rows) != 0 {
		index += rows[len(rows)-1].CommitIndex
	}
	for i, payload := range group {
		kind, raw, err := domain.MarshalCommitPayload(payload)
		if err != nil {
			t.Fatal(err)
		}
		p, err := domain.UnmarshalCommitPayload(kind, raw)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, domain.CommitRecord{CommitIndex: index, PartIndex: int32(i), CommitType: kind, Payload: p})
	}
	return rows
}

func replayText(text string) []domain.MessagePart {
	return []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: text}}
}

func switchHistory(t *testing.T, s *step, first domain.CommitPayload, consumedCount, openCalls int, result string) ([]domain.CommitRecord, public.CommitPos) {
	t.Helper()
	rows := appendReplayGroup(t, nil, first)
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	for range consumedCount {
		old := pendingCall(llm.ToolCallItem{CallID: "a", Name: "spawn_terminal", Arguments: []byte(`{"cmd":"private-argument"}`)}, 0, true)
		rows = appendReplayGroup(t, rows, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{old}}, log)
		rows = appendReplayGroup(t, rows, domain.CompletedToolPayload{Call: old.ToolCall(), Result: domain.ToolResult{Output: []byte(`"consumed` + strings.Repeat("c", 1000) + `"`)}}, domain.PendingToolsSnapshotPayload{})
	}
	through := rows[len(rows)-1].Pos()
	calls := make([]domain.PendingToolCall, openCalls)
	for i := range openCalls {
		id := "a"
		if i > 0 {
			id = fmt.Sprintf("b%d", i)
		}
		calls[i] = pendingCall(llm.ToolCallItem{CallID: id, Name: "read", Arguments: []byte(`{}`)}, i, true)
	}
	rows = appendReplayGroup(t, rows, domain.PendingToolsSnapshotPayload{Calls: calls}, log)
	for i := openCalls - 1; i >= 0; i-- {
		out := "ok"
		if i == 0 {
			out = result
		}
		rows = appendReplayGroup(t, rows, domain.CompletedToolPayload{Call: calls[i].ToolCall(), Result: domain.ToolResult{Output: []byte(`"` + out + `"`), IsError: i == 0}}, domain.PendingToolsSnapshotPayload{Calls: calls[:i]})
	}
	return appendReplayGroup(t, appendReplayGroup(t, rows, domain.ProgressNotePayload{Message: "progress"}), domain.UserMessagePayload{Parts: replayText("next")}), through
}

func replayTarget(s *step, rows []domain.CommitRecord) *Replay {
	r := &Replay{target: *s, history: windowHistory{records: rows}}
	if len(rows) > 0 {
		r.target.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
		if rows[0].Payload.CommitType() == domain.CommitTypeCompactionPoint {
			r.target.Checkpoint = rows[0]
		}
	}
	return r
}

func forceHandoffWindow(t *testing.T, s *step, rows []domain.CommitRecord) {
	t.Helper()
	w, _, err := s.assembleWindow(replayInput{records: rows})
	if err != nil {
		t.Fatal(err)
	}
	s.profile.Model.ContextWindow = new(estimateItems(s.withResumePrompt(w).items))
}

func switchHandoff(t *testing.T, r *Replay, delta []domain.CommitRecord, head int64) domain.CompactionHandoffPayload {
	t.Helper()
	input, err := r.Checkpoint(t.Context(), false, delta, head)
	p, ok := input.Payload.(domain.CompactionHandoffPayload)
	if err != nil || !ok || p.Prefix == nil || p.Summary != "" || p.ReplayBoundary == nil || !domain.IsTransparentSwitchCheckpoint(p) {
		t.Fatalf("expected a self-contained handoff, got %T, %v", input.Payload, err)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReplayEmptyHistoryNeedsNoCheckpoint(t *testing.T) {
	t.Parallel()
	if point, err := replayTarget(switchStep(), []domain.CommitRecord{}).Checkpoint(t.Context(), false, nil, 0); err != nil || point != (store.CommitInput{}) {
		t.Fatalf("empty history produced a checkpoint: %+v, %v", point, err)
	}
}

func TestSwitchWorkConservation(t *testing.T) {
	t.Parallel()
	// Variable consumed exchanges and out-of-order open tool batches conserve active work and prune consumed data.
	for _, tc := range []struct{ consumed, open int }{{0, 1}, {1, 2}, {3, 3}} {
		s := switchStep()
		rows, through := switchHistory(t, s, domain.CompactionSummaryPayload{Summary: "earlier work"}, tc.consumed, tc.open, "first")
		head := rows[len(rows)-1].CommitIndex
		if tc.consumed == 0 {
			if input, err := replayTarget(s, rows).Checkpoint(t.Context(), false, nil, head); err != nil || input != (store.CommitInput{}) {
				t.Fatalf("tc=%+v fitting history produced redundant checkpoint: %+v, %v", tc, input, err)
			}
			continue
		}
		forceHandoffWindow(t, s, rows)
		r := replayTarget(s, rows)
		p := switchHandoff(t, r, nil, head)
		wantRetained, wantPending := 2*tc.open+2, 2*tc.open+1
		if p.ThroughCommitIndex != through.CommitIndex || p.ThroughPartIndex != through.PartIndex || len(p.RetainedItems) != wantRetained ||
			p.PendingItems != wantPending || !slices.Equal(p.ProgressOffsets, []int{2 * tc.open}) || !slices.Equal(p.ReplayBoundary.Questions, []int{2*tc.open + 1}) || p.ReplayBoundary.Failed {
			t.Fatalf("tc=%+v unexpected boundary: %+v (want %+v)", tc, p, through)
		}
		if _, raw, err := domain.MarshalCommitPayload(p); err != nil || !strings.Contains(string(raw), "earlier work") || strings.Contains(string(raw), "consumed") || strings.Contains(string(raw), "private-argument") {
			t.Fatalf("tc=%+v lost summary or leaked consumed data: %v", tc, err)
		}
		saved := appendReplayGroup(t, rows, p)[len(rows):]
		s.Checkpoint = saved[0]
		w, err := s.projectResolved(t.Context(), replayInput{records: saved})
		want, wErr := r.target.projectResolved(t.Context(), replayInput{records: rows})
		if err != nil || wErr != nil || w.pending() != wantPending || !reflect.DeepEqual(w.items[len(w.items)-wantRetained:len(w.items)-2], want.items[len(want.items)-(wantRetained-1):len(want.items)-1]) ||
			!slices.Equal(w.progress, []int{len(w.items) - 2}) || !reflect.DeepEqual(w.items[len(w.items)-1], llm.MessageItem{Role: llm.RoleUser, Text: "next"}) {
			t.Fatalf("tc=%+v active work changed across switch: %+v (%v/%v)", tc, w, err, wErr)
		}
	}
	// Answering closes open tools; a subsequent commentary failure never reopens consumed questions.
	s := switchStep()
	rows, _ := switchHistory(t, s, domain.UserMessagePayload{Parts: replayText("original")}, 1, 2, "first")
	forceHandoffWindow(t, s, rows)
	finalRows := appendReplayGroup(t, slices.Clone(rows), domain.AssistantFinalPayload{Parts: replayText("done")}, domain.CompletedSuccessPayload{}, s.requestLog(s.profile, llm.StreamResult{Model: "main"}, s.digest))
	last := finalRows[len(finalRows)-1].Pos()
	if closed := switchHandoff(t, replayTarget(s, finalRows), nil, last.CommitIndex); len(closed.RetainedItems) != 0 || closed.ThroughCommitIndex != last.CommitIndex || closed.ThroughPartIndex != last.PartIndex || len(closed.ReplayBoundary.Questions) != 0 {
		t.Fatalf("answer did not close last exchange: %+v", closed)
	}
	consumedAt := rows[len(rows)-1].CommitIndex
	rows = appendReplayGroup(t, rows, domain.AssistantCommentaryPayload{Parts: replayText("checking")}, s.requestLog(s.profile, llm.StreamResult{Model: "main"}, s.digest))
	rows = appendReplayGroup(t, rows, domain.FailureNoticePayload{Message: "failed"}, domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonUpstreamFailed, Message: "failed"})
	s.State = domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{}, 0, rows[len(rows)-2:])
	if !s.State.CanResume(domain.ResumeReasonUserRequest) {
		t.Fatal("expected a resumable failure")
	}
	resumed := appendReplayGroup(t, slices.Clone(rows), domain.ResumePayload{Reason: domain.ResumeReasonUserRequest})
	for _, st := range []struct {
		state domain.AgentState
		hist  []domain.CommitRecord
	}{
		{s.State, rows},
		{domain.AgentState{Stage: domain.StateStageResuming, ResumeReason: domain.ResumeReasonUserRequest}, rows},
		{domain.AgentState{Stage: domain.StateStageResuming, ResumeReason: domain.ResumeReasonUserRequest}, resumed},
		{domain.AgentState{Stage: domain.StateStageCompletedFailure, FailureCancelled: true}, resumed},
	} {
		s.State = st.state
		p := switchHandoff(t, replayTarget(s, st.hist), nil, st.hist[len(st.hist)-1].CommitIndex)
		if p.ReplayBoundary.Failed || len(p.ReplayBoundary.Questions) != 0 || len(p.RetainedItems) != 1 || !strings.Contains(string(p.RetainedItems[0]), "checking") || p.ThroughCommitIndex != consumedAt {
			t.Fatalf("state=%+v reopened consumed inputs: %+v", st.state, p)
		}
		for _, text := range []string{"original", "next"} {
			if !slices.ContainsFunc(p.Prefix.Items, func(h domain.TrimHistoryItem) bool { return h.Kind == domain.PayloadTypeUserMessage && h.Text == text }) {
				t.Fatalf("missing consumed question %q: %+v", text, p.Prefix)
			}
		}
	}
	rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText("follow-up")})
	s.State = domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{}, 0, rows[len(rows)-1:])
	if p := switchHandoff(t, replayTarget(s, rows), nil, rows[len(rows)-1].CommitIndex); !slices.Equal(p.ReplayBoundary.Questions, []int{len(p.RetainedItems) - 1}) || p.ReplayBoundary.Failed || !strings.Contains(string(p.RetainedItems[len(p.RetainedItems)-1]), "follow-up") {
		t.Fatalf("new question inherited parked failure: %+v", p)
	}
}

func TestReplayRetentionRetry(t *testing.T) {
	t.Parallel()
	s := switchStep()
	rows, _ := switchHistory(t, s, domain.CompactionSummaryPayload{Summary: "earlier work"}, 1, 2, "first")
	forceHandoffWindow(t, s, rows)
	r := replayTarget(s, rows)
	baseHead := rows[len(rows)-1].CommitIndex
	before := switchHandoff(t, r, nil, baseHead)
	for i := range 3 {
		head, text := baseHead+int64(i+1), fmt.Sprintf("late-%d", i)
		after := switchHandoff(t, r, []domain.CommitRecord{{CommitIndex: head, Payload: domain.ProgressNotePayload{Message: text}}}, head)
		n := len(before.RetainedItems)
		if !reflect.DeepEqual(after.Prefix, before.Prefix) || len(after.RetainedItems) != n+1 || !reflect.DeepEqual(after.RetainedItems[:n], before.RetainedItems) ||
			!strings.Contains(string(after.RetainedItems[n]), text) || after.PendingItems != before.PendingItems ||
			!slices.Equal(after.ProgressOffsets, append(slices.Clone(before.ProgressOffsets), n)) || !slices.Equal(after.ReplayBoundary.Questions, before.ReplayBoundary.Questions) ||
			after.ThroughCommitIndex != before.ThroughCommitIndex || after.ThroughPartIndex != before.ThroughPartIndex {
			t.Fatalf("retry at %d changed frozen history or work: %+v", head, after)
		}
		before = after
	}
}

func TestSwitchRejectsOversizedUnconsumedBatch(t *testing.T) {
	t.Parallel()
	s := switchStep()
	rows, _ := switchHistory(t, s, domain.CompactionSummaryPayload{Summary: "earlier work"}, 1, 2, strings.Repeat("x", 854000))
	if point, err := replayTarget(s, rows).Checkpoint(t.Context(), false, nil, rows[len(rows)-1].CommitIndex); point != (store.CommitInput{}) {
		t.Fatalf("oversized batch emitted checkpoint: %+v", point)
	} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPrecondition || ae.Code != llm.CodeContextWindowExceeded {
		t.Fatalf("unexpected oversized batch error: %v", err)
	}
}

func TestSwitchRejectsLostCheckpoint(t *testing.T) {
	t.Parallel()
	for _, payload := range []domain.CommitPayload{
		domain.RawPayload{Type: domain.CommitTypeCompactionPoint, PayloadTypeName: "CompactionPoint.Future"},
		domain.CompactionHandoffPayload{ThroughCommitIndex: 1},
	} {
		if point, err := replayTarget(switchStep(), []domain.CommitRecord{{CommitIndex: 2, Payload: payload}}).Checkpoint(t.Context(), false, nil, 2); point != (store.CommitInput{}) {
			t.Fatalf("lost checkpoint %T emitted %+v", payload, point)
		} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPrecondition || ae.Code != public.CodeInvalidPayload {
			t.Fatalf("lost checkpoint %T unexpected error: %v", payload, err)
		}
	}
}

func TestSwitchRetainsMeasuredUsageUntilHandoff(t *testing.T) {
	t.Parallel()
	const measured = int64(256000)
	s := switchStep()
	log := s.requestLog(s.profile, llm.StreamResult{Model: "main", Usage: llm.Usage{InputTokens: new(measured - 3), OutputTokens: new(int64(3))}}, s.digest)
	rows := appendReplayGroup(t, nil, domain.AssistantFinalPayload{Parts: replayText("short")}, domain.CompletedSuccessPayload{}, log)
	s.Usage, s.profile.Model.ContextWindow = rows[len(rows)-1], new(measured+1)
	if input, err := replayTarget(s, rows).Checkpoint(t.Context(), false, nil, rows[len(rows)-1].CommitIndex); err != nil || input != (store.CommitInput{}) {
		t.Fatalf("redundant checkpoint hid measured usage: %+v, %v", input, err)
	}
	s.profile.Model.ContextWindow = new(measured)
	if p := switchHandoff(t, replayTarget(s, rows), nil, rows[len(rows)-1].CommitIndex); len(p.Prefix.Items) != 1 || p.Prefix.Items[0].Text != "short" || len(p.RetainedItems) != 0 {
		t.Fatalf("measured overflow did not replace window: %+v", p)
	}
}
