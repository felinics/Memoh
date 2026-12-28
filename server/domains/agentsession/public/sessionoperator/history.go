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

// ConversationRequest selects a window or conditionally refreshes the latest one.
type ConversationRequest struct {
	// ConversationID is the caller's conversation UUID scoped to the current tenant and actor.
	ConversationID string
	// CheckMessageIDs lists canonical user message UUIDs to check across history. Empty skips the check.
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
	// RecordedMessageIDs lists the checked user message IDs found at the same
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

// UserMessage pairs the submitted text with its caller-assigned ID.
type UserMessage struct {
	// MessageID is the caller-assigned submission ID, empty when no customer ID is exposed.
	MessageID string
	// Text contains the visible text of the input.
	Text string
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

// Tool exposes only the invocation and result fields shown in chat.
type Tool struct {
	// InstanceID pairs this invocation with its result even if the provider reuses a call ID.
	InstanceID string
	// Name identifies the tool requested by the model.
	Name string
	// ArgumentsJSON contains the invocation arguments encoded as JSON.
	ArgumentsJSON string
	// ResultJSON contains the JSON result, or is empty before settlement.
	ResultJSON string
	// IsError marks a failed result. False alone does not imply settlement.
	IsError bool
	// TimeoutAt reports the UTC deadline of an unsettled wait invocation, or nil when not waiting.
	TimeoutAt *time.Time
}

// WorkGroup covers only settled tools, non-system progress notes, and customer-visible reasoning.
type WorkGroup struct {
	// First and Last bound the group inclusively for GetChatWork.
	First, Last *public.CommitPos
	// ToolCount, ProgressCount, and ReasoningCount count settled tool calls,
	// non-system progress notes, and customer-visible reasoning items, respectively.
	ToolCount, ProgressCount, ReasoningCount int64
	// OpenPage is present only for the trailing group on the latest conversation window.
	OpenPage *WorkPage
}

// Outcome is the customer-visible result of one completed turn.
type Outcome uint8

func (UserMessage) historyContent()   {}
func (Commentary) historyContent()    {}
func (FinalText) historyContent()     {}
func (Progress) historyContent()      {}
func (ReasoningText) historyContent() {}
func (Tool) historyContent()          {}
func (WorkGroup) historyContent()     {}
func (Outcome) historyContent()       {}
func (FailureNotice) historyContent() {}
func (FailureNotice) streamContent()  {}
