package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var errSubagentNotifyDeferred = errors.New("chat: subagent notification deferred until customer turn or pending tools settle")

type subagentInputResult struct {
	waits       []domain.PendingToolCall
	settlements []store.PendingToolSettlement
	index       int64
}

func decodeSubagentNotificationCommit(notif domain.SubagentNotification) (store.CommitInput, bool, error) {
	var ct domain.CommitType
	switch notif.Kind {
	case domain.SubagentNotificationKindCreated:
		ct = domain.CommitTypeIndexEventNoSteerSubagentCreated
	case domain.SubagentNotificationKindCompleted:
		ct = domain.CommitTypeIndexEventSteerSubagentCompleted
	case domain.SubagentNotificationKindAsk:
		ct = domain.CommitTypeIndexEventSteerSubagentAsk
	default:
		return store.CommitInput{}, false, errors.New("unsupported subagent notification kind")
	}
	payload, err := domain.UnmarshalCommitPayload(ct, notif.Payload)
	if err != nil {
		return store.CommitInput{}, false, err
	}
	return store.CommitInput{
		SourceEventID: notif.SourceEventID,
		Payload:       payload,
	}, ct.IsIndexEventSteer(), nil
}

func (t *turn) startSubagentNotification(
	ctx context.Context,
	head store.TurnControl,
	ctrl turncontrol.SubagentNotificationControl,
) (bool, error) {
	baseline, sess, _, err := t.loadSystemControlBaseline(ctx)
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
	if t.turns != nil {
		if err = t.turns.VerifyRunning(ctx, t.lease); errors.Is(err, context.Canceled) {
			return false, t.resumeParkedCancel(ctx)
		}
		if err != nil {
			return false, err
		}
	}
	settledWaits, openedTurn, err := t.commitSubagentNotificationStartTx(ctx, baseline, ctrl)
	if errors.Is(err, errSubagentNotifyDeferred) {
		return false, t.retireSystemHead(ctx, baseline, head, true, false)
	}
	if err != nil {
		return false, err
	}
	t.deleteWaitListeners(ctx, settledWaits...)
	if !openedTurn {
		if notifyErr := t.notifyProgress(ctx); notifyErr != nil {
			return false, notifyErr
		}
		return false, t.releaseSilentSystem(ctx, head, "")
	}
	return t.finalizeSystemControlStart(ctx, head)
}

func (t *turn) commitSubagentNotificationStartTx(
	ctx context.Context,
	baseline store.SessionBaseline,
	ctrl turncontrol.SubagentNotificationControl,
) ([]domain.PendingToolCall, bool, error) {
	key := t.lease.TurnKey
	var (
		settledWaits []domain.PendingToolCall
		openedTurn   bool
	)
	err := t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		locked, lockErr := t.store.WithLease("").LockSessionStateMatchingBaseline(txCtx, tx, key.TenantID, key.SessionID, baseline)
		if lockErr != nil {
			return lockErr
		}
		t.recordBaseline(locked.Session)
		var applyErr error
		settledWaits, openedTurn, applyErr = t.commitSubagentNotificationLocked(txCtx, tx, locked, baseline, ctrl)
		return applyErr
	})
	return settledWaits, openedTurn, err
}

func (t *turn) populateSubagentPrefix(ctx context.Context, view *domain.AgentContextPrefix) {
	if t == nil || view == nil {
		return
	}
	if t.session.Title != "" && view.SessionName == "" {
		view.SessionName = t.session.Title
	}
	if t.session.SessionType != domain.SessionTypeSubagent && t.session.ParentSessionID == nil {
		return
	}
	view.Subagent = domain.SubagentContext{
		IsSubagent: true,
		ChildName:  t.session.Title,
	}
	sub := &view.Subagent
	if t.session.ConversationID != uuid.Nil() {
		sub.ConversationID = t.session.ConversationID.String()
	}
	h := t.sessionHierarchy(ctx)
	if h == nil {
		return
	}
	if h.Title != "" {
		sub.ChildName = h.Title
		if view.SessionName == "" {
			view.SessionName = h.Title
		}
	}
	if h.ConversationID != nil {
		sub.ConversationID = h.ConversationID.String()
	}
	if h.ParentConversationID != nil {
		sub.ParentConversationID = h.ParentConversationID.String()
	}
	if h.RootConversationID != nil {
		sub.RootConversationID = h.RootConversationID.String()
	}
}

func (t *turn) sessionHierarchy(ctx context.Context) *store.SessionHierarchy {
	if t.hierarchyLoaded || t.pool == nil || t.store == nil {
		return t.hierarchy
	}
	t.hierarchyLoaded = true
	var h store.SessionHierarchy
	err := t.pool.WithinTenantRead(ctx, t.session.TenantID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		h, readErr = t.store.GetSessionHierarchy(rCtx, r, t.session.TenantID, t.session.ID)
		return readErr
	})
	if err == nil {
		t.hierarchy = &h
	}
	return t.hierarchy
}

func (t *turn) isSubagentNotificationStillActionable(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	payload domain.CommitPayload,
) (bool, error) {
	ask, ok := payload.(domain.SubagentAskPayload)
	if !ok {
		return true, nil
	}
	child, err := t.store.GetSession(ctx, tx, current.TenantID, ask.SubagentID)
	if turncontrol.MissingSession(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if child.RevertClock != ask.ExpectedEpoch {
		return false, nil
	}
	snap, err := t.store.AskSnapshot(ctx, tx, child)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(snap.Entries, func(e domain.AskUserEntry) bool {
		return e.AskID == ask.AskID && e.Status == domain.AskUserStatusPending
	}), nil
}

func subagentCompletionWaits(safe domain.AgentState, payload domain.CommitPayload) []pendingWait {
	comp, ok := payload.(domain.SubagentCompletedPayload)
	if !ok || comp.CompletionEventID == "" || !isParkableAwaitState(safe) {
		return nil
	}
	event := &domain.DynamicEvent{EventID: comp.CompletionEventID}
	waits := make([]pendingWait, len(safe.PendingCalls))
	matched := false
	for i, call := range safe.PendingCalls {
		meta, err := domain.ExtractAwaitMeta(call)
		waits[i] = pendingWait{call: call, meta: meta}
		if err == nil && call.IsEventAwait() && slices.Contains(meta.EventIDs, event.EventID) {
			waits[i].event = event
			matched = true
		}
	}
	if !matched {
		return nil
	}
	event.Payload, _ = json.Marshal(struct {
		SubagentID          string                   `json:"subagent_id"`
		ChildConversationID string                   `json:"child_conversation_id,omitzero"`
		ChildName           string                   `json:"child_name,omitzero"`
		Outcome             domain.CompletionOutcome `json:"outcome"`
		Summary             string                   `json:"summary,omitzero"`
	}{
		SubagentID:          comp.SubagentID.String(),
		ChildConversationID: comp.ChildConversationID,
		ChildName:           comp.ChildName,
		Outcome:             comp.Outcome,
		Summary:             comp.Summary,
	})
	return waits
}

func subagentCompletionSettlements(waits []pendingWait, settledAt time.Time) []store.PendingToolSettlement {
	// A matching completion resolves the whole batch, including already-due timers.
	decisions := resolveWaitResults(waits, -1, settledAt)
	settlements := make([]store.PendingToolSettlement, len(decisions))
	for i, d := range decisions {
		kind := domain.SettlementExecuted
		if waits[i].event == nil && (d.call.TimeoutAt == nil || settledAt.Before(*d.call.TimeoutAt)) {
			kind = domain.SettlementInterrupted
		}
		settlements[i] = store.PendingToolSettlement{ExpectedCall: d.call, Result: d.resultAt(settledAt), SettlementKind: kind}
	}
	return settlements
}

func (t *turn) appendSubagentInputTx(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	safe domain.AgentState,
	commit store.CommitInput,
) (subagentInputResult, error) {
	waits := subagentCompletionWaits(safe, commit.Payload)
	if len(waits) == 0 {
		calls, index, err := statemachine.AppendInputTx(ctx, tx, t.store, current, []store.CommitInput{commit})
		return subagentInputResult{waits: calls, index: index}, err
	}
	settledAt, err := awaitClock(ctx, t.store, tx, t.now)
	if err != nil {
		return subagentInputResult{}, err
	}
	for _, w := range waits {
		if w.event != nil {
			w.event.TenantID, w.event.OccurredAt = current.TenantID, &settledAt
		}
	}
	settlements := subagentCompletionSettlements(waits, settledAt)
	group, err := t.store.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
		TenantID:               current.TenantID,
		SessionID:              current.ID,
		Fence:                  current.Fence(),
		ExpectedMainTrackIndex: &current.MainTrackCommitIndex,
		Settlements:            settlements,
		TrailingCommits:        []store.CommitInput{commit},
		Now:                    settledAt,
	})
	if err != nil || group.AlreadyCommitted {
		return subagentInputResult{index: group.CommitIndex}, err
	}
	return subagentInputResult{waits: safe.PendingCalls, settlements: settlements, index: group.CommitIndex}, nil
}

// Dequeue under the parent lock. A failed append rolls back the deletion too.
func (t *turn) takeSubagentNotificationLocked(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	sourceID string,
) (*store.CommitInput, bool, error) {
	notif, found, err := t.store.GetSubagentNotification(ctx, tx, current.TenantID, current.ID, sourceID)
	if err != nil || !found {
		return nil, false, err
	}
	_, committed, err := t.store.FindInput(ctx, tx, current.TenantID, current.ID, sourceID)
	if err != nil {
		return nil, false, err
	}
	remove := func() error {
		return t.store.DeleteSubagentNotification(ctx, tx, current.TenantID, current.ID, sourceID)
	}
	if committed {
		return nil, false, remove()
	}
	commit, steer, err := decodeSubagentNotificationCommit(notif)
	if err != nil {
		return nil, false, remove()
	}
	actionable, err := t.isSubagentNotificationStillActionable(ctx, tx, current, commit.Payload)
	if err != nil {
		return nil, false, err
	}
	if !actionable {
		return nil, false, remove()
	}
	return &commit, steer, remove()
}

func (t *turn) appendSubagentCreatedTx(ctx context.Context, tx db.Tx, current domain.Session, commit store.CommitInput) (bool, error) {
	res, err := t.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID:        current.TenantID,
		SessionID:       current.ID,
		Fence:           current.Fence(),
		AllowClosedTurn: !current.TurnOpen,
		Commits:         []store.CommitInput{commit},
	})
	if err != nil || res.AlreadyCommitted {
		return false, err
	}
	t.session.HeadCommitIndex = res.CommitIndex
	return true, nil
}

func (t *turn) commitSubagentNotificationLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	baseline store.SessionBaseline,
	ctrl turncontrol.SubagentNotificationControl,
) ([]domain.PendingToolCall, bool, error) {
	current := locked.Session
	if customerTurnOpen(current) {
		return nil, false, errSubagentNotifyDeferred
	}
	latest, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, current)
	if err != nil {
		return nil, false, err
	}
	safe := latest.AtSafePoint()
	commit, isSteer, err := t.takeSubagentNotificationLocked(ctx, tx, current, ctrl.SourceEventID)
	if err != nil {
		return nil, false, err
	}
	if commit == nil || !isSteer {
		err = t.reconcileMissingScheduleDeliveryLocked(ctx, tx, locked, baseline, safe)
		if err == nil && commit != nil {
			// A creation notice can resume an existing turn but never opens a new one.
			_, err = t.appendSubagentCreatedTx(ctx, tx, t.session, *commit)
		}
		return nil, t.session.TurnOpen, err
	}
	return t.startSubagentInputLocked(ctx, tx, locked, baseline, safe, *commit)
}

func (t *turn) startSubagentInputLocked(
	ctx context.Context, tx db.Tx, locked store.LockedSession, baseline store.SessionBaseline,
	safe domain.AgentState, commit store.CommitInput,
) ([]domain.PendingToolCall, bool, error) {
	current := locked.Session
	mode := store.TurnOpenModeSystemStart
	if current.TurnOpen {
		mode = store.TurnOpenModeSystemTakeover
	}
	separateInput := needsInputSettlement(current, safe)
	var opening []store.CommitInput
	if !separateInput {
		opening = []store.CommitInput{commit}
	}
	var err error
	t.session, err = t.store.BeginTurnAndAppendLocked(
		ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash,
		mode, safe.PendingCalls, opening, time.Time{},
	)
	if err != nil {
		return nil, false, err
	}
	var result subagentInputResult
	if separateInput {
		result, err = t.appendSubagentInputTx(ctx, tx, t.session, safe, commit)
		if err != nil {
			return nil, false, err
		}
		t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = result.index, result.index
	}
	if hasOrdinaryPendingTool(safe.PendingCalls) {
		t.recovering = true
		t.knownState = nil
	} else {
		t.knownState = &domain.AgentState{Stage: domain.StateStageUserMessage}
	}
	return result.waits, true, nil
}

func (t *turn) consumeSubagentNotification(
	ctx context.Context,
	c store.TurnControl,
	ctrl turncontrol.SubagentNotificationControl,
) error {
	var result subagentInputResult
	var appended bool
	err := t.locked(ctx, func(txCtx context.Context, tx db.Tx, current domain.Session) error {
		result = subagentInputResult{}
		appended = false
		commit, steer, err := t.takeSubagentNotificationLocked(txCtx, tx, current, ctrl.SourceEventID)
		if err != nil || commit == nil {
			return err
		}
		if !steer {
			appended, err = t.appendSubagentCreatedTx(txCtx, tx, current, *commit)
			return err
		}
		latest, err := turncontrol.StateAtHeadLocked(txCtx, t.store, tx, current)
		if err != nil {
			return err
		}
		result, err = t.appendSubagentInputTx(txCtx, tx, current, latest.AtSafePoint(), *commit)
		appended = true
		return err
	})
	if err != nil {
		return handoff{err}
	}
	if result.index > 0 {
		t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = result.index, result.index
		t.deleteWaitListeners(ctx, result.waits...)
		if err := t.emitSubagentAwaits(ctx, result); err != nil {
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

func (t *turn) emitSubagentAwaits(ctx context.Context, result subagentInputResult) error {
	if len(result.settlements) == 0 {
		return t.emitInterruptedAwaits(ctx, result.waits, result.index)
	}
	for _, settled := range result.settlements {
		visible := turnview.VisibleSettledCall(settled.ExpectedCall, settled.Result)
		if err := t.emit(ctx, op.Event{RequestIndex: t.toolRequestIndex(), CommitIndex: result.index, Content: visible}); err != nil {
			return err
		}
	}
	return nil
}
