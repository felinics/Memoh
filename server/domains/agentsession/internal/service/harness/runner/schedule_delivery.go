package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var errScheduleDeferred = errors.New("chat: schedule delivery deferred until pending tools settle")

func scheduleDeliveryCommits(d store.ScheduleDelivery) []store.CommitInput {
	meta, _ := json.Marshal(struct {
		Description string    `json:"description,omitzero"`
		DueAt       time.Time `json:"due_at,omitzero"`
		FireSeq     int64     `json:"fire_seq,omitzero"`
	}{
		Description: d.Description,
		DueAt:       d.DueAt.UTC(),
		FireSeq:     d.Sequence,
	})
	return []store.CommitInput{{
		SourceEventID: d.SourceID(),
		Payload: domain.SchedulePayload{
			ScheduleID:  d.ID.String(),
			Description: d.Description,
			Message:     d.Message,
			Metadata:    meta,
		},
	}}
}

func hasOrdinaryPendingTool(calls []domain.PendingToolCall) bool {
	return slices.ContainsFunc(calls, func(call domain.PendingToolCall) bool {
		return !call.IsAwaitCall()
	})
}

func (t *turn) startScheduleDelivery(ctx context.Context, head store.TurnControl, ctrl turncontrol.ScheduleDeliveryControl) (bool, error) {
	baseline, sess, _, err := t.loadSystemControlBaseline(ctx)
	if err != nil {
		return false, err
	}
	if !baseline.Exists {
		return false, t.retireSystemHead(ctx, baseline, head, false, false)
	}
	// Redis may have lost the current message while a customer turn is still
	// open in PostgreSQL. Yield the head for redelivery, not immediate handoff.
	if customerTurnOpen(sess) {
		return false, t.retireSystemHead(ctx, baseline, head, true, false)
	}
	t.session = sess
	if t.turns != nil {
		if err = t.turns.VerifyRunning(ctx, t.lease); errors.Is(err, context.Canceled) {
			return false, t.resumeParkedCancel(ctx)
		}
		if err != nil {
			return false, err
		}
	}
	settledWaits, err := t.commitScheduleDeliveryStartTx(ctx, baseline, ctrl)
	if errors.Is(err, errScheduleDeferred) {
		return false, t.retireSystemHead(ctx, baseline, head, true, false)
	}
	if err != nil {
		return false, err
	}
	t.deleteWaitListeners(ctx, settledWaits...)
	return t.finalizeSystemControlStart(ctx, head)
}

func (t *turn) commitScheduleDeliveryStartTx(
	ctx context.Context,
	baseline store.SessionBaseline,
	ctrl turncontrol.ScheduleDeliveryControl,
) ([]domain.PendingToolCall, error) {
	key := t.lease.TurnKey
	var settledWaits []domain.PendingToolCall
	err := t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		locked, lockErr := t.store.WithLease("").LockSessionStateMatchingBaseline(txCtx, tx, key.TenantID, key.SessionID, baseline)
		if lockErr != nil {
			return lockErr
		}
		t.recordBaseline(locked.Session)
		var applyErr error
		settledWaits, applyErr = t.commitScheduleDeliveryLocked(txCtx, tx, locked, baseline, ctrl)
		return applyErr
	})
	return settledWaits, err
}

func (t *turn) commitScheduleDeliveryLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	baseline store.SessionBaseline,
	ctrl turncontrol.ScheduleDeliveryControl,
) ([]domain.PendingToolCall, error) {
	current := locked.Session
	if customerTurnOpen(current) {
		return nil, errScheduleDeferred
	}
	latest, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, current)
	if err != nil {
		return nil, err
	}
	safe := latest.AtSafePoint()
	delivery, ready, err := t.loadRunnableScheduleDeliveryLocked(ctx, tx, current, ctrl)
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, t.reconcileMissingScheduleDeliveryLocked(ctx, tx, locked, baseline, safe)
	}
	return t.openWithScheduleDeliveryLocked(ctx, tx, locked, baseline, safe, delivery)
}

func (t *turn) loadRunnableScheduleDeliveryLocked(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	ctrl turncontrol.ScheduleDeliveryControl,
) (store.ScheduleDelivery, bool, error) {
	delivery, found, err := t.store.GetScheduleDelivery(ctx, tx, current.TenantID, current.ID, ctrl.ScheduleID, ctrl.FireSeq)
	if err != nil || !found {
		return store.ScheduleDelivery{}, false, err
	}
	if delivery.TargetRevertClock != current.RevertClock {
		return store.ScheduleDelivery{}, false, t.store.DeleteScheduleDelivery(ctx, tx, current.TenantID, current.ID, ctrl.ScheduleID, ctrl.FireSeq)
	}
	_, committed, err := t.store.FindInput(ctx, tx, current.TenantID, current.ID, delivery.SourceID())
	if err != nil {
		return store.ScheduleDelivery{}, false, err
	}
	if committed {
		return store.ScheduleDelivery{}, false, t.store.DeleteScheduleDelivery(ctx, tx, current.TenantID, current.ID, ctrl.ScheduleID, ctrl.FireSeq)
	}
	return delivery, true, nil
}

func (t *turn) openWithScheduleDeliveryLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	baseline store.SessionBaseline,
	safe domain.AgentState,
	delivery store.ScheduleDelivery,
) ([]domain.PendingToolCall, error) {
	current := locked.Session
	mode := store.TurnOpenModeSystemStart
	if current.TurnOpen {
		mode = store.TurnOpenModeSystemTakeover
	}
	commits := scheduleDeliveryCommits(delivery)
	separateInput := needsInputSettlement(current, safe)
	opening := commits
	if separateInput {
		opening = nil
	}
	var err error
	t.session, err = t.store.BeginTurnAndAppendLocked(ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash, mode, safe.PendingCalls, opening, time.Time{})
	if err != nil {
		return nil, err
	}
	var settledWaits []domain.PendingToolCall
	if separateInput {
		var index int64
		settledWaits, index, err = statemachine.AppendInputTx(ctx, tx, t.store, t.session, commits)
		if err != nil {
			return nil, err
		}
		t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = index, index
	}
	if err = t.store.DeleteScheduleDelivery(ctx, tx, current.TenantID, current.ID, delivery.ID, delivery.Sequence); err != nil {
		return nil, err
	}
	if hasOrdinaryPendingTool(safe.PendingCalls) {
		t.recovering = true
		t.knownState = nil
	} else {
		t.knownState = &domain.AgentState{Stage: domain.StateStageUserMessage}
	}
	return settledWaits, nil
}

func (t *turn) reconcileMissingScheduleDeliveryLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	baseline store.SessionBaseline,
	safe domain.AgentState,
) error {
	current := locked.Session
	if current.TurnOpen && current.SystemOriginTurnClock != nil && !turncontrol.Completed(safe) {
		var err error
		t.session, err = t.store.BeginTurnAndAppendLocked(ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash, store.TurnOpenModeSystemTakeover, safe.PendingCalls, nil, time.Time{})
		if err != nil {
			return err
		}
		t.recovering = true
		return nil
	}
	if current.TurnOpen {
		return t.closeIfTurnOpen(ctx, tx)
	}
	claimed, err := t.store.ClaimSessionLeaseLocked(ctx, tx, current)
	if err == nil {
		t.session = claimed
	}
	return err
}

func (t *turn) consumeScheduleDelivery(ctx context.Context, c store.TurnControl, ctrl turncontrol.ScheduleDeliveryControl) error {
	var (
		settledAwaits []domain.PendingToolCall
		commitIndex   int64
		appended      bool
	)
	err := t.locked(ctx, func(txCtx context.Context, tx db.Tx, current domain.Session) error {
		settledAwaits = nil
		commitIndex = 0
		appended = false
		delivery, found, readErr := t.store.GetScheduleDelivery(txCtx, tx, current.TenantID, current.ID, ctrl.ScheduleID, ctrl.FireSeq)
		if readErr != nil || !found {
			return readErr
		}
		if delivery.TargetRevertClock != current.RevertClock {
			return t.store.DeleteScheduleDelivery(txCtx, tx, current.TenantID, current.ID, ctrl.ScheduleID, ctrl.FireSeq)
		}
		if _, committed, findErr := t.store.FindInput(txCtx, tx, current.TenantID, current.ID, delivery.SourceID()); findErr != nil {
			return findErr
		} else if committed {
			return t.store.DeleteScheduleDelivery(txCtx, tx, current.TenantID, current.ID, ctrl.ScheduleID, ctrl.FireSeq)
		}
		var appendErr error
		settledAwaits, commitIndex, appendErr = statemachine.AppendInputTx(txCtx, tx, t.store, current, scheduleDeliveryCommits(delivery))
		if appendErr != nil {
			return appendErr
		}
		if delErr := t.store.DeleteScheduleDelivery(txCtx, tx, current.TenantID, current.ID, ctrl.ScheduleID, ctrl.FireSeq); delErr != nil {
			return delErr
		}
		t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = commitIndex, commitIndex
		appended = true
		return nil
	})
	if err != nil {
		return handoff{err}
	}
	if appended {
		t.deleteWaitListeners(ctx, settledAwaits...)
		if err := t.emitInterruptedAwaits(ctx, settledAwaits, commitIndex); err != nil {
			return handoff{err}
		}
		t.recovering = false
	}
	if err := t.consumeReceipt(ctx, c, ""); err != nil {
		return err
	}
	if appended {
		return t.notifyProgress(ctx)
	}
	return nil
}
