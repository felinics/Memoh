package sessionoperator

import (
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

// Turn outcomes reported in chronological history.
const (
	OutcomeSuccess Outcome = iota + 1
	OutcomeFailed
	OutcomeCancelled
	OutcomeInterrupted
	OutcomeMaxTokens
	OutcomeContentFilter
	OutcomeIncomplete
	OutcomeDeadlineExceeded
	OutcomeUpstreamFailed
	OutcomeRequestLimit
	OutcomeToolLimit
)

// SubagentEventKind values projected into conversation history.
const (
	SubagentEventCreated   SubagentEventKind = "created"
	SubagentEventCompleted SubagentEventKind = "completed"
	SubagentEventFailed    SubagentEventKind = "failed"
	SubagentEventAsk       SubagentEventKind = "ask"
)

// WorkEventKind values projected into customer-visible work groups.
const (
	WorkEventExecutionUpdated     WorkEventKind = "execution_updated"
	WorkEventDynamicEventObserved WorkEventKind = "dynamic_event_observed"
	WorkEventAwaitTimedOut        WorkEventKind = "await_timed_out"
)

// ConversationRequest selects a window or conditionally refreshes the latest one.
type ConversationRequest struct {
	// ConversationID is the caller's conversation UUID scoped to the current tenant and actor.
	ConversationID string
	// CheckMessageIDs lists canonical input message UUIDs to check across history. Empty skips the check.
	CheckMessageIDs []string
	// Before excludes this anchor and newer ones. Nil selects the latest window.
	Before *public.CommitPos
	// ExpectedRevertClock pins the history revision. Nil is allowed only without Before or KnownHeadCommitIndex.
	ExpectedRevertClock *int64
	// KnownHeadCommitIndex skips unchanged rows on refresh. Nil requests a full window and is required when paging.
	KnownHeadCommitIndex *int64
	// IncludeOpenWork includes the latest visible segments of the open work group on a fresh head.
	IncludeOpenWork bool
}

// Conversation pairs a chronological history window with the current observation.
type Conversation struct {
	// PendingAsks is the current collection on latest-window reads, even if unchanged.
	PendingAsks []PendingAsk
	// State includes live work even when the committed history is unchanged.
	State Observation
	// Items lists visible rows oldest first. An unchanged refresh omits these rows.
	Items []Item
	// NextBefore is the exclusive anchor for the next older window, or nil if none is returned.
	NextBefore *public.CommitPos
	// RecordedMessageIDs lists the checked input message IDs found at the same
	// history head, including outside this window and on unchanged reads.
	RecordedMessageIDs []string
	// Unchanged means to reuse only the previous rows and paging boundary.
	Unchanged bool
}

// WorkRequest expands the remaining inclusive span of a folded group.
type WorkRequest struct {
	// ConversationID is the customer-scoped conversation UUID that supplied the group.
	ConversationID string
	// ExpectedRevertClock must match the revision in which the group was read.
	ExpectedRevertClock int64
	// First and Last are required inclusive positions, each identifying a commit group and part.
	First, Last *public.CommitPos
	// Segmented returns progress summaries and only the direct work after the last note.
	// False reads individual items in an expanded note, oldest first.
	Segmented bool
	// Before is the exclusive upper bound for older segments. Keep First and Last fixed.
	Before *public.CommitPos
}

// WorkPage contains settled tools, progress notes, and visible reasoning in ascending position order.
type WorkPage struct {
	// Items lists visible tool results, progress notes, and reasoning items in increasing history order.
	Items []Item
	// NextFirst is the inclusive start for the next page with the same Last, or nil at the end.
	NextFirst *public.CommitPos
	// Segmented is true only when the server applied the requested segmentation.
	Segmented bool
	// NextBefore is the exclusive upper bound for older segments; use it as Before, never as NextFirst.
	NextBefore *public.CommitPos
}

// Item has a committed position unless it represents a pending tool instance.
type Item struct {
	// Pos identifies the committed part, or the first part of a group. It is nil for pending tools.
	Pos *public.CommitPos
	// ProgressWork summarizes the preceding work on a segmented progress row.
	// It is nil on a leaf note or an unsegmented page.
	ProgressWork *WorkGroup
	// Content holds the visible message, reasoning, tool, work group, notice, or turn outcome.
	Content ItemContent
}

// ItemContent is a closed set of customer-visible history rows.
type ItemContent interface{ historyContent() }

// ScheduleEvent projects a fired schedule trigger without impersonating a typed user message.
type ScheduleEvent struct {
	// ScheduleID identifies the schedule that triggered this wakeup.
	ScheduleID string
	// Description holds the human-readable schedule summary when recorded.
	Description string
	// Message holds the schedule prompt text delivered to the agent.
	Message string
}

// ExternalEvent projects an IM, webhook or execution steer event.
type ExternalEvent struct {
	// Source identifies the messaging or webhook integration, or is "execution" for a process.
	Source string
	// EventID optionally identifies the source event, or the submitting execution.
	EventID string
	// Text contains the visible text delivered by the external event.
	Text string
	// Attachments contains visible image or file attachments delivered by the event.
	Attachments []Attachment
}

// SubagentEventKind classifies one child-session lifecycle notification.
type SubagentEventKind string

// SubagentEvent projects a child-session lifecycle or question notification.
type SubagentEvent struct {
	// Kind classifies the child-session notification.
	Kind SubagentEventKind
	// SubagentID identifies the child session.
	SubagentID string
	// ChildConversationID identifies the child's customer-facing conversation UUID when known.
	ChildConversationID string
	// ChildName optionally names the child session.
	ChildName string
	// Role optionally records the child role label.
	Role string
	// AskID optionally identifies the child question for ask notifications.
	AskID int64
	// Summary optionally carries a brief completion or failure summary.
	Summary string
}

// UserMessage pairs the submitted text with its caller-assigned ID.
type UserMessage struct {
	// MessageID is the caller-assigned submission ID, empty when no customer ID is exposed.
	MessageID string
	// Text contains the visible text of the input.
	Text string
	// Attachments contains visible image or file attachments sent with the message.
	Attachments []Attachment
}

// Commentary is the visible text of an intermediate assistant message.
type Commentary string

// FinalText is the visible text of a final assistant message.
type FinalText string

// Progress is a progress note or system notice.
type Progress string

// ReasoningText is customer-visible reasoning text returned on demand from a work group.
type ReasoningText string

// FailureNotice is the display-only part of a failure group.
type FailureNotice string

// CompactionRejected projects an explicit non-steering compaction rejection notice.
type CompactionRejected struct {
	// Reason explains why manual compaction was rejected.
	Reason string
}

// WorkEventKind classifies a structured work-level event collapsed in work groups.
type WorkEventKind string

// WorkEvent projects a process-level wakeup or wait event without exposing private diagnostics.
type WorkEvent struct {
	// Kind classifies the work event subtype.
	Kind WorkEventKind
	// ExecutionID identifies the execution for execution_updated events.
	ExecutionID string
	// Status reports the observed execution phase for execution_updated events.
	Status string
	// ExitCode holds the confirmed exit code for finished execution_updated events.
	ExitCode *int32
	// EventID identifies the observed dynamic event for dynamic_event_observed events.
	EventID string
	// EventIDs lists awaited event identifiers for await_timed_out events.
	EventIDs []string
	// Message carries the human-readable wait message for await_timed_out events.
	Message string
}

// Tool exposes only the invocation and result fields shown in chat.
type Tool struct {
	// InstanceID pairs this invocation with its result even if the provider reuses a call ID.
	InstanceID string
	// Name identifies the tool requested by the model.
	Name string
	// Title is the sanitized, customer-visible single-line intent label for this invocation.
	Title string `json:",omitzero"`
	// ArgumentsJSON contains the invocation arguments encoded as JSON.
	ArgumentsJSON string
	// ResultJSON contains the JSON result, or is empty before settlement.
	ResultJSON string
	// IsError marks a failed result. False alone does not imply settlement.
	IsError bool
	// TimeoutAt reports the UTC deadline of an unsettled wait invocation, or nil when not waiting.
	TimeoutAt *time.Time
}

// WorkGroup covers settled tools, non-system progress notes, customer-visible reasoning, and work events.
type WorkGroup struct {
	// First and Last bound the group inclusively for GetChatWork.
	First, Last *public.CommitPos
	// ToolCount, ProgressCount, ReasoningCount, and EventCount count settled tool calls,
	// non-system progress notes, customer-visible reasoning items, and work events, respectively.
	ToolCount, ProgressCount, ReasoningCount, EventCount int64
	// OpenPage is present only for the trailing group on the latest conversation window.
	OpenPage *WorkPage
}

// Outcome is the customer-visible result of one completed turn.
type Outcome uint8

func (UserMessage) historyContent()        {}
func (ScheduleEvent) historyContent()      {}
func (ExternalEvent) historyContent()      {}
func (SubagentEvent) historyContent()      {}
func (CompactionRejected) historyContent() {}
func (WorkEvent) historyContent()          {}
func (Commentary) historyContent()         {}
func (FinalText) historyContent()          {}
func (Progress) historyContent()           {}
func (ReasoningText) historyContent()      {}
func (Tool) historyContent()               {}
func (WorkGroup) historyContent()          {}
func (Outcome) historyContent()            {}
func (FailureNotice) historyContent()      {}
func (FailureNotice) streamContent()       {}
