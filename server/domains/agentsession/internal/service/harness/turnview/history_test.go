package turnview

import (
	"encoding/json/jsontext"
	"reflect"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestAnchorContentDistinctEventModeling(t *testing.T) {
	t.Parallel()
	childID := public.NewSessionID()

	t.Run("schedule event never becomes user message", func(t *testing.T) {
		t.Parallel()
		got := AnchorContent(domain.CommitRecord{
			SourceEventID: "schedule:sched-1:fire:1",
			Payload: domain.SchedulePayload{
				ScheduleID:  "sched-1",
				Description: "Morning report",
				Message:     "Generate daily metrics",
			},
		})
		if _, isUser := got.(op.UserMessage); isUser {
			t.Fatalf("schedule event was misprojected as UserMessage: %#v", got)
		}
		want := op.ScheduleEvent{
			ScheduleID:  "sched-1",
			Description: "Morning report",
			Message:     "Generate daily metrics",
		}
		if got != want {
			t.Fatalf("AnchorContent(SchedulePayload) = %#v, want %#v", got, want)
		}
	})

	t.Run("external im event never becomes user message", func(t *testing.T) {
		t.Parallel()
		got := AnchorContent(domain.CommitRecord{
			Payload: domain.ImEventPayload{
				Source:   "slack",
				EventID:  "evt-42",
				Parts:    []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "deploy finished"}},
				Metadata: jsontext.Value(`{"secret":"never-leak"}`),
			},
		})
		if _, isUser := got.(op.UserMessage); isUser {
			t.Fatalf("external event was misprojected as UserMessage: %#v", got)
		}
		want := op.ExternalEvent{Source: "slack", EventID: "evt-42", Text: "deploy finished"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("AnchorContent(ImEventPayload) = %#v, want %#v", got, want)
		}
	})

	t.Run("external event keeps attachments", func(t *testing.T) {
		t.Parallel()
		got := AnchorContent(domain.CommitRecord{
			Payload: domain.ImEventPayload{
				Source:  "execution",
				EventID: "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV",
				Parts: []domain.MessagePart{
					{Type: domain.MessagePartTypeText, Text: "inspect"},
					{Type: domain.MessagePartTypeImage, MIMEType: "image/png", Name: "shot.png", StorageKey: "chat/shot.png", Metadata: jsontext.Value(`{"size_bytes":42,"detail":"high"}`)},
				},
			},
		})
		want := op.ExternalEvent{
			Source: "execution", EventID: "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV", Text: "inspect",
			Attachments: []op.Attachment{{Kind: "image", MIMEType: "image/png", Name: "shot.png", StorageKey: "chat/shot.png", SizeBytes: 42, Detail: "high"}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("AnchorContent(ImEventPayload) = %#v, want %#v", got, want)
		}
	})

	t.Run("subagent events project distinct kinds", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			payload domain.CommitPayload
			want    op.SubagentEvent
		}{
			{
				payload: domain.SubagentCreatedPayload{SubagentID: childID, ChildName: "reviewer", Role: "audit", Prompt: "private"},
				want:    op.SubagentEvent{Kind: op.SubagentEventCreated, SubagentID: childID.String(), ChildName: "reviewer", Role: "audit"},
			},
			{
				payload: domain.SubagentCompletedPayload{SubagentID: childID, Outcome: domain.CompletionOutcomeSuccess, Summary: "all checks passed"},
				want:    op.SubagentEvent{Kind: op.SubagentEventCompleted, SubagentID: childID.String(), Summary: "all checks passed"},
			},
			{
				payload: domain.SubagentCompletedPayload{SubagentID: childID, Outcome: domain.CompletionOutcomeFailure, Summary: "tests failed"},
				want:    op.SubagentEvent{Kind: op.SubagentEventFailed, SubagentID: childID.String(), Summary: "tests failed"},
			},
			{
				payload: domain.SubagentAskPayload{SubagentID: childID, AskID: 7, Questions: jsontext.Value(`[]`)},
				want:    op.SubagentEvent{Kind: op.SubagentEventAsk, SubagentID: childID.String(), AskID: 7},
			},
		}
		for _, tc := range cases {
			got := AnchorContent(domain.CommitRecord{Payload: tc.payload})
			if got != tc.want {
				t.Fatalf("AnchorContent(%T) = %#v, want %#v", tc.payload, got, tc.want)
			}
		}
	})

	t.Run("compaction rejected projects dedicated event", func(t *testing.T) {
		t.Parallel()
		got := AnchorContent(domain.CommitRecord{
			Payload: domain.CompactionRejectedPayload{Reason: "provider does not support manual compaction"},
		})
		want := op.CompactionRejected{Reason: "provider does not support manual compaction"}
		if got != want {
			t.Fatalf("AnchorContent(CompactionRejectedPayload) = %#v, want %#v", got, want)
		}
	})
}

func TestWorkEventContent(t *testing.T) {
	t.Parallel()
	exitZero := int32(0)
	cases := []struct {
		payload domain.CommitPayload
		want    op.WorkEvent
	}{
		{
			payload: domain.ExecutionUpdatedPayload{
				WorkspaceID: "ws_private",
				ExecutionID: "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV",
				Status:      "finished",
				ExitCode:    &exitZero,
				Output:      "private stdout",
			},
			want: op.WorkEvent{
				Kind:        op.WorkEventExecutionUpdated,
				ExecutionID: "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV",
				Status:      "finished",
				ExitCode:    &exitZero,
			},
		},
		{
			payload: domain.DynamicEventObservedPayload{
				EventID: "terminal:1:2:exited",
				Payload: jsontext.Value(`{"private":true}`),
			},
			want: op.WorkEvent{
				Kind:    op.WorkEventDynamicEventObserved,
				EventID: "terminal:1:2:exited",
			},
		},
		{
			payload: domain.AwaitTimedOutPayload{
				CallID:   "call_1",
				EventIDs: []string{"ev_1", "ev_2"},
				Message:  "waiting for build",
			},
			want: op.WorkEvent{
				Kind:     op.WorkEventAwaitTimedOut,
				EventIDs: []string{"ev_1", "ev_2"},
				Message:  "waiting for build",
			},
		},
	}
	for _, tc := range cases {
		got := WorkEventContent(tc.payload)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("WorkEventContent(%T) = %#v, want %#v", tc.payload, got, tc.want)
		}
	}
}
