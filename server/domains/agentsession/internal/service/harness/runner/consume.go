package runner

import (
	"context"
	"encoding/json/v2"
	"errors"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// A standalone command with no continuation closes its own fence. Its receipt
// must not inherit the outcome of the preceding conversation turn.
var errCommandDone = errors.New("chat: standalone command settled")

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
	return in.Command != nil && c.MessageID != t.messageID && c.ExpectedTurnClock != t.session.TurnClock
}

func staleReceipt(cmd turncontrol.Command, decision *domain.CommitRecord) (string, bool) {
	if decision == nil {
		return public.CodeClockConflict, false
	}
	code := controlRejection(decision)
	return code, code == "" && joinsTurn(cmd)
}

func (t *turn) consume(ctx context.Context, c store.TurnControl, state domain.AgentState) error {
	var in turncontrol.Input
	if err := json.Unmarshal([]byte(c.Payload), &in); err != nil {
		return t.receipt(ctx, c.MessageID, public.CodeInvalidPayload, false, state)
	}
	if t.staleCommand(c, in) {
		decision, err := t.readControl(ctx, c.MessageID, in.Command.Kind)
		if err != nil {
			return handoff{err}
		}
		code, join := staleReceipt(*in.Command, decision)
		return t.receipt(ctx, c.MessageID, code, join, state)
	}
	join, err := t.applyControl(ctx, c.MessageID, in)
	if err != nil && in.Command != nil && in.Command.Kind == turncontrol.CommandCompact {
		if failure := t.compactFailure(ctx, c.MessageID, err); failure != nil {
			return failure
		}
	}
	code := rejectionCode(err)
	if err != nil && code == "" {
		return handoff{err}
	}
	return t.receipt(ctx, c.MessageID, code, join, state)
}

func (t *turn) applyControl(ctx context.Context, id string, in turncontrol.Input) (bool, error) {
	if in.Command == nil {
		if in.Text == "" {
			return false, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "empty turn control")
		}
		return true, t.locked(ctx, func(ctx context.Context, tx db.Tx, current domain.Session) error {
			return statemachine.AppendUserTx(ctx, tx, t.store, current, id, in.Text, in.Settings)
		})
	}
	cmd := *in.Command
	if _, err := turncontrol.WakeupReason(cmd); err != nil {
		return false, err
	}
	if cmd.Kind == turncontrol.CommandProgress {
		return false, t.appendProgress(ctx, id, cmd.Text)
	}
	return joinsTurn(cmd), t.modelCommand(ctx, id, cmd)
}

// An unresolved dispatch needs durable termination even when a provider
// returns what looks like a business rejection.
func (t *turn) compactFailure(ctx context.Context, id string, cause error) error {
	if ctx.Err() != nil {
		return handoff{cause}
	}
	var source string
	err := db.SingleTenantRead(ctx, t.pool, t.session.TenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		source, readErr = t.store.RequestSource(ctx, r, t.session.TenantID, t.session.ID)
		return readErr
	})
	if err != nil {
		return handoff{err}
	}
	if source == domain.ControlSourceID(id) {
		return cause
	}
	return nil
}

func settlesIndependently(code string, join bool, state domain.AgentState) bool {
	return code != "" || !join && turncontrol.Completed(state)
}

func (t *turn) receipt(ctx context.Context, id, code string, join bool, state domain.AgentState) error {
	standalone := t.controls().MessageID == ""
	if standalone && settlesIndependently(code, join, state) {
		t.result = store.TurnResult{Code: code}
		return errCommandDone
	}
	var err error
	switch {
	case standalone:
		err = t.ack(ctx)
	case code == "" && join:
		err = t.turns.Join(ctx, t.lease, id)
	default:
		// Only Finish can certify that this turn has closed.
		err = t.turns.Consume(ctx, t.lease, id, store.TurnResult{Code: code})
	}
	if err == nil && !standalone {
		err = t.refresh(ctx)
	}
	if err != nil {
		return handoff{err}
	}
	return nil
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

func (t *turn) modelCommand(ctx context.Context, id string, cmd turncontrol.Command) error {
	decision, err := t.readControl(ctx, id, cmd.Kind)
	if err != nil {
		return err
	}
	if decision != nil {
		if code := controlRejection(decision); code != "" {
			return apperr.New(apperr.KindPrecondition, code, "chat control was rejected")
		}
		return nil
	}
	machine, err := t.machine(t.store.WithControl(domain.ControlSourceID(id)))
	if err != nil {
		return err
	}
	return t.applyModelControl(ctx, machine, cmd)
}
