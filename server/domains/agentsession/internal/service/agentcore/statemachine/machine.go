// Package statemachine coordinates controls and provider selection for one turn.
package statemachine

import (
	"context"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	turnllm "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type machine struct {
	turnllm.Provider
}

// New gives control operations and the four LlmTurn operations the same
// scoped store. Neither the owner nor its control receipt can be replaced.
func New(turn domain.ProviderTurn, tx db.TenantTransactor, owned *store.Store, models llm.ModelResolver, onPending agentcore.PendingToolsHandler) (domain.AgentStateMachine, error) {
	scope, err := agentcore.NewTurn(turn, tx, owned, models)
	if err != nil {
		return nil, err
	}
	scope.OnPending = onPending
	return &machine{Turn: scope}, nil
}

func (m *machine) State(ctx context.Context) (domain.AgentState, error) {
	s, err := m.ReadSnapshot(ctx, false)
	if err != nil {
		return domain.AgentState{}, err
	}
	return s.State, nil
}

func (m *machine) Resume(ctx context.Context, reason domain.ResumeReason) (int64, error) {
	if reason != "" && !reason.IsValid() {
		return 0, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "invalid resume reason")
	}
	m.InvalidateCache()
	s, err := m.ReadSnapshot(ctx, false)
	if err != nil {
		return 0, err
	}
	state := s.State
	merged := domain.MergeResumeReason(state.ResumeReason, reason)
	if state.Stage == domain.StateStageResuming && merged == state.ResumeReason {
		return s.Session.HeadCommitIndex, nil
	}
	if !state.CanResume(merged) {
		return 0, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "cannot resume from this execution position")
	}
	calls := slices.DeleteFunc(slices.Clone(state.PendingCalls), func(call domain.PendingToolCall) bool {
		return call.DispatchID != "" || call.IsAwaitCall()
	})
	if len(calls) != len(state.PendingCalls) {
		// A reserved start can already have run. Only recovery may discard
		// unbound siblings, without appending a Resume over the reservation.
		if reason != domain.ResumeReasonRecovery {
			return 0, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "cannot resume with pending executions")
		}
		return s.Cancel(ctx, calls, nil)
	}
	return s.Cancel(ctx, calls, []store.CommitInput{{Payload: domain.ResumePayload{Reason: merged}}})
}

// StopTx settles the observed tool instances and records the stop in the
// caller's transaction so a turn owner can close the same fence atomically.
func StopTx(ctx context.Context, tx db.Tx, st *store.Store, session domain.Session, state domain.AgentState, request domain.StopRequest) (int64, error) {
	return agentcore.CancelTx(ctx, tx, st, session, state.PendingCalls, stopCommits(request))
}

func stopCommits(request domain.StopRequest) []store.CommitInput {
	failure := request.Failure
	var tail []store.CommitInput
	if request.ModelMessage != "" {
		tail = append(tail, store.CommitInput{Payload: domain.TurnAbortedPayload{
			AbortReason: failure.AbortReason, Message: request.ModelMessage,
		}})
	}
	if request.UserMessage != "" {
		tail = append(tail, store.CommitInput{Payload: domain.FailureNoticePayload{
			Cancelled: failure.Kind == domain.FailureKindCancelled, Message: request.UserMessage,
		}})
	}
	tail = append(tail, store.CommitInput{Payload: failure})
	// A retry may now see no pending tools. Both write paths use the same keys.
	if id := failure.StopCommandID; id != "" {
		for i, input := range tail {
			tail[i].SourceEventID = domain.StopSourceID(input.Payload.CommitType(), id)
		}
	}
	return tail
}
