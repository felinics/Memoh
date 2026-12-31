package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type trimPlan struct {
	point       domain.CompactionHandoffPayload
	hasBusiness bool
	fresh       bool
	selection   trimSelectionPlan
}

// Local compaction is strictly closed over [checkpoint, head]. Older commits
// are never scanned for optional history or missing-work recovery.
type trimWindow struct {
	checkpoint     domain.CommitRecord
	closed, active []domain.CommitRecord
	through        public.CommitPos
	consumed       bool
}

type trimPage func(upper int64, limit int32, kinds []domain.CommitType) ([]domain.CommitRecord, error)

func (s *step) planTrim(ctx context.Context, records []domain.CommitRecord) (trimPlan, error) {
	w, err := splitTrimWindow(records)
	if err != nil {
		return trimPlan{}, invalidWork(err)
	}
	if err = w.recoverWork(); err != nil {
		return trimPlan{}, err
	}
	candidate := *s
	candidate.portableThrough = max(s.portableThrough, rejectedPrefix(records))
	if w.through.CommitIndex == 0 {
		if err = s.loadPredecessor(ctx, records, &w); err != nil {
			return trimPlan{}, err
		}
	}
	limit, bounded, err := candidate.inputLimit()
	if err != nil {
		return trimPlan{}, err
	}
	plan, err := candidate.encodeTrim(w, limit, bounded)
	if err != nil {
		return trimPlan{}, invalidWork(err)
	}
	return plan, nil
}

func (s *step) loadPredecessor(ctx context.Context, records []domain.CommitRecord, w *trimWindow) error {
	var before public.CommitPos
	if len(w.active) > 0 {
		before = w.active[0].Pos()
	}
	minCommit := w.checkpoint.CommitIndex
	if s.Owner != nil && s.Owner.Tx != nil {
		return db.WithinTenantReadOpts(ctx, s.Owner.Tx, s.Session.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, reader db.Reader) error {
			if fenceErr := s.Owner.Store.VerifyRevertClock(ctx, reader, s.Session.TenantID, s.Session.ID, s.Session.RevertClock); fenceErr != nil {
				return fenceErr
			}
			after := max(0, minCommit-1)
			var err error
			w.through, err = physicalPredecessor(s.Session.HeadCommitIndex, before, minCommit, func(upper int64, limit int32, kinds []domain.CommitType) ([]domain.CommitRecord, error) {
				return s.Owner.Store.ListCommitsRange(ctx, reader, store.ListCommitsRangeParams{
					TenantID: s.Session.TenantID, SessionID: s.Session.ID, GroupLimit: limit, FromEnd: true,
					Range: store.CommitRange{AfterCommitIndex: after, UpToCommitIndex: &upper, CommitTypes: kinds},
				})
			})
			return err
		})
	}
	var err error
	w.through, err = physicalPredecessor(s.Session.HeadCommitIndex, before, minCommit, func(upper int64, _ int32, _ []domain.CommitType) ([]domain.CommitRecord, error) {
		for i, r := range slices.Backward(records) {
			if r.CommitIndex < minCommit {
				return nil, nil
			}
			if r.CommitIndex <= upper {
				return records[:i+1], nil
			}
		}
		return nil, nil
	})
	return err
}

func invalidWork(err error) error {
	return apperr.Wrap(err, apperr.KindPrecondition, public.CodeInvalidInput, "cannot preserve the active input")
}

func splitTrimWindow(records []domain.CommitRecord) (trimWindow, error) {
	var w trimWindow
	for i, r := range slices.Backward(records) {
		if r.Payload.CommitType() == domain.CommitTypeCompactionPoint {
			w.checkpoint = r
			if _, unknown := w.checkpoint.Payload.(domain.RawPayload); unknown {
				return w, errors.New("cannot trim an unknown checkpoint")
			}
			records = records[i+1:]
			break
		}
	}
	cut, consumed, err := workCut(records, w.checkpoint.CommitIndex)
	w.closed, w.active, w.consumed = records[:cut], records[cut:], consumed
	return w, err
}

// Track the exclusive consumed prefix in record space, before attempting any
// native conversion. A generation consumes the previous exchange, but not its
// own calls or results. A trailing commentary is still needed on resume.
func workCut(rows []domain.CommitRecord, checkpoint int64) (int, bool, error) {
	cut, consumed := len(rows), false
	open := make(map[string]toolSlot)
	for start := 0; start < len(rows); {
		group := commitGroup(rows[start:])
		fg := splitFullGroup(group, open)
		if err := fg.verifyExchange(group, open); err != nil {
			return 0, false, err
		}
		next, advanced := fg.workStart(group, checkpoint)
		if advanced {
			cut, consumed = len(rows), true
		}
		if next >= 0 {
			cut = min(cut, start+next)
		}
		start += len(group)
	}
	if len(open) != 0 {
		return cut, consumed, errors.New("cannot retain incomplete tool exchange")
	}
	return cut, consumed, nil
}

func (g *fullGroup) workStart(rows []domain.CommitRecord, checkpoint int64) (int, bool) {
	start, cut := -1, -1
	batch := len(g.batch.calls) > 0
	protect := batch || g.trailingCommentary()
	advanced := false
	for i, r := range rows {
		kind := r.Payload.CommitType()
		switch {
		case domain.IsModelOutput(r.Payload) || batch && r.Pos() == g.batch.rec.Pos():
			if start < 0 {
				start = i
			}
			advanced, cut = true, -1
			if protect {
				cut = start
			}
		case kind == domain.CommitTypeCompletedSuccess && r.CommitIndex != checkpoint && !protect:
			advanced, cut = true, -1
		case kind.IsIndexEventSteer() || kind.IsWorkEvent() || kind == domain.CommitTypeWorkCompletedTool:
			if cut < 0 {
				cut = i
			}
		}
	}
	return cut, advanced
}

func (g *fullGroup) trailingCommentary() bool {
	if g.hasFormalDone {
		return false
	}
	commentary := false
	for _, r := range g.modelRecs {
		switch r.Payload.(type) {
		case domain.AssistantFinalPayload:
			return false
		case domain.AssistantCommentaryPayload:
			commentary = true
		}
	}
	return commentary
}

func (g *fullGroup) verifyExchange(rows []domain.CommitRecord, open map[string]toolSlot) error {
	if len(g.batch.calls) > 0 {
		if len(open) > 0 {
			return errors.New("unresolved calls before tool generation")
		}
		if _, err := placeCallSlots(g.batch.calls, len(g.modelRecs)); err != nil {
			return err
		}
		for _, c := range g.batch.calls {
			open[c.InstanceID] = toolSlot{call: c}
		}
	}
	matched := len(open) > 0
	for _, r := range rows {
		switch p := r.Payload.(type) {
		case domain.CompletedToolPayload:
			if !matched {
				continue
			}
			slot, ok := open[p.Call.InstanceID]
			if !ok || !domain.ToolCallMatchesPending(p.Call, slot.call) {
				return errors.New("tool result does not match its generation")
			}
			delete(open, p.Call.InstanceID)
		case domain.PendingToolsSnapshotPayload:
			if r.Pos() == g.batch.rec.Pos() || len(p.Calls) == 0 && len(open) == 0 {
				continue
			}
			if err := checkSnapshot(open, r, p, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *trimWindow) prependWork(work []domain.CommitRecord) {
	w.active = slices.Concat(work, w.closed, w.active)
	w.closed = nil
}

// A filtered business page cannot establish the last physical part, including
// after a retention retry that read only non-steering events.
func physicalPredecessor(head int64, before public.CommitPos, minCommit int64, read trimPage) (public.CommitPos, error) {
	upper := head
	if before.CommitIndex > 0 {
		upper = before.CommitIndex
		if before.PartIndex == 0 {
			upper--
		}
	}
	for upper > 0 && upper >= minCommit {
		rows, err := read(upper, 1, nil)
		if err != nil || len(rows) == 0 {
			return public.CommitPos{}, err
		}
		for _, r := range slices.Backward(rows) {
			if r.CommitIndex < minCommit {
				return public.CommitPos{}, nil
			}
			if before.CommitIndex == 0 || before.After(r.Pos()) {
				return r.Pos(), nil
			}
		}
		upper = rows[0].CommitIndex - 1
	}
	return public.CommitPos{}, nil
}

func (w *trimWindow) recoverWork() error {
	if w.checkpoint.Payload == nil {
		return nil
	}
	if p, ok := w.checkpoint.Payload.(domain.CompactionHandoffPayload); ok && p.Prefix != nil {
		if w.consumed {
			return nil
		}
		return w.inheritWork(p)
	}
	return w.inheritLegacyWork()
}

// Legacy checkpoints close inside the current window: carry forward only the
// unconsumed suffix embedded in the checkpoint without scanning older history.
func (w *trimWindow) inheritLegacyWork() error {
	payload := w.checkpoint.Payload
	values := checkpointRetained(payload)
	suffix := checkpointSuffix(payload)
	first := len(values) - suffix.Span()
	if first < 0 {
		return invalidWork(errors.New("invalid checkpoint suffix"))
	}
	if w.consumed || suffix.Span() == 0 {
		return nil
	}
	if p, ok := payload.(domain.CompactionHandoffPayload); ok && p.ThroughCommitIndex > 0 {
		w.through = public.CommitPos{CommitIndex: p.ThroughCommitIndex, PartIndex: p.ThroughPartIndex}
	} else {
		w.through = w.checkpoint.Pos()
	}
	shifted, err := shiftPendingSuffix(suffix, values, first)
	if err != nil {
		return invalidWork(err)
	}
	wrapped := domain.CompactionHandoffPayload{
		ThroughCommitIndex: w.through.CommitIndex,
		ThroughPartIndex:   w.through.PartIndex,
		RetainedItems:      slices.Clone(values[first:]),
		PendingSuffix:      shifted,
	}
	return w.inheritWork(wrapped)
}

func shiftPendingSuffix(suffix domain.PendingSuffix, values []jsontext.Value, first int) (domain.PendingSuffix, error) {
	out := domain.PendingSuffix{
		PendingItems:    suffix.PendingItems,
		ProgressOffsets: slices.Clone(suffix.ProgressOffsets),
	}
	boundary, err := expandLegacyBoundary(suffix, values, first)
	if err != nil || boundary == nil {
		return out, err
	}
	b := &domain.ReplayBoundary{Failed: boundary.Failed}
	for _, q := range boundary.Questions {
		if q >= first && q < len(values) {
			b.Questions = append(b.Questions, q-first)
		}
	}
	if len(b.Questions) == 0 {
		b.Failed = false
	}
	out.ReplayBoundary = b
	return out, nil
}

// The predecessor of a self-contained suffix can predate its wrapper. Never
// search past this checkpoint for an already consumed request.
func (w *trimWindow) inheritWork(p domain.CompactionHandoffPayload) error {
	if err := p.Validate(); err != nil {
		return invalidWork(err)
	}
	if len(p.RetainedItems) > 0 {
		w.through = public.CommitPos{CommitIndex: p.ThroughCommitIndex, PartIndex: p.ThroughPartIndex}
		if p.Prefix != nil {
			p.Prefix = &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}}
		}
		r := w.checkpoint
		r.Payload = p
		w.prependWork([]domain.CommitRecord{r})
	}
	return nil
}

func checkpointSuffix(payload domain.CommitPayload) domain.PendingSuffix {
	switch p := payload.(type) {
	case domain.CompactionHandoffPayload:
		return p.PendingSuffix
	case domain.CompactionSummaryPayload:
		return p.PendingSuffix
	case domain.CompactionSwitchRepairPayload:
		return p.PendingSuffix
	case domain.CompactionSwitchPrunePayload:
		return p.PendingSuffix
	default:
		return domain.PendingSuffix{}
	}
}

func (w *trimWindow) candidates() ([]domain.TrimHistoryItem, []domain.TrimHistoryItem, error) {
	old, fresh, err := w.checkpointCandidates()
	if err != nil {
		return nil, nil, err
	}
	for _, r := range w.closed {
		if leaf, ok := trimRecord(r); ok {
			fresh = append(fresh, leaf)
		}
	}
	return old, fresh, nil
}

func (w *trimWindow) checkpointCandidates() ([]domain.TrimHistoryItem, []domain.TrimHistoryItem, error) {
	var fresh []domain.TrimHistoryItem
	payload := w.checkpoint.Payload
	p, _ := payload.(domain.CompactionHandoffPayload)
	old, err := inheritedHistory(payload)
	if err != nil {
		return nil, nil, err
	}
	values := checkpointRetained(payload)
	suffix := checkpointSuffix(payload)
	first := len(values) - suffix.Span()
	if first < 0 {
		return nil, nil, errors.New("invalid checkpoint suffix")
	}
	repair, _ := payload.(domain.CompactionSwitchRepairPayload)
	var previous *domain.ReplaySourcePos
	for i, raw := range values {
		if w.skipRetained(i, first, p.Prefix != nil, repair.HasSummary) {
			continue
		}
		item, err := domain.DecodeRetained(raw)
		if err != nil {
			return nil, nil, err
		}
		if w.skipSource(item.SourcePos, previous) {
			continue
		}
		previous = item.SourcePos
		_, progress := slices.BinarySearch(suffix.ProgressOffsets, i-first)
		leaf, ok := trimClosed(item, progress)
		if ok {
			if p.Prefix != nil {
				fresh = append(fresh, leaf)
			} else {
				old = append(old, leaf)
			}
		}
	}
	return old, fresh, nil
}

func inheritedHistory(payload domain.CommitPayload) ([]domain.TrimHistoryItem, error) {
	var text string
	switch p := payload.(type) {
	case domain.CompactionHandoffPayload:
		if p.Prefix != nil {
			return slices.Clone(p.Prefix.Items), nil
		}
	case domain.CompactionSummaryPayload:
		text = p.Summary
	case domain.CompactionSwitchRepairPayload:
		if p.HasSummary && len(p.Items) > 0 {
			item, err := domain.DecodeRetainedItem(p.Items[0])
			if err != nil {
				return nil, err
			}
			if msg, ok := item.(llm.MessageItem); ok && len(msg.Parts) == 0 {
				text = msg.Text
			}
		}
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	return []domain.TrimHistoryItem{{Kind: domain.TrimHistoryLegacy, Text: text}}, nil
}

func (w *trimWindow) skipSource(src, previous *domain.ReplaySourcePos) bool {
	if src == nil {
		return false
	}
	// A collapsed call and its result project to two slots of one commit
	// part. Only one public title can survive when the exchange closes.
	return previous != nil && src.Kind == string(domain.CommitTypeWorkCompletedTool) && previous.CommitIndex == src.CommitIndex && previous.PartIndex == src.PartIndex
}

func (w *trimWindow) skipRetained(i, first int, handoff, summary bool) bool {
	return !w.consumed && (handoff || i >= first) || i == 0 && summary
}

func (s *step) encodeTrim(w trimWindow, inputLimit int64, bounded bool) (trimPlan, error) {
	old, fresh, err := w.candidates()
	if err != nil {
		return trimPlan{}, err
	}
	budget, freshShare := trimBudgetsForInputBudget(inputLimit, bounded)
	sel := selectTrimPlanWithBudget(old, fresh, budget, freshShare)
	plan := trimPlan{hasBusiness: len(old)+len(fresh) > 0, fresh: len(fresh) > 0, selection: sel}
	p := &plan.point
	p.ThroughCommitIndex, p.ThroughPartIndex = w.through.CommitIndex, w.through.PartIndex
	p.Prefix = &domain.TrimCompactionPrefix{Items: sel.buildPrefix()}
	var media mediaKeys
	window, err := s.assemble(replayInput{records: w.active}, true, &media)
	if err != nil {
		return trimPlan{}, err
	}
	media.portableTools = window.portableTools
	start := window.compacted
	p.PendingSuffix = window.trimBoundary(s.State)
	items := window.items[start:]
	for _, q := range p.ReplayBoundary.Questions {
		if msg, ok := items[q].(llm.MessageItem); ok {
			msg.ID, msg.Signature, msg.Phase = "", "", ""
			items[q] = msg
		}
	}
	p.RetainedItems, err = media.encodeRetained(items, start)
	if err != nil {
		return trimPlan{}, err
	}
	if p.ThroughCommitIndex > 0 {
		err = p.Validate()
	}
	return plan, err
}

func (window *replayWindow) trimBoundary(state domain.AgentState) domain.PendingSuffix {
	start := window.compacted
	p := domain.PendingSuffix{PendingItems: window.pending()}
	for _, i := range window.progress {
		p.ProgressOffsets = append(p.ProgressOffsets, i-window.processed)
	}
	b := &domain.ReplayBoundary{}
	for _, i := range window.questions {
		if i >= window.processed {
			b.Questions = append(b.Questions, i-start)
		}
	}
	for _, i := range window.nativeFinals {
		if i >= start && i < window.processed {
			if item, ok := window.items[i].(llm.UnknownItem); ok && item.Protocol == llm.ProtocolGeminiInteractions {
				b.NativeFinals = append(b.NativeFinals, i-start)
			}
		}
	}
	parked := window.afterFailure || state.Stage == domain.StateStageCompletedFailure
	b.Failed = len(b.Questions) > 0 && parked && state.Stage != domain.StateStageResuming
	p.ReplayBoundary = b
	return p
}
