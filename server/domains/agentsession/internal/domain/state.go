package domain

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Sentinel errors returned by ValidateAndNormalizeCommitBatch and ValidateCommitGroup.
var (
	// ErrBatchInvalid indicates a structurally invalid commit group (empty, duplicate singleton,
	// multiple lifecycle decisions, Work.CompletedTool following Snapshot.PendingTools,
	// out-of-range OutputIndex on a new pending batch, or explicit non-empty pending calls
	// alongside completion).
	ErrBatchInvalid = errors.New("agentcore: invalid commit batch")
	// ErrPendingStateConflict indicates a commit conflicts with currently open or newly introduced pending tools.
	ErrPendingStateConflict = errors.New("agentcore: commit conflicts with pending tools state")
)

type batchInspection struct {
	explicitPending PendingToolsSnapshotPayload
	hasPending      bool
	hasCompaction   bool
	hasFinal        bool
	hasResume       bool
	hasCompletion   bool
	outputs         BatchOutputs
	completedTools  []CompletedToolPayload
}

// BatchOutputs tracks the model slots in one commit group, excluding tool calls.
type BatchOutputs struct {
	// Count is the number of model records in the original output sequence.
	Count  int
	closed bool
}

// ProjectStateFromGroup computes the deterministic AgentState at a commit boundary from:
//  1. latestPending + pendingCommitIndex: the most recent Snapshot.PendingTools payload at or before the boundary,
//  2. latestStateGroup: all CommitRecord parts sharing the latest commit_index containing at least one
//     non-transparent StateHistoryCommitTypes entry, ordered by part_index ascending.
//
// Completion anchors (Completed.Success / Completed.Failure) at or after pendingCommitIndex seal
// any stale pre-completion pending snapshot; otherwise non-empty pending calls take precedence.
func ProjectStateFromGroup(
	latestPending PendingToolsSnapshotPayload,
	pendingCommitIndex int64,
	latestStateGroup []CommitRecord,
) AgentState {
	anchor, hasAnchor, anchorIndex := findLifecycleAnchor(latestStateGroup)
	if hasAnchor && isTerminalCompletion(anchor.Stage) && anchorIndex >= pendingCommitIndex {
		return anchor
	}
	if len(latestPending.Calls) > 0 {
		return projectPendingTools(latestPending.Calls)
	}
	if hasAnchor {
		return anchor
	}
	for _, rec := range slices.Backward(latestStateGroup) {
		if IsTransparentSwitchCheckpoint(rec.Payload) {
			continue
		}
		if st, ok := mapHistoryCommitType(rec.CommitType); ok {
			return st
		}
	}
	return AgentState{Stage: StateStageEmpty}
}

// ValidateAndNormalizeCommitBatch canonicalizes payloads, verifies single-group invariants
// for an ordinary append batch (singleton snapshots, single lifecycle decision,
// Snapshot.PendingTools not preceding Work.CompletedTool, OutputIndex bounds for new pending
// batches, and pending-tool compatibility against currentPending), and returns whether an
// explicit empty Snapshot.PendingTools reset must be appended to seal a terminal completion.
// currentPending is invoked lazily at most once and never invoked for unrelated ordinary groups.
func ValidateAndNormalizeCommitBatch(
	payloads []CommitPayload,
	currentPending func() ([]PendingToolCall, error),
) (bool, error) {
	info, err := inspectCommitBatch(payloads)
	if err != nil {
		return false, err
	}
	return validateOrdinaryBatch(info, currentPending)
}

// ValidateCommitGroup validates shared single-group shape and lifecycle invariants for a
// lock-held trusted group whose Snapshot.PendingTools payload (if any) is authoritative.
func ValidateCommitGroup(payloads []CommitPayload) error {
	info, err := inspectCommitBatch(payloads)
	if err != nil {
		return err
	}
	return validateOpenPendingInvariants(info, len(info.explicitPending.Calls) > 0)
}

// IsModelOutput reports whether payload is one of the four model-output commit payloads.
func IsModelOutput(payload CommitPayload) bool {
	switch payload.(type) {
	case AssistantCommentaryPayload,
		AssistantFinalPayload,
		ReasoningPayload,
		WorkUnknownPayload:
		return true
	default:
		return false
	}
}

// IsBatchMetadata reports whether a record describes the response without
// occupying an output slot or starting the next part of the history.
func IsBatchMetadata(payload CommitPayload) bool {
	switch payload.CommitType() {
	case CommitTypeSnapshotPendingTools, CommitTypeLogProviderRequest, CommitTypeContinuation:
		return true
	default:
		return false
	}
}

// Add reports whether payload occupies a model slot. Once the pending snapshot
// is present, the first non-output, non-metadata record ends the batch.
func (b *BatchOutputs) Add(payload CommitPayload, afterSnapshot bool) bool {
	if b.closed {
		return false
	}
	if IsModelOutput(payload) {
		b.Count++
		return true
	}
	b.closed = afterSnapshot && !IsBatchMetadata(payload)
	return false
}

// ToolCallMatchesPending reports whether call matches pending's immutable invocation fields
// (InstanceID, ItemID, Signature, CallID, Name, Arguments, and Raw) using lossless JSON equality.
func ToolCallMatchesPending(call ToolCall, pending PendingToolCall) bool {
	if strings.TrimSpace(call.InstanceID) == "" || call.InstanceID != pending.InstanceID {
		return false
	}
	return pendingInvocationView(call).Equal(pendingInvocationView(pending.ToolCall()))
}

// IsRetainedNoSteerEvent reports whether payload is a non-steering event retained
// across compaction (non-system progress notes and subagent creation records).
func IsRetainedNoSteerEvent(payload CommitPayload) bool {
	switch p := payload.(type) {
	case ProgressNotePayload:
		return !p.ExcludedFromTrim()
	case SubagentCreatedPayload:
		return true
	default:
		return false
	}
}

func inspectCommitBatch(payloads []CommitPayload) (batchInspection, error) {
	if len(payloads) == 0 {
		return batchInspection{}, fmt.Errorf("%w: commit batch must not be empty", ErrBatchInvalid)
	}
	var (
		seenDecision bool
		singletons   = make(map[CommitType]struct{}, 5)
		info         batchInspection
	)
	for _, p := range payloads {
		norm, err := CanonicalizeCommitPayload(p)
		if err != nil {
			return batchInspection{}, fmt.Errorf("%w: %w", ErrBatchInvalid, err)
		}
		if err := info.addPayload(norm, singletons, &seenDecision); err != nil {
			return batchInspection{}, err
		}
	}
	if err := validateCompletedToolInstances(info.completedTools); err != nil {
		return batchInspection{}, err
	}
	return info, nil
}

func (info *batchInspection) addPayload(
	norm CommitPayload,
	singletons map[CommitType]struct{},
	seenDecision *bool,
) error {
	ct := norm.CommitType()
	if err := recordGroupUniqueness(ct, singletons, seenDecision); err != nil {
		return err
	}
	if info.hasPending && ct == CommitTypeWorkCompletedTool {
		return fmt.Errorf("%w: %s must not follow %s in the same commit group", ErrBatchInvalid, CommitTypeWorkCompletedTool, CommitTypeSnapshotPendingTools)
	}
	info.outputs.Add(norm, info.hasPending)
	info.recordPayloadFlags(norm, ct)
	return nil
}

func recordGroupUniqueness(
	ct CommitType,
	singletons map[CommitType]struct{},
	seenDecision *bool,
) error {
	if ct.IsLifecycleDecision() {
		if *seenDecision {
			return fmt.Errorf("%w: only one lifecycle decision is allowed per commit group", ErrBatchInvalid)
		}
		*seenDecision = true
	}
	if ct.IsSingletonInGroup() {
		if _, dup := singletons[ct]; dup {
			return fmt.Errorf("%w: duplicate %s in the same commit group", ErrBatchInvalid, ct)
		}
		singletons[ct] = struct{}{}
	}
	return nil
}

func (info *batchInspection) recordPayloadFlags(norm CommitPayload, ct CommitType) {
	switch ct {
	case CommitTypeCompactionPoint:
		info.hasCompaction = true
	case CommitTypeAssistantMessageFinal:
		info.hasFinal = true
	case CommitTypeResume:
		info.hasResume = true
	case CommitTypeCompletedSuccess, CommitTypeCompletedFailure:
		info.hasCompletion = true
	default:
	}
	switch v := norm.(type) {
	case PendingToolsSnapshotPayload:
		info.explicitPending = v
		info.hasPending = true
	case CompletedToolPayload:
		info.completedTools = append(info.completedTools, v)
	}
}

func (info *batchInspection) needsCurrentPending() bool {
	return info.hasPending ||
		len(info.completedTools) > 0 ||
		info.hasCompaction ||
		info.hasResume ||
		info.hasFinal ||
		info.hasCompletion
}

func validateOrdinaryBatch(
	info batchInspection,
	currentPending func() ([]PendingToolCall, error),
) (bool, error) {
	hasNewPending := info.hasPending && len(info.explicitPending.Calls) > 0
	if err := validateOpenPendingInvariants(info, hasNewPending); err != nil {
		return false, err
	}
	if info.hasPending && len(info.completedTools) > 0 {
		return false, fmt.Errorf("%w: cannot combine %s with %s in ordinary append", ErrPendingStateConflict, CommitTypeWorkCompletedTool, CommitTypeSnapshotPendingTools)
	}
	if hasNewPending {
		if err := validateNewPendingBatchOutputIndices(info.outputs.Count, info.explicitPending.Calls); err != nil {
			return false, err
		}
	}
	if !info.needsCurrentPending() || currentPending == nil {
		return false, nil
	}
	cur, err := currentPending()
	if err != nil {
		return false, err
	}
	if len(cur) == 0 {
		return false, nil
	}
	return validateAgainstOpenPending(info)
}

func validateAgainstOpenPending(info batchInspection) (bool, error) {
	if err := validateOpenPendingConflicts(info); err != nil {
		return false, err
	}
	if len(info.completedTools) > 0 {
		return false, fmt.Errorf("%w: ordinary append cannot record %s while pending tools remain open", ErrPendingStateConflict, CommitTypeWorkCompletedTool)
	}
	if info.hasCompletion {
		return !info.hasPending, nil
	}
	return false, fmt.Errorf("%w: ordinary append cannot modify open pending tools snapshot", ErrPendingStateConflict)
}

func validateOpenPendingConflicts(info batchInspection) error {
	if info.hasCompaction {
		return fmt.Errorf("%w: cannot commit %s while pending tools remain open", ErrPendingStateConflict, CommitTypeCompactionPoint)
	}
	if info.hasResume {
		return fmt.Errorf("%w: cannot commit %s while pending tools remain open", ErrPendingStateConflict, CommitTypeResume)
	}
	if info.hasFinal {
		return fmt.Errorf("%w: cannot commit %s while pending tools remain open", ErrPendingStateConflict, CommitTypeAssistantMessageFinal)
	}
	return nil
}

func validateOpenPendingInvariants(info batchInspection, pendingOpen bool) error {
	if !pendingOpen {
		return nil
	}
	if err := validateOpenPendingConflicts(info); err != nil {
		return err
	}
	if info.hasCompletion {
		return fmt.Errorf("%w: cannot complete turn with non-empty pending tools", ErrBatchInvalid)
	}
	return nil
}

func validateNewPendingBatchOutputIndices(modelOutputCount int, calls []PendingToolCall) error {
	total := modelOutputCount + len(calls)
	for _, call := range calls {
		if call.OutputIndex == nil {
			continue
		}
		if *call.OutputIndex < 0 || *call.OutputIndex >= total {
			return fmt.Errorf("%w: pending tool call %q output_index %d out of range [0, %d)", ErrBatchInvalid, call.CallID, *call.OutputIndex, total)
		}
	}
	return nil
}

func validateCompletedToolInstances(completed []CompletedToolPayload) error {
	if len(completed) == 0 {
		return nil
	}
	var seen map[string]struct{}
	if len(completed) > 1 {
		seen = make(map[string]struct{}, len(completed))
	}
	for _, ct := range completed {
		id := ct.Call.InstanceID
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("%w: completed tool instance_id must not be empty", ErrBatchInvalid)
		}
		if seen == nil {
			continue
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("%w: duplicate completed tool instance_id %q in the same commit group", ErrBatchInvalid, id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

func pendingInvocationView(call ToolCall) PendingToolCall {
	return PendingToolCall{
		InstanceID: call.InstanceID,
		ItemID:     call.ItemID,
		Signature:  call.Signature,
		CallID:     call.CallID,
		Name:       call.Name,
		Arguments:  call.Arguments,
		Raw:        call.Raw,
	}
}

func hasOrdinaryPending(calls []PendingToolCall) bool {
	for _, call := range calls {
		if !call.IsAwaitCall() {
			return true
		}
	}
	return false
}

func isTerminalCompletion(stage StateStage) bool {
	return stage == StateStageCompletedSuccess || stage == StateStageCompletedFailure
}

func projectPendingTools(calls []PendingToolCall) AgentState {
	cloned := slices.Clone(calls)
	if hasOrdinaryPending(cloned) {
		return AgentState{
			Stage:        StateStageToolPending,
			PendingCalls: cloned,
		}
	}
	return AgentState{
		Stage:        StateStageAwaitPending,
		PendingCalls: cloned,
	}
}

func findLifecycleAnchor(group []CommitRecord) (AgentState, bool, int64) {
	for _, rec := range slices.Backward(group) {
		switch rec.CommitType {
		case CommitTypeCompletedSuccess:
			return AgentState{Stage: StateStageCompletedSuccess}, true, rec.CommitIndex
		case CommitTypeCompletedFailure:
			st := AgentState{Stage: StateStageCompletedFailure}
			if norm, err := CanonicalizeCommitPayload(rec.Payload); err == nil {
				if p, ok := norm.(CompletedFailurePayload); ok {
					st.FailureReason = p.Message
					st.FailureCancelled = p.Kind == FailureKindCancelled
				}
			}
			return st, true, rec.CommitIndex
		case CommitTypeResume:
			var reason ResumeReason
			if norm, err := CanonicalizeCommitPayload(rec.Payload); err == nil {
				if p, ok := norm.(ResumePayload); ok {
					reason = p.Reason
				}
			}
			return AgentState{
				Stage:        StateStageResuming,
				ResumeReason: reason,
			}, true, rec.CommitIndex
		default:
		}
	}
	return AgentState{}, false, 0
}

func mapHistoryCommitType(ct CommitType) (AgentState, bool) {
	switch ct {
	case CommitTypeCompactionPoint:
		return AgentState{Stage: StateStageCompacted}, true
	case CommitTypeAssistantMessageFinal:
		return AgentState{Stage: StateStageAssistantFinal}, true
	case CommitTypeAssistantMessageCommentary,
		CommitTypeWorkReasoning,
		CommitTypeWorkUnknown:
		return AgentState{Stage: StateStageAssistantCommentary}, true
	case CommitTypeIndexEventSteer,
		CommitTypeWorkEvent:
		return AgentState{Stage: StateStageUserMessage}, true
	case CommitTypeWorkCompletedTool:
		return AgentState{Stage: StateStageToolCompleted}, true
	default:
		return AgentState{}, false
	}
}
