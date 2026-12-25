package llmprovider

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

type toolSlot struct {
	index int
	call  domain.PendingToolCall
}

type toolBatch struct {
	open map[string]toolSlot
}

type batchManifest struct {
	rec   domain.CommitRecord
	calls []domain.PendingToolCall
}

type fullGroup struct {
	batch         batchManifest
	pre           []domain.CommitRecord
	modelRecs     []domain.CommitRecord
	after         []domain.CommitRecord
	hasCompaction bool
	outputs       domain.BatchOutputs
	hasLog        bool
	hasFormalDone bool
}

type recordOpts struct {
	matched       bool
	incremental   bool
	emptyResponse bool
	hasCompaction bool
	compacting    bool
	skipPos       public.CommitPos
}

func (s *step) applyGroup(w *replayWindow, batch *toolBatch, group []domain.CommitRecord, id string, compacting bool, media *mediaKeys) error {
	if id != "" {
		return s.applyIncrementalGroup(w, batch, group, compacting, media)
	}
	return s.applyFullGroup(w, batch, group, compacting, media)
}

func (s *step) applyIncrementalGroup(w *replayWindow, batch *toolBatch, group []domain.CommitRecord, compacting bool, media *mediaKeys) error {
	var manifest batchManifest
	var hasLog, hasFormalDone bool
	contPos := s.Continuation.Pos()
	for _, r := range group {
		if r.Pos() == contPos {
			continue
		}
		if rejectsIncremental(r.Payload) {
			return errFullReplay
		}
		switch p := r.Payload.(type) {
		case domain.PendingToolsSnapshotPayload:
			if err := s.recordManifest(&manifest, r, p); err != nil {
				return err
			}
		case domain.CompletedSuccessPayload, domain.CompletedFailurePayload:
			if r.Pos().After(contPos) {
				hasFormalDone = true
			}
		case domain.ProviderRequestLogPayload:
			if r.Pos().After(contPos) {
				hasLog = true
			}
		}
	}
	if hasFormalDone && hasLog {
		return errFullReplay
	}
	if err := openManifest(w, batch, manifest); err != nil {
		return err
	}
	return s.applyRecords(w, batch, group, recordOpts{
		incremental: true,
		compacting:  compacting,
		skipPos:     manifest.rec.Pos(),
	}, media)
}

func (s *step) recordManifest(manifest *batchManifest, r domain.CommitRecord, p domain.PendingToolsSnapshotPayload) error {
	if len(p.Calls) == 0 || !s.isContinuationManifest(r) {
		return nil
	}
	if len(manifest.calls) != 0 {
		return errFullReplay
	}
	*manifest = batchManifest{rec: r, calls: p.Calls}
	return nil
}

func openManifest(w *replayWindow, batch *toolBatch, manifest batchManifest) error {
	if len(manifest.calls) == 0 {
		return nil
	}
	if len(batch.open) != 0 {
		return errFullReplay
	}
	if err := (domain.PendingToolsSnapshotPayload{Calls: manifest.calls}).Validate(); err != nil {
		return errFullReplay
	}
	for _, c := range manifest.calls {
		batch.addResultSlot(w, c)
	}
	return nil
}

func (s *step) applyFullGroup(w *replayWindow, batch *toolBatch, group []domain.CommitRecord, compacting bool, media *mediaKeys) error {
	var fg fullGroup
	opts := recordOpts{matched: s.matchesGroup(group), compacting: compacting}
	for _, r := range group {
		if r.Payload.CommitType() == domain.CommitTypeCompactionPoint {
			fg.hasCompaction = true
		}
		switch p := r.Payload.(type) {
		case domain.PendingToolsSnapshotPayload:
			if len(p.Calls) != 0 && len(fg.batch.calls) == 0 && !isRemainingSnapshot(p.Calls, batch.open) {
				fg.batch = batchManifest{rec: r, calls: p.Calls}
				continue
			}
		case domain.CompletedSuccessPayload, domain.CompletedFailurePayload:
			fg.hasFormalDone = true
		case domain.ProviderRequestLogPayload:
			fg.hasLog = true
		}
		fg.addRecord(r)
	}
	if len(fg.batch.calls) == 0 {
		opts.emptyResponse = fg.isEmptyResponse()
		opts.hasCompaction = fg.hasCompaction
		return s.applyRecords(w, batch, group, opts, media)
	}
	return s.applyBatchGroup(w, batch, group[0].CommitIndex, &fg, opts, media)
}

func (g *fullGroup) addRecord(r domain.CommitRecord) {
	afterSnapshot := len(g.batch.calls) != 0
	switch {
	case g.outputs.Add(r.Payload, afterSnapshot):
		g.modelRecs = append(g.modelRecs, r)
	case afterSnapshot:
		g.after = append(g.after, r)
	default:
		g.pre = append(g.pre, r)
	}
}

func (g *fullGroup) isEmptyResponse() bool {
	return !g.hasCompaction && g.hasFormalDone && g.hasLog && g.outputs.Count == 0
}

func (s *step) applyBatchGroup(w *replayWindow, batch *toolBatch, commitIndex int64, fg *fullGroup, opts recordOpts, media *mediaKeys) error {
	if err := s.applyRecords(w, batch, fg.pre, opts, media); err != nil {
		return err
	}
	if len(batch.open) != 0 {
		return replayErr(fg.batch.rec, fmt.Errorf("replay has %d unresolved tool calls before new batch", len(batch.open)))
	}
	batchStart := len(w.items)
	if err := s.openFullBatch(w, batch, fg.modelRecs, fg.batch.calls, opts, media); err != nil {
		return replayErr(fg.batch.rec, err)
	}
	w.setProcessed(batchStart)
	w.metered = len(w.items) - len(fg.batch.calls)
	w.responseIndex = commitIndex
	return s.applyRecords(w, batch, fg.after, opts, media)
}

func (s *step) applyRecords(w *replayWindow, batch *toolBatch, records []domain.CommitRecord, opts recordOpts, media *mediaKeys) error {
	matchBatch := len(batch.open) != 0
	seal := false
	emptyPending := opts.emptyResponse
	for _, r := range records {
		if opts.skipPos.CommitIndex != 0 && r.Pos() == opts.skipPos {
			continue
		}
		switch p := r.Payload.(type) {
		case domain.CompletedToolPayload:
			if err := applyToolRecord(w, batch, r, p, matchBatch, opts, media); err != nil {
				return err
			}
		case domain.PendingToolsSnapshotPayload:
			if len(p.Calls) == 0 {
				seal = true
			} else if err := checkSnapshot(batch.open, r, p, opts.incremental); err != nil {
				return err
			}
		case domain.CompletedSuccessPayload, domain.CompletedFailurePayload:
			seal = true
			w.completeTurn(r, opts.hasCompaction, emptyPending)
			emptyPending = false
		default:
			if err := s.applyOtherRecord(w, r, opts, media); err != nil {
				return err
			}
		}
	}
	if seal {
		clear(batch.open)
	}
	return nil
}

func (w *replayWindow) completeTurn(r domain.CommitRecord, hasCompaction, emptyPending bool) {
	// A failed turn can still be resumed. Completing a compaction does not
	// answer the retained conversation either.
	_, w.afterFailure = r.Payload.(domain.CompletedFailurePayload)
	if !w.afterFailure && !hasCompaction {
		w.unansweredAt = 0
	}
	if emptyPending {
		advanceWindow(w, r.CommitIndex)
	}
}

func (s *step) applyOtherRecord(w *replayWindow, r domain.CommitRecord, opts recordOpts, media *mediaKeys) error {
	if _, resume := r.Payload.(domain.ResumePayload); resume {
		w.afterFailure = false
		return nil
	}
	if domain.IsBatchMetadata(r.Payload) {
		return nil
	}
	if err := s.appendRecord(w, r, opts, media); err != nil {
		return err
	}
	if !opts.incremental && domain.IsModelOutput(r.Payload) {
		advanceWindow(w, r.CommitIndex)
	}
	return nil
}

func checkSnapshot(open map[string]toolSlot, r domain.CommitRecord, p domain.PendingToolsSnapshotPayload, incremental bool) error {
	if err := p.Validate(); err != nil {
		if incremental {
			return errFullReplay
		}
		return replayErr(r, err)
	}
	if len(p.Calls) != len(open) || !isRemainingSnapshot(p.Calls, open) {
		if incremental {
			return errFullReplay
		}
		return replayErr(r, errors.New("commit group contains multiple tool batches"))
	}
	return nil
}

func applyToolRecord(w *replayWindow, batch *toolBatch, r domain.CommitRecord, p domain.CompletedToolPayload, matchBatch bool, opts recordOpts, media *mediaKeys) error {
	call := p.Call
	slot, found := batch.open[call.InstanceID]
	if strings.TrimSpace(call.InstanceID) == "" || matchBatch && (!found || !domain.ToolCallMatchesPending(call, slot.call)) {
		if opts.incremental {
			return errFullReplay
		}
		return replayErr(r, fmt.Errorf("unexpected tool result %q for instance %q", call.CallID, call.InstanceID))
	}
	result, err := toolResultItem(p)
	if err != nil {
		return replayErr(r, err)
	}
	if matchBatch {
		w.items[slot.index] = result
		delete(batch.open, call.InstanceID)
	} else {
		if opts.incremental {
			return errFullReplay
		}
		item := toolCallItem(call, opts.matched)
		if !opts.matched {
			w.repaired = true
			w.markPortableTool(len(w.items), false)
			w.markPortableTool(len(w.items)+1, true)
		}
		w.items = append(w.items, item, result)
		slot.index = len(w.items) - 1
	}
	return media.captureItem(r.Pos(), 0, slot.index, result, nil)
}

func advanceWindow(w *replayWindow, commitIndex int64) {
	end := len(w.items)
	w.setProcessed(end)
	w.metered = end
	w.responseIndex = commitIndex
}

func (s *step) openFullBatch(w *replayWindow, batch *toolBatch, modelRecs []domain.CommitRecord, calls []domain.PendingToolCall, opts recordOpts, media *mediaKeys) error {
	slots, err := placeCallSlots(calls, len(modelRecs))
	if err != nil {
		return err
	}
	for _, slot := range slots {
		if slot != 0 {
			if !opts.matched {
				w.repaired = true
				w.markPortableTool(len(w.items), false)
			}
			w.items = append(w.items, toolCallItem(calls[slot-1].ToolCall(), opts.matched))
			continue
		}
		if err := s.appendRecord(w, modelRecs[0], opts, media); err != nil {
			return err
		}
		modelRecs = modelRecs[1:]
	}
	for _, slot := range slots {
		if slot != 0 {
			if !opts.matched {
				w.markPortableTool(len(w.items), true)
			}
			batch.addResultSlot(w, calls[slot-1])
		}
	}
	return nil
}

func orderedManifest(calls []domain.PendingToolCall, modelCount int) ([]domain.PendingToolCall, error) {
	slotCalls, err := placeCallSlots(calls, modelCount)
	if err != nil {
		return nil, err
	}
	ordered := make([]domain.PendingToolCall, 0, len(calls))
	for _, slot := range slotCalls {
		if slot != 0 {
			ordered = append(ordered, calls[slot-1])
		}
	}
	return ordered, nil
}

// Zero denotes the next model record. Positive slots are one-based indices into calls.
func placeCallSlots(calls []domain.PendingToolCall, modelCount int) ([]int, error) {
	if modelCount < 0 {
		return nil, fmt.Errorf("negative model record count %d", modelCount)
	}
	if err := (domain.PendingToolsSnapshotPayload{Calls: calls}).Validate(); err != nil {
		return nil, err
	}
	total := modelCount + len(calls)
	if total < modelCount {
		return nil, errors.New("batch slot count overflow")
	}
	slots := make([]int, total)
	for i := range calls {
		if calls[i].OutputIndex == nil {
			continue
		}
		idx := *calls[i].OutputIndex
		if idx >= total {
			return nil, fmt.Errorf("pending tool call %q output_index %d out of range [0, %d)", calls[i].CallID, idx, total)
		}
		slots[idx] = i + 1
	}
	modelsLeft, unplacedIdx := modelCount, 0
	for i := range slots {
		if slots[i] != 0 {
			continue
		}
		if modelsLeft > 0 {
			modelsLeft--
			continue
		}
		for calls[unplacedIdx].OutputIndex != nil {
			unplacedIdx++
		}
		slots[i] = unplacedIdx + 1
		unplacedIdx++
	}
	return slots, nil
}

func (b *toolBatch) addResultSlot(w *replayWindow, call domain.PendingToolCall) {
	b.open[call.InstanceID] = toolSlot{index: len(w.items), call: call}
	w.items = append(w.items, llm.ToolResultItem{
		CallID: call.CallID, Name: call.Name, IsError: true, Output: "Tool execution cancelled.",
	})
}

func toolResultItem(p domain.CompletedToolPayload) (llm.ToolResultItem, error) {
	c, r := p.Call, p.Result
	result := llm.ToolResultItem{CallID: c.CallID, Name: c.Name, IsError: r.IsError}
	if len(r.Parts) != 0 {
		var err error
		result.Parts, err = appendParts(nil, r.Parts)
		return result, err
	}
	if r.Output.Kind() == '"' {
		if err := json.Unmarshal(r.Output, &result.Output); err != nil {
			return llm.ToolResultItem{}, err
		}
	} else {
		result.Output = string(r.Output)
	}
	return result, nil
}

func toolCallItem(c domain.ToolCall, matched bool) llm.InputItem {
	v := llm.ToolCallItem{
		CallID: c.CallID, Name: c.Name, Arguments: c.Arguments, ID: c.ItemID, Signature: c.Signature,
	}
	if !matched {
		return toolCallMessage(v)
	}
	return v
}

func (w *replayWindow) markPortableTool(index int, result bool) {
	if w.portableTools == nil {
		w.portableTools = make(map[int]bool)
	}
	w.portableTools[index] = result
}

// Render after all result slots have been filled, including cancellations.
// The text header shifts the source media one part to the right.
func (w *replayWindow) renderToolResults(media *mediaKeys) error {
	for i, isResult := range w.portableTools {
		if _, rendered := w.items[i].(llm.MessageItem); !isResult || rendered {
			continue
		}
		result, ok := w.items[i].(llm.ToolResultItem)
		if !ok {
			return fmt.Errorf("expected a tool result at replay position %d, got %T", i, w.items[i])
		}
		w.items[i] = toolResultMessage(result)
		if media == nil || len(media.byIndex[i]) == 0 {
			continue
		}
		keys := media.byIndex[i]
		shifted := make(map[int]string, len(keys))
		for part, key := range keys {
			shifted[part+1] = key
		}
		media.byIndex[i] = shifted
	}
	return nil
}

func isRemainingSnapshot(calls []domain.PendingToolCall, open map[string]toolSlot) bool {
	if len(calls) == 0 || len(open) == 0 {
		return false
	}
	for _, c := range calls {
		slot, ok := open[c.InstanceID]
		if !ok || !slot.call.SameInvocation(c) {
			return false
		}
	}
	return true
}

func rejectsIncremental(payload domain.CommitPayload) bool {
	return payload.CommitType() == domain.CommitTypeCompactionPoint ||
		domain.IsModelOutput(payload) ||
		payload.CommitType() == domain.CommitTypeContinuation
}

func (s *step) isContinuationManifest(r domain.CommitRecord) bool {
	return s.Continuation.CommitIndex > 0 &&
		r.CommitIndex == s.Continuation.CommitIndex &&
		posBefore(r.Pos(), s.Continuation.Pos())
}

func posBefore(a, b public.CommitPos) bool {
	return a.CommitIndex < b.CommitIndex || (a.CommitIndex == b.CommitIndex && a.PartIndex < b.PartIndex)
}
