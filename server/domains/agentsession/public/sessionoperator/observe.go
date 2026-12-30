package sessionoperator

import (
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

// ConversationSummary contains no internal session or principal identifiers.
type ConversationSummary struct {
	// ConversationID is the caller-assigned UUID scoped to the current tenant and actor.
	ConversationID string
	// Preview is an excerpt of the first user message, or empty if no text is available.
	Preview string
	// CreatedAt is when the conversation was created.
	CreatedAt time.Time
	// UpdatedAt is the last recorded update time used to order the directory.
	UpdatedAt time.Time
	// TurnClock is the current turn version, independent of the history position.
	TurnClock int64
	// TurnOpen reports an open turn or active work known to the queue.
	TurnOpen bool
	// Waiting reports a parked conversation with unsettled wait calls and no active turn.
	Waiting bool
	// Title is the user-assigned conversation title, or empty to fall back to Preview.
	Title string
	// ArchivedAt records when the conversation was archived, or nil when active.
	ArchivedAt *time.Time
	// SessionType classifies this conversation as "root" or "subagent".
	SessionType string
	// ParentConversationID identifies the direct parent conversation for subagents.
	ParentConversationID string
	// RootConversationID identifies the top-level root conversation for subagents.
	RootConversationID string
	// ChildCount reports the total number of direct child subagents.
	ChildCount int32
	// ActiveChildCount reports the number of currently running direct child subagents.
	ActiveChildCount int32
	// LatestOutcome reports the most recent settled turn outcome when available.
	LatestOutcome Outcome
	// HasPendingAsk reports whether this conversation has an unanswered ask form.
	HasPendingAsk bool
}

// HistoryHead identifies one immutable prefix within a history revision.
type HistoryHead struct {
	// RevertClock changes when history is reverted. Positions belong to this revision.
	RevertClock int64
	// HeadCommitIndex is the last committed group index at read time, or zero before any commit.
	HeadCommitIndex int64
}

// Observation replaces the entire prior view, including empty queues and errors.
type Observation struct {
	// Receipt is present on a rewind response, not on live observations.
	Receipt *ControlReceipt
	// TurnEvents describes the persisted turn before queue activity is merged.
	TurnEvents TurnEvents
	// HistoryHead identifies the committed history underlying this snapshot.
	HistoryHead
	// ConversationID is the customer-scoped conversation UUID.
	ConversationID string
	// Initialized reports whether the conversation exists in history. Queued input can appear first.
	Initialized bool
	// TurnClock is the version for the next submission, not a stream offset or history index.
	TurnClock int64
	// TurnOpen includes queued work even before the first turn starts.
	TurnOpen bool
	// CanAppend reports whether the active turn can accept another input.
	// It can change without a new history head and is rechecked at admission.
	CanAppend bool
	// Stage is the last committed execution step, or empty before initialization.
	Stage Stage
	// Phase describes live execution, or is empty when no phase is reported.
	Phase string
	// ActiveMessageID is the active or first queued submission's UUID, or empty if none is visible.
	ActiveMessageID string
	// Pending lists queued user messages in order. An empty list clears the previous queue.
	Pending []UserMessage
	// ErrorCode classifies the current failure, or is empty if none is reported.
	ErrorCode string
	// FailureNotice is optional customer-facing text and may be empty even on failure.
	FailureNotice string
	// Outcome is the settled turn result, or zero while work is active or no result is available.
	Outcome Outcome
	// Tools lists pending tool instances, including waits, at the committed head.
	Tools []ObservedTool
	// Settings holds the committed or queued initial selection, or its zero value if unavailable.
	Settings ObservedSettings
	// ResumeReason identifies why execution is resuming, or is empty outside a resume step.
	ResumeReason ResumeReason
	// LatestUsage reports the most recent recorded request across turns, or nil if none exists.
	LatestUsage *ObservedUsage
	// SessionType classifies this conversation as "root" or "subagent".
	SessionType string
	// ParentConversationID identifies the direct parent conversation for subagents.
	ParentConversationID string
	// RootConversationID identifies the top-level root conversation for subagents.
	RootConversationID string
	// Title is the custom display title or subagent name.
	Title string
}

// ObservedTool deliberately excludes model arguments, results and event payloads.
type ObservedTool struct {
	// InstanceID pairs pending and completed observations of the same invocation.
	InstanceID string
	// Name identifies the requested tool.
	Name string
	// Title is the sanitized public single-line intent label, never raw arguments or results.
	Title string
	// IsError marks a failed result. Pending calls also have a false value.
	IsError bool
}

// ObservedRecord never carries raw event bodies, reasoning, or continuation state.
type ObservedRecord struct {
	// Pos identifies this part within its commit group and history revision.
	Pos public.CommitPos
	// CommitType is the history category used by HistoryRange.CommitTypes.
	CommitType HistoryKind
	// CreatedAt is when the history part was recorded.
	CreatedAt time.Time
	// Message holds a visible history row, or nil for a record without one.
	Message *Item
	// Settings is the selection recorded by a settings snapshot, or nil for other records.
	Settings *ObservedSettings
	// Usage reports one model request, or is nil for other records.
	Usage *ObservedUsage
	// Tools lists the pending snapshot or a single completed invocation for tool records.
	Tools []ObservedTool
	// ResumeReason is the reason on a resume record, or empty otherwise.
	ResumeReason ResumeReason
}

// HistoryRange describes the matching parts in (After, UpTo] at one revision.
type HistoryRange struct {
	// ConversationID is the caller's conversation UUID scoped to the current tenant and actor.
	ConversationID string
	// RevertClock pins the expected revision. Nil accepts the current revision.
	RevertClock *int64
	// After excludes this commit group and all earlier groups. Zero starts at the beginning.
	After int64
	// UpTo includes this commit group. Nil reads through the current head.
	UpTo *int64
	// CommitTypes filters History and Count. Empty matches all categories; Usage always counts model requests.
	CommitTypes []HistoryKind
}

// HistoryPage always orders matching records chronologically.
type HistoryPage struct {
	// HistoryHead identifies the conversation revision and head, not the page boundaries.
	HistoryHead
	// Items lists visible matching parts oldest first, even when paging from the end.
	Items []ObservedRecord
	// Next is the remaining range for the same paging direction, or nil when exhausted.
	Next *HistoryRange
}

// IndexPage interleaves top-level anchors and their folded work summaries.
type IndexPage struct {
	// HistoryHead identifies the conversation revision and head used to build the index.
	HistoryHead
	// Items lists anchors and folded work spans in chronological order.
	Items []IndexItem
	// NextBefore is the exclusive anchor for the next older page, or nil at the beginning.
	NextBefore *public.CommitPos
	// OpenPendingCount counts calls in the latest pending snapshot on the first page only.
	OpenPendingCount int64
}

// IndexItem represents either a visible anchor or a range to expand on demand.
type IndexItem struct {
	// Anchor is the visible top-level record, or nil for a folded span.
	Anchor *ObservedRecord
	// Work summarizes a folded span, or is nil for an anchor.
	Work *WorkSpan
}
