package domain

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

// CompletionOccurrenceMetaVersion identifies the current correlation metadata schema
// attached to internal SubagentCompleted payloads.
const CompletionOccurrenceMetaVersion = 1

const (
	// NoticeUnset omits system_notice on the wire and only excludes exact LegacyRevertNoticeText from trim history.
	NoticeUnset NoticeState = iota
	// NoticeNormal encodes explicit "system_notice": false so ordinary notes stay distinct from legacy revert notices.
	NoticeNormal
	// NoticeSystem encodes explicit "system_notice": true for system notices excluded from customer display and trim history.
	NoticeSystem
)

const (
	// SessionTypeRoot identifies a top-level conversation session.
	SessionTypeRoot SessionType = "root"
	// SessionTypeSubagent identifies a delegated child subagent session.
	SessionTypeSubagent SessionType = "subagent"
)

// CommitType constants store the index categories persisted in
// public.agent_session_commits.commit_type, including fine-grained event subtypes
// and legacy coarse parent categories preserved for historical rows.
const (
	// CommitTypeIndexEventSteer is the legacy coarse category for steering index events.
	CommitTypeIndexEventSteer = CommitType(op.HistoryIndexEventSteer)
	// CommitTypeIndexEventSteerUserMessage marks a genuine user multimodal message steer event.
	CommitTypeIndexEventSteerUserMessage = CommitType(op.HistoryIndexEventSteerUserMessage)
	// CommitTypeIndexEventSteerAskUserAnswered marks a user answer to an ask-user form.
	CommitTypeIndexEventSteerAskUserAnswered = CommitType(op.HistoryIndexEventSteerAskUserAnswered)
	// CommitTypeIndexEventSteerSchedule marks a fired schedule trigger steer event.
	CommitTypeIndexEventSteerSchedule = CommitType(op.HistoryIndexEventSteerSchedule)
	// CommitTypeIndexEventSteerImEvent marks an external IM or webhook steer event.
	CommitTypeIndexEventSteerImEvent = CommitType(op.HistoryIndexEventSteerImEvent)
	// CommitTypeIndexEventSteerSubagentCompleted marks a child session completion steer event.
	CommitTypeIndexEventSteerSubagentCompleted = CommitType(op.HistoryIndexEventSteerSubagentCompleted)
	// CommitTypeIndexEventSteerSubagentAsk marks a child session question steer event.
	CommitTypeIndexEventSteerSubagentAsk = CommitType(op.HistoryIndexEventSteerSubagentAsk)
	// CommitTypeIndexEventSteerTurnAborted marks an explicit abort notice replayed to the model.
	CommitTypeIndexEventSteerTurnAborted = CommitType(op.HistoryIndexEventSteerTurnAborted)
	// CommitTypeIndexEventNoSteer is the legacy coarse category for non-steering index events.
	CommitTypeIndexEventNoSteer = CommitType(op.HistoryIndexEventNoSteer)
	// CommitTypeIndexEventNoSteerProgressNote marks a non-steering progress note or system notice.
	CommitTypeIndexEventNoSteerProgressNote = CommitType(op.HistoryIndexEventNoSteerProgressNote)
	// CommitTypeIndexEventNoSteerSubagentCreated marks a non-steering child session creation record.
	CommitTypeIndexEventNoSteerSubagentCreated = CommitType(op.HistoryIndexEventNoSteerSubagentCreated)
	// CommitTypeIndexEventNoSteerCompactionRejected marks a non-steering manual compaction rejection notice.
	CommitTypeIndexEventNoSteerCompactionRejected = CommitType(op.HistoryIndexEventNoSteerCompactionRej)
	// CommitTypeIndexEventNoSteerFailureNotice marks a UI-only failure or cancellation notice.
	CommitTypeIndexEventNoSteerFailureNotice = CommitType(op.HistoryIndexEventNoSteerFailureNotice)
	// CommitTypeAssistantMessageCommentary marks interim assistant commentary rendered top-level.
	CommitTypeAssistantMessageCommentary = CommitType(op.HistoryAssistantMessageCommentary)
	// CommitTypeAssistantMessageFinal marks the final assistant reply for a turn.
	CommitTypeAssistantMessageFinal = CommitType(op.HistoryAssistantMessageFinal)
	// CommitTypeCompactionPoint marks a new context-window replay boundary.
	CommitTypeCompactionPoint = CommitType(op.HistoryCompactionPoint)
	// CommitTypeContinuation marks a remote provider continuation identifier or explicit invalidation.
	CommitTypeContinuation = CommitType(op.HistoryContinuation)
	// CommitTypeCompletedSuccess marks a clean turn completion lifecycle anchor.
	CommitTypeCompletedSuccess = CommitType(op.HistoryCompletedSuccess)
	// CommitTypeCompletedFailure marks a failed or cancelled turn lifecycle anchor.
	CommitTypeCompletedFailure = CommitType(op.HistoryCompletedFailure)
	// CommitTypeResume marks an explicit resume lifecycle anchor.
	CommitTypeResume = CommitType(op.HistoryResume)
	// CommitTypeWorkCompletedTool marks a paired tool call and result collapsed in work groups.
	CommitTypeWorkCompletedTool = CommitType(op.HistoryWorkCompletedTool)
	// CommitTypeWorkEvent is the legacy coarse category for process-level work events.
	CommitTypeWorkEvent = CommitType(op.HistoryWorkEvent)
	// CommitTypeWorkEventExecutionUpdated marks an execution update event collapsed in work groups.
	CommitTypeWorkEventExecutionUpdated = CommitType(op.HistoryWorkEventExecutionUpdated)
	// CommitTypeWorkEventDynamicEventObserved marks an observed dynamic wait event collapsed in work groups.
	CommitTypeWorkEventDynamicEventObserved = CommitType(op.HistoryWorkEventDynamicEventObserved)
	// CommitTypeWorkEventAwaitTimedOut marks an await timeout event collapsed in work groups.
	CommitTypeWorkEventAwaitTimedOut = CommitType(op.HistoryWorkEventAwaitTimedOut)
	// CommitTypeWorkReasoning marks model reasoning output (visible or provider-encrypted).
	CommitTypeWorkReasoning = CommitType(op.HistoryWorkReasoning)
	// CommitTypeWorkUnknown marks an unrecognized native provider item preserved losslessly.
	CommitTypeWorkUnknown = CommitType(op.HistoryWorkUnknown)
	// CommitTypeSnapshotLlmSettings marks an effective LLM execution configuration snapshot.
	CommitTypeSnapshotLlmSettings = CommitType(op.HistorySnapshotLlmSettings)
	// CommitTypeSnapshotPendingTools marks the current snapshot of pending tool and await calls.
	CommitTypeSnapshotPendingTools = CommitType(op.HistorySnapshotPendingTools)
	// CommitTypeSnapshotAskUser marks the current state of pending and answered ask-user forms.
	CommitTypeSnapshotAskUser = CommitType(op.HistorySnapshotAskUser)
	// CommitTypeLogProviderRequest marks token usage and latency telemetry for a provider call.
	CommitTypeLogProviderRequest = CommitType(op.HistoryLogProviderRequest)
	// CommitTypeLogOther marks auxiliary diagnostic, observation, and retry logs excluded from model replay.
	CommitTypeLogOther = CommitType(op.HistoryLogOther)
)

// Discriminated payload.type values for leaf commit subtypes.
const (
	// PayloadTypeUserMessage identifies a user multimodal message steer event.
	PayloadTypeUserMessage = "IndexEvent.Steer.UserMessage"
	// PayloadTypeAskUserAnswered identifies a user answer or dismissal for an ask-user form.
	PayloadTypeAskUserAnswered = "IndexEvent.Steer.AskUserAnswered"
	// PayloadTypeSchedule identifies a scheduled trigger steer event.
	PayloadTypeSchedule = "IndexEvent.Steer.Schedule"
	// PayloadTypeImEvent identifies an external IM or webhook steer event.
	PayloadTypeImEvent = "IndexEvent.Steer.ImEvent"
	// PayloadTypeSubagentCompleted identifies a child session completion steer event.
	PayloadTypeSubagentCompleted = "IndexEvent.Steer.SubagentCompleted"
	// PayloadTypeSubagentAsk identifies a child session question steer event.
	PayloadTypeSubagentAsk = "IndexEvent.Steer.SubagentAsk"
	// PayloadTypeTurnAborted identifies an explicit abort notice replayed to the model.
	PayloadTypeTurnAborted = "IndexEvent.Steer.TurnAborted"

	// PayloadTypeProgressNote identifies a non-steering progress note or system notice.
	PayloadTypeProgressNote = "IndexEvent.NoSteer.ProgressNote"
	// LegacyRevertNoticeText is the text emitted by older revert notices that lacked an explicit system_notice flag.
	LegacyRevertNoticeText = "History reverted."
	// PayloadTypeSubagentCreated identifies a non-steering child session creation record.
	PayloadTypeSubagentCreated = "IndexEvent.NoSteer.SubagentCreated"
	// PayloadTypeCompactionRejected identifies a non-steering manual compaction rejection notice.
	PayloadTypeCompactionRejected = "IndexEvent.NoSteer.CompactionRejected"
	// PayloadTypeFailureNotice identifies a UI-only failure or cancellation notice not replayed to the model.
	PayloadTypeFailureNotice = "IndexEvent.NoSteer.FailureNotice"

	// PayloadTypeCompactionSummary identifies a text-summary compaction checkpoint.
	PayloadTypeCompactionSummary = "CompactionPoint.Summary"
	// PayloadTypeCompactionSwitchRepair identifies a transparent cross-provider switch repair checkpoint.
	PayloadTypeCompactionSwitchRepair = "CompactionPoint.SwitchRepair"
	// PayloadTypeCompactionSwitchPrune identifies a transparent cross-provider switch pruning checkpoint.
	PayloadTypeCompactionSwitchPrune = "CompactionPoint.SwitchPrune"
	// PayloadTypeCompactionHandoff identifies a transparent hard window-reset handoff checkpoint.
	PayloadTypeCompactionHandoff = "CompactionPoint.Handoff"

	// PayloadTypeContinuationGemini identifies a Gemini Interactions continuation.
	PayloadTypeContinuationGemini = "Continuation.Gemini"
	// PayloadTypeContinuationACP identifies an external ACP session continuation.
	PayloadTypeContinuationACP = "Continuation.Acp"
	// PayloadTypeContinuationInvalid identifies an explicit remote continuation invalidation marker.
	PayloadTypeContinuationInvalid = "Continuation.Invalid"

	// PayloadTypeExecutionUpdated identifies a change to the original execution's result.
	PayloadTypeExecutionUpdated = "Work.Event.ExecutionUpdated"
	// PayloadTypeDynamicEventObserved identifies an observed dynamic wait event delivered as work.
	PayloadTypeDynamicEventObserved = "Work.Event.DynamicEventObserved"
	// PayloadTypeAwaitTimedOut identifies an await timeout signal delivered as work.
	PayloadTypeAwaitTimedOut = "Work.Event.AwaitTimedOut"

	// PayloadTypeLogRetry identifies a retry backoff diagnostic log entry.
	PayloadTypeLogRetry = "Log.Other.Retry"
	// PayloadTypeLogDiagnostic identifies a general diagnostic log entry.
	PayloadTypeLogDiagnostic = "Log.Other.Diagnostic"
	// PayloadTypeLogResponsesObservation identifies a provider dispatch/receipt observation entry.
	PayloadTypeLogResponsesObservation = "Log.Other.ResponsesObservation"
	// PayloadTypeLogGeminiModelSteps identifies a preserved native Gemini signed step sequence.
	PayloadTypeLogGeminiModelSteps = "Log.Other.GeminiModelSteps"
)

// FailureKind distinguishes execution failures from explicit cancellations on Completed.Failure commits.
const (
	// FailureKindFailed indicates an unrecoverable execution error.
	FailureKindFailed FailureKind = "failed"
	// FailureKindCancelled indicates an explicit stop or cancellation.
	FailureKindCancelled FailureKind = "cancelled"
)

// ToolSettlementKind classifies how a pending tool call was settled for budget accounting.
const (
	// SettlementExecuted marks a tool call that was actually executed (including tool errors).
	SettlementExecuted ToolSettlementKind = "executed"
	// SettlementCancelled marks a tool call cleared by stop, recovery, or revert without execution.
	SettlementCancelled ToolSettlementKind = "cancelled"
	// SettlementInterrupted marks an await call interrupted by new user input.
	SettlementInterrupted ToolSettlementKind = "interrupted"
)

// AbortReason classifies why an execution turn was aborted or failed.
const (
	// AbortReasonCancelled indicates an explicit user or operator cancellation.
	AbortReasonCancelled AbortReason = "cancelled"
	// AbortReasonInterrupted indicates an involuntary execution interruption (e.g. crash or preemption).
	AbortReasonInterrupted AbortReason = "interrupted"
	// AbortReasonFailed indicates an execution or upstream error.
	AbortReasonFailed AbortReason = "failed"
	// AbortReasonNonMessageStop indicates a turn stopped without producing a user-visible reply.
	AbortReasonNonMessageStop AbortReason = "non_message_stop"
	// AbortReasonDeadlineExceeded indicates that the request ran out of time.
	AbortReasonDeadlineExceeded AbortReason = "deadline_exceeded"
	// AbortReasonUpstreamFailed indicates a provider request failure.
	AbortReasonUpstreamFailed AbortReason = "upstream_failed"
	// AbortReasonRequestLimit and AbortReasonToolLimit identify the exhausted turn budget.
	AbortReasonRequestLimit AbortReason = "request_limit"
	AbortReasonToolLimit    AbortReason = "tool_limit"
	// AbortReasonMaxTokens and AbortReasonContentFilter preserve normalized model stops.
	AbortReasonMaxTokens     AbortReason = AbortReason(llm.FinishReasonMaxTokens)
	AbortReasonContentFilter AbortReason = AbortReason(llm.FinishReasonContentFilter)
)

// CompletionOutcome reports whether a child subagent finished cleanly or with failure.
const (
	// CompletionOutcomeSuccess indicates the child session ended in Completed.Success.
	CompletionOutcomeSuccess CompletionOutcome = "success"
	// CompletionOutcomeFailure indicates the child session ended in Completed.Failure.
	CompletionOutcomeFailure CompletionOutcome = "failure"
)

// MessagePartType classifies one multimodal content part inside a message.
const (
	// MessagePartTypeText identifies a plain or markdown text part.
	MessagePartTypeText MessagePartType = "text"
	// MessagePartTypeImage identifies an image attachment or reference.
	MessagePartTypeImage MessagePartType = "image"
	// MessagePartTypeFile identifies a generic file attachment or reference.
	MessagePartTypeFile MessagePartType = "file"
	// MessagePartTypeAudio identifies an audio attachment part (rejected by Validate because replay does not support audio).
	MessagePartTypeAudio MessagePartType = "audio"
)

// PendingCallKind classifies the runtime category of one PendingToolCall entry.
const (
	// PendingCallKindTool identifies an ordinary synchronous or parallel tool invocation.
	PendingCallKindTool PendingCallKind = "tool"
	// PendingCallKindStartExecution identifies a request to start a workspace execution.
	PendingCallKindStartExecution PendingCallKind = "spawn_script"
	// PendingCallKindAwaitExecution follows the original start without dispatching it again.
	PendingCallKindAwaitExecution PendingCallKind = "await_execution"
	// PendingCallKindAwaitEvent requests an update on an existing execution.
	PendingCallKindAwaitEvent PendingCallKind = "await_event"
	// PendingCallKindReadOutput reads an existing execution without registering a wait.
	PendingCallKindReadOutput PendingCallKind = "read_output"
	// PendingCallKindWriteStdin writes verbatim UTF-8 input to an active execution.
	PendingCallKindWriteStdin PendingCallKind = "write_stdin"
	// PendingCallKindStopExecution requests a stop without waiting for exit.
	PendingCallKindStopExecution PendingCallKind = "stop_execution"
	// PendingCallKindApplyPatch changes project files without creating an execution.
	PendingCallKindApplyPatch PendingCallKind = "apply_patch"
)

// AskUserStatus represents the two-state lifecycle of an AskUserEntry record.
const (
	// AskUserStatusPending indicates the form is awaiting a user response.
	AskUserStatusPending AskUserStatus = "pending"
	// AskUserStatusAnswered indicates the form has been answered or explicitly dismissed.
	AskUserStatusAnswered AskUserStatus = "answered"
)

// AskUserDeliveryMode classifies how an AskUser form is delivered and settled.
const (
	// AskUserDeliverySteerTurn delivers the answer asynchronously via the session steer queue.
	AskUserDeliverySteerTurn AskUserDeliveryMode = "steer_turn"
	// AskUserDeliverySynchronousCLI blocks a synchronous CLI caller and is cleared on revert.
	AskUserDeliverySynchronousCLI AskUserDeliveryMode = "synchronous_cli"
)

// AskUserSource identifies whether an AskUser form originated from built-in tools or an external ACP peer.
const (
	// AskUserSourceBuiltin identifies a form created by a built-in tool or CLI command.
	AskUserSourceBuiltin AskUserSource = "builtin"
	// AskUserSourceACPNative identifies a form originating from a native external ACP session prompt.
	AskUserSourceACPNative AskUserSource = "acp_native"
)

var (
	// ErrNativeNUL signals that JSONB storage would change a provider identity or replay value.
	ErrNativeNUL = errors.New("agentcore: native value contains NUL")

	indexEventSteerCommitTypes = []CommitType{
		CommitTypeIndexEventSteer,
		CommitTypeIndexEventSteerUserMessage,
		CommitTypeIndexEventSteerAskUserAnswered,
		CommitTypeIndexEventSteerSchedule,
		CommitTypeIndexEventSteerImEvent,
		CommitTypeIndexEventSteerSubagentCompleted,
		CommitTypeIndexEventSteerSubagentAsk,
		CommitTypeIndexEventSteerTurnAborted,
	}

	indexEventNoSteerCommitTypes = []CommitType{
		CommitTypeIndexEventNoSteer,
		CommitTypeIndexEventNoSteerProgressNote,
		CommitTypeIndexEventNoSteerSubagentCreated,
		CommitTypeIndexEventNoSteerCompactionRejected,
		CommitTypeIndexEventNoSteerFailureNotice,
	}

	workEventCommitTypes = []CommitType{
		CommitTypeWorkEvent,
		CommitTypeWorkEventExecutionUpdated,
		CommitTypeWorkEventDynamicEventObserved,
		CommitTypeWorkEventAwaitTimedOut,
	}

	topLevelCommitTypes = []CommitType{
		CommitTypeIndexEventSteer,
		CommitTypeIndexEventSteerUserMessage,
		CommitTypeIndexEventSteerAskUserAnswered,
		CommitTypeIndexEventSteerSchedule,
		CommitTypeIndexEventSteerImEvent,
		CommitTypeIndexEventSteerSubagentCompleted,
		CommitTypeIndexEventSteerSubagentAsk,
		CommitTypeIndexEventSteerTurnAborted,
		CommitTypeIndexEventNoSteer,
		CommitTypeIndexEventNoSteerProgressNote,
		CommitTypeIndexEventNoSteerSubagentCreated,
		CommitTypeIndexEventNoSteerCompactionRejected,
		CommitTypeIndexEventNoSteerFailureNotice,
		CommitTypeAssistantMessageCommentary,
		CommitTypeAssistantMessageFinal,
		CommitTypeCompactionPoint,
	}

	workCommitTypes = []CommitType{
		CommitTypeWorkCompletedTool,
		CommitTypeWorkEvent,
		CommitTypeWorkEventExecutionUpdated,
		CommitTypeWorkEventDynamicEventObserved,
		CommitTypeWorkEventAwaitTimedOut,
		CommitTypeWorkReasoning,
		CommitTypeWorkUnknown,
	}

	stateHistoryCommitTypes = []CommitType{
		CommitTypeIndexEventSteer,
		CommitTypeIndexEventSteerUserMessage,
		CommitTypeIndexEventSteerAskUserAnswered,
		CommitTypeIndexEventSteerSchedule,
		CommitTypeIndexEventSteerImEvent,
		CommitTypeIndexEventSteerSubagentCompleted,
		CommitTypeIndexEventSteerSubagentAsk,
		CommitTypeIndexEventSteerTurnAborted,
		CommitTypeAssistantMessageCommentary,
		CommitTypeAssistantMessageFinal,
		CommitTypeCompactionPoint,
		CommitTypeCompletedSuccess,
		CommitTypeCompletedFailure,
		CommitTypeResume,
		CommitTypeWorkCompletedTool,
		CommitTypeWorkEvent,
		CommitTypeWorkEventExecutionUpdated,
		CommitTypeWorkEventDynamicEventObserved,
		CommitTypeWorkEventAwaitTimedOut,
		CommitTypeWorkReasoning,
		CommitTypeWorkUnknown,
	}

	nonMainTrackCommitTypes = []CommitType{
		CommitTypeIndexEventNoSteer,
		CommitTypeIndexEventNoSteerProgressNote,
		CommitTypeIndexEventNoSteerSubagentCreated,
		CommitTypeIndexEventNoSteerCompactionRejected,
		CommitTypeIndexEventNoSteerFailureNotice,
		CommitTypeSnapshotAskUser,
		CommitTypeLogProviderRequest,
		CommitTypeLogOther,
	}

	payloadCodecs = buildPayloadCodecs()
)

// CommitType identifies the coarse-grained index category stored in agent_session_commits.commit_type.
type CommitType string

// FailureKind classifies a Completed.Failure commit.
type FailureKind string

// ToolSettlementKind classifies how a completed tool call was settled.
type ToolSettlementKind string

// AbortReason classifies why a turn failed or aborted.
type AbortReason string

// CompletionOutcome classifies the final outcome of a child subagent session.
type CompletionOutcome string

// PendingCallKind classifies the runtime category of a PendingToolCall entry.
type PendingCallKind string

// AskUserStatus classifies the two-state status of an AskUserEntry.
type AskUserStatus string

// AskUserDeliveryMode classifies the delivery mode of an AskUserEntry.
type AskUserDeliveryMode string

// AskUserSource classifies the source of an AskUserEntry.
type AskUserSource string

// MessagePartType classifies the kind of a MessagePart.
type MessagePartType string

// SessionFence carries the two monotonic logical clocks required to fence turn-scoped session writes.
type SessionFence struct {
	// RevertClock must match the session's current revert_clock.
	RevertClock int64
	// TurnClock must match the session's current turn_clock.
	TurnClock int64
}

// SessionType classifies whether a session is a top-level root conversation or a delegated child subagent.
type SessionType string

// Session represents a persisted agent session header and its execution clocks.
type Session struct {
	// ID is the typed UUIDv7 session identifier.
	ID public.SessionID
	// TenantID is the owning tenant UUID enforced by PostgreSQL FORCE RLS.
	TenantID uuid.UUID
	// RevertClock increments atomically only on RevertTo, invalidating cached pre-revert history.
	RevertClock int64
	// TurnClock increments atomically on every BeginTurn to fence out stale workers.
	TurnClock int64
	// TurnOpen reports whether TurnClock is currently open for active-turn mutations.
	TurnOpen bool
	// HeadCommitIndex is the highest committed logical index across all commit types (0 for an empty session).
	HeadCommitIndex int64
	// MainTrackCommitIndex is the highest committed logical index excluding non-main-track commit types.
	MainTrackCommitIndex int64
	// NextAwaitTimeoutAt is a recovery check time. Only a parked session projects its exact earliest deadline.
	NextAwaitTimeoutAt *time.Time
	// SystemOriginTurnClock records the pre-advance parked turn_clock of an active system-initiated turn (nil for user turns or closed turns).
	SystemOriginTurnClock *int64
	// CompletionSeq is the monotonic primary lifecycle sequence watermark for session completion intents.
	CompletionSeq int64
	// CompletionResetPending marks an unpublished change. The runner publishes an open
	// terminal head on close. Readers can reconcile a closed result or a reset owed
	// after an outage, including a first completion at sequence zero.
	CompletionResetPending bool
	// CommitSeq is the monotonic per-session commit-mutation sequence stored on agent_sessions.
	CommitSeq int64
	// SessionType distinguishes root conversations from delegated child subagents.
	SessionType SessionType
	// ParentSessionID identifies the direct parent session for subagents, or nil for root sessions.
	ParentSessionID *public.SessionID
	// RootSessionID identifies the top-level root session for subagents (or self/nil for roots).
	RootSessionID *public.SessionID
	// Title holds the display title or subagent name stored on agent_sessions.
	Title string
	// ConversationID holds the customer-facing conversation UUID when assigned.
	ConversationID uuid.UUID
	// ParentConversationID holds the direct parent's conversation UUID when loaded via snapshot.
	ParentConversationID *uuid.UUID
	// RootConversationID holds the root session's conversation UUID when loaded via snapshot.
	RootConversationID *uuid.UUID
	// CreatedAt is the UTC creation timestamp of the session.
	CreatedAt time.Time
	// UpdatedAt is the UTC timestamp of the latest session or commit mutation.
	UpdatedAt time.Time
}

// CommitRecord represents one persisted row in public.agent_session_commits.
type CommitRecord struct {
	// ID is the typed UUIDv7 row identifier.
	ID CommitID
	// TenantID is the owning tenant UUID.
	TenantID uuid.UUID
	// SessionID is the owning agent session identifier.
	SessionID public.SessionID
	// CommitIndex is the 1-based monotonic logical commit group index.
	CommitIndex int64
	// PartIndex is the 0-based deterministic ordering index within a CommitIndex group.
	PartIndex int32
	// CommitType is the coarse-grained index category column value.
	CommitType CommitType
	// Payload is the strongly typed decoded commit payload (or RawPayload for unrecognized future subtypes).
	Payload CommitPayload
	// SourceEventID is the optional caller-supplied idempotency key persisted on this part.
	SourceEventID string
	// CreatedAt is the UTC creation timestamp of this commit row.
	CreatedAt time.Time
}

// CommitPayload is the sealed interface implemented by all strongly typed AgentCore commit payloads.
type CommitPayload interface {
	// CommitType returns the coarse-grained commit_type index category for this payload.
	CommitType() CommitType
	// PayloadType returns the exact discriminated JSON payload.type value.
	PayloadType() string
	// Validate checks structural invariants on the payload prior to persistence.
	Validate() error
	sealedCommitPayload()
}

// WorkspaceCwd records the environment-scoped working directory for settings or continuations.
type WorkspaceCwd struct {
	// EnvironmentID identifies the host environment owning Path.
	EnvironmentID string `json:"environment_id"`
	// Path is the workspace directory path within EnvironmentID.
	Path string `json:"path"`
}

// MessagePart represents one multimodal content part inside a user, IM, or assistant message.
type MessagePart struct {
	// Type classifies the part kind (MessagePartTypeText, MessagePartTypeImage, MessagePartTypeFile, or MessagePartTypeAudio).
	Type MessagePartType `json:"type"`
	// Text carries textual content when Type is "text" or captions alongside media references.
	Text string `json:"text,omitzero"`
	// MIMEType optionally records the media MIME type for object-storage references.
	MIMEType string `json:"mime_type,omitzero"`
	// StorageKey optionally references binary content stored in external object storage.
	StorageKey string `json:"storage_key,omitzero"`
	// URL optionally references an external or signed media URL.
	URL string `json:"url,omitzero"`
	// Name optionally holds a display filename for file attachments.
	Name string `json:"name,omitzero"`
	// Metadata optionally preserves arbitrary structured metadata losslessly.
	Metadata jsontext.Value `json:"metadata,omitzero"`
}

// ToolCall describes a model-issued tool invocation.
type ToolCall struct {
	// InstanceID uniquely identifies this persisted tool invocation instance.
	InstanceID string `json:"instance_id"`
	// ItemID is the output item ID, distinct from the result correlation ID.
	ItemID string `json:"item_id,omitzero"`
	// Signature accompanies the original call on full replay.
	Signature string `json:"signature,omitzero"`
	// CallID carries the provider tool-call correlation identifier.
	CallID string `json:"call_id"`
	// Name identifies the invoked tool.
	Name string `json:"name"`
	// Arguments holds the raw JSON arguments passed to the tool.
	Arguments jsontext.Value `json:"arguments,omitzero"`
	// Raw optionally preserves provider-native tool-call metadata losslessly.
	Raw jsontext.Value `json:"raw,omitzero"`
}

// ToolResult describes the completed outcome of a tool invocation.
type ToolResult struct {
	// Output holds a JSON value or a quoted string when Parts is empty.
	Output jsontext.Value `json:"output,omitzero"`
	// Parts carries ordered text and media instead of Output.
	Parts []MessagePart `json:"parts,omitzero"`
	// IsError indicates whether the tool execution returned an error result.
	IsError bool `json:"is_error,omitzero"`
	// Raw optionally preserves provider-native tool-result metadata losslessly.
	Raw jsontext.Value `json:"raw,omitzero"`
}

// PendingToolCall describes an in-flight tool or await call stored inside Snapshot.PendingTools.
type PendingToolCall struct {
	// InstanceID uniquely identifies this persisted pending tool invocation instance.
	InstanceID string `json:"instance_id"`
	// Signature preserves the provider signature until the call is settled.
	Signature string `json:"signature,omitzero"`
	// CallID carries the provider tool-call correlation identifier.
	CallID string `json:"call_id"`
	// Name identifies the pending tool.
	Name string `json:"name"`
	// Kind classifies the pending invocation (defaults to PendingCallKindTool when empty).
	Kind PendingCallKind `json:"kind,omitzero"`
	// ItemID optionally preserves the provider-native output item identifier.
	ItemID string `json:"item_id,omitzero"`
	// OutputIndex optionally records the 0-based provider output position of this call.
	OutputIndex *int `json:"output_index,omitzero"`
	// Arguments holds the raw JSON arguments for the pending tool call.
	Arguments jsontext.Value `json:"arguments,omitzero"`
	// WorkspaceID binds the invocation to the workspace selected by the user.
	WorkspaceID string `json:"workspace_id,omitzero"`
	// ExecutionID identifies the original attempt, even if its outcome is unknown.
	ExecutionID string `json:"execution_id,omitzero"`
	// DispatchID identifies the worker's persisted dispatch for this invocation.
	DispatchID string `json:"dispatch_id,omitzero"`
	// TimeoutDuration is an uncommitted intent. Only the anchored deadline is durable.
	TimeoutDuration time.Duration `json:"-"`
	// TimeoutAt records the absolute deadline for an await call, not the lifetime of a process.
	TimeoutAt *time.Time `json:"timeout_at,omitzero"`
	// ImmediateOutcome optionally records an already-observed event payload requiring immediate settlement.
	ImmediateOutcome jsontext.Value `json:"immediate_outcome,omitzero"`
	// AwaitMeta optionally stores structured await anchor or filter metadata.
	AwaitMeta jsontext.Value `json:"await_meta,omitzero"`
	// Raw optionally preserves provider-native pending call fields losslessly.
	Raw jsontext.Value `json:"raw,omitzero"`
	// Extra preserves unknown forward-compatible JSON object members across rolling read-modify-write updates.
	Extra jsontext.Value `json:",embed"`
}

// UserMessagePayload holds an IndexEvent.Steer.UserMessage payload.
type UserMessagePayload struct {
	// Parts contains one or more multimodal message parts.
	Parts []MessagePart `json:"parts"`
}

// AskUserAnsweredPayload holds an IndexEvent.Steer.AskUserAnswered payload.
type AskUserAnsweredPayload struct {
	// AskID identifies the answered ask-user form.
	AskID int64 `json:"ask_id"`
	// Questions holds the structured JSON questions presented to the user.
	Questions jsontext.Value `json:"questions"`
	// Answer holds the structured JSON answer or explicit dismissal payload.
	Answer jsontext.Value `json:"answer"`
}

// SchedulePayload holds an IndexEvent.Steer.Schedule payload.
type SchedulePayload struct {
	// ScheduleID identifies the schedule that triggered this wakeup.
	ScheduleID string `json:"schedule_id"`
	// Description optionally carries the human-readable schedule summary.
	Description string `json:"description,omitzero"`
	// Message carries the schedule prompt text.
	Message string `json:"message"`
	// Metadata optionally preserves schedule trigger metadata.
	Metadata jsontext.Value `json:"metadata,omitzero"`
}

// ImEventPayload holds an IndexEvent.Steer.ImEvent payload.
type ImEventPayload struct {
	// Source identifies the external messaging or webhook integration source.
	Source string `json:"source"`
	// EventID optionally identifies the external source event for deduplication or tracing.
	EventID string `json:"event_id,omitzero"`
	// Parts contains multimodal content delivered by the external event.
	Parts []MessagePart `json:"parts"`
	// Metadata optionally preserves source-specific structured metadata.
	Metadata jsontext.Value `json:"metadata,omitzero"`
}

// CompletionOccurrenceMeta carries internal correlation metadata linking a
// parent SubagentCompleted notification to its canonical completion occurrence.
type CompletionOccurrenceMeta struct {
	Version             int    `json:"version"`
	CompletionSourceID  string `json:"completion_source_id"`
	RevertClock         int64  `json:"revert_clock"`
	TerminalCommitIndex int64  `json:"terminal_commit_index"`
}

// SubagentCompletedPayload holds an IndexEvent.Steer.SubagentCompleted payload.
type SubagentCompletedPayload struct {
	// SubagentID identifies the completed child session.
	SubagentID public.SessionID `json:"subagent_id"`
	// ChildConversationID optionally records the child's customer-facing conversation UUID.
	ChildConversationID string `json:"child_conversation_id,omitzero"`
	// ChildName optionally records the child agent's display name.
	ChildName string `json:"child_name,omitzero"`
	// Outcome reports whether the child session succeeded or failed.
	Outcome CompletionOutcome `json:"outcome"`
	// CompletionEventID optionally records the durable child completion event identifier.
	CompletionEventID string `json:"completion_event_id,omitzero"`
	// Summary optionally holds a brief human- or model-facing completion summary.
	Summary string `json:"summary,omitzero"`
	// Metadata optionally preserves structured completion metadata.
	Metadata jsontext.Value `json:"metadata,omitzero"`
}

// SubagentAskPayload holds an IndexEvent.Steer.SubagentAsk payload.
type SubagentAskPayload struct {
	// SubagentID identifies the child session asking a question.
	SubagentID public.SessionID `json:"subagent_id"`
	// ChildConversationID optionally records the child's customer-facing conversation UUID.
	ChildConversationID string `json:"child_conversation_id,omitzero"`
	// ChildName optionally records the child agent's display name.
	ChildName string `json:"child_name,omitzero"`
	// AskID identifies the child question within the child session.
	AskID int64 `json:"ask_id"`
	// ExpectedEpoch records the child session's revert_clock fencing answers against stale branches.
	ExpectedEpoch int64 `json:"expected_epoch,omitzero"`
	// Questions holds the structured JSON question payload.
	Questions jsontext.Value `json:"questions"`
}

// TurnAbortedPayload holds an IndexEvent.Steer.TurnAborted payload replayed to the model.
type TurnAbortedPayload struct {
	// AbortReason classifies the structured reason the turn aborted.
	AbortReason AbortReason `json:"abort_reason,omitzero"`
	// Message explains the explicit abort reason to the model.
	Message string `json:"message,omitzero"`
	// RawStopReason optionally preserves a provider-native stop reason token.
	RawStopReason string `json:"raw_stop_reason,omitzero"`
}

// NoticeState encodes ProgressNotePayload.system_notice as omitted, false, or true.
type NoticeState uint8

// ProgressNotePayload holds an IndexEvent.NoSteer.ProgressNote payload.
type ProgressNotePayload struct {
	// Message carries the human-readable progress note or system notice.
	Message string `json:"message"`
	// SystemNotice distinguishes omitted legacy notes, explicit normal notes, and system notices.
	SystemNotice NoticeState `json:"system_notice,omitzero"`
}

// SubagentCreatedPayload holds an IndexEvent.NoSteer.SubagentCreated payload.
type SubagentCreatedPayload struct {
	// SubagentID identifies the newly spawned child session.
	SubagentID public.SessionID `json:"subagent_id"`
	// ChildConversationID optionally records the child's customer-facing conversation UUID.
	ChildConversationID string `json:"child_conversation_id,omitzero"`
	// Role optionally records the child agent's role label.
	Role string `json:"role,omitzero"`
	// ChildName optionally records the child agent's display name.
	ChildName string `json:"child_name,omitzero"`
	// Prompt optionally records the initial delegation brief sent to the child.
	Prompt string `json:"prompt,omitzero"`
}

// CompactionRejectedPayload holds an IndexEvent.NoSteer.CompactionRejected payload.
type CompactionRejectedPayload struct {
	// Reason explains why manual compaction was rejected.
	Reason string `json:"reason"`
}

// FailureNoticePayload holds an IndexEvent.NoSteer.FailureNotice UI-only notice payload.
type FailureNoticePayload struct {
	// Message carries the user-facing failure or cancellation notice.
	Message string `json:"message"`
	// Cancelled indicates whether the notice corresponds to an explicit cancellation.
	Cancelled bool `json:"cancelled,omitzero"`
}

// AssistantCommentaryPayload holds an AssistantMessage.Commentary payload.
type AssistantCommentaryPayload struct {
	// ItemID identifies the original assistant output item.
	ItemID string `json:"item_id,omitzero"`
	// Signature is the provider's opaque replay signature.
	Signature string `json:"signature,omitzero"`
	// Parts contains the rendered assistant commentary parts.
	Parts []MessagePart `json:"parts,omitzero"`
	// ProviderItem optionally preserves the lossless native provider response item.
	ProviderItem jsontext.Value `json:"provider_item,omitzero"`
}

// AssistantFinalPayload holds an AssistantMessage.Final payload.
type AssistantFinalPayload struct {
	// ItemID identifies the original assistant output item.
	ItemID string `json:"item_id,omitzero"`
	// Signature is the provider's opaque replay signature.
	Signature string `json:"signature,omitzero"`
	// Parts contains the rendered final assistant reply parts.
	Parts []MessagePart `json:"parts,omitzero"`
	// ProviderItem optionally preserves the lossless native provider response item.
	ProviderItem jsontext.Value `json:"provider_item,omitzero"`
}

type typedEnvelope[T any] struct {
	Type string `json:"type"`
	Body T      `json:",embed"`
}

type payloadCodec struct {
	commitType CommitType
	marshal    func(CommitPayload) ([]byte, error)
	unmarshal  func([]byte) (CommitPayload, error)
}

type payloadCodecRegistry struct {
	byName     map[string]payloadCodec
	byType     map[reflect.Type]payloadCodec
	categories map[CommitType]struct{}
}

// Fence extracts the current two-clock write fence from s.
func (s Session) Fence() SessionFence {
	return SessionFence{
		RevertClock: s.RevertClock,
		TurnClock:   s.TurnClock,
	}
}

// Pos returns the 2D lexicographical commit coordinate (CommitIndex, PartIndex) of r.
func (r CommitRecord) Pos() public.CommitPos {
	return public.CommitPos{
		CommitIndex: r.CommitIndex,
		PartIndex:   r.PartIndex,
	}
}

// IsValid reports whether k is a recognized non-empty ToolSettlementKind.
func (k ToolSettlementKind) IsValid() bool {
	return k == SettlementExecuted || k == SettlementCancelled || k == SettlementInterrupted
}

// IsValid reports whether t is a recognized persisted CommitType category or subtype.
func (t CommitType) IsValid() bool {
	_, ok := payloadCodecs.categories[t]
	return ok
}

// IsIndexEventSteer reports whether t is the legacy IndexEvent.Steer category or one of its subtypes.
func (t CommitType) IsIndexEventSteer() bool {
	return slices.Contains(indexEventSteerCommitTypes, t)
}

// IsIndexEventNoSteer reports whether t is the legacy IndexEvent.NoSteer category or one of its subtypes.
func (t CommitType) IsIndexEventNoSteer() bool {
	return slices.Contains(indexEventNoSteerCommitTypes, t)
}

// IsWorkEvent reports whether t is the legacy Work.Event category or one of its subtypes.
func (t CommitType) IsWorkEvent() bool {
	return slices.Contains(workEventCommitTypes, t)
}

// ParentCategory returns the legacy coarse parent category for fine-grained event subtypes,
// or t itself when t is already a top-level category.
func (t CommitType) ParentCategory() CommitType {
	switch {
	case t.IsIndexEventSteer():
		return CommitTypeIndexEventSteer
	case t.IsIndexEventNoSteer():
		return CommitTypeIndexEventNoSteer
	case t.IsWorkEvent():
		return CommitTypeWorkEvent
	default:
		return t
	}
}

// ExpandCommitTypes expands any legacy coarse event category (IndexEvent.Steer, IndexEvent.NoSteer,
// Work.Event) to include both the coarse category and all of its fine-grained subtypes.
func ExpandCommitTypes(types []CommitType) []CommitType {
	if len(types) == 0 {
		return nil
	}
	out := make([]CommitType, 0, len(types))
	seen := make(map[CommitType]struct{}, len(types))
	add := func(ct CommitType) {
		if _, ok := seen[ct]; !ok {
			seen[ct] = struct{}{}
			out = append(out, ct)
		}
	}
	for _, t := range types {
		switch t {
		case CommitTypeIndexEventSteer:
			for _, sub := range indexEventSteerCommitTypes {
				add(sub)
			}
		case CommitTypeIndexEventNoSteer:
			for _, sub := range indexEventNoSteerCommitTypes {
				add(sub)
			}
		case CommitTypeWorkEvent:
			for _, sub := range workEventCommitTypes {
				add(sub)
			}
		default:
			add(t)
		}
	}
	return out
}

// IndexEventSteerCommitTypes returns a fresh copy of IndexEvent.Steer and all of its subtypes.
func IndexEventSteerCommitTypes() []CommitType { return slices.Clone(indexEventSteerCommitTypes) }

// IndexEventNoSteerCommitTypes returns a fresh copy of IndexEvent.NoSteer and all of its subtypes.
func IndexEventNoSteerCommitTypes() []CommitType { return slices.Clone(indexEventNoSteerCommitTypes) }

// WorkEventCommitTypes returns a fresh copy of Work.Event and all of its subtypes.
func WorkEventCommitTypes() []CommitType { return slices.Clone(workEventCommitTypes) }

// IsLifecycleDecision reports whether t is Completed.Success, Completed.Failure, or Resume.
func (t CommitType) IsLifecycleDecision() bool {
	return t == CommitTypeCompletedSuccess || t == CommitTypeCompletedFailure || t == CommitTypeResume
}

// IsSingletonInGroup reports whether at most one commit of type t may appear in a single commit_index group.
func (t CommitType) IsSingletonInGroup() bool {
	switch t {
	case CommitTypeSnapshotPendingTools,
		CommitTypeSnapshotLlmSettings,
		CommitTypeSnapshotAskUser,
		CommitTypeCompactionPoint,
		CommitTypeContinuation:
		return true
	default:
		return false
	}
}

// IsNonMainTrack reports whether t belongs to the auxiliary non-main-track set.
func (t CommitType) IsNonMainTrack() bool {
	return slices.Contains(nonMainTrackCommitTypes, t)
}

// TopLevelCommitTypes returns a fresh copy of the five top-level index CommitTypes.
func TopLevelCommitTypes() []CommitType { return slices.Clone(topLevelCommitTypes) }

// WorkCommitTypes returns a fresh copy of the four folded work CommitTypes.
func WorkCommitTypes() []CommitType { return slices.Clone(workCommitTypes) }

// StateHistoryCommitTypes returns a fresh copy of the eleven CommitTypes that govern AgentState projection.
func StateHistoryCommitTypes() []CommitType { return slices.Clone(stateHistoryCommitTypes) }

// NonMainTrackCommitTypes returns a fresh copy of the four auxiliary CommitTypes excluded from main-track fencing.
func NonMainTrackCommitTypes() []CommitType { return slices.Clone(nonMainTrackCommitTypes) }

// CanonicalizeCommitPayload dereferences pointer-valued CommitPayload implementations into their
// canonical value type and rejects nil or typed-nil pointers cleanly without panicking.
func CanonicalizeCommitPayload(p CommitPayload) (CommitPayload, error) {
	return normalizeCommitPayload(p)
}

// IsTransparentSwitchCheckpoint reports whether p is a switch-only CompactionPoint that must be skipped
// when projecting the session's active execution position.
func IsTransparentSwitchCheckpoint(p CommitPayload) bool {
	norm, err := normalizeCommitPayload(p)
	if err != nil {
		return false
	}
	switch norm.(type) {
	case CompactionSwitchRepairPayload, CompactionSwitchPrunePayload, CompactionHandoffPayload:
		return true
	case RawPayload:
		pt := norm.PayloadType()
		return pt == PayloadTypeCompactionSwitchRepair ||
			pt == PayloadTypeCompactionSwitchPrune ||
			pt == PayloadTypeCompactionHandoff
	default:
		return false
	}
}

// MarshalCommitPayload validates p, encodes it into the canonical flat JSONB object containing
// the discriminated "type" field, and sanitizes U+0000 characters for PostgreSQL JSONB safety.
func MarshalCommitPayload(p CommitPayload) (CommitType, []byte, error) {
	norm, err := normalizeCommitPayload(p)
	if err != nil {
		return "", nil, err
	}
	codec, ok := payloadCodecs.byType[reflect.TypeOf(norm)]
	if !ok {
		return "", nil, fmt.Errorf("agentcore: unsupported commit payload type %T", norm)
	}
	if err = norm.Validate(); err != nil {
		return "", nil, err
	}
	raw, err := codec.marshal(norm)
	if err != nil {
		return "", nil, fmt.Errorf("agentcore: marshal %s: %w", norm.PayloadType(), err)
	}
	sanitized, err := SanitizeJSONForPostgres(raw)
	if err != nil {
		return "", nil, fmt.Errorf("agentcore: sanitize %s: %w", norm.PayloadType(), err)
	}
	return codec.commitType, sanitized, nil
}

// ValidateNativeStrings rejects values that cannot survive JSONB storage verbatim.
func ValidateNativeStrings(values ...string) error {
	for _, value := range values {
		if strings.IndexByte(value, 0) >= 0 {
			return ErrNativeNUL
		}
	}
	return nil
}

// SanitizeTextForPostgres returns the stored representation of free text.
func SanitizeTextForPostgres(text string) string {
	return strings.ReplaceAll(text, "\x00", "\uFFFD")
}

// SanitizeJSONForPostgres replaces NUL in decoded keys and strings, rejecting key collisions.
func SanitizeJSONForPostgres(raw []byte) ([]byte, error) {
	return processJSONForPostgres(raw, false)
}

func checkNativeJSON(raw jsontext.Value) error {
	_, err := processJSONForPostgres(raw, true)
	return err
}

func processJSONForPostgres(raw []byte, rejectNUL bool) ([]byte, error) {
	if bytes.IndexByte(raw, 0) < 0 && !bytes.Contains(raw, []byte(`\u`)) {
		return raw, nil
	}
	var out bytes.Buffer
	var enc *jsontext.Encoder
	if !rejectNUL {
		out.Grow(len(raw))
		enc = jsontext.NewEncoder(&out)
	}
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if tok.Kind() == '"' {
			s := tok.String()
			if err := ValidateNativeStrings(s); err != nil {
				if rejectNUL {
					return nil, err
				}
				tok = jsontext.String(SanitizeTextForPostgres(s))
			}
		}
		if rejectNUL {
			continue
		}
		if err := enc.WriteToken(tok); err != nil {
			if errors.Is(err, jsontext.ErrDuplicateName) {
				return nil, fmt.Errorf("JSON key collision after NUL replacement: %w", err)
			}
			return nil, err
		}
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

func normalizeCommitPayload(p CommitPayload) (CommitPayload, error) {
	if p == nil {
		return nil, errors.New("agentcore: commit payload must not be nil")
	}
	rv := reflect.ValueOf(p)
	if rv.Kind() != reflect.Pointer {
		return p, nil
	}
	if rv.IsNil() {
		return nil, errors.New("agentcore: commit payload must not be nil")
	}
	val, ok := reflect.TypeAssert[CommitPayload](rv.Elem())
	if !ok {
		return nil, fmt.Errorf("agentcore: unsupported pointer commit payload %T", p)
	}
	return val, nil
}

// UnmarshalCommitPayload decodes raw JSONB bytes into the matching concrete CommitPayload
// after verifying that payload.type is consistent with the indexed commitType column.
// Unrecognized future leaf subtypes under commitType degrade safely into RawPayload.
func UnmarshalCommitPayload(commitType CommitType, raw []byte) (CommitPayload, error) {
	if !commitType.IsValid() {
		return nil, fmt.Errorf("agentcore: invalid commit_type %q", commitType)
	}
	var hdr struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return nil, fmt.Errorf("agentcore: decode commit payload header: %w", err)
	}
	if strings.TrimSpace(hdr.Type) == "" {
		return nil, errors.New("agentcore: commit payload missing required \"type\" field")
	}
	codec, ok := payloadCodecs.byName[hdr.Type]
	if !ok {
		if hdr.Type != string(commitType) && !strings.HasPrefix(hdr.Type, string(commitType)+".") {
			return nil, fmt.Errorf("agentcore: payload.type %q does not match commit_type %q", hdr.Type, commitType)
		}
		return RawPayload{
			Type:            commitType,
			PayloadTypeName: hdr.Type,
			Raw:             jsontext.Value(slices.Clone(raw)),
		}, nil
	}
	if codec.commitType != commitType && commitType != codec.commitType.ParentCategory() {
		return nil, fmt.Errorf("agentcore: payload.type %q requires commit_type %q, got %q", hdr.Type, codec.commitType, commitType)
	}
	decoded, err := codec.unmarshal(raw)
	if err != nil {
		return nil, fmt.Errorf("agentcore: decode %s: %w", hdr.Type, err)
	}
	return decoded, nil
}

// Validate checks WorkspaceCwd fields are non-empty.
func (c WorkspaceCwd) Validate() error {
	if strings.TrimSpace(c.EnvironmentID) == "" {
		return errors.New("agentcore: cwd.environment_id must not be empty")
	}
	if strings.TrimSpace(c.Path) == "" {
		return errors.New("agentcore: cwd.path must not be empty")
	}
	return nil
}

// Validate checks MessagePart structural invariants.
func (p MessagePart) Validate() error {
	switch p.Type {
	case MessagePartTypeText:
		if strings.TrimSpace(p.Text) == "" {
			return errors.New("agentcore: text message part requires non-empty text")
		}
	case MessagePartTypeImage, MessagePartTypeFile:
		if strings.TrimSpace(p.StorageKey) == "" && strings.TrimSpace(p.URL) == "" {
			return fmt.Errorf("agentcore: %s message part requires storage_key or url", p.Type)
		}
	case MessagePartTypeAudio:
		return errors.New("agentcore: audio message part is not supported for replay")
	default:
		return fmt.Errorf("agentcore: unsupported message part type %q", p.Type)
	}
	return validateOptionalJSON("message_part.metadata", p.Metadata)
}

// Validate checks ToolCall structural invariants.
func (c ToolCall) Validate() error {
	if strings.TrimSpace(c.InstanceID) == "" {
		return errors.New("agentcore: tool instance_id must not be empty")
	}
	if strings.TrimSpace(c.CallID) == "" {
		return errors.New("agentcore: tool call_id must not be empty")
	}
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("agentcore: tool name must not be empty")
	}
	if err := ValidateNativeStrings(c.InstanceID, c.CallID, c.Name, c.ItemID, c.Signature); err != nil {
		return err
	}
	if err := validateNativeJSON("tool_call.arguments", c.Arguments); err != nil {
		return err
	}
	return validateNativeJSON("tool_call.raw", c.Raw)
}

// Validate checks ToolResult structural invariants.
func (r ToolResult) Validate() error {
	if len(r.Parts) != 0 {
		if len(r.Output) != 0 {
			return errors.New("agentcore: tool result cannot contain both output and parts")
		}
		if err := validateNonEmptyParts(r.Parts); err != nil {
			return err
		}
	} else if err := validateOptionalJSON("tool_result.output", r.Output); err != nil {
		return err
	}
	return validateNativeJSON("tool_result.raw", r.Raw)
}

// HasExecutionIDArg reports whether raw JSON arguments represent a workspace
// execution call by containing an execution_id member.
func HasExecutionIDArg(raw jsontext.Value) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var obj map[string]jsontext.Value
	if json.Unmarshal(trimmed, &obj) != nil || obj == nil {
		return false
	}
	_, ok := obj["execution_id"]
	return ok
}

// RequiresExecutionOrigin reports whether this call needs a separate start
// reservation in the same session and workspace.
func (c PendingToolCall) RequiresExecutionOrigin() bool {
	return (c.Kind == PendingCallKindAwaitEvent && !c.IsEventAwait()) ||
		c.Kind == PendingCallKindReadOutput ||
		c.Kind == PendingCallKindWriteStdin || c.Kind == PendingCallKindStopExecution
}

// IsExecutionAwait reports whether the worker has bound a workspace execution wait.
func (c PendingToolCall) IsExecutionAwait() bool {
	return (c.Kind == PendingCallKindAwaitExecution || c.Kind == PendingCallKindAwaitEvent) && c.hasExecutionBinding()
}

// HasExecutionDeadline reports whether c is a bound execution wait with a non-zero absolute deadline.
func (c PendingToolCall) HasExecutionDeadline() bool {
	return c.IsExecutionAwait() && c.TimeoutAt != nil && !c.TimeoutAt.IsZero()
}

// IsEventAwait reports whether c is a durable event-bus or timer await_event call.
func (c PendingToolCall) IsEventAwait() bool {
	return c.Kind == PendingCallKindAwaitEvent && !c.hasExecutionBinding() && !HasExecutionIDArg(c.Arguments) &&
		(c.TimeoutDuration != 0 || c.TimeoutAt != nil || hasNonNullJSON(c.AwaitMeta) || c.HasImmediateOutcome())
}

// IsAwaitCall reports whether c is a registered execution wait or an event/timer wait.
// An unbound workspace await_event(execution_id) still needs validation before parking.
func (c PendingToolCall) IsAwaitCall() bool {
	return c.IsExecutionAwait() || c.IsEventAwait()
}

// MatchesExecution identifies a wait to recheck, not proof that the process exited.
func (c PendingToolCall) MatchesExecution(workspaceID, executionID string) bool {
	return c.IsAwaitCall() && c.WorkspaceID == workspaceID && c.ExecutionID == executionID
}

// HasImmediateOutcome reports whether c carries an already-observed non-null immediate outcome.
func (c PendingToolCall) HasImmediateOutcome() bool {
	return hasNonNullJSON(c.ImmediateOutcome)
}

// Validate checks PendingToolCall structural invariants.
func (c PendingToolCall) Validate() error {
	if err := c.validateCoreIdentity(); err != nil {
		return err
	}
	if err := c.validateToolKind(); err != nil {
		return err
	}
	if c.TimeoutDuration != 0 && (c.Kind != PendingCallKindAwaitEvent || c.hasExecutionBinding() || c.TimeoutDuration < time.Second || c.TimeoutDuration%time.Second != 0 || c.TimeoutAt != nil) {
		return errors.New("agentcore: invalid relative await timeout")
	}
	if err := c.validateAwaitAndDispatch(); err != nil {
		return err
	}
	return c.validateJSONFields()
}

// ToolCall projects the authoritative ToolCall descriptor from a PendingToolCall.
func (c PendingToolCall) ToolCall() ToolCall {
	return ToolCall{
		InstanceID: c.InstanceID,
		ItemID:     c.ItemID,
		Signature:  c.Signature,
		CallID:     c.CallID,
		Name:       c.Name,
		Arguments:  slices.Clone(c.Arguments),
		Raw:        slices.Clone(c.Raw),
	}
}

// SameInvocation reports whether a later snapshot preserves the original
// descriptor and any dispatch already committed for this instance.
func (c PendingToolCall) SameInvocation(other PendingToolCall) bool {
	if c.DispatchID != "" && (c.WorkspaceID != other.WorkspaceID || c.ExecutionID != other.ExecutionID || c.DispatchID != other.DispatchID) {
		return false
	}
	// Only a start can change kind, and only to wait for its own result.
	if c.Kind == PendingCallKindStartExecution && other.Kind == PendingCallKindAwaitExecution {
		other.Kind = c.Kind
	}
	if c.TimeoutAt != nil && (other.TimeoutAt == nil || !c.TimeoutAt.Equal(*other.TimeoutAt)) {
		return false
	}
	return clearExecutionFields(c).Equal(clearExecutionFields(other))
}

func clearExecutionFields(c PendingToolCall) PendingToolCall {
	if c.Kind == "" {
		c.Kind = PendingCallKindTool
	}
	c.WorkspaceID = ""
	c.ExecutionID = ""
	c.DispatchID = ""
	c.TimeoutAt = nil
	c.ImmediateOutcome = nil
	c.AwaitMeta = nil
	return c
}

// Equal reports whether c and other represent the exact same persisted pending tool record
// (including Extra unknown fields), using lossless JSON comparison without float64 precision loss.
func (c PendingToolCall) Equal(other PendingToolCall) bool {
	a, errA := json.Marshal(c)
	b, errB := json.Marshal(other)
	if errA != nil || errB != nil {
		return false
	}
	return JSONValuesEqualLossless(jsontext.Value(a), jsontext.Value(b))
}

func (c PendingToolCall) hasExecutionBinding() bool {
	return strings.TrimSpace(c.WorkspaceID) != "" && strings.TrimSpace(c.ExecutionID) != "" && strings.TrimSpace(c.DispatchID) != ""
}

func (c PendingToolCall) validateCoreIdentity() error {
	if strings.TrimSpace(c.InstanceID) == "" {
		return errors.New("agentcore: pending tool instance_id must not be empty")
	}
	if strings.TrimSpace(c.CallID) == "" {
		return errors.New("agentcore: pending tool call_id must not be empty")
	}
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("agentcore: pending tool name must not be empty")
	}
	if c.OutputIndex != nil && *c.OutputIndex < 0 {
		return errors.New("agentcore: pending tool output_index must be non-negative")
	}
	return ValidateNativeStrings(c.InstanceID, c.CallID, c.Name, c.ItemID, c.Signature, c.WorkspaceID, c.ExecutionID, c.DispatchID)
}

func (c PendingToolCall) validateToolKind() error {
	switch c.Kind {
	case "", PendingCallKindTool:
		if c.Name == string(PendingCallKindReadOutput) || c.Name == string(PendingCallKindWriteStdin) || c.Name == string(PendingCallKindStopExecution) || c.Name == string(PendingCallKindApplyPatch) {
			return fmt.Errorf("agentcore: %s requires a dedicated pending call", c.Name)
		}
		return nil
	case PendingCallKindStartExecution, PendingCallKindAwaitExecution:
		if c.Name != string(PendingCallKindStartExecution) {
			return errors.New("agentcore: execution start and its wait require spawn_script")
		}
	case PendingCallKindAwaitEvent, PendingCallKindReadOutput, PendingCallKindWriteStdin, PendingCallKindStopExecution, PendingCallKindApplyPatch:
		if c.Name != string(c.Kind) {
			return fmt.Errorf("agentcore: pending call kind %s requires a matching tool name", c.Kind)
		}
	default:
		return fmt.Errorf("agentcore: invalid pending tool kind %q", c.Kind)
	}
	return nil
}

func (c PendingToolCall) validateUnboundCall() error {
	switch c.Kind {
	case PendingCallKindAwaitExecution:
		return errors.New("agentcore: execution wait requires a dispatch")
	case PendingCallKindAwaitEvent:
		if c.TimeoutAt != nil && HasExecutionIDArg(c.Arguments) {
			return errors.New("agentcore: execution wait deadline requires a dispatch")
		}
		return nil
	default:
		if c.TimeoutAt != nil {
			return errors.New("agentcore: execution deadline requires a dispatch")
		}
		return c.validateNoAwaitFields()
	}
}

func (c PendingToolCall) validateAwaitAndDispatch() error {
	if c.TimeoutAt != nil && c.TimeoutAt.IsZero() {
		return errors.New("agentcore: pending tool timeout_at must be non-zero")
	}
	if c.WorkspaceID == "" && c.ExecutionID == "" && c.DispatchID == "" {
		return c.validateUnboundCall()
	}
	if c.Kind == PendingCallKindApplyPatch {
		if strings.TrimSpace(c.WorkspaceID) == "" || strings.TrimSpace(c.DispatchID) == "" || c.ExecutionID != "" || c.TimeoutAt != nil {
			return errors.New("agentcore: apply_patch requires only workspace_id and dispatch_id when bound")
		}
		return c.validateNoAwaitFields()
	}
	if !c.hasExecutionBinding() {
		return errors.New("agentcore: execution binding requires workspace_id, execution_id and dispatch_id together")
	}
	return c.validateBoundCall()
}

func (c PendingToolCall) validateBoundCall() error {
	switch c.Kind {
	case PendingCallKindStartExecution:
		// The worker records the deadline before sending the start.
		return c.validateNoAwaitFields()
	case PendingCallKindReadOutput, PendingCallKindWriteStdin, PendingCallKindStopExecution:
		if c.TimeoutAt != nil {
			return fmt.Errorf("agentcore: %s cannot have a deadline", c.Kind)
		}
		return c.validateNoAwaitFields()
	case PendingCallKindAwaitExecution:
		return nil
	case PendingCallKindAwaitEvent:
		if c.TimeoutAt == nil && !hasNonNullJSON(c.AwaitMeta) && !c.HasImmediateOutcome() {
			return errors.New("agentcore: await_event requires timeout_at, await_meta, or immediate_outcome")
		}
		return nil
	default:
		return errors.New("agentcore: ordinary tool cannot carry an execution binding")
	}
}

func (c PendingToolCall) validateNoAwaitFields() error {
	if len(bytes.TrimSpace(c.AwaitMeta)) > 0 || len(bytes.TrimSpace(c.ImmediateOutcome)) > 0 {
		return errors.New("agentcore: await fields require an await pending tool call")
	}
	return nil
}

func (c PendingToolCall) validateJSONFields() error {
	if err := validateNativeJSON("pending_tool.arguments", c.Arguments); err != nil {
		return err
	}
	if err := validateOptionalJSON("pending_tool.await_meta", c.AwaitMeta); err != nil {
		return err
	}
	if err := validateOptionalJSON("pending_tool.immediate_outcome", c.ImmediateOutcome); err != nil {
		return err
	}
	if err := validateNativeJSON("pending_tool.raw", c.Raw); err != nil {
		return err
	}
	return validateNativeJSON("pending_tool.extra", c.Extra)
}

// CommitType returns CommitTypeIndexEventSteerUserMessage.
func (UserMessagePayload) CommitType() CommitType { return CommitTypeIndexEventSteerUserMessage }

// PayloadType returns PayloadTypeUserMessage.
func (UserMessagePayload) PayloadType() string { return PayloadTypeUserMessage }

// Validate ensures at least one valid MessagePart is present.
func (p UserMessagePayload) Validate() error { return validateNonEmptyParts(p.Parts) }

func (UserMessagePayload) sealedCommitPayload() {
}

// CommitType returns CommitTypeIndexEventSteerAskUserAnswered.
func (AskUserAnsweredPayload) CommitType() CommitType {
	return CommitTypeIndexEventSteerAskUserAnswered
}

// PayloadType returns PayloadTypeAskUserAnswered.
func (AskUserAnsweredPayload) PayloadType() string { return PayloadTypeAskUserAnswered }

// Validate ensures AskID is positive and Questions and Answer are valid non-null JSON.
func (p AskUserAnsweredPayload) Validate() error {
	if p.AskID <= 0 {
		return errors.New("agentcore: ask_user_answered ask_id must be positive")
	}
	if err := validateRequiredJSON("ask_user_answered.questions", p.Questions); err != nil {
		return err
	}
	return validateRequiredJSON("ask_user_answered.answer", p.Answer)
}
func (AskUserAnsweredPayload) sealedCommitPayload() {}

// MarshalCompletionOccurrenceMeta encodes correlation metadata for internal notification storage.
func MarshalCompletionOccurrenceMeta(meta CompletionOccurrenceMeta) (jsontext.Value, error) {
	meta.Version = CompletionOccurrenceMetaVersion
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	return jsontext.Value(raw), nil
}

// ParseCompletionOccurrenceMeta decodes versioned internal completion correlation metadata
// when present and structurally valid.
func (p SubagentCompletedPayload) ParseCompletionOccurrenceMeta() (CompletionOccurrenceMeta, bool) {
	if len(p.Metadata) == 0 {
		return CompletionOccurrenceMeta{}, false
	}
	var meta CompletionOccurrenceMeta
	if err := json.Unmarshal(p.Metadata, &meta); err != nil {
		return CompletionOccurrenceMeta{}, false
	}
	if meta.Version != CompletionOccurrenceMetaVersion ||
		strings.TrimSpace(meta.CompletionSourceID) == "" ||
		meta.RevertClock < 0 ||
		meta.TerminalCommitIndex <= 0 {
		return CompletionOccurrenceMeta{}, false
	}
	return meta, true
}

// CommitType returns CommitTypeIndexEventSteerSchedule.
func (SchedulePayload) CommitType() CommitType { return CommitTypeIndexEventSteerSchedule }

// PayloadType returns PayloadTypeSchedule.
func (SchedulePayload) PayloadType() string { return PayloadTypeSchedule }

// Validate ensures ScheduleID and Message are non-empty.
func (p SchedulePayload) Validate() error {
	if strings.TrimSpace(p.ScheduleID) == "" {
		return errors.New("agentcore: schedule_id must not be empty")
	}
	if strings.TrimSpace(p.Message) == "" {
		return errors.New("agentcore: schedule message must not be empty")
	}
	return validateOptionalJSON("schedule.metadata", p.Metadata)
}
func (SchedulePayload) sealedCommitPayload() {}

// CommitType returns CommitTypeIndexEventSteerImEvent.
func (ImEventPayload) CommitType() CommitType { return CommitTypeIndexEventSteerImEvent }

// PayloadType returns PayloadTypeImEvent.
func (ImEventPayload) PayloadType() string { return PayloadTypeImEvent }

// Validate ensures Source and Parts are valid.
func (p ImEventPayload) Validate() error {
	if strings.TrimSpace(p.Source) == "" {
		return errors.New("agentcore: im_event source must not be empty")
	}
	if err := validateNonEmptyParts(p.Parts); err != nil {
		return err
	}
	return validateOptionalJSON("im_event.metadata", p.Metadata)
}
func (ImEventPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeIndexEventSteerSubagentCompleted.
func (SubagentCompletedPayload) CommitType() CommitType {
	return CommitTypeIndexEventSteerSubagentCompleted
}

// PayloadType returns PayloadTypeSubagentCompleted.
func (SubagentCompletedPayload) PayloadType() string { return PayloadTypeSubagentCompleted }

// Validate ensures SubagentID is non-zero and Outcome is recognized.
func (p SubagentCompletedPayload) Validate() error {
	if p.SubagentID.IsZero() {
		return errors.New("agentcore: subagent_completed subagent_id must not be zero")
	}
	if p.Outcome != CompletionOutcomeSuccess && p.Outcome != CompletionOutcomeFailure {
		return fmt.Errorf("agentcore: invalid subagent completion outcome %q", p.Outcome)
	}
	return validateOptionalJSON("subagent_completed.metadata", p.Metadata)
}
func (SubagentCompletedPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeIndexEventSteerSubagentAsk.
func (SubagentAskPayload) CommitType() CommitType { return CommitTypeIndexEventSteerSubagentAsk }

// PayloadType returns PayloadTypeSubagentAsk.
func (SubagentAskPayload) PayloadType() string { return PayloadTypeSubagentAsk }

// Validate ensures SubagentID, AskID, ExpectedEpoch, and Questions are valid.
func (p SubagentAskPayload) Validate() error {
	if p.SubagentID.IsZero() {
		return errors.New("agentcore: subagent_ask subagent_id must not be zero")
	}
	if p.AskID <= 0 {
		return errors.New("agentcore: subagent_ask ask_id must be positive")
	}
	if p.ExpectedEpoch < 0 {
		return errors.New("agentcore: subagent_ask expected_epoch must be non-negative")
	}
	return validateRequiredJSON("subagent_ask.questions", p.Questions)
}
func (SubagentAskPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeIndexEventSteerTurnAborted.
func (TurnAbortedPayload) CommitType() CommitType { return CommitTypeIndexEventSteerTurnAborted }

// PayloadType returns PayloadTypeTurnAborted.
func (TurnAbortedPayload) PayloadType() string { return PayloadTypeTurnAborted }

// Validate ensures either AbortReason or Message is valid.
func (p TurnAbortedPayload) Validate() error {
	if p.AbortReason != "" && !p.AbortReason.IsValid() {
		return fmt.Errorf("agentcore: invalid abort_reason %q", p.AbortReason)
	}
	if p.AbortReason == "" && strings.TrimSpace(p.Message) == "" {
		return errors.New("agentcore: turn_aborted requires abort_reason or non-empty message")
	}
	return nil
}
func (TurnAbortedPayload) sealedCommitPayload() {}

// IsValid reports whether r is a recognized AbortReason.
func (r AbortReason) IsValid() bool {
	switch r {
	case AbortReasonCancelled, AbortReasonInterrupted, AbortReasonFailed, AbortReasonNonMessageStop,
		AbortReasonDeadlineExceeded, AbortReasonUpstreamFailed, AbortReasonRequestLimit, AbortReasonToolLimit,
		AbortReasonMaxTokens, AbortReasonContentFilter:
		return true
	default:
		return false
	}
}

// CommitType returns CommitTypeIndexEventNoSteerProgressNote.
func (ProgressNotePayload) CommitType() CommitType { return CommitTypeIndexEventNoSteerProgressNote }

// PayloadType returns PayloadTypeProgressNote.
func (ProgressNotePayload) PayloadType() string { return PayloadTypeProgressNote }

// MarshalJSON encodes NoticeNormal as false and NoticeSystem as true while rejecting unset or invalid values.
func (s NoticeState) MarshalJSON() ([]byte, error) {
	switch s {
	case NoticeNormal:
		return []byte("false"), nil
	case NoticeSystem:
		return []byte("true"), nil
	case NoticeUnset:
		return nil, errors.New("agentcore: unset notice state must be omitted")
	default:
		return nil, fmt.Errorf("agentcore: invalid notice state %d", s)
	}
}

// UnmarshalJSON strictly decodes true or false while rejecting null and non-boolean values.
func (s *NoticeState) UnmarshalJSON(raw []byte) error {
	switch string(bytes.TrimSpace(raw)) {
	case "false":
		*s = NoticeNormal
		return nil
	case "true":
		*s = NoticeSystem
		return nil
	default:
		return errors.New("agentcore: progress_note system_notice must be a boolean")
	}
}

// ExcludedFromTrim reports whether the progress note must be omitted from local trim history.
func (p ProgressNotePayload) ExcludedFromTrim() bool {
	return p.SystemNotice == NoticeSystem || (p.SystemNotice == NoticeUnset && p.Message == LegacyRevertNoticeText)
}

// Validate ensures Message is non-empty and SystemNotice is a recognized NoticeState.
func (p ProgressNotePayload) Validate() error {
	if strings.TrimSpace(p.Message) == "" {
		return errors.New("agentcore: progress_note message must not be empty")
	}
	if p.SystemNotice > NoticeSystem {
		return fmt.Errorf("agentcore: invalid notice state %d", p.SystemNotice)
	}
	return nil
}
func (ProgressNotePayload) sealedCommitPayload() {}

// CommitType returns CommitTypeIndexEventNoSteerSubagentCreated.
func (SubagentCreatedPayload) CommitType() CommitType {
	return CommitTypeIndexEventNoSteerSubagentCreated
}

// PayloadType returns PayloadTypeSubagentCreated.
func (SubagentCreatedPayload) PayloadType() string { return PayloadTypeSubagentCreated }

// Validate ensures SubagentID is non-zero.
func (p SubagentCreatedPayload) Validate() error {
	if p.SubagentID.IsZero() {
		return errors.New("agentcore: subagent_created subagent_id must not be zero")
	}
	return nil
}
func (SubagentCreatedPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeIndexEventNoSteerCompactionRejected.
func (CompactionRejectedPayload) CommitType() CommitType {
	return CommitTypeIndexEventNoSteerCompactionRejected
}

// PayloadType returns PayloadTypeCompactionRejected.
func (CompactionRejectedPayload) PayloadType() string { return PayloadTypeCompactionRejected }

// Validate ensures Reason is non-empty.
func (p CompactionRejectedPayload) Validate() error {
	if strings.TrimSpace(p.Reason) == "" {
		return errors.New("agentcore: compaction_rejected reason must not be empty")
	}
	return nil
}
func (CompactionRejectedPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeIndexEventNoSteerFailureNotice.
func (FailureNoticePayload) CommitType() CommitType { return CommitTypeIndexEventNoSteerFailureNotice }

// PayloadType returns PayloadTypeFailureNotice.
func (FailureNoticePayload) PayloadType() string { return PayloadTypeFailureNotice }

// Validate ensures Message is non-empty.
func (p FailureNoticePayload) Validate() error {
	if strings.TrimSpace(p.Message) == "" {
		return errors.New("agentcore: failure_notice message must not be empty")
	}
	return nil
}
func (FailureNoticePayload) sealedCommitPayload() {}

// CommitType returns CommitTypeAssistantMessageCommentary.
func (AssistantCommentaryPayload) CommitType() CommitType {
	return CommitTypeAssistantMessageCommentary
}

// PayloadType returns "AssistantMessage.Commentary".
func (AssistantCommentaryPayload) PayloadType() string {
	return string(CommitTypeAssistantMessageCommentary)
}

// Validate accepts a standalone signed assistant part even without visible text.
func (p AssistantCommentaryPayload) Validate() error {
	return validateAssistantContent("assistant_commentary", p.Parts, p.ProviderItem, p.ItemID, p.Signature)
}
func (AssistantCommentaryPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeAssistantMessageFinal.
func (AssistantFinalPayload) CommitType() CommitType { return CommitTypeAssistantMessageFinal }

// PayloadType returns "AssistantMessage.Final".
func (AssistantFinalPayload) PayloadType() string { return string(CommitTypeAssistantMessageFinal) }

// Validate accepts a standalone signed assistant part even without visible text.
func (p AssistantFinalPayload) Validate() error {
	return validateAssistantContent("assistant_final", p.Parts, p.ProviderItem, p.ItemID, p.Signature)
}
func (AssistantFinalPayload) sealedCommitPayload() {}
