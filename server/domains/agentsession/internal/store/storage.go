package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const (
	// TurnOpenModeUser starts a customer-initiated turn and clears system_origin_turn_clock to NULL.
	TurnOpenModeUser TurnOpenMode = ""
	// TurnOpenModeSystemStart wakes a parked session for a system event or timeout, recording
	// the pre-advance parked turn_clock in system_origin_turn_clock.
	TurnOpenModeSystemStart TurnOpenMode = "system_start"
	// TurnOpenModeSystemTakeover takes over an active system-initiated turn, preserving its
	// existing system_origin_turn_clock verbatim.
	TurnOpenModeSystemTakeover TurnOpenMode = "system_takeover"
)

// ErrRetentionChanged reports that a non-system progress note or subagent creation event
// was appended after AppendCommitGroupParams.RetentionReadThrough.
var ErrRetentionChanged = errors.New("agentcore: retained non-main-track event appended after read-through index")

// SessionCreationAdmission holds the single-query admission read for a brand-new conversation turn.
type SessionCreationAdmission struct {
	SessionExists bool
	HasProvider   bool
	Provider      ProviderView
}

// ExistingSessionAdmissionParams configures the single-query admission read for an existing session.
type ExistingSessionAdmissionParams struct {
	TenantID           uuid.UUID
	SessionID          public.SessionID
	SourceEventIDs     []string
	OpeningMessageID   string
	OverrideProviderID llm.ProviderID
}

// ExistingSessionAdmission holds the single-query admission read for an existing session control.
type ExistingSessionAdmission struct {
	Session              domain.Session
	HasRecordedSourceID  bool
	OpeningIsUserMessage bool
	HasSettings          bool
	Settings             domain.LlmSettingsSnapshotPayload
	HasProvider          bool
	Provider             ProviderView
}

// CreateSessionParams specifies inputs for creating a new persisted agent session.
type CreateSessionParams struct {
	ID             public.SessionID
	TenantID       uuid.UUID
	ActorID        *uuid.UUID
	ConversationID *uuid.UUID
	Now            time.Time
}

// LockedSession carries row-locked session state observed under FOR UPDATE in an active transaction.
type LockedSession struct {
	Session        domain.Session
	LeaseTokenHash string
	ActorID        *uuid.UUID
	ConversationID *uuid.UUID
}

// TurnSnapshotParams configures a single-query MVCC snapshot of session header, state, and optional anchors.
type TurnSnapshotParams struct {
	TenantID          uuid.UUID
	SessionID         public.SessionID
	IncludeSettings   bool
	IncludeCompaction bool
	OpeningMessageID  string
}

// TurnSnapshotResult holds the consistent session header, projected state, and optional anchors read in one query.
type TurnSnapshotResult struct {
	Session      domain.Session
	State        domain.AgentState
	StateGroup   []domain.CommitRecord
	Settings     domain.CommitRecord
	HasSettings  bool
	Compaction   domain.CommitRecord
	Continuation domain.CommitRecord
	Usage        domain.CommitRecord
	HasUsage     bool
	OpeningInput *domain.CommitRecord
}

// SessionCursor identifies an exact keyset position in the (UpdatedAt DESC, ID DESC) session ordering.
type SessionCursor struct {
	UpdatedAt time.Time
	ID        public.SessionID
}

// TurnOpenMode controls how BeginTurn maintains system_origin_turn_clock atomically in AdvanceTurn.
type TurnOpenMode string

// SessionBaseline captures persisted session fence state read prior to lease verification.
type SessionBaseline struct {
	Exists                 bool
	RevertClock            int64
	TurnClock              int64
	TurnOpen               bool
	LeaseTokenHash         string
	CommitSeq              int64
	SystemOriginTurnClock  *int64
	CompletionSeq          int64
	CompletionResetPending bool
}

// BeginTurnParams specifies inputs for atomically advancing turn_clock and opening the turn.
type BeginTurnParams struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
	// TurnOpenMode controls how system_origin_turn_clock is updated in AdvanceTurn.
	TurnOpenMode TurnOpenMode
	// ExpectedTurnClock optionally fences BeginTurn against a stale worker that lost ownership
	// before acquiring the PostgreSQL session row lock.
	ExpectedTurnClock *int64
	// ExpectedLeaseTokenHash optionally fences BeginTurn against a concurrent lease holder
	// change that occurred between the baseline read and acquiring FOR UPDATE.
	ExpectedLeaseTokenHash *string
	// VerifyOwnership checks the locked session and its post-lock head before advancing the clock.
	VerifyOwnership func(context.Context, domain.Session) error
	Now             time.Time
}

// StopTurnParams specifies inputs for closing turn_open at a matched SessionFence.
type StopTurnParams struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
	Fence     domain.SessionFence
	Now       time.Time
}

// CommitInput pairs an optional caller-assigned CommitID and idempotency SourceEventID with a CommitPayload.
// Within one AppendCommitGroup call, SourceEventID must be either set on every part or empty on every part.
type CommitInput struct {
	ID            domain.CommitID
	Payload       domain.CommitPayload
	SourceEventID string
}

// AppendCommitGroupParams specifies a fenced atomic multi-part commit append.
// Caller-supplied SourceEventID values within Commits must be either all populated or all empty
// (mixed keyed and unkeyed parts in the same group are rejected).
type AppendCommitGroupParams struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
	Fence     domain.SessionFence
	// ExpectedMainTrackIndex optionally enforces optimistic fencing against the session's
	// MainTrackCommitIndex (unaffected by concurrent non-main-track ProgressNote/AskUser/Log writes).
	ExpectedMainTrackIndex *int64
	// ExpectedHeadIndex and ExpectedCommitSeq optionally enable a single-statement fenced
	// commit path for open leased turns; any mismatch falls back to the full locked path.
	ExpectedHeadIndex *int64
	ExpectedCommitSeq *int64
	// RetentionReadThrough optionally checks commit indices in (RetentionReadThrough, head] under
	// the session FOR UPDATE lock and returns a conflict wrapping ErrRetentionChanged when a
	// non-system ProgressNote or SubagentCreated commit arrived after the caller's read.
	// Nil or equal to the locked head performs no extra read; negative values or values above
	// head are rejected as invalid input.
	RetentionReadThrough *int64
	// CloseTurn atomically closes the turn and clears the lease digest with this group.
	// Requires AllowClosedTurn == false and an active open turn.
	CloseTurn bool
	// AllowClosedTurn permits appending while turn_open is false (for example session initialization
	// or out-of-turn control writes such as UserMessage/ProgressNote/AskUser while idle).
	AllowClosedTurn bool
	Commits         []CommitInput
	Now             time.Time
}

// AppendCommitGroupResult reports the committed group index, persisted records, whether
// the call matched an already-committed SourceEventID idempotently, and any completion
// lifecycle intents recorded atomically in the same transaction.
type AppendCommitGroupResult struct {
	CommitIndex       int64
	Records           []domain.CommitRecord
	AlreadyCommitted  bool
	CompletionIntents []domain.CompletionIntent
}

// PendingToolSettlement pairs an exact expected PendingToolCall instance with its completed result.
// Matching requires InstanceID and exact record equality rather than matching another instance by CallID.
type PendingToolSettlement struct {
	ExpectedCall    domain.PendingToolCall
	Result          domain.ToolResult
	SettlementKind  domain.ToolSettlementKind
	CompletedToolID domain.CommitID
}

// SettlePendingToolsParams atomically settles one or more exact-matched PendingToolCall instances
// under FOR UPDATE (deduplicated by InstanceID and checked with exact record equality without
// matching across batches by CallID), constructs authoritative Work.CompletedTool commits, writes
// the updated Snapshot.PendingTools (preserving unknown fields on untouched pending calls), and
// appends optional TrailingCommits under a single commit_index.
type SettlePendingToolsParams struct {
	// ExpectedMainTrackIndex fences a settlement of the entire observed batch.
	ExpectedMainTrackIndex *int64
	// ExpectedHeadIndex, ExpectedCommitSeq, and ExpectedPendingCalls optionally enable a
	// single-statement fenced tool settlement path for open leased turns; any mismatch
	// falls back to the full locked path.
	ExpectedHeadIndex    *int64
	ExpectedCommitSeq    *int64
	ExpectedPendingCalls []domain.PendingToolCall
	TenantID             uuid.UUID
	SessionID            public.SessionID
	Fence                domain.SessionFence
	Settlements          []PendingToolSettlement
	SnapshotID           domain.CommitID
	TrailingCommits      []CommitInput
	AllowClosedTurn      bool
	Now                  time.Time
}

// CompleteToolCallParams specifies an atomic single-call tool settlement with exact-instance CAS
// (matching InstanceID and full record equality) and optional TrailingCommits.
type CompleteToolCallParams struct {
	TenantID        uuid.UUID
	SessionID       public.SessionID
	Fence           domain.SessionFence
	ExpectedCall    domain.PendingToolCall
	Result          domain.ToolResult
	SettlementKind  domain.ToolSettlementKind
	CompletedToolID domain.CommitID
	SnapshotID      domain.CommitID
	TrailingCommits []CommitInput
	AllowClosedTurn bool
	Now             time.Time
}

// ReplacePendingToolParams specifies an atomic exact-instance CAS replacement of ExpectedCall with
// NewCall inside the latest Snapshot.PendingTools under FOR UPDATE.
// NewCall may only advance execution fields; it must preserve the invocation identity, output index,
// and call body (swapping to a different tool call is rejected).
type ReplacePendingToolParams struct {
	TenantID        uuid.UUID
	SessionID       public.SessionID
	Fence           domain.SessionFence
	ExpectedCall    domain.PendingToolCall
	NewCall         domain.PendingToolCall
	SnapshotID      domain.CommitID
	AllowClosedTurn bool
	Now             time.Time
}

// RevertToParams specifies an atomic history truncation back to TargetCommitIndex (>= 1)
// with two-clock fencing, post-truncation normalization (invalidating surviving continuations,
// clearing synchronous CLI asks, settling retained pending tools), and optional TrailingCommits.
type RevertToParams struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
	Fence     domain.SessionFence
	// TargetCommitIndex must be >= 1, <= current head_commit_index, and retain a valid
	// LlmSettingsSnapshotPayload at or before TargetCommitIndex.
	TargetCommitIndex int64
	// AllowClosedTurn permits reverting while turn_open is false (e.g. operator revert while idle).
	AllowClosedTurn bool
	// VerifyOwnership optionally re-checks the caller's lease under the session FOR UPDATE lock
	// before truncating commits or advancing revert_clock.
	VerifyOwnership func(context.Context) error
	// TrailingCommits optionally appends post-revert commits (e.g. Resume, Completed.Success, or a
	// system_notice ProgressNote) inside the same atomic normalization group.
	// TrailingCommits must not contain Continuation, Snapshot.PendingTools, Snapshot.AskUser,
	// or Work.CompletedTool payloads; post-revert normalization owns those entries.
	TrailingCommits []CommitInput
	Now             time.Time
}

// CommitRange defines a half-open commit_index interval (AfterCommitIndex, UpToCommitIndex]
// optionally restricted to CommitTypes.
type CommitRange struct {
	AfterCommitIndex int64
	UpToCommitIndex  *int64
	CommitTypes      []domain.CommitType
}

// GetCommitExactParams selects all part_index rows belonging to one CommitIndex.
type GetCommitExactParams struct {
	TenantID            uuid.UUID
	SessionID           public.SessionID
	CommitIndex         int64
	ExpectedRevertClock *int64
}

// ListCommitsRangeParams configures range and bounded group queries over commit history.
type ListCommitsRangeParams struct {
	TenantID            uuid.UUID
	SessionID           public.SessionID
	Range               CommitRange
	GroupLimit          int32
	FromEnd             bool
	ExpectedRevertClock *int64
}

// ListCommitsInPosSpanParams reads commit rows within an inclusive 2D (CommitIndex, PartIndex) span
// [FromPos, ToPos] for expanding folded work intervals or progress-note sub-ranges.
type ListCommitsInPosSpanParams struct {
	TenantID            uuid.UUID
	SessionID           public.SessionID
	FromPos             *public.CommitPos
	ToPos               *public.CommitPos
	CommitTypes         []domain.CommitType
	Limit               int32
	ExpectedRevertClock *int64
}

// CountCommitsParams configures indexed commit counting over a half-open range (After, UpTo].
type CountCommitsParams struct {
	TenantID            uuid.UUID
	SessionID           public.SessionID
	Range               CommitRange
	ExpectedRevertClock *int64
}

// GetLatestCommitByTypeParams locates the latest commit matching CommitType up to an optional boundary.
type GetLatestCommitByTypeParams struct {
	TenantID            uuid.UUID
	SessionID           public.SessionID
	CommitType          domain.CommitType
	UpToCommitIndex     *int64
	ExpectedRevertClock *int64
}

// GetStateAtParams projects AgentState at an optional CommitIndex boundary (nil means latest head).
type GetStateAtParams struct {
	TenantID            uuid.UUID
	SessionID           public.SessionID
	UpToCommitIndex     *int64
	ExpectedRevertClock *int64
}

// ListTopLevelIndexParams configures backward keyset pagination over outer-anchor (A = I - P) commits.
type ListTopLevelIndexParams struct {
	TenantID            uuid.UUID
	SessionID           public.SessionID
	Before              *public.CommitPos
	Limit               int32
	ExpectedRevertClock *int64
	// ChatHistory anchors completions and folds only settled tools and progress notes.
	ChatHistory bool
}

// WorkIntervalSummary describes one folded work interval S = W U P between two outer anchors.
type WorkIntervalSummary struct {
	WorkCount         int64
	ProgressNoteCount int64
	ReasoningCount    int64
	EventCount        int64
	FirstPos          *public.CommitPos
	FirstCreatedAt    *time.Time
	LastPos           *public.CommitPos
	LastCreatedAt     *time.Time
}

// TopLevelIndexEntry pairs one outer-anchor commit record with its immediately preceding folded work interval.
type TopLevelIndexEntry struct {
	Record        domain.CommitRecord
	PrecedingWork WorkIntervalSummary
}

// TopLevelIndexPage represents one chronological page of outer-anchor commits, folded work summaries,
// and (on page 1) the current open pending tool count within the same MVCC snapshot.
type TopLevelIndexPage struct {
	Entries          []TopLevelIndexEntry
	TrailingWork     WorkIntervalSummary
	OpenPendingCount int64
	HasMore          bool
}
