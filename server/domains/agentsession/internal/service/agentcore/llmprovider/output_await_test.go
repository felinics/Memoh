package llmprovider

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestPendingCallAwaitAdmissionPinning(t *testing.T) {
	t.Parallel()

	sess := public.NewSessionID()
	askEv, err := eventbuspub.AskAnswered(sess, 1)
	if err != nil {
		t.Fatalf("AskAnswered: %v", err)
	}

	// 1. Valid timer-only await_event is always classified as PendingCallKindAwaitEvent even when dynamic waits are disabled/draining.
	timerCall := pendingCall(llm.ToolCallItem{
		ID:        "fc_timer",
		CallID:    "call_timer",
		Name:      domain.AwaitEventToolName,
		Arguments: jsontext.Value(`{"message":"wait 10s","timeout":10}`),
	}, 0, false)
	if timerCall.Kind != domain.PendingCallKindAwaitEvent || timerCall.TimeoutAt != nil || timerCall.TimeoutDuration != 10*time.Second {
		t.Fatalf("timer-only await call = %+v, want an unanchored ten-second timeout", timerCall)
	}

	// 2. Valid dynamic await_event with acceptNewDynamicWaits=true is classified as PendingCallKindAwaitEvent.
	dynArgs := jsontext.Value(fmt.Sprintf(`{"events":[%q],"message":"wait ask","timeout":30}`, askEv.String()))
	admitted := pendingCall(llm.ToolCallItem{
		ID:        "fc_dyn_ok",
		CallID:    "call_dyn_ok",
		Name:      domain.AwaitEventToolName,
		Arguments: dynArgs,
	}, 1, true)
	if admitted.Kind != domain.PendingCallKindAwaitEvent || admitted.TimeoutAt != nil || admitted.TimeoutDuration != 30*time.Second {
		t.Fatalf("admitted dynamic await call = %+v, want PendingCallKindAwaitEvent", admitted)
	}
	meta, err := domain.DecodeAwaitMeta(admitted.AwaitMeta)
	if err != nil || len(meta.EventIDs) != 1 || meta.EventIDs[0] != askEv.String() {
		t.Fatalf("admitted AwaitMeta = (%+v, %v), want [%s]", meta, err, askEv.String())
	}

	// 3. Valid dynamic await_event with acceptNewDynamicWaits=false (disabled or drain mode) stays
	// PendingCallKindTool without await fields, pinning deterministic rejection at commit time.
	rejected := pendingCall(llm.ToolCallItem{
		ID:        "fc_dyn_drain",
		CallID:    "call_dyn_drain",
		Name:      domain.AwaitEventToolName,
		Arguments: dynArgs,
	}, 2, false)
	if rejected.Kind != domain.PendingCallKindTool || rejected.TimeoutAt != nil || rejected.TimeoutDuration != 0 || len(rejected.AwaitMeta) != 0 {
		t.Fatalf("drain-rejected dynamic await call = %+v, want PendingCallKindTool with empty await fields", rejected)
	}
	if err := rejected.Validate(); err != nil {
		t.Fatalf("drain-rejected PendingToolCall.Validate(): %v", err)
	}

	// 4. Syntax-invalid await_event (including legacy event_ids) stays PendingCallKindTool.
	legacy := pendingCall(llm.ToolCallItem{
		ID:        "fc_legacy",
		CallID:    "call_legacy",
		Name:      domain.AwaitEventToolName,
		Arguments: jsontext.Value(fmt.Sprintf(`{"event_ids":[%q],"message":"old","timeout":30}`, askEv.String())),
	}, 3, true)
	if legacy.Kind != domain.PendingCallKindTool || legacy.TimeoutAt != nil || legacy.TimeoutDuration != 0 {
		t.Fatalf("legacy event_ids await call = %+v, want PendingCallKindTool", legacy)
	}
}
