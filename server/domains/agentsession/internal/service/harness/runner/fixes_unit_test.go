package runner

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"math"
	"net/http"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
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

type failingBatchMachine struct {
	domain.AgentStateMachine
	batchErr error
	reqErr   error
}

func TestProgressAccumulatorMonotonicStreamSequence(t *testing.T) {
	t.Parallel()

	records := []domain.CommitRecord{
		// First request under M1.
		{CommitIndex: 2, CommitType: domain.CommitTypeLogProviderRequest},
		// Follow-up M2 never rewinds streamRequests.
		{CommitIndex: 4, CommitType: domain.CommitTypeIndexEventSteer, Payload: domain.UserMessagePayload{
			Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "follow up"}},
		}},
		// Request 2 under M2.
		{CommitIndex: 5, CommitType: domain.CommitTypeLogProviderRequest},
		// Compaction request + summary must NOT count as a customer generation request.
		{CommitIndex: 9, CommitType: domain.CommitTypeLogProviderRequest},
		{CommitIndex: 9, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionSummaryPayload{Summary: "summary"}},
		{CommitIndex: 9, CommitType: domain.CommitTypeResume, Payload: domain.ResumePayload{
			Reason: domain.ResumeReasonUserRequest,
		}},
		// Request 3 under M2.
		{CommitIndex: 10, CommitType: domain.CommitTypeLogProviderRequest},
	}

	var acc progressAccumulator
	acc.consumeRecords(records)

	if acc.streamRequests != 3 {
		t.Fatalf("streamRequests = %d, want 3", acc.streamRequests)
	}

	// Explicit user-requested Resume keeps streamRequests intact.
	acc.consumeRecords([]domain.CommitRecord{
		{CommitIndex: 12, CommitType: domain.CommitTypeResume, Payload: domain.ResumePayload{
			Reason: domain.ResumeReasonUserRequest,
		}},
	})
	if acc.streamRequests != 3 {
		t.Fatalf("after UserRequest Resume: got %+v, want stream=3", acc)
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

func TestStreamProgressLowerBoundAndRestoreProgressSkip(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		streamAnchor int64
		tail         streamTailInfo
		wantAfter    int64
		wantNeed     bool
	}{
		{name: "no_bounds_skips_query", wantAfter: 0, wantNeed: false},
		{name: "tail_request_only_skips_query", tail: streamTailInfo{requestIndex: 4}, wantAfter: 0, wantNeed: false},
		{name: "anchor_only", streamAnchor: 12, wantAfter: 12, wantNeed: true},
		{name: "anchor_and_later_tail", streamAnchor: 12, tail: streamTailInfo{commitIndex: 18}, wantAfter: 12, wantNeed: true},
		{name: "anchor_and_earlier_tail", streamAnchor: 12, tail: streamTailInfo{commitIndex: 9}, wantAfter: 9, wantNeed: true},
		{name: "anchor_ignores_start_commit", streamAnchor: 12, tail: streamTailInfo{startCommitIndex: 5, hasStartCommit: true}, wantAfter: 12, wantNeed: true},
		{name: "unanchored_start_commit_zero", tail: streamTailInfo{startCommitIndex: 0, hasStartCommit: true}, wantAfter: 0, wantNeed: true},
		{name: "unanchored_start_and_tail", tail: streamTailInfo{startCommitIndex: 10, hasStartCommit: true, commitIndex: 15}, wantAfter: 10, wantNeed: true},
		{name: "unanchored_tail_only", tail: streamTailInfo{commitIndex: 15}, wantAfter: 15, wantNeed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotAfter, gotNeed := streamProgressLowerBound(tc.streamAnchor, tc.tail)
			if gotAfter != tc.wantAfter || gotNeed != tc.wantNeed {
				t.Fatalf("streamProgressLowerBound(%d, %+v) = (%d, %t), want (%d, %t)",
					tc.streamAnchor, tc.tail, gotAfter, gotNeed, tc.wantAfter, tc.wantNeed)
			}
		})
	}

	// When no lower bound is active (or head <= lower bound), restoreProgress returns tail.requestIndex without querying PG.
	w := &turn{scope: store.ScopeClient, session: domain.Session{HeadCommitIndex: 10}}
	if err := w.restoreProgress(t.Context(), nil, 0, true, streamTailInfo{requestIndex: 5}); err != nil || w.requestIndex != 5 {
		t.Fatalf("unbounded restoreProgress = (%d, %v), want (5, nil)", w.requestIndex, err)
	}
	if err := w.restoreProgress(t.Context(), nil, 10, true, streamTailInfo{requestIndex: 7, commitIndex: 10}); err != nil || w.requestIndex != 7 {
		t.Fatalf("head-equal restoreProgress = (%d, %v), want (7, nil)", w.requestIndex, err)
	}
	// Non-stream or system scope resets requestIndex to 0 without touching PG.
	w.scope = store.ScopeSystem
	if err := w.restoreProgress(t.Context(), nil, 1, true, streamTailInfo{requestIndex: 9}); err != nil || w.requestIndex != 0 {
		t.Fatalf("system restoreProgress = (%d, %v), want (0, nil)", w.requestIndex, err)
	}
}

func (m failingBatchMachine) CompleteToolCalls(context.Context, []store.PendingToolSettlement) (int64, error) {
	return 0, m.batchErr
}

func (m failingBatchMachine) RequestLLM(_ context.Context, onDelta domain.DeltaHandler) (int64, error) {
	if m.reqErr != nil {
		return 0, m.reqErr
	}
	if err := onDelta(1, llm.TextDeltaEvent{OutputIndex: 0, Text: "hi"}); err != nil {
		return 0, &domain.ConsumerError{Err: err}
	}
	return 2, nil
}

func TestStepAndBatchErrorClassification(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. settleToolBatch must wrap store failures as handoff so transient PG/Redis faults do not commitStop.
	calls := []domain.PendingToolCall{
		{InstanceID: "i1", CallID: "c1", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{}`)},
		{InstanceID: "i2", CallID: "c2", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{}`)},
	}
	storeErr := apperr.New(apperr.KindInternal, public.CodeStoreFailed, "pg down")
	w := &turn{requestIndex: 1}
	batchErr := w.settleToolBatch(ctx, failingBatchMachine{batchErr: storeErr}, calls)
	if h, ok := errors.AsType[handoff](batchErr); !ok || !errors.Is(h.error, storeErr) {
		t.Fatalf("settleToolBatch store err = %v, want handoff wrapping storeErr", batchErr)
	}

	// 2. streamReplyBatch wraps stream emit failures (both mid-stream via ConsumerError and post-commit) as streamEmitError -> handoff.
	emitErr := apperr.New(apperr.KindDependency, public.CodeStoreFailed, "redis down")
	midErr := streamReplyBatch(ctx, failingBatchMachine{}, 1, func(context.Context, ...op.Event) error {
		return emitErr
	})
	if !isStepHandoffError(midErr) {
		t.Fatalf("mid-stream emit error %v must classify as handoff", midErr)
	}
	postCommitErr := streamReplyBatch(ctx, previewMachine{}, 1, func(context.Context, ...op.Event) error {
		return emitErr
	})
	if !isStepHandoffError(postCommitErr) {
		t.Fatalf("post-commit emit error %v must classify as handoff", postCommitErr)
	}

	// 3. Matrix of RequestLLM errors -> handoff vs terminal.
	handoffCases := []struct {
		name string
		err  error
	}{
		{"dispatch_check_failed", domain.ErrDispatchCheckFailed},
		{"lease_lost", store.ErrTurnLeaseLost},
		{"turn_conflict", store.ErrTurnConflict},
		{"pg_store_failed", storeErr},
		{"pg_clock_conflict", apperr.New(apperr.KindConflict, public.CodeClockConflict, "conflict")},
		{"consumer_error", &domain.ConsumerError{Err: emitErr}},
		{"stream_emit_error", streamEmitError{emitErr}},
	}
	for _, tc := range handoffCases {
		if !isStepHandoffError(tc.err) {
			t.Errorf("%s: isStepHandoffError(%v) = false, want true", tc.name, tc.err)
		}
	}
	terminalCases := []struct {
		name string
		err  error
	}{
		{"protocol_error", &llm.ProtocolError{StatusCode: http.StatusBadRequest, Message: "bad request"}},
		{"protocol_joined_store_err", errors.Join(&llm.ProtocolError{StatusCode: http.StatusBadRequest}, storeErr)},
		{"upstream_failed", apperr.New(apperr.KindDependency, llm.CodeUpstreamFailed, "upstream")},
		{"provider_disabled", apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "disabled")},
		{"context_canceled", context.Canceled},
		{"deadline_exceeded", context.DeadlineExceeded},
	}
	for _, tc := range terminalCases {
		if isStepHandoffError(tc.err) {
			t.Errorf("%s: isStepHandoffError(%v) = true, want false", tc.name, tc.err)
		}
	}

	// 4. Overflow guard at math.MaxInt32.
	maxTurn := &turn{requestIndex: math.MaxInt32}
	if err := maxTurn.step(ctx, failingBatchMachine{}, domain.AgentState{Stage: domain.StateStageUserMessage}); err == nil {
		t.Fatal("expected overflow error at requestIndex == math.MaxInt32")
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
	w := &turn{requestIndex: 1}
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
