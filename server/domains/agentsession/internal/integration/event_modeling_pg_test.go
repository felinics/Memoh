package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"reflect"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestEventCommitSubtypesAndProjectionPG(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	svc := sessionoperator.New(pools.App, st, nil, nil, nil)

	childID := public.NewSessionID()
	exitZero := int32(0)
	userMsgID := uuid.NewV7().String()
	ws := seedWorkGroups(t, pools.App, st, [][]domain.CommitPayload{
		{
			domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-5"},
			domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "real user prompt"}}},
		},
		{
			domain.SchedulePayload{ScheduleID: "sched-42", Description: "Hourly digest", Message: "Check system health"},
		},
		{
			domain.ExecutionUpdatedPayload{WorkspaceID: "ws_1", ExecutionID: "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV", Status: "finished", ExitCode: &exitZero, Output: "secret stdout"},
			domain.DynamicEventObservedPayload{EventID: "terminal:1:2:exited", Payload: jsontext.Value(`{"secret":"hidden"}`)},
			domain.AwaitTimedOutPayload{CallID: "call-1", EventIDs: []string{"ev-1"}, Message: "build wait"},
		},
		{
			domain.ImEventPayload{Source: "feishu", EventID: "msg-9", Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "ping from webhook"}}},
			domain.SubagentCreatedPayload{SubagentID: childID, ChildName: "verifier", Role: "qa", Prompt: "private brief"},
			domain.SubagentAskPayload{SubagentID: childID, AskID: 3, Questions: jsontext.Value(`[]`)},
			domain.SubagentCompletedPayload{SubagentID: childID, Outcome: domain.CompletionOutcomeSuccess, Summary: "verified"},
			domain.CompactionRejectedPayload{Reason: "window too small"},
		},
		{
			domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "all handled"}}},
			domain.CompletedSuccessPayload{},
		},
	})

	// Verify fine-grained commit_type values persisted in PostgreSQL.
	var storedTypes []string
	err := pools.App.WithinTenantRead(t.Context(), ws.tenant, func(ctx context.Context, r db.Reader) error {
		records, listErr := st.ListCommitsRange(ctx, r, store.ListCommitsRangeParams{
			TenantID: ws.tenant, SessionID: ws.sessionID,
		})
		if listErr != nil {
			return listErr
		}
		for _, rec := range records {
			storedTypes = append(storedTypes, string(rec.CommitType))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ListCommitsRange: %v", err)
	}
	wantTypes := []string{
		string(domain.CommitTypeSnapshotLlmSettings),
		string(domain.CommitTypeIndexEventSteerUserMessage),
		string(domain.CommitTypeIndexEventSteerSchedule),
		string(domain.CommitTypeWorkEventExecutionUpdated),
		string(domain.CommitTypeWorkEventDynamicEventObserved),
		string(domain.CommitTypeWorkEventAwaitTimedOut),
		string(domain.CommitTypeIndexEventSteerImEvent),
		string(domain.CommitTypeIndexEventNoSteerSubagentCreated),
		string(domain.CommitTypeIndexEventSteerSubagentAsk),
		string(domain.CommitTypeIndexEventSteerSubagentCompleted),
		string(domain.CommitTypeIndexEventNoSteerCompactionRejected),
		string(domain.CommitTypeAssistantMessageFinal),
		string(domain.CommitTypeCompletedSuccess),
	}
	if !reflect.DeepEqual(storedTypes, wantTypes) {
		t.Fatalf("stored commit_types:\ngot:  %v\nwant: %v", storedTypes, wantTypes)
	}

	// Verify coarse legacy filter expands to match all fine-grained subtypes.
	var steerCount, workEventCount int64
	err = pools.App.WithinTenantRead(t.Context(), ws.tenant, func(ctx context.Context, r db.Reader) error {
		var countErr error
		steerCount, countErr = st.CountCommitsInRange(ctx, r, store.CountCommitsParams{
			TenantID: ws.tenant, SessionID: ws.sessionID,
			Range: store.CommitRange{CommitTypes: []domain.CommitType{domain.CommitTypeIndexEventSteer}},
		})
		if countErr != nil {
			return countErr
		}
		workEventCount, countErr = st.CountCommitsInRange(ctx, r, store.CountCommitsParams{
			TenantID: ws.tenant, SessionID: ws.sessionID,
			Range: store.CommitRange{CommitTypes: []domain.CommitType{domain.CommitTypeWorkEvent}},
		})
		return countErr
	})
	if err != nil {
		t.Fatalf("CountCommitsInRange: %v", err)
	}
	if steerCount != 5 || workEventCount != 3 {
		t.Fatalf("expanded counts = (steer=%d, workEvent=%d), want (5, 3)", steerCount, workEventCount)
	}

	// Verify DB check constraint rejects cross-subtype mismatch and allows legacy coarse rows.
	rawTx, err := pools.App.RawPool().Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawTx.Rollback(t.Context()) }()
	if _, err = rawTx.Exec(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, ws.tenant.String()); err != nil {
		t.Fatal(err)
	}
	if _, err = rawTx.Exec(t.Context(), `SAVEPOINT bad_subtype`); err != nil {
		t.Fatal(err)
	}
	_, mismatchErr := rawTx.Exec(t.Context(), `
		INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload)
		VALUES ($1, $2, $3, 99, 0, 'IndexEvent.Steer.UserMessage', '{"type":"IndexEvent.Steer.Schedule","schedule_id":"s","message":"m"}'::jsonb)`,
		uuid.NewV7(), ws.tenant, ws.sessionID.UUID(),
	)
	if mismatchErr == nil {
		t.Fatal("expected DB check constraint to reject mismatched subtype commit_type and payload.type")
	}
	if _, err = rawTx.Exec(t.Context(), `ROLLBACK TO SAVEPOINT bad_subtype`); err != nil {
		t.Fatal(err)
	}
	// Legacy coarse row inserted with IndexEvent.Steer + Schedule payload remains valid and readable.
	if _, err = rawTx.Exec(t.Context(), `
		INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at)
		VALUES ($1, $2, $3, 6, 0, 'IndexEvent.Steer', '{"type":"IndexEvent.Steer.Schedule","schedule_id":"legacy-1","message":"legacy fire"}'::jsonb, $4, $5)`,
		uuid.NewV7(), ws.tenant, ws.sessionID.UUID(), userMsgID, time.Now().UTC(),
	); err != nil {
		t.Fatalf("legacy coarse row insert failed: %v", err)
	}
	if err = rawTx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Verify GetConversation projects every event distinctly and never turns non-user events into op.UserMessage.
	conv, err := svc.GetConversation(ws.ctx, ws.tenant, ws.actor, op.ConversationRequest{
		ConversationID:  ws.conversation,
		IncludeOpenWork: true,
	})
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	var userCount, scheduleCount, externalCount, subagentCount, compactionRejectedCount int
	var workGroup *op.WorkGroup
	for _, item := range conv.Items {
		switch v := item.Content.(type) {
		case op.UserMessage:
			userCount++
			if v.Text != "real user prompt" {
				t.Fatalf("unexpected UserMessage in conversation: %+v", v)
			}
		case op.ScheduleEvent:
			scheduleCount++
		case op.ExternalEvent:
			externalCount++
		case op.SubagentEvent:
			subagentCount++
		case op.CompactionRejected:
			compactionRejectedCount++
		case op.WorkGroup:
			wg := v
			workGroup = &wg
		}
	}
	if userCount != 1 || scheduleCount != 2 || externalCount != 1 || subagentCount != 3 || compactionRejectedCount != 1 {
		t.Fatalf("projected counts = (user=%d, schedule=%d, external=%d, subagent=%d, compactionRejected=%d), want (1, 2, 1, 3, 1)",
			userCount, scheduleCount, externalCount, subagentCount, compactionRejectedCount)
	}
	if workGroup == nil || workGroup.EventCount != 3 {
		t.Fatalf("workGroup = %+v, want EventCount=3", workGroup)
	}

	// Expand work group and verify all 3 Work.Event subtypes are projected cleanly without leaking private fields.
	workPage, err := svc.GetChatWork(ws.ctx, ws.tenant, ws.actor, op.WorkRequest{
		ConversationID:      ws.conversation,
		ExpectedRevertClock: conv.State.RevertClock,
		First:               workGroup.First,
		Last:                workGroup.Last,
	})
	if err != nil {
		t.Fatalf("GetChatWork: %v", err)
	}
	wantWork := []op.WorkEvent{
		{Kind: op.WorkEventExecutionUpdated, ExecutionID: "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV", Status: "finished", ExitCode: &exitZero},
		{Kind: op.WorkEventDynamicEventObserved, EventID: "terminal:1:2:exited"},
		{Kind: op.WorkEventAwaitTimedOut, EventIDs: []string{"ev-1"}, Message: "build wait"},
	}
	if len(workPage.Items) != len(wantWork) {
		t.Fatalf("workPage items = %d, want %d", len(workPage.Items), len(wantWork))
	}
	for i, want := range wantWork {
		got, ok := workPage.Items[i].Content.(op.WorkEvent)
		if !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("workPage[%d] = %#v, want %#v", i, workPage.Items[i].Content, want)
		}
	}
}
