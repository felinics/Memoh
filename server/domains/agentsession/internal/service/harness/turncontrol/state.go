package turncontrol

import (
	"context"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	PhaseParked WatchdogAgentPhase = iota
	PhaseToolPending
	PhaseNeedsResume
	PhaseResuming
)

// WatchdogAgentPhase describes what a replacement owner must do at the durable head.
type WatchdogAgentPhase uint8

func StateAtHead(ctx context.Context, st *store.Store, r db.Reader, session domain.Session) (domain.AgentState, error) {
	return st.GetStateAt(ctx, r, store.GetStateAtParams{
		TenantID: session.TenantID, SessionID: session.ID,
		UpToCommitIndex: &session.HeadCommitIndex, ExpectedRevertClock: &session.RevertClock,
	})
}

// StateAtHeadLocked projects AgentState without revert_clock sandwich reads.
// Callers must hold FOR UPDATE on the session row or execute inside a REPEATABLE READ snapshot.
func StateAtHeadLocked(ctx context.Context, st *store.Store, r db.Reader, session domain.Session) (domain.AgentState, error) {
	return st.GetStateAt(ctx, r, store.GetStateAtParams{
		TenantID: session.TenantID, SessionID: session.ID,
		UpToCommitIndex: &session.HeadCommitIndex,
	})
}

func Completed(state domain.AgentState) bool {
	return state.Stage == domain.StateStageCompletedSuccess || state.Stage == domain.StateStageCompletedFailure
}

// HasExecutionWait reports whether state holds at least one bound workspace
// execution wait whose open turn must be preserved until settlement or cancellation.
func HasExecutionWait(state domain.AgentState) bool {
	return state.Stage == domain.StateStageAwaitPending &&
		slices.ContainsFunc(state.PendingCalls, domain.PendingToolCall.IsExecutionAwait)
}

// HasParkedAwait reports whether state is parked on at least one pending await call.
func HasParkedAwait(state domain.AgentState) bool {
	safe := state.AtSafePoint()
	return safe.Stage == domain.StateStageAwaitPending && len(safe.PendingCalls) > 0
}

// ProjectPhase classifies the committed head independently of the turn fence.
func ProjectPhase(state domain.AgentState) WatchdogAgentPhase {
	state = state.AtSafePoint()
	switch {
	case state.Stage == domain.StateStageResuming:
		return PhaseResuming
	case state.Stage == domain.StateStageToolPending:
		return PhaseToolPending
	case state.CanRequestLLM(), state.Stage == domain.StateStageAwaitPending && state.HasImmediateOutcome():
		return PhaseNeedsResume
	default:
		return PhaseParked
	}
}

// HasRunnableInput excludes notes, form creation, invalid entries and recovery itself. Only an
// admitted follow-up may outlive its predecessor's turn clock.
func HasRunnableInput(pending []store.TurnControl, session domain.Session) bool {
	for _, c := range pending {
		in, system, err := DecodeTurnControl(c)
		if err != nil || system || !in.MatchesManagedRevision(session.RevertClock) ||
			in.Command != nil && (in.Command.Kind == CommandProgress || in.Command.Kind == CommandCreateAsk) {
			continue
		}
		if in.IsFollowUp() || c.ExpectedTurnClock == session.TurnClock {
			return true
		}
	}
	return false
}

// TurnStarterSource returns the source ID that a queued control records in history when it opens or
// continues a turn. It reports false for controls that never do.
func TurnStarterSource(c store.TurnControl, revertClock int64) (string, bool) {
	in, _, err := DecodeTurnControl(c)
	if err != nil || !in.MatchesManagedRevision(revertClock) {
		return "", false
	}
	sys := in.System
	switch {
	case in.IsInput():
		return c.MessageID, true
	case in.Command != nil && in.Command.ExplicitlyRequestsResume():
		return domain.ControlSourceID(c.MessageID), true
	case sys == nil:
		return "", false
	case sys.ScheduleDelivery != nil:
		d := sys.ScheduleDelivery
		return store.ScheduleDelivery{ID: d.ScheduleID, Sequence: d.FireSeq}.SourceID(), true
	case sys.ExecutionUpdated != nil:
		return domain.ExecutionExitSourceID(sys.ExecutionUpdated.ExecutionID), true
	case sys.SubagentNotification != nil && sys.SubagentNotification.Kind != string(domain.SubagentNotificationKindCreated):
		return sys.SubagentNotification.SourceEventID, true
	default:
		return "", false
	}
}

// ExplicitlyRequestsResume describes queued intent. Only the committed group
// determines whether a processed control actually resumed inference.
func (cmd Command) ExplicitlyRequestsResume() bool {
	return cmd.Kind == CommandResume || cmd.Resume != nil && *cmd.Resume
}
