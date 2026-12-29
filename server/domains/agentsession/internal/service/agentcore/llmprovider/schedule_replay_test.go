package llmprovider

import (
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
