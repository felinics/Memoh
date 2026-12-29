package runner

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

func TestSubagentCompletionWakesMatchingBatch(t *testing.T) {
	t.Parallel()
	child := public.NewSessionID()
	event, err := eventbuspub.SessionCompleted(child)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := domain.EncodeAwaitMeta(domain.AwaitMeta{EventIDs: []string{event.String()}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	later := now.Add(time.Minute)
	safe := domain.AgentState{Stage: domain.StateStageAwaitPending, PendingCalls: []domain.PendingToolCall{
		{InstanceID: "timer", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &later},
		{InstanceID: "first", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &now, AwaitMeta: meta},
		{InstanceID: "due", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &now},
		{InstanceID: "second", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &later, AwaitMeta: meta},
	}}
	comp := domain.SubagentCompletedPayload{
		SubagentID: child, CompletionEventID: event.String(), Outcome: domain.CompletionOutcomeFailure,
	}
	waits := subagentCompletionWaits(safe, comp)
	got := subagentCompletionSettlements(waits, now)
	want := []string{"interrupted", "event_occurred", "timed_out", "event_occurred"}
	if len(got) != len(want) {
		t.Fatalf("got %d settlements, want %d", len(got), len(want))
	}
	for i, st := range got {
		var result struct {
			Status  string `json:"status"`
			EventID string `json:"event_id"`
		}
		if err := json.Unmarshal(st.Result.Output, &result); err != nil {
			t.Fatal(err)
		}
		if st.ExpectedCall.InstanceID != safe.PendingCalls[i].InstanceID || result.Status != want[i] {
			t.Fatalf("settlement %d: %s = %s", i, st.ExpectedCall.InstanceID, st.Result.Output)
		}
		if want[i] == "event_occurred" && result.EventID != event.String() {
			t.Fatalf("wait %d received the wrong event: %s", i, st.Result.Output)
		}
	}
	comp.CompletionEventID = "unrelated"
	if subagentCompletionWaits(safe, comp) != nil || subagentCompletionWaits(safe, domain.SubagentAskPayload{}) != nil {
		t.Fatal("unmatched input should use normal steering, not a completion result")
	}
}

func TestSubagentControlEligibility(t *testing.T) {
	t.Parallel()
	for _, kind := range []domain.SubagentNotificationKind{
		domain.SubagentNotificationKindCreated, domain.SubagentNotificationKindCompleted, domain.SubagentNotificationKindAsk,
	} {
		ctrl, err := turncontrol.NewSubagentNotificationControl("test:"+string(kind), string(kind))
		if err != nil {
			t.Fatal(err)
		}
		c, _, err := turncontrol.EncodeSystemControl(ctrl)
		if err != nil {
			t.Fatal(err)
		}
		for _, stage := range []domain.StateStage{domain.StateStageToolPending, domain.StateStageAwaitPending} {
			_, eligible, err := nextEligibleControl(domain.AgentState{Stage: stage}, []store.TurnControl{c})
			want := stage == domain.StateStageAwaitPending || kind == domain.SubagentNotificationKindCreated
			if err != nil || eligible != want {
				t.Fatalf("%s in %s: eligible=%v, want %v, err=%v", kind, stage, eligible, want, err)
			}
		}
	}
}
