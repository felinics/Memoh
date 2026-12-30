package sessionoperator

import (
	"context"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	statusAdmitted = "admitted"
	statusAccepted = "accepted"
)

// RevertConversation rewinds an idle owned conversation to TargetCommitIndex.
func (s *Operator) RevertConversation(ctx context.Context, tenant, actor uuid.UUID, req op.RevertRequest) (op.Observation, error) {
	id, err := s.validateRevertRequest(ctx, tenant, actor, req)
	if err != nil {
		return op.Observation{}, err
	}
	key := store.TurnKey{TenantID: tenant, SessionID: id}
	if req.CommandID == "" {
		req.CommandID = uuid.NewV7().String()
	}
	result, err := s.rewind(ctx, key, actor, req, "")
	if err != nil {
		return op.Observation{}, err
	}
	o := observer{svc: s, tenant: tenant, actor: actor}
	state, err := o.snapshot(ctx, key, req.ConversationID)
	if err != nil {
		revertClock := req.ExpectedRevertClock + 1
		if result.ResultingRevertClock != nil {
			revertClock = *result.ResultingRevertClock
		}
		resumeOutcome := result.ResumeStatus
		msg := "conversation reverted, but post-revert state could not be read"
		if resumeOutcome == statusAccepted {
			resumeOutcome = statusAdmitted
			msg = "conversation reverted and resume admitted, but post-revert state could not be read"
		}
		return op.Observation{}, revertPostCommitError(err, revertClock, result.ResumeCommandID, resumeOutcome, apperr.KindDependency, public.CodeStoreFailed, msg)
	}
	state.Receipt = &result
	return state, nil
}

func (s *Operator) validateRevertRequest(ctx context.Context, tenant, actor uuid.UUID, req op.RevertRequest) (public.SessionID, error) {
	id, err := authorizedSessionID(ctx, tenant, actor, req.ConversationID)
	if err != nil {
		return public.SessionID{}, err
	}
	if req.ExpectedRevertClock < 0 {
		return public.SessionID{}, turncontrol.Invalid("expected_revert_clock", apperr.ViolationMinValue, "revert clock must be non-negative")
	}
	if req.TargetCommitIndex <= 0 {
		return public.SessionID{}, turncontrol.Invalid("target_commit_index", apperr.ViolationMinValue, "target commit index must be positive")
	}
	if err = s.requireStorage(); err != nil {
		return public.SessionID{}, err
	}
	return id, nil
}

// Only the transaction that reserved the command may rewind or dispatch a
// continuation. Replays must work even if the continuation is already active.
func (s *Operator) rewind(ctx context.Context, key store.TurnKey, actor uuid.UUID, req op.RevertRequest, execution string) (op.ControlReceipt, error) {
	intent := store.TurnControl{Intent: fmt.Sprintf("revert:%d:%t:%s", req.TargetCommitIndex, req.Resume, execution)}
	prior, err := s.lookupControl(ctx, key, req.CommandID)
	if err != nil {
		return op.ControlReceipt{}, err
	}
	if prior != nil {
		if prior.Result.Kind != turncontrol.CommandRevert || prior.Digest != intent.ControlIntent() {
			return op.ControlReceipt{}, turncontrol.Conflict()
		}
		return prior.Result, nil
	}
	if req.Resume && (s.turns == nil || s.enqueue == nil) {
		return op.ControlReceipt{}, coordinationUnavailable()
	}
	if err = s.ensureQueueIdle(ctx, key); err != nil {
		return op.ControlReceipt{}, err
	}
	result := op.ControlReceipt{
		CommandID: req.CommandID, Kind: turncontrol.CommandRevert, Status: "applied", RevertClock: &req.ExpectedRevertClock,
		CommitIndex: &req.TargetCommitIndex, ResultingRevertClock: new(req.ExpectedRevertClock + 1),
	}
	if req.Resume {
		result.ResumeCommandID = uuid.NewV7().String()
		result.ResumeStatus = "pending"
	}
	updated, err := s.commitRewind(ctx, key, req, result, intent.ControlIntent())
	if err != nil {
		return op.ControlReceipt{}, controlError(err)
	}
	if !req.Resume {
		return result, nil
	}
	var resumeErr error
	result.ResumeStatus, result.ResumeErrorCode, resumeErr = s.requestContinuation(ctx, key, actor, req.ConversationID, updated, result.ResumeCommandID)
	saveErr := s.saveDecision(ctx, key, result, "applied")
	if resumeErr != nil {
		if saveErr != nil {
			return result, errors.Join(resumeErr, saveErr)
		}
		return result, resumeErr
	}
	return result, saveErr
}

func (s *Operator) commitRewind(ctx context.Context, key store.TurnKey, req op.RevertRequest, result op.ControlReceipt, digest string) (domain.Session, error) {
	tenant, id := key.TenantID, key.SessionID
	var updated domain.Session
	err := s.pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		current, readErr := s.store.GetSession(txCtx, tx, tenant, id)
		if readErr != nil {
			return readErr
		}
		if current.TurnOpen {
			return apperr.New(apperr.KindConflict, public.CodeClockConflict, "cannot revert an active conversation")
		}
		if current.RevertClock != req.ExpectedRevertClock {
			return apperr.New(apperr.KindConflict, public.CodeClockConflict, "conversation history changed")
		}
		inserted, insertErr := s.store.ReserveControl(txCtx, tx, key, store.ControlRecord{
			Result: result, TurnClock: current.TurnClock, Digest: digest,
		})
		if insertErr != nil {
			return insertErr
		}
		if !inserted {
			return turncontrol.Conflict()
		}
		var revErr error
		updated, revErr = s.store.RevertTo(txCtx, tx, store.RevertToParams{
			TenantID:          tenant,
			SessionID:         id,
			Fence:             current.Fence(),
			TargetCommitIndex: req.TargetCommitIndex,
			AllowClosedTurn:   true,
			Now:               time.Now().UTC(),
		})
		return revErr
	})
	return updated, err
}

func (s *Operator) requestContinuation(
	ctx context.Context,
	key store.TurnKey,
	actor uuid.UUID,
	conversation string,
	updated domain.Session,
	id string,
) (string, string, error) {
	cmd, err := newSubmission(id, updated.TurnClock, &op.ResumeCommand{})
	if err != nil {
		return phaseFailed, public.CodeInvalidInput, revertPostCommitError(err, updated.RevertClock, id, "rejected", apperr.KindInternal, public.CodeInvalidInput, "conversation reverted, but resume request failed")
	}
	revision := updated.RevertClock
	cmd.managedRevertClock = &revision
	if err = cmd.encodeInput(turncontrol.Input{Command: cmd.command}); err != nil {
		return phaseFailed, public.CodeInvalidInput, revertPostCommitError(err, updated.RevertClock, id, "rejected", apperr.KindInternal, public.CodeInvalidInput, "conversation reverted, but resume request failed")
	}
	convUUID, _ := uuid.Parse(conversation)
	wake, err := s.admit(ctx, key, actor, convUUID, cmd)
	if err != nil {
		mapped := controlError(err)
		if isDefiniteRejection(mapped) {
			code := public.CodeClockConflict
			if ae, ok := errors.AsType[*apperr.Error](mapped); ok && ae.Code != "" {
				code = ae.Code
			}
			return phaseFailed, code, revertPostCommitError(mapped, updated.RevertClock, id, "rejected", apperr.KindConflict, public.CodeClockConflict, "conversation reverted, but resume was rejected")
		}
		return controlUnknown, public.CodeStoreFailed, revertPostCommitError(mapped, updated.RevertClock, id, "unknown", apperr.KindDependency, public.CodeStoreFailed, "conversation reverted, but resume outcome is unknown")
	}
	if wake {
		if wakeErr := turncontrol.Wake(ctx, s.enqueue, key, cmd.reason); wakeErr != nil {
			return controlQueued, public.CodeWakeupEnqueueFailed, revertPostCommitError(wakeErr, updated.RevertClock, id, "unknown", apperr.KindDependency, public.CodeWakeupEnqueueFailed, "conversation reverted, but resume wake failed")
		}
	}
	return statusAccepted, "", nil
}

func isDefiniteRejection(err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		return false
	}
	switch ae.Kind {
	case apperr.KindConflict, apperr.KindInvalidInput, apperr.KindPermissionDenied,
		apperr.KindPrecondition, apperr.KindResourceExhausted, apperr.KindNotFound:
		return true
	default:
		return false
	}
}

func revertPostCommitError(
	err error,
	revertClock int64,
	resumeMsgID string,
	resumeOutcome string,
	fallbackKind apperr.Kind,
	fallbackCode string,
	msg string,
) error {
	var base *apperr.Error
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		cp := *ae
		cp.Message = msg
		cp.Retryable = false
		cp.RetryAfter = 0
		base = &cp
	} else {
		base = apperr.Wrap(err, fallbackKind, fallbackCode, msg).WithRetryable(false)
	}
	out := base.WithField("revert_committed", true).WithField("revert_clock", revertClock)
	if resumeMsgID != "" {
		out = out.WithField("resume_message_id", resumeMsgID)
	}
	if resumeOutcome != "" {
		out = out.WithField("resume_outcome", resumeOutcome)
	}
	return out
}

// ForkConversation clones an idle owned conversation prefix into a new independent conversation.
func (s *Operator) ForkConversation(ctx context.Context, tenant, actor uuid.UUID, req op.ForkRequest) (op.ForkResult, error) {
	srcID, err := authorizedSessionID(ctx, tenant, actor, req.ConversationID)
	if err != nil {
		return op.ForkResult{}, err
	}
	targetConvRaw := req.TargetConversationID
	if targetConvRaw == "" {
		targetConvRaw = uuid.NewV7().String()
	}
	dstID, err := authorizedSessionID(ctx, tenant, actor, targetConvRaw)
	if err != nil {
		return op.ForkResult{}, err
	}
	if err = s.requireStorage(); err != nil {
		return op.ForkResult{}, err
	}
	srcConvUUID, _ := uuid.Parse(req.ConversationID)
	dstConvUUID, _ := uuid.Parse(targetConvRaw)
	srcKey := store.TurnKey{TenantID: tenant, SessionID: srcID}
	if err = s.ensureQueueIdle(ctx, srcKey); err != nil {
		return op.ForkResult{}, err
	}
	err = s.pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		_, forkErr := s.store.ForkConversation(txCtx, tx, store.ForkConversationParams{
			TenantID:             tenant,
			ActorID:              actor,
			SourceConversationID: srcConvUUID,
			SourceSessionID:      srcID,
			TargetConversationID: dstConvUUID,
			TargetSessionID:      dstID,
			ExpectedRevertClock:  req.ExpectedRevertClock,
			TargetCommitIndex:    req.TargetCommitIndex,
			Now:                  time.Now().UTC(),
		})
		return forkErr
	})
	if err != nil {
		return op.ForkResult{}, controlError(err)
	}
	o := observer{svc: s, tenant: tenant, actor: actor}
	state, err := o.snapshot(ctx, store.TurnKey{TenantID: tenant, SessionID: dstID}, dstConvUUID.String())
	if err != nil {
		return op.ForkResult{}, err
	}
	return op.ForkResult{ConversationID: dstConvUUID.String(), State: state}, nil
}

// CancelPendingInput removes one unconsumed queued user message from the active turn queue.
func (s *Operator) CancelPendingInput(ctx context.Context, tenant, actor uuid.UUID, conversation, message string) (bool, error) {
	key, id, err := s.target(ctx, tenant, actor, conversation, message)
	if err != nil {
		return false, err
	}
	view, err := s.turns.Inspect(ctx, key)
	if err != nil {
		return false, controlError(err)
	}
	for _, pending := range view.Pending {
		if pending.Scope != store.ScopeClient || pending.MessageID != id || pending.Corrupted {
			continue
		}
		in, isSystem, decErr := turncontrol.DecodeTurnControl(pending)
		if decErr != nil || isSystem || !in.IsInput() {
			return false, turncontrol.Conflict()
		}
		removed, remErr := s.turns.RemovePendingInput(ctx, key, pending)
		if remErr != nil {
			return false, controlError(remErr)
		}
		return removed, nil
	}
	return false, nil
}

// RenameConversation updates the custom display title of an owned conversation.
func (s *Operator) RenameConversation(ctx context.Context, tenant, actor uuid.UUID, conversation, title string) error {
	id, err := authorizedSessionID(ctx, tenant, actor, conversation)
	if err != nil {
		return err
	}
	if err = s.requireStorage(); err != nil {
		return err
	}
	convUUID, _ := uuid.Parse(conversation)
	return s.pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := s.store.RenameOwnedConversation(txCtx, tx, tenant, actor, convUUID, id, title, time.Now().UTC())
		return err
	})
}

// SetConversationArchived archives or unarchives an owned conversation.
func (s *Operator) SetConversationArchived(ctx context.Context, tenant, actor uuid.UUID, conversation string, archived bool) error {
	id, err := authorizedSessionID(ctx, tenant, actor, conversation)
	if err != nil {
		return err
	}
	if err = s.requireStorage(); err != nil {
		return err
	}
	convUUID, _ := uuid.Parse(conversation)
	return s.pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		return s.store.SetConversationArchived(txCtx, tx, tenant, actor, convUUID, id, archived, time.Now().UTC())
	})
}

// DeleteConversation permanently removes an idle owned conversation.
func (s *Operator) DeleteConversation(ctx context.Context, tenant, actor uuid.UUID, conversation string) error {
	id, err := authorizedSessionID(ctx, tenant, actor, conversation)
	if err != nil {
		return err
	}
	if err = s.requireStorage(); err != nil {
		return err
	}
	key := store.TurnKey{TenantID: tenant, SessionID: id}
	if err = s.ensureQueueIdle(ctx, key); err != nil {
		return err
	}
	convUUID, _ := uuid.Parse(conversation)
	return s.pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		return s.store.DeleteIdleOwnedConversation(txCtx, tx, tenant, actor, convUUID, id)
	})
}

func (s *Operator) ensureQueueIdle(ctx context.Context, key store.TurnKey) error {
	if s.turns == nil {
		return nil
	}
	view, err := s.turns.Inspect(ctx, key)
	if err != nil {
		return controlError(err)
	}
	if view.Active() {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "conversation has active work in progress")
	}
	return nil
}
