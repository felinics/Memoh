package sessionoperator

import (
	"context"
	"time"
	"uuid"
)

// CodeManagedAskOutcomeUnknown means creation may have committed. Reconcile
// the original message ID rather than issuing a new command.
const CodeManagedAskOutcomeUnknown = "agentcore.managed_ask_outcome_unknown"

// ManagedAskCaller comes from the authenticated execution, never tool arguments.
type ManagedAskCaller struct {
	// TenantID owns the execution and session.
	TenantID uuid.UUID
	// ActorID is the customer who started the execution.
	ActorID uuid.UUID
	// SessionID is the canonical external ID of the originating session.
	SessionID string
	// WorkspaceID is the canonical external ID of the bound workspace.
	WorkspaceID string
	// ExecutionID is the canonical external ID of the calling process.
	ExecutionID string
}

// ManagedAskRequest selects one operation in the caller's session.
type ManagedAskRequest struct {
	// Action is create, wait, get or list.
	Action string
	// MessageID identifies the original create command across retries.
	MessageID string
	// Form contains the questions for create.
	Form AskForm
	// AskID selects one form for get or wait.
	AskID int64
	// After is the exclusive lower bound for list.
	After int64
	// Wait blocks create until the form is answered or the revision changes.
	Wait bool
}

// ManagedAskItem projects a validated form and its redacted response.
type ManagedAskItem struct {
	// AskID identifies the form within this session.
	AskID int64
	// Status is pending or answered.
	Status string
	// ResolvedEventID is the canonical dynamic event ID (ask:<session_id>:<ask_id>:answered)
	// that can be passed to await_event.
	ResolvedEventID string
	// Form contains the validated questions when present.
	Form *AskForm
	// Response contains the validated answer with non-skipped secret answers redacted.
	Response *AskResponse
	// CreatedAt records when the form was created.
	CreatedAt time.Time
	// AnsweredAt records when the form was answered.
	AnsweredAt time.Time
}

// ManagedAskResult reports durable state at one history revision.
type ManagedAskResult struct {
	// RevertClock identifies the observed revision.
	RevertClock int64
	// Items contains one result for create or get, or up to 32 in ascending ID order for list.
	Items []ManagedAskItem
	// NextAfter is the next exclusive list cursor, or zero on the last page.
	NextAfter int64
}

// ManagedAsks is the in-process capability for tools inside an agent execution.
type ManagedAsks interface {
	// CheckManagedAsk verifies the current session binding and execution origin.
	CheckManagedAsk(context.Context, ManagedAskCaller) error
	// ManagedAsk rechecks the caller and confirms creation before returning success.
	ManagedAsk(context.Context, ManagedAskCaller, ManagedAskRequest) (ManagedAskResult, error)
}
