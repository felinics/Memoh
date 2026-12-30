package sessionoperator

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	controlUnknown = "unknown"
	controlQueued  = "queued"
)

func (cmd *submission) tracked() bool {
	return cmd.command != nil && (cmd.command.Kind == turncontrol.CommandConfig || cmd.command.Kind == turncontrol.CommandCompact)
}

func (s *Operator) lookupControl(ctx context.Context, key store.TurnKey, commandID string) (*store.ControlRecord, error) {
	id, err := uuid.Parse(commandID)
	if err != nil || id == uuid.Nil() || id.String() != commandID {
		return nil, turncontrol.Invalid("command_id", apperr.ViolationInvalidFormat, "expected a canonical command UUID")
	}
	var record *store.ControlRecord
	err = db.SingleTenantRead(ctx, s.pool, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		record, _, readErr = s.store.ControlRecord(ctx, r, key, id)
		return readErr
	})
	return record, err
}

func (o *observer) ControlResult(ctx context.Context, conversation, kind, commandID string, revision *int64) (op.ControlReceipt, error) {
	id, err := authorizedSessionID(ctx, o.tenant, o.actor, conversation)
	if err != nil {
		return op.ControlReceipt{}, err
	}
	return o.svc.controlResult(ctx, store.TurnKey{TenantID: o.tenant, SessionID: id}, kind, commandID, revision)
}

func (s *Operator) controlResult(ctx context.Context, key store.TurnKey, kind, commandID string, revision *int64) (op.ControlReceipt, error) {
	if (kind != turncontrol.CommandConfig && kind != turncontrol.CommandCompact && kind != turncontrol.CommandRevert) || (revision != nil && *revision < 0) {
		return op.ControlReceipt{}, turncontrol.Invalid("command_kind", apperr.ViolationInvalidFormat, "invalid control selector")
	}
	record, err := s.lookupControl(ctx, key, commandID)
	if err != nil {
		return op.ControlReceipt{}, err
	}
	if record == nil || record.Result.Kind != kind || revision != nil && *revision != *record.Result.RevertClock {
		return op.ControlReceipt{CommandID: commandID, Kind: kind, RevertClock: revision, Status: controlUnknown}, nil
	}
	return s.projectControl(ctx, key, *record)
}

func (s *Operator) projectControl(ctx context.Context, key store.TurnKey, record store.ControlRecord) (op.ControlReceipt, error) {
	result := record.Result
	if result.Status != controlUnknown || s.turns == nil {
		return result, nil
	}
	status, code, err := s.turns.ControlDelivery(ctx, key, record)
	if err != nil {
		return result, controlError(err)
	}
	if status == controlQueued {
		result.Status = controlQueued
	}
	if status == "consumed" {
		// A commit can race the first read. Never attribute a later inference
		// failure to an already committed configuration or checkpoint.
		fresh, readErr := s.lookupControl(ctx, key, result.CommandID)
		if readErr != nil {
			return result, readErr
		}
		if fresh != nil && fresh.Result.Status != controlUnknown {
			return fresh.Result, nil
		}
		if code != "" {
			result.Status, result.RejectionCode = "rejected", code
		}
	}
	return result, nil
}

func (s *Operator) submitModelControl(ctx context.Context, key store.TurnKey, actor, conversation uuid.UUID, cmd submission) (op.Admission, error) {
	record, err := s.lookupControl(ctx, key, cmd.control.MessageID)
	if err != nil {
		return op.Admission{}, err
	}
	if record != nil {
		return s.replayModelControl(ctx, key, conversation, cmd, *record)
	}
	state, err := s.checkAdmission(ctx, key, cmd)
	if err != nil {
		return op.Admission{}, controlError(err)
	}
	if state.Admitted {
		// A legacy queue entry has no durable kind or revision.
		return op.Admission{ConversationID: conversation.String(), MessageID: cmd.control.MessageID}, nil
	}
	adm, _, err := s.readExistingAdmission(ctx, key, actor, &cmd)
	if err != nil {
		return op.Admission{}, controlError(err)
	}
	if err = s.prepareExistingFromAdmission(ctx, key.TenantID, actor, adm, state.Current, &cmd); err != nil {
		return op.Admission{}, controlError(err)
	}
	if cmd.managedRevertClock == nil {
		cmd.control.Intent = cmd.control.Payload
		cmd.managedRevertClock = &adm.Session.RevertClock
		if err = cmd.encodeInput(turncontrol.Input{Command: cmd.command}); err != nil {
			return op.Admission{}, err
		}
	}
	return s.reserveModelControl(ctx, key, conversation, cmd, state.Current)
}

func (s *Operator) reserveModelControl(ctx context.Context, key store.TurnKey, conversation uuid.UUID, cmd submission, owner string) (op.Admission, error) {
	result := op.ControlReceipt{CommandID: cmd.control.MessageID, Kind: cmd.command.Kind, RevertClock: cmd.managedRevertClock, Status: controlUnknown}
	reservation := store.ControlRecord{Result: result, Digest: cmd.control.ControlIntent(), TurnClock: cmd.control.ExpectedTurnClock}
	var fresh bool
	err := s.pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var writeErr error
		fresh, writeErr = s.store.ReserveControl(ctx, tx, key, reservation)
		return writeErr
	})
	if err != nil {
		return op.Admission{}, controlError(err)
	}
	if !fresh {
		record, lookupErr := s.lookupControl(ctx, key, result.CommandID)
		if lookupErr != nil {
			return op.Admission{}, lookupErr
		}
		if record == nil {
			return op.Admission{}, turncontrol.Conflict()
		}
		return s.replayModelControl(ctx, key, conversation, cmd, *record)
	}
	wake, err := s.finishAdmission(ctx, key, owner, cmd, nil)
	if err != nil {
		return op.Admission{}, s.recordAdmissionError(ctx, key, result, err)
	}
	result.Status = statusAccepted
	return s.modelAdmission(ctx, key, conversation, cmd, result, wake)
}

func (s *Operator) recordAdmissionError(ctx context.Context, key store.TurnKey, result op.ControlReceipt, cause error) error {
	switch {
	case errors.Is(cause, store.ErrTurnConflict):
		result.RejectionCode = public.CodeClockConflict
	case errors.Is(cause, store.ErrTurnQueueFull):
		result.RejectionCode = public.CodeTurnQueueFull
	default:
		return controlError(cause)
	}
	result.Status = "rejected"
	if err := s.saveDecision(ctx, key, result, controlUnknown); err != nil {
		return err
	}
	return controlError(cause)
}

func (s *Operator) replayModelControl(ctx context.Context, key store.TurnKey, conversation uuid.UUID, cmd submission, record store.ControlRecord) (op.Admission, error) {
	if record.Result.Kind != cmd.command.Kind || record.Digest != cmd.control.ControlIntent() ||
		cmd.managedRevertClock != nil && *cmd.managedRevertClock != *record.Result.RevertClock {
		return op.Admission{}, turncontrol.Conflict()
	}
	result, err := s.projectControl(ctx, key, record)
	if err != nil {
		return op.Admission{}, err
	}
	return s.modelAdmission(ctx, key, conversation, cmd, result, result.Status == controlQueued)
}

func (s *Operator) modelAdmission(ctx context.Context, key store.TurnKey, conversation uuid.UUID, cmd submission, result op.ControlReceipt, wake bool) (op.Admission, error) {
	out := op.Admission{ConversationID: conversation.String(), MessageID: result.CommandID, Receipt: &result}
	if !wake {
		return out, nil
	}
	return out, turncontrol.Wake(ctx, s.enqueue, key, cmd.reason)
}

func (s *Operator) saveDecision(ctx context.Context, key store.TurnKey, result op.ControlReceipt, prior string) error {
	return s.pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return s.store.DecideControl(ctx, tx, key, result, prior)
	})
}
