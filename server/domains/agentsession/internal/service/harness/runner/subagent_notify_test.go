package runner

import (
	"encoding/json/v2"
	"slices"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

func TestResolveWaitResultsRetainsEventAndDedupesCompletionSources(t *testing.T) {
	t.Parallel()
	child := public.NewSessionID()
	eventID, err := eventbuspub.SessionCompleted(child)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := domain.EncodeAwaitMeta(domain.AwaitMeta{EventIDs: []string{eventID.String()}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	occurredAt := now.Add(-5 * time.Second)
	later := now.Add(time.Minute)
	srcA := "completion:" + child.String() + ":0:" + domain.NewCommitID().String()
	srcB := "completion:" + child.String() + ":1:" + domain.NewCommitID().String()
	evA := &domain.DynamicEvent{
		EventID:            eventID.String(),
		OccurredAt:         &occurredAt,
		CompletionSourceID: srcA,
		Payload:            []byte(`{"outcome":"failure","commit_index":9}`),
	}
	evB := &domain.DynamicEvent{
		EventID:            eventID.String(),
		OccurredAt:         &occurredAt,
		CompletionSourceID: srcB,
		Payload:            []byte(`{"outcome":"success","commit_index":12}`),
	}
	waits := []pendingWait{
		{call: domain.PendingToolCall{InstanceID: "timer", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &later}},
		{call: domain.PendingToolCall{InstanceID: "first", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &now, AwaitMeta: meta}, meta: domain.AwaitMeta{EventIDs: []string{eventID.String()}}, event: evA},
		{call: domain.PendingToolCall{InstanceID: "dup", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &later, AwaitMeta: meta}, meta: domain.AwaitMeta{EventIDs: []string{eventID.String()}}, event: evA},
		{call: domain.PendingToolCall{InstanceID: "second", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &later, AwaitMeta: meta}, meta: domain.AwaitMeta{EventIDs: []string{eventID.String()}}, event: evB},
	}

	decisions := resolveWaitResults(waits, -1, now)
	if len(decisions) != 4 {
		t.Fatalf("got %d decisions, want 4", len(decisions))
	}
	if decisions[0].event != nil {
		t.Fatalf("timer wait should not attach an event: %+v", decisions[0].event)
	}
	if decisions[1].event != evA || decisions[2].event != evA || decisions[3].event != evB {
		t.Fatal("decisions did not retain exact bound DynamicEvent pointers")
	}
	var out struct {
		Status     string    `json:"status"`
		EventID    string    `json:"event_id"`
		OccurredAt time.Time `json:"occurred_at"`
		Payload    struct {
			Outcome     string `json:"outcome"`
			CommitIndex int64  `json:"commit_index"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(decisions[1].resultAt(now).Output, &out); err != nil {
		t.Fatal(err)
	}
	if out.Status != "event_occurred" || out.EventID != eventID.String() || !out.OccurredAt.Equal(occurredAt) ||
		out.Payload.Outcome != "failure" || out.Payload.CommitIndex != 9 {
		t.Fatalf("unexpected resolved event payload: %+v", out)
	}
	gotSources := collectCompletionSources(decisions)
	wantSources := []string{srcA, srcB}
	if !slices.Equal(gotSources, wantSources) {
		t.Fatalf("collectCompletionSources = %v, want %v", gotSources, wantSources)
	}
}

func TestPrepareSubagentCompletionWaitLegacyAndDisabled(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	child := public.NewSessionID()
	evID, err := eventbuspub.SessionCompleted(child)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := domain.EncodeAwaitMeta(domain.AwaitMeta{EventIDs: []string{evID.String()}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Minute)
	safe := domain.AgentState{
		Stage: domain.StateStageAwaitPending,
		PendingCalls: []domain.PendingToolCall{{
			InstanceID: "w1", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &now, AwaitMeta: meta,
		}},
	}
	if got := matchingCompletionWaitIndices(safe, evID.String()); !slices.Equal(got, []int{0}) {
		t.Fatalf("matchingCompletionWaitIndices = %v, want [0]", got)
	}
	var tr turn
	// Unparseable legacy source IDs must never synthesize EventBus wait settlements.
	prep, err := tr.prepareSubagentCompletionWait(ctx, domain.Session{}, safe, turncontrol.SubagentNotificationControl{
		Kind: string(domain.SubagentNotificationKindCompleted), SourceEventID: "legacy:invalid",
	})
	if err != nil || prep.kind != subagentWaitNone || len(prep.decisions) != 0 {
		t.Fatalf("legacy source prep = (%+v, %v), want none", prep, err)
	}
	// When the events database is disabled, completion notifications stay ordinary steers.
	validNotif := "subagent_completed:" + child.String() + ":0:" + domain.NewCommitID().String()
	prep, err = tr.prepareSubagentCompletionWait(ctx, domain.Session{}, safe, turncontrol.SubagentNotificationControl{
		Kind: string(domain.SubagentNotificationKindCompleted), SourceEventID: validNotif,
	})
	if err != nil || prep.kind != subagentWaitNone || len(prep.decisions) != 0 {
		t.Fatalf("disabled events prep = (%+v, %v), want none", prep, err)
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
