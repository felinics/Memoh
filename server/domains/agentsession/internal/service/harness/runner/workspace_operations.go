package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var (
	errNoWorkspace    = errors.New("chat: no workspace bound to this session")
	errNoEvidence     = errors.New("chat: execution response unavailable")
	errStopReplyLost  = errors.New("chat: stop reply lost")
	errInvalidWorkdir = errors.New("chat: workdir escapes bound workspace directory")
)

type batchReadyRead struct {
	call   domain.PendingToolCall
	req    public.ExecutionRequest
	report executionReport
}

// prepareExecutionBatch launches multiple independent spawn_script calls in one
// turn step so all scripts start running concurrently on the workspace host
// before any output reads or wait parking occur.
func (t *turn) prepareExecutionBatch(ctx context.Context, machine domain.AgentStateMachine, calls []domain.PendingToolCall) error {
	reqIdx := t.toolRequestIndex()
	startEvents := make([]op.Event, len(calls))
	for i, call := range calls {
		startEvents[i] = op.Event{RequestIndex: reqIdx, Content: turnview.VisibleCall(call)}
	}
	if err := t.emit(ctx, startEvents...); err != nil {
		return handoff{err}
	}

	var immediate []store.PendingToolSettlement
	var toRead []batchReadyRead
	for _, call := range calls {
		settlement, ready, err := t.launchBatchStart(ctx, machine, call)
		if err != nil {
			return err
		}
		if settlement != nil {
			immediate = append(immediate, *settlement)
		}
		if ready != nil {
			toRead = append(toRead, *ready)
		}
	}
	readSettlements, err := t.readBatchOutputs(ctx, toRead)
	if err != nil {
		return err
	}
	immediate = append(immediate, readSettlements...)
	if len(immediate) == 0 {
		return nil
	}
	return t.settlePreparedExecutions(ctx, machine, immediate)
}

func (t *turn) launchBatchStart(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall) (*store.PendingToolSettlement, *batchReadyRead, error) {
	reserved, reserveErr := reserveExecutionChecked(call, time.Now().UTC())
	if reserveErr != nil {
		return executedSettlement(call, executionReport{Error: reserveErr.Error()}.toolResult()), nil, nil //nolint:nilerr // invalid arguments settle as a model-visible tool error
	}
	registered, err := t.replaceDispatch(ctx, machine, call, reserved)
	if result, handled := dispatchPrepError(err); handled {
		return executedSettlement(call, result), nil, nil
	}
	if err != nil {
		return nil, nil, handoff{err}
	}
	req, err := t.executionRequest(ctx, registered)
	if errors.Is(err, errNoEvidence) {
		return executedSettlement(registered, unavailableExecution().toolResult()), nil, nil
	}
	if err != nil {
		return nil, nil, handoff{err}
	}
	result, err := t.workspaceOperations.StartExecution(ctx, req)
	if ctx.Err() != nil {
		return nil, nil, handoff{ctx.Err()}
	}
	if err != nil {
		return nil, nil, t.awaitStarted(ctx, machine, registered)
	}
	outcome, ready := executionOutcome(registered, req.ExecutionID, result, time.Now())
	t.publishTerminalExited(ctx, req.ExecutionID, outcome)
	// Always transition the started call out of PendingCallKindStartExecution so
	// the session's single send-claim slot is released before the next sibling starts.
	waiting, err := t.awaitStartedCall(ctx, machine, registered)
	if err != nil {
		return nil, nil, err
	}
	if ready && outcome.Phase != workspace.ExecutionPhaseUnspecified {
		return nil, &batchReadyRead{call: waiting, req: req, report: outcome}, nil
	}
	return nil, nil, nil
}

func executedSettlement(call domain.PendingToolCall, res domain.ToolResult) *store.PendingToolSettlement {
	return &store.PendingToolSettlement{
		ExpectedCall:   call,
		Result:         res,
		SettlementKind: domain.SettlementExecuted,
	}
}

func dispatchPrepError(err error) (domain.ToolResult, bool) {
	switch {
	case errors.Is(err, errNoWorkspace):
		return executionReport{Error: "No workspace is bound to this session."}.toolResult(), true
	case errors.Is(err, errInvalidWorkdir):
		return executionReport{Error: err.Error()}.toolResult(), true
	case errors.Is(err, errNoEvidence):
		return unavailableExecution().toolResult(), true
	default:
		return domain.ToolResult{}, false
	}
}

func (t *turn) readBatchOutputs(ctx context.Context, items []batchReadyRead) ([]store.PendingToolSettlement, error) {
	if len(items) == 0 {
		return nil, nil
	}
	results := make([]domain.ToolResult, len(items))
	var wg sync.WaitGroup
	for i, item := range items {
		wg.Add(1)
		go func(idx int, rr batchReadyRead) {
			defer wg.Done()
			out, readErr := t.workspaceOperations.ReadOutput(ctx, rr.req)
			results[idx] = rr.report.withOutput(rr.call, rr.req.ExecutionID, out, readErr)
		}(i, item)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, handoff{ctx.Err()}
	}
	out := make([]store.PendingToolSettlement, len(items))
	for i, item := range items {
		out[i] = *executedSettlement(item.call, results[i])
	}
	return out, nil
}

func (t *turn) settlePreparedExecutions(ctx context.Context, machine domain.AgentStateMachine, settlements []store.PendingToolSettlement) error {
	if batcher, ok := machine.(batchToolCompleter); ok && len(settlements) > 1 {
		index, err := batcher.CompleteToolCalls(ctx, settlements)
		if err != nil {
			return handoff{err}
		}
		reqIdx := t.toolRequestIndex()
		events := make([]op.Event, len(settlements))
		for i, st := range settlements {
			events[i] = op.Event{
				RequestIndex: reqIdx,
				CommitIndex:  index,
				Content:      turnview.VisibleSettledCall(st.ExpectedCall, st.Result),
			}
		}
		if err := t.emit(ctx, events...); err != nil {
			return handoff{err}
		}
		return nil
	}
	for _, st := range settlements {
		if err := t.completeTool(ctx, machine, st.ExpectedCall, st.Result); err != nil {
			return err
		}
	}
	return nil
}

// Only a successful transition from an unbound call may send a start or stop.
// An existing reservation may have reached the connector, even without a reply.
func (t *turn) prepareExecution(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall) error {
	if call.Kind != domain.PendingCallKindStartExecution && !call.RequiresExecutionOrigin() {
		return t.completeTool(ctx, machine, call, unsupportedTool())
	}
	if t.workspaceOperations == nil {
		return t.completeTool(ctx, machine, call, executionReport{Error: "Workspace execution is unavailable."}.toolResult())
	}
	if call.DispatchID != "" {
		return t.recoverDispatch(ctx, machine, call)
	}
	reserved, reserveErr := reserveExecutionChecked(call, time.Now().UTC())
	if reserveErr != nil {
		return t.completeTool(ctx, machine, call, executionReport{Error: reserveErr.Error()}.toolResult())
	}
	registered, err := t.replaceDispatch(ctx, machine, call, reserved)
	if errors.Is(err, errNoWorkspace) {
		return t.completeTool(ctx, machine, call, executionReport{Error: "No workspace is bound to this session."}.toolResult())
	}
	if errors.Is(err, errInvalidWorkdir) {
		return t.completeTool(ctx, machine, call, executionReport{Error: err.Error()}.toolResult())
	}
	if errors.Is(err, errNoEvidence) {
		return t.completeTool(ctx, machine, call, unavailableExecution().toolResult())
	}
	if err != nil {
		return handoff{err}
	}
	return t.dispatchReserved(ctx, machine, registered)
}

func (t *turn) dispatchReserved(ctx context.Context, machine domain.AgentStateMachine, registered domain.PendingToolCall) error {
	switch registered.Kind {
	case domain.PendingCallKindStartExecution:
		return t.startReserved(ctx, machine, registered)
	case domain.PendingCallKindAwaitEvent:
		return nil
	case domain.PendingCallKindReadOutput:
		return t.readOutput(ctx, machine, registered, executionReport{})
	case domain.PendingCallKindWriteStdin:
		return t.writeStdinReserved(ctx, machine, registered)
	case domain.PendingCallKindStopExecution:
		return t.stopReserved(ctx, machine, registered)
	default:
		return t.completeTool(ctx, machine, registered, unsupportedTool())
	}
}

// A bound stop may already have reached the connector. Inspect it under
// the current lease without acquiring a new dispatch or registering a wait.
// A bound write has no safe inspection and must never be replayed.
func (t *turn) recoverDispatch(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall) error {
	if call.Kind == domain.PendingCallKindStartExecution {
		return t.awaitStarted(ctx, machine, call)
	}
	if call.Kind != domain.PendingCallKindReadOutput && call.Kind != domain.PendingCallKindWriteStdin && call.Kind != domain.PendingCallKindStopExecution {
		return t.completeTool(ctx, machine, call, unavailableExecution().toolResult())
	}
	err := t.locked(ctx, func(ctx context.Context, tx db.Tx, current domain.Session) error {
		return t.checkOrigin(ctx, tx, current, call)
	})
	if errors.Is(err, errNoEvidence) {
		if call.Kind == domain.PendingCallKindWriteStdin {
			return t.completeTool(ctx, machine, call, agentcore.UnknownInputResult(call.ExecutionID))
		}
		return t.completeTool(ctx, machine, call, unavailableExecution().toolResult())
	}
	if err != nil {
		return handoff{err}
	}
	switch call.Kind {
	case domain.PendingCallKindWriteStdin:
		return t.completeTool(ctx, machine, call, agentcore.UnknownInputResult(call.ExecutionID))
	case domain.PendingCallKindStopExecution:
		result, inspectErr := t.inspectExecution(ctx, call)
		if inspectErr == nil && result.Phase != workspace.ExecutionPhaseFinished {
			result.Error = stopUnconfirmed
		}
		return t.completeStop(ctx, machine, call, result, inspectErr)
	default:
		return t.readOutput(ctx, machine, call, executionReport{})
	}
}

func (t *turn) writeStdinReserved(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall) error {
	req, err := t.executionRequest(ctx, call)
	if errors.Is(err, errNoEvidence) {
		return t.completeTool(ctx, machine, call, agentcore.UnknownInputResult(call.ExecutionID))
	}
	if err != nil {
		return handoff{err}
	}
	result, err := t.workspaceOperations.WriteStdin(ctx, req)
	if ctx.Err() != nil {
		return handoff{ctx.Err()}
	}
	return t.completeTool(ctx, machine, call, checkedInputResult(req.ExecutionID, result, err))
}

func checkedInputResult(id workspace.ExecutionID, result public.InputResult, err error) domain.ToolResult {
	if err != nil || !result.Valid(id) {
		return agentcore.UnknownInputResult(id.String())
	}
	report := inputReport{ExecutionID: id, Outcome: result.Outcome}
	if result.Outcome == public.InputOutcomeFailed {
		report.Error = "Input could not be written."
	}
	return report.toolResult()
}

func (t *turn) stopReserved(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall) error {
	req, err := t.executionRequest(ctx, call)
	if err != nil {
		return t.completeStop(ctx, machine, call, executionReport{}, err)
	}
	result, err := t.workspaceOperations.StopExecution(ctx, req)
	if ctx.Err() != nil {
		return handoff{ctx.Err()}
	}
	report, err := checkedStopResult(req.ExecutionID, result, err)
	if errors.Is(err, errStopReplyLost) {
		return t.recoverDispatch(ctx, machine, call)
	}
	return t.completeStop(ctx, machine, call, report, err)
}

func (t *turn) completeStop(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall, report executionReport, err error) error {
	if errors.Is(err, errNoEvidence) {
		report = executionReport{Error: stopUnconfirmed}
	} else if err != nil {
		return handoff{err}
	}
	return t.completeTool(ctx, machine, call, report.toolResult())
}

func (t *turn) checkOrigin(ctx context.Context, tx db.Tx, current domain.Session, call domain.PendingToolCall) error {
	found, err := t.store.HasExecutionOrigin(ctx, tx, current, call)
	if err == nil && !found {
		return errNoEvidence
	}
	return err
}

func (t *turn) startReserved(ctx context.Context, machine domain.AgentStateMachine, registered domain.PendingToolCall) error {
	req, err := t.executionRequest(ctx, registered)
	if errors.Is(err, errNoEvidence) {
		return t.completeTool(ctx, machine, registered, unavailableExecution().toolResult())
	}
	if err != nil {
		return handoff{err}
	}
	result, err := t.workspaceOperations.StartExecution(ctx, req)
	if ctx.Err() != nil {
		return handoff{ctx.Err()}
	}
	if err != nil {
		return t.awaitStarted(ctx, machine, registered)
	}
	outcome, ready := executionOutcome(registered, req.ExecutionID, result, time.Now())
	t.publishTerminalExited(ctx, req.ExecutionID, outcome)
	if ready && outcome.Phase != workspace.ExecutionPhaseUnspecified {
		return t.readOutput(ctx, machine, registered, outcome)
	}
	// Remove start authority before rechecking an uncertain start or waiting.
	return t.awaitStarted(ctx, machine, registered)
}

func (t *turn) eventsTimeout() time.Duration {
	if t.eventsOpTimeout > 0 {
		return t.eventsOpTimeout
	}
	return defaultEventsOpTimeout
}

// publishTerminalExited records a canonical terminal:<execution_id>:exited event
// on AgentEventBus whenever a terminal phase is observed so dynamic await_event
// listeners wake reliably.
func (t *turn) publishTerminalExited(ctx context.Context, id workspace.ExecutionID, report executionReport) {
	if t.events == nil || !t.events.DynamicEnabled() || id.IsZero() {
		return
	}
	if report.Phase != workspace.ExecutionPhaseFinished && report.Phase != workspace.ExecutionPhaseOutcomeUnknown {
		return
	}
	evID, err := eventbuspub.TerminalExited(id.String())
	if err != nil {
		return
	}
	payload, err := json.Marshal(struct {
		ExecutionID string                   `json:"execution_id"`
		Phase       workspace.ExecutionPhase `json:"phase"`
		ExitCode    *int32                   `json:"exit_code,omitzero"`
		Signal      string                   `json:"signal,omitzero"`
	}{
		ExecutionID: id.String(),
		Phase:       report.Phase,
		ExitCode:    report.ExitCode,
		Signal:      report.Signal,
	})
	if err != nil {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.eventsTimeout())
	defer cancel()
	_, _ = t.events.Publisher().Occur(pubCtx, eventbuspub.OccurRequest{
		TenantID: t.session.TenantID,
		EventID:  evID,
		Payload:  payload,
	})
}

func (t *turn) awaitStarted(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall) error {
	_, err := t.awaitStartedCall(ctx, machine, call)
	return err
}

func (t *turn) awaitStartedCall(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall) (domain.PendingToolCall, error) {
	waiting := call
	waiting.Kind = domain.PendingCallKindAwaitExecution
	updated, err := t.replaceDispatch(ctx, machine, call, waiting)
	if err != nil {
		return domain.PendingToolCall{}, handoff{err}
	}
	return updated, nil
}

// Load the binding at the locked head. The exact replacement also checks the
// lease fence and preserves every other pending instance in the same snapshot.
func (t *turn) replaceDispatch(ctx context.Context, machine domain.AgentStateMachine, expected, next domain.PendingToolCall) (domain.PendingToolCall, error) {
	if inv, ok := machine.(cacheInvalidator); ok {
		inv.InvalidateCache()
	}
	var updated domain.PendingToolCall
	err := t.locked(ctx, func(ctx context.Context, tx db.Tx, current domain.Session) error {
		candidate := next
		if expected.DispatchID == "" {
			wsID, err := t.bindDispatchWorkspace(ctx, tx, current, candidate)
			if err != nil {
				return err
			}
			candidate.WorkspaceID = wsID
		}
		if candidate.RequiresExecutionOrigin() {
			if err := t.checkOrigin(ctx, tx, current, candidate); err != nil {
				return err
			}
		}
		entering := !expected.IsExecutionAwait() && candidate.IsExecutionAwait()
		if entering {
			candidate.AwaitMeta = nil
			if t.scope != store.ScopeSystem {
				candidate.AwaitMeta = store.ExecutionWaitAnchor(t.messageID)
			}
		}
		if _, err := t.store.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(), ExpectedCall: expected, NewCall: candidate,
		}); err != nil {
			return err
		}
		if entering && candidate.HasExecutionDeadline() {
			if t.scheduleExecutionWaits == nil {
				return apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "execution wait scheduler is not configured")
			}
			if err := t.scheduleExecutionWaits(ctx, tx, current.TenantID, current.ID, candidate); err != nil {
				return err
			}
		}
		updated = candidate
		return nil
	})
	if err != nil {
		return domain.PendingToolCall{}, err
	}
	return updated, nil
}

func (t *turn) bindDispatchWorkspace(ctx context.Context, tx db.Tx, current domain.Session, next domain.PendingToolCall) (string, error) {
	settings, err := turncontrol.SettingsAtHead(ctx, t.store, tx, current)
	if err != nil {
		return "", err
	}
	if settings.Cwd == nil || settings.Cwd.Validate() != nil {
		return "", errNoWorkspace
	}
	if next.Kind == domain.PendingCallKindStartExecution {
		if startArgs, parseErr := authority.ParseStart(next.Arguments); parseErr == nil && startArgs.Workdir != "" {
			if _, dirErr := authority.ResolveWorkdir(settings.Cwd.Path, startArgs.Workdir); dirErr != nil {
				return "", errInvalidWorkdir
			}
		}
	}
	return settings.Cwd.EnvironmentID, nil
}

func (t *turn) invocation(ctx context.Context, call domain.PendingToolCall) (public.Invocation, error) {
	if err := t.turns.VerifyRunning(ctx, t.lease); err != nil {
		return public.Invocation{}, err
	}
	id, err := workspace.ParseWorkspaceID(call.WorkspaceID)
	if err != nil {
		return public.Invocation{}, errNoEvidence
	}
	invocation := public.Invocation{
		TenantID: t.session.TenantID, SessionID: t.session.ID, WorkerFence: t.lease.WorkerFence(),
		InstanceID: call.InstanceID, DispatchID: call.DispatchID, WorkspaceID: id,
	}
	if !invocation.Valid() {
		return public.Invocation{}, errNoEvidence
	}
	return invocation, nil
}

func (t *turn) executionRequest(ctx context.Context, call domain.PendingToolCall) (public.ExecutionRequest, error) {
	id, err := workspace.ParseExecutionID(call.ExecutionID)
	if err != nil {
		return public.ExecutionRequest{}, errNoEvidence
	}
	invocation, err := t.invocation(ctx, call)
	if err != nil {
		return public.ExecutionRequest{}, err
	}
	return public.ExecutionRequest{Invocation: invocation, ExecutionID: id}, nil
}

func (t *turn) inspectExecution(ctx context.Context, call domain.PendingToolCall) (executionReport, error) {
	req, err := t.executionRequest(ctx, call)
	if err != nil {
		return executionReport{}, err
	}
	result, err := t.workspaceOperations.InspectExecution(ctx, req)
	if ctx.Err() != nil {
		return executionReport{}, ctx.Err()
	}
	return executionSummary(call.Kind, req.ExecutionID, result, err)
}

// Read once at settlement. The fresh summary may confirm a finish; pipe
// availability alone never changes the command verdict.
func (t *turn) readOutput(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall, report executionReport) error {
	if call.Kind != domain.PendingCallKindReadOutput && report.Phase == workspace.ExecutionPhaseUnspecified {
		return t.completeTool(ctx, machine, call, report.toolResult())
	}
	req, err := t.executionRequest(ctx, call)
	if errors.Is(err, errNoEvidence) {
		return t.completeTool(ctx, machine, call, unavailableExecution().toolResult())
	}
	if err != nil {
		return handoff{err}
	}
	result, err := t.workspaceOperations.ReadOutput(ctx, req)
	if ctx.Err() != nil {
		return handoff{ctx.Err()}
	}
	return t.completeTool(ctx, machine, call, report.withOutput(call, req.ExecutionID, result, err))
}

// Reauthorize every delivery. Event notifications only wake the worker; the
// connector's current summary is the evidence, including on timeout.
func (t *turn) inspectWaits(ctx context.Context, machine domain.AgentStateMachine, state domain.AgentState) error {
	for _, call := range state.PendingCalls {
		if !call.IsExecutionAwait() {
			continue
		}
		if t.workspaceOperations == nil {
			return t.completeTool(ctx, machine, call, executionReport{Error: "Workspace execution is unavailable."}.toolResult())
		}
		result, err := t.inspectExecution(ctx, call)
		if errors.Is(err, errNoEvidence) {
			// The reservation identifies the pending call, not an authorized observation.
			return t.completeTool(ctx, machine, call, unavailableExecution().toolResult())
		}
		if err != nil {
			return handoff{err}
		}
		outcome, ready := result.afterWait(call.TimeoutAt, time.Now())
		t.publishTerminalExited(ctx, result.ExecutionID, outcome)
		if ready {
			return t.readOutput(ctx, machine, call, outcome)
		}
		if call.HasImmediateOutcome() {
			report := unavailableExecution()
			report.ExecutionID = result.ExecutionID
			return t.completeTool(ctx, machine, call, report.toolResult())
		}
	}
	controls := t.controls()
	if !state.CanPark(len(controls.Pending) == 0 && controls.Cancel == nil) {
		return nil
	}
	parked, err := t.turns.Park(ctx, t.lease, store.TurnControl{MessageID: t.messageID, Scope: t.scope}, state.PendingCalls)
	if err != nil {
		return handoff{err}
	}
	t.parked = parked
	if !parked {
		if err = t.refresh(ctx); err != nil {
			return handoff{err}
		}
	}
	return nil
}
