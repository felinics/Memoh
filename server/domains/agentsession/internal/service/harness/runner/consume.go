package runner

import (
	"context"
	"errors"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// A standalone command with no continuation closes its own fence. Its receipt
// must not inherit the outcome of the preceding conversation turn.
var errCommandDone = errors.New("chat: standalone command settled")

// controlDecision is what one command committed. The live path and receipt
// recovery both read it from history, so a lost reply cannot change whether
// the command joined the turn.
type controlDecision struct {
	code string // Set only if the command was rejected.
	join bool   // The committed group continues inference.
}

type controlOutcome struct {
	join           bool
	clearsRecovery bool
}

// Only the form store can certify that this delivery exceeds a fixed limit.
// The same code from a tool budget or a transient resource failure is not a receipt.
type askLimitError struct{ error }

func (e askLimitError) Unwrap() error { return e.error }

func askWriteError(err error) error {
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindResourceExhausted && ae.Code == public.CodeToolLimit {
		return askLimitError{err}
	}
	return err
}

func decideControl(group []domain.CommitRecord) controlDecision {
	var decision controlDecision
	for _, record := range group {
		switch payload := record.Payload.(type) {
		case domain.DiagnosticLogPayload:
			decision.code = payload.Code
		case domain.ResumePayload:
			decision.join = true
		default:
		}
	}
	return decision
}

// joinsTurn checks only for an explicit request to resume before execution.
// After commit, controlDecision.join also accounts for an omitted resume flag.
func joinsTurn(cmd turncontrol.Command) bool {
	return cmd.Kind == turncontrol.CommandResume || cmd.Resume != nil && *cmd.Resume
}

// Form creation is revision-bound. A managed note also follows its original
// message across lease changes, but never into a different conversation turn.
func (t *turn) staleCommand(c store.TurnControl, in turncontrol.Input) bool {
	return in.Command != nil && in.Command.Kind != turncontrol.CommandCreateAsk &&
		(t.scope == store.ScopeSystem || c.MessageID != t.messageID) && c.ExpectedTurnClock != t.session.TurnClock &&
		!t.carriesManagedProgress(c, in)
}

func (t *turn) carriesManagedProgress(c store.TurnControl, in turncontrol.Input) bool {
	if in.Command.Kind != turncontrol.CommandProgress || in.ManagedRevertClock == nil || *in.ManagedRevertClock != t.session.RevertClock ||
		in.Predecessor == "" || in.Predecessor != t.messageID || c.Scope != store.ScopeClient {
		return false
	}
	view := t.controls()
	return view.Running && view.Scope == t.scope && view.MessageID == in.Predecessor &&
		t.reacquiredProgressClock(view.ActiveTarget, c.ExpectedTurnClock)
}

// A note must predate this acquisition. A client owner's first clock is
// inclusive. A system origin is the parked clock just before the wakeup.
func (t *turn) reacquiredProgressClock(active *store.InternalTurnTarget, expected int64) bool {
	if !t.baseline.TurnOpen || !t.session.TurnOpen || active == nil ||
		t.baseline.RevertClock != t.session.RevertClock || active.RevertClock != t.session.RevertClock ||
		active.TurnClock != t.session.TurnClock || active.OriginTurnClock <= 0 ||
		expected > t.baseline.TurnClock || t.baseline.TurnClock >= active.TurnClock {
		return false
	}
	if origin := t.session.SystemOriginTurnClock; origin != nil {
		return t.scope == store.ScopeSystem && *origin == active.OriginTurnClock && *origin < expected
	}
	return t.scope == store.ScopeClient && active.OriginTurnClock <= expected
}

func staleReceipt(decision *controlDecision) (string, bool) {
	if decision == nil {
		return public.CodeClockConflict, false
	}
	return decision.code, decision.join
}

func (t *turn) consume(ctx context.Context, machine domain.AgentStateMachine, c store.TurnControl, state domain.AgentState) error {
	in, isSystem, decErr := turncontrol.DecodeTurnControl(c)
	if decErr != nil {
		return t.discardInvalid(ctx, c)
	}
	if isSystem {
		if in.System.RecoveryResume == nil {
			return t.consumeSystemControl(ctx, c, *in.System, state)
		}
		if err := t.applyRecoveryResumeControl(ctx, machine, *in.System.RecoveryResume, state); err != nil {
			return handoff{err}
		}
		return t.consumeReceipt(ctx, c, "")
	}
	return t.consumeCustomerControl(ctx, c, in)
}

func (t *turn) consumeCustomerControl(ctx context.Context, c store.TurnControl, in turncontrol.Input) error {
	if t.staleCommand(c, in) {
		decision, err := t.readControl(ctx, c.MessageID, in)
		if err != nil {
			if in.ManagedRevertClock != nil && controlErrorCode(ctx, in.Command, err) == public.CodeClockConflict {
				return t.customerReceipt(ctx, c, in, public.CodeClockConflict, false)
			}
			return handoff{err}
		}
		code, join := staleReceipt(decision)
		return t.customerReceipt(ctx, c, in, code, join)
	}
	outcome, err := t.applyControl(ctx, c, in)
	var code string
	if err != nil {
		code = controlErrorCode(ctx, in.Command, err)
		if code == "" {
			return handoff{err}
		}
	}
	if outcome.clearsRecovery {
		t.recovering = false
	}
	return t.customerReceipt(ctx, c, in, code, outcome.join)
}

func (t *turn) consumeSystemControl(ctx context.Context, c store.TurnControl, ctrl turncontrol.SystemControl, state domain.AgentState) error {
	if ctrl.ScheduleDelivery != nil {
		return t.consumeScheduleDelivery(ctx, c, *ctrl.ScheduleDelivery)
	}
	if ctrl.ExecutionUpdated != nil {
		return t.consumeExecutionUpdated(ctx, c, *ctrl.ExecutionUpdated, state)
	}
	if ctrl.SubagentNotification != nil {
		return t.consumeSubagentNotification(ctx, c, *ctrl.SubagentNotification, state)
	}
	decisions, err := t.resolveSystemAwaits(ctx, state, ctrl)
	if err != nil {
		if !retryableWaitControl(err) || t.turns == nil {
			return handoff{err}
		}
		return t.removeEntry(ctx, c, func(entry store.TurnControl) error {
			_, deferErr := t.turns.DeferSystemControl(ctx, t.lease, store.DeferSystemControlParams{
				Control: entry, ExpectedCurrent: t.messageID, RetryTimer: errors.Is(err, errAwaitNotDue),
			})
			return deferErr
		})
	}
	if len(decisions) == 0 {
		return t.consumeReceipt(ctx, c, "")
	}
	if err := t.settleActiveAwaits(ctx, state.PendingCalls, decisions); err != nil {
		return err
	}
	if err := t.consumeReceipt(ctx, c, ""); err != nil {
		return err
	}
	return t.notifyProgress(ctx)
}

func (t *turn) discardInvalid(ctx context.Context, c store.TurnControl) error {
	return t.consumeReceipt(ctx, c, public.CodeInvalidPayload)
}

func (t *turn) consumeReceipt(ctx context.Context, c store.TurnControl, code string) error {
	return t.removeEntry(ctx, c, func(entry store.TurnControl) error {
		return t.turns.Consume(ctx, t.lease, entry, store.TurnResult{Code: code})
	})
}

func (t *turn) removeEntry(ctx context.Context, c store.TurnControl, write func(store.TurnControl) error) error {
	return t.confirmEntry(ctx, c, func(entry store.TurnControl) (store.TurnSnapshot, error) {
		if err := write(entry); err != nil {
			return store.TurnSnapshot{}, err
		}
		return t.turns.Inspect(ctx, t.lease.TurnKey)
	})
}

// Only the lease holder removes entries. Producers may append while a PG
// commit is in progress. Retry only the receipt, never the committed effect,
// and only if the original delivery is still at the same index.
func (t *turn) confirmEntry(ctx context.Context, c store.TurnControl, write func(store.TurnControl) (store.TurnSnapshot, error)) error {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	for {
		view, err := write(c)
		conflict := errors.Is(err, store.ErrTurnConflict)
		if conflict {
			view, err = t.turns.Inspect(ctx, t.lease.TurnKey)
		}
		if err != nil {
			return handoff{err}
		}
		if refreshErr := t.storeMirror(view); refreshErr != nil {
			return handoff{refreshErr}
		}
		if !conflict {
			return nil
		}
		if view.Version <= c.Version || c.Index < 0 || c.Index >= len(view.Pending) || view.Pending[c.Index].Raw != c.Raw {
			return handoff{store.ErrTurnConflict}
		}
		c = view.Pending[c.Index]
	}
}

func (b openBaseline) matches(ctrl turncontrol.RecoveryResumeControl) bool {
	return ctrl.RevertClock == b.RevertClock && ctrl.InterruptedTurnClock == b.TurnClock &&
		ctrl.MainTrackCommitIndex == b.MainTrackCommitIndex
}

func (t *turn) applyRecoveryResumeControl(
	ctx context.Context,
	machine domain.AgentStateMachine,
	ctrl turncontrol.RecoveryResumeControl,
	state domain.AgentState,
) error {
	if !t.recovering {
		return nil
	}
	// Validate against both the pre-BeginTurn baseline and the live PostgreSQL
	// MainTrackCommitIndex so an already-recovered or advanced turn never double-resumes.
	if !t.baseline.matches(ctrl) {
		return nil
	}
	if t.pool != nil {
		var live domain.Session
		if err := t.pool.WithinTenantRead(ctx, t.session.TenantID, func(rCtx context.Context, r db.Reader) error {
			var readErr error
			live, readErr = t.store.GetSession(rCtx, r, t.session.TenantID, t.session.ID)
			return readErr
		}); err != nil {
			return err
		}
		if live.RevertClock != ctrl.RevertClock || live.MainTrackCommitIndex != ctrl.MainTrackCommitIndex {
			return nil
		}
	}
	if err := t.runRecoveryStep(ctx, machine, state); err != nil {
		return err
	}
	t.recovering = false
	return nil
}

func (t *turn) inputCommits(ctx context.Context, tx db.Tx, current domain.Session, id string, in turncontrol.Input) ([]store.CommitInput, error) {
	if in.Answer != nil {
		commits, err := t.store.AnswerCommits(ctx, tx, current, id, in.Answer)
		return commits, askWriteError(err)
	}
	return statemachine.InputCommits(id, in.Text, in.ExecutionID, in.Attachments, in.Settings), nil
}

// Check the delivery in the same transaction as the input, progress note or
// prior decision. LockTurn also pins this revision in the model writer's fence.
func (t *turn) lockedInput(ctx context.Context, in turncontrol.Input, fn func(context.Context, db.Tx, domain.Session) error) error {
	return t.locked(ctx, func(ctx context.Context, tx db.Tx, current domain.Session) error {
		if !in.MatchesManagedRevision(current.RevertClock) {
			return turncontrol.Conflict()
		}
		return fn(ctx, tx, current)
	})
}

func (t *turn) appendInput(ctx context.Context, id string, in turncontrol.Input) (controlOutcome, error) {
	var (
		settledAwaits []domain.PendingToolCall
		commitIndex   int64
	)
	err := t.lockedInput(ctx, in, func(ctx context.Context, tx db.Tx, current domain.Session) error {
		// A lost Join can leave an already answered form at the queue head.
		if in.Answer != nil {
			if done, err := t.store.CheckAskSource(ctx, tx, current, id, in.Answer); err != nil || done {
				return err
			}
		}
		commits, appendErr := t.inputCommits(ctx, tx, current, id, in)
		if appendErr != nil {
			return appendErr
		}
		settledAwaits, commitIndex, appendErr = statemachine.AppendInputTx(ctx, tx, t.store, current, commits)
		return appendErr
	})
	if err != nil {
		return controlOutcome{}, err
	}
	t.deleteWaitListeners(ctx, settledAwaits...)
	if err := t.emitInputInterruptedAwaits(ctx, settledAwaits, commitIndex, in.ExecutionID != ""); err != nil {
		return controlOutcome{}, handoff{err}
	}
	return controlOutcome{join: true, clearsRecovery: true}, nil
}

func (t *turn) applyControl(ctx context.Context, c store.TurnControl, in turncontrol.Input) (controlOutcome, error) {
	id := c.MessageID
	if in.Command == nil {
		return t.appendInput(ctx, id, in)
	}
	cmd := *in.Command
	if cmd.Kind == turncontrol.CommandCreateAsk {
		return controlOutcome{}, t.locked(ctx, func(ctx context.Context, tx db.Tx, current domain.Session) error {
			return askWriteError(t.store.CreateAskLocked(ctx, tx, current, id, cmd.CreateAsk))
		})
	}
	if cmd.Kind == turncontrol.CommandProgress {
		return controlOutcome{}, t.appendProgress(ctx, id, in)
	}
	join, err := t.modelCommand(ctx, c, in)
	return controlOutcome{join: join, clearsRecovery: join}, err
}

// A non-joining command never authorizes inference, even at a resumable head.
func settlesIndependently(code string, join bool) bool {
	return code != "" || !join
}

func (t *turn) emitInterruptedAwaits(ctx context.Context, calls []domain.PendingToolCall, commitIndex int64) error {
	return t.emitInputInterruptedAwaits(ctx, calls, commitIndex, false)
}

// Preserve the plain user interruption on the client stream. Execution
// inputs and script waits carry their structured outcome.
func (t *turn) emitInputInterruptedAwaits(ctx context.Context, calls []domain.PendingToolCall, commitIndex int64, fromExecution bool) error {
	for _, call := range calls {
		var res domain.ToolResult
		if fromExecution || call.IsExecutionAwait() {
			res = domain.AwaitInterruptedByInputResult(call, fromExecution, time.Now())
		} else {
			res.Output = []byte(`"Await interrupted by new user message."`)
		}
		res.IsError = true
		visible := turnview.VisibleSettledCall(call, res)
		if err := t.emit(ctx, op.Event{RequestIndex: t.toolRequestIndex(), CommitIndex: commitIndex, Content: visible}); err != nil {
			return err
		}
	}
	return nil
}

// Only a command or provider rejection consumes the command. Coordination
// failures and unconfirmed writes leave it for the next lease holder.
func controlErrorCode(ctx context.Context, cmd *turncontrol.Command, cause error) string {
	if ctx.Err() != nil || errors.Is(cause, context.Canceled) ||
		errors.Is(cause, domain.ErrDispatchCheckFailed) || errors.Is(cause, domain.ErrDispatchYielded) || errors.Is(cause, store.ErrTurnLeaseLost) {
		return ""
	}
	if cmd != nil && cmd.Kind == turncontrol.CommandCompact {
		ae, _ := errors.AsType[*apperr.Error](cause)
		if _, protocol := errors.AsType[*llm.ProtocolError](cause); protocol || ae != nil && ae.Code == llm.CodeUpstreamFailed {
			return llm.CodeUpstreamFailed
		}
	}
	return rejectionCode(cause)
}

func (t *turn) customerReceipt(ctx context.Context, c store.TurnControl, in turncontrol.Input, code string, join bool) error {
	if code == "" || !trackedModelControl(in) {
		return t.receipt(ctx, c, code, join)
	}
	rejection := op.ControlReceipt{
		CommandID: c.MessageID, Kind: in.Command.Kind, RevertClock: in.ManagedRevertClock,
		Status: "rejected", RejectionCode: code,
	}
	err := t.receipt(ctx, c, code, join)
	if errors.Is(err, errCommandDone) {
		// A standalone rejection is only final if the close transaction wins over a stop.
		t.pendingRejection = &rejection
	}
	if err != nil {
		return err
	}
	// Only successful consumption of this exact delivery settles a queued
	// rejection. A stop can leave it queued for the next lease holder.
	if err = t.pool.WithinTenantTx(ctx, t.lease.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return t.store.DecideControl(ctx, tx, t.lease.TurnKey, rejection, "unknown")
	}); err != nil {
		return handoff{err}
	}
	return nil
}

func trackedModelControl(in turncontrol.Input) bool {
	return in.ManagedRevertClock != nil && in.Command != nil &&
		(in.Command.Kind == turncontrol.CommandConfig || in.Command.Kind == turncontrol.CommandCompact)
}

func (t *turn) receipt(ctx context.Context, c store.TurnControl, code string, join bool) error {
	standalone := t.controls().MessageID == ""
	if standalone && settlesIndependently(code, join) {
		t.result = store.TurnResult{Code: code}
		return errCommandDone
	}
	if standalone {
		return t.ack(ctx, c)
	}
	if code == "" && join && t.scope != store.ScopeSystem {
		return t.removeEntry(ctx, c, func(entry store.TurnControl) error {
			return t.turns.Join(ctx, t.lease, entry)
		})
	}
	return t.consumeReceipt(ctx, c, code)
}

// findControl returns nil if the command has not committed.
func (t *turn) findControl(ctx context.Context, r db.Reader, id, kind string) (*controlDecision, error) {
	current := t.session
	receipt, found, err := t.store.FindInput(ctx, r, current.TenantID, current.ID, domain.ControlSourceID(id))
	if err == nil && !found && kind == turncontrol.CommandProgress {
		receipt, found, err = t.store.FindInput(ctx, r, current.TenantID, current.ID, domain.ProgressSourceID(id))
	}
	if err != nil || !found {
		return nil, err
	}
	return t.readDecision(ctx, r, receipt.CommitIndex)
}

func (t *turn) readDecision(ctx context.Context, r db.Reader, index int64) (*controlDecision, error) {
	group, err := t.store.GetCommitExact(ctx, r, store.GetCommitExactParams{
		TenantID: t.session.TenantID, SessionID: t.session.ID, CommitIndex: index,
	})
	if err != nil {
		return nil, err
	}
	return new(decideControl(group)), nil
}

func (t *turn) readControl(ctx context.Context, id string, in turncontrol.Input) (*controlDecision, error) {
	var decision *controlDecision
	read := func(ctx context.Context, r db.Reader) error {
		var err error
		decision, err = t.findControl(ctx, r, id, in.Command.Kind)
		return err
	}
	var err error
	if in.ManagedRevertClock != nil {
		err = t.lockedInput(ctx, in, func(c context.Context, tx db.Tx, _ domain.Session) error {
			return read(c, tx)
		})
	} else {
		err = t.pool.WithinTenantRead(ctx, t.session.TenantID, read)
	}
	return decision, err
}

// modelCommand applies the command at most once and reports whether the turn
// continues with it.
func (t *turn) modelCommand(ctx context.Context, c store.TurnControl, in turncontrol.Input) (bool, error) {
	cmd := *in.Command
	decision, err := t.readControl(ctx, c.MessageID, in)
	if err != nil {
		return false, err
	}
	if decision != nil {
		if decision.code != "" {
			return false, apperr.New(apperr.KindPrecondition, decision.code, "chat control was rejected")
		}
		return decision.join, nil
	}
	machine, err := t.machine(domain.ControlSourceID(c.MessageID))
	if err != nil {
		return false, err
	}
	index, err := t.applyModelControl(ctx, machine, cmd)
	if err != nil {
		return false, err
	}
	if cmd.Kind == turncontrol.CommandResume {
		// A matching Resume can already be open, leaving nothing to commit.
		return true, nil
	}
	if err = db.SingleTenantRead(ctx, t.pool, t.session.TenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		decision, readErr = t.readDecision(ctx, r, index)
		return readErr
	}); err != nil {
		// The command has taken effect. Leave its receipt to the next owner.
		return false, handoff{err}
	}
	return decision.join, nil
}
