package sessionoperator

import (
	"context"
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

// RevertConversation rewinds an idle owned conversation to TargetCommitIndex.
func (s *Operator) RevertConversation(ctx context.Context, tenant, actor uuid.UUID, req op.RevertRequest) (op.Observation, error) {
	id, err := authorizedSessionID(ctx, tenant, actor, req.ConversationID)
	if err != nil {
		return op.Observation{}, err
	}
	if req.ExpectedRevertClock < 0 {
		return op.Observation{}, turncontrol.Invalid("expected_revert_clock", apperr.ViolationMinValue, "revert clock must be non-negative")
	}
	if req.TargetCommitIndex <= 0 {
		return op.Observation{}, turncontrol.Invalid("target_commit_index", apperr.ViolationMinValue, "target commit index must be positive")
	}
	if err = s.requireStorage(); err != nil {
		return op.Observation{}, err
	}
	key := store.TurnKey{TenantID: tenant, SessionID: id}
	if err = s.ensureQueueIdle(ctx, key); err != nil {
		return op.Observation{}, err
	}
	var updated domain.Session
	err = s.pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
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
	if err != nil {
		return op.Observation{}, controlError(err)
	}
	if req.Resume && s.turns != nil && s.enqueue != nil {
		_, _ = s.SubmitControl(ctx, op.Submission{
			TenantID:          tenant,
			ActorID:           actor,
			ConversationID:    req.ConversationID,
			MessageID:         uuid.NewV7().String(),
			ExpectedTurnClock: updated.TurnClock,
			Action:            &op.ResumeCommand{},
		})
	}
	o := observer{svc: s, tenant: tenant, actor: actor}
	return o.snapshot(ctx, key, req.ConversationID)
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
		return s.store.RenameOwnedConversation(txCtx, tx, tenant, actor, convUUID, id, title, time.Now().UTC())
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
