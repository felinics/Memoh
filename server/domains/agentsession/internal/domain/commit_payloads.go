package domain

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const maxModelNameLen = 128 // Matches the provider model identifier limit.

// PendingSuffix tracks unconsumed input separately from the unanswered turn.
// Progress can occur between pending inputs but never starts the suffix.
type PendingSuffix struct {
	// ReplayBoundary records absolute positions in the active window, excluding history.
	ReplayBoundary *ReplayBoundary `json:"replay_boundary,omitzero"`
	// PendingItems counts unconsumed items, including whole tool exchanges.
	PendingItems int `json:"pending_items,omitzero"`
	// ProgressOffsets locates non-steering notes relative to the first pending item.
	ProgressOffsets []int `json:"progress_offsets,omitzero"`
	// UnansweredAt is a legacy 1-based retained index; nil means omitted (infer),
	// explicit 0 means answered, and positive values convert to 0-based questions.
	UnansweredAt *int `json:"unanswered_at,omitzero"`
	// AfterFailure is a legacy flag parking the unanswered turn across a transparent switch.
	AfterFailure bool `json:"after_failure,omitzero"`
	// PendingUserAt is a legacy 1-based index for the first unread question when UnansweredAt was processed.
	PendingUserAt int `json:"pending_user_at,omitzero"`
}

// CompactionSummaryPayload holds a CompactionPoint.Summary text-summary compaction checkpoint.
type CompactionSummaryPayload struct {
	// Summary holds the mandatory compacted conversation summary text.
	Summary string `json:"summary"`
	// RetainedItems optionally holds retained history items replayed after the checkpoint.
	RetainedItems []jsontext.Value `json:"retained_items,omitzero"`
	PendingSuffix
}

// CompactionSwitchRepairPayload holds a transparent CompactionPoint.SwitchRepair checkpoint.
type CompactionSwitchRepairPayload struct {
	PendingSuffix
	// HasSummary marks the first item as an already compacted history prefix.
	HasSummary bool `json:"has_summary,omitzero"`
	// Protocol optionally records the target protocol for this repaired replay window.
	Protocol llm.Protocol `json:"protocol,omitzero"`
	// Items holds the non-empty repaired history items forming the new replay window.
	Items []jsontext.Value `json:"items"`
}

// CompactionSwitchPrunePayload holds a transparent CompactionPoint.SwitchPrune checkpoint.
type CompactionSwitchPrunePayload struct {
	PendingSuffix
	// Protocol optionally records the target protocol for this pruned replay window.
	Protocol llm.Protocol `json:"protocol,omitzero"`
	// Items holds the non-empty pruned history items forming the new replay window.
	Items []jsontext.Value `json:"items"`
}

// NativeCompactionArtifact stores an optional OpenAI Responses remote_v2 encrypted
// compaction output alongside the portable local Prefix fallback.
type NativeCompactionArtifact struct {
	// ProviderID scopes replay to the originating provider.
	ProviderID llm.ProviderID `json:"provider_id"`
	// EndpointDigest scopes replay to the originating route and credential identity.
	EndpointDigest string `json:"endpoint_digest"`
	// Model scopes replay to the originating model identifier.
	Model string `json:"model"`
	// ID optionally preserves the upstream compaction item ID.
	ID string `json:"id,omitzero"`
	// EncryptedContent carries the opaque encrypted compaction blob.
	EncryptedContent string `json:"encrypted_content"`
}

// CompactionHandoffPayload holds a transparent CompactionPoint.Handoff hard window-reset checkpoint.
type CompactionHandoffPayload struct {
	PendingSuffix
	// Prefix distinguishes local history from legacy handoff guidance.
	Prefix *TrimCompactionPrefix `json:"prefix,omitzero"`
	// NativeCompaction optionally preserves a Responses remote_v2 encrypted checkpoint
	// while Prefix remains available as the portable fallback.
	NativeCompaction *NativeCompactionArtifact `json:"native_compaction,omitzero"`
	// ThroughCommitIndex identifies the inclusive 1-based commit index covered by the handoff boundary.
	ThroughCommitIndex int64 `json:"through_commit_index"`
	// ThroughPartIndex identifies the inclusive 0-based part index covered by the handoff boundary.
	ThroughPartIndex int32 `json:"through_part_index"`
	// Summary optionally holds handoff guidance text injected at the new window start.
	Summary string `json:"summary,omitzero"`
	// RetainedItems optionally holds retained progress notes or required unanswered inputs.
	RetainedItems []jsontext.Value `json:"retained_items,omitzero"`
}

// ContinuationGeminiPayload identifies the last stored Gemini interaction.
type ContinuationGeminiPayload struct {
	// PrefixDigest binds this continuation to the turn instructions without storing them.
	PrefixDigest string `json:"prefix_digest,omitzero"`
	// ProviderID identifies the provider owning the interaction.
	ProviderID llm.ProviderID `json:"provider_id"`
	// InteractionID holds the upstream Gemini Interactions identifier.
	InteractionID string `json:"interaction_id"`
	// Model identifies the model bound to this interaction.
	Model string `json:"model"`
}

// ContinuationACPPayload identifies a device-bound external ACP session.
type ContinuationACPPayload struct {
	// ProviderID identifies the ACP provider configuration owning this external session.
	ProviderID llm.ProviderID `json:"provider_id"`
	// ExternalSessionID identifies the live session on the remote ACP peer.
	ExternalSessionID string `json:"external_session_id"`
	// Cwd optionally records the workspace bound to ExternalSessionID.
	Cwd *WorkspaceCwd `json:"cwd,omitzero"`
	// LastDispatchedCommitIndex records the highest commit index dispatched to ExternalSessionID.
	LastDispatchedCommitIndex *int64 `json:"last_dispatched_commit_index,omitzero"`
}

// ContinuationInvalidPayload records remote state that must not be reused.
type ContinuationInvalidPayload struct {
	// Reason optionally records why remote state was invalidated.
	Reason string `json:"reason,omitzero"`
	// PortableThrough is the last input commit covered by an encrypted history rejection.
	PortableThrough int64 `json:"portable_through,omitzero"`
	// HistoryUpperBound optionally records the highest commit index invalidated for external session handoff.
	HistoryUpperBound *int64 `json:"history_upper_bound,omitzero"`
}

// CompletedSuccessPayload holds a Completed.Success lifecycle anchor payload.
type CompletedSuccessPayload struct{}

// CompletedFailurePayload holds a Completed.Failure lifecycle anchor payload.
type CompletedFailurePayload struct {
	// Kind distinguishes unrecoverable failure from explicit cancellation.
	Kind FailureKind `json:"kind"`
	// AbortReason optionally refines the structured cause of failure or cancellation.
	AbortReason AbortReason `json:"abort_reason,omitzero"`
	// Message optionally records an internal summary of the failure or cancellation.
	Message string `json:"message,omitzero"`
	// StopCommandID optionally records the stop command identifier for idempotency.
	StopCommandID string `json:"stop_command_id,omitzero"`
	// CancelID identifies the accepted Redis cancellation that this failure settles.
	CancelID string `json:"cancel_id,omitzero"`
}

// ResumePayload holds a Resume lifecycle anchor payload.
type ResumePayload struct {
	// Reason optionally selects the resume strategy (user_request, recovery, or handoff).
	Reason ResumeReason `json:"reason,omitzero"`
}

// CompletedToolPayload holds a Work.CompletedTool paired invocation and result payload.
type CompletedToolPayload struct {
	// Call holds the tool invocation details.
	Call ToolCall `json:"call"`
	// Result holds the completed tool output details.
	Result ToolResult `json:"result"`
	// SettlementKind optionally records whether the tool executed or was cancelled or interrupted.
	SettlementKind ToolSettlementKind `json:"settlement_kind,omitzero"`
}

// ExecutionUpdatedPayload records an update to an execution, not necessarily an exit.
type ExecutionUpdatedPayload struct {
	// WorkspaceID scopes the update to the original workspace.
	WorkspaceID string `json:"workspace_id"`
	// ExecutionID identifies the attempt to recheck.
	ExecutionID string `json:"execution_id"`
	// Name optionally preserves the public intent label of the originating script.
	Name string `json:"name,omitzero"`
	// Status optionally records the observed execution phase.
	Status string `json:"status,omitzero"`
	// ExitCode is present only for a confirmed exit with a known code.
	ExitCode *int32 `json:"exit_code,omitzero"`
	// Signal is present only for a confirmed finished execution terminated by a signal.
	Signal string `json:"signal,omitzero"`
	// Output optionally carries bounded process output.
	Output string `json:"output,omitzero"`
	// Metadata optionally preserves additional result information.
	Metadata jsontext.Value `json:"metadata,omitzero"`
}

// DynamicEventObservedPayload holds a Work.Event.DynamicEventObserved payload.
type DynamicEventObservedPayload struct {
	// EventID identifies the observed dynamic event.
	EventID string `json:"event_id"`
	// Payload optionally holds the structured JSON payload of the observed event.
	Payload jsontext.Value `json:"payload,omitzero"`
}

// AwaitTimedOutPayload holds a Work.Event.AwaitTimedOut payload.
type AwaitTimedOutPayload struct {
	// CallID optionally identifies the built-in await call that timed out.
	CallID string `json:"call_id,omitzero"`
	// EventIDs optionally lists the awaited event identifiers that did not occur before deadline.
	EventIDs []string `json:"event_ids,omitzero"`
	// Message optionally describes the timed-out wait context.
	Message string `json:"message,omitzero"`
}

// ReasoningPayload holds a Work.Reasoning model reasoning payload aligned with ReasoningItem.
type ReasoningPayload struct {
	// ID optionally carries the upstream reasoning item identifier (e.g. Responses item id).
	ID string `json:"id,omitzero"`
	// Protocol optionally identifies the protocol that emitted this reasoning block for replay and switch compatibility.
	Protocol llm.Protocol `json:"protocol,omitzero"`
	// VisibleText optionally holds human-visible reasoning summary text.
	VisibleText string `json:"visible_text,omitzero"`
	// EncryptedContent optionally holds opaque encrypted reasoning state for Responses replay.
	EncryptedContent string `json:"encrypted_content,omitzero"`
	// Signature preserves the signature of a Messages thinking block or a Gemini Interactions thought step.
	Signature string `json:"signature,omitzero"`
	// RedactedData optionally holds an opaque redacted thinking payload returned by Messages.
	RedactedData string `json:"redacted_data,omitzero"`
	// Raw optionally preserves any additional protocol-native reasoning JSON block losslessly.
	Raw jsontext.Value `json:"raw,omitzero"`
}

// WorkUnknownPayload holds a Work.Unknown unrecognized native provider item payload aligned with UnknownItem.
type WorkUnknownPayload struct {
	// Protocol identifies the protocol that emitted Raw.
	Protocol llm.Protocol `json:"protocol"`
	// Raw preserves the full unrecognized provider JSON item losslessly.
	Raw jsontext.Value `json:"raw"`
}

// LlmSettingsSnapshotPayload holds a Snapshot.LlmSettings execution configuration snapshot.
// It binds the session to a canonical ProviderID plus the effective protocol provenance
// needed for local provider switching and revert replay; raw credentials are forbidden.
type LlmSettingsSnapshotPayload struct {
	// ProviderID uniquely binds this snapshot to a persisted or host-resolved provider.
	ProviderID llm.ProviderID `json:"provider_id"`
	// Protocol identifies the execution and replay format.
	Protocol llm.Protocol `json:"protocol"`
	// Model identifies the target model or profile name (may be empty when Protocol is acp).
	Model string `json:"model,omitzero"`
	// ReasoningEffort optionally records the requested reasoning depth for built-in providers.
	ReasoningEffort llm.ReasoningEffort `json:"reasoning_effort,omitzero"`
	// ServiceTier records the requested routing preference, not the billed tier.
	ServiceTier llm.ServiceTier `json:"service_tier,omitzero"`
	// ThinkingBudgetTokens selects a token budget instead of a reasoning level.
	ThinkingBudgetTokens int `json:"thinking_budget_tokens,omitzero"`
	// Cwd optionally records the workspace binding active for this execution configuration.
	Cwd *WorkspaceCwd `json:"cwd,omitzero"`
	// ACPConfigOverrides optionally records external ACP session configuration overrides (only valid for acp).
	ACPConfigOverrides map[string]string `json:"acp_config_overrides,omitzero"`
}

// PendingToolsSnapshotPayload holds a Snapshot.PendingTools snapshot.
// Calls is always serialized as a JSON array (never omitted), with an empty array representing no pending calls.
type PendingToolsSnapshotPayload struct {
	// Calls lists all active pending tool and await calls in deterministic order.
	Calls []PendingToolCall `json:"calls"`
	// DispatchProof binds this snapshot's new dispatch to its issuing lease
	// when the source key is reserved for execution lookup.
	DispatchProof string `json:"dispatch_proof,omitzero"`
	// StartInstanceID distinguishes the newly reserved start from bound siblings.
	StartInstanceID string `json:"start_instance_id,omitzero"`
	// StartRevertClock is absent on legacy reservations, distinct from revision zero.
	StartRevertClock *int64 `json:"start_revert_clock,omitzero"`
}

// AskUserAnswer records a resolved answer or explicit dismissal on an AskUserEntry.
type AskUserAnswer struct {
	// Response holds the structured non-null JSON answer or dismissal payload.
	Response jsontext.Value `json:"response"`
	// AnsweredAt records when the user answered the form.
	AnsweredAt time.Time `json:"answered_at,omitzero"`
	// ResolvedEpoch records the session revert_clock when the answer was recorded.
	ResolvedEpoch int64 `json:"resolved_epoch,omitzero"`
	// ExpectedTurnClock identifies the submitted turn, not the worker's turn.
	ExpectedTurnClock int64 `json:"expected_turn_clock,omitzero"`
}

// AskUserEntry models one pending or answered ask-user form inside Snapshot.AskUser.
type AskUserEntry struct {
	// AskID uniquely identifies the form within the session.
	AskID int64 `json:"ask_id"`
	// Status is either AskUserStatusPending or AskUserStatusAnswered.
	Status AskUserStatus `json:"status"`
	// DeliveryMode records whether answers flow through steer_turn or synchronous_cli.
	DeliveryMode AskUserDeliveryMode `json:"delivery_mode,omitzero"`
	// Source records whether the form came from built-in tools or an ACP peer.
	Source AskUserSource `json:"source,omitzero"`
	// Questions holds the structured non-null JSON form definition.
	Questions jsontext.Value `json:"questions"`
	// Answer holds the resolved answer when Status is AskUserStatusAnswered.
	Answer *AskUserAnswer `json:"answer,omitzero"`
	// CreatedAt optionally records when the form was created.
	CreatedAt time.Time `json:"created_at,omitzero"`
	// CreatedEpoch pins the creation command to its original history revision.
	CreatedEpoch int64 `json:"created_epoch,omitzero"`
	// Extra preserves unknown forward-compatible JSON fields across updates.
	Extra jsontext.Value `json:",embed"`
}

// AskUserSnapshotPayload holds a Snapshot.AskUser multi-entry collection snapshot.
// Entries is always serialized as a JSON array (never omitted).
type AskUserSnapshotPayload struct {
	// Entries lists all tracked ask-user forms in deterministic order.
	Entries []AskUserEntry `json:"entries"`
}

// ProviderRequestLogPayload holds a Log.ProviderRequest usage and timing telemetry entry.
// InputTokens aligns with Usage: total input tokens INCLUDING cached tokens.
type ProviderRequestLogPayload struct {
	// PrefixDigest identifies the instructions, workspace and tools already included in usage.
	PrefixDigest string `json:"prefix_digest,omitzero"`
	// EndpointDigest identifies the effective upstream and explicit organization for this request.
	EndpointDigest string `json:"endpoint_digest,omitzero"`
	// ProviderID optionally links this telemetry entry to the invoked provider record.
	ProviderID llm.ProviderID `json:"provider_id,omitzero"`
	// Protocol identifies the execution protocol serving the request.
	Protocol llm.Protocol `json:"protocol"`
	// Model identifies the model serving the request (may be empty for ACP usage updates).
	Model string `json:"model,omitzero"`
	// InputTokens optionally records total input tokens including cached tokens.
	InputTokens *int64 `json:"input_tokens,omitzero"`
	// OutputTokens optionally records generated output tokens reported by the provider.
	OutputTokens *int64 `json:"output_tokens,omitzero"`
	// CachedTokens optionally records prompt-cache read tokens reported by the provider.
	CachedTokens *int64 `json:"cached_tokens,omitzero"`
	// CacheCreationTokens optionally records prompt-cache write tokens reported by the provider.
	CacheCreationTokens *int64 `json:"cache_creation_tokens,omitzero"`
	// ReasoningTokens optionally records reasoning tokens reported by the provider.
	ReasoningTokens *int64 `json:"reasoning_tokens,omitzero"`
	// TotalTokens optionally records total context/request token count (nil means unknown; 0 means explicit zero).
	TotalTokens *int64 `json:"total_tokens,omitzero"`
	// ContextWindowTokens optionally records the effective model context window reported by the provider.
	ContextWindowTokens *int64 `json:"context_window_tokens,omitzero"`
	// DurationMS records total provider request latency in milliseconds.
	DurationMS int64 `json:"duration_ms,omitzero"`
	// TTFTMS records time-to-first-event latency in milliseconds.
	TTFTMS int64 `json:"ttft_ms,omitzero"`
	// Retries records the retry count for this provider request.
	Retries int32 `json:"retries,omitzero"`
	// Metadata optionally preserves provider-specific usage telemetry.
	Metadata jsontext.Value `json:"metadata,omitzero"`
}

// RetryLogPayload holds a Log.Other.Retry retry-backoff observability entry.
type RetryLogPayload struct {
	// Attempt records the 1-based failed attempt number triggering retry.
	Attempt int32 `json:"attempt"`
	// BackoffMS records the scheduled retry delay in milliseconds.
	BackoffMS int64 `json:"backoff_ms,omitzero"`
	// Reason records a non-secret retry reason summary.
	Reason string `json:"reason"`
	// RecoveryScope optionally scopes retries (e.g. "prompt", "compact").
	RecoveryScope string `json:"recovery_scope,omitzero"`
	// Metadata optionally preserves structured retry diagnostics.
	Metadata jsontext.Value `json:"metadata,omitzero"`
}

// DiagnosticLogPayload holds a Log.Other.Diagnostic observability entry.
type DiagnosticLogPayload struct {
	// Code identifies a machine-readable diagnostic category.
	Code string `json:"code"`
	// Message records a non-secret diagnostic summary.
	Message string `json:"message"`
	// Metadata optionally preserves structured diagnostic details.
	Metadata jsontext.Value `json:"metadata,omitzero"`
}

// ResponsesObservationPayload holds a Log.Other.ResponsesObservation dispatch/receipt entry.
type ResponsesObservationPayload struct {
	// LogicalRequestID uniquely identifies one logical provider request attempt chain.
	LogicalRequestID string `json:"logical_request_id"`
	// Outcome classifies the observation state (e.g. "dispatch_pending", "success", "rejected", "unknown").
	Outcome string `json:"outcome"`
	// Diagnostics optionally preserves structured attempt diagnostics.
	Diagnostics jsontext.Value `json:"diagnostics,omitzero"`
}

// GeminiModelStepsPayload holds a Log.Other.GeminiModelSteps native signed step round for exact replay.
type GeminiModelStepsPayload struct {
	// InteractionID optionally identifies the Gemini interaction that produced Steps.
	InteractionID string `json:"interaction_id,omitzero"`
	// Steps holds the ordered native Gemini model output steps including thought signatures.
	Steps []jsontext.Value `json:"steps"`
}

// RawPayload preserves an unrecognized future payload.type losslessly during forward-compatible reads.
type RawPayload struct {
	// Type holds the coarse-grained commit_type column value.
	Type CommitType
	// PayloadTypeName holds the exact payload.type discriminator string read from JSONB.
	PayloadTypeName string
	// Raw holds the full raw JSONB object preserved verbatim.
	Raw jsontext.Value
}

// Span includes the notes interleaved with pending inputs.
func (p PendingSuffix) Span() int {
	return p.PendingItems + len(p.ProgressOffsets)
}

// EffectiveReplayBoundary returns the active boundary or translates legacy
// 1-based fields to 0-based indices. Only an all-omitted legacy suffix returns
// nil so callers may still infer; an explicit zero returns a non-nil empty boundary.
func (p PendingSuffix) EffectiveReplayBoundary() *ReplayBoundary {
	if p.ReplayBoundary != nil {
		return p.ReplayBoundary
	}
	if !p.hasLegacyBoundary() {
		return nil
	}
	b := &ReplayBoundary{Failed: p.AfterFailure}
	if p.UnansweredAt != nil && *p.UnansweredAt > 0 {
		b.Questions = append(b.Questions, *p.UnansweredAt-1)
	}
	if p.PendingUserAt > 0 {
		b.Questions = append(b.Questions, p.PendingUserAt-1)
	}
	return b
}

func (p PendingSuffix) hasLegacyBoundary() bool {
	return p.UnansweredAt != nil || p.AfterFailure || p.PendingUserAt != 0
}

func (p PendingSuffix) validateWindow(field string, items []jsontext.Value, prefix *TrimCompactionPrefix) error {
	if p.PendingItems < 0 || p.PendingItems > len(items)-len(p.ProgressOffsets) {
		return fmt.Errorf("agentcore: pending item count outside %s", field)
	}
	if !orderedWithin(p.ProgressOffsets, 1, p.Span()) {
		return fmt.Errorf("agentcore: invalid progress offset in %s", field)
	}
	first := len(items) - p.Span()
	if err := p.validateQuestionPositions(field, first, len(items), prefix != nil); err != nil {
		return err
	}
	boundary := p.EffectiveReplayBoundary()
	var sources replaySources
	if prefix != nil {
		if err := prefix.validate(&sources); err != nil {
			return err
		}
	}
	progress := p.ProgressOffsets
	for i, raw := range items {
		note := len(progress) > 0 && i == first+progress[0]
		if note {
			progress = progress[1:]
		}
		item, err := DecodeRetained(raw)
		if err != nil {
			return fmt.Errorf("agentcore: %s[%d]: %w", field, i, err)
		}
		if err := sources.add(item.SourcePos); err != nil {
			return err
		}
		if err := boundary.validateItem(i, item, note, prefix != nil); err != nil {
			return fmt.Errorf("agentcore: %s[%d]: %w", field, i, err)
		}
	}
	return nil
}

func (p PendingSuffix) validateQuestionPositions(field string, processed, count int, trim bool) error {
	if p.ReplayBoundary != nil {
		if p.hasLegacyBoundary() {
			return fmt.Errorf("agentcore: %s mixes replay_boundary with legacy question fields", field)
		}
		return p.ReplayBoundary.validate(processed, count, trim)
	}
	at := 0
	if p.UnansweredAt != nil {
		at = *p.UnansweredAt
	}
	if at < 0 || at > count || (p.AfterFailure && at == 0) {
		return fmt.Errorf("agentcore: invalid unanswered position in %s", field)
	}
	if b := p.PendingUserAt; b != 0 && (at == 0 || at > processed || b <= processed || b > count) {
		return fmt.Errorf("agentcore: invalid pending user position in %s", field)
	}
	return nil
}

// CommitType returns CommitTypeCompactionPoint.
func (CompactionSummaryPayload) CommitType() CommitType { return CommitTypeCompactionPoint }

// PayloadType returns PayloadTypeCompactionSummary.
func (CompactionSummaryPayload) PayloadType() string { return PayloadTypeCompactionSummary }

// Validate ensures Summary is non-empty and RetainedItems pass retained item validation.
func (p CompactionSummaryPayload) Validate() error {
	if strings.TrimSpace(p.Summary) == "" {
		return errors.New("agentcore: compaction summary must not be empty")
	}
	if p.AfterFailure {
		return errors.New("agentcore: summary cannot park a failed turn")
	}
	return p.validateWindow("compaction_summary.retained_items", p.RetainedItems, nil)
}
func (CompactionSummaryPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeCompactionPoint.
func (CompactionSwitchRepairPayload) CommitType() CommitType { return CommitTypeCompactionPoint }

// PayloadType returns PayloadTypeCompactionSwitchRepair.
func (CompactionSwitchRepairPayload) PayloadType() string { return PayloadTypeCompactionSwitchRepair }

// Validate keeps the optional summary outside the unanswered suffix.
func (p CompactionSwitchRepairPayload) Validate() error {
	if err := validateOptionalProtocol("compaction_switch_repair", p.Protocol); err != nil {
		return err
	}
	if len(p.Items) == 0 {
		return errors.New("agentcore: compaction switch_repair items must not be empty")
	}
	if err := p.validateWindow("compaction_switch_repair.items", p.Items, nil); err != nil || !p.HasSummary {
		return err
	}
	if p.Span() == len(p.Items) {
		return errors.New("agentcore: switch summary cannot be pending")
	}
	if p.EffectiveReplayBoundary().isQuestion(0) {
		return errors.New("agentcore: switch summary cannot be a question")
	}
	item, err := DecodeRetainedItem(p.Items[0])
	if err != nil {
		return fmt.Errorf("agentcore: switch summary: %w", err)
	}
	msg, ok := item.(llm.MessageItem)
	if !ok || msg.Role == llm.RoleAssistant || strings.TrimSpace(msg.Text) == "" || msg.Phase != "" || msg.Signature != "" || msg.ID != "" {
		return errors.New("agentcore: switch summary must be a plain history message")
	}
	return nil
}
func (CompactionSwitchRepairPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeCompactionPoint.
func (CompactionSwitchPrunePayload) CommitType() CommitType { return CommitTypeCompactionPoint }

// PayloadType returns PayloadTypeCompactionSwitchPrune.
func (CompactionSwitchPrunePayload) PayloadType() string { return PayloadTypeCompactionSwitchPrune }

// Validate ensures optional Protocol is valid and Items is non-empty with valid retained items.
func (p CompactionSwitchPrunePayload) Validate() error {
	if err := validateOptionalProtocol("compaction_switch_prune", p.Protocol); err != nil {
		return err
	}
	if len(p.Items) == 0 {
		return errors.New("agentcore: compaction switch_prune items must not be empty")
	}
	return p.validateWindow("compaction_switch_prune.items", p.Items, nil)
}
func (CompactionSwitchPrunePayload) sealedCommitPayload() {}

// CommitType returns CommitTypeCompactionPoint.
func (CompactionHandoffPayload) CommitType() CommitType { return CommitTypeCompactionPoint }

// PayloadType returns PayloadTypeCompactionHandoff.
func (CompactionHandoffPayload) PayloadType() string { return PayloadTypeCompactionHandoff }

// Validate ensures ThroughCommitIndex > 0, ThroughPartIndex >= 0, and RetainedItems pass retained item validation.
func (p CompactionHandoffPayload) Validate() error {
	if p.ThroughCommitIndex <= 0 {
		return errors.New("agentcore: compaction handoff through_commit_index must be positive")
	}
	if p.ThroughPartIndex < 0 {
		return errors.New("agentcore: compaction handoff through_part_index must be non-negative")
	}
	if p.Prefix != nil && (p.Summary != "" || p.ReplayBoundary == nil) {
		return errors.New("agentcore: history prefix requires a replay boundary and no summary")
	}
	if p.AfterFailure {
		return errors.New("agentcore: handoff cannot park a failed turn")
	}
	if p.NativeCompaction != nil {
		if p.NativeCompaction.ProviderID.IsZero() || strings.TrimSpace(p.NativeCompaction.EndpointDigest) == "" ||
			strings.TrimSpace(p.NativeCompaction.Model) == "" || strings.TrimSpace(p.NativeCompaction.EncryptedContent) == "" {
			return errors.New("agentcore: native compaction artifact is incomplete")
		}
		if err := ValidateNativeStrings(p.NativeCompaction.ID, p.NativeCompaction.EncryptedContent, p.NativeCompaction.Model); err != nil {
			return err
		}
	}
	return p.validateWindow("compaction_handoff.retained_items", p.RetainedItems, p.Prefix)
}
func (CompactionHandoffPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeContinuation.
func (ContinuationGeminiPayload) CommitType() CommitType { return CommitTypeContinuation }

// PayloadType returns PayloadTypeContinuationGemini.
func (ContinuationGeminiPayload) PayloadType() string { return PayloadTypeContinuationGemini }

// Validate ensures ProviderID and InteractionID are non-empty.
func (p ContinuationGeminiPayload) Validate() error {
	if p.ProviderID.IsZero() {
		return errors.New("agentcore: continuation.gemini provider_id must not be empty")
	}
	if strings.TrimSpace(p.InteractionID) == "" {
		return errors.New("agentcore: continuation.gemini interaction_id must not be empty")
	}
	if err := ValidateNativeStrings(p.InteractionID); err != nil {
		return err
	}
	return validateSettingsModel(llm.ProtocolGeminiInteractions, p.Model)
}
func (ContinuationGeminiPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeContinuation.
func (ContinuationACPPayload) CommitType() CommitType { return CommitTypeContinuation }

// PayloadType returns PayloadTypeContinuationACP.
func (ContinuationACPPayload) PayloadType() string { return PayloadTypeContinuationACP }

// Validate ensures ProviderID, ExternalSessionID, Cwd, and LastDispatchedCommitIndex are valid.
func (p ContinuationACPPayload) Validate() error {
	if p.ProviderID.IsZero() {
		return errors.New("agentcore: continuation.acp provider_id must not be empty")
	}
	if strings.TrimSpace(p.ExternalSessionID) == "" {
		return errors.New("agentcore: continuation.acp external_session_id must not be empty")
	}
	if err := ValidateNativeStrings(p.ExternalSessionID); err != nil {
		return err
	}
	if p.LastDispatchedCommitIndex != nil && *p.LastDispatchedCommitIndex < 0 {
		return errors.New("agentcore: continuation.acp last_dispatched_commit_index must be non-negative")
	}
	if p.Cwd != nil {
		return p.Cwd.Validate()
	}
	return nil
}
func (ContinuationACPPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeContinuation.
func (ContinuationInvalidPayload) CommitType() CommitType { return CommitTypeContinuation }

// PayloadType returns PayloadTypeContinuationInvalid.
func (ContinuationInvalidPayload) PayloadType() string { return PayloadTypeContinuationInvalid }

// Validate checks that history bounds are non-negative.
func (p ContinuationInvalidPayload) Validate() error {
	if p.PortableThrough < 0 {
		return errors.New("agentcore: continuation.invalid portable_through must be non-negative")
	}
	if p.HistoryUpperBound != nil && *p.HistoryUpperBound < 0 {
		return errors.New("agentcore: continuation.invalid history_upper_bound must be non-negative")
	}
	return nil
}
func (ContinuationInvalidPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeCompletedSuccess.
func (CompletedSuccessPayload) CommitType() CommitType { return CommitTypeCompletedSuccess }

// PayloadType returns "Completed.Success".
func (CompletedSuccessPayload) PayloadType() string { return string(CommitTypeCompletedSuccess) }

// Validate always succeeds for CompletedSuccessPayload.
func (CompletedSuccessPayload) Validate() error      { return nil }
func (CompletedSuccessPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeCompletedFailure.
func (CompletedFailurePayload) CommitType() CommitType { return CommitTypeCompletedFailure }

// PayloadType returns "Completed.Failure".
func (CompletedFailurePayload) PayloadType() string { return string(CommitTypeCompletedFailure) }

// Validate ensures Kind and optional AbortReason are recognized and agree on cancellation.
func (p CompletedFailurePayload) Validate() error {
	if p.Kind != FailureKindFailed && p.Kind != FailureKindCancelled {
		return fmt.Errorf("agentcore: invalid failure kind %q", p.Kind)
	}
	if p.AbortReason == "" {
		return nil
	}
	if !p.AbortReason.IsValid() {
		return fmt.Errorf("agentcore: invalid abort_reason %q", p.AbortReason)
	}
	if (p.Kind == FailureKindCancelled) != (p.AbortReason == AbortReasonCancelled) {
		return fmt.Errorf("agentcore: failure kind %q conflicts with abort_reason %q", p.Kind, p.AbortReason)
	}
	return nil
}
func (CompletedFailurePayload) sealedCommitPayload() {}

// CommitType returns CommitTypeResume.
func (ResumePayload) CommitType() CommitType { return CommitTypeResume }

// PayloadType returns "Resume".
func (ResumePayload) PayloadType() string { return string(CommitTypeResume) }

// Validate checks that optional Reason is either empty or recognized.
func (p ResumePayload) Validate() error {
	if p.Reason != "" && !p.Reason.IsValid() {
		return fmt.Errorf("agentcore: invalid resume reason %q", p.Reason)
	}
	return nil
}
func (ResumePayload) sealedCommitPayload() {}

// CommitType returns CommitTypeWorkCompletedTool.
func (CompletedToolPayload) CommitType() CommitType { return CommitTypeWorkCompletedTool }

// PayloadType returns "Work.CompletedTool".
func (CompletedToolPayload) PayloadType() string { return string(CommitTypeWorkCompletedTool) }

// Validate checks Call, Result, and optional SettlementKind.
func (p CompletedToolPayload) Validate() error {
	if err := p.Call.Validate(); err != nil {
		return err
	}
	if err := p.Result.Validate(); err != nil {
		return err
	}
	if p.SettlementKind != "" && !p.SettlementKind.IsValid() {
		return fmt.Errorf("agentcore: invalid tool settlement_kind %q", p.SettlementKind)
	}
	return nil
}
func (CompletedToolPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeWorkEventExecutionUpdated.
func (ExecutionUpdatedPayload) CommitType() CommitType { return CommitTypeWorkEventExecutionUpdated }

// PayloadType returns PayloadTypeExecutionUpdated.
func (ExecutionUpdatedPayload) PayloadType() string { return PayloadTypeExecutionUpdated }

// Validate checks the execution reference and any reported exit code.
func (p ExecutionUpdatedPayload) Validate() error {
	if strings.TrimSpace(p.WorkspaceID) == "" || strings.TrimSpace(p.ExecutionID) == "" {
		return errors.New("agentcore: execution update requires workspace_id and execution_id")
	}
	if (p.ExitCode != nil || p.Signal != "") && p.Status != "finished" {
		return errors.New("agentcore: only a finished execution may have an exit_code or signal")
	}
	if p.Name != "" && !IsValidToolTitle(p.Name) {
		return errors.New("agentcore: execution update name must be valid single-line text")
	}
	return validateOptionalJSON("execution_updated.metadata", p.Metadata)
}
func (ExecutionUpdatedPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeWorkEventDynamicEventObserved.
func (DynamicEventObservedPayload) CommitType() CommitType {
	return CommitTypeWorkEventDynamicEventObserved
}

// PayloadType returns PayloadTypeDynamicEventObserved.
func (DynamicEventObservedPayload) PayloadType() string { return PayloadTypeDynamicEventObserved }

// Validate ensures EventID is non-empty and optional Payload is valid JSON.
func (p DynamicEventObservedPayload) Validate() error {
	if strings.TrimSpace(p.EventID) == "" {
		return errors.New("agentcore: dynamic_event_observed event_id must not be empty")
	}
	return validateOptionalJSON("dynamic_event_observed.payload", p.Payload)
}
func (DynamicEventObservedPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeWorkEventAwaitTimedOut.
func (AwaitTimedOutPayload) CommitType() CommitType { return CommitTypeWorkEventAwaitTimedOut }

// PayloadType returns PayloadTypeAwaitTimedOut.
func (AwaitTimedOutPayload) PayloadType() string { return PayloadTypeAwaitTimedOut }

// Validate ensures at least CallID, EventIDs, or Message is provided.
func (p AwaitTimedOutPayload) Validate() error {
	if strings.TrimSpace(p.CallID) == "" && len(p.EventIDs) == 0 && strings.TrimSpace(p.Message) == "" {
		return errors.New("agentcore: await_timed_out requires call_id, event_ids, or message")
	}
	return ValidateNativeStrings(p.CallID)
}
func (AwaitTimedOutPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeWorkReasoning.
func (ReasoningPayload) CommitType() CommitType { return CommitTypeWorkReasoning }

// PayloadType returns "Work.Reasoning".
func (ReasoningPayload) PayloadType() string { return string(CommitTypeWorkReasoning) }

// Validate ensures optional Protocol is valid, at least one substantive reasoning field is present,
// and raw-only reasoning specifies a valid protocol for replay.
func (p ReasoningPayload) Validate() error {
	if err := validateOptionalProtocol("reasoning", p.Protocol); err != nil {
		return err
	}
	hasCanonical := strings.TrimSpace(p.VisibleText) != "" ||
		strings.TrimSpace(p.EncryptedContent) != "" ||
		strings.TrimSpace(p.Signature) != "" ||
		strings.TrimSpace(p.RedactedData) != ""
	if !hasCanonical && !hasNonNullJSON(p.Raw) {
		return errors.New("agentcore: reasoning requires visible_text, encrypted_content, signature, redacted_data, or non-null raw payload")
	}
	if !hasCanonical && !p.Protocol.Valid() {
		return errors.New("agentcore: raw-only reasoning requires a valid protocol")
	}
	if err := validateReasoningIdentity(p.ID, p.Signature, p.VisibleText, p.EncryptedContent, p.RedactedData); err != nil {
		return err
	}
	return validateNativeJSON("reasoning.raw", p.Raw)
}
func (ReasoningPayload) sealedCommitPayload() {}

func validateReasoningIdentity(id, signature, text, encrypted, redacted string) error {
	return ValidateNativeStrings(id, signature, signedText(signature, text), encrypted, redacted)
}

// Only signed text is part of the provider's replay identity.
func signedText(signature, text string) string {
	if signature == "" {
		return ""
	}
	return text
}

// CommitType returns CommitTypeWorkUnknown.
func (WorkUnknownPayload) CommitType() CommitType { return CommitTypeWorkUnknown }

// PayloadType returns "Work.Unknown".
func (WorkUnknownPayload) PayloadType() string { return string(CommitTypeWorkUnknown) }

// Validate ensures Protocol is valid and Raw is valid non-null JSON.
func (p WorkUnknownPayload) Validate() error {
	if !p.Protocol.Valid() {
		return fmt.Errorf("agentcore: work_unknown invalid protocol %q", p.Protocol)
	}
	if err := validateRequiredJSON("work_unknown.raw", p.Raw); err != nil {
		return err
	}
	return checkNativeJSON(p.Raw)
}
func (WorkUnknownPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeSnapshotLlmSettings.
func (LlmSettingsSnapshotPayload) CommitType() CommitType { return CommitTypeSnapshotLlmSettings }

// PayloadType returns "Snapshot.LlmSettings".
func (LlmSettingsSnapshotPayload) PayloadType() string { return string(CommitTypeSnapshotLlmSettings) }

// Validate rejects protocol settings that cannot be used for inference.
func (p LlmSettingsSnapshotPayload) Validate() error {
	if p.ProviderID.IsZero() {
		return errors.New("agentcore: llm_settings provider_id must not be empty")
	}
	if !p.Protocol.Valid() {
		return fmt.Errorf("agentcore: llm_settings invalid protocol %q", p.Protocol)
	}
	if err := validateSettingsModel(p.Protocol, p.Model); err != nil {
		return err
	}
	if !p.ServiceTier.ValidFor(p.Protocol) {
		return errors.New("agentcore: llm_settings: invalid service tier for protocol")
	}
	if err := llm.ValidateReasoning(p.Protocol, p.ReasoningEffort, p.ThinkingBudgetTokens); err != nil {
		return fmt.Errorf("agentcore: llm_settings: %w", err)
	}
	if err := validateACPConfigOverrides(p.Protocol, p.ACPConfigOverrides); err != nil {
		return err
	}
	if p.Cwd != nil {
		return p.Cwd.Validate()
	}
	return nil
}
func (LlmSettingsSnapshotPayload) sealedCommitPayload() {}

func validateSettingsModel(protocol llm.Protocol, model string) error {
	if model == "" {
		if protocol != llm.ProtocolACP {
			return errors.New("agentcore: llm_settings model must not be empty for non-acp protocol")
		}
		return nil
	}
	if err := ValidateNativeStrings(model); err != nil {
		return err
	}
	if strings.ContainsFunc(model, unicode.IsControl) {
		return errors.New("agentcore: llm_settings model must not contain control characters")
	}
	if strings.TrimSpace(model) != model {
		return errors.New("agentcore: llm_settings model must be trimmed")
	}
	if len(model) > maxModelNameLen {
		return fmt.Errorf("agentcore: llm_settings model exceeds maximum length %d", maxModelNameLen)
	}
	return nil
}

func validateOptionalProtocol(scope string, protocol llm.Protocol) error {
	if protocol == "" {
		return nil
	}
	if !protocol.Valid() {
		return fmt.Errorf("agentcore: %s invalid protocol %q", scope, protocol)
	}
	return nil
}

func validateACPConfigOverrides(protocol llm.Protocol, overrides map[string]string) error {
	if len(overrides) == 0 {
		return nil
	}
	if protocol != llm.ProtocolACP {
		return errors.New("agentcore: llm_settings acp_config_overrides is only allowed for acp protocol")
	}
	for k := range overrides {
		if strings.TrimSpace(k) == "" {
			return errors.New("agentcore: llm_settings acp_config_overrides key must not be empty")
		}
	}
	return nil
}

// CommitType returns CommitTypeSnapshotPendingTools.
func (PendingToolsSnapshotPayload) CommitType() CommitType { return CommitTypeSnapshotPendingTools }

// PayloadType returns "Snapshot.PendingTools".
func (PendingToolsSnapshotPayload) PayloadType() string {
	return string(CommitTypeSnapshotPendingTools)
}

// RequiresDispatchClaim identifies mutating tools whose one-shot send eligibility
// must be consumed atomically from the session's pending dispatch slot.
func (c PendingToolCall) RequiresDispatchClaim() bool {
	switch c.Kind {
	case PendingCallKindApplyPatch, PendingCallKindStartExecution, PendingCallKindWriteStdin, PendingCallKindStopExecution:
		return true
	default:
		return false
	}
}

// Validate checks call identities and allows only one bound call to occupy
// the session's send slot. Unbound siblings do not compete for it.
func (p PendingToolsSnapshotPayload) Validate() error {
	seenCallIDs := make(map[string]struct{}, len(p.Calls))
	seenInstanceIDs := make(map[string]struct{}, len(p.Calls))
	seenOutputIndexes := make(map[int]struct{}, len(p.Calls))
	var hasBoundDispatch bool
	for _, call := range p.Calls {
		if err := call.Validate(); err != nil {
			return err
		}
		if call.RequiresDispatchClaim() && call.DispatchID != "" {
			if hasBoundDispatch {
				return errors.New("agentcore: only one pending dispatch can require a send claim at a time")
			}
			hasBoundDispatch = true
		}
		if _, dup := seenCallIDs[call.CallID]; dup {
			return fmt.Errorf("agentcore: duplicate pending tool call_id %q", call.CallID)
		}
		seenCallIDs[call.CallID] = struct{}{}
		if _, dup := seenInstanceIDs[call.InstanceID]; dup {
			return fmt.Errorf("agentcore: duplicate pending tool instance_id %q", call.InstanceID)
		}
		seenInstanceIDs[call.InstanceID] = struct{}{}
		if call.OutputIndex != nil {
			if _, dup := seenOutputIndexes[*call.OutputIndex]; dup {
				return fmt.Errorf("agentcore: duplicate pending tool output_index %d", *call.OutputIndex)
			}
			seenOutputIndexes[*call.OutputIndex] = struct{}{}
		}
	}
	return nil
}
func (PendingToolsSnapshotPayload) sealedCommitPayload() {}

// Validate checks AskUserEntry structural invariants.
func (e AskUserEntry) Validate() error {
	if e.AskID <= 0 {
		return errors.New("agentcore: ask_user ask_id must be positive")
	}
	if e.CreatedEpoch < 0 {
		return errors.New("agentcore: ask_user created_epoch must be non-negative")
	}
	if err := validateRequiredJSON("ask_user.questions", e.Questions); err != nil {
		return err
	}
	if e.DeliveryMode != "" && e.DeliveryMode != AskUserDeliverySteerTurn && e.DeliveryMode != AskUserDeliverySynchronousCLI {
		return fmt.Errorf("agentcore: invalid ask_user delivery_mode %q", e.DeliveryMode)
	}
	if e.Source != "" && e.Source != AskUserSourceBuiltin && e.Source != AskUserSourceACPNative {
		return fmt.Errorf("agentcore: invalid ask_user source %q", e.Source)
	}
	switch e.Status {
	case AskUserStatusPending:
		if e.Answer != nil {
			return errors.New("agentcore: pending ask_user entry must not include answer")
		}
		return nil
	case AskUserStatusAnswered:
		return validateAskAnswer(e.Answer)
	default:
		return fmt.Errorf("agentcore: invalid ask_user status %q", e.Status)
	}
}

func validateAskAnswer(answer *AskUserAnswer) error {
	if answer == nil {
		return errors.New("agentcore: answered ask_user entry requires answer")
	}
	if answer.ResolvedEpoch < 0 {
		return errors.New("agentcore: ask_user resolved_epoch must be non-negative")
	}
	if answer.ExpectedTurnClock < 0 {
		return errors.New("agentcore: ask_user expected_turn_clock must be non-negative")
	}
	return validateRequiredJSON("ask_user.answer.response", answer.Response)
}

// CommitType returns CommitTypeSnapshotAskUser.
func (AskUserSnapshotPayload) CommitType() CommitType { return CommitTypeSnapshotAskUser }

// PayloadType returns "Snapshot.AskUser".
func (AskUserSnapshotPayload) PayloadType() string { return string(CommitTypeSnapshotAskUser) }

// Validate checks every entry and rejects duplicate AskIDs.
func (p AskUserSnapshotPayload) Validate() error {
	seen := make(map[int64]struct{}, len(p.Entries))
	for _, entry := range p.Entries {
		if err := entry.Validate(); err != nil {
			return err
		}
		if _, dup := seen[entry.AskID]; dup {
			return fmt.Errorf("agentcore: duplicate ask_user ask_id %d", entry.AskID)
		}
		seen[entry.AskID] = struct{}{}
	}
	return nil
}
func (AskUserSnapshotPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeLogProviderRequest.
func (ProviderRequestLogPayload) CommitType() CommitType { return CommitTypeLogProviderRequest }

// PayloadType returns "Log.ProviderRequest".
func (ProviderRequestLogPayload) PayloadType() string { return string(CommitTypeLogProviderRequest) }

// Validate checks Protocol, Model (optional for ACP), non-negative token counts, and Metadata JSON.
func (p ProviderRequestLogPayload) Validate() error {
	if !p.Protocol.Valid() {
		return fmt.Errorf("agentcore: provider_request invalid protocol %q", p.Protocol)
	}
	if err := validateOptionalEndpointDigest("provider_request.endpoint_digest", p.EndpointDigest); err != nil {
		return err
	}
	if p.Protocol != llm.ProtocolACP && strings.TrimSpace(p.Model) == "" {
		return errors.New("agentcore: provider_request model must not be empty for non-acp protocol")
	}
	if err := ValidateNativeStrings(p.Model); err != nil {
		return err
	}
	if err := validateOptionalNonNegInt64s(p.InputTokens, p.OutputTokens, p.CachedTokens, p.CacheCreationTokens, p.ReasoningTokens, p.TotalTokens, p.ContextWindowTokens); err != nil {
		return err
	}
	if p.DurationMS < 0 || p.TTFTMS < 0 || p.Retries < 0 {
		return errors.New("agentcore: provider_request timings and retries must be non-negative")
	}
	return validateOptionalJSON("provider_request.metadata", p.Metadata)
}
func (ProviderRequestLogPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeLogOther.
func (RetryLogPayload) CommitType() CommitType { return CommitTypeLogOther }

// PayloadType returns PayloadTypeLogRetry.
func (RetryLogPayload) PayloadType() string { return PayloadTypeLogRetry }

// Validate ensures Attempt > 0, BackoffMS >= 0, and Reason is non-empty.
func (p RetryLogPayload) Validate() error {
	if p.Attempt <= 0 {
		return errors.New("agentcore: retry log attempt must be positive")
	}
	if p.BackoffMS < 0 {
		return errors.New("agentcore: retry log backoff_ms must be non-negative")
	}
	if strings.TrimSpace(p.Reason) == "" {
		return errors.New("agentcore: retry log reason must not be empty")
	}
	return validateOptionalJSON("retry_log.metadata", p.Metadata)
}
func (RetryLogPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeLogOther.
func (DiagnosticLogPayload) CommitType() CommitType { return CommitTypeLogOther }

// PayloadType returns PayloadTypeLogDiagnostic.
func (DiagnosticLogPayload) PayloadType() string { return PayloadTypeLogDiagnostic }

// Validate ensures Code and Message are non-empty.
func (p DiagnosticLogPayload) Validate() error {
	if strings.TrimSpace(p.Code) == "" {
		return errors.New("agentcore: diagnostic log code must not be empty")
	}
	if strings.TrimSpace(p.Message) == "" {
		return errors.New("agentcore: diagnostic log message must not be empty")
	}
	return validateOptionalJSON("diagnostic_log.metadata", p.Metadata)
}
func (DiagnosticLogPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeLogOther.
func (ResponsesObservationPayload) CommitType() CommitType { return CommitTypeLogOther }

// PayloadType returns PayloadTypeLogResponsesObservation.
func (ResponsesObservationPayload) PayloadType() string { return PayloadTypeLogResponsesObservation }

// Validate ensures LogicalRequestID and Outcome are non-empty.
func (p ResponsesObservationPayload) Validate() error {
	if strings.TrimSpace(p.LogicalRequestID) == "" {
		return errors.New("agentcore: responses_observation logical_request_id must not be empty")
	}
	if strings.TrimSpace(p.Outcome) == "" {
		return errors.New("agentcore: responses_observation outcome must not be empty")
	}
	return validateOptionalJSON("responses_observation.diagnostics", p.Diagnostics)
}
func (ResponsesObservationPayload) sealedCommitPayload() {}

// CommitType returns CommitTypeLogOther.
func (GeminiModelStepsPayload) CommitType() CommitType { return CommitTypeLogOther }

// PayloadType returns PayloadTypeLogGeminiModelSteps.
func (GeminiModelStepsPayload) PayloadType() string { return PayloadTypeLogGeminiModelSteps }

// Validate ensures Steps is non-empty and contains valid non-null JSON elements.
func (p GeminiModelStepsPayload) Validate() error {
	if len(p.Steps) == 0 {
		return errors.New("agentcore: gemini_model_steps steps must not be empty")
	}
	if err := ValidateNativeStrings(p.InteractionID); err != nil {
		return err
	}
	for i, raw := range p.Steps {
		if err := validateRequiredJSON(fmt.Sprintf("gemini_model_steps.steps[%d]", i), raw); err != nil {
			return err
		}
		if err := checkNativeJSON(raw); err != nil {
			return err
		}
	}
	return nil
}
func (GeminiModelStepsPayload) sealedCommitPayload() {}

// CommitType returns the coarse-grained commit_type column value preserved on RawPayload.
func (p RawPayload) CommitType() CommitType { return p.Type }

// PayloadType returns the unrecognized future payload.type discriminator string.
func (p RawPayload) PayloadType() string { return p.PayloadTypeName }

// Validate rejects writing unrecognized RawPayload values through the typed write API.
func (RawPayload) Validate() error {
	return errors.New("agentcore: raw unrecognized payload cannot be persisted directly")
}
func (RawPayload) sealedCommitPayload() {}

func buildPayloadCodecs() payloadCodecRegistry {
	reg := payloadCodecRegistry{
		byName:     make(map[string]payloadCodec, 40),
		byType:     make(map[reflect.Type]payloadCodec, 40),
		categories: make(map[CommitType]struct{}),
	}
	// Keep legacy coarse parent categories valid for historical rows and unknown future subtypes.
	reg.categories[CommitTypeIndexEventSteer] = struct{}{}
	reg.categories[CommitTypeIndexEventNoSteer] = struct{}{}
	reg.categories[CommitTypeWorkEvent] = struct{}{}
	registerEventAndMessagePayloads(&reg)
	registerLifecycleAndBoundaryPayloads(&reg)
	registerWorkSnapshotAndLogPayloads(&reg)
	return reg
}

func registerEventAndMessagePayloads(reg *payloadCodecRegistry) {
	registerPayload[UserMessagePayload](reg)
	registerPayload[AskUserAnsweredPayload](reg)
	registerPayload[SchedulePayload](reg)
	registerPayload[ImEventPayload](reg)
	registerPayload[SubagentCompletedPayload](reg)
	registerPayload[SubagentAskPayload](reg)
	registerPayload[TurnAbortedPayload](reg)
	registerPayload[ProgressNotePayload](reg)
	registerPayload[SubagentCreatedPayload](reg)
	registerPayload[CompactionRejectedPayload](reg)
	registerPayload[FailureNoticePayload](reg)
	registerPayload[AssistantCommentaryPayload](reg)
	registerPayload[AssistantFinalPayload](reg)
}

func registerLifecycleAndBoundaryPayloads(reg *payloadCodecRegistry) {
	registerPayload[CompactionSummaryPayload](reg)
	registerPayload[CompactionSwitchRepairPayload](reg)
	registerPayload[CompactionSwitchPrunePayload](reg)
	registerPayload[CompactionHandoffPayload](reg)
	registerPayload[ContinuationGeminiPayload](reg)
	registerPayload[ContinuationACPPayload](reg)
	registerPayload[ContinuationInvalidPayload](reg)
	registerPayload[CompletedSuccessPayload](reg)
	registerPayload[CompletedFailurePayload](reg)
	registerPayload[ResumePayload](reg)
}

func registerWorkSnapshotAndLogPayloads(reg *payloadCodecRegistry) {
	registerPayload[CompletedToolPayload](reg)
	registerPayload[ExecutionUpdatedPayload](reg)
	registerPayload[DynamicEventObservedPayload](reg)
	registerPayload[AwaitTimedOutPayload](reg)
	registerPayload[ReasoningPayload](reg)
	registerPayload[WorkUnknownPayload](reg)
	registerPayload[LlmSettingsSnapshotPayload](reg)
	registerPayload[PendingToolsSnapshotPayload](reg)
	registerPayload[AskUserSnapshotPayload](reg)
	registerPayload[ProviderRequestLogPayload](reg)
	registerPayload[RetryLogPayload](reg)
	registerPayload[DiagnosticLogPayload](reg)
	registerPayload[ResponsesObservationPayload](reg)
	registerPayload[GeminiModelStepsPayload](reg)
}

func registerPayload[T CommitPayload](reg *payloadCodecRegistry) {
	var zero T
	pt := zero.PayloadType()
	ct := zero.CommitType()
	codec := payloadCodec{
		commitType: ct,
		marshal: func(p CommitPayload) ([]byte, error) {
			v, ok := p.(T)
			if !ok {
				return nil, fmt.Errorf("unexpected payload Go type %T for %q", p, pt)
			}
			return json.Marshal(typedEnvelope[T]{Type: pt, Body: v})
		},
		unmarshal: func(raw []byte) (CommitPayload, error) {
			if ct == CommitTypeCompactionPoint {
				if err := checkCheckpointFields(raw, pt); err != nil {
					return nil, err
				}
			}
			var env typedEnvelope[T]
			if err := json.Unmarshal(raw, &env); err != nil {
				return nil, err
			}
			// JSON v2 writes nil slices as []. On read, missing and null are not empty snapshots.
			switch p := any(&env.Body).(type) {
			case *PendingToolsSnapshotPayload:
				if p.Calls == nil {
					return nil, errors.New("agentcore: pending_tools snapshot missing calls array")
				}
			case *AskUserSnapshotPayload:
				if p.Entries == nil {
					return nil, errors.New("agentcore: ask_user snapshot missing entries array")
				}
			}
			if err := env.Body.Validate(); err != nil {
				return nil, err
			}
			return env.Body, nil
		},
	}
	reg.byName[pt] = codec
	reg.byType[reflect.TypeFor[T]()] = codec
	reg.categories[ct] = struct{}{}
}

func validateNonEmptyParts(parts []MessagePart) error {
	if len(parts) == 0 {
		return errors.New("agentcore: message parts must not be empty")
	}
	for _, part := range parts {
		if err := part.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func validateAssistantContent(label string, parts []MessagePart, providerItem jsontext.Value, itemID, signature string) error {
	if err := ValidateNativeStrings(itemID, signature); err != nil {
		return err
	}
	if len(parts) == 0 && strings.TrimSpace(signature) == "" {
		return fmt.Errorf("agentcore: %s requires parts or a non-empty signature", label)
	}
	for _, part := range parts {
		if err := part.Validate(); err != nil {
			return err
		}
		if err := ValidateNativeStrings(signedText(signature, part.Text)); err != nil {
			return err
		}
	}
	return validateNativeJSON(label+".provider_item", providerItem)
}

func hasNonNullJSON(raw jsontext.Value) bool {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	return len(trimmed) > 0 && trimmed.IsValid() && trimmed.Kind() != 'n'
}

func validateRequiredJSON(field string, raw jsontext.Value) error {
	if !hasNonNullJSON(raw) {
		return fmt.Errorf("agentcore: %s must be valid non-null JSON", field)
	}
	return nil
}

func validateOptionalJSON(field string, raw jsontext.Value) error {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 {
		return nil
	}
	if !trimmed.IsValid() {
		return fmt.Errorf("agentcore: %s must be valid JSON", field)
	}
	return nil
}

func validateNativeJSON(field string, raw jsontext.Value) error {
	if err := validateOptionalJSON(field, raw); err != nil {
		return err
	}
	return checkNativeJSON(raw)
}

func validateOptionalEndpointDigest(field, digest string) error {
	if digest == "" {
		return nil
	}
	if len(digest) != sha256.Size*2 {
		return fmt.Errorf("agentcore: %s must be a 64-character lowercase hex SHA-256 digest", field)
	}
	for i := range len(digest) {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("agentcore: %s must be a 64-character lowercase hex SHA-256 digest", field)
		}
	}
	return nil
}

func validateOptionalNonNegInt64s(vals ...*int64) error {
	for _, v := range vals {
		if v != nil && *v < 0 {
			return errors.New("agentcore: token counts must be non-negative")
		}
	}
	return nil
}
