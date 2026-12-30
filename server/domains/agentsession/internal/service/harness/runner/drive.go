package runner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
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

// streamEmitError wraps transient failures from the customer live stream so
// they trigger lease handoff rather than terminating a durable turn.
type streamEmitError struct{ error }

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

func (e streamEmitError) Unwrap() error { return e.error }

func requiresToolSettlement(in turncontrol.Input) bool {
	sys := in.System
	if sys == nil {
		return in.IsInput()
	}
	return in.IsInput() || sys.ExecutionUpdated != nil || sys.ScheduleDelivery != nil ||
		(sys.SubagentNotification != nil && sys.SubagentNotification.Kind != string(domain.SubagentNotificationKindCreated))
}

// A damaged entry always wins. Otherwise keep FIFO, except that a resume
// immediately after deferred user messages may interrupt ordinary tools.
func nextEligibleControl(state domain.AgentState, controls []store.TurnControl) (int, bool, error) {
	idx, eligible := 0, false
	deferMessages := state.Stage == domain.StateStageToolPending
	for i, c := range controls {
		in, _, err := turncontrol.DecodeTurnControl(c)
		if err != nil {
			return i, true, err
		}
		if deferMessages && requiresToolSettlement(in) {
			continue
		}
		resume := in.System != nil && in.System.RecoveryResume != nil || in.Command != nil && in.Command.Kind == turncontrol.CommandResume
		if i == 0 || deferMessages && resume {
			idx, eligible = i, true
		}
		deferMessages = false
	}
	return idx, eligible, nil
}

func (t *turn) drive(ctx context.Context, machine domain.AgentStateMachine) error {
	for ctx.Err() == nil {
		view := t.controls()
		if view.Cancel != nil {
			t.cancelWork()
			return context.Canceled
		}
		state, err := t.nextState(ctx, machine)
		if err != nil {
			return handoff{err}
		}
		handled, err := t.driveControlOrRecovery(ctx, machine, view, state)
		if err != nil {
			return err
		}
		if handled {
			continue
		}
		// Always check terminal completion before AwaitPending parking so terminal
		// states never enter the wait parking path.
		if turncontrol.Completed(state) {
			return nil
		}
		if state.CanPark(true) && !turncontrol.HasExecutionWait(state) && !isParkableAwaitState(state) {
			return errParked
		}
		t.completedSuccessAt = 0
		if err = t.driveStep(ctx, machine, view, state); err != nil {
			return err
		}
		if t.closedInStep || t.parked {
			return nil
		}
	}
	return ctx.Err()
}

func isParkableAwaitState(state domain.AgentState) bool {
	return state.Stage == domain.StateStageAwaitPending && len(state.PendingCalls) > 0 &&
		!state.HasImmediateOutcome() && !turncontrol.HasExecutionWait(state)
}

func (t *turn) advanceAwaitPending(ctx context.Context, calls []domain.PendingToolCall) error {
	decisions, err := t.resolveAwaits(ctx, calls, nil, -1)
	if errors.Is(err, store.ErrProjectionBehind) {
		// The target may be finishing its preceding turn. Give its owner a
		// chance to commit before spending the one recovery handoff. Never
		// hold a database connection or mask a stop during the retry.
		retry, cancel := context.WithTimeout(ctx, busySnoozeDelay)
		waitErr := t.waitForSteer(retry)
		cancel()
		if errors.Is(waitErr, domain.ErrDispatchYielded) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(waitErr, context.DeadlineExceeded) {
			return waitErr
		}
		decisions, err = t.resolveAwaits(ctx, calls, nil, -1)
	}
	if err != nil {
		return handoff{err}
	}
	if len(decisions) == 0 {
		t.armedWaits = calls
		return errParked
	}
	if err = t.setPhase(ctx, "executing"); err != nil {
		return err
	}
	return t.settleActiveAwaits(ctx, calls, decisions)
}

func (t *turn) driveControlOrRecovery(
	ctx context.Context,
	machine domain.AgentStateMachine,
	view store.TurnSnapshot,
	state domain.AgentState,
) (bool, error) {
	idx, eligible, invalid := nextEligibleControl(state, view.Pending)
	if invalid != nil {
		return true, t.discardInvalid(ctx, view.Pending[idx])
	}
	if !eligible && !t.recovering {
		return false, nil
	}
	if eligible && t.closeChildBeforeMaintenance(view, state, view.Pending[idx]) {
		return false, nil
	}
	// A separate control machine or a recovery resume can change the head.
	t.completedSuccessAt = 0
	if inv, ok := machine.(cacheInvalidator); ok {
		inv.InvalidateCache()
	}
	// Under takeover recovery in ToolPending, settle abandoned ordinary tools first
	// before consuming any customer control so Config/Compact are never rejected by
	// abandoned tools and queued Recovery controls cannot double-resume.
	if eligible && (!t.recovering || state.Stage != domain.StateStageToolPending) {
		return true, t.consume(ctx, machine, view.Pending[idx], state)
	}
	if err := t.runRecoveryStep(ctx, machine, state); err != nil {
		return false, handoff{err}
	}
	t.recovering = false
	return true, nil
}

// Close a child before independent maintenance can move the notification
// source. A root keeps its owner so a concurrent stop can still bind to it.
func (t *turn) closeChildBeforeMaintenance(view store.TurnSnapshot, state domain.AgentState, control store.TurnControl) bool {
	if t.session.ParentSessionID == nil || view.MessageID == "" || !turncontrol.Completed(state) {
		return false
	}
	in, _, err := turncontrol.DecodeTurnControl(control)
	return err == nil && in.Command != nil && !joinsTurn(*in.Command) &&
		(in.Command.Kind == turncontrol.CommandConfig || in.Command.Kind == turncontrol.CommandCompact)
}

func (t *turn) driveStep(
	ctx context.Context,
	machine domain.AgentStateMachine,
	view store.TurnSnapshot,
	state domain.AgentState,
) error {
	// Yield before phase changes or request index allocation.
	if state.CanRequestLLM() && t.turns != nil {
		yielded, syncErr := t.syncBeforeModelStep(ctx, view.Version)
		if syncErr != nil {
			return syncErr
		}
		if yielded {
			return nil
		}
	}
	if stepErr := t.step(ctx, machine, state); stepErr != nil {
		return t.classifyStepError(ctx, stepErr)
	}
	if !t.closedInStep && !t.parked {
		return t.notifyProgress(ctx)
	}
	return nil
}

func (t *turn) classifyStepError(ctx context.Context, stepErr error) error {
	if errors.Is(stepErr, domain.ErrDispatchYielded) {
		if refreshErr := t.refresh(ctx); refreshErr != nil {
			return handoff{refreshErr}
		}
		return nil
	}
	if _, already := errors.AsType[handoff](stepErr); already {
		return stepErr
	}
	if isStepHandoffError(stepErr) {
		return handoff{stepErr}
	}
	return stepErr
}

func isStepHandoffError(err error) bool {
	if errors.Is(err, domain.ErrDispatchCheckFailed) ||
		errors.Is(err, store.ErrTurnLeaseLost) ||
		errors.Is(err, store.ErrTurnConflict) {
		return true
	}
	if _, ok := errors.AsType[streamEmitError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*domain.ConsumerError](err); ok {
		return true
	}
	// Upstream protocol failures stay terminal even when recording the failure hits a store error.
	if _, isProto := errors.AsType[*llm.ProtocolError](err); isProto {
		return false
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		return ae.Code == public.CodeStoreFailed || ae.Code == public.CodeClockConflict
	}
	return false
}

func (t *turn) syncBeforeModelStep(ctx context.Context, expectedVersion int64) (bool, error) {
	st, err := t.turns.VerifyDispatch(ctx, t.lease, expectedVersion)
	if err != nil {
		return false, handoff{err}
	}
	switch st {
	case store.DispatchReady:
		t.dispatchVersion = expectedVersion
		return false, nil
	case store.DispatchControlsChanged:
		if refreshErr := t.refresh(ctx); refreshErr != nil {
			return false, handoff{refreshErr}
		}
		return true, nil
	case store.DispatchCancelling:
		t.cancelWork()
		return false, context.Canceled
	case store.DispatchLeaseLost:
		return false, handoff{store.ErrTurnLeaseLost}
	default:
		return false, handoff{store.ErrTurnLeaseLost}
	}
}

func (t *turn) checkDispatchControls(ctx context.Context) error {
	if t.turns == nil {
		return nil
	}
	st, err := t.turns.VerifyDispatch(ctx, t.lease, t.dispatchVersion)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return errors.Join(domain.ErrDispatchCheckFailed, err)
	}
	switch st {
	case store.DispatchReady:
		return nil
	case store.DispatchControlsChanged:
		return domain.ErrDispatchYielded
	case store.DispatchCancelling:
		t.cancelWork()
		return context.Canceled
	case store.DispatchLeaseLost:
		return store.ErrTurnLeaseLost
	default:
		return store.ErrTurnLeaseLost
	}
}

func (t *turn) cancelWork() {
	if t.interrupt != nil {
		t.interrupt()
	}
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
	switch {
	case state.CanRequestLLM():
		if t.requestIndex == math.MaxInt32 {
			return errors.New("chat: request index out of range")
		}
		if err := t.setPhase(ctx, "streaming"); err != nil {
			return err
		}
		nextIndex := t.requestIndex + 1
		if err := streamReplyBatch(ctx, machine, nextIndex, t.emit); err != nil {
			return err
		}
		t.requestIndex = nextIndex
		return nil
	case isParkableAwaitState(state):
		if inv, ok := machine.(cacheInvalidator); ok {
			inv.InvalidateCache()
		}
		return t.advanceAwaitPending(ctx, state.PendingCalls)
	case state.Stage == domain.StateStageToolPending || state.Stage == domain.StateStageAwaitPending:
		if err := t.setPhase(ctx, "executing"); err != nil {
			return err
		}
		return t.settleTools(ctx, machine, state)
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
	wrappedEmit := func(c context.Context, events ...op.Event) error {
		if err := emit(c, events...); err != nil {
			return streamEmitError{err}
		}
		return nil
	}
	coalescer := previewCoalescer{requestIndex: requestIndex, emit: wrappedEmit}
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
		if _, isEmit := errors.AsType[streamEmitError](err); !isEmit {
			if ctx.Err() == nil {
				_ = coalescer.flush(ctx)
			}
		}
		return err
	}
	committed := op.Event{RequestIndex: requestIndex, CommitIndex: index, Content: op.RequestCommitted{}}
	if tail, ok := coalescer.take(); ok {
		return wrappedEmit(ctx, tail, committed)
	}
	return wrappedEmit(ctx, committed)
}

func (t *turn) settleTools(ctx context.Context, machine domain.AgentStateMachine, state domain.AgentState) error {
	if len(state.PendingCalls) == 0 {
		return errors.New("chat: pending state without tool calls")
	}
	if state.Stage == domain.StateStageAwaitPending {
		return t.inspectWaits(ctx, machine, state)
	}
	if batcher, ok := machine.(batchToolCompleter); ok {
		batch := collectOrdinaryPendingTools(state.PendingCalls)
		if len(batch) > 1 {
			return t.settleToolBatch(ctx, batcher, batch)
		}
	}
	if starts := collectUnboundStarts(state.PendingCalls); len(starts) > 1 && t.workspaceOperations != nil {
		return t.prepareExecutionBatch(ctx, machine, starts)
	}
	reqIdx := t.toolRequestIndex()
	// A waiting sibling must not prevent the remaining starts from running.
	for _, call := range state.PendingCalls {
		if call.IsAwaitCall() {
			continue
		}
		if call.DispatchID == "" {
			if err := t.emit(ctx, op.Event{RequestIndex: reqIdx, Content: turnview.VisibleCall(call)}); err != nil {
				return handoff{err}
			}
		}
		if call.Kind == domain.PendingCallKindApplyPatch {
			return t.applyPatch(ctx, machine, call)
		}
		if call.Kind == "" || call.Kind == domain.PendingCallKindTool {
			return t.completeTool(ctx, machine, call, t.ordinaryToolResult(ctx, call))
		}
		return t.prepareExecution(ctx, machine, call)
	}
	return errors.New("chat: no executable pending tool")
}

func collectOrdinaryPendingTools(pending []domain.PendingToolCall) []domain.PendingToolCall {
	batch := make([]domain.PendingToolCall, 0, len(pending))
	for _, call := range pending {
		if call.Kind != domain.PendingCallKindTool && call.Kind != "" {
			continue
		}
		batch = append(batch, call)
	}
	return batch
}

func collectUnboundStarts(pending []domain.PendingToolCall) []domain.PendingToolCall {
	batch := make([]domain.PendingToolCall, 0, len(pending))
	for _, call := range pending {
		if call.Kind == domain.PendingCallKindStartExecution && call.DispatchID == "" {
			batch = append(batch, call)
		}
	}
	return batch
}

func (t *turn) settleToolBatch(ctx context.Context, batcher batchToolCompleter, calls []domain.PendingToolCall) error {
	reqIdx := t.toolRequestIndex()
	startEvents := make([]op.Event, len(calls))
	for i, call := range calls {
		startEvents[i] = op.Event{RequestIndex: reqIdx, Content: turnview.VisibleCall(call)}
	}
	if err := t.emit(ctx, startEvents...); err != nil {
		return handoff{err}
	}
	settlements := make([]store.PendingToolSettlement, len(calls))
	for i, call := range calls {
		settlements[i] = store.PendingToolSettlement{
			ExpectedCall:   call,
			Result:         t.ordinaryToolResult(ctx, call),
			SettlementKind: domain.SettlementExecuted,
		}
	}
	index, err := batcher.CompleteToolCalls(ctx, settlements)
	if err != nil {
		return handoff{err}
	}
	resultEvents := make([]op.Event, len(calls))
	for i, st := range settlements {
		visible := turnview.VisibleSettledCall(st.ExpectedCall, st.Result)
		resultEvents[i] = op.Event{RequestIndex: reqIdx, CommitIndex: index, Content: visible}
	}
	if err := t.emit(ctx, resultEvents...); err != nil {
		return handoff{err}
	}
	return nil
}

func unsupportedTool() domain.ToolResult {
	return executionReport{Error: "Unsupported tool. Nothing was executed."}.toolResult()
}

func (t *turn) completeTool(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall, result domain.ToolResult) error {
	index, err := machine.CompleteToolCall(ctx, call, result)
	if err != nil {
		return handoff{err}
	}
	if call.IsEventAwait() {
		t.deleteWaitListeners(ctx, call)
	}
	visible := turnview.VisibleSettledCall(call, result)
	if err = t.emit(ctx, op.Event{RequestIndex: t.toolRequestIndex(), CommitIndex: index, Content: visible}); err != nil {
		return handoff{err}
	}
	return nil
}

func (t *turn) emit(ctx context.Context, events ...op.Event) error {
	if len(events) == 0 || t.scope == store.ScopeSystem || t.streamMismatched || t.turns == nil {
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
	err := t.turns.AppendBatch(ctx, t.lease, t.messageID, payloads...)
	if errors.Is(err, store.ErrTurnDeliveryMismatch) {
		// Losing the transient stream does not invalidate the durable turn.
		t.streamMismatched = true
		return nil
	}
	return err
}
