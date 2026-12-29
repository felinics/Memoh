package turncontrol

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

func TestSubagentNotificationSystemControlRoundTrip(t *testing.T) {
	t.Parallel()
	for _, kind := range []domain.SubagentNotificationKind{
		domain.SubagentNotificationKindCreated,
		domain.SubagentNotificationKindCompleted,
		domain.SubagentNotificationKindAsk,
	} {
		ctrl, err := NewSubagentNotificationControl("subagent_test:"+string(kind), string(kind))
		if err != nil {
			t.Fatalf("NewSubagentNotificationControl(%s): %v", kind, err)
		}
		tc, reason, err := EncodeSystemControl(ctrl)
		if err != nil {
			t.Fatalf("EncodeSystemControl(%s): %v", kind, err)
		}
		if reason != domain.WakeupReasonSteer {
			t.Fatalf("reason = %q, want %q", reason, domain.WakeupReasonSteer)
		}
		decoded, ok, err := DecodeSystemControl(tc)
		if err != nil || !ok || decoded.SubagentNotification == nil {
			t.Fatalf("DecodeSystemControl(%s): ok=%v err=%v decoded=%+v", kind, ok, err, decoded)
		}
		if decoded.SubagentNotification.SourceEventID != "subagent_test:"+string(kind) || decoded.SubagentNotification.Kind != string(kind) {
			t.Fatalf("decoded mismatch: %+v", decoded.SubagentNotification)
		}
	}
	if _, err := NewSubagentNotificationControl("id", "unknown_kind"); err == nil {
		t.Fatal("expected invalid subagent notification kind to fail validation")
	}
}
