package runner

import (
	"context"
	"errors"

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

type controlOutcome struct {
	join           bool
	resetBudget    bool
	clearsRecovery bool
}

func controlRejection(decision *domain.CommitRecord) string {
	rejection, _ := decision.Payload.(domain.DiagnosticLogPayload)
	return rejection.Code
}

func joinsTurn(cmd turncontrol.Command) bool {
	return cmd.Kind == turncontrol.CommandResume || cmd.Resume != nil && *cmd.Resume
}

// Follow-ups can outlive their predecessor. A command can only cross its
// admission clock if it opened this turn itself or already has a decision.
func (t *turn) staleCommand(c store.TurnControl, in turncontrol.Input) bool {
	return in.Command != nil && (t.scope == store.ScopeSystem || c.MessageID != t.messageID) && c.ExpectedTurnClock != t.session.TurnClock
}

func staleReceipt(cmd turncontrol.Command, decision *domain.CommitRecord) (string, bool) {
	if decision == nil {
		return public.CodeClockConflict, false
	}
	code := controlRejection(decision)
	return code, code == "" && joinsTurn(cmd)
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
	return t.consumeCustomerControl(ctx, c, in, state)
}

func (t *turn) consumeCustomerControl(ctx context.Context, c store.TurnControl, in turncontrol.Input, state domain.AgentState) error {
	if t.staleCommand(c, in) {
		decision, err := t.readControl(ctx, c.MessageID, in.Command.Kind)
		if err != nil {
			return handoff{err}
		}
		code, join := staleReceipt(*in.Command, decision)
		return t.receipt(ctx, c, code, join, state)
	}
	outcome, err := t.applyControl(ctx, c, in)
	var code string
	if err != nil {
		code = controlErrorCode(ctx, in.Command, err)
		if code == "" {
			return handoff{err}
		}
	}
	if outcome.resetBudget {
		t.resetBudget()
	}
	if outcome.clearsRecovery {
		t.recovering = false
	}
	if err := t.receipt(ctx, c, code, outcome.join, state); err != nil {
		return err
	}
	t.activeCompact = store.CancelCommand{}
	return nil
}

func (t *turn) consumeSystemControl(ctx context.Context, c store.TurnControl, ctrl turncontrol.SystemControl, state domain.AgentState) error {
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

func (t *turn) applyControl(ctx context.Context, c store.TurnControl, in turncontrol.Input) (controlOutcome, error) {
	id := c.MessageID
	if in.Command == nil {
		var (
			settledAwaits []domain.PendingToolCall
			commitIndex   int64
		)
		err := t.locked(ctx, func(ctx context.Context, tx db.Tx, current domain.Session) error {
			var appendErr error
			settledAwaits, commitIndex, appendErr = statemachine.AppendUserTx(ctx, tx, t.store, current, id, in.Text, in.Settings)
			return appendErr
		})
		if err != nil {
			return controlOutcome{}, err
		}
		t.deleteWaitListeners(ctx, settledAwaits...)
		if err := t.emitInterruptedAwaits(ctx, settledAwaits, commitIndex); err != nil {
			return controlOutcome{}, handoff{err}
		}
		return controlOutcome{join: true, resetBudget: true, clearsRecovery: true}, nil
	}
	cmd := *in.Command
	if cmd.Kind == turncontrol.CommandProgress {
		return controlOutcome{}, t.appendProgress(ctx, id, cmd.Text)
	}
	resetsBudget, err := t.modelCommand(ctx, c, cmd)
	if err != nil {
		return controlOutcome{}, err
	}
	return controlOutcome{
		join:           joinsTurn(cmd),
		resetBudget:    resetsBudget,
		clearsRecovery: joinsTurn(cmd),
	}, nil
}

func settlesIndependently(code string, join bool, state domain.AgentState) bool {
	return code != "" || !join && (turncontrol.Completed(state) || isParkableAwaitState(state))
}

// The client stream marks interruption as an error. Model replay uses the
// structured user_input outcome from the atomic settlement instead.
func (t *turn) emitInterruptedAwaits(ctx context.Context, calls []domain.PendingToolCall, commitIndex int64) error {
	for _, call := range calls {
		visible := turnview.VisibleSettledCall(call, domain.ToolResult{
			IsError: true, Output: []byte(`"Await interrupted by new user message."`),
		})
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

func (t *turn) receipt(ctx context.Context, c store.TurnControl, code string, join bool, state domain.AgentState) error {
	standalone := t.controls().MessageID == ""
	if standalone && settlesIndependently(code, join, state) {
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

func (t *turn) findControl(ctx context.Context, r db.Reader, id, kind string) (*domain.CommitRecord, bool, error) {
	current := t.session
	decision, found, err := t.store.FindInput(ctx, r, current.TenantID, current.ID, domain.ControlSourceID(id))
	if err != nil || found || kind != turncontrol.CommandProgress {
		return decision, found, err
	}
	return t.store.FindInput(ctx, r, current.TenantID, current.ID, domain.ProgressSourceID(id))
}

func (t *turn) readControl(ctx context.Context, id, kind string) (*domain.CommitRecord, error) {
	var decision *domain.CommitRecord
	read := func(ctx context.Context, r db.Reader) error {
		var err error
		decision, _, err = t.findControl(ctx, r, id, kind)
		return err
	}
	var err error
	if kind == turncontrol.CommandProgress {
		err = t.pool.WithinTenantRead(ctx, t.session.TenantID, read)
	} else {
		err = db.SingleTenantRead(ctx, t.pool, t.session.TenantID, read)
	}
	return decision, err
}

func (t *turn) modelCommand(ctx context.Context, c store.TurnControl, cmd turncontrol.Command) (bool, error) {
	decision, err := t.readControl(ctx, c.MessageID, cmd.Kind)
	if err != nil {
		return false, err
	}
	if decision != nil {
		if code := controlRejection(decision); code != "" {
			return false, apperr.New(apperr.KindPrecondition, code, "chat control was rejected")
		}
		return false, nil
	}
	headBefore, err := t.readHeadCommitIndex(ctx)
	if err != nil {
		return false, err
	}
	machine, err := t.machine(domain.ControlSourceID(c.MessageID), c.Raw)
	if err != nil {
		return false, err
	}
	commitIndex, err := t.applyModelControl(ctx, machine, cmd)
	if err != nil {
		return false, err
	}
	if commitIndex <= headBefore || cmd.Kind == turncontrol.CommandCompact {
		return false, nil
	}
	// Check the exact persisted group so live consumption and crash recovery
	// share the exact same budget-reset rule (no-op Resume, Handoff, Recovery,
	// or mixed-batch tool cancellation without Resume never reset budgets).
	var resets bool
	if err = t.pool.WithinTenantRead(ctx, t.session.TenantID, func(ctx context.Context, r db.Reader) error {
		group, readErr := t.store.GetCommitExact(ctx, r, store.GetCommitExactParams{
			TenantID:            t.session.TenantID,
			SessionID:           t.session.ID,
			CommitIndex:         commitIndex,
			ExpectedRevertClock: &t.session.RevertClock,
		})
		if readErr != nil {
			return readErr
		}
		resets = groupResetsBudget(group)
		return nil
	}); err != nil {
		return false, err
	}
	return resets, nil
}
