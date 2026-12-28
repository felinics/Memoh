package runner

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
	"uuid"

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
	call  domain.PendingToolCall
	meta  domain.AwaitMeta
	event *domain.DynamicEvent
}

// Choose the outcome at inspection time, but stamp it only under the session lock.
type waitDecision struct {
	call                domain.PendingToolCall
	resultAt            func(time.Time) domain.ToolResult
	skipListenerCleanup bool
}

type completionTarget struct {
	eventID   string
	sessionID public.SessionID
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
	waits := make([]pendingWait, len(calls))
	var dynamic []*pendingWait
	for i, call := range calls {
		meta, err := t.waitMeta(ctx, call, ctrl == nil)
		if err != nil {
			if ctrl != nil {
				return nil, err
			}
			decisions := singleWait(call, domain.AwaitValidationErrorResult(err))
			// A previous owner may have registered listeners before authorization changed.
			decisions[0].skipListenerCleanup = len(meta.EventIDs) == 0
			return decisions, nil
		}
		waits[i] = pendingWait{call: call, meta: meta}
		if len(meta.EventIDs) != 0 {
			dynamic = append(dynamic, &waits[i])
		}
	}
	// Never declare a timeout from an inspection that started before its deadline.
	now, clockErr := t.awaitTime(ctx)
	if clockErr != nil {
		return nil, clockErr
	}
	if err := t.readWaitEvents(ctx, dynamic, ctrl); err != nil {
		if ctrl == nil && errors.Is(err, eventbus.ErrDynamicEventsDisabled) {
			return singleWait(dynamic[0].call, dynamicEventsDisabledResult()), nil
		}
		return nil, err
	}
	if ctrl != nil && ctrl.EventReady != nil && waits[targetIndex].event == nil {
		return nil, nil
	}
	return resolveWaitResults(waits, targetIndex, now), nil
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

func resolveWaitResults(waits []pendingWait, targetIndex int, inspectedAt time.Time) []waitDecision {
	hit := slices.ContainsFunc(waits, func(w pendingWait) bool { return w.event != nil })
	decisions := make([]waitDecision, 0, len(waits))
	for i := range waits {
		w := &waits[i]
		var resultAt func(time.Time) domain.ToolResult
		switch {
		case w.event != nil:
			resultAt = func(at time.Time) domain.ToolResult { return domain.AwaitEventOccurredResult(w.meta, *w.event, at) }
		case !hit && targetIndex >= 0 && targetIndex != i:
			continue
		case w.call.TimeoutAt != nil && !inspectedAt.Before(*w.call.TimeoutAt):
			resultAt = func(at time.Time) domain.ToolResult { return domain.AwaitTimedOutResult(w.meta, at) }
		case hit:
			resultAt = func(at time.Time) domain.ToolResult { return domain.AwaitInterruptedBySiblingResult(w.meta, at) }
		default:
			continue
		}
		decisions = append(decisions, waitDecision{call: w.call, resultAt: resultAt})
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

// loadCompletionMinSeq reads the primary-committed completion_seq watermarks for any watched
// session completion addresses and releases the primary PostgreSQL reader BEFORE callers enter
// the dedicated events database. If any target session changed completion state while the
// events database was disabled (completion_reset_pending=true), it atomically materializes the
// reconciling Reset (and optional Complete) intents, triggers relay, and returns
// store.ErrProjectionBehind so the caller retries once the events database catches up.
func loadCompletionMinSeq(
	ctx context.Context,
	pool db.TenantTransactor,
	st *store.Store,
	tenantID uuid.UUID,
	eventIDs []string,
) (map[string]int64, error) {
	targets := collectCompletionTargets(eventIDs)
	if len(targets) == 0 || pool == nil || st == nil {
		return map[string]int64{}, nil
	}
	minSeq := make(map[string]int64, len(targets))
	var resetPending []public.SessionID
	err := pool.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		for _, tgt := range targets {
			baseline, readErr := st.GetSessionBaseline(rCtx, r, tenantID, tgt.sessionID)
			if readErr != nil {
				return readErr
			}
			if !baseline.Exists {
				continue
			}
			if baseline.CompletionResetPending {
				resetPending = append(resetPending, tgt.sessionID)
			} else if baseline.CompletionSeq > 0 {
				minSeq[tgt.eventID] = baseline.CompletionSeq
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(resetPending) == 0 {
		return minSeq, nil
	}
	if err := reconcilePendingCompletionResets(ctx, pool, st, tenantID, resetPending); err != nil {
		return nil, err
	}
	return nil, store.ErrProjectionBehind
}

func collectCompletionTargets(eventIDs []string) []completionTarget {
	var targets []completionTarget
	seen := make(map[string]bool)
	for _, raw := range eventIDs {
		ev, err := eventbuspub.ParseDynamicEventID(raw)
		if err != nil || !ev.IsCompletion() || seen[raw] {
			continue
		}
		if sid, ok := ev.SessionID(); ok {
			seen[raw] = true
			targets = append(targets, completionTarget{eventID: raw, sessionID: sid})
		}
	}
	return targets
}

func reconcilePendingCompletionResets(
	ctx context.Context,
	pool db.TenantTransactor,
	st *store.Store,
	tenantID uuid.UUID,
	resetPending []public.SessionID,
) error {
	slices.SortFunc(resetPending, func(a, b public.SessionID) int {
		return cmp.Compare(a.String(), b.String())
	})
	return pool.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		now := time.Now().UTC()
		for _, sid := range resetPending {
			if _, _, recErr := st.ReconcilePendingCompletionReset(txCtx, tx, tenantID, sid, now); recErr != nil {
				return recErr
			}
		}
		return nil
	})
}

func (t *turn) readWaitEvents(ctx context.Context, waits []*pendingWait, ctrl *turncontrol.SystemControl) error {
	if len(waits) == 0 {
		return nil
	}
	// Admission is already durable: drain mode still serves existing waits.
	if !t.events.DynamicEnabled() {
		return eventsReadError{eventbus.ErrDynamicEventsDisabled}
	}
	var ids []string
	for _, w := range waits {
		ids = append(ids, w.meta.EventIDs...)
	}
	seq, err := loadCompletionMinSeq(ctx, t.pool, t.store, t.session.TenantID, ids)
	if errors.Is(err, store.ErrProjectionBehind) {
		return eventsReadError{err}
	}
	if err != nil {
		return err
	}
	evCtx, cancel := context.WithTimeout(ctx, positiveOr(t.eventsOpTimeout, defaultEventsOpTimeout))
	defer cancel()
	if ctrl != nil && ctrl.EventReady != nil {
		valid, verifyErr := t.matchesDelivery(evCtx, *ctrl.EventReady)
		if verifyErr != nil || !valid {
			return verifyErr
		}
	}
	results, err := t.readWaitBatch(evCtx, waits, seq, ctrl == nil)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return eventsReadError{err}
	}
	return bindWaitEvents(waits, results)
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

func (t *turn) readWaitBatch(ctx context.Context, waits []*pendingWait, seq map[string]int64, register bool) ([]domain.EventResolution, error) {
	if register {
		requests := make([]eventbus.RegisterAndReadRequest, len(waits))
		for i, w := range waits {
			requests[i] = eventbus.RegisterAndReadRequest{
				Wait: t.waitKey(w.call.InstanceID), EventIDs: w.meta.EventIDs,
				TimeoutAt: w.call.TimeoutAt.UTC(), CompletionMinSeq: seq,
			}
		}
		return t.events.RegisterAndReadBatch(ctx, requests)
	}
	requests := make([]eventbus.InspectForTimeoutRequest, len(waits))
	for i, w := range waits {
		requests[i] = eventbus.InspectForTimeoutRequest{
			Wait: t.waitKey(w.call.InstanceID), EventIDs: w.meta.EventIDs,
			RequireListeners: true, CompletionMinSeq: seq,
		}
	}
	return t.events.InspectForTimeoutBatch(ctx, requests)
}

func bindWaitEvents(waits []*pendingWait, results []domain.EventResolution) error {
	if len(results) != len(waits) {
		return eventsReadError{errors.New("chat: incomplete wait inspection")}
	}
	for i, res := range results {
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

func (t *turn) remainingCalls() int64 {
	return t.callLimit() - t.callsSinceBudgetAnchor
}

func (t *turn) checkToolBudget(count int) error {
	if int64(count) > t.remainingCalls() {
		return apperr.New(apperr.KindResourceExhausted, public.CodeToolLimit, "tool call limit reached for this turn")
	}
	return nil
}

// The original calls, including untouched siblings, must still match under
// the session lock. Never substitute a newer invocation with the same ID.
func (t *turn) settleActiveAwaits(ctx context.Context, expected []domain.PendingToolCall, decisions []waitDecision) error {
	if err := t.checkToolBudget(len(decisions)); err != nil {
		return err
	}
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

func (t *turn) settleAwaitsTx(ctx context.Context, tx db.Tx, st *store.Store, current domain.Session, decisions []waitDecision) (int64, []store.PendingToolSettlement, error) {
	settledAt, err := awaitClock(ctx, st, tx, t.now)
	if err != nil {
		return 0, nil, err
	}
	settlements := make([]store.PendingToolSettlement, len(decisions))
	for i, d := range decisions {
		settlements[i] = store.PendingToolSettlement{ExpectedCall: d.call, Result: d.resultAt(settledAt), SettlementKind: domain.SettlementExecuted}
	}
	group, err := st.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		ExpectedMainTrackIndex: &current.MainTrackCommitIndex, Settlements: settlements, Now: settledAt,
	})
	return group.CommitIndex, settlements, err
}

func (t *turn) finishAwaits(ctx context.Context, decisions []waitDecision) {
	t.callsSinceBudgetAnchor += int64(len(decisions))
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
