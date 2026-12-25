package runner

import (
	"context"
	"errors"
	"fmt"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/simulation"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func (t *turn) drive(ctx context.Context, machine domain.AgentStateMachine) error {
	for ctx.Err() == nil {
		state, err := machine.State(ctx)
		if err != nil {
			return handoff{err}
		}
		state = state.AtSafePoint()
		if controls := t.controls(); len(controls.Pending) != 0 {
			if err = t.consume(ctx, controls.Pending[0], state); err != nil {
				return err
			}
			continue
		}
		if turncontrol.Completed(state) {
			return nil
		}
		if err = t.step(ctx, machine, state); err != nil {
			return err
		}
		if err = t.turns.Notify(ctx, t.lease); err != nil {
			return handoff{err}
		}
	}
	return ctx.Err()
}

func (t *turn) step(ctx context.Context, machine domain.AgentStateMachine, state domain.AgentState) error {
	const maxRequests, maxCalls = 8, 32
	switch {
	case state.CanRequestLLM():
		if t.requests >= maxRequests {
			return apperr.New(apperr.KindResourceExhausted, public.CodeRequestLimit, "model request limit reached for this turn")
		}
		if err := t.turns.SetPhase(ctx, t.lease, "streaming"); err != nil {
			return err
		}
		t.requests++
		return streamReply(ctx, machine, t.requests, t.emit)
	case state.Stage == domain.StateStageToolPending || state.Stage == domain.StateStageAwaitPending:
		if t.calls >= maxCalls {
			return apperr.New(apperr.KindResourceExhausted, public.CodeToolLimit, "tool call limit reached for this turn")
		}
		if err := t.turns.SetPhase(ctx, t.lease, "executing"); err != nil {
			return err
		}
		t.calls++
		return t.settleNextTool(ctx, machine, state.PendingCalls)
	default:
		return fmt.Errorf("chat: cannot advance turn from %q", state.Stage)
	}
}

func streamReply(ctx context.Context, machine domain.AgentStateMachine, requestIndex int32, emit func(context.Context, op.Event) error) error {
	index, err := machine.RequestLLM(ctx, func(head int64, event llm.StreamEvent) error {
		if delta, ok := event.(llm.TextDeltaEvent); ok && delta.Text != "" {
			return emit(ctx, op.Event{RequestIndex: requestIndex, Content: op.TextDelta{
				RequestBaseCommitIndex: head, OutputIndex: delta.OutputIndex, Text: delta.Text,
			}})
		}
		return nil
	})
	if err != nil {
		return err
	}
	return emit(ctx, op.Event{RequestIndex: requestIndex, CommitIndex: index, Content: op.RequestCommitted{}})
}

func (t *turn) settleNextTool(ctx context.Context, machine domain.AgentStateMachine, pending []domain.PendingToolCall) error {
	if len(pending) == 0 {
		return errors.New("chat: pending state without tool calls")
	}
	// Each settlement replaces the pending snapshot. Read it again for siblings.
	call := pending[0]
	if !call.IsAwaitCall() {
		if err := t.emit(ctx, op.Event{RequestIndex: t.requests, Content: turnview.VisibleCall(call)}); err != nil {
			return err
		}
	}
	var result domain.ToolResult
	if call.HasImmediateOutcome() {
		result.Output = call.ImmediateOutcome
	} else {
		result = simulation.Execute(t.session.ID, call)
	}
	index, err := machine.CompleteToolCall(ctx, call, result)
	if err != nil {
		return err
	}
	visible := turnview.VisibleCall(call)
	visible.ResultJSON, visible.IsError = string(result.Output), result.IsError
	return t.emit(ctx, op.Event{RequestIndex: t.requests, CommitIndex: index, Content: visible})
}

func (t *turn) emit(ctx context.Context, event op.Event) error {
	payload, err := turnview.EncodeFrame(event)
	if err != nil {
		return err
	}
	return t.turns.Append(ctx, t.lease, t.messageID, string(payload))
}
