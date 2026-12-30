package runner

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	listenerCleanupTimeout     = 5 * time.Second
	deferredTimeoutRetryDelay  = 5 * time.Second
	deferredTimeoutScheduleCap = 3 * time.Second
)

// errParked signals that all pending await calls have been armed and the turn
// should atomically schedule River timeouts, close in PostgreSQL, and release Redis.
var errParked = errors.New("chat: turn ready to park on pending awaits")

var errAwaitNotDue = errors.New("chat: pending wait is not due yet")

// eventsReadError wraps failures from the dedicated events database (unavailability,
// projection lag, missing listeners, or disabled bus) so Runner can selectively defer
// retryable dynamic system controls without misclassifying primary PostgreSQL errors.
type eventsReadError struct{ error }

type pendingWait struct {
	call        domain.PendingToolCall
	meta        domain.AwaitMeta
	event       *domain.DynamicEvent
	unavailable string
	// A target without a safe registration cutoff cannot prove a timeout.
	deferred bool
}

// Choose the outcome at inspection time, but stamp it only under the session lock.
type waitDecision struct {
	call                domain.PendingToolCall
	event               *domain.DynamicEvent
	resultAt            func(time.Time) domain.ToolResult
	skipListenerCleanup bool
}

func (e eventsReadError) Unwrap() error { return e.error }

func retryableWaitControl(err error) bool {
	_, unavailable := errors.AsType[eventsReadError](err)
	return unavailable || errors.Is(err, errAwaitNotDue)
}

func (t *turn) resolveSystemAwaits(ctx context.Context, state domain.AgentState, ctrl turncontrol.SystemControl) ([]waitDecision, error) {
	if !isParkableAwaitState(state) {
		return nil, nil
	}
	var id string
	if ctrl.EventReady != nil {
		id = ctrl.EventReady.InstanceID
	} else if ctrl.AwaitTimeout != nil {
		id = ctrl.AwaitTimeout.InstanceID
	}
	idx := slices.IndexFunc(state.PendingCalls, func(c domain.PendingToolCall) bool { return c.InstanceID == id })
	if idx < 0 {
		return nil, nil
	}
	call := state.PendingCalls[idx]
	meta, err := domain.ExtractAwaitMeta(call)
	if err != nil {
		return nil, err
	}
	if ready := ctrl.EventReady; ready != nil && !slices.Contains(meta.EventIDs, ready.EventID) {
		return nil, nil
	}
	if len(meta.EventIDs) == 0 {
		// A pure timer can settle independently during an events outage.
		state.PendingCalls, idx = []domain.PendingToolCall{call}, 0
	}
	decisions, err := t.resolveAwaits(ctx, state.PendingCalls, &ctrl, idx)
	if ctrl.AwaitTimeout != nil && len(decisions) == 0 && call.TimeoutAt != nil {
		if err == nil {
			err = errAwaitNotDue
		}
		if retryableWaitControl(err) {
			t.scheduleDeferredTimeout(ctx, call, errors.Is(err, errAwaitNotDue))
		}
	}
	return decisions, err
}

// A nil control arms a new or recovered batch. System controls can only inspect
// existing listeners; they never authorize a new subscription.
func (t *turn) resolveAwaits(ctx context.Context, calls []domain.PendingToolCall, ctrl *turncontrol.SystemControl, targetIndex int) ([]waitDecision, error) {
	waits, dynamic, early, err := t.preparePendingWaits(ctx, calls, ctrl)
	if err != nil || len(early) > 0 {
		return early, err
	}
	// Never declare a timeout from an inspection that started before its deadline.
	now, clockErr := t.awaitTime(ctx)
	if clockErr != nil {
		return nil, clockErr
	}
	marks, err := t.readWaitEvents(ctx, dynamic, ctrl)
	if err != nil {
		if ctrl == nil && errors.Is(err, eventbus.ErrDynamicEventsDisabled) {
			return singleWait(dynamic[0].call, dynamicEventsDisabledResult()), nil
		}
		return nil, err
	}
	if ctrl != nil && ctrl.EventReady != nil && waits[targetIndex].event == nil && waits[targetIndex].unavailable == "" {
		return nil, nil
	}
	decisions := resolveWaitResults(waits, targetIndex, now)
	if len(decisions) == 0 && (hasDeferredWait(waits) || !marks.Ready()) {
		return nil, t.reconcileDeferredWaits(ctx, marks)
	}
	return decisions, nil
}

func (t *turn) preparePendingWaits(ctx context.Context, calls []domain.PendingToolCall, ctrl *turncontrol.SystemControl) ([]pendingWait, []*pendingWait, []waitDecision, error) {
	waits := make([]pendingWait, len(calls))
	var dynamic []*pendingWait
	for i, call := range calls {
		meta, err := t.waitMeta(ctx, call, ctrl == nil)
		if err != nil {
			if ctrl != nil || !isAwaitToolError(err) {
				return nil, nil, nil, err
			}
			decisions := singleWait(call, domain.AwaitValidationErrorResult(err))
			// A previous owner may have registered listeners before authorization changed.
			decisions[0].skipListenerCleanup = len(meta.EventIDs) == 0
			return nil, nil, decisions, nil
		}
		waits[i] = pendingWait{call: call, meta: meta}
		if len(meta.EventIDs) != 0 {
			dynamic = append(dynamic, &waits[i])
		}
	}
	return waits, dynamic, nil, nil
}

func hasDeferredWait(waits []pendingWait) bool {
	return slices.ContainsFunc(waits, func(w pendingWait) bool { return w.deferred })
}

func (t *turn) reconcileDeferredWaits(ctx context.Context, marks eventbus.CompletionWatermarks) error {
	// Never park an incompletely registered batch, and classify projection lag
	// as an events read error so retryable system controls defer cleanly.
	if !marks.Ready() {
		if err := eventbus.ReconcileCompletionWatermarks(ctx, t.pool, t.store, t.session.TenantID, marks); err != nil && !errors.Is(err, store.ErrProjectionBehind) {
			return err
		}
	}
	return eventsReadError{store.ErrProjectionBehind}
}

func (t *turn) awaitTime(ctx context.Context) (time.Time, error) {
	if t.now != nil {
		return t.now().UTC(), nil
	}
	var now time.Time
	err := db.SingleTenantRead(ctx, t.pool, t.session.TenantID, func(c context.Context, r db.Reader) error {
		var readErr error
		now, readErr = t.store.AwaitClock(c, r)
		return readErr
	})
	return now, err
}

func (t *turn) waitMeta(ctx context.Context, call domain.PendingToolCall, register bool) (domain.AwaitMeta, error) {
	if call.Kind != domain.PendingCallKindAwaitEvent {
		return domain.AwaitMeta{}, nil
	}
	if call.TimeoutAt == nil || call.TimeoutAt.IsZero() {
		return domain.AwaitMeta{}, &domain.AwaitValidationError{
			Code: domain.AwaitErrCodeInvalidTimeout, Field: "timeout", Message: "Field timeout must be a positive integer number of seconds.",
		}
	}
	meta, err := domain.ExtractAwaitMeta(call)
	if err != nil || !register || len(meta.EventIDs) == 0 {
		return meta, err
	}
	events, err := extractTypedEventsForAuth(call, meta.EventIDs)
	if err != nil {
		return domain.AwaitMeta{}, err
	}
	if t.authorizeAwait != nil {
		return meta, t.authorizeAwait(ctx, t.session.TenantID, t.session.ID, events)
	}
	return meta, domain.DefaultAuthorizeAwaitEvents(t.session.ID, events)
}

func singleWait(call domain.PendingToolCall, result domain.ToolResult) []waitDecision {
	return []waitDecision{{call: call, resultAt: func(time.Time) domain.ToolResult { return result }}}
}

func isAwaitToolError(err error) bool {
	if _, ok := errors.AsType[*domain.AwaitValidationError](err); ok {
		return true
	}
	return errors.Is(err, domain.ErrInvalidAwaitArgs) || errors.Is(err, domain.ErrUnauthorizedAwaitEvent)
}

func resolveWaitResults(waits []pendingWait, targetIndex int, inspectedAt time.Time) []waitDecision {
	hit := slices.ContainsFunc(waits, func(w pendingWait) bool { return w.event != nil || w.unavailable != "" })
	decisions := make([]waitDecision, 0, len(waits))
	for i := range waits {
		w := waits[i]
		var (
			resultAt func(time.Time) domain.ToolResult
			ev       *domain.DynamicEvent
		)
		switch {
		case w.unavailable != "":
			resultAt = func(time.Time) domain.ToolResult {
				return domain.AwaitStructuredErrorResult(w.unavailable, "events", "Turn stop unavailable.")
			}
		case w.event != nil:
			evCopy := *w.event
			ev = w.event
			resultAt = func(at time.Time) domain.ToolResult { return domain.AwaitEventOccurredResult(w.meta, evCopy, at) }
		case !hit && (w.deferred || targetIndex >= 0 && targetIndex != i):
			continue
		case !w.deferred && w.call.TimeoutAt != nil && !inspectedAt.Before(*w.call.TimeoutAt):
			resultAt = func(at time.Time) domain.ToolResult { return domain.AwaitTimedOutResult(w.meta, at) }
		case hit:
			resultAt = func(at time.Time) domain.ToolResult { return domain.AwaitInterruptedBySiblingResult(w.meta, at) }
		default:
			continue
		}
		decisions = append(decisions, waitDecision{call: w.call, event: ev, resultAt: resultAt})
	}
	return decisions
}

func dynamicEventsDisabledResult() domain.ToolResult {
	return domain.AwaitStructuredErrorResult(
		domain.AwaitErrCodeDynamicEventsDisabled,
		"events",
		"Dynamic event waits are disabled; omit events for a timer-only wait.",
	)
}

func extractTypedEventsForAuth(call domain.PendingToolCall, fallbackIDs []string) ([]eventbuspub.DynamicEventID, error) {
	// Prefer raw argument order so authorization errors preserve original events[n] indices.
	if len(call.Arguments) > 0 {
		if parsed, err := domain.ParseAwaitEventArgs(call.Arguments); err == nil && slices.Equal(parsed.EventIDs(), fallbackIDs) {
			return parsed.RawEvents, nil
		}
	}
	out := make([]eventbuspub.DynamicEventID, 0, len(fallbackIDs))
	for _, raw := range fallbackIDs {
		ev, err := eventbuspub.ParseDynamicEventID(raw)
		if err != nil {
			return nil, domain.ErrInvalidAwaitArgs
		}
		out = append(out, ev)
	}
	return out, nil
}

func (t *turn) readWaitEvents(ctx context.Context, waits []*pendingWait, ctrl *turncontrol.SystemControl) (eventbus.CompletionWatermarks, error) {
	var marks eventbus.CompletionWatermarks
	if len(waits) == 0 {
		return marks, nil
	}
	// Admission is already durable: drain mode still serves existing waits.
	if !t.events.DynamicEnabled() {
		return marks, eventsReadError{eventbus.ErrDynamicEventsDisabled}
	}
	marks, err := t.waitWatermarks(ctx, waits, ctrl == nil)
	if errors.Is(err, store.ErrProjectionBehind) {
		return marks, eventsReadError{err}
	}
	if err != nil {
		return marks, err
	}
	evCtx, cancel := context.WithTimeout(ctx, positiveOr(t.eventsOpTimeout, defaultEventsOpTimeout))
	defer cancel()
	if ctrl != nil && ctrl.EventReady != nil {
		valid, verifyErr := t.matchesDelivery(evCtx, *ctrl.EventReady)
		if verifyErr != nil || !valid {
			return marks, verifyErr
		}
	}
	// Inspect before registration, including recovery and timeout delivery.
	// Historical stops may still be in the primary relay outbox; an expired
	// address must never create a fresh listener for a different turn.
	if ready, inspectErr := t.inspectTurnStops(ctx, waits); inspectErr != nil || ready {
		return marks, inspectErr
	}
	results, err := t.readWaitBatch(evCtx, waits, marks, ctrl == nil)
	if ctx.Err() != nil {
		return marks, ctx.Err()
	}
	if err != nil {
		return marks, eventsReadError{err}
	}
	return marks, bindWaitEvents(waits, results)
}

func (t *turn) waitWatermarks(ctx context.Context, waits []*pendingWait, register bool) (eventbus.CompletionWatermarks, error) {
	var ids []string
	for _, w := range waits {
		ids = append(ids, w.meta.EventIDs...)
	}
	var queues map[string]store.TurnSnapshot
	if register {
		var err error
		queues, err = eventbus.InspectCompletionQueues(ctx, t.turns, t.session.TenantID, ids)
		if err != nil {
			return eventbus.CompletionWatermarks{}, err
		}
	}
	return eventbus.ReadCompletionWatermarks(ctx, t.pool, t.store, t.session.TenantID, ids, queues)
}

func (t *turn) inspectTurnStops(ctx context.Context, waits []*pendingWait) (bool, error) {
	ready := false
	for _, w := range waits {
		for _, raw := range w.meta.EventIDs {
			id, err := eventbuspub.ParseDynamicEventID(raw)
			if err != nil || id.Kind() != eventbuspub.KindTurnStopped {
				continue
			}
			stop, err := t.events.InspectTurnStop(ctx, t.pool, t.store, t.session.TenantID, id)
			if err != nil {
				return false, eventsReadError{err}
			}
			if stop.Status == "" {
				continue
			}
			if stop.Event.Occurred() {
				w.event = &stop.Event
			} else {
				w.unavailable = stop.Status
			}
			ready = true
			break
		}
	}
	return ready, nil
}

// Validate the exact delivery, not the winner: another target may have higher
// priority in the caller's list than the delivered one.
func (t *turn) matchesDelivery(ctx context.Context, ready turncontrol.EventReadyControl) (bool, error) {
	ev, found, err := t.events.ResolveWaitEvent(ctx, eventbus.ResolveWaitEventRequest{
		Wait: t.waitKey(ready.InstanceID), EventID: ready.EventID, CompletionSourceID: ready.CompletionSourceID,
	})
	if err != nil {
		return false, eventsReadError{err}
	}
	return found && ev.Occurred() && ev.EventID == ready.EventID && ev.CompletionSourceID == ready.CompletionSourceID, nil
}

func (t *turn) readWaitBatch(ctx context.Context, waits []*pendingWait, marks eventbus.CompletionWatermarks, register bool) ([]domain.EventResolution, error) {
	deferred := marks.Deferred()
	if register {
		requests := make([]eventbus.RegisterAndReadRequest, len(waits))
		for i, w := range waits {
			requests[i] = eventbus.RegisterAndReadRequest{
				Wait: t.waitKey(w.call.InstanceID), EventIDs: w.meta.EventIDs,
				AllowPartial: true, DeferredCompletions: deferred,
				TimeoutAt: w.call.TimeoutAt.UTC(), CompletionMinSeq: marks.MinSeq, CompletionAfterSeq: marks.AfterSeq,
			}
		}
		return t.events.RegisterAndReadBatch(ctx, requests)
	}
	requests := make([]eventbus.InspectForTimeoutRequest, len(waits))
	for i, w := range waits {
		requests[i] = eventbus.InspectForTimeoutRequest{
			Wait: t.waitKey(w.call.InstanceID), EventIDs: w.meta.EventIDs,
			AllowPartial: true, DeferredCompletions: deferred,
			RequireListeners: true, CompletionMinSeq: marks.MinSeq, CompletionAfterSeq: marks.AfterSeq,
		}
	}
	return t.events.InspectForTimeoutBatch(ctx, requests)
}

func bindWaitEvents(waits []*pendingWait, results []domain.EventResolution) error {
	if len(results) != len(waits) {
		return eventsReadError{errors.New("chat: incomplete wait inspection")}
	}
	for i, res := range results {
		waits[i].deferred = res.Unconfirmed
		if res.Occurred {
			if res.Event == nil || !res.Event.Occurred() || !slices.Contains(waits[i].meta.EventIDs, res.Event.EventID) {
				return eventsReadError{errors.New("chat: invalid wait occurrence")}
			}
			waits[i].event = res.Event
		}
	}
	return nil
}

func (t *turn) waitKey(instanceID string) domain.EventWaitKey {
	return domain.EventWaitKey{TenantID: t.session.TenantID, SessionID: t.session.ID, InstanceID: instanceID}
}

// The original calls, including untouched siblings, must still match under
// the session lock. Never substitute a newer invocation with the same ID.
func (t *turn) settleActiveAwaits(ctx context.Context, expected []domain.PendingToolCall, decisions []waitDecision) error {
	var index int64
	var settlements []store.PendingToolSettlement
	err := t.locked(ctx, func(ctx context.Context, tx db.Tx, current domain.Session) error {
		latest, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, current)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(latest.PendingCalls, expected, domain.PendingToolCall.Equal) {
			return turncontrol.Conflict()
		}
		index, settlements, err = t.settleAwaitsTx(ctx, tx, t.store, current, decisions)
		return err
	})
	if err != nil {
		return handoff{err}
	}
	t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = index, index
	t.finishAwaits(ctx, decisions)
	for _, settled := range settlements {
		visible := turnview.VisibleSettledCall(settled.ExpectedCall, settled.Result)
		if err := t.emit(ctx, op.Event{RequestIndex: t.toolRequestIndex(), CommitIndex: index, Content: visible}); err != nil {
			return handoff{err}
		}
	}
	return nil
}

func collectCompletionSources(decisions []waitDecision) []string {
	var sources []string
	seen := make(map[string]bool)
	for _, d := range decisions {
		if d.event == nil || !domain.IsCompletionEventID(d.event.EventID) || d.event.CompletionSourceID == "" {
			continue
		}
		if seen[d.event.CompletionSourceID] {
			continue
		}
		seen[d.event.CompletionSourceID] = true
		sources = append(sources, d.event.CompletionSourceID)
	}
	return sources
}

func prepareCompletionNotificationsTx(
	ctx context.Context,
	tx db.Tx,
	st *store.Store,
	parent domain.Session,
	decisions []waitDecision,
) ([]store.CommitInput, []string, error) {
	sources := collectCompletionSources(decisions)
	if len(sources) == 0 {
		return nil, nil, nil
	}
	var (
		trailing []store.CommitInput
		consumed []string
	)
	for _, srcID := range sources {
		commit, consumedID, err := loadValidatedCompletionNotificationTx(ctx, tx, st, parent, srcID)
		if err != nil {
			return nil, nil, err
		}
		if consumedID != "" {
			consumed = append(consumed, consumedID)
		}
		if commit != nil {
			trailing = append(trailing, *commit)
		}
	}
	return trailing, consumed, nil
}

func loadValidatedCompletionNotificationTx(
	ctx context.Context,
	tx db.Tx,
	st *store.Store,
	parent domain.Session,
	srcID string,
) (*store.CommitInput, string, error) {
	childID, _, _, ok := store.ParseCompletionSourceID(srcID)
	if !ok {
		return nil, "", nil
	}
	notifID, ok := store.SubagentNotificationSourceIDFromCompletion(srcID)
	if !ok {
		return nil, "", nil
	}
	notif, found, err := st.GetSubagentNotification(ctx, tx, parent.TenantID, parent.ID, notifID)
	if err != nil || !found || !isMatchingCompletionNotif(parent, childID, notif) {
		return nil, "", err
	}
	owned, err := childBelongsToParentTx(ctx, tx, st, parent, childID)
	if err != nil {
		return nil, "", err
	}
	if !owned {
		return nil, notif.SourceEventID, nil
	}
	return resolveCompletionCommitForParentTx(ctx, tx, st, parent, notif, childID, srcID)
}

func isMatchingCompletionNotif(parent domain.Session, childID public.SessionID, notif domain.SubagentNotification) bool {
	return notif.TenantID == parent.TenantID &&
		notif.ParentSessionID == parent.ID &&
		notif.ChildSessionID == childID &&
		notif.Kind == domain.SubagentNotificationKindCompleted
}

func childBelongsToParentTx(ctx context.Context, tx db.Tx, st *store.Store, parent domain.Session, childID public.SessionID) (bool, error) {
	child, err := st.GetSession(ctx, tx, parent.TenantID, childID)
	if turncontrol.MissingSession(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return child.ParentSessionID != nil && *child.ParentSessionID == parent.ID, nil
}

func decodeActionableCompletionCommit(notif domain.SubagentNotification) (store.CommitInput, bool) {
	commit, steer, err := decodeSubagentNotificationCommit(notif)
	if err != nil || !steer {
		return store.CommitInput{}, false
	}
	return commit, true
}

func resolveCompletionCommitForParentTx(
	ctx context.Context,
	tx db.Tx,
	st *store.Store,
	parent domain.Session,
	notif domain.SubagentNotification,
	childID public.SessionID,
	srcID string,
) (*store.CommitInput, string, error) {
	commit, ok := decodeActionableCompletionCommit(notif)
	if !ok {
		return nil, notif.SourceEventID, nil
	}
	if !completionPayloadMatchesSource(commit, notif.SourceEventID, childID, srcID) {
		return nil, "", nil
	}
	_, committed, err := st.FindInput(ctx, tx, parent.TenantID, parent.ID, commit.SourceEventID)
	if err != nil {
		return nil, "", err
	}
	if committed {
		return nil, notif.SourceEventID, nil
	}
	return &commit, notif.SourceEventID, nil
}

func completionPayloadMatchesSource(commit store.CommitInput, notifSourceID string, childID public.SessionID, srcID string) bool {
	comp, ok := commit.Payload.(domain.SubagentCompletedPayload)
	if !ok || comp.SubagentID != childID {
		return false
	}
	if meta, hasMeta := comp.ParseCompletionOccurrenceMeta(); hasMeta {
		return meta.CompletionSourceID == srcID
	}
	derived, valid := store.CompletionSourceIDFromSubagentNotification(notifSourceID)
	return valid && derived == srcID
}

func (t *turn) settleAwaitsTx(ctx context.Context, tx db.Tx, st *store.Store, current domain.Session, decisions []waitDecision) (int64, []store.PendingToolSettlement, error) {
	return t.settleAwaitsWithNotificationTx(ctx, tx, st, current, decisions, "")
}

func (t *turn) settleAwaitsWithNotificationTx(
	ctx context.Context,
	tx db.Tx,
	st *store.Store,
	current domain.Session,
	decisions []waitDecision,
	extraNotifSourceID string,
) (int64, []store.PendingToolSettlement, error) {
	settledAt, err := awaitClock(ctx, st, tx, t.now)
	if err != nil {
		return 0, nil, err
	}
	settlements := make([]store.PendingToolSettlement, len(decisions))
	for i, d := range decisions {
		settlements[i] = store.PendingToolSettlement{ExpectedCall: d.call, Result: d.resultAt(settledAt), SettlementKind: domain.SettlementExecuted}
	}
	trailing, consumed, err := prepareCompletionNotificationsTx(ctx, tx, st, current, decisions)
	if err != nil {
		return 0, nil, err
	}
	extraCommit, consumed, err := t.prepareExtraSubagentNotificationTx(ctx, tx, st, current, extraNotifSourceID, consumed)
	if err != nil {
		return 0, nil, err
	}
	if extraCommit != nil {
		trailing = append(trailing, *extraCommit)
	}
	group, err := st.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		ExpectedMainTrackIndex: &current.MainTrackCommitIndex, Settlements: settlements,
		TrailingCommits: trailing, Now: settledAt,
	})
	if err != nil {
		return 0, nil, err
	}
	for _, notifID := range consumed {
		if delErr := st.DeleteSubagentNotification(ctx, tx, current.TenantID, current.ID, notifID); delErr != nil {
			return 0, nil, delErr
		}
	}
	return group.CommitIndex, settlements, nil
}

func (t *turn) prepareExtraSubagentNotificationTx(
	ctx context.Context,
	tx db.Tx,
	st *store.Store,
	current domain.Session,
	extraNotifSourceID string,
	consumed []string,
) (*store.CommitInput, []string, error) {
	if extraNotifSourceID == "" || slices.Contains(consumed, extraNotifSourceID) {
		return nil, consumed, nil
	}
	notif, found, err := st.GetSubagentNotification(ctx, tx, current.TenantID, current.ID, extraNotifSourceID)
	if err != nil || !found {
		return nil, consumed, err
	}
	consumed = append(consumed, extraNotifSourceID)
	_, committed, err := st.FindInput(ctx, tx, current.TenantID, current.ID, extraNotifSourceID)
	if err != nil || committed {
		return nil, consumed, err
	}
	commit, ok := decodeSubagentSteerCommit(notif)
	if !ok {
		return nil, consumed, nil
	}
	actionable, err := t.isSubagentNotificationStillActionable(ctx, tx, current, commit)
	if err != nil || !actionable {
		return nil, consumed, err
	}
	return &commit, consumed, nil
}

func decodeSubagentSteerCommit(notif domain.SubagentNotification) (store.CommitInput, bool) {
	commit, steer, err := decodeSubagentNotificationCommit(notif)
	return commit, err == nil && steer
}

func (t *turn) finishAwaits(ctx context.Context, decisions []waitDecision) {
	calls := make([]domain.PendingToolCall, 0, len(decisions))
	for _, decision := range decisions {
		if !decision.skipListenerCleanup {
			calls = append(calls, decision.call)
		}
	}
	t.deleteWaitListeners(ctx, calls...)
}

// Do not delay an upcoming deadline or hot-loop on one that has already passed.
func awaitRetryDelay(now, deadline time.Time) time.Duration {
	if remaining := deadline.Sub(now); remaining > 0 {
		return min(remaining, deferredTimeoutRetryDelay)
	}
	return deferredTimeoutRetryDelay
}

// Every admitted dynamic wait must have a durable wakeup before registration starts.
func (t *turn) enqueueRegistrationRetriesTx(ctx context.Context, tx db.WriteTx, anchor time.Time, calls []domain.PendingToolCall) error {
	for _, call := range calls {
		if !call.IsDynamicAwait() {
			continue
		}
		if t.timeouts == nil {
			return apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "await timeout scheduler is not configured")
		}
		req := timeoutRequest(t.session.TenantID, t.session.ID, call)
		if _, err := t.timeouts.EnqueueScheduledAtTx(ctx, tx, req, anchor.Add(awaitRetryDelay(anchor, req.TimeoutAt))); err != nil {
			return err
		}
	}
	return nil
}

func (t *turn) scheduleDeferredTimeout(ctx context.Context, call domain.PendingToolCall, atDeadline bool) {
	if t.timeouts == nil || !hasAwaitDeadline(call) {
		return
	}
	schedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deferredTimeoutScheduleCap)
	defer cancel()
	req := timeoutRequest(t.lease.TenantID, t.lease.SessionID, call)
	runAt := req.TimeoutAt
	if !atDeadline {
		now, clockErr := t.awaitTime(schedCtx)
		if clockErr != nil {
			t.log().WarnContext(ctx, "failed to read clock for await retry", slog.Any("error", clockErr))
			return
		}
		runAt = now.Add(awaitRetryDelay(now, runAt))
	}
	if _, err := t.timeouts.EnqueueScheduledAt(schedCtx, req, runAt); err != nil {
		t.log().WarnContext(ctx, "failed to schedule await retry",
			slog.String("tenant_id", t.lease.TenantID.String()),
			slog.String("session_id", t.lease.SessionID.String()),
			slog.String("instance_id", call.InstanceID),
			slog.Any("error", err),
		)
	}
}

func (t *turn) deleteWaitListeners(ctx context.Context, calls ...domain.PendingToolCall) {
	if len(calls) == 0 || !t.events.DynamicEnabled() {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listenerCleanupTimeout)
	defer cancel()
	for i, call := range calls {
		if !call.IsAwaitCall() || call.InstanceID == "" {
			continue
		}
		meta, err := domain.ExtractAwaitMeta(call)
		if err != nil {
			t.log().WarnContext(ctx, "cannot identify settled wait events for cleanup",
				slog.String("instance_id", call.InstanceID), slog.Any("error", err))
			continue
		}
		if len(meta.EventIDs) == 0 {
			// Pure timer waits never register listeners in the events database.
			continue
		}
		if cleanupCtx.Err() != nil {
			t.log().WarnContext(ctx, "best-effort await listener cleanup timed out before completing batch",
				slog.String("tenant_id", t.lease.TenantID.String()),
				slog.String("session_id", t.lease.SessionID.String()),
				slog.Int("remaining_calls", len(calls)-i),
			)
			return
		}
		_, err = t.events.DeleteWaitListeners(cleanupCtx, domain.EventWaitKey{
			TenantID:   t.lease.TenantID,
			SessionID:  t.lease.SessionID,
			InstanceID: call.InstanceID,
		}, meta.EventIDs)
		if err != nil {
			t.log().WarnContext(ctx, "best-effort await listener cleanup failed",
				slog.String("tenant_id", t.lease.TenantID.String()),
				slog.String("session_id", t.lease.SessionID.String()),
				slog.String("instance_id", call.InstanceID),
				slog.Any("error", err),
			)
		}
	}
}

func (t *turn) enqueueParkTimeoutsTx(ctx context.Context, tx db.Tx, current domain.Session, calls []domain.PendingToolCall) error {
	for _, call := range calls {
		if !hasAwaitDeadline(call) {
			continue
		}
		if t.timeouts == nil {
			return apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "await timeout scheduler is not configured")
		}
		if _, err := t.timeouts.EnqueueTx(ctx, tx, timeoutRequest(current.TenantID, current.ID, call)); err != nil {
			return err
		}
	}
	return nil
}
