package llmprovider

import (
	"context"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func joinMessageText(msg llm.MessageItem) string {
	var text strings.Builder
	text.WriteString(msg.Text)
	for _, part := range msg.Parts {
		text.WriteString(part.Text)
	}
	return text.String()
}

func joinHistoryText(item domain.TrimHistoryItem) string {
	var text strings.Builder
	text.WriteString(item.Text)
	for _, part := range item.Parts {
		text.WriteString(part.Text)
	}
	return text.String()
}

func joinRequestText(items []llm.InputItem) string {
	var text strings.Builder
	for _, item := range items {
		if msg, ok := item.(llm.MessageItem); ok {
			text.WriteString(joinMessageText(msg))
		}
	}
	return text.String()
}

func requireOnce(t *testing.T, text, token string) {
	t.Helper()
	if got := strings.Count(text, token); got != 1 {
		t.Fatalf("text contains %q %d times, want once: %q", token, got, text)
	}
}

func TestExecutionEventReplayAndCompaction(t *testing.T) {
	t.Parallel()
	const execution = "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	event := domain.ImEventPayload{
		Source: "execution", EventID: execution, Parts: replayText("PROCESS_REPORT"),
	}

	s := switchStep()
	w, _, err := s.assembleWindow(replayInput{records: appendReplayGroup(t, nil, event)})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.items) != 1 || w.pending() != 1 || !slices.Equal(w.questions, []int{0}) {
		t.Fatalf("execution input was not kept as unconsumed input: items=%d pending=%d questions=%v",
			len(w.items), w.pending(), w.questions)
	}
	msg, ok := w.items[0].(llm.MessageItem)
	text := joinMessageText(msg)
	if !ok || msg.Role != llm.RoleUser || !strings.Contains(text, `source="execution"`) ||
		!strings.Contains(text, `event_id="`+execution+`"`) || !strings.Contains(text, "PROCESS_REPORT") {
		t.Fatalf("unexpected replayed execution input: %#v", w.items[0])
	}

	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	closed := appendReplayGroup(t,
		appendReplayGroup(t, nil, event),
		domain.AssistantFinalPayload{Parts: replayText("done")},
		domain.CompletedSuccessPayload{}, log,
	)
	point := freshHandoff(t, s, closed)
	if len(point.Prefix.Items) != 2 || len(point.RetainedItems) != 0 {
		t.Fatalf("closed execution input was not compacted: %+v", point)
	}
	leaf := point.Prefix.Items[0]
	leafText := joinHistoryText(leaf)
	if leaf.Kind != domain.PayloadTypeImEvent || leaf.SourcePos == nil ||
		leaf.SourcePos.Kind != domain.PayloadTypeImEvent || !strings.Contains(leafText, "PROCESS_REPORT") {
		t.Fatalf("execution input lost its origin across compaction: %+v", leaf)
	}
	requireOnce(t, leafText, "source=")
	requireOnce(t, leafText, execution)

	active := appendReplayGroup(t,
		appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("old")},
			domain.AssistantFinalPayload{Parts: replayText("answered")}, domain.CompletedSuccessPayload{}, log),
		event,
	)
	open := freshHandoff(t, switchStep(), active)
	if open.PendingItems != 1 || !slices.Equal(open.ReplayBoundary.Questions, []int{0}) || len(open.RetainedItems) != 1 {
		t.Fatalf("active execution input changed the replay boundary: %+v", open)
	}
	ref, err := domain.DecodeRetained(open.RetainedItems[0])
	if err != nil || ref.SourcePos == nil || ref.SourcePos.Kind != domain.PayloadTypeImEvent {
		t.Fatalf("active execution input lost its source: %+v, %v", ref.SourcePos, err)
	}
}

func TestExecutionEventClosedBeforeCompactionKeepsOriginOnce(t *testing.T) {
	t.Parallel()
	const execution = "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	s := switchStep()
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	rows := appendReplayGroup(t,
		appendReplayGroup(t, nil, domain.ImEventPayload{
			Source: "execution", EventID: execution, Parts: replayText("PROCESS_REPORT"),
		}),
		domain.AssistantFinalPayload{Parts: replayText("done")},
		domain.CompletedSuccessPayload{}, log,
	)
	point := freshHandoff(t, s, rows)
	saved := appendReplayGroup(t, rows, point)[len(rows):]
	s.Checkpoint = saved[0]
	s.Session.HeadCommitIndex = saved[0].CommitIndex
	w, err := s.projectResolved(t.Context(), replayInput{records: saved})
	if err != nil {
		t.Fatal(err)
	}
	text := joinRequestText(w.items)
	if !strings.Contains(text, "PROCESS_REPORT") {
		t.Fatalf("final request lost the execution input: %q", text)
	}
	requireOnce(t, text, "source=")
	requireOnce(t, text, execution)
}

func TestExecutionEventRetainedThenCompactedKeepsOriginOnce(t *testing.T) {
	t.Parallel()
	const execution = "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	event := domain.ImEventPayload{
		Source: "execution", EventID: execution, Parts: replayText("PROCESS_REPORT"),
	}
	s := switchStep()
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	active := appendReplayGroup(t,
		appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("old")},
			domain.AssistantFinalPayload{Parts: replayText("answered")}, domain.CompletedSuccessPayload{}, log),
		event,
	)
	first := freshHandoff(t, s, active)
	if first.PendingItems != 1 || len(first.RetainedItems) != 1 {
		t.Fatalf("expected a retained active execution input: %+v", first)
	}
	rows := appendReplayGroup(t, active, first)
	rows = appendReplayGroup(t, rows,
		domain.AssistantFinalPayload{Parts: replayText("done")},
		domain.CompletedSuccessPayload{}, log,
	)
	s2 := switchStep()
	second := freshHandoff(t, s2, rows)
	saved := appendReplayGroup(t, rows, second)[len(rows):]
	s2.Checkpoint = saved[0]
	s2.Session.HeadCommitIndex = saved[0].CommitIndex
	w, err := s2.projectResolved(t.Context(), replayInput{records: saved})
	if err != nil {
		t.Fatal(err)
	}
	text := joinRequestText(w.items)
	if !strings.Contains(text, "PROCESS_REPORT") {
		t.Fatalf("final request lost the retained execution input: %q", text)
	}
	requireOnce(t, text, "source=")
	requireOnce(t, text, execution)
}

func TestExecutionEventStoredImageReplayAndCompaction(t *testing.T) {
	t.Parallel()
	const (
		execution   = "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV"
		storageKey  = "chat/shot.png"
		resolvedURL = "https://example.invalid/shot.png"
	)
	s := switchStep()
	s.profile.Model.SupportsVision = new(true)
	event := domain.ImEventPayload{
		Source: "execution", EventID: execution,
		Parts: []domain.MessagePart{
			{Type: domain.MessagePartTypeText, Text: "inspect"},
			{Type: domain.MessagePartTypeImage, MIMEType: "image/png", Name: "shot.png", StorageKey: storageKey},
		},
	}
	if keys := messageMediaKeys(event); len(keys) != 1 || keys[2] != storageKey {
		t.Fatalf("messageMediaKeys = %v, want storage key on part 2", keys)
	}
	calls := 0
	s.Owner.Spec.ResolveMedia = func(_ context.Context, _ uuid.UUID, keys []string) (map[string]string, error) {
		calls++
		if !slices.Equal(keys, []string{storageKey}) {
			t.Fatalf("resolved keys = %v", keys)
		}
		return map[string]string{storageKey: resolvedURL}, nil
	}
	w, err := s.projectResolved(t.Context(), replayInput{records: appendReplayGroup(t, nil, event)})
	if err != nil || calls != 1 {
		t.Fatalf("replay: calls=%d, %v", calls, err)
	}
	msg, ok := w.items[0].(llm.MessageItem)
	if !ok || len(msg.Parts) != 3 || msg.Parts[0].Type != llm.ContentPartTypeText ||
		!strings.Contains(msg.Parts[0].Text, `source="execution"`) || !strings.Contains(msg.Parts[0].Text, execution) ||
		msg.Parts[1].Text != "inspect" || msg.Parts[2].URL != resolvedURL || msg.Parts[2].Data != "" {
		t.Fatalf("unexpected replay parts: %#v", w.items[0])
	}
	text := joinMessageText(msg)
	requireOnce(t, text, "source=")
	requireOnce(t, text, execution)

	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	rows := appendReplayGroup(t,
		appendReplayGroup(t, nil, event),
		domain.AssistantFinalPayload{Parts: replayText("done")},
		domain.CompletedSuccessPayload{}, log,
	)
	point := freshHandoff(t, s, rows)
	leaf := point.Prefix.Items[0]
	if leaf.Kind != domain.PayloadTypeImEvent || leaf.StorageKeys[2] != storageKey || len(leaf.Parts) != 3 ||
		leaf.Parts[2].Type != llm.ContentPartTypeImageURL || leaf.Parts[2].URL != "" {
		t.Fatalf("compacted execution attachment lost its key: %+v", leaf)
	}
	saved := appendReplayGroup(t, rows, point)[len(rows):]
	s.Checkpoint = saved[0]
	s.Session.HeadCommitIndex = saved[0].CommitIndex
	compacted, err := s.projectResolved(t.Context(), replayInput{records: saved})
	if err != nil || calls != 2 {
		t.Fatalf("compacted replay: calls=%d, %v", calls, err)
	}
	quoted, ok := compacted.items[0].(llm.MessageItem)
	if !ok || len(quoted.Parts) != 5 || quoted.Parts[3].Type != llm.ContentPartTypeImageURL || quoted.Parts[3].URL != resolvedURL ||
		quoted.Parts[3].Data != "" || quoted.Parts[4].Type != llm.ContentPartTypeText {
		t.Fatalf("unexpected compacted parts: %#v", compacted.items[0])
	}
	quotedText := joinMessageText(quoted)
	requireOnce(t, quotedText, "source=")
	requireOnce(t, quotedText, execution)
}
