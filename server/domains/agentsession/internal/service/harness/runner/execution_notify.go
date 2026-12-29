package runner

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var errExecutionNoticeRetryable = errors.New("chat: background execution inspection retryable")

func (t *turn) startExecutionUpdated(ctx context.Context, head store.TurnControl, ctrl turncontrol.ExecutionUpdatedControl) (bool, error) {
	baseline, sess, state, err := t.loadSystemControlBaseline(ctx)
	if err != nil {
		return false, err
	}
	if !baseline.Exists {
		return false, t.retireSystemHead(ctx, baseline, head, false, false)
	}
	if customerTurnOpen(sess) {
		return false, t.retireSystemHead(ctx, baseline, head, true, false)
	}
	t.session = sess
	origin, actionable, err := t.checkExecutionNoticeActionable(ctx, sess, state, ctrl)
	if err != nil {
		return false, err
	}
	if !actionable {
		return t.retireOrRecoverSystemTurn(ctx, baseline, state.PendingCalls, head)
	}
	payload, ready, err := t.inspectExecutionNotice(ctx, origin)
	if err != nil {
		if errors.Is(err, errExecutionNoticeRetryable) {
			return false, t.retireSystemHead(ctx, baseline, head, true, false)
		}
		return false, err
	}
	if !ready {
		return t.retireOrRecoverSystemTurn(ctx, baseline, state.PendingCalls, head)
	}
	if t.turns != nil {
		if err = t.turns.VerifyRunning(ctx, t.lease); errors.Is(err, context.Canceled) {
			return false, t.resumeParkedCancel(ctx)
		}
		if err != nil {
			return false, err
		}
	}
	settledAwaits, err := t.commitExecutionUpdatedStartTx(ctx, baseline, origin, payload)
	if err != nil {
		return false, err
	}
	t.deleteWaitListeners(ctx, settledAwaits...)
	return t.finalizeSystemControlStart(ctx, head)
}

func (t *turn) retireOrRecoverSystemTurn(
	ctx context.Context,
	baseline store.SessionBaseline,
	pending []domain.PendingToolCall,
	head store.TurnControl,
) (bool, error) {
	if !baseline.TurnOpen {
		return false, t.retireSystemHead(ctx, baseline, head, false, false)
	}
	if recoverErr := t.recoverSystemTurnTx(ctx, baseline, pending); recoverErr != nil {
		return false, recoverErr
	}
	return t.finalizeSystemControlStart(ctx, head)
}

func (t *turn) consumeExecutionUpdated(ctx context.Context, c store.TurnControl, ctrl turncontrol.ExecutionUpdatedControl, state domain.AgentState) error {
	origin, actionable, err := t.checkExecutionNoticeActionable(ctx, t.session, state, ctrl)
	if err != nil {
		return handoff{err}
	}
	if !actionable {
		return t.consumeReceipt(ctx, c, "")
	}
	payload, ready, err := t.inspectExecutionNotice(ctx, origin)
	if err != nil {
		if errors.Is(err, errExecutionNoticeRetryable) && t.turns != nil {
			return t.removeEntry(ctx, c, func(entry store.TurnControl) error {
				_, deferErr := t.turns.DeferSystemControl(ctx, t.lease, store.DeferSystemControlParams{
					Control: entry, ExpectedCurrent: t.messageID,
				})
				return deferErr
			})
		}
		return handoff{err}
	}
	if !ready {
		return t.consumeReceipt(ctx, c, "")
	}
	var (
		settledAwaits []domain.PendingToolCall
		commitIndex   int64
		committed     bool
	)
	err = t.locked(ctx, func(txCtx context.Context, tx db.Tx, current domain.Session) error {
		var commitErr error
		settledAwaits, commitIndex, committed, commitErr = t.appendExecutionUpdatedLocked(txCtx, tx, current, origin, payload)
		return commitErr
	})
	if err != nil {
		return handoff{err}
	}
	if committed {
		t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = commitIndex, commitIndex
		t.deleteWaitListeners(ctx, settledAwaits...)
		if err := t.emitExecutionInterruptedAwaits(ctx, settledAwaits, commitIndex); err != nil {
			return handoff{err}
		}
	}
	if err := t.consumeReceipt(ctx, c, ""); err != nil {
		return err
	}
	return t.notifyProgress(ctx)
}

func (t *turn) checkExecutionNoticeActionable(
	ctx context.Context,
	sess domain.Session,
	state domain.AgentState,
	ctrl turncontrol.ExecutionUpdatedControl,
) (store.ExecutionOwner, bool, error) {
	if t.workspaceOperations == nil {
		return store.ExecutionOwner{}, false, nil
	}
	if hasPendingExecution(state.PendingCalls, ctrl.WorkspaceID, ctrl.ExecutionID) {
		return store.ExecutionOwner{}, false, nil
	}
	var (
		origin   store.ExecutionOwner
		found    bool
		absorbed bool
	)
	err := t.pool.WithinTenantRead(ctx, sess.TenantID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		live, readErr := t.store.GetSession(rCtx, r, sess.TenantID, sess.ID)
		if readErr != nil {
			return readErr
		}
		origin, found, readErr = t.store.FindSessionExecutionOrigin(rCtx, r, live, ctrl.WorkspaceID, ctrl.ExecutionID)
		if readErr != nil || !found || !origin.NotifyOnExit || origin.InstanceID != ctrl.InstanceID || origin.DispatchID != ctrl.DispatchID {
			return readErr
		}
		absorbed, readErr = t.store.IsExecutionNotifiedOrTerminal(rCtx, r, live, origin.CommitIndex, origin.InstanceID, origin.ExecutionID)
		return readErr
	})
	if err != nil {
		return store.ExecutionOwner{}, false, err
	}
	if !found || !origin.NotifyOnExit || origin.InstanceID != ctrl.InstanceID || origin.DispatchID != ctrl.DispatchID || absorbed {
		return store.ExecutionOwner{}, false, nil
	}
	return origin, true, nil
}

func hasPendingExecution(calls []domain.PendingToolCall, workspaceID, executionID string) bool {
	termEventID := "terminal:" + executionID + ":exited"
	return slices.ContainsFunc(calls, func(call domain.PendingToolCall) bool {
		if call.WorkspaceID == workspaceID && call.ExecutionID == executionID {
			return true
		}
		if call.IsEventAwait() {
			meta, err := domain.ExtractAwaitMeta(call)
			return err == nil && slices.Contains(meta.EventIDs, termEventID)
		}
		return false
	})
}

func (t *turn) clearExecutionIntentOwnerNotifyTx(ctx context.Context, tx db.Tx, executionID string) error {
	evID, err := eventbuspub.TerminalExited(executionID)
	if err == nil {
		requirePublish := t.events != nil && t.events.DynamicEnabled()
		return t.store.ClearDynamicEventIntentOwnerNotify(ctx, tx, t.lease.TenantID, evID.String(), requirePublish, time.Time{})
	}
	return nil
}

func (t *turn) inspectExecutionNotice(ctx context.Context, origin store.ExecutionOwner) (domain.ExecutionUpdatedPayload, bool, error) {
	if t.turns != nil {
		if err := t.turns.VerifyRunning(ctx, t.lease); err != nil {
			return domain.ExecutionUpdatedPayload{}, false, err
		}
	}
	req, ok := t.executionNoticeRequest(origin)
	if !ok {
		return domain.ExecutionUpdatedPayload{}, false, nil
	}
	result, err := t.workspaceOperations.InspectExecution(ctx, req)
	if ctx.Err() != nil {
		return domain.ExecutionUpdatedPayload{}, false, ctx.Err()
	}
	if err != nil {
		return domain.ExecutionUpdatedPayload{}, false, classifyExecutionInspectError(err)
	}
	if !isTerminalExecutionEvidence(result, req.ExecutionID) {
		return domain.ExecutionUpdatedPayload{}, false, nil
	}
	return domain.ExecutionUpdatedPayload{
		WorkspaceID: origin.WorkspaceID,
		ExecutionID: origin.ExecutionID,
		Name:        origin.Name,
		Status:      result.Phase.String(),
		ExitCode:    result.ExitCode,
		Signal:      result.Signal,
	}, true, nil
}

func (t *turn) executionNoticeRequest(origin store.ExecutionOwner) (public.ExecutionRequest, bool) {
	wsID, wsErr := workspace.ParseWorkspaceID(origin.WorkspaceID)
	execID, execErr := workspace.ParseExecutionID(origin.ExecutionID)
	if wsErr != nil || execErr != nil {
		return public.ExecutionRequest{}, false
	}
	inv := public.Invocation{
		TenantID:    t.session.TenantID,
		SessionID:   t.session.ID,
		WorkspaceID: wsID,
		InstanceID:  origin.InstanceID,
		DispatchID:  origin.DispatchID,
		WorkerFence: t.lease.WorkerFence(),
	}
	req := public.ExecutionRequest{Invocation: inv, ExecutionID: execID}
	return req, req.Valid()
}

func classifyExecutionInspectError(err error) error {
	if ae, ok := errors.AsType[*apperr.Error](err); ok &&
		(ae.Kind == apperr.KindPermissionDenied || ae.Kind == apperr.KindNotFound || ae.Kind == apperr.KindInvalidInput) {
		return nil
	}
	return errExecutionNoticeRetryable
}

func isTerminalExecutionEvidence(result public.ExecutionResult, execID workspace.ExecutionID) bool {
	if result.ExecutionID != execID || !result.HasValidExitEvidence() {
		return false
	}
	return result.Phase == workspace.ExecutionPhaseFinished || result.Phase == workspace.ExecutionPhaseOutcomeUnknown
}

func (t *turn) recoverSystemTurnTx(ctx context.Context, baseline store.SessionBaseline, expected []domain.PendingToolCall) error {
	key := t.lease.TurnKey
	return t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		locked, lockErr := t.store.WithLease("").LockSessionStateMatchingBaseline(txCtx, tx, key.TenantID, key.SessionID, baseline)
		if lockErr != nil {
			return lockErr
		}
		t.recordBaseline(locked.Session)
		latest, err := turncontrol.StateAtHeadLocked(txCtx, t.store, tx, locked.Session)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(latest.PendingCalls, expected, domain.PendingToolCall.Equal) {
			return store.ErrTurnLeaseLost
		}
		if locked.Session.SystemOriginTurnClock == nil {
			return turncontrol.Conflict()
		}
		if turncontrol.Completed(latest.AtSafePoint()) {
			t.session = locked.Session
			return t.closeIfTurnOpen(txCtx, tx)
		}
		t.session, err = t.store.BeginTurnAndAppendLocked(
			txCtx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash,
			store.TurnOpenModeSystemTakeover, latest.PendingCalls, nil, time.Time{},
		)
		if err != nil {
			return err
		}
		t.recovering = true
		return nil
	})
}

func (t *turn) commitExecutionUpdatedStartTx(
	ctx context.Context,
	baseline store.SessionBaseline,
	origin store.ExecutionOwner,
	payload domain.ExecutionUpdatedPayload,
) ([]domain.PendingToolCall, error) {
	key := t.lease.TurnKey
	var settledAwaits []domain.PendingToolCall
	err := t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		locked, lockErr := t.store.WithLease("").LockSessionStateMatchingBaseline(txCtx, tx, key.TenantID, key.SessionID, baseline)
		if lockErr != nil {
			return lockErr
		}
		t.recordBaseline(locked.Session)
		var txErr error
		settledAwaits, txErr = t.commitExecutionUpdatedLocked(txCtx, tx, locked, baseline, origin, payload)
		return txErr
	})
	return settledAwaits, err
}

func (t *turn) commitExecutionUpdatedLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	baseline store.SessionBaseline,
	origin store.ExecutionOwner,
	payload domain.ExecutionUpdatedPayload,
) ([]domain.PendingToolCall, error) {
	current := locked.Session
	latest, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, current)
	if err != nil {
		return nil, err
	}
	mode, err := systemTurnOpenMode(current)
	if err != nil {
		return nil, err
	}
	stillNeeded, err := t.executionNoticeStillNeededLocked(ctx, tx, current, latest.PendingCalls, origin)
	if err != nil || !stillNeeded {
		t.session = current
		return nil, err
	}
	commit := store.CommitInput{
		SourceEventID: domain.ExecutionExitSourceID(origin.ExecutionID),
		Payload:       payload,
	}
	if !isParkableAwaitState(latest.AtSafePoint()) {
		t.session, err = t.store.BeginTurnAndAppendLocked(
			ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash,
			mode, latest.PendingCalls, []store.CommitInput{commit}, time.Time{},
		)
		if err == nil {
			err = t.clearExecutionIntentOwnerNotifyTx(ctx, tx, origin.ExecutionID)
		}
		return nil, err
	}
	t.session, err = t.store.BeginTurnAndAppendLocked(
		ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash,
		mode, latest.PendingCalls, nil, time.Time{},
	)
	if err != nil {
		return nil, err
	}
	waits, idx, err := t.settleParkedAwaitsForExecutionTx(ctx, tx, t.session, latest.PendingCalls, commit)
	if err != nil {
		return nil, err
	}
	if err = t.clearExecutionIntentOwnerNotifyTx(ctx, tx, origin.ExecutionID); err != nil {
		return nil, err
	}
	t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = idx, idx
	return waits, nil
}

func systemTurnOpenMode(current domain.Session) (store.TurnOpenMode, error) {
	if !current.TurnOpen {
		return store.TurnOpenModeSystemStart, nil
	}
	if current.SystemOriginTurnClock == nil {
		return "", turncontrol.Conflict()
	}
	return store.TurnOpenModeSystemTakeover, nil
}

func (t *turn) executionNoticeStillNeededLocked(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	pending []domain.PendingToolCall,
	origin store.ExecutionOwner,
) (bool, error) {
	stillOrigin, found, err := t.store.FindSessionExecutionOrigin(ctx, tx, current, origin.WorkspaceID, origin.ExecutionID)
	if err != nil {
		return false, err
	}
	if !found || !stillOrigin.NotifyOnExit || stillOrigin.InstanceID != origin.InstanceID || stillOrigin.DispatchID != origin.DispatchID ||
		hasPendingExecution(pending, origin.WorkspaceID, origin.ExecutionID) {
		return false, nil
	}
	absorbed, err := t.store.IsExecutionNotifiedOrTerminal(ctx, tx, current, stillOrigin.CommitIndex, stillOrigin.InstanceID, stillOrigin.ExecutionID)
	return !absorbed, err
}

func (t *turn) appendExecutionUpdatedLocked(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	origin store.ExecutionOwner,
	payload domain.ExecutionUpdatedPayload,
) ([]domain.PendingToolCall, int64, bool, error) {
	latest, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, current)
	if err != nil {
		return nil, 0, false, err
	}
	stillOrigin, found, err := t.store.FindSessionExecutionOrigin(ctx, tx, current, origin.WorkspaceID, origin.ExecutionID)
	if err != nil {
		return nil, 0, false, err
	}
	if !found || !stillOrigin.NotifyOnExit || stillOrigin.InstanceID != origin.InstanceID || stillOrigin.DispatchID != origin.DispatchID ||
		hasPendingExecution(latest.PendingCalls, origin.WorkspaceID, origin.ExecutionID) {
		return nil, current.HeadCommitIndex, false, nil
	}
	absorbed, err := t.store.IsExecutionNotifiedOrTerminal(ctx, tx, current, stillOrigin.CommitIndex, stillOrigin.InstanceID, stillOrigin.ExecutionID)
	if err != nil || absorbed {
		return nil, current.HeadCommitIndex, false, err
	}
	commit := store.CommitInput{
		SourceEventID: domain.ExecutionExitSourceID(origin.ExecutionID),
		Payload:       payload,
	}
	if isParkableAwaitState(latest.AtSafePoint()) {
		waits, idx, settleErr := t.settleParkedAwaitsForExecutionTx(ctx, tx, current, latest.PendingCalls, commit)
		if settleErr == nil {
			settleErr = t.clearExecutionIntentOwnerNotifyTx(ctx, tx, origin.ExecutionID)
		}
		return waits, idx, settleErr == nil, settleErr
	}
	res, err := t.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID:               current.TenantID,
		SessionID:              current.ID,
		Fence:                  current.Fence(),
		ExpectedMainTrackIndex: &current.MainTrackCommitIndex,
		Commits:                []store.CommitInput{commit},
	})
	if err != nil {
		return nil, 0, false, err
	}
	if err = t.clearExecutionIntentOwnerNotifyTx(ctx, tx, origin.ExecutionID); err != nil {
		return nil, 0, false, err
	}
	return nil, res.CommitIndex, !res.AlreadyCommitted, nil
}

func (t *turn) settleParkedAwaitsForExecutionTx(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	calls []domain.PendingToolCall,
	trailing store.CommitInput,
) ([]domain.PendingToolCall, int64, error) {
	settledAt, err := awaitClock(ctx, t.store, tx, t.now)
	if err != nil {
		return nil, 0, err
	}
	settlements := make([]store.PendingToolSettlement, len(calls))
	for i, call := range calls {
		meta, _ := domain.ExtractAwaitMeta(call)
		settlements[i] = store.PendingToolSettlement{
			ExpectedCall:   call,
			Result:         domain.AwaitInterruptedByExecutionResult(meta, settledAt),
			SettlementKind: domain.SettlementInterrupted,
		}
	}
	res, err := t.store.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
		TenantID:               current.TenantID,
		SessionID:              current.ID,
		Fence:                  current.Fence(),
		ExpectedMainTrackIndex: &current.MainTrackCommitIndex,
		Settlements:            settlements,
		TrailingCommits:        []store.CommitInput{trailing},
		Now:                    settledAt,
	})
	if err != nil {
		return nil, 0, err
	}
	if res.AlreadyCommitted {
		return nil, res.CommitIndex, nil
	}
	return calls, res.CommitIndex, nil
}

func (t *turn) emitExecutionInterruptedAwaits(ctx context.Context, calls []domain.PendingToolCall, commitIndex int64) error {
	for _, call := range calls {
		visible := turnview.VisibleSettledCall(call, domain.ToolResult{
			IsError: true,
			Output:  []byte(`"Await interrupted by background script completion."`),
		})
		if err := t.emit(ctx, op.Event{RequestIndex: t.toolRequestIndex(), CommitIndex: commitIndex, Content: visible}); err != nil {
			return err
		}
	}
	return nil
}
