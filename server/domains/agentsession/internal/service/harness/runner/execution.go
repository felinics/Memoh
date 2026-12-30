package runner

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/prefix"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var errStaleExecutionWake = errors.New("chat: execution wait no longer pending")

// Unconfirmed writes leave the work intact.
// The next owner decides from PG, never from a missing receipt.
type handoff struct{ error }

// fencedTransactor verifies the Redis lease before acquiring any PostgreSQL write
// transaction so Redis network I/O never executes while holding a PG connection or lock.
type fencedTransactor struct {
	db.TenantTransactor
	verify func(context.Context) error
}

type progressAccumulator struct {
	streamAnchor       int64
	tailCommitIndex    int64
	streamStartCommit  int64
	hasStreamStart     bool
	streamRequests     int64
	requestsAfterTail  int64
	requestsAfterStart int64
}

type streamTailInfo struct {
	requestIndex     int64
	commitIndex      int64
	startCommitIndex int64
	hasStartCommit   bool
}

func isParkedCancelSnapshot(view store.TurnSnapshot) bool {
	return view.MessageID == "" && view.Cancel != nil && !turncontrol.CancelTargetsQueuedHead(view.Cancel, view.Pending)
}

func (t *turn) execute(live, work context.Context) error {
	ready, err := t.startExecution(live, t.controls())
	if errors.Is(err, errStaleExecutionWake) {
		released, releaseErr := t.turns.ReleaseStaleWake(live, t.lease, t.staleWaitParked)
		if released || releaseErr != nil {
			t.outcome = metrics.TurnOutcomeHandoff
			return releaseErr
		}
		// A control raced the check and its own wake may have seen our lease.
		if err = t.refresh(live); err != nil {
			return err
		}
		ready, err = t.startExecution(live, t.controls())
	}
	if err != nil || !ready {
		return err
	}
	if err := t.runOpenTurn(live, work); err != nil || t.parked {
		return err
	}
	return t.release(live, t.result)
}

func (t *turn) discardDamagedEntries(ctx context.Context, view store.TurnSnapshot) (store.TurnSnapshot, error) {
	for view.Cancel == nil && len(view.Pending) > 0 {
		idx, _, invalid := nextEligibleControl(domain.AgentState{}, view.Pending)
		if invalid == nil {
			break
		}
		t.outcome = metrics.TurnOutcomeFailed
		if err := t.discardBeforeOpen(ctx, view.Pending[idx]); err != nil {
			return view, err
		}
		view = t.controls()
	}
	return view, nil
}

// A damaged envelope may have been valid when a previous owner read it.
// Do not rely on a later idle pass: we can lose the lease after Consume.
func (t *turn) discardBeforeOpen(ctx context.Context, entry store.TurnControl) error {
	// A previous creator or opener may have committed since the idle
	// read. Recheck our grant against that new baseline before discarding.
	for range 2 {
		baseline, _, err := t.verifiedBaseline(ctx)
		if err != nil {
			return err
		}
		err = t.commitWithoutOwner(ctx, baseline, nil)
		if errors.Is(err, store.ErrTurnLeaseLost) {
			continue
		}
		if err != nil {
			return err
		}
		return t.discardInvalid(ctx, entry)
	}
	return store.ErrTurnLeaseLost
}

func (t *turn) runOpenTurn(live, work context.Context) error {
	for t.session.TurnOpen {
		runErr := t.advance(work)
		if t.parked {
			// Park already released the lease. The original receipt and PG turn stay open.
			t.outcome = metrics.TurnOutcomeHandoff
			return nil
		}
		if live.Err() != nil {
			return live.Err()
		}
		if t.closedInStep {
			return runErr
		}
		retry, err := t.close(live, runErr)
		if err != nil || !retry {
			return err
		}
	}
	return nil
}

func (t *turn) startExecution(ctx context.Context, view store.TurnSnapshot) (bool, error) {
	view, err := t.discardDamagedEntries(ctx, view)
	if err != nil {
		return false, err
	}
	if !view.Active() || isParkedCancelSnapshot(view) {
		return false, t.finishWithoutOwner(ctx, view.Cancel)
	}

	t.messageID, t.scope = view.MessageID, view.Scope
	var first turncontrol.Input
	if t.messageID == "" {
		head := view.Pending[0]
		t.openingRaw = head.Raw
		t.messageID, t.scope = head.MessageID, head.Scope
		decoded, _, decErr := turncontrol.DecodeTurnControl(head)
		if decErr != nil {
			t.outcome = metrics.TurnOutcomeFailed
			if err = t.discardBeforeOpen(ctx, head); err != nil {
				return false, err
			}
			return false, t.finishWithoutOwner(ctx, view.Cancel)
		}
		first = decoded
	}
	if first.System != nil && first.System.RecoveryResume == nil {
		return t.startSystemControl(ctx, view.Pending[0], *first.System)
	}
	if err = t.open(ctx, first, view); err != nil {
		if code := rejectionCode(err); code != "" && view.MessageID == "" && first.System == nil {
			t.outcome = metrics.TurnOutcomeFailed
			return false, t.rejectOpening(ctx, view.Pending[0], code, first.IsInput())
		}
		return false, err
	}
	if t.releaseOnly {
		return false, t.release(ctx, t.result)
	}
	return true, t.ackOpening(ctx, view, first)
}

// A pre-turn rejection has no committed decision that can settle a stop.
func (t *turn) rejectOpening(ctx context.Context, head store.TurnControl, code string, input bool) error {
	if !t.session.TurnOpen {
		return t.release(ctx, store.TurnResult{Code: code, InputRejected: input})
	}
	if err := t.consumeReceipt(ctx, head, code); err != nil {
		return err
	}
	return t.releaseForRecovery(ctx)
}

// A committed independent command wins over a late stop for that exact
// delivery. Complete both atomically without retiring the preceding wait.
func (t *turn) releaseIndependent(ctx context.Context, view store.TurnSnapshot, result store.TurnResult) error {
	if len(view.Pending) == 0 || view.Pending[0].Raw != t.openingRaw {
		return store.ErrTurnConflict
	}
	var stopID string
	if cancel := view.Cancel; cancel != nil {
		if cancel.Target != nil || cancel.StopID == "" || !turncontrol.CancelTargetsQueuedHead(cancel, view.Pending) {
			return store.ErrTurnConflict
		}
		stopID = cancel.StopID
	}
	more, err := t.turns.FinishIndependent(ctx, t.lease, view.Pending[0], result, stopID)
	if err == nil && more {
		t.wakePending(ctx, t.lease.TurnKey)
	}
	return err
}

func (t *turn) releaseForRecovery(ctx context.Context) error {
	more, err := t.turns.Relinquish(ctx, t.lease, false)
	if err == nil && more {
		t.wakePending(ctx, t.lease.TurnKey)
	}
	return err
}

func (t *turn) ackOpening(ctx context.Context, view store.TurnSnapshot, first turncontrol.Input) error {
	if !t.session.TurnOpen {
		return nil
	}
	if t.turns != nil {
		if err := t.turns.UnsealClose(ctx, t.lease); err != nil {
			return err
		}
	}
	if first.IsInput() {
		return t.ack(ctx, view.Pending[0])
	}
	if err := t.syncTurnClock(ctx); err != nil {
		return err
	}
	if first.System != nil {
		return t.ack(ctx, view.Pending[0])
	}
	return t.refresh(ctx)
}

func (t *turn) recordBaseline(current domain.Session) {
	t.session = current
	t.baseline = openBaseline{
		RevertClock:          current.RevertClock,
		TurnClock:            current.TurnClock,
		TurnOpen:             current.TurnOpen,
		MainTrackCommitIndex: current.MainTrackCommitIndex,
	}
}

func (t *turn) verifiedBaseline(ctx context.Context) (store.SessionBaseline, time.Time, error) {
	key := t.lease.TurnKey
	var baseline store.SessionBaseline
	err := db.SingleTenantRead(ctx, t.pool, key.TenantID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		baseline, readErr = t.store.GetSessionBaseline(rCtx, r, key.TenantID, key.SessionID)
		return readErr
	})
	if err != nil || t.turns == nil {
		return baseline, time.Time{}, err
	}
	until, err := t.turns.VerifyUntil(ctx, t.lease)
	return baseline, until, err
}

// An empty queue is not proof that a previous owner finished opening the turn.
// Fence that owner before removing the index or settling an accepted stop.
func (t *turn) finishWithoutOwner(ctx context.Context, cancel *store.TurnCancel) error {
	baseline, _, err := t.verifiedBaseline(ctx)
	if err != nil {
		return err
	}
	if cancel == nil && baseline.TurnOpen {
		return t.releaseForRecovery(ctx)
	}
	if err = t.commitWithoutOwner(ctx, baseline, cancel); err != nil {
		return err
	}
	if cancel != nil {
		t.deleteWaitListeners(ctx, t.settledWaits...)
		return t.finishParkedCancel(ctx, cancel.StopID)
	}
	return t.turns.FinishIdle(ctx, t.lease)
}

// With no new turn to advance the clock, publish the new lease digest
// before removing the Redis work that made the session recoverable.
func (t *turn) commitWithoutOwner(ctx context.Context, baseline store.SessionBaseline, cancel *store.TurnCancel) error {
	return t.pool.WithinTenantTx(ctx, t.lease.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		t.settledWaits = nil
		return t.finishWithoutOwnerTx(ctx, tx, baseline, cancel)
	})
}

func (t *turn) finishWithoutOwnerTx(ctx context.Context, tx db.Tx, baseline store.SessionBaseline, cancel *store.TurnCancel) error {
	key := t.lease.TurnKey
	if !baseline.Exists {
		return t.store.ConfirmSessionAbsent(ctx, tx, key.TenantID, key.SessionID)
	}
	locked, err := t.store.LockSessionStateMatchingBaseline(ctx, tx, key.TenantID, key.SessionID, baseline)
	if err != nil {
		return err
	}
	t.session = locked.Session
	// The target survives a crash between discarding a delivery and settling its
	// stop. A stop for that client message cannot cancel a previous closed turn.
	if cancel == nil || !cancelTargetMatches(*cancel, t.session, "") ||
		!t.session.TurnOpen && cancel.TargetScope == store.ScopeClient && cancel.TargetMessageID != "" {
		_, err = t.store.ClaimSessionLeaseLocked(ctx, tx, locked.Session)
		return err
	}
	if cancelled, startErr := t.tryCancelPendingSubagentStartLocked(ctx, tx, locked.Session, *cancel); cancelled || startErr != nil {
		return startErr
	}
	state, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, locked.Session)
	if err != nil {
		return err
	}
	state = state.AtSafePoint()
	if turncontrol.Completed(state) {
		if !locked.Session.TurnOpen {
			_, err = t.store.ClaimSessionLeaseLocked(ctx, tx, locked.Session)
			return err
		}
		return t.closeIfTurnOpen(ctx, tx)
	}
	return t.commitParkedCancel(ctx, tx, locked, state, *cancel)
}

func (t *turn) commitParkedCancel(ctx context.Context, tx db.Tx, locked store.LockedSession, state domain.AgentState, cancel store.TurnCancel) error {
	current := locked.Session
	var err error
	if current.TurnOpen {
		t.session, err = t.store.ClaimSessionLeaseLocked(ctx, tx, current)
	} else {
		t.session, err = t.store.BeginTurnAndAppendLocked(ctx, tx, locked, current.TurnClock, locked.LeaseTokenHash, store.TurnOpenModeUser, state.PendingCalls, nil, time.Time{})
	}
	if err != nil {
		return err
	}
	stopID := turncontrol.ResolveCancelStopID(cancel, current)
	failure := cancel.Reason
	failure.StopCommandID = stopID
	failure.CancelID = stopID
	stop := domain.StopRequest{Failure: failure, UserMessage: failure.Message, ModelMessage: failure.Message}
	if err = t.commitStop(ctx, tx, t.session, state, stop, cancel.CommandID); err != nil {
		return err
	}
	return t.stopLockedTurn(ctx, tx)
}

// LockSessionMatchingBaseline already checked the previous lease and clocks.
// Seal that same turn without issuing a new clock or adopting a pending input.
func (t *turn) closeIfTurnOpen(ctx context.Context, tx db.Tx) error {
	if !t.session.TurnOpen {
		return nil
	}
	return t.stopLockedTurn(ctx, tx)
}

func (t *turn) finishParkedCancel(ctx context.Context, stopID string) error {
	if t.turns == nil {
		return nil
	}
	more, err := t.turns.FinishCancel(ctx, t.lease, stopID, store.TurnResult{
		Clock:       t.session.TurnClock,
		RevertClock: t.session.RevertClock,
	})
	if err == nil && more {
		t.wakePending(ctx, t.lease.TurnKey)
	}
	return err
}

func customerTurnOpen(s domain.Session) bool {
	return s.TurnOpen && s.SystemOriginTurnClock == nil
}

func (t *turn) startSystemControl(ctx context.Context, head store.TurnControl, ctrl turncontrol.SystemControl) (bool, error) {
	baseline, sess, state, err := t.loadSystemControlBaseline(ctx)
	if err != nil {
		return false, err
	}
	if !baseline.Exists {
		return false, t.retireSystemHead(ctx, baseline, head, false, false)
	}
	// Redis may have lost the current message while a customer turn is still
	// open in PostgreSQL. Yield the head for redelivery, not immediate handoff.
	if customerTurnOpen(sess) {
		return false, t.retireSystemHead(ctx, baseline, head, true, ctrl.AwaitTimeout != nil)
	}
	t.session = sess
	switch {
	case ctrl.ScheduleDelivery != nil:
		return t.startScheduleDelivery(ctx, head, *ctrl.ScheduleDelivery, baseline)
	case ctrl.ExecutionUpdated != nil:
		return t.startExecutionUpdated(ctx, head, *ctrl.ExecutionUpdated, baseline, state)
	case ctrl.SubagentNotification != nil:
		return t.startSubagentNotification(ctx, head, *ctrl.SubagentNotification, baseline, state)
	}
	decisions, err := t.resolveSystemAwaits(ctx, state, ctrl)
	if err != nil {
		// Defer without consuming the receipt: the same producer must be able to retry.
		if retryableWaitControl(err) {
			return false, t.retireSystemHead(ctx, baseline, head, true, errors.Is(err, errAwaitNotDue))
		}
		return false, err
	}
	if len(decisions) == 0 && !baseline.TurnOpen {
		return false, t.retireSystemHead(ctx, baseline, head, false, false)
	}
	if running, verifyErr := t.verifySystemStart(ctx); !running {
		return false, verifyErr
	}
	if err := t.commitSystemControlTx(ctx, baseline, state.PendingCalls, decisions); err != nil {
		return false, err
	}
	t.finishAwaits(ctx, decisions)
	return t.finalizeSystemControlStart(ctx, head)
}

// A stop may arrive while looking up a control. Settling it successfully
// still ends this delivery before it can commit a new system turn.
func (t *turn) verifySystemStart(ctx context.Context) (bool, error) {
	err := t.verifyRunningLease(ctx)
	if errors.Is(err, context.Canceled) {
		return false, t.resumeParkedCancel(ctx)
	}
	return err == nil, err
}

// opensNextTurn reports whether the head of an ownerless queue belongs after the
// open turn. A follow-up continues that turn, and a recovery closes it as its own
// work. A command admitted on an earlier clock has already opened it: closing the
// turn would invalidate the command. Form creation follows the revision instead.
func opensNextTurn(first turncontrol.Input, view store.TurnSnapshot, baseline store.SessionBaseline) bool {
	if view.MessageID != "" || first.System != nil || first.IsFollowUp() || !first.MatchesManagedRevision(baseline.RevertClock) {
		return false
	}
	return first.Command == nil || first.Command.Kind == turncontrol.CommandCreateAsk || view.Pending[0].ExpectedTurnClock >= baseline.TurnClock
}

func (t *turn) openingBaseline(ctx context.Context, first turncontrol.Input, view store.TurnSnapshot) (store.SessionBaseline, time.Time, error) {
	baseline, leaseUntil, err := t.verifiedBaseline(ctx)
	if err != nil || !t.store.OwesOpenCompletion(baseline) || !opensNextTurn(first, view, baseline) {
		return baseline, leaseUntil, err
	}
	closed, err := t.closeAnsweredTurn(ctx, baseline)
	if err != nil || !closed {
		return baseline, leaseUntil, err
	}
	return t.verifiedBaseline(ctx)
}

// Redis can lose the owner of an answered turn but keep the queue. Publish that
// answer before the queued control opens a turn of its own, or its input would
// supersede a result nobody has seen. The control keeps its place and receipt.
func (t *turn) closeAnsweredTurn(ctx context.Context, baseline store.SessionBaseline) (bool, error) {
	key := t.lease.TurnKey
	var closed bool
	err := t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		closed = false
		current, err := t.store.LockSessionMatchingBaseline(ctx, tx, key.TenantID, key.SessionID, baseline)
		if err != nil || !current.CompletionResetPending {
			return err
		}
		state, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, current)
		if err != nil || !turncontrol.Completed(state.AtSafePoint()) {
			return err
		}
		_, err = t.store.StopTurnWithPendingLocked(ctx, tx, current, state.PendingCalls, time.Time{})
		closed = err == nil
		return err
	})
	return closed, err
}

func (t *turn) loadSystemControlBaseline(ctx context.Context) (store.SessionBaseline, domain.Session, domain.AgentState, error) {
	baseline, sess, state, err := t.readSystemControlBaseline(ctx)
	if err != nil || !t.store.OwesOpenCompletion(baseline) {
		return baseline, sess, state, err
	}
	if t.turns != nil {
		if err = t.turns.Verify(ctx, t.lease); err != nil {
			return baseline, sess, state, err
		}
	}
	closed, err := t.closeAnsweredTurn(ctx, baseline)
	if err != nil || !closed {
		return baseline, sess, state, err
	}
	return t.readSystemControlBaseline(ctx)
}

func (t *turn) readSystemControlBaseline(ctx context.Context) (store.SessionBaseline, domain.Session, domain.AgentState, error) {
	key := t.lease.TurnKey
	var (
		baseline store.SessionBaseline
		sess     domain.Session
		state    domain.AgentState
	)
	err := db.WithinTenantReadOpts(ctx, t.pool, key.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		baseline, readErr = t.store.GetSessionBaseline(rCtx, r, key.TenantID, key.SessionID)
		if readErr != nil || !baseline.Exists {
			return readErr
		}
		sess, readErr = t.store.GetSession(rCtx, r, key.TenantID, key.SessionID)
		if readErr != nil || customerTurnOpen(sess) {
			return readErr
		}
		state, readErr = turncontrol.StateAtHeadLocked(rCtx, t.store, r, sess)
		return readErr
	})
	return baseline, sess, state.AtSafePoint(), err
}

func (t *turn) retireSystemHead(ctx context.Context, baseline store.SessionBaseline, head store.TurnControl, retry, retryTimer bool) error {
	// The events read may have outlived our lease. Verify after reading the
	// baseline, then compare and fence it in PG without holding a Redis call.
	if err := t.turns.Verify(ctx, t.lease); err != nil {
		return err
	}
	if err := t.commitWithoutOwner(ctx, baseline, nil); err != nil {
		return err
	}
	if !retry {
		return t.releaseSilentSystem(ctx, head, "")
	}
	res, err := t.turns.DeferSystemControl(ctx, t.lease, store.DeferSystemControlParams{Control: head, RetryTimer: retryTimer})
	return t.afterSystemRelease(ctx, res.CancelPending, res.MoreWork, err)
}

func (t *turn) releaseSilentSystem(ctx context.Context, head store.TurnControl, code string) error {
	if t.turns == nil {
		return nil
	}
	res, err := t.turns.ReleaseSilent(ctx, t.lease, head, code)
	return t.afterSystemRelease(ctx, res.CancelPending, res.MoreWork, err)
}

func (t *turn) afterSystemRelease(ctx context.Context, cancelPending, moreWork bool, err error) error {
	if err != nil {
		return err
	}
	if cancelPending {
		return t.resumeParkedCancel(ctx)
	}
	if moreWork {
		t.wakePending(ctx, t.lease.TurnKey)
	}
	return nil
}

func (t *turn) resumeParkedCancel(ctx context.Context) error {
	if err := t.refresh(ctx); err != nil {
		return err
	}
	if view := t.controls(); view.Cancel != nil {
		return t.finishWithoutOwner(ctx, view.Cancel)
	}
	return store.ErrTurnLeaseLost
}

func (t *turn) commitSystemControlTx(
	ctx context.Context,
	baseline store.SessionBaseline,
	expected []domain.PendingToolCall,
	decisions []waitDecision,
) error {
	key := t.lease.TurnKey
	return t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		locked, lockErr := t.lockOpeningSession(txCtx, tx, baseline)
		if lockErr != nil {
			return lockErr
		}
		latest, err := turncontrol.StateAtHeadLocked(txCtx, t.store, tx, locked.Session)
		if err != nil {
			return err
		}
		current := locked.Session
		if !slices.EqualFunc(latest.PendingCalls, expected, domain.PendingToolCall.Equal) {
			return store.ErrTurnLeaseLost
		}
		mode := store.TurnOpenModeSystemStart
		if current.TurnOpen {
			if current.SystemOriginTurnClock == nil {
				return turncontrol.Conflict()
			}
			mode = store.TurnOpenModeSystemTakeover
		}
		if turncontrol.Completed(latest.AtSafePoint()) {
			return t.closeIfTurnOpen(txCtx, tx)
		}
		t.session, err = t.store.BeginTurnAndAppendLocked(txCtx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash, mode, latest.PendingCalls, nil, time.Time{})
		if err != nil {
			return err
		}
		if len(decisions) == 0 {
			// The previous worker committed this group but crashed before AckInternal.
			t.recovering = true
			return nil
		}
		index, _, err := t.settleAwaitsTx(txCtx, tx, t.store, t.session, decisions)
		if err != nil {
			return err
		}
		t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = index, index
		return nil
	})
}

func (t *turn) finalizeSystemControlStart(ctx context.Context, head store.TurnControl) (bool, error) {
	if !t.session.TurnOpen {
		return false, t.releaseSilentSystem(ctx, head, "")
	}
	if t.session.SystemOriginTurnClock == nil || *t.session.SystemOriginTurnClock <= 0 {
		return false, turncontrol.Conflict()
	}
	if t.turns != nil {
		if err := t.turns.UnsealClose(ctx, t.lease); err != nil {
			return false, err
		}
	}
	ownerID := store.NewInternalOwnerID()
	if t.turns != nil {
		if err := t.removeEntry(ctx, head, func(entry store.TurnControl) error {
			return t.turns.AckInternal(ctx, t.lease, entry, ownerID, t.internalTurnTarget())
		}); err != nil {
			return false, err
		}
	}
	t.messageID = ownerID
	t.scope = store.ScopeSystem
	return true, t.notifyProgress(ctx)
}

func cancelTargetMatches(cancel store.TurnCancel, current domain.Session, messageID string) bool {
	target := cancel.Target
	if target == nil {
		return true
	}
	if current.RevertClock != target.RevertClock || target.TurnClock <= 0 {
		return false
	}
	// Redis checked the exact target and owner together before accepting Stop.
	// A successor advances the turn clock but retains that message identity.
	if cancel.MessageID != "" {
		return customerTurnOpen(current) && cancel.MessageID == messageID && current.TurnClock >= target.TurnClock
	}
	if current.TurnOpen && current.SystemOriginTurnClock != nil {
		origin := *current.SystemOriginTurnClock
		return origin > 0 && target.TurnClock >= origin && target.TurnClock <= current.TurnClock
	}
	return current.TurnClock == target.TurnClock
}

func (f fencedTransactor) UnwrapTenantRead() db.TenantTransactor {
	return f.TenantTransactor
}

func (f fencedTransactor) WithinTenantTx(ctx context.Context, tenantID uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	if f.verify != nil {
		if err := f.verify(ctx); err != nil {
			return err
		}
	}
	return f.TenantTransactor.WithinTenantTx(ctx, tenantID, opts, fn)
}

func (t *turn) open(ctx context.Context, first turncontrol.Input, view store.TurnSnapshot) error {
	baseline, leaseUntil, err := t.openingBaseline(ctx, first, view)
	if err != nil {
		return err
	}
	if !baseline.Exists {
		return t.openMissingSession(ctx, first, view, leaseUntil)
	}
	if isClosedStandaloneWrite(baseline.TurnOpen, first, view) {
		return t.openStandaloneWrite(ctx, first, baseline)
	}
	var tail streamTailInfo
	if t.scope != store.ScopeSystem && view.MessageID != "" {
		if tail, err = t.readStreamTailInfo(ctx); err != nil {
			return err
		}
	}
	var rejectedErr error
	sealed := false
	open := func(c context.Context, tx db.Tx) error {
		return t.openLocked(c, tx, first, view, baseline, tail, &rejectedErr, sealed)
	}
	err = t.pool.WithinTenantTx(ctx, t.lease.TenantID, nil, open)
	if errors.Is(err, errParked) {
		if view, err = t.sealOpeningWait(ctx, view); err != nil {
			return err
		}
		sealed = true
		err = t.pool.WithinTenantTx(ctx, t.lease.TenantID, nil, open)
	}
	if err != nil {
		return err
	}
	t.deleteWaitListeners(ctx, t.settledWaits...)
	return rejectedErr
}

// Seal outside the PG lock. A stop may have arrived since the first
// snapshot; recheck the owner and cancellation before retrying the lock.
func (t *turn) sealOpeningWait(ctx context.Context, view store.TurnSnapshot) (store.TurnSnapshot, error) {
	fresh, _, err := t.prepareClose(ctx, nil)
	if err != nil {
		return store.TurnSnapshot{}, err
	}
	if fresh.MessageID != view.MessageID || fresh.Scope != view.Scope {
		return store.TurnSnapshot{}, store.ErrTurnLeaseLost
	}
	if fresh.MessageID == "" && fresh.Cancel != nil {
		// An independent stop must run before the unacknowledged recovery.
		return store.TurnSnapshot{}, store.ErrTurnConflict
	}
	return fresh, nil
}

func isClosedStandaloneWrite(turnOpen bool, first turncontrol.Input, view store.TurnSnapshot) bool {
	// A note queued behind an acknowledged owner is not an idle submission,
	// even if that owner stopped before the worker could consume the note.
	return !turnOpen && view.MessageID == "" && first.Predecessor == "" && first.Command != nil &&
		(first.Command.Kind == turncontrol.CommandProgress || first.Command.Kind == turncontrol.CommandCreateAsk)
}

// A stop for the queued write cancels only that delivery. A stop for the
// parked turn still requires wait settlement and listener cleanup.
func canSettleStandaloneWrite(current domain.Session, first turncontrol.Input, view store.TurnSnapshot) bool {
	return isClosedStandaloneWrite(current.TurnOpen, first, view) && !isParkedCancelSnapshot(view)
}

// Serialize with mirror refreshes and seal the exact delivery before taking
// the session lock. A stop for a parked turn must run ahead of this write.
func (t *turn) sealStandaloneWrite(ctx context.Context) (store.TurnSnapshot, bool, error) {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	view, fresh, err := t.turns.SealStandaloneWrite(ctx, t.lease)
	if err != nil {
		return view, false, err
	}
	if view.MessageID != "" || len(view.Pending) == 0 || view.Pending[0].Raw != t.openingRaw || isParkedCancelSnapshot(view) {
		return view, false, store.ErrTurnConflict
	}
	return view, fresh, t.storeMirror(view)
}

func (t *turn) openStandaloneWrite(ctx context.Context, first turncontrol.Input, baseline store.SessionBaseline) error {
	view, fresh, err := t.sealStandaloneWrite(ctx)
	if err != nil {
		return err
	}
	var rejected error
	var commitPending bool
	err = t.pool.WithinTenantTx(ctx, t.lease.TenantID, nil, func(c context.Context, tx db.Tx) error {
		writeErr := t.openLocked(c, tx, first, view, baseline, streamTailInfo{}, &rejected, true)
		commitPending = writeErr == nil
		return writeErr
	})
	if err != nil {
		// A predecessor or a transaction with an uncertain commit may have
		// saved the note or form without finishing the receipt.
		if fresh && !commitPending && ctx.Err() == nil && !errors.Is(err, store.ErrTurnLeaseLost) && rejectionCode(err) == "" {
			_ = t.turns.UnsealClose(ctx, t.lease)
		}
		return err
	}
	return rejected
}

// Claim the existing fence without opening a turn or disturbing parked waits.
func (t *turn) appendSealedWrite(ctx context.Context, tx db.Tx, cmd turncontrol.Command, cancel *store.TurnCancel, rejected *error) error {
	current, err := t.store.ClaimSessionLeaseLocked(ctx, tx, t.session)
	if err != nil {
		return err
	}
	t.session = current
	if cancel != nil {
		t.setFailure(cancel.Reason, cancel.Reason.Message)
		return nil
	}
	if cmd.Kind == turncontrol.CommandCreateAsk {
		err = askWriteError(t.store.CreateAskLocked(ctx, tx, current, t.messageID, cmd.CreateAsk))
		// Capacity is checked before allocating an ID. Commit only the lease
		// claim in that case; a failed append must roll back the allocation.
		if _, limited := errors.AsType[askLimitError](err); limited {
			*rejected = err
			return nil
		}
		return err
	}
	note, err := turncontrol.ProgressNote(cmd.Text)
	if err == nil {
		err = statemachine.AppendProgressTx(ctx, tx, t.store, current, t.messageID, note)
	}
	if rejectionCode(err) != "" {
		*rejected = err
		return nil
	}
	return err
}

func (t *turn) readStreamTailInfo(ctx context.Context) (streamTailInfo, error) {
	if t.turns == nil || t.messageID == "" {
		return streamTailInfo{}, nil
	}
	tail, err := t.turns.ReadStreamTail(ctx, t.lease.TurnKey, t.messageID)
	if err != nil {
		return streamTailInfo{}, err
	}
	info := streamTailInfo{
		startCommitIndex: tail.StartCommitIndex,
		hasStartCommit:   tail.HasStartCommitIndex,
	}
	if tail.HasFrame {
		_ = turnview.EmitFrame(store.TurnFrame{Payload: tail.Payload}, func(ev op.Event) error {
			if ev.RequestIndex > 0 {
				info.requestIndex = int64(ev.RequestIndex)
			}
			if ev.CommitIndex > 0 {
				info.commitIndex = ev.CommitIndex
			}
			return nil
		})
	}
	return info, nil
}

// A transaction retry or a second pass after sealing must not inherit
// decisions, listener cleanup or cached history from the previous attempt.
func (t *turn) resetOpenAttempt() {
	t.result = store.TurnResult{}
	t.outcome = ""
	t.settledWaits = nil
	t.knownState = nil
	t.openingSubagentStart = nil
	t.hasManagedSubagentStart = false
	t.initialCommits = nil
	t.completedSuccessAt = 0
	t.closedInStep = false
}

func (t *turn) openLocked(ctx context.Context, tx db.Tx, first turncontrol.Input, view store.TurnSnapshot, baseline store.SessionBaseline, tail streamTailInfo, rejected *error, sealed bool) error {
	t.resetOpenAttempt()
	*rejected = nil
	state, locked, err := t.lockOpenState(ctx, tx, view, baseline)
	if err != nil {
		return err
	}
	// A revert may retain the source and the turn clock. Check the locked
	// revision before recovering a receipt or opening a new turn.
	if !first.MatchesManagedRevision(locked.Session.RevertClock) {
		return t.handleOpenRejection(ctx, tx, locked.Session, view, baseline, turncontrol.Conflict(), rejected)
	}
	hasManagedStart, handled, startErr := t.checkSubagentStartForOpenLocked(ctx, tx, locked, first, view, baseline, rejected)
	if handled || startErr != nil {
		return startErr
	}
	t.hasManagedSubagentStart = hasManagedStart
	return t.openCheckedLocked(ctx, tx, locked, first, view, baseline, state, tail, rejected, sealed)
}

func (t *turn) openCheckedLocked(ctx context.Context, tx db.Tx, locked store.LockedSession, first turncontrol.Input, view store.TurnSnapshot, baseline store.SessionBaseline, state domain.AgentState, tail streamTailInfo, rejected *error, sealed bool) error {
	standalone := canSettleStandaloneWrite(locked.Session, first, view)
	if standalone && view.Cancel != nil {
		return t.appendSealedWrite(ctx, tx, *first.Command, view.Cancel, rejected)
	}
	if handled, parkErr := t.tryParkOpening(ctx, tx, locked.Session, first, view, state, sealed); handled {
		return parkErr
	}
	// Recovery reads cannot reject a command that may already have committed.
	if done, recErr := t.reconcileLocked(ctx, tx, locked, first, view, state); recErr != nil {
		return apperr.Wrap(recErr, apperr.KindInternal, public.CodeStoreFailed, "failed to recover turn result")
	} else if done {
		return nil
	}
	start, commits, err := t.openingInput(ctx, tx, first, view, state)
	if err != nil {
		return t.handleOpenRejection(ctx, tx, locked.Session, view, baseline, err, rejected)
	}
	if standalone {
		return t.appendSealedWrite(ctx, tx, *first.Command, nil, rejected)
	}
	if err = t.finalizeOpenLocked(ctx, tx, locked, commits, baseline, state); err != nil {
		return err
	}
	if len(commits) != 0 {
		return nil
	}
	if err = t.settleOpeningSubagentStartLocked(ctx, tx, t.session); err != nil {
		return err
	}
	phase := turncontrol.ProjectPhase(state)
	t.recovering = phase == turncontrol.PhaseToolPending || phase == turncontrol.PhaseNeedsResume
	return t.restoreProgress(ctx, tx, start, view.MessageID != "" || start > 0, tail)
}

// Resolve a lost Ack before rebuilding an answer: the original group has
// already consumed the pending form and is the anchor for recovery.
func (t *turn) openingInput(ctx context.Context, tx db.Tx, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) (int64, []store.CommitInput, error) {
	start, err := t.inputPosition(ctx, tx, first, view, state)
	if err != nil || start != 0 || !first.IsInput() {
		return start, nil, err
	}
	commits, err := t.inputCommits(ctx, tx, t.session, t.messageID, first)
	return 0, commits, err
}

func (t *turn) lockOpeningSession(ctx context.Context, tx db.Tx, baseline store.SessionBaseline) (store.LockedSession, error) {
	locked, err := t.store.WithLease("").LockSessionStateMatchingBaseline(ctx, tx, t.lease.TenantID, t.lease.SessionID, baseline)
	if err != nil {
		return store.LockedSession{}, err
	}
	// An outgoing owner can commit an answer between the baseline read and
	// this lock without changing the turn clock or lease. Re-evaluate its
	// publication before the queued input can supersede that answer.
	current := locked.Session
	if current.TurnOpen && current.CompletionResetPending && current.CommitSeq != baseline.CommitSeq {
		return store.LockedSession{}, store.ErrTurnLeaseLost
	}
	t.recordBaseline(current)
	return locked, nil
}

func (t *turn) lockOpenState(ctx context.Context, tx db.Tx, view store.TurnSnapshot, baseline store.SessionBaseline) (domain.AgentState, store.LockedSession, error) {
	checkWait := t.expectedWait != nil && len(view.Pending) == 0 && view.Cancel == nil
	if checkWait && !baseline.TurnOpen {
		t.staleWaitParked = false
		return domain.AgentState{}, store.LockedSession{}, errStaleExecutionWake
	}
	locked, err := t.lockOpeningSession(ctx, tx, baseline)
	if err != nil {
		return domain.AgentState{}, store.LockedSession{}, err
	}
	t.streamStartCommitIndex = locked.Session.HeadCommitIndex
	state, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, locked.Session)
	if err != nil {
		return domain.AgentState{}, store.LockedSession{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to read turn state")
	}
	state = state.AtSafePoint()
	// The previous owner may have settled this invocation and parked a
	// sibling since the signal was read. Check before advancing the clock.
	if checkWait && !slices.ContainsFunc(state.PendingCalls, t.expectedWait.Equal) {
		t.staleWaitParked = state.Stage == domain.StateStageAwaitPending && !state.HasImmediateOutcome() && store.CanParkExecutionWaits(state.PendingCalls, time.Now())
		return domain.AgentState{}, store.LockedSession{}, errStaleExecutionWake
	}
	return state, locked, nil
}

func (t *turn) finalizeOpenLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	commits []store.CommitInput,
	baseline store.SessionBaseline,
	state domain.AgentState,
) error {
	mode := store.TurnOpenModeUser
	if locked.Session.TurnOpen && locked.Session.SystemOriginTurnClock != nil {
		mode = store.TurnOpenModeSystemTakeover
	} else if t.scope == store.ScopeSystem {
		mode = store.TurnOpenModeSystemStart
	}
	hasInput := len(commits) != 0
	separateInput := hasInput && needsInputSettlement(locked.Session, state)
	opening := commits
	if separateInput {
		opening = nil
	}
	var err error
	t.session, err = t.store.BeginTurnAndAppendLocked(ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash, mode, state.PendingCalls, opening, time.Time{})
	if err != nil {
		return err
	}
	if separateInput {
		var index int64
		t.settledWaits, index, err = statemachine.AppendInputTx(ctx, tx, t.store, t.session, commits)
		if err != nil {
			return err
		}
		t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = index, index
	}
	if hasInput {
		if err = t.settleOpeningSubagentStartLocked(ctx, tx, t.session); err != nil {
			return err
		}
	}
	switch {
	case hasInput && state.Stage == domain.StateStageToolPending:
		// The remaining ordinary calls take precedence over the trailing Steer.
		state.PendingCalls = slices.DeleteFunc(slices.Clone(state.PendingCalls), domain.PendingToolCall.IsAwaitCall)
	case hasInput:
		state = domain.AgentState{Stage: domain.StateStageUserMessage}
	}
	t.knownState = &state
	return nil
}

// A wait needs an atomic settlement group; prior completion watermarks
// require a transactional reset before new input starts the next cycle.
func needsInputSettlement(session domain.Session, state domain.AgentState) bool {
	return len(state.PendingCalls) > 0 || session.CompletionSeq > 0 || session.CompletionResetPending
}

func (t *turn) openMissingSession(ctx context.Context, first turncontrol.Input, view store.TurnSnapshot, leaseUntil time.Time) error {
	var rejection error
	if t.scope != store.ScopeSystem {
		rejection = t.createFirstTurn(ctx, first, view, leaseUntil)
		if rejection == nil || rejectionCode(rejection) == "" {
			return rejection
		}
	}
	// A rejection or stale system control can retire the last delivery. After
	// any attempted creation rolls back, wait for a previous owner's commit.
	if err := t.pool.WithinTenantTx(ctx, t.lease.TenantID, nil, func(c context.Context, tx db.Tx) error {
		return t.store.ConfirmSessionAbsent(c, tx, t.lease.TenantID, t.lease.SessionID)
	}); err != nil {
		return err
	}
	return rejection
}

// Only an unacknowledged client message can carry initial settings.
func (t *turn) createFirstTurn(ctx context.Context, first turncontrol.Input, view store.TurnSnapshot, leaseUntil time.Time) error {
	key := t.lease.TurnKey
	if first.Settings == nil {
		return apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "agent session not found")
	}
	id, parseErr := turncontrol.SessionID(key.TenantID, first.Actor, first.Conversation.String())
	if parseErr != nil || id != key.SessionID || len(view.Pending) == 0 || view.Pending[0].ExpectedTurnClock != 0 {
		return turncontrol.Conflict()
	}
	createParams := store.CreateSessionParams{
		ID:             id,
		TenantID:       key.TenantID,
		ActorID:        &first.Actor,
		ConversationID: &first.Conversation,
		Title:          strings.TrimSpace(first.InitialTitle),
	}
	commits := statemachine.InputCommits(t.messageID, first.Text, first.ExecutionID, first.Attachments, first.Settings)
	return t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		if err := t.store.LockSessionCreation(ctx, tx, key.SessionID); err != nil {
			return err
		}
		// With no row to fence a delayed creator, a successor may already have
		// retired this delivery. Check the observed lease after taking the lock.
		if !leaseUntil.IsZero() && !time.Now().Before(leaseUntil) {
			return store.ErrTurnLeaseLost
		}
		current, records, err := t.store.CreateSessionAndOpenTurn(ctx, tx, createParams, commits)
		if err != nil {
			if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeSessionAlreadyExists {
				return store.ErrTurnLeaseLost
			}
			return err
		}
		t.session = current
		t.initialCommits = records
		t.knownState = &domain.AgentState{Stage: domain.StateStageUserMessage}
		return nil
	})
}

// Claim the session lease digest in PostgreSQL before settling a pre-turn rejection in Redis
// so a paused prior owner cannot commit against an unchanged baseline.
func (t *turn) handleOpenRejection(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	view store.TurnSnapshot,
	baseline store.SessionBaseline,
	cause error,
	rejected *error,
) error {
	if t.lease.Token == "" || !baseline.Exists || current.TurnOpen || view.MessageID != "" || rejectionCode(cause) == "" {
		return cause
	}
	if t.openingSubagentStart != nil {
		code := rejectionCode(cause)
		failure := domain.CompletedFailurePayload{
			Kind:        domain.FailureKindFailed,
			AbortReason: domain.AbortReasonFailed,
			Message:     "Subagent opening task rejected: " + code,
		}
		if failErr := t.failPendingSubagentStartLocked(ctx, tx, current, *t.openingSubagentStart, code, failure); failErr != nil {
			return failErr
		}
		*rejected = cause
		return nil
	}
	if _, claimErr := t.store.ClaimSessionLeaseLocked(ctx, tx, current); claimErr != nil {
		return claimErr
	}
	*rejected = cause
	return nil
}

func (t *turn) reconcileLocked(ctx context.Context, tx db.Tx, locked store.LockedSession, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) (bool, error) {
	standaloneCommand := first.Command != nil && !joinsTurn(*first.Command)
	if locked.Session.TurnOpen && standaloneCommand && isParkableAwaitState(state) {
		// A standalone delivery (including a retry after a lost receipt)
		// must not advance the interrupted wait's clock.
		current, err := t.store.ClaimSessionLeaseLocked(ctx, tx, locked.Session)
		if err != nil {
			return false, err
		}
		t.session, t.knownState = current, &state
		return true, nil
	}
	if !locked.Session.TurnOpen && view.MessageID != "" && view.Cancel != nil && isParkableAwaitState(state) {
		if !matchesParkedOwner(locked.Session, view) {
			return false, store.ErrTurnConflict
		}
		return true, t.commitParkedCancel(ctx, tx, locked, state, *view.Cancel)
	}
	done, err := t.reconcileClose(ctx, tx, first, view, state, turncontrol.ProjectPhase(state))
	if err == nil && done && !locked.Session.TurnOpen && t.lease.Token != "" {
		// Replaying a receipt does not advance the fence on its own.
		_, err = t.store.ClaimSessionLeaseLocked(ctx, tx, locked.Session)
	}
	return done, err
}

// The first pass requests a seal. On the second pass only an open wait
// needs timer registration; a closed wait proceeds to receipt recovery.
func (t *turn) tryParkOpening(ctx context.Context, tx db.Tx, current domain.Session, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState, sealed bool) (bool, error) {
	if !canFinishWait(current, first, view, state) {
		return false, nil
	}
	if !sealed {
		return true, errParked
	}
	if !current.TurnOpen {
		return false, nil
	}
	return true, t.parkRecoveredTimers(ctx, tx, current, state)
}

func canFinishWait(current domain.Session, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) bool {
	if view.Cancel != nil || (view.MessageID == "" && first.System == nil) || !isParkableAwaitState(state) {
		return false
	}
	if !current.TurnOpen {
		return true
	}
	for _, call := range state.PendingCalls {
		if call.Kind != domain.PendingCallKindAwaitEvent || !hasAwaitDeadline(call) {
			return false
		}
		meta, err := domain.ExtractAwaitMeta(call)
		if err != nil || len(meta.EventIDs) != 0 {
			return false
		}
	}
	return true
}

// Timers need no external registration. Claim and park on the original
// clock, leaving any queued client delivery for the next owner.
func (t *turn) parkRecoveredTimers(ctx context.Context, tx db.Tx, current domain.Session, state domain.AgentState) error {
	claimed, err := t.store.ClaimSessionLeaseLocked(ctx, tx, current)
	if err != nil {
		return err
	}
	t.session = claimed
	return t.parkLocked(ctx, tx, claimed, state.PendingCalls)
}

// Closing clears the system origin in PG. Only the clocks published with
// this Redis owner can prove a stop accepted before the close still applies.
func matchesParkedOwner(current domain.Session, view store.TurnSnapshot) bool {
	active, cancel := view.ActiveTarget, view.Cancel
	if active == nil || cancel == nil || view.MessageID == "" || cancel.StopID == "" || cancel.CommandID != "" {
		return false
	}
	if active.RevertClock != current.RevertClock || active.TurnClock != current.TurnClock ||
		active.OriginTurnClock <= 0 || active.OriginTurnClock > active.TurnClock {
		return false
	}
	if cancel.TargetScope != view.Scope || (view.Scope != store.ScopeClient && view.Scope != store.ScopeSystem) {
		return false
	}
	if cancel.Target == nil {
		return cancel.TargetMessageID == view.MessageID
	}
	return matchesParkedTarget(view, *active, *cancel)
}

func matchesParkedTarget(view store.TurnSnapshot, active store.InternalTurnTarget, cancel store.TurnCancel) bool {
	target := cancel.Target
	if target.RevertClock != active.RevertClock || target.TurnClock < active.OriginTurnClock || target.TurnClock > active.TurnClock {
		return false
	}
	if view.Scope == store.ScopeSystem {
		return cancel.MessageID == "" && cancel.TargetMessageID == ""
	}
	return cancel.MessageID == view.MessageID && cancel.TargetMessageID == view.MessageID
}

// Before Ack a standalone control still sits at the queue head. Its own
// decision, not a previous turn's terminal state, identifies a lost Finish.
func (t *turn) reconcileClose(ctx context.Context, tx db.Tx, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState, phase turncontrol.WatchdogAgentPhase) (bool, error) {
	if view.Cancel != nil && (view.Cancel.CommandID != "" || t.session.TurnOpen && view.MessageID != "") {
		return t.reconcileCancelledClose(ctx, tx, first, view, state)
	}
	// A queued recovery does not own the wait. Retire it unless no execution
	// wait has an independent deadline and the recovery matches this frontier.
	// An acknowledged owner, including a system one, takes over its own wait.
	if handled, releaseOnly := t.shouldReleaseQueuedExecutionRecovery(first, view, state); handled {
		t.releaseOnly = releaseOnly
		return releaseOnly, nil
	}
	if t.canReconcileParked(first, view, state, phase) {
		if err := t.closeIfTurnOpen(ctx, tx); err != nil {
			return false, err
		}
		return true, t.readTerminal(ctx, tx, t.session, state)
	}
	if t.session.TurnOpen {
		return false, nil
	}
	// A queued recovery may outlive the turn it observed. A different
	// closed frontier needs its own recovery, not a new turn for this one.
	if first.System != nil && first.System.RecoveryResume != nil && !t.baseline.matches(*first.System.RecoveryResume) {
		return true, nil
	}
	return t.reconcileReceipt(ctx, tx, first, view, state)
}

func (t *turn) shouldReleaseQueuedExecutionRecovery(first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) (bool, bool) {
	if first.System == nil || !turncontrol.HasExecutionWait(state) || state.HasImmediateOutcome() || view.Cancel != nil {
		return false, false
	}
	if t.session.TurnOpen && !slices.ContainsFunc(state.PendingCalls, domain.PendingToolCall.HasExecutionDeadline) &&
		first.System.RecoveryResume != nil && t.baseline.matches(*first.System.RecoveryResume) {
		return true, false
	}
	return true, true
}

func (t *turn) reconcileCancelledClose(ctx context.Context, tx db.Tx, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) (bool, error) {
	if !t.session.TurnOpen {
		return t.reconcileReceipt(ctx, tx, first, view, state)
	}
	// Finish the interrupted turn under the locked baseline. Beginning a
	// new turn would invalidate the clocks of untouched queued commands.
	current, err := t.store.ClaimSessionLeaseLocked(ctx, tx, t.session)
	if err != nil {
		return false, err
	}
	t.session = current
	if err = t.settleStop(ctx, tx, current, state, view); err != nil {
		return false, err
	}
	return true, t.closeAfterSettlement(ctx, tx, state)
}

func (t *turn) canReconcileParked(first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState, phase turncontrol.WatchdogAgentPhase) bool {
	if phase != turncontrol.PhaseParked || turncontrol.HasExecutionWait(state) {
		return false
	}
	// An open wait may have lost its owner before listener registration and
	// timeout scheduling. A follow-up at the queue head continues the open turn;
	// any other control starts its own once the predecessor has closed.
	if t.session.TurnOpen && (isParkableAwaitState(state) || hasSameTurnFollowUp(view, t.session)) {
		return false
	}
	return (view.MessageID != "" || first.System != nil) && (view.Cancel == nil || turncontrol.Completed(state))
}

func hasSameTurnFollowUp(view store.TurnSnapshot, session domain.Session) bool {
	if view.MessageID == "" || len(view.Pending) == 0 {
		return false
	}
	in, _, err := turncontrol.DecodeTurnControl(view.Pending[0])
	return err == nil && in.IsFollowUp() && in.MatchesManagedRevision(session.RevertClock)
}

func (t *turn) reconcileReceipt(ctx context.Context, r db.Reader, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) (bool, error) {
	current := t.session
	if view.Cancel != nil {
		stop, found, err := turncontrol.ResolveStopRecordLocked(ctx, t.store, r, current, state, view.Cancel)
		if err != nil {
			return false, err
		}
		if found {
			return true, t.readFailure(ctx, r, stop)
		}
		if view.Cancel.CommandID != "" {
			// A late stop can bind an already committed summary before Finish.
			return t.recoverStandalone(ctx, r, current, view, state)
		}
	}
	if first.IsInput() && (turncontrol.Completed(state) || isParkableAwaitState(state)) {
		if _, found, err := t.store.FindInput(ctx, r, current.TenantID, current.ID, t.messageID); err != nil {
			return false, err
		} else if found {
			return true, t.readTerminal(ctx, r, current, state)
		}
	}
	if first.Command == nil {
		return false, nil
	}
	stopKey := domain.ControlFailureSourceID(t.messageID)
	stop, found, err := t.store.FindInput(ctx, r, current.TenantID, current.ID, stopKey)
	if err != nil {
		return false, err
	}
	if found {
		return true, t.readFailure(ctx, r, *stop)
	}
	decision, err := t.findControl(ctx, r, t.messageID, first.Command.Kind)
	if err != nil {
		return false, err
	}
	return t.recoverControl(ctx, r, current, decision, state, false)
}

// While the turn is open or a stop names this command, only an independent
// decision can defeat the stop. Otherwise a committed continuation belongs to
// the closed turn even if Join was lost.
func (t *turn) recoverControl(ctx context.Context, r db.Reader, current domain.Session, decision *controlDecision, state domain.AgentState, stopBound bool) (bool, error) {
	if decision == nil {
		return false, nil
	}
	if settlesIndependently(decision.code, decision.join) {
		t.result = store.TurnResult{Code: decision.code}
		return true, nil
	}
	if current.TurnOpen || stopBound {
		return false, nil
	}
	if current.TurnClock <= 0 || !turncontrol.Completed(state) && !isParkableAwaitState(state) {
		return true, errors.New("chat: missing terminal turn for committed continuation")
	}
	if err := t.readTerminal(ctx, r, current, state); err != nil {
		return true, err
	}
	t.result.Clock = current.TurnClock
	return true, nil
}

func (t *turn) inputPosition(ctx context.Context, r db.Reader, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) (int64, error) {
	current := t.session
	if t.scope == store.ScopeSystem {
		return 0, nil
	}
	if first.Command != nil {
		if first.Command.Kind == turncontrol.CommandCreateAsk {
			if create := first.Command.CreateAsk; create == nil || current.RevertClock != create.ExpectedRevertClock {
				return 0, turncontrol.Conflict()
			}
			return 0, nil
		}
		// An open fence can belong to this unacknowledged command. A closed
		// fence without its decision must still match the admission clock.
		if !current.TurnOpen && current.TurnClock != view.Pending[0].ExpectedTurnClock {
			return 0, turncontrol.Conflict()
		}
		return 0, nil
	}
	original, found, err := t.store.FindInput(ctx, r, current.TenantID, current.ID, t.messageID)
	if err == nil && !found && view.MessageID != "" {
		original, found, err = t.store.FindInput(ctx, r, current.TenantID, current.ID, domain.ControlSourceID(t.messageID))
	}
	if err != nil {
		return 0, err
	}
	if found {
		return original.CommitIndex, nil
	}
	if !first.IsInput() {
		return 0, nil
	}
	return 0, t.checkQueuedMessage(ctx, r, first, view, state)
}

func (t *turn) checkQueuedMessage(ctx context.Context, r db.Reader, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) error {
	current := t.session
	if !first.IsFollowUp() && current.TurnClock != view.Pending[0].ExpectedTurnClock {
		return turncontrol.Conflict()
	}
	if current.TurnClock == 0 {
		return nil
	}
	// A new child already has a settings commit but no previous turn to complete.
	if handled, checkErr := t.checkQueuedChildInput(ctx, r, current, t.hasManagedSubagentStart); handled || checkErr != nil {
		return checkErr
	}
	// A closed turn can retain an old wait even without a live queue owner.
	// The pending snapshot takes precedence and is settled before inference.
	if !turncontrol.Completed(state) && ((current.TurnOpen && !turncontrol.HasExecutionWait(state)) || !slices.ContainsFunc(state.PendingCalls, domain.PendingToolCall.IsAwaitCall)) {
		return turncontrol.Conflict()
	}
	if view.Cancel != nil {
		return nil
	}
	return turncontrol.CheckTargetLocked(ctx, t.store, r, current)
}

func isInitialChildInput(session domain.Session) bool {
	return session.SessionType == domain.SessionTypeSubagent && session.ParentSessionID != nil &&
		!session.TurnOpen && session.TurnClock == 1 && session.HeadCommitIndex == 1 && session.RevertClock == 0
}

// streamProgressLowerBound returns the tightest AfterCommitIndex needed to compute
// restoredStreamSequence(tail). When no lower bound is active, needQuery is false.
func streamProgressLowerBound(streamAnchor int64, tail streamTailInfo) (int64, bool) {
	var (
		after int64
		bound bool
	)
	include := func(idx int64) {
		if idx < 0 {
			idx = 0
		}
		if !bound || idx < after {
			after, bound = idx, true
		}
	}
	if streamAnchor > 0 {
		include(streamAnchor)
	} else if tail.hasStartCommit {
		include(tail.startCommitIndex)
	}
	if tail.commitIndex > 0 {
		include(tail.commitIndex)
	}
	return after, bound
}

// restoreProgress reconstructs strictly monotonic requestIndex on takeover of a
// customer stream from anchored PG stream requests, the Redis stream tail (including
// committed requests after the tail frame's commit index), and the recorded
// stream-start commit index.
func (t *turn) restoreProgress(ctx context.Context, r db.Reader, streamAnchor int64, restoreStream bool, tail streamTailInfo) error {
	if !restoreStream || t.scope == store.ScopeSystem {
		t.requestIndex = 0
		return nil
	}
	acc := progressAccumulator{
		streamAnchor:      streamAnchor,
		tailCommitIndex:   tail.commitIndex,
		streamStartCommit: tail.startCommitIndex,
		hasStreamStart:    tail.hasStartCommit,
	}
	if after, needQuery := streamProgressLowerBound(streamAnchor, tail); needQuery && after < t.session.HeadCommitIndex {
		page := store.ListCommitsRangeParams{
			TenantID:            t.session.TenantID,
			SessionID:           t.session.ID,
			GroupLimit:          32,
			ExpectedRevertClock: &t.session.RevertClock,
			Range: store.CommitRange{
				AfterCommitIndex: after,
				UpToCommitIndex:  &t.session.HeadCommitIndex,
				CommitTypes: []domain.CommitType{
					domain.CommitTypeLogProviderRequest,
					domain.CommitTypeCompactionPoint,
				},
			},
		}
		for {
			records, next, err := t.store.ListCommitPage(ctx, r, page)
			if err != nil {
				return err
			}
			acc.consumeRecords(records)
			if next == nil {
				break
			}
			page.Range = *next
		}
	}
	restoredSeq := acc.restoredStreamSequence(tail)
	if restoredSeq < 0 || restoredSeq > math.MaxInt32 {
		return errors.New("chat: restored request index out of range")
	}
	t.requestIndex = int32(restoredSeq)
	return nil
}

func (a *progressAccumulator) restoredStreamSequence(tail streamTailInfo) int64 {
	fromTail := tail.requestIndex + a.requestsAfterTail
	if a.streamAnchor > 0 {
		return max(a.streamRequests, fromTail)
	}
	return max(fromTail, a.requestsAfterStart)
}

func (a *progressAccumulator) consumeRecords(records []domain.CommitRecord) {
	for len(records) != 0 {
		index := records[0].CommitIndex
		end := 1
		for end < len(records) && records[end].CommitIndex == index {
			end++
		}
		group := records[:end]
		records = records[end:]

		requests := groupLoggedRequest(group)
		if a.streamAnchor == 0 || index > a.streamAnchor {
			a.streamRequests += requests
		}
		if a.tailCommitIndex > 0 && index > a.tailCommitIndex {
			a.requestsAfterTail += requests
		}
		if a.hasStreamStart && index > a.streamStartCommit {
			a.requestsAfterStart += requests
		}
	}
}

// groupLoggedRequest reports whether one single commit_index group contains
// a non-compaction model request.
func groupLoggedRequest(group []domain.CommitRecord) int64 {
	var (
		logged    bool
		compacted bool
	)
	for _, rec := range group {
		switch rec.CommitType {
		case domain.CommitTypeLogProviderRequest:
			logged = true
		case domain.CommitTypeCompactionPoint:
			compacted = true
		default:
		}
	}
	if logged && !compacted {
		return 1
	}
	return 0
}

func (t *turn) machine(control string) (domain.AgentStateMachine, error) {
	owned := t.store
	if control != "" {
		owned = owned.WithControl(control)
	}
	tx := t.pool
	spec := domain.ProviderTurn{
		TenantID: t.session.TenantID, SessionID: t.session.ID, Fence: t.session.Fence(),
		Tools:                 []llm.ToolDefinition{workspaceConnectTool()},
		AwaitTool:             new(eventAwaitTool()),
		SystemPrompt:          prefix.SystemPrompt,
		Now:                   t.now,
		Restore429:            t.turns != nil && control == "",
		RetryDelay:            t.retryDelay,
		AcceptNewDynamicWaits: t.events.AcceptsNewDynamicWaits,
		EnableTurnCache:       control == "",
		ACPBridge:             t.acpBridge,
	}
	t.configurePrefix(&spec)
	if t.mediaStore != nil {
		spec.ResolveMedia = t.mediaStore.ResolveBatch
	}
	if spec.EnableTurnCache && len(t.initialCommits) > 0 && t.session.HeadCommitIndex == 1 && !t.recovering {
		sessCopy := t.session
		spec.InitialSession = &sessCopy
		spec.InitialCommits = t.initialCommits
		t.initialCommits = nil
	}
	if t.turns != nil {
		if t.lease.TenantID == spec.TenantID && t.lease.SessionID == spec.SessionID {
			spec.WorkerFence = t.lease.WorkerFence()
		}
		tx = fencedTransactor{TenantTransactor: t.pool, verify: t.verifyRunningLease}
		if control == "" {
			spec.BeforeModelDispatch = t.checkDispatchControls
			spec.WaitForSteer = t.waitForSteer
			spec.BeforeTerminalCommit = t.sealBeforeTerminalCommit
			spec.OnTurnClosed = func() { t.closedInStep = true }
		} else {
			spec.BeforeModelDispatch = t.verifyRunningLease
		}
	}
	return statemachine.New(spec, tx, owned, t.models, t.enqueueRegistrationRetriesTx)
}

func (t *turn) loadMCPIndex(ctx context.Context, view *domain.AgentContextPrefix) {
	if t.mcpSummaryLoader == nil || !view.Workspace.CLI || !view.Workspace.CanAgent {
		return
	}
	if actorID, err := t.resolveSessionActorID(ctx, t.lease.TenantID); err == nil {
		view.MCPServers, _ = t.mcpSummaryLoader(ctx, t.lease.TenantID, actorID)
	}
}

func (t *turn) configurePrefix(spec *domain.ProviderTurn) {
	lease := t.lease
	workspace := t.workspaceOperations != nil && lease.TenantID == spec.TenantID && lease.SessionID == spec.SessionID
	if workspace {
		spec.WorkspaceTools = workspaceTools
	} else if t.session.SessionType != domain.SessionTypeSubagent && t.session.Title == "" {
		return
	}
	spec.LoadPrefix = func(ctx context.Context, cwd *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
		var view domain.AgentContextPrefix
		if workspace && cwd != nil && cwd.Validate() == nil {
			req := public.BindingRequest{TenantID: lease.TenantID, SessionID: lease.SessionID, WorkerFence: lease.WorkerFence()}
			var err error
			view, err = t.prefix.Load(ctx, cwd, req, t.workspaceOperations.WorkspaceCapabilities)
			if err != nil {
				return view, err
			}
		}
		t.populateSubagentPrefix(ctx, &view)
		t.loadMCPIndex(ctx, &view)
		return view, ctx.Err()
	}
}

func (t *turn) verifyRunningLease(ctx context.Context) error {
	if t.turns == nil {
		return nil
	}
	err := t.turns.VerifyRunning(ctx, t.lease)
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, store.ErrTurnLeaseLost) {
		return err
	}
	return errors.Join(domain.ErrDispatchCheckFailed, err)
}

func (t *turn) sealBeforeTerminalCommit(ctx context.Context) (bool, error) {
	if len(t.controls().Pending) != 0 {
		return false, nil
	}
	snapshot, _, err := t.prepareClose(ctx, nil)
	if err != nil {
		return false, errors.Join(domain.ErrDispatchCheckFailed, err)
	}
	if snapshot.Cancel != nil {
		return false, context.Canceled
	}
	if len(snapshot.Pending) != 0 {
		if unsealErr := t.turns.UnsealClose(ctx, t.lease); unsealErr != nil {
			return false, errors.Join(domain.ErrDispatchCheckFailed, unsealErr)
		}
		return false, nil
	}
	return true, nil
}

func (t *turn) advance(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	machine, err := t.machine("")
	if err != nil {
		return err
	}
	return t.drive(ctx, machine)
}

// runRecoveryStep executes the unified takeover recovery check shared between
// Watchdog-enqueued SystemKindRecoveryResume controls and direct Worker handoffs.
func (t *turn) runRecoveryStep(ctx context.Context, machine domain.AgentStateMachine, state domain.AgentState) error {
	if !needsRecovery(state, turncontrol.HasRunnableInput(t.controls().Pending, t.session)) {
		return nil
	}
	if _, err := machine.Resume(ctx, domain.ResumeReasonRecovery); err != nil {
		return err
	}
	if t.turns != nil {
		return t.turns.Notify(ctx, t.lease)
	}
	return nil
}

func needsRecovery(state domain.AgentState, queued bool) bool {
	// Inspect bound starts and stops. Bound patches have no safe inspection
	// or retry; the worker settles them as unknown. Only reads may repeat.
	// Recovery may still interrupt unbound siblings.
	if state.Stage == domain.StateStageToolPending {
		return len(state.PendingCalls) == 0 || slices.ContainsFunc(state.PendingCalls, func(call domain.PendingToolCall) bool {
			return call.DispatchID == "" && !call.IsAwaitCall()
		})
	}
	return !queued && state.Stage != domain.StateStageResuming && state.CanResume(domain.ResumeReasonRecovery)
}

func (t *turn) locked(ctx context.Context, fn func(context.Context, db.Tx, domain.Session) error) error {
	if err := t.verifyRunningLease(ctx); err != nil {
		return err
	}
	return t.lockedPG(ctx, fn)
}

func (t *turn) lockedPG(ctx context.Context, fn func(context.Context, db.Tx, domain.Session) error) error {
	return t.pool.WithinTenantTx(ctx, t.session.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		current, err := t.store.LockTurn(ctx, tx, t.stopParams())
		if err != nil {
			return err
		}
		if !current.TurnOpen {
			return turncontrol.Conflict()
		}
		return fn(ctx, tx, current)
	})
}

func (t *turn) stopParams() store.StopTurnParams {
	return store.StopTurnParams{TenantID: t.session.TenantID, SessionID: t.session.ID, Fence: t.session.Fence()}
}

func (t *turn) close(ctx context.Context, runErr error) (bool, error) {
	view, proceed, err := t.prepareClose(ctx, runErr)
	if err != nil {
		return false, err
	}
	if !proceed {
		return false, runErr
	}
	// When parking on AwaitPending, abort parking if a new control arrived before SealForClose
	// (unseal and loop to consume it); if a cancel arrived, fall through to Stop settlement.
	if errors.Is(runErr, errParked) && view.Cancel == nil && len(view.Pending) > 0 {
		if t.turns != nil {
			if unsealErr := t.turns.UnsealClose(ctx, t.lease); unsealErr != nil {
				return false, unsealErr
			}
		}
		return true, nil
	}
	result := t.result
	err = t.lockedPG(ctx, func(txCtx context.Context, tx db.Tx, current domain.Session) error {
		t.result, t.outcome = result, ""
		t.settledWaits = nil
		return t.closeLocked(txCtx, tx, current, view, runErr)
	})
	if err == nil {
		t.deleteWaitListeners(ctx, t.settledWaits...)
	}
	return false, err
}

func (t *turn) closeLocked(ctx context.Context, tx db.Tx, current domain.Session, view store.TurnSnapshot, runErr error) error {
	t.session = current
	// A cached success is evidence for this head only, never for a pending command.
	state := domain.AgentState{Stage: domain.StateStageCompletedSuccess}
	if runErr != nil || t.completedSuccessAt <= 0 || current.HeadCommitIndex != t.completedSuccessAt || view.Cancel != nil {
		var err error
		state, err = turncontrol.StateAtHeadLocked(ctx, t.store, tx, current)
		if err != nil {
			return err
		}
	}
	safe := state.AtSafePoint()
	if errors.Is(runErr, errParked) && view.Cancel == nil {
		return t.closeParkedLocked(ctx, tx, current, safe)
	}
	if settleErr := t.settleHead(ctx, tx, current, safe, view, runErr); settleErr != nil {
		return settleErr
	}
	return t.closeAfterSettlement(ctx, tx, safe)
}

func (t *turn) closeAfterSettlement(ctx context.Context, tx db.Tx, before domain.AgentState) error {
	// StopTx settles the entire locked set and records it for cleanup.
	// Recovering an independent decision, even under cancellation, leaves
	// those calls untouched and still in need of registration.
	if t.baseline.TurnOpen && isParkableAwaitState(before) && len(t.settledWaits) == 0 {
		return nil
	}
	return t.stopLockedTurn(ctx, tx)
}

func (t *turn) closeParkedLocked(ctx context.Context, tx db.Tx, current domain.Session, safe domain.AgentState) error {
	if turncontrol.Completed(safe) {
		if err := t.readTerminal(ctx, tx, current, safe); err != nil {
			return err
		}
	} else if !isParkableAwaitState(safe) || !slices.EqualFunc(safe.PendingCalls, t.armedWaits, domain.PendingToolCall.Equal) {
		return turncontrol.Conflict()
	}
	return t.parkLocked(ctx, tx, current, safe.PendingCalls)
}

func (t *turn) parkLocked(ctx context.Context, tx db.Tx, current domain.Session, pending []domain.PendingToolCall) error {
	if err := t.enqueueParkTimeoutsTx(ctx, tx, current, pending); err != nil {
		return err
	}
	stopped, err := t.store.StopTurnWithPendingLocked(ctx, tx, current, pending, time.Time{})
	if err == nil {
		t.session = stopped
	}
	return err
}

func (t *turn) stopLockedTurn(ctx context.Context, tx db.Tx) error {
	stopped, err := t.store.StopTurnLocked(ctx, tx, t.session, time.Time{})
	if err == nil {
		t.session = stopped
	}
	return err
}

func (t *turn) prepareClose(ctx context.Context, runErr error) (store.TurnSnapshot, bool, error) {
	_, deferred := errors.AsType[handoff](runErr)
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	if t.turns != nil {
		view, err := t.turns.SealForClose(ctx, t.lease, store.CancelCommand{}, deferred)
		if err != nil {
			return store.TurnSnapshot{}, false, err
		}
		if err := t.storeMirror(view); err != nil {
			return store.TurnSnapshot{}, false, err
		}
	}
	view := t.controls()
	return view, !deferred || view.Cancel != nil, nil
}

func (t *turn) settleHead(ctx context.Context, tx db.Tx, current domain.Session, state domain.AgentState, view store.TurnSnapshot, runErr error) error {
	if view.Cancel != nil {
		return t.settleStop(ctx, tx, current, state, view)
	}
	switch {
	case errors.Is(runErr, errCommandDone):
		return t.settleCommand(ctx, tx, current)
	case runErr != nil && (!turncontrol.Completed(state) || view.MessageID == ""):
		return t.commitStop(ctx, tx, current, state, stopRequest(current.TurnClock, runErr), "")
	case !turncontrol.Completed(state):
		return turncontrol.Conflict()
	default:
		return t.readTerminal(ctx, tx, current, state)
	}
}

func (t *turn) settleStop(ctx context.Context, tx db.Tx, current domain.Session, state domain.AgentState, view store.TurnSnapshot) error {
	if !cancelTargetMatches(*view.Cancel, current, view.MessageID) {
		return turncontrol.Conflict()
	}
	// A completed head may predate a queued summary that was just interrupted.
	if view.Cancel.CommandID != "" {
		stop, found, err := turncontrol.ResolveStopRecordLocked(ctx, t.store, tx, current, state, view.Cancel)
		if err != nil {
			return err
		}
		if found {
			return t.readFailure(ctx, tx, stop)
		}
	} else if view.MessageID != "" && turncontrol.Completed(state) {
		return t.readTerminal(ctx, tx, current, state)
	}
	if settled, err := t.recoverStandalone(ctx, tx, current, view, state); err != nil || settled {
		return err
	}
	failure := view.Cancel.Reason
	if view.Cancel.StopID != "" {
		failure.CancelID = view.Cancel.StopID
		if failure.StopCommandID == "" {
			failure.StopCommandID = view.Cancel.StopID
		}
	}
	stop := domain.StopRequest{Failure: failure, UserMessage: failure.Message, ModelMessage: failure.Message}
	return t.commitStop(ctx, tx, current, state, stop, view.Cancel.CommandID)
}

// Before Ack, only a committed decision for the exact queued command can
// settle it ahead of a stop. A previous turn's completion is not enough.
func (t *turn) recoverStandalone(ctx context.Context, r db.Reader, current domain.Session, view store.TurnSnapshot, state domain.AgentState) (bool, error) {
	if view.MessageID != "" {
		return false, nil
	}
	if t.messageID == "" || len(view.Pending) == 0 {
		return false, store.ErrTurnConflict
	}
	head := view.Pending[0]
	if head.MessageID != t.messageID || head.Scope != t.scope || head.Raw != t.openingRaw {
		return false, store.ErrTurnConflict
	}
	in, system, err := turncontrol.DecodeTurnControl(head)
	if err != nil || system || in.Command == nil {
		return false, err
	}
	if !in.MatchesManagedRevision(current.RevertClock) {
		return false, nil
	}
	bound := view.Cancel.CommandID
	if bound != "" && (bound != domain.ControlSourceID(head.MessageID) || in.Command.Kind != turncontrol.CommandCompact) {
		return false, nil
	}
	decision, err := t.findControl(ctx, r, t.messageID, in.Command.Kind)
	if err != nil {
		return false, err
	}
	return t.recoverControl(ctx, r, current, decision, state, bound != "")
}

// Rejections have no model decision. Record the code in the close transaction
// without changing the preceding outcome or exposing a provider diagnostic.
func (t *turn) settleCommand(ctx context.Context, tx db.Tx, current domain.Session) error {
	if t.result.Code == "" {
		return nil
	}
	group, err := t.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		Commits: []store.CommitInput{{
			SourceEventID: domain.ControlSourceID(t.messageID),
			Payload:       domain.DiagnosticLogPayload{Code: t.result.Code, Message: "Chat control rejected"},
		}},
	})
	if err == nil && t.pendingRejection != nil {
		err = t.store.DecideControl(ctx, tx, t.lease.TurnKey, *t.pendingRejection, "unknown")
	}
	if err == nil {
		t.session.HeadCommitIndex = max(current.HeadCommitIndex, group.CommitIndex)
	}
	return err
}

func (t *turn) commitStop(ctx context.Context, tx db.Tx, current domain.Session, state domain.AgentState, stop domain.StopRequest, cancelCommandID string) error {
	stop.Failure.StopCommandID = turncontrol.ResolveCommitStopCommandID(
		cancelCommandID,
		t.controls().MessageID,
		t.messageID,
		t.scope == store.ScopeSystem,
		stop.Failure.StopCommandID,
	)
	index, err := statemachine.StopTx(ctx, tx, t.store, current, state, stop)
	if err != nil {
		return err
	}
	if index <= current.HeadCommitIndex {
		return turncontrol.Conflict()
	}
	t.session.HeadCommitIndex, t.session.MainTrackCommitIndex = index, index
	t.settledWaits = state.PendingCalls
	t.setFailure(stop.Failure, stop.UserMessage)
	return nil
}

func (t *turn) ack(ctx context.Context, c store.TurnControl) error {
	start := t.streamStartCommitIndex
	var targets []store.TurnTarget
	if c.Scope == store.ScopeSystem {
		start = -1
	} else if t.session.TurnOpen {
		targets = []store.TurnTarget{{RevertClock: t.session.RevertClock, TurnClock: t.session.TurnClock}}
	}
	return t.confirmEntry(ctx, c, func(entry store.TurnControl) (store.TurnSnapshot, error) {
		return t.turns.AckAndInspect(ctx, t.lease, entry, start, targets...)
	})
}

func (t *turn) syncTurnClock(ctx context.Context) error {
	if t.turns == nil || !t.session.TurnOpen {
		return nil
	}
	return t.turns.SetTurnClock(ctx, t.lease, t.internalTurnTarget())
}

func (t *turn) internalTurnTarget() store.InternalTurnTarget {
	var origin int64
	if t.session.SystemOriginTurnClock != nil && *t.session.SystemOriginTurnClock > 0 {
		origin = *t.session.SystemOriginTurnClock
	}
	return store.InternalTurnTarget{
		RevertClock:     t.session.RevertClock,
		OriginTurnClock: origin,
		TurnClock:       t.session.TurnClock,
	}
}

func (t *turn) release(ctx context.Context, result store.TurnResult) error {
	result.RevertClock = t.session.RevertClock
	// An unacknowledged control carries a clock only for a recovered Join.
	view := t.controls()
	target := store.TurnControl{MessageID: t.messageID, Scope: t.scope}
	if view.MessageID == "" {
		if t.session.TurnOpen {
			return t.releaseIndependent(ctx, view, result)
		}
		target.Raw, target.Version = t.openingRaw, view.Version
	} else {
		result.Clock = t.session.TurnClock
	}
	more, err := t.turns.Finish(ctx, t.lease, target, result)
	if err == nil && more {
		t.wakePending(ctx, t.lease.TurnKey)
	}
	return err
}

func (t *turn) readTerminal(ctx context.Context, r db.Reader, current domain.Session, state domain.AgentState) error {
	if state.Stage != domain.StateStageCompletedFailure {
		t.result = store.TurnResult{}
		return nil
	}
	record, _, err := t.store.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
		TenantID: current.TenantID, SessionID: current.ID, CommitType: domain.CommitTypeCompletedFailure,
		UpToCommitIndex: &current.HeadCommitIndex,
	})
	if err != nil {
		return err
	}
	return t.readFailure(ctx, r, record)
}

func (t *turn) readFailure(ctx context.Context, r db.Reader, record domain.CommitRecord) error {
	failure, ok := record.Payload.(domain.CompletedFailurePayload)
	if !ok {
		return apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "missing failure outcome")
	}
	notice, err := turnview.FailureNotice(ctx, t.store, r, record)
	if err != nil {
		return err
	}
	t.setFailure(failure, notice)
	return nil
}

func (t *turn) setFailure(failure domain.CompletedFailurePayload, notice string) {
	t.result = store.TurnResult{Code: turnview.ErrorCode(turnview.FailureOutcome(failure)), Notice: notice}
	t.outcome = failureTurnOutcome(failure)
}

func commandTurnOutcome(resultCode string) metrics.TurnOutcome {
	if resultCode != "" {
		return metrics.TurnOutcomeFailed
	}
	return metrics.TurnOutcomeCompleted
}

func failureTurnOutcome(failure domain.CompletedFailurePayload) metrics.TurnOutcome {
	if failure.Kind == domain.FailureKindCancelled {
		return metrics.TurnOutcomeCancelled
	}
	if failure.AbortReason == domain.AbortReasonInterrupted {
		return metrics.TurnOutcomeInterrupted
	}
	return metrics.TurnOutcomeFailed
}

func rejectionCode(err error) string {
	if _, limited := errors.AsType[askLimitError](err); limited {
		return public.CodeToolLimit
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		switch ae.Kind {
		case apperr.KindInvalidInput, apperr.KindPrecondition, apperr.KindNotFound, apperr.KindConflict:
			return ae.Code
		default:
			return ""
		}
	}
	return ""
}

func stopRequest(clock int64, runErr error) domain.StopRequest {
	failure := domain.CompletedFailurePayload{
		Kind:          domain.FailureKindFailed,
		StopCommandID: "chat:" + strconv.FormatInt(clock, 10),
	}
	ae, _ := errors.AsType[*apperr.Error](runErr)
	_, protocolError := errors.AsType[*llm.ProtocolError](runErr)
	switch {
	case errors.Is(runErr, context.Canceled), ae != nil && ae.Kind == apperr.KindCanceled:
		failure.Kind = domain.FailureKindCancelled
	case domain.IsTimeout(runErr), ae != nil && ae.Kind == apperr.KindTimeout:
		failure.AbortReason = domain.AbortReasonDeadlineExceeded
	case ae != nil && ae.Code == public.CodeRequestLimit:
		failure.AbortReason = domain.AbortReasonRequestLimit
	case ae != nil && ae.Code == public.CodeToolLimit:
		failure.AbortReason = domain.AbortReasonToolLimit
	case protocolError, ae != nil && ae.Code == llm.CodeUpstreamFailed:
		failure.AbortReason = domain.AbortReasonUpstreamFailed
		summary := llm.FormatUpstreamFailureSummary(runErr)
		failure.Message = summary
		return domain.StopRequest{Failure: failure, UserMessage: summary}
	}
	return domain.StopRequest{Failure: failure}
}
