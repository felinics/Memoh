package llmprovider

import (
	"encoding/json/jsontext"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestSchedulePayloadReplayAndInputMarking(t *testing.T) {
	t.Parallel()

	s := switchStep()
	rows := appendReplayGroup(t, nil, domain.SchedulePayload{
		ScheduleID: "01900000-0000-7000-8000-000000000001",
		Message:    "Run the daily check",
		Metadata:   []byte(`{"description":"Daily check","fire_seq":1}`),
	})
	w, _, err := s.assembleWindow(replayInput{records: rows})
	if err != nil {
		t.Fatalf("assembleWindow: %v", err)
	}
	if len(w.items) != 1 {
		t.Fatalf("items len = %d, want 1", len(w.items))
	}
	msg, ok := w.items[0].(llm.MessageItem)
	if !ok || msg.Role != llm.RoleUser || msg.Text != "Run the daily check" {
		t.Fatalf("unexpected replayed item: %#v", w.items[0])
	}
	if len(w.questions) != 1 || w.questions[0] != 0 {
		t.Fatalf("schedule input not marked as active question: %v", w.questions)
	}
}

func TestCompactPendingSchedule(t *testing.T) {
	t.Parallel()

	s := switchStep()
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("earlier question")})
	rows = appendReplayGroup(t, rows, domain.AssistantFinalPayload{Parts: replayText("answered")}, domain.CompletedSuccessPayload{}, log)
	schedule := domain.SchedulePayload{ScheduleID: "sched-1", Message: "Run the daily check"}
	rows = appendReplayGroup(t, rows, schedule)

	point := freshHandoff(t, s, rows)
	if point.PendingItems != 1 || len(point.RetainedItems) != 1 {
		t.Fatalf("expected only the schedule to remain pending: %+v", point)
	}
	if slices.ContainsFunc(point.Prefix.Items, func(h domain.TrimHistoryItem) bool {
		return h.Kind == domain.PayloadTypeSchedule || strings.Contains(h.Text, schedule.Message)
	}) {
		t.Fatalf("pending schedule leaked into prefix: %+v", point.Prefix.Items)
	}
	ref, err := domain.DecodeRetained(point.RetainedItems[0])
	if err != nil || ref.SourcePos == nil || ref.SourcePos.Kind != domain.PayloadTypeSchedule {
		t.Fatalf("schedule source = %+v, %v", ref.SourcePos, err)
	}
	saved := appendReplayGroup(t, rows, point)[len(rows):]
	replayed := switchStep()
	replayed.Checkpoint = saved[0]
	w, _, err := replayed.assembleWindow(replayInput{records: saved})
	if err != nil {
		t.Fatalf("assembleWindow: %v", err)
	}
	wantItems := make([]llm.InputItem, 0, len(point.Prefix.Items)+2)
	for _, leaf := range point.Prefix.Items {
		wantItems = append(wantItems, renderHistory(leaf))
	}
	wantItems = append(wantItems, replayed.handoffMessage(), llm.MessageItem{Role: llm.RoleUser, Text: schedule.Message})
	if !reflect.DeepEqual(w.items, wantItems) {
		t.Fatalf("replayed items = %#v, want %#v", w.items, wantItems)
	}
	occurrences := 0
	for _, item := range w.items {
		msg, ok := item.(llm.MessageItem)
		if !ok {
			continue
		}
		if strings.Contains(msg.Text, schedule.Message) {
			occurrences++
		}
		for _, part := range msg.Parts {
			if strings.Contains(part.Text, schedule.Message) {
				occurrences++
			}
		}
	}
	if occurrences != 1 {
		t.Fatalf("schedule text occurrences = %d, want 1", occurrences)
	}
	if !slices.Equal(w.questions, []int{len(w.items) - 1}) {
		t.Fatalf("replayed questions = %v, want [%d]", w.questions, len(w.items)-1)
	}
	if resumed := replayed.withResumePrompt(w); !reflect.DeepEqual(resumed, w) {
		t.Fatalf("withResumePrompt appended unexpected item: got %#v, want %#v", resumed.items, w.items)
	}
}

func TestCompactPendingScheduleSecondCompaction(t *testing.T) {
	t.Parallel()

	s := switchStep()
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("earlier question")})
	rows = appendReplayGroup(t, rows, domain.AssistantFinalPayload{Parts: replayText("answered")}, domain.CompletedSuccessPayload{}, log)
	schedule := domain.SchedulePayload{ScheduleID: "sched-1", Message: "Run the daily check"}
	rows = appendReplayGroup(t, rows, schedule)

	point := freshHandoff(t, s, rows)
	saved := appendReplayGroup(t, rows, point)[len(rows):]
	replayed := switchStep()
	replayed.Checkpoint = saved[0]
	w, _, err := replayed.assembleWindow(replayInput{records: saved})
	if err != nil || len(w.questions) != 1 {
		t.Fatalf("standalone replay failed: questions=%v, err=%v", w.questions, err)
	}
	answered := appendReplayGroup(t, saved, domain.AssistantFinalPayload{Parts: replayText("checked")}, domain.CompletedSuccessPayload{}, log)
	second := freshHandoff(t, replayed, answered)
	if second.PendingItems != 0 || len(second.RetainedItems) != 0 {
		t.Fatalf("expected second compaction to drain pending items: %+v", second)
	}
	if !slices.ContainsFunc(second.Prefix.Items, func(h domain.TrimHistoryItem) bool {
		return h.Kind == domain.PayloadTypeSchedule && h.Text == schedule.Message
	}) {
		t.Fatalf("consumed schedule missing from prefix: %+v", second.Prefix.Items)
	}
}

func TestCompactPendingWorkEvents(t *testing.T) {
	t.Parallel()

	s := switchStep()
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("earlier question")})
	rows = appendReplayGroup(t, rows, domain.AssistantFinalPayload{Parts: replayText("answered")}, domain.CompletedSuccessPayload{}, log)
	execEvent := domain.ExecutionUpdatedPayload{
		WorkspaceID: "ws-1",
		ExecutionID: "exec-1",
		Name:        "Build check",
		Status:      "finished",
		ExitCode:    new(int32(0)),
		Output:      "ok",
	}
	dynEvent := domain.DynamicEventObservedPayload{
		EventID: "ev-1",
		Payload: jsontext.Value(`{"ok":true}`),
	}
	rows = appendReplayGroup(t, rows, execEvent)
	rows = appendReplayGroup(t, rows, dynEvent)

	point := freshHandoff(t, s, rows)
	if point.PendingItems != 2 || len(point.RetainedItems) != 2 || !slices.Equal(point.ReplayBoundary.Questions, []int{0, 1}) {
		t.Fatalf("unexpected pending work events boundary: %+v", point)
	}
	if slices.ContainsFunc(point.Prefix.Items, func(h domain.TrimHistoryItem) bool {
		return h.Kind == domain.PayloadTypeExecutionUpdated || h.Kind == domain.PayloadTypeDynamicEventObserved
	}) {
		t.Fatalf("pending work event leaked into prefix: %+v", point.Prefix.Items)
	}
	wantKinds := []string{domain.PayloadTypeExecutionUpdated, domain.PayloadTypeDynamicEventObserved}
	for i, wantKind := range wantKinds {
		ref, err := domain.DecodeRetained(point.RetainedItems[i])
		if err != nil || ref.SourcePos == nil || ref.SourcePos.Kind != wantKind {
			t.Fatalf("retained[%d] source = %+v, want %s, err=%v", i, ref.SourcePos, wantKind, err)
		}
	}
	saved := appendReplayGroup(t, rows, point)[len(rows):]
	replayed := switchStep()
	replayed.Checkpoint = saved[0]
	w, _, err := replayed.assembleWindow(replayInput{records: saved})
	if err != nil {
		t.Fatalf("assembleWindow: %v", err)
	}
	if !slices.Equal(w.questions, []int{len(w.items) - 2, len(w.items) - 1}) {
		t.Fatalf("replayed questions = %v, items len = %d", w.questions, len(w.items))
	}
	_, execRaw, err := domain.MarshalCommitPayload(execEvent)
	if err != nil {
		t.Fatal(err)
	}
	_, dynRaw, err := domain.MarshalCommitPayload(dynEvent)
	if err != nil {
		t.Fatal(err)
	}
	for i, wantText := range []string{string(execRaw), string(dynRaw)} {
		msg, ok := w.items[w.questions[i]].(llm.MessageItem)
		if !ok || msg.Role != llm.RoleUser || msg.Text != wantText {
			t.Fatalf("replayed work event[%d] = %#v, want user text %q", i, w.items[w.questions[i]], wantText)
		}
	}
	if resumed := replayed.withResumePrompt(w); !reflect.DeepEqual(resumed, w) {
		t.Fatalf("withResumePrompt appended unexpected item: got %#v, want %#v", resumed.items, w.items)
	}
	answered := appendReplayGroup(t, saved, domain.AssistantFinalPayload{Parts: replayText("handled")}, domain.CompletedSuccessPayload{}, log)
	second := freshHandoff(t, replayed, answered)
	if second.PendingItems != 0 || len(second.RetainedItems) != 0 {
		t.Fatalf("expected second compaction to drain work events: %+v", second)
	}
	if slices.ContainsFunc(second.Prefix.Items, func(h domain.TrimHistoryItem) bool {
		return h.Kind == domain.PayloadTypeExecutionUpdated || h.Kind == domain.PayloadTypeDynamicEventObserved
	}) {
		t.Fatalf("consumed work event unexpectedly entered prefix: %+v", second.Prefix.Items)
	}
	if !slices.ContainsFunc(second.Prefix.Items, func(h domain.TrimHistoryItem) bool {
		return h.Kind == string(domain.CommitTypeAssistantMessageFinal) && h.Text == "handled"
	}) {
		t.Fatalf("closing assistant reply missing from prefix: %+v", second.Prefix.Items)
	}
}
