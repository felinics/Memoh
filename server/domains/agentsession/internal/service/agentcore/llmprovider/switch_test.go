package llmprovider

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func switchStep() *step {
	return &step{
		Owner:    &agentcore.Turn{},
		Settings: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses, Model: "main"},
		profile: llm.ModelProfile{
			Protocol: llm.ProtocolResponses, Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
			EndpointDigest: strings.Repeat("a", 64), Model: llm.ModelSpec{ID: "main", ContextWindow: new(int64(1024))},
		},
	}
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

func switchHistory() []domain.CommitRecord {
	a := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "a", Name: "read", OutputIndex: new(0)}
	b := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "b", Name: "list", OutputIndex: new(1)}
	old := domain.CompletedToolPayload{
		Call:   domain.ToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "a", Name: "read"},
		Result: domain.ToolResult{Output: []byte(`"` + strings.Repeat("consumed", 2048) + `"`)},
	}
	return []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.CompactionSummaryPayload{Summary: "earlier work"}},
		{CommitIndex: 2, Payload: old},
		{CommitIndex: 3, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{a, b}}},
		{CommitIndex: 4, Payload: domain.CompletedToolPayload{Call: b.ToolCall(), Result: domain.ToolResult{Output: []byte(`"second"`)}}},
		{CommitIndex: 5, Payload: domain.CompletedToolPayload{Call: a.ToolCall(), Result: domain.ToolResult{Output: []byte(`"first"`), IsError: true}}},
		{CommitIndex: 6, Payload: domain.ProgressNotePayload{Message: "progress"}},
		{CommitIndex: 7, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "next"}}}},
	}
}

func TestReplayEmptyHistoryNeedsNoCheckpoint(t *testing.T) {
	t.Parallel()
	target := Replay{target: *switchStep(), history: windowHistory{records: []domain.CommitRecord{}}}
	point, err := target.Checkpoint(t.Context(), false, nil)
	if err != nil || point != (store.CommitInput{}) {
		t.Fatalf("empty history produced a checkpoint: %+v, %v", point, err)
	}
}

func TestSwitchPreservesSummaryAndUnansweredBatch(t *testing.T) {
	t.Parallel()
	s := switchStep()
	records := switchHistory()
	s.Checkpoint = records[0]
	checkpoint, err := s.projectCheckpoint(records, new(mediaKeys), false)
	if err != nil || !domain.IsTransparentSwitchCheckpoint(checkpoint.Payload) {
		t.Fatalf("switch checkpoint = %+v, %v", checkpoint, err)
	}
	kind, raw, err := domain.MarshalCommitPayload(checkpoint.Payload)
	if err != nil {
		t.Fatal(err)
	}
	point, err := domain.UnmarshalCommitPayload(kind, raw)
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.project(replayInput{records: []domain.CommitRecord{{CommitIndex: 8, Payload: point}}}, false, nil)
	if err != nil || w.compacted != 1 || w.processed != 1 || w.pending() != 5 || !slices.Equal(w.progress, []int{5}) || s.canAutoCompact(w) {
		t.Fatalf("changed summary or pending boundary: %+v, %v", w, err)
	}
	want, err := s.project(replayInput{records: slices.Delete(records, 1, 2)}, true, nil)
	if err != nil || !reflect.DeepEqual(w.items, want.items) || !reflect.DeepEqual(w.portableTools, want.portableTools) {
		t.Fatalf("pending tool batch, note or input changed: %+v, want %+v, %v", w, want, err)
	}
}

func TestReplayRetentionRetry(t *testing.T) {
	t.Parallel()
	records := switchHistory()
	s := switchStep()
	s.Checkpoint = records[0]
	// No reader or resolver is available for a second pass over the prefix.
	target := Replay{target: *s, history: windowHistory{records: records}}
	first, err := target.Checkpoint(t.Context(), false, nil)
	before, ok := first.Payload.(domain.CompactionSwitchRepairPayload)
	if err != nil || !ok || !before.HasSummary {
		t.Fatalf("initial projection: %+v, %v", first, err)
	}
	delta := []domain.CommitRecord{{CommitIndex: 8, Payload: domain.ProgressNotePayload{Message: "late progress"}}}
	second, err := target.Checkpoint(t.Context(), false, delta)
	after, ok := second.Payload.(domain.CompactionSwitchRepairPayload)
	n := len(before.Items)
	if err != nil || !ok || !after.HasSummary || len(after.Items) != n+1 || !reflect.DeepEqual(after.Items[:n], before.Items) ||
		!strings.Contains(string(after.Items[n]), "late progress") || after.PendingItems != before.PendingItems ||
		!slices.Equal(after.ProgressOffsets, []int{4, before.Span()}) {
		t.Fatalf("retention retry changed the replay prefix or unanswered input: %+v, %v", second, err)
	}
}

func TestSwitchRejectsOversizedUnansweredBatch(t *testing.T) {
	t.Parallel()
	s := switchStep()
	records := switchHistory()
	s.Checkpoint = records[0]
	// The summary, progress and user message fit only if the batch is lost.
	withoutBatch, err := s.project(replayInput{records: []domain.CommitRecord{records[0], records[5], records[6]}}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.profile.Model.ContextWindow = new(estimateItems(withoutBatch.items) + 1)
	if err = s.checkSwitchWindow(withoutBatch); err != nil {
		t.Fatal(err)
	}
	point, err := s.projectCheckpoint(records, new(mediaKeys), false)
	ae, ok := errors.AsType[*apperr.Error](err)
	if point != (store.CommitInput{}) || !ok || ae.Kind != apperr.KindPrecondition || ae.Code != llm.CodeContextWindowExceeded {
		t.Fatalf("unreplayable batch must reject the entire change, got %+v, %v", point, err)
	}
}

func TestSwitchProtectsConsumedToolsUntilFinal(t *testing.T) {
	t.Parallel()
	s := switchStep()
	rows := switchHistory()
	rows[0].Payload = domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "question"}}}
	// The second batch consumed the large first result, but neither answered the question.
	point, err := s.projectCheckpoint(rows, new(mediaKeys), false)
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeContextWindowExceeded || point != (store.CommitInput{}) {
		t.Fatalf("pruned an exchange from an unanswered turn: %T, %v", point.Payload, err)
	}
	rows = append(rows, domain.CommitRecord{CommitIndex: 8, Payload: domain.AssistantFinalPayload{
		Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "done"}},
	}})
	if point, err := s.projectCheckpoint(rows, new(mediaKeys), false); err != nil || point.Payload == nil {
		t.Fatalf("could not prune answered tools: %T, %v", point.Payload, err)
	}
}

func TestSwitchResumesFailedQuestion(t *testing.T) {
	t.Parallel()
	s := switchStep()
	call := pendingCall(llm.ToolCallItem{CallID: "a", Name: "read", Arguments: []byte(`{}`)}, 0, true)
	fixture := switchHistory()
	result, ok := fixture[1].Payload.(domain.CompletedToolPayload)
	if !ok {
		t.Fatalf("expected completed tool, got %T", fixture[1].Payload)
	}
	result.Call = call.ToolCall()
	log := s.requestLog(s.profile, llm.StreamResult{Model: "previous"}, s.digest)
	log.ContextWindowTokens = new(int64(32768))
	comment := domain.AssistantCommentaryPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "checking"}}}
	rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "question"}}})
	rows = appendReplayGroup(t, rows, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}, log)
	rows = appendReplayGroup(t, rows, result, domain.PendingToolsSnapshotPayload{})
	rows = appendReplayGroup(t, rows, comment, log)
	rows = appendReplayGroup(t, rows, domain.FailureNoticePayload{Message: "failed"},
		domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonUpstreamFailed, Message: "failed"})
	s.State = domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{}, 3, rows[len(rows)-2:])
	if !s.State.CanResume(domain.ResumeReasonUserRequest) {
		t.Fatal("not a resumable failure")
	}
	if _, _, err := s.compactWindow(&windowHistory{records: rows}); err != nil {
		t.Fatalf("a parked failure must still allow manual compaction: %v", err)
	}
	// A switch can propose resuming before the decision is persisted.
	check := func(history []domain.CommitRecord) {
		t.Helper()
		point, err := s.projectCheckpoint(history, new(mediaKeys), false)
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeContextWindowExceeded || point.Payload != nil {
			t.Errorf("head %d: pruned a resumed exchange: %T, %v", history[len(history)-1].CommitIndex, point.Payload, err)
		}
	}
	s.State = domain.AgentState{Stage: domain.StateStageResuming, ResumeReason: domain.ResumeReasonUserRequest}
	check(rows)
	resumed := appendReplayGroup(t, slices.Clone(rows), domain.ResumePayload{Reason: domain.ResumeReasonUserRequest})
	check(resumed)
	resumed = appendReplayGroup(t, resumed, comment, log)
	s.State = domain.ProjectStateFromGroup(domain.PendingToolsSnapshotPayload{}, 3, resumed[len(resumed)-2:])
	if _, _, err := s.compactWindow(&windowHistory{records: resumed}); !errors.Is(err, errNoCompactableHistory) {
		t.Errorf("summary consumed a resumed exchange: %v", err)
	}
	// A subsequent switch without resume proposes cancellation, not a reply.
	s.State = domain.AgentState{Stage: domain.StateStageCompletedFailure, FailureCancelled: true}
	check(resumed)
	// A new question rather than a retry starts its own protected suffix.
	rows = appendReplayGroup(t, rows, fixture[6].Payload)
	if point, err := s.projectCheckpoint(rows, new(mediaKeys), false); err != nil || point.Payload == nil {
		t.Fatalf("old failure blocked a new question: %T, %v", point.Payload, err)
	}
}

func TestSwitchRejectsLostCheckpoint(t *testing.T) {
	t.Parallel()
	s := switchStep()
	for _, payload := range []domain.CommitPayload{
		domain.RawPayload{Type: domain.CommitTypeCompactionPoint, PayloadTypeName: "CompactionPoint.Future"},
		domain.CompactionHandoffPayload{ThroughCommitIndex: 1},
	} {
		s.Checkpoint = domain.CommitRecord{CommitIndex: 2, Payload: payload}
		point, err := s.projectCheckpoint([]domain.CommitRecord{s.Checkpoint}, new(mediaKeys), false)
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPrecondition || point != (store.CommitInput{}) {
			t.Fatalf("lost checkpoint %T yielded %+v, %v", payload, point, err)
		}
	}
}

func TestSwitchRetainsMeasuredUsageUntilPruned(t *testing.T) {
	t.Parallel()
	s := switchStep()
	s.Usage = domain.CommitRecord{CommitIndex: 2, PartIndex: 1, Payload: domain.ProviderRequestLogPayload{
		Protocol: s.Settings.Protocol, Model: s.Settings.Model, EndpointDigest: s.profile.EndpointDigest,
		InputTokens: new(int64(1200)), OutputTokens: new(int64(3)),
	}}
	records := []domain.CommitRecord{
		{CommitIndex: 2, Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "short"}}}},
		s.Usage,
	}
	checkpoint, err := s.projectCheckpoint(records, new(mediaKeys), false)
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeContextWindowExceeded || checkpoint != (store.CommitInput{}) {
		t.Fatalf("replacing measured usage with an estimate admitted %+v, %v", checkpoint, err)
	}
	old := switchHistory()[1]
	old.CommitIndex = 1
	records = append([]domain.CommitRecord{old}, records...)
	s.profile.Model.ContextWindow = new(int64(2048))
	checkpoint, err = s.projectCheckpoint(records, new(mediaKeys), false)
	if err != nil || checkpoint != (store.CommitInput{}) {
		t.Fatalf("redundant checkpoint would hide a valid usage log: %+v, %v", checkpoint, err)
	}
	s.profile.Model.ContextWindow = new(int64(1024))
	checkpoint, err = s.projectCheckpoint(records, new(mediaKeys), false)
	if err != nil || checkpoint.Payload == nil {
		t.Fatalf("actual pruning should fit: %+v, %v", checkpoint, err)
	}
	if point, ok := checkpoint.Payload.(domain.CompactionSwitchPrunePayload); !ok || len(point.Items) != 1 || !strings.Contains(string(point.Items[0]), "short") {
		t.Fatalf("expected only the answer after pruning, got %+v", checkpoint)
	}
}
