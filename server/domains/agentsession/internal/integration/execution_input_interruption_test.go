package integration_test

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestExecutionInputInterruptsWaits(t *testing.T) {
	t.Parallel()
	seen := make(chan string, 1)
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil,
		runner.WithWorkspaceOperations(&claimingExecutionConnector{}),
		runner.WithExecutionWaitScheduler(func(context.Context, db.WriteTx, uuid.UUID, public.SessionID, domain.PendingToolCall) error {
			return nil
		}),
	)
	origin, target := uuid.NewV7().String(), uuid.NewV7().String()
	sender := workspace.NewExecutionID().String()
	ws := workspace.NewWorkspaceID().String()
	seedExecutionSession(t, h, origin, sender, ws)
	models.steps = []scriptedModelStep{
		stepOutput(llm.FinishReasonToolCalls,
			toolCallEvent("watch", domain.AwaitEventToolName, h.askArgs(target, 1, "event", 120)),
			toolCallEvent("start", "spawn_script", `{"script":"sleep 30","name":"Wait for script","yield_time_ms":30000}`),
		),
		recordModelInput(t, seen, "handled"),
	}
	h.operator.WithWorkspaceBindingCheck(func(context.Context, workspace.WorkspaceID) error { return nil })
	owner := uuid.NewV7().String()
	if _, err := h.operator.SubmitControl(h.customerCtx, op.Submission{
		TenantID: h.tenantID, ActorID: h.actorID, ConversationID: target, MessageID: owner,
		Action: &op.InputCommand{
			ProviderID: h.providerID, Model: "mock-model", Text: "wait",
			WorkspaceID: &ws, WorkingDirectory: new("project"),
		},
	}); err != nil {
		t.Fatal(err)
	}
	_, state := h.waitState(target, "event and script waits", func(s domain.Session, st domain.AgentState) bool {
		if st.Stage == domain.StateStageCompletedFailure {
			t.Fatalf("wait failed: %+v", h.recordsOfType(target, domain.CommitTypeCompletedFailure))
		}
		return s.TurnOpen && st.Stage == domain.StateStageAwaitPending && len(st.PendingCalls) == 2
	})
	ctx, cancel := context.WithTimeout(h.customerCtx, 10*time.Second)
	defer cancel()
	waitUntilCallParked(ctx, t, h.turns, store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(target)}, owner)
	script := state.PendingCalls[1].ExecutionID
	if script == "" || script == sender {
		t.Fatalf("expected a separate running script, got %q", script)
	}

	managed, caller := managedExecutionCaller(t, h, origin, sender, ws)
	msg := uuid.NewV7().String()
	if _, err := h.operator.ManagedCommand(managed, caller, op.ManagedRequest{
		Path: "agent submit", Target: target, MessageID: msg, Message: "PROCESS_UPDATE",
	}); err != nil {
		t.Fatal(err)
	}
	body := awaitModelInput(t, seen, "interrupted waits")
	if !strings.Contains(body, sender) || strings.Count(body, "execution_input") != 2 || strings.Contains(body, "user_input") {
		t.Errorf("model input misidentified interruption: %s", body)
	}
	settled := h.settlement(target, "interrupted", "interrupted")
	if !slices.Equal(settled[0].Events, []string{mustAskEventID(t, h.sessionID(target), 1).String()}) {
		t.Errorf("event wait targets changed: %v", settled[0].Events)
	}
	requireManagedInput(t, h, target, msg, sender, "PROCESS_UPDATE")

	streamed := make(map[string]op.Tool)
	if _, err := h.operator.WatchTurn(ctx, h.tenantID, h.actorID, target, owner, "", func(ev op.Event) error {
		if tool, ok := ev.Content.(op.Tool); ok && tool.ResultJSON != "" {
			streamed[tool.InstanceID] = tool
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tools := h.listCompletedTools(target)
	if len(tools) != 2 || len(streamed) != 2 {
		t.Fatalf("expected two interrupted waits, got %+v and %+v", tools, streamed)
	}
	for i, tool := range tools {
		call := state.PendingCalls[i]
		if tool.Call.InstanceID != call.InstanceID || tool.SettlementKind != domain.SettlementInterrupted {
			t.Errorf("incorrect settlement for %s: %s", call.InstanceID, tool.Result.Output)
		}
		visible := streamed[call.InstanceID]
		if !visible.IsError || visible.TimeoutAt != nil {
			t.Errorf("expected a settled interruption: %+v", visible)
		}
		for _, raw := range []string{string(tool.Result.Output), visible.ResultJSON} {
			var result struct {
				Status      string `json:"status"`
				Reason      string `json:"reason"`
				Message     string `json:"message"`
				ExecutionID string `json:"execution_id"`
			}
			if err := json.Unmarshal([]byte(raw), &result); err != nil || result.Status != "interrupted" || result.Reason != "execution_input" ||
				!strings.Contains(result.Message, "execution") || strings.Contains(result.Message, "user") ||
				result.ExecutionID != call.ExecutionID {
				t.Errorf("interruption misidentified input or waited script: %s, %v", raw, err)
			}
		}
	}
}
