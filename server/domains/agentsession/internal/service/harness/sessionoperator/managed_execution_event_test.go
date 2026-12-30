package sessionoperator

import (
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestManagedExecutionEventProjection(t *testing.T) {
	t.Parallel()
	execution := workspace.NewExecutionID().String()
	image := domain.MessagePart{Type: domain.MessagePartTypeImage, MIMEType: "image/png", Name: "shot.png", StorageKey: "chat/shot"}
	text := domain.MessagePart{Type: domain.MessagePartTypeText, Text: "process report"}
	const suffix = "...[truncated]"
	prefix := strings.Repeat("x", managedMaxFieldBytes-len(suffix)-1)
	long := domain.MessagePart{Type: domain.MessagePartTypeText, Text: prefix + strings.Repeat("\u00e9", 32)}
	for _, tc := range []struct {
		name, message string
		parts         []domain.MessagePart
	}{
		{"text", text.Text, []domain.MessagePart{text}},
		{"truncated", prefix + suffix, []domain.MessagePart{long}},
		{"text and attachment", text.Text, []domain.MessagePart{text, image}},
		{"attachment only", "", []domain.MessagePart{image}},
	} {
		commit := domain.CommitRecord{
			CommitIndex: 2, PartIndex: 1, CommitType: domain.CommitTypeIndexEventSteerImEvent,
			SourceEventID: uuid.NewV7().String(),
			Payload:       domain.ImEventPayload{Source: "execution", EventID: execution, Parts: tc.parts},
		}
		// The position identifies the item. Only the nested event carries the execution ID.
		want := managedRecord{
			Pos:        &managedPosition{CommitIndex: 2, PartIndex: 1},
			CommitType: op.HistoryIndexEventSteerImEvent,
			Event:      &managedEvent{Kind: "im_event", Source: "execution", EventID: execution, Message: tc.message},
		}
		if read := managedCommitRecord(commit); !reflect.DeepEqual(read, &want) {
			t.Errorf("%s: read projection = %+v, want %+v", tc.name, read, want)
		}
		if index := managedRecordView(observeRecord(commit)); !reflect.DeepEqual(index, want) {
			t.Errorf("%s: index projection = %+v, want %+v", tc.name, index, want)
		}
	}
}
