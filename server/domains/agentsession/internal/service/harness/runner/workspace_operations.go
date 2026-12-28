package runner

import (
	"context"
	"errors"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var (
	errNoWorkspace   = errors.New("chat: no workspace bound to this session")
	errNoEvidence    = errors.New("chat: execution response unavailable")
	errStopReplyLost = errors.New("chat: stop reply lost")
)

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
	reserved, ok := reserveExecution(call, time.Now().UTC())
	if !ok {
		return t.completeTool(ctx, machine, call, executionReport{Error: "Invalid execution arguments."}.toolResult())
	}
	registered, err := t.replaceDispatch(ctx, machine, call, reserved)
	if errors.Is(err, errNoWorkspace) {
		return t.completeTool(ctx, machine, call, executionReport{Error: "No workspace is bound to this session."}.toolResult())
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
	if ready && outcome.Phase != workspace.ExecutionPhaseUnspecified {
		return t.readOutput(ctx, machine, registered, outcome)
	}
	// Remove start authority before rechecking an uncertain start or waiting.
	return t.awaitStarted(ctx, machine, registered)
}

func (t *turn) awaitStarted(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall) error {
	waiting := call
	waiting.Kind = domain.PendingCallKindAwaitExecution
	if _, err := t.replaceDispatch(ctx, machine, call, waiting); err != nil {
		return handoff{err}
	}
	return nil
}

// Load the binding at the locked head. The exact replacement also checks the
// lease fence and preserves every other pending instance in the same snapshot.
func (t *turn) replaceDispatch(ctx context.Context, machine domain.AgentStateMachine, expected, next domain.PendingToolCall) (domain.PendingToolCall, error) {
	if inv, ok := machine.(cacheInvalidator); ok {
		inv.InvalidateCache()
	}
	err := t.locked(ctx, func(ctx context.Context, tx db.Tx, current domain.Session) error {
		if expected.DispatchID == "" {
			settings, err := turncontrol.SettingsAtHead(ctx, t.store, tx, current)
			if err != nil {
				return err
			}
			if settings.Cwd == nil || settings.Cwd.Validate() != nil {
				return errNoWorkspace
			}
			next.WorkspaceID = settings.Cwd.EnvironmentID
		}
		if next.RequiresExecutionOrigin() {
			if err := t.checkOrigin(ctx, tx, current, next); err != nil {
				return err
			}
		}
		if next.IsAwaitCall() && !expected.IsAwaitCall() {
			next.AwaitMeta = store.ExecutionWaitAnchor(t.messageID)
		}
		_, err := t.store.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(), ExpectedCall: expected, NewCall: next,
		})
		return err
	})
	return next, err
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
	parked, err := t.turns.Park(ctx, t.lease, state.PendingCalls)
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
