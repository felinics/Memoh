package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/simulation"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	previewFlushInterval = 25 * time.Millisecond
	previewFlushBytes    = 1024
	maxPreviewChunkBytes = 64 * 1024
)

const (
	previewNone previewKind = iota
	previewText
	previewReasoning
)

type recordedStateSource interface {
	ConsumeRecordedState() (int64, domain.AgentState, bool)
}

type cacheInvalidator interface {
	InvalidateCache()
}

type batchToolCompleter interface {
	CompleteToolCalls(ctx context.Context, settlements []store.PendingToolSettlement) (int64, error)
}

type previewKind uint8

type previewKey struct {
	head        int64
	outputIndex int
}

type previewCoalescer struct {
	requestIndex          int32
	emit                  func(context.Context, ...op.Event) error
	emittedFirstText      bool
	emittedFirstReasoning bool
	seenNonSpaceReasoning map[previewKey]bool
	kind                  previewKind
	buf                   strings.Builder
	head                  int64
	outputIndex           int
	since                 time.Time
}

func (t *turn) drive(ctx context.Context, machine domain.AgentStateMachine) error {
	for ctx.Err() == nil {
		state, err := t.nextState(ctx, machine)
		if err != nil {
			return handoff{err}
		}
		if controls := t.controls(); len(controls.Pending) != 0 {
			t.completedSuccessAt = 0
			if inv, ok := machine.(cacheInvalidator); ok {
				inv.InvalidateCache()
			}
			if err = t.consume(ctx, controls.Pending[0], state); err != nil {
				return err
			}
			continue
		}
		if turncontrol.Completed(state) {
			return nil
		}
		t.completedSuccessAt = 0
		if err = t.step(ctx, machine, state); err != nil {
			return err
		}
		if t.closedInStep {
			return nil
		}
		if err = t.turns.Notify(ctx, t.lease); err != nil {
			return handoff{err}
		}
	}
	return ctx.Err()
}

func (t *turn) nextState(ctx context.Context, machine domain.AgentStateMachine) (domain.AgentState, error) {
	if t.knownState != nil {
		state := *t.knownState
		t.knownState = nil
		return state.AtSafePoint(), nil
	}
	if src, ok := machine.(recordedStateSource); ok {
		if idx, cached, has := src.ConsumeRecordedState(); has {
			safe := cached.AtSafePoint()
			if safe.Stage == domain.StateStageCompletedSuccess && idx > 0 {
				t.completedSuccessAt = idx
			}
			return safe, nil
		}
	}
	state, err := machine.State(ctx)
	if err != nil {
		return domain.AgentState{}, err
	}
	return state.AtSafePoint(), nil
}

func (t *turn) step(ctx context.Context, machine domain.AgentStateMachine, state domain.AgentState) error {
	const maxRequests, maxCalls = 8, 32
	switch {
	case state.CanRequestLLM():
		if t.requests >= maxRequests {
			return apperr.New(apperr.KindResourceExhausted, public.CodeRequestLimit, "model request limit reached for this turn")
		}
		if err := t.turns.SetPhase(ctx, t.lease, "streaming"); err != nil {
			return err
		}
		t.requests++
		return streamReplyBatch(ctx, machine, t.requests, t.emitBatch)
	case state.Stage == domain.StateStageToolPending || state.Stage == domain.StateStageAwaitPending:
		if t.calls >= maxCalls {
			return apperr.New(apperr.KindResourceExhausted, public.CodeToolLimit, "tool call limit reached for this turn")
		}
		if err := t.turns.SetPhase(ctx, t.lease, "executing"); err != nil {
			return err
		}
		return t.settleTools(ctx, machine, state, maxCalls-t.calls)
	default:
		return fmt.Errorf("chat: cannot advance turn from %q", state.Stage)
	}
}

func (p *previewCoalescer) buildEvent(kind previewKind, head int64, outputIndex int, text string) op.Event {
	if kind == previewReasoning {
		return op.Event{RequestIndex: p.requestIndex, Content: op.ReasoningDelta{
			RequestBaseCommitIndex: head, OutputIndex: outputIndex, Text: text,
		}}
	}
	return op.Event{RequestIndex: p.requestIndex, Content: op.TextDelta{
		RequestBaseCommitIndex: head, OutputIndex: outputIndex, Text: text,
	}}
}

func (p *previewCoalescer) shouldEmitReasoning(head int64, outputIndex int, text string) bool {
	key := previewKey{head: head, outputIndex: outputIndex}
	if p.seenNonSpaceReasoning[key] {
		return true
	}
	if strings.TrimSpace(text) == "" {
		return false
	}
	if p.seenNonSpaceReasoning == nil {
		p.seenNonSpaceReasoning = make(map[previewKey]bool)
	}
	p.seenNonSpaceReasoning[key] = true
	return true
}

func (p *previewCoalescer) take() (op.Event, bool) {
	if p.buf.Len() == 0 {
		return op.Event{}, false
	}
	kind := p.kind
	text := p.buf.String()
	p.buf.Reset()
	p.kind = previewNone
	return p.buildEvent(kind, p.head, p.outputIndex, text), true
}

func (p *previewCoalescer) flush(ctx context.Context) error {
	ev, ok := p.take()
	if !ok {
		return nil
	}
	return p.emit(ctx, ev)
}

func nextPreviewChunk(s string) string {
	if len(s) <= maxPreviewChunkBytes {
		return s
	}
	n := maxPreviewChunkBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	if n == 0 {
		_, n = utf8.DecodeRuneInString(s)
	}
	return s[:n]
}

func (p *previewCoalescer) push(ctx context.Context, kind previewKind, head int64, outputIndex int, text string) error {
	if kind == previewReasoning && !p.shouldEmitReasoning(head, outputIndex, text) {
		return nil
	}
	for text != "" {
		chunk := nextPreviewChunk(text)
		text = text[len(chunk):]
		if err := p.pushChunk(ctx, kind, head, outputIndex, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (p *previewCoalescer) pushChunk(ctx context.Context, kind previewKind, head int64, outputIndex int, chunk string) error {
	emitted := &p.emittedFirstText
	if kind == previewReasoning {
		emitted = &p.emittedFirstReasoning
	}
	// Flush the very first chunk of each kind immediately so TTFT never waits on the coalescing window.
	if !*emitted {
		*emitted = true
		first := p.buildEvent(kind, head, outputIndex, chunk)
		if tail, ok := p.take(); ok {
			return p.emit(ctx, tail, first)
		}
		return p.emit(ctx, first)
	}
	if p.buf.Len() > 0 && (p.kind != kind || p.head != head || p.outputIndex != outputIndex || p.buf.Len()+len(chunk) > maxPreviewChunkBytes) {
		if err := p.flush(ctx); err != nil {
			return err
		}
	}
	if p.buf.Len() == 0 {
		p.kind = kind
		p.head = head
		p.outputIndex = outputIndex
		p.since = time.Now()
	}
	p.buf.WriteString(chunk)
	if p.buf.Len() >= previewFlushBytes || time.Since(p.since) >= previewFlushInterval {
		return p.flush(ctx)
	}
	return nil
}

func streamReply(ctx context.Context, machine domain.AgentStateMachine, requestIndex int32, emit func(context.Context, op.Event) error) error {
	return streamReplyBatch(ctx, machine, requestIndex, func(ctx context.Context, events ...op.Event) error {
		for _, ev := range events {
			if err := emit(ctx, ev); err != nil {
				return err
			}
		}
		return nil
	})
}

func streamReplyBatch(ctx context.Context, machine domain.AgentStateMachine, requestIndex int32, emit func(context.Context, ...op.Event) error) error {
	coalescer := previewCoalescer{requestIndex: requestIndex, emit: emit}
	index, err := machine.RequestLLM(ctx, func(head int64, event llm.StreamEvent) error {
		switch delta := event.(type) {
		case llm.TextDeltaEvent:
			if delta.Text != "" {
				return coalescer.push(ctx, previewText, head, delta.OutputIndex, delta.Text)
			}
		case llm.ReasoningDeltaEvent:
			if delta.Text != "" {
				return coalescer.push(ctx, previewReasoning, head, delta.OutputIndex, delta.Text)
			}
		}
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			_ = coalescer.flush(ctx)
		}
		return err
	}
	committed := op.Event{RequestIndex: requestIndex, CommitIndex: index, Content: op.RequestCommitted{}}
	if tail, ok := coalescer.take(); ok {
		return emit(ctx, tail, committed)
	}
	return emit(ctx, committed)
}

func (t *turn) settleTools(ctx context.Context, machine domain.AgentStateMachine, state domain.AgentState, budget int64) error {
	if len(state.PendingCalls) == 0 {
		return errors.New("chat: pending state without tool calls")
	}
	batcher, canBatch := machine.(batchToolCompleter)
	if state.Stage == domain.StateStageToolPending && canBatch {
		batch := collectOrdinaryPendingTools(state.PendingCalls, budget)
		if len(batch) > 1 {
			return t.settleToolBatch(ctx, batcher, batch)
		}
	}
	t.calls++
	return t.settleNextTool(ctx, machine, state.PendingCalls)
}

func collectOrdinaryPendingTools(pending []domain.PendingToolCall, budget int64) []domain.PendingToolCall {
	batch := make([]domain.PendingToolCall, 0, len(pending))
	for _, call := range pending {
		if call.IsAwaitCall() {
			continue
		}
		if int64(len(batch)) >= budget {
			break
		}
		batch = append(batch, call)
	}
	return batch
}

func (t *turn) settleToolBatch(ctx context.Context, batcher batchToolCompleter, calls []domain.PendingToolCall) error {
	startEvents := make([]op.Event, len(calls))
	for i, call := range calls {
		startEvents[i] = op.Event{RequestIndex: t.requests, Content: turnview.VisibleCall(call)}
	}
	if err := t.emitBatch(ctx, startEvents...); err != nil {
		return err
	}
	settlements := make([]store.PendingToolSettlement, len(calls))
	for i, call := range calls {
		settlements[i] = store.PendingToolSettlement{
			ExpectedCall: call,
			Result:       t.executePendingTool(call),
		}
	}
	index, err := batcher.CompleteToolCalls(ctx, settlements)
	if err != nil {
		return err
	}
	t.calls += int64(len(calls))
	resultEvents := make([]op.Event, len(calls))
	for i, st := range settlements {
		visible := turnview.VisibleCall(st.ExpectedCall)
		visible.ResultJSON, visible.IsError = string(st.Result.Output), st.Result.IsError
		resultEvents[i] = op.Event{RequestIndex: t.requests, CommitIndex: index, Content: visible}
	}
	return t.emitBatch(ctx, resultEvents...)
}

func (t *turn) executePendingTool(call domain.PendingToolCall) domain.ToolResult {
	if call.HasImmediateOutcome() {
		return domain.ToolResult{Output: call.ImmediateOutcome}
	}
	return simulation.Execute(t.session.ID, call)
}

func (t *turn) settleNextTool(ctx context.Context, machine domain.AgentStateMachine, pending []domain.PendingToolCall) error {
	if len(pending) == 0 {
		return errors.New("chat: pending state without tool calls")
	}
	// Each settlement replaces the pending snapshot. Read it again for siblings.
	call := pending[0]
	if !call.IsAwaitCall() {
		if err := t.emitBatch(ctx, op.Event{RequestIndex: t.requests, Content: turnview.VisibleCall(call)}); err != nil {
			return err
		}
	}
	result := t.executePendingTool(call)
	index, err := machine.CompleteToolCall(ctx, call, result)
	if err != nil {
		return err
	}
	visible := turnview.VisibleCall(call)
	visible.ResultJSON, visible.IsError = string(result.Output), result.IsError
	return t.emitBatch(ctx, op.Event{RequestIndex: t.requests, CommitIndex: index, Content: visible})
}

func (t *turn) emitBatch(ctx context.Context, events ...op.Event) error {
	if len(events) == 0 {
		return nil
	}
	payloads := make([]string, len(events))
	for i, event := range events {
		payload, err := turnview.EncodeFrame(event)
		if err != nil {
			return err
		}
		payloads[i] = string(payload)
	}
	return t.turns.AppendBatch(ctx, t.lease, t.messageID, payloads...)
}
