package llmprovider

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

type toolSlot struct {
	index int
	call  domain.PendingToolCall
	group int64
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
}

func (s *step) applyGroup(w *replayWindow, batch *toolBatch, group []domain.CommitRecord, compacting bool, media *mediaKeys) (bool, error) {
	opts := recordOpts{incremental: w.continuationID != "", compacting: compacting}
	if opts.incremental {
		var fg fullGroup
		for _, r := range group {
			kind := r.Payload.CommitType()
			if kind == domain.CommitTypeCompactionPoint || kind == domain.CommitTypeContinuation {
				return false, errFullReplay
			}
			switch r.Payload.(type) {
			case domain.CompletedSuccessPayload, domain.CompletedFailurePayload:
				fg.hasFormalDone = true
			case domain.ProviderRequestLogPayload:
				fg.hasLog = true
			}
		}
		if fg.isEmptyResponse() {
			return false, errFullReplay
		}
		return false, s.applyRecords(w, batch, group, opts, media)
	}
	fg := splitFullGroup(group, batch.open)
	opts.matched = s.matchesGroup(group)
	if len(fg.batch.calls) != 0 {
		return opts.matched, s.applyBatchGroup(w, batch, group[0].CommitIndex, &fg, opts, media)
	}
	opts.hasCompaction = fg.hasCompaction
	opts.emptyResponse = fg.isEmptyResponse()
	return opts.matched, s.applyRecords(w, batch, group, opts, media)
}

func splitFullGroup(group []domain.CommitRecord, open map[string]toolSlot) fullGroup {
	var fg fullGroup
	for _, r := range group {
		if r.Payload.CommitType() == domain.CommitTypeCompactionPoint {
			fg.hasCompaction = true
		}
		switch p := r.Payload.(type) {
		case domain.PendingToolsSnapshotPayload:
			if len(p.Calls) != 0 && len(fg.batch.calls) == 0 && !isRemainingSnapshot(p.Calls, open) {
				fg.batch = batchManifest{rec: r, calls: p.Calls}
				continue
			}
		case domain.CompletedSuccessPayload:
			fg.hasFormalDone = true
		case domain.ProviderRequestLogPayload:
			fg.hasLog = true
		}
		fg.addRecord(r)
	}
	return fg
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
	if err := s.openFullBatch(w, batch, fg.modelRecs, fg.batch, opts, media); err != nil {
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
	if hasCompaction {
		return
	}
	_, w.afterFailure = r.Payload.(domain.CompletedFailurePayload)
	if !w.afterFailure {
		w.questions = nil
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
	if err := s.appendSourcedRecord(w, r, opts, media); err != nil {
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
	// Later snapshots must preserve the dispatch, not just the unbound model call.
	for _, call := range p.Calls {
		slot := open[call.InstanceID]
		slot.call = call
		open[call.InstanceID] = slot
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
			w.markPortableTool(len(w.items), false)
			w.markPortableTool(len(w.items)+1, true)
		}
		w.items = append(w.items, item, result)
		slot.index = len(w.items) - 1
		slot.group = r.CommitIndex
		media.trackSource(slot.index-1, r, 0, slot.group, call)
	}
	media.trackSource(slot.index, r, 1, slot.group, call)
	return media.bindItem(r.Pos(), 0, slot.index, result, messageMediaKeys(p), nil)
}

func (s *step) appendSourcedRecord(w *replayWindow, r domain.CommitRecord, opts recordOpts, media *mediaKeys) error {
	start := len(w.items)
	if err := s.appendRecord(w, r, opts, media); err != nil {
		return err
	}
	if r.Payload.CommitType() != domain.CommitTypeCompactionPoint {
		for i := start; i < len(w.items); i++ {
			media.trackSource(i, r, i-start, r.CommitIndex, domain.ToolCall{})
		}
	}
	return nil
}

func (m *mediaKeys) trackSource(index int, r domain.CommitRecord, slot int, group int64, call domain.ToolCall) {
	if m == nil || m.sources == nil {
		return
	}
	src := &domain.ReplaySourcePos{
		CommitIndex: r.CommitIndex, PartIndex: r.PartIndex, Slot: slot,
		Kind: r.Payload.PayloadType(), Group: strconv.FormatInt(group, 10), InstanceID: call.InstanceID,
	}
	if domain.IsPublicTrimTool(call.Name) {
		src.ToolName = call.Name
		src.ToolTitle = domain.PublicTrimToolTitle(call.Name, call.Arguments)
	}
	m.sources[index] = src
}

func advanceWindow(w *replayWindow, commitIndex int64) {
	end := len(w.items)
	w.setProcessed(end)
	w.metered = end
	w.responseIndex = commitIndex
}

func (s *step) openFullBatch(w *replayWindow, batch *toolBatch, modelRecs []domain.CommitRecord, manifest batchManifest, opts recordOpts, media *mediaKeys) error {
	calls := manifest.calls
	slots, err := placeCallSlots(calls, len(modelRecs))
	if err != nil {
		return err
	}
	for _, slot := range slots {
		if slot != 0 {
			if !opts.matched {
				w.markPortableTool(len(w.items), false)
			}
			call := calls[slot-1].ToolCall()
			media.trackSource(len(w.items), manifest.rec, slot-1, manifest.rec.CommitIndex, call)
			w.items = append(w.items, toolCallItem(call, opts.matched))
			continue
		}
		if err := s.appendSourcedRecord(w, modelRecs[0], opts, media); err != nil {
			return err
		}
		modelRecs = modelRecs[1:]
	}
	for _, slot := range slots {
		if slot != 0 {
			if !opts.matched {
				w.markPortableTool(len(w.items), true)
			}
			batch.addResultSlot(w, calls[slot-1], manifest.rec.CommitIndex)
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

func (b *toolBatch) addResultSlot(w *replayWindow, call domain.PendingToolCall, group int64) {
	b.open[call.InstanceID] = toolSlot{index: len(w.items), call: call, group: group}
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
		if media == nil {
			continue
		}
		delete(media.origins, i)
		if len(media.byIndex[i]) == 0 {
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
