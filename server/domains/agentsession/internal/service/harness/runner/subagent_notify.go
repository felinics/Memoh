package runner

import (
	"context"
	"errors"
	"slices"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	subagentWaitNone subagentWaitPrepKind = iota
	subagentWaitDefer
	subagentWaitRetire
	subagentWaitSettle
)

var errSubagentNotifyDeferred = errors.New("chat: subagent notification deferred until customer turn or pending tools settle")

type subagentWaitPrepKind uint8

type subagentWaitPrep struct {
	kind            subagentWaitPrepKind
	expectedCalls   []domain.PendingToolCall
	decisions       []waitDecision
	triggerSourceID string
}

type consumedSubagentOutcome struct {
	waits       []domain.PendingToolCall
	settlements []store.PendingToolSettlement
	index       int64
	appended    bool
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
	baseline store.SessionBaseline,
	state domain.AgentState,
) (bool, error) {
	prep, err := t.prepareSubagentCompletionWait(ctx, t.session, state, ctrl)
	if err != nil {
		return false, err
	}
	if prep.kind == subagentWaitDefer {
		return false, t.retireSystemHead(ctx, baseline, head, true, false)
	}
	if running, verifyErr := t.verifySystemStart(ctx); !running {
		return false, verifyErr
	}
	settledWaits, openedTurn, err := t.commitSubagentNotificationStartTx(ctx, baseline, ctrl, prep)
	if errors.Is(err, errSubagentNotifyDeferred) {
		return false, t.retireSystemHead(ctx, baseline, head, true, false)
	}
	if err != nil {
		return false, err
	}
	t.cleanupSubagentStartWaits(ctx, prep, settledWaits)
	if !openedTurn {
		if notifyErr := t.notifyProgress(ctx); notifyErr != nil {
			return false, notifyErr
		}
		return false, t.releaseSilentSystem(ctx, head, "")
	}
	return t.finalizeSystemControlStart(ctx, head)
}

func (t *turn) cleanupSubagentStartWaits(ctx context.Context, prep subagentWaitPrep, settledWaits []domain.PendingToolCall) {
	if prep.kind == subagentWaitSettle {
		t.finishAwaits(ctx, prep.decisions)
		return
	}
	t.deleteWaitListeners(ctx, settledWaits...)
}

func (t *turn) commitSubagentNotificationStartTx(
	ctx context.Context,
	baseline store.SessionBaseline,
	ctrl turncontrol.SubagentNotificationControl,
	prep subagentWaitPrep,
) ([]domain.PendingToolCall, bool, error) {
	key := t.lease.TurnKey
	var (
		settledWaits []domain.PendingToolCall
		openedTurn   bool
	)
	err := t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		locked, lockErr := t.lockOpeningSession(txCtx, tx, baseline)
		if lockErr != nil {
			return lockErr
		}
		var applyErr error
		settledWaits, openedTurn, applyErr = t.commitSubagentNotificationLocked(txCtx, tx, locked, baseline, ctrl, prep)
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
	commit store.CommitInput,
) (bool, error) {
	switch p := commit.Payload.(type) {
	case domain.SubagentAskPayload:
		return t.isSubagentAskActionable(ctx, tx, current, p)
	case domain.SubagentCompletedPayload:
		return t.isSubagentCompletedActionable(ctx, tx, current, commit.SourceEventID, p)
	default:
		return true, nil
	}
}

func (t *turn) isSubagentAskActionable(ctx context.Context, tx db.Tx, current domain.Session, ask domain.SubagentAskPayload) (bool, error) {
	child, err := t.store.GetSession(ctx, tx, current.TenantID, ask.SubagentID)
	if turncontrol.MissingSession(err) {
		return false, nil
	}
	if err != nil || child.ParentSessionID == nil || *child.ParentSessionID != current.ID || child.RevertClock != ask.ExpectedEpoch {
		return false, err
	}
	snap, err := t.store.AskSnapshot(ctx, tx, child)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(snap.Entries, func(e domain.AskUserEntry) bool {
		return e.AskID == ask.AskID && e.Status == domain.AskUserStatusPending
	}), nil
}

func (t *turn) isSubagentCompletedActionable(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	sourceEventID string,
	comp domain.SubagentCompletedPayload,
) (bool, error) {
	child, err := t.store.GetSession(ctx, tx, current.TenantID, comp.SubagentID)
	if turncontrol.MissingSession(err) {
		return false, nil
	}
	if err != nil || child.ParentSessionID == nil || *child.ParentSessionID != current.ID {
		return false, err
	}
	if meta, hasMeta := comp.ParseCompletionOccurrenceMeta(); hasMeta {
		return t.checkEffectiveCompletionLocked(ctx, tx, current.TenantID, child, meta.RevertClock, meta.CompletionSourceID)
	}
	if srcID, ok := store.CompletionSourceIDFromSubagentNotification(sourceEventID); ok {
		_, revertClock, termID, parsed := store.ParseCompletionSourceID(srcID)
		if !parsed || child.RevertClock != revertClock {
			return false, nil
		}
		isCurrent, _, checkErr := t.store.IsEffectiveCompletion(ctx, tx, current.TenantID, child.ID, revertClock, termID)
		return isCurrent, checkErr
	}
	return true, nil
}

func (t *turn) checkEffectiveCompletionLocked(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	child domain.Session,
	revertClock int64,
	sourceID string,
) (bool, error) {
	if child.RevertClock != revertClock {
		return false, nil
	}
	_, _, termID, ok := store.ParseCompletionSourceID(sourceID)
	if !ok {
		return true, nil
	}
	isCurrent, _, checkErr := t.store.IsEffectiveCompletion(ctx, tx, tenantID, child.ID, revertClock, termID)
	return isCurrent, checkErr
}

func matchingCompletionWaitIndices(safe domain.AgentState, eventID string) []int {
	if !isParkableAwaitState(safe) || eventID == "" {
		return nil
	}
	var indices []int
	for i, call := range safe.PendingCalls {
		if !call.IsEventAwait() {
			continue
		}
		meta, err := domain.ExtractAwaitMeta(call)
		if err == nil && slices.Contains(meta.EventIDs, eventID) {
			indices = append(indices, i)
		}
	}
	return indices
}

// prepareSubagentCompletionWait coordinates a child completion notification against
// any parked EventBus wait on the parent session strictly outside primary PG write
// transactions. It never synthesizes fake EventBus occurrences.
func (t *turn) prepareSubagentCompletionWait(
	ctx context.Context,
	sess domain.Session,
	safe domain.AgentState,
	ctrl turncontrol.SubagentNotificationControl,
) (subagentWaitPrep, error) {
	if ctrl.Kind != string(domain.SubagentNotificationKindCompleted) {
		return subagentWaitPrep{kind: subagentWaitNone}, nil
	}
	expectedSource, ok := store.CompletionSourceIDFromSubagentNotification(ctrl.SourceEventID)
	if !ok {
		return subagentWaitPrep{kind: subagentWaitNone}, nil
	}
	childID, notifRevert, termID, ok := store.ParseCompletionSourceID(expectedSource)
	if !ok {
		return subagentWaitPrep{kind: subagentWaitNone}, nil
	}
	evID, err := eventbuspub.SessionCompleted(childID)
	if err != nil {
		return subagentWaitPrep{kind: subagentWaitNone}, err
	}
	matches := matchingCompletionWaitIndices(safe, evID.String())
	isCurrent, reverted, err := t.checkChildCompletionState(ctx, sess.TenantID, childID, notifRevert, termID)
	if err != nil {
		return subagentWaitPrep{}, err
	}
	if len(matches) == 0 || !t.events.DynamicEnabled() {
		if reverted || !isCurrent {
			return subagentWaitPrep{kind: subagentWaitRetire}, nil
		}
		return subagentWaitPrep{kind: subagentWaitNone}, nil
	}
	return t.resolveMatchingCompletionWaits(ctx, safe, matches, evID.String(), expectedSource, ctrl.SourceEventID, isCurrent, reverted)
}

func (t *turn) checkChildCompletionState(
	ctx context.Context,
	tenantID uuid.UUID,
	childID public.SessionID,
	revertClock int64,
	termID domain.CommitID,
) (bool, bool, error) {
	if t.pool == nil || t.store == nil {
		return true, false, nil
	}
	var (
		isCurrent bool
		reverted  bool
	)
	err := t.pool.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		isCurrent, reverted, readErr = t.store.IsEffectiveCompletion(rCtx, r, tenantID, childID, revertClock, termID)
		return readErr
	})
	return isCurrent, reverted, err
}

func (t *turn) resolveMatchingCompletionWaits(
	ctx context.Context,
	safe domain.AgentState,
	matches []int,
	eventID, expectedSource, triggerSourceID string,
	isCurrent, reverted bool,
) (subagentWaitPrep, error) {
	evCtx, cancel := context.WithTimeout(ctx, positiveOr(t.eventsOpTimeout, defaultEventsOpTimeout))
	defer cancel()
	matchedIdx, frozenOther, err := t.findBoundCompletionWait(evCtx, safe, matches, eventID, expectedSource)
	if err != nil {
		return subagentWaitPrep{kind: subagentWaitDefer}, nil
	}
	if matchedIdx >= 0 {
		return t.buildSubagentWaitSettlePrep(ctx, safe, matchedIdx, eventID, expectedSource, triggerSourceID)
	}
	if frozenOther {
		// Preserve waits already frozen to an earlier occurrence until EventReady settles them.
		return subagentWaitPrep{kind: subagentWaitDefer}, nil
	}
	if reverted {
		return subagentWaitPrep{kind: subagentWaitRetire}, nil
	}
	if isCurrent {
		return subagentWaitPrep{kind: subagentWaitDefer}, nil
	}
	idx, kind := t.recheckStaleCompletionWaits(ctx, evCtx, safe, matches, eventID, expectedSource)
	if kind == subagentWaitSettle {
		return t.buildSubagentWaitSettlePrep(ctx, safe, idx, eventID, expectedSource, triggerSourceID)
	}
	return subagentWaitPrep{kind: kind}, nil
}

func (t *turn) findBoundCompletionWait(
	evCtx context.Context,
	safe domain.AgentState,
	matches []int,
	eventID, expectedSource string,
) (int, bool, error) {
	frozenOther := false
	for _, idx := range matches {
		bound, found, evErr := t.events.ResolveWaitEvent(evCtx, eventbus.ResolveWaitEventRequest{
			Wait:    t.waitKey(safe.PendingCalls[idx].InstanceID),
			EventID: eventID,
		})
		if evErr != nil {
			return -1, false, evErr
		}
		if found && bound.CompletionSourceID == expectedSource {
			return idx, false, nil
		}
		if found {
			frozenOther = true
		}
	}
	return -1, frozenOther, nil
}

func (t *turn) recheckStaleCompletionWaits(
	ctx, evCtx context.Context,
	safe domain.AgentState,
	matches []int,
	eventID, expectedSource string,
) (int, subagentWaitPrepKind) {
	marks, err := eventbus.ReadCompletionWatermarks(ctx, t.pool, t.store, t.session.TenantID, []string{eventID}, nil)
	if err != nil || !marks.Ready() {
		return -1, subagentWaitDefer
	}
	requests := make([]eventbus.InspectForTimeoutRequest, len(matches))
	for i, idx := range matches {
		requests[i] = eventbus.InspectForTimeoutRequest{
			Wait:             t.waitKey(safe.PendingCalls[idx].InstanceID),
			EventIDs:         []string{eventID},
			CompletionMinSeq: marks.MinSeq,
			RequireListeners: false,
			AllowPartial:     false,
		}
	}
	results, err := t.events.InspectForTimeoutBatch(evCtx, requests)
	if err != nil || len(results) != len(matches) {
		return -1, subagentWaitDefer
	}
	otherOccurred := false
	for i, res := range results {
		if !res.Occurred || res.Event == nil {
			continue
		}
		if res.Event.CompletionSourceID == expectedSource {
			return matches[i], subagentWaitSettle
		}
		otherOccurred = true
	}
	if otherOccurred {
		return -1, subagentWaitDefer
	}
	return -1, subagentWaitRetire
}

func (t *turn) buildSubagentWaitSettlePrep(
	ctx context.Context,
	safe domain.AgentState,
	matchedIdx int,
	eventID, expectedSource, triggerSourceID string,
) (subagentWaitPrep, error) {
	readyCtrl, err := turncontrol.NewEventReadyControl(safe.PendingCalls[matchedIdx].InstanceID, eventID, expectedSource)
	if err != nil {
		return subagentWaitPrep{}, err
	}
	decisions, err := t.resolveAwaits(ctx, safe.PendingCalls, &readyCtrl, matchedIdx)
	if retryableWaitControl(err) {
		return subagentWaitPrep{kind: subagentWaitDefer}, nil
	}
	if err != nil {
		return subagentWaitPrep{}, err
	}
	if len(decisions) == 0 {
		return subagentWaitPrep{kind: subagentWaitDefer}, nil
	}
	return subagentWaitPrep{
		kind:            subagentWaitSettle,
		expectedCalls:   safe.PendingCalls,
		decisions:       decisions,
		triggerSourceID: triggerSourceID,
	}, nil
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
	if notif.Kind == domain.SubagentNotificationKindCreated {
		pending, pendErr := t.store.HasPendingSubagentStart(ctx, tx, domain.Session{
			TenantID:        current.TenantID,
			ID:              notif.ChildSessionID,
			SessionType:     domain.SessionTypeSubagent,
			ParentSessionID: &current.ID,
		})
		if pendErr != nil {
			return nil, false, pendErr
		}
		if pending {
			return nil, false, errSubagentNotifyDeferred
		}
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
	actionable, err := t.isSubagentNotificationStillActionable(ctx, tx, current, commit)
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
	prep subagentWaitPrep,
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
	if prep.kind == subagentWaitRetire {
		if delErr := t.store.DeleteSubagentNotification(ctx, tx, current.TenantID, current.ID, ctrl.SourceEventID); delErr != nil {
			return nil, false, delErr
		}
		err = t.reconcileMissingScheduleDeliveryLocked(ctx, tx, locked, baseline, safe)
		return nil, t.session.TurnOpen, err
	}
	if prep.kind == subagentWaitSettle {
		if !slices.EqualFunc(safe.PendingCalls, prep.expectedCalls, domain.PendingToolCall.Equal) {
			return nil, false, store.ErrTurnLeaseLost
		}
		return t.startSubagentWaitSettleLocked(ctx, tx, locked, baseline, safe, prep.decisions, prep.triggerSourceID)
	}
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

func (t *turn) startSubagentWaitSettleLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	baseline store.SessionBaseline,
	safe domain.AgentState,
	decisions []waitDecision,
	triggerSourceID string,
) ([]domain.PendingToolCall, bool, error) {
	current := locked.Session
	mode := store.TurnOpenModeSystemStart
	if current.TurnOpen {
		mode = store.TurnOpenModeSystemTakeover
	}
	var err error
	t.session, err = t.store.BeginTurnAndAppendLocked(
		ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash,
		mode, safe.PendingCalls, nil, time.Time{},
	)
	if err != nil {
		return nil, false, err
	}
	index, settlements, err := t.settleAwaitsWithNotificationTx(ctx, tx, t.store, t.session, decisions, triggerSourceID)
	if err != nil {
		return nil, false, err
	}
	t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = index, index
	t.knownState = &domain.AgentState{Stage: domain.StateStageUserMessage}
	waits := make([]domain.PendingToolCall, len(settlements))
	for i, s := range settlements {
		waits[i] = s.ExpectedCall
	}
	return waits, true, nil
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
	var waits []domain.PendingToolCall
	if separateInput {
		var index int64
		waits, index, err = statemachine.AppendInputTx(ctx, tx, t.store, t.session, []store.CommitInput{commit})
		if err != nil {
			return nil, false, err
		}
		t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = index, index
	}
	if hasOrdinaryPendingTool(safe.PendingCalls) {
		t.recovering = true
		t.knownState = nil
	} else {
		t.knownState = &domain.AgentState{Stage: domain.StateStageUserMessage}
	}
	return waits, true, nil
}

func (t *turn) consumeSubagentNotification(
	ctx context.Context,
	c store.TurnControl,
	ctrl turncontrol.SubagentNotificationControl,
	state domain.AgentState,
) error {
	prep, err := t.prepareSubagentCompletionWait(ctx, t.session, state.AtSafePoint(), ctrl)
	if err != nil {
		return handoff{err}
	}
	if prep.kind == subagentWaitDefer {
		return t.deferSubagentNotification(ctx, c)
	}
	var out consumedSubagentOutcome
	err = t.locked(ctx, func(txCtx context.Context, tx db.Tx, current domain.Session) error {
		out, err = t.consumeSubagentNotificationLocked(txCtx, tx, current, ctrl, prep)
		return err
	})
	if errors.Is(err, errSubagentNotifyDeferred) {
		return t.deferSubagentNotification(ctx, c)
	}
	if err != nil {
		return handoff{err}
	}
	if err := t.finishConsumedSubagentNotification(ctx, prep, out); err != nil {
		return handoff{err}
	}
	if err := t.consumeReceipt(ctx, c, ""); err != nil {
		return err
	}
	if out.appended {
		return t.notifyProgress(ctx)
	}
	return nil
}

func (t *turn) deferSubagentNotification(ctx context.Context, c store.TurnControl) error {
	if t.turns == nil {
		return handoff{errSubagentNotifyDeferred}
	}
	return t.removeEntry(ctx, c, func(entry store.TurnControl) error {
		_, deferErr := t.turns.DeferSystemControl(ctx, t.lease, store.DeferSystemControlParams{
			Control: entry, ExpectedCurrent: t.messageID,
		})
		return deferErr
	})
}

func (t *turn) consumeSubagentNotificationLocked(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	ctrl turncontrol.SubagentNotificationControl,
	prep subagentWaitPrep,
) (consumedSubagentOutcome, error) {
	if prep.kind == subagentWaitRetire {
		return consumedSubagentOutcome{}, t.store.DeleteSubagentNotification(ctx, tx, current.TenantID, current.ID, ctrl.SourceEventID)
	}
	if prep.kind == subagentWaitSettle {
		latest, stateErr := turncontrol.StateAtHeadLocked(ctx, t.store, tx, current)
		if stateErr != nil {
			return consumedSubagentOutcome{}, stateErr
		}
		if !slices.EqualFunc(latest.AtSafePoint().PendingCalls, prep.expectedCalls, domain.PendingToolCall.Equal) {
			return consumedSubagentOutcome{}, turncontrol.Conflict()
		}
		idx, settlements, settleErr := t.settleAwaitsWithNotificationTx(ctx, tx, t.store, current, prep.decisions, prep.triggerSourceID)
		return consumedSubagentOutcome{settlements: settlements, index: idx, appended: settleErr == nil}, settleErr
	}
	commit, steer, takeErr := t.takeSubagentNotificationLocked(ctx, tx, current, ctrl.SourceEventID)
	if takeErr != nil || commit == nil {
		return consumedSubagentOutcome{}, takeErr
	}
	if !steer {
		appended, appErr := t.appendSubagentCreatedTx(ctx, tx, current, *commit)
		return consumedSubagentOutcome{appended: appended}, appErr
	}
	waits, idx, appErr := statemachine.AppendInputTx(ctx, tx, t.store, current, []store.CommitInput{*commit})
	return consumedSubagentOutcome{waits: waits, index: idx, appended: appErr == nil}, appErr
}

func (t *turn) finishConsumedSubagentNotification(ctx context.Context, prep subagentWaitPrep, out consumedSubagentOutcome) error {
	if out.index <= 0 {
		return nil
	}
	t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = out.index, out.index
	if prep.kind == subagentWaitSettle {
		t.finishAwaits(ctx, prep.decisions)
		for _, settled := range out.settlements {
			visible := turnview.VisibleSettledCall(settled.ExpectedCall, settled.Result)
			if err := t.emit(ctx, op.Event{RequestIndex: t.toolRequestIndex(), CommitIndex: out.index, Content: visible}); err != nil {
				return err
			}
		}
	} else {
		t.deleteWaitListeners(ctx, out.waits...)
		if err := t.emitInterruptedAwaits(ctx, out.waits, out.index); err != nil {
			return err
		}
	}
	t.recovering = false
	return nil
}
