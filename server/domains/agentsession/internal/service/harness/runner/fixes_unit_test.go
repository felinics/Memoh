package runner

import (
	"context"
	"encoding/json/jsontext"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
)

type recordingResumeMachine struct {
	domain.AgentStateMachine
	resumed []domain.ResumeReason
}

type mixedBatchMachine struct {
	domain.AgentStateMachine
	state        domain.AgentState
	events       []string
	completedCnt int
}

func TestProgressAccumulatorSeparatesStreamSequenceFromBudgetAnchor(t *testing.T) {
	t.Parallel()

	records := []domain.CommitRecord{
		// First request under M1 + executed tool call.
		{CommitIndex: 2, CommitType: domain.CommitTypeLogProviderRequest},
		{CommitIndex: 3, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{
			SettlementKind: domain.SettlementExecuted,
		}},
		// Follow-up M2 resets budget counters, never streamRequests.
		{CommitIndex: 4, CommitType: domain.CommitTypeIndexEventSteer, Payload: domain.UserMessagePayload{
			Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "follow up"}},
		}},
		// Request 2 under M2.
		{CommitIndex: 5, CommitType: domain.CommitTypeLogProviderRequest},
		// Cancelled tool without Resume in group (mixed batch) must NOT consume budget.
		{CommitIndex: 6, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{
			SettlementKind: domain.SettlementCancelled,
		}},
		// Interrupted await tool must NOT consume budget.
		{CommitIndex: 6, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{
			SettlementKind: domain.SettlementInterrupted,
		}},
		// Recovery resume must NOT reset budget.
		{CommitIndex: 7, CommitType: domain.CommitTypeResume, Payload: domain.ResumePayload{
			Reason: domain.ResumeReasonRecovery,
		}},
		// Handoff resume must NOT reset budget.
		{CommitIndex: 8, CommitType: domain.CommitTypeResume, Payload: domain.ResumePayload{
			Reason: domain.ResumeReasonHandoff,
		}},
		// Compaction request + summary must NOT count as generation and must NOT reset budget.
		{CommitIndex: 9, CommitType: domain.CommitTypeLogProviderRequest},
		{CommitIndex: 9, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionSummaryPayload{Summary: "summary"}},
		{CommitIndex: 9, CommitType: domain.CommitTypeResume, Payload: domain.ResumePayload{
			Reason: domain.ResumeReasonUserRequest,
		}},
		// Request 3 under M2 + executed error tool call (counts toward budget!).
		{CommitIndex: 10, CommitType: domain.CommitTypeLogProviderRequest},
		{CommitIndex: 11, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{
			Result:         domain.ToolResult{IsError: true, Output: jsontext.Value(`"boom"`)},
			SettlementKind: domain.SettlementExecuted,
		}},
	}

	var acc progressAccumulator
	acc.consumeRecords(records)

	if acc.streamRequests != 3 {
		t.Fatalf("streamRequests = %d, want 3", acc.streamRequests)
	}
	if acc.budgetRequests != 2 {
		t.Fatalf("budgetRequests = %d, want 2 (reset at M2, not at Recovery/Handoff/Compaction)", acc.budgetRequests)
	}
	if acc.budgetCalls != 1 {
		t.Fatalf("budgetCalls = %d, want 1 (only SettlementExecuted after M2)", acc.budgetCalls)
	}

	// Explicit user-requested Resume (non-compaction) DOES reset budget, keeping streamRequests intact.
	acc.consumeRecords([]domain.CommitRecord{
		{CommitIndex: 12, CommitType: domain.CommitTypeResume, Payload: domain.ResumePayload{
			Reason: domain.ResumeReasonUserRequest,
		}},
	})
	if acc.streamRequests != 3 || acc.budgetRequests != 0 || acc.budgetCalls != 0 {
		t.Fatalf("after UserRequest Resume: got %+v, want stream=3 budgetReq=0 budgetCalls=0", acc)
	}
}

func TestToolRequestIndexNeverReturnsZero(t *testing.T) {
	t.Parallel()

	var zero turn
	if got := zero.toolRequestIndex(); got != 1 {
		t.Fatalf("zero turn toolRequestIndex() = %d, want 1", got)
	}
	onlySeq := turn{requestIndex: 4}
	if got := onlySeq.toolRequestIndex(); got != 4 {
		t.Fatalf("requestIndex-only toolRequestIndex() = %d, want 4", got)
	}
}

func TestGroupExecutedStepsStructuredAndLegacyCompatibility(t *testing.T) {
	t.Parallel()

	// Multiple executed tools in one commit group are counted individually even if a later
	// cancelled tool sits in the same group.
	mixed := []domain.CommitRecord{
		{CommitIndex: 1, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{SettlementKind: domain.SettlementExecuted}},
		{CommitIndex: 1, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{SettlementKind: domain.SettlementExecuted, Result: domain.ToolResult{IsError: true}}},
		{CommitIndex: 1, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{SettlementKind: domain.SettlementCancelled}},
		{CommitIndex: 1, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{SettlementKind: domain.SettlementInterrupted}},
	}
	if reqs, calls := groupExecutedSteps(mixed); reqs != 0 || calls != 2 {
		t.Fatalf("mixed group = (%d, %d), want (0, 2)", reqs, calls)
	}

	// Standalone cancelled tool group without Resume (e.g. mixed ordinary+await batch recovery)
	// must NEVER consume tool budget.
	cancelledOnly := []domain.CommitRecord{
		{CommitIndex: 2, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{
			SettlementKind: domain.SettlementCancelled,
			Result:         domain.ToolResult{Output: jsontext.Value(`"custom localized text"`), IsError: true},
		}},
	}
	if reqs, calls := groupExecutedSteps(cancelledOnly); reqs != 0 || calls != 0 {
		t.Fatalf("cancelledOnly group = (%d, %d), want (0, 0)", reqs, calls)
	}

	// Legacy empty SettlementKind without Resume/CompletedFailure still counts as executed.
	legacyExec := []domain.CommitRecord{
		{CommitIndex: 3, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{}},
	}
	if _, calls := groupExecutedSteps(legacyExec); calls != 1 {
		t.Fatalf("legacy executed calls = %d, want 1", calls)
	}
	legacyCancelled := []domain.CommitRecord{
		{CommitIndex: 4, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{}},
		{CommitIndex: 4, CommitType: domain.CommitTypeResume, Payload: domain.ResumePayload{Reason: domain.ResumeReasonRecovery}},
	}
	if _, calls := groupExecutedSteps(legacyCancelled); calls != 0 {
		t.Fatalf("legacy cancelled calls = %d, want 0", calls)
	}
}

func TestNextEligibleControlToolPendingSafePoint(t *testing.T) {
	t.Parallel()

	steer := store.TurnControl{MessageID: "s1", Payload: `{"text":"follow up"}`}
	steer2 := store.TurnControl{MessageID: "s2", Payload: `{"text":"more"}`}
	resume := store.TurnControl{MessageID: "r1", Payload: `{"command":{"kind":"resume"}}`}
	config := store.TurnControl{MessageID: "c1", Payload: `{"command":{"kind":"config","model":"m2","resume":false}}`}
	compact := store.TurnControl{MessageID: "cmp1", Payload: `{"command":{"kind":"compact","resume":false}}`}
	progress := store.TurnControl{MessageID: "p1", Payload: `{"command":{"kind":"progress","text":"ok"}}`}

	recCtrl, err := turncontrol.NewRecoveryResumeControl(0, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	recovery, _, err := turncontrol.EncodeSystemControl(recCtrl)
	if err != nil {
		t.Fatal(err)
	}

	toolPending := domain.AgentState{Stage: domain.StateStageToolPending}
	awaitPending := domain.AgentState{Stage: domain.StateStageAwaitPending}

	cases := []struct {
		name         string
		state        domain.AgentState
		controls     []store.TurnControl
		wantIdx      int
		wantEligible bool
	}{
		{name: "empty_queue", state: toolPending, controls: nil, wantIdx: 0, wantEligible: false},
		{name: "outside_tool_pending_fifo", state: awaitPending, controls: []store.TurnControl{steer, resume}, wantIdx: 0, wantEligible: true},
		{name: "tool_pending_defer_steer_only", state: toolPending, controls: []store.TurnControl{steer, steer2}, wantIdx: 0, wantEligible: false},
		{name: "tool_pending_select_customer_resume_past_steers", state: toolPending, controls: []store.TurnControl{steer, steer2, resume}, wantIdx: 2, wantEligible: true},
		{name: "tool_pending_select_recovery_resume_past_steer", state: toolPending, controls: []store.TurnControl{steer, recovery}, wantIdx: 1, wantEligible: true},
		{name: "tool_pending_never_jump_over_config", state: toolPending, controls: []store.TurnControl{steer, config, resume}, wantIdx: 0, wantEligible: false},
		{name: "tool_pending_never_jump_over_compact", state: toolPending, controls: []store.TurnControl{steer, compact, resume}, wantIdx: 0, wantEligible: false},
		{name: "tool_pending_never_jump_over_progress", state: toolPending, controls: []store.TurnControl{steer, progress, resume}, wantIdx: 0, wantEligible: false},
		{name: "tool_pending_head_config_consumed_fifo", state: toolPending, controls: []store.TurnControl{config, steer}, wantIdx: 0, wantEligible: true},
		{name: "tool_pending_head_resume_consumed_fifo", state: toolPending, controls: []store.TurnControl{resume, steer}, wantIdx: 0, wantEligible: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotIdx, gotEligible, invalid := nextEligibleControl(tc.state, tc.controls)
			if invalid != nil || gotIdx != tc.wantIdx || gotEligible != tc.wantEligible {
				t.Fatalf("nextEligibleControl = (%d, %t), want (%d, %t)", gotIdx, gotEligible, tc.wantIdx, tc.wantEligible)
			}
		})
	}
	for _, state := range []domain.AgentState{toolPending, awaitPending} {
		for _, bad := range []store.TurnControl{{Corrupted: true}, {Payload: `{"command":{"kind":"unknown"}}`}, {Payload: `{`}} {
			entries := []store.TurnControl{steer, resume, bad, {Corrupted: true}}
			if idx, eligible, invalid := nextEligibleControl(state, entries); idx != 2 || !eligible || invalid == nil {
				t.Errorf("did not isolate the first damaged entry: %d %t %v", idx, eligible, invalid)
			}
		}
	}
}

func (m *recordingResumeMachine) Resume(_ context.Context, reason domain.ResumeReason) (int64, error) {
	m.resumed = append(m.resumed, reason)
	return 1, nil
}

func TestApplyRecoveryResumeControlRespectsBaselineAndPhase(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	toolPending := domain.AgentState{Stage: domain.StateStageToolPending}

	// Stale recovery control whose baseline no longer matches is retired without calling Resume.
	w := &turn{
		baseline:   openBaseline{RevertClock: 1, TurnClock: 4, MainTrackCommitIndex: 12},
		recovering: true,
	}
	m := &recordingResumeMachine{}
	err := w.applyRecoveryResumeControl(ctx, m, turncontrol.RecoveryResumeControl{
		RevertClock:          1,
		InterruptedTurnClock: 3,
		MainTrackCommitIndex: 12,
	}, toolPending)
	if err != nil || len(m.resumed) != 0 {
		t.Fatalf("stale recovery control: err=%v resumed=%v, want nil and no Resume", err, m.resumed)
	}

	// A matching frontier cannot resume a terminal head.
	w2 := &turn{
		baseline:   openBaseline{RevertClock: 1, TurnClock: 4, MainTrackCommitIndex: 12},
		recovering: true,
	}
	m2 := &recordingResumeMachine{}
	err = w2.applyRecoveryResumeControl(ctx, m2, turncontrol.RecoveryResumeControl{
		RevertClock:          1,
		InterruptedTurnClock: 4,
		MainTrackCommitIndex: 12,
	}, domain.AgentState{Stage: domain.StateStageCompletedSuccess})
	if err != nil || w2.recovering || len(m2.resumed) != 0 {
		t.Fatalf("terminal recovery: err=%v recovering=%t resumed=%v", err, w2.recovering, m2.resumed)
	}

	// Matching interrupted work resumes exactly once.
	w3 := &turn{
		baseline:   openBaseline{RevertClock: 1, TurnClock: 4, MainTrackCommitIndex: 12},
		recovering: true,
	}
	m3 := &recordingResumeMachine{}
	err = w3.applyRecoveryResumeControl(ctx, m3, turncontrol.RecoveryResumeControl{
		RevertClock:          1,
		InterruptedTurnClock: 4,
		MainTrackCommitIndex: 12,
	}, toolPending)
	if err != nil || w3.recovering || len(m3.resumed) != 1 || m3.resumed[0] != domain.ResumeReasonRecovery {
		t.Fatalf("matching resume recovery: err=%v recovering=%t resumed=%v", err, w3.recovering, m3.resumed)
	}

	// Duplicate recovery control after t.recovering is already cleared must be a no-op.
	if err = w3.applyRecoveryResumeControl(ctx, m3, turncontrol.RecoveryResumeControl{
		RevertClock:          1,
		InterruptedTurnClock: 4,
		MainTrackCommitIndex: 12,
	}, toolPending); err != nil || len(m3.resumed) != 1 {
		t.Fatalf("duplicate recovery control after recovery cleared: err=%v resumed=%v, want nil and len=1", err, m3.resumed)
	}
}

func (m *mixedBatchMachine) CurrentState(context.Context) (domain.AgentState, error) {
	return m.state, nil
}

func (m *mixedBatchMachine) CompleteToolCall(_ context.Context, call domain.PendingToolCall, _ domain.ToolResult) (int64, error) {
	m.completedCnt++
	m.events = append(m.events, "complete:"+call.CallID)
	remaining := make([]domain.PendingToolCall, 0, len(m.state.PendingCalls))
	for _, c := range m.state.PendingCalls {
		if c.InstanceID != call.InstanceID {
			remaining = append(remaining, c)
		}
	}
	m.state.PendingCalls = remaining
	if len(remaining) == 0 {
		m.state.Stage = domain.StateStageToolCompleted
	} else {
		hasOrdinary := false
		for _, c := range remaining {
			if !c.IsAwaitCall() {
				hasOrdinary = true
				break
			}
		}
		if hasOrdinary {
			m.state.Stage = domain.StateStageToolPending
		} else {
			m.state.Stage = domain.StateStageAwaitPending
		}
	}
	return int64(m.completedCnt), nil
}

func (m *mixedBatchMachine) AppendUser(_ context.Context, _ string, _ []domain.MessagePart) (int64, error) {
	for _, c := range m.state.PendingCalls {
		if c.IsAwaitCall() {
			m.events = append(m.events, "interrupt_await:"+c.CallID)
		}
	}
	m.state.PendingCalls = nil
	m.state.Stage = domain.StateStageUserMessage
	m.events = append(m.events, "append_user")
	return 10, nil
}

func TestMixedOrdinaryAndAwaitBatchDefersSteerUntilOrdinaryCompletes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	ordCall := domain.PendingToolCall{
		InstanceID: "i-ord", CallID: "c-ord", Name: "spawn_terminal",
		Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`),
	}
	awaitCall := domain.PendingToolCall{
		InstanceID: "i-aw", CallID: "c-aw", Name: "await_event",
		Kind: domain.PendingCallKindAwaitEvent, Arguments: jsontext.Value(`{"message":"wait","timeout":10}`),
		WorkspaceID: testWorkspace, ExecutionID: "exec_01jzj5f4esed2rrhxjb06pnpfm", DispatchID: "d-aw",
	}
	machine := &mixedBatchMachine{
		state: domain.AgentState{
			Stage:        domain.StateStageToolPending,
			PendingCalls: []domain.PendingToolCall{ordCall, awaitCall},
		},
	}
	steer := store.TurnControl{MessageID: "s1", ExpectedTurnClock: 1, Payload: `{"text":"follow up"}`}

	// Step 1: Under ToolPending([ordinary, await]) with queued Steer, Steer is deferred!
	if idx, ok, invalid := nextEligibleControl(machine.state, []store.TurnControl{steer}); invalid != nil || ok || idx != 0 {
		t.Fatalf("ToolPending([ordinary, await]) with Steer: nextEligibleControl = (%d, %t), want (0, false)", idx, ok)
	}
	// Runner settles ONLY the ordinary tool first (never executing the await tool).
	w := &turn{requestIndex: 1, maxRequests: 8, maxCalls: 8}
	if err := w.step(ctx, machine, machine.state); err != nil {
		t.Fatalf("step(ToolPending): %v", err)
	}
	if machine.state.Stage != domain.StateStageAwaitPending || len(machine.state.PendingCalls) != 1 || machine.state.PendingCalls[0].CallID != "c-aw" {
		t.Fatalf("after ordinary tool settlement: state=%+v, want AwaitPending with only c-aw", machine.state)
	}

	// Step 2: Now in AwaitPending, Steer becomes eligible immediately and interrupts the remaining await!
	if idx, ok, invalid := nextEligibleControl(machine.state, []store.TurnControl{steer}); invalid != nil || !ok || idx != 0 {
		t.Fatalf("AwaitPending with Steer: nextEligibleControl = (%d, %t), want (0, true)", idx, ok)
	}
	if _, err := machine.AppendUser(ctx, steer.MessageID, []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "follow up"}}); err != nil {
		t.Fatalf("AppendUser on AwaitPending: %v", err)
	}
	wantOrder := []string{"complete:c-ord", "interrupt_await:c-aw", "append_user"}
	if len(machine.events) != len(wantOrder) {
		t.Fatalf("event order = %v, want %v", machine.events, wantOrder)
	}
	for i := range wantOrder {
		if machine.events[i] != wantOrder[i] {
			t.Fatalf("event[%d] = %q, want %q (all=%v)", i, machine.events[i], wantOrder[i], machine.events)
		}
	}
}
