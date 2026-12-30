package domain

import op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"

// StateStage enumerates the 11 discrete persisted execution positions of an agent session.
const (
	// StateStageEmpty indicates the session has no state-bearing commits yet.
	StateStageEmpty = StateStage(op.StageEmpty)
	// StateStageUserMessage indicates pending user or process input ready for LLM inference.
	StateStageUserMessage = StateStage(op.StageUserMessage)
	// StateStageAssistantCommentary indicates interim commentary or reasoning ready to continue.
	StateStageAssistantCommentary = StateStage(op.StageAssistantCommentary)
	// StateStageAssistantFinal indicates a final assistant reply awaiting safe-point closure.
	StateStageAssistantFinal = StateStage(op.StageAssistantFinal)
	// StateStageToolPending indicates at least one ordinary tool call is still pending.
	StateStageToolPending = StateStage(op.StageToolPending)
	// StateStageAwaitPending indicates only asynchronous await calls remain pending.
	StateStageAwaitPending = StateStage(op.StageAwaitPending)
	// StateStageToolCompleted indicates tool execution converged with no remaining pending calls.
	StateStageToolCompleted = StateStage(op.StageToolCompleted)
	// StateStageResuming indicates an explicit Resume anchor is ready to continue inference.
	StateStageResuming = StateStage(op.StageResuming)
	// StateStageCompacted indicates a standalone non-transparent CompactionPoint without a Resume anchor.
	StateStageCompacted = StateStage(op.StageCompacted)
	// StateStageCompletedSuccess indicates a parked terminal success state.
	StateStageCompletedSuccess = StateStage(op.StageCompletedSuccess)
	// StateStageCompletedFailure indicates a parked terminal failure or cancellation state.
	StateStageCompletedFailure = StateStage(op.StageCompletedFailure)
)

// ResumeReason specifies the continuation policy carried by Resume commits and controls.
const (
	// ResumeReasonUserRequest indicates explicit user-initiated continuation (may retry terminal states).
	ResumeReasonUserRequest = ResumeReason(op.ResumeUserRequest)
	// ResumeReasonRecovery continues an interrupted turn (never retries terminal states).
	ResumeReasonRecovery = ResumeReason(op.ResumeRecovery)
	// ResumeReasonHandoff indicates continuation after a hard window reset requiring history handoff instructions.
	ResumeReasonHandoff = ResumeReason(op.ResumeHandoff)
)

// StateStage identifies the persisted execution position of an agent session.
type StateStage string

// ResumeReason identifies why an agent session is resuming inference.
type ResumeReason string

// AgentState represents the deterministic persisted execution position projected at a commit boundary.
type AgentState struct {
	// Stage classifies the session's current persisted position.
	Stage StateStage
	// PendingCalls holds active pending tool or await calls when Stage is ToolPending or AwaitPending.
	PendingCalls []PendingToolCall
	// ResumeReason holds the optional resume strategy when Stage is Resuming.
	ResumeReason ResumeReason
	// FailureReason holds the failure or cancellation detail when Stage is CompletedFailure.
	FailureReason string
	// FailureCancelled reports whether CompletedFailure resulted from an explicit cancellation.
	FailureCancelled bool
}

// IsValid reports whether r is a recognized non-empty ResumeReason.
func (r ResumeReason) IsValid() bool {
	return r == ResumeReasonUserRequest || r == ResumeReasonRecovery || r == ResumeReasonHandoff
}

// MergeResumeReason computes the symmetric lattice join of two resume reasons
// over the total order "" < Recovery < UserRequest < Handoff.
func MergeResumeReason(cur, next ResumeReason) ResumeReason {
	switch max(resumeReasonRank(cur), resumeReasonRank(next)) {
	case 3:
		return ResumeReasonHandoff
	case 2:
		return ResumeReasonUserRequest
	case 1:
		return ResumeReasonRecovery
	default:
		return ""
	}
}

func resumeReasonRank(r ResumeReason) int {
	switch r {
	case ResumeReasonHandoff:
		return 3
	case ResumeReasonUserRequest:
		return 2
	case ResumeReasonRecovery:
		return 1
	default:
		return 0
	}
}

// HasImmediateOutcome reports whether an AwaitPending state already carries at least one
// immediately resolvable outcome that must be settled before parking.
func (s AgentState) HasImmediateOutcome() bool {
	for _, call := range s.PendingCalls {
		if call.HasImmediateOutcome() {
			return true
		}
	}
	return false
}

// AtSafePoint normalizes a persisted position at a turn safe point:
// AssistantFinal and standalone non-transparent Compacted settle into CompletedSuccess.
func (s AgentState) AtSafePoint() AgentState {
	if s.Stage == StateStageAssistantFinal || s.Stage == StateStageCompacted {
		return AgentState{Stage: StateStageCompletedSuccess}
	}
	return s
}

// CanPark reports whether a turn can release its lease without leaving runnable work.
// AwaitPending sessions with an already-observed immediate outcome must settle rather than park.
func (s AgentState) CanPark(controlsEmpty bool) bool {
	if !controlsEmpty {
		return false
	}
	switch s.Stage {
	case StateStageCompletedSuccess, StateStageCompletedFailure:
		return true
	case StateStageAwaitPending:
		return !s.HasImmediateOutcome()
	default:
		return false
	}
}

// CanRequestLLM reports whether the persisted position permits initiating LLM inference directly
// without first persisting an explicit Resume anchor.
func (s AgentState) CanRequestLLM() bool {
	switch s.Stage {
	case StateStageUserMessage, StateStageAssistantCommentary, StateStageToolCompleted, StateStageResuming:
		return true
	default:
		return false
	}
}

// ResumesAfter resolves whether inference continues once a control has been
// applied to this state. A nil choice keeps the current execution intent:
// inference-ready work continues and any other position stays where it is.
func (s AgentState) ResumesAfter(choice *bool) bool {
	if choice != nil {
		return *choice
	}
	return s.CanRequestLLM()
}

// CanResume reports whether an explicit Resume control with reason may continue from this state.
// Only inference-ready states, ToolPending, and terminal Completed states accept Resume;
// AwaitPending must settle first, and recovery never retries terminal Completed states.
func (s AgentState) CanResume(reason ResumeReason) bool {
	if s.CanRequestLLM() || s.Stage == StateStageToolPending {
		return true
	}
	if s.Stage == StateStageCompletedSuccess || s.Stage == StateStageCompletedFailure {
		return reason == ResumeReasonUserRequest || reason == ResumeReasonHandoff
	}
	return false
}

// CanCompact reports whether manual or automatic compaction is legal from this persisted state.
func (s AgentState) CanCompact() bool {
	return s.Stage != StateStageEmpty &&
		s.Stage != StateStageToolPending &&
		s.Stage != StateStageAwaitPending
}
