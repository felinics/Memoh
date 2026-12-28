package runner

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/prefix"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/simulation"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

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
	budgetRequests     int64
	budgetCalls        int64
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
	if err != nil || !ready {
		return err
	}
	if err = t.runOpenTurn(live, work); err != nil {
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
		if err := t.discardInvalid(ctx, view.Pending[idx]); err != nil {
			return view, err
		}
		view = t.controls()
	}
	return view, nil
}

func (t *turn) runOpenTurn(live, work context.Context) error {
	for t.session.TurnOpen {
		runErr := t.advance(work)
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
			if err = t.discardInvalid(ctx, head); err != nil {
				return false, err
			}
			return false, t.finishWithoutOwner(ctx, view.Cancel)
		}
		first = decoded
	}
	if err = t.open(ctx, first, view); err != nil {
		if code := rejectionCode(err); code != "" && view.MessageID == "" {
			t.outcome = metrics.TurnOutcomeFailed
			return false, t.rejectOpening(ctx, view.Pending[0], code)
		}
		return false, err
	}
	return true, t.ackOpening(ctx, view, first)
}

// Reject only the queued delivery. An earlier open turn still needs recovery.
func (t *turn) rejectOpening(ctx context.Context, head store.TurnControl, code string) error {
	if !t.session.TurnOpen {
		return t.release(ctx, store.TurnResult{Code: code})
	}
	if err := t.consumeReceipt(ctx, head, code); err != nil {
		return err
	}
	return t.releaseForRecovery(ctx)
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
	if first.Text != "" || first.System != nil {
		return t.ack(ctx, view.Pending[0])
	}
	return t.refresh(ctx)
}

func (t *turn) recordBaseline(current domain.Session) {
	t.session = current
	t.baseline = openBaseline{
		RevertClock:          current.RevertClock,
		TurnClock:            current.TurnClock,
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
	err = t.pool.WithinTenantTx(ctx, t.lease.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return t.finishWithoutOwnerTx(ctx, tx, baseline, cancel)
	})
	if err != nil {
		return err
	}
	if cancel != nil {
		return t.finishParkedCancel(ctx, cancel.StopID)
	}
	return t.turns.FinishIdle(ctx, t.lease)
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
	if cancel == nil || !t.session.TurnOpen && cancel.TargetScope == store.ScopeClient && cancel.TargetMessageID != "" {
		_, err = t.store.ClaimSessionLeaseLocked(ctx, tx, locked.Session)
		return err
	}
	return t.commitParkedCancel(ctx, tx, locked, *cancel)
}

func (t *turn) commitParkedCancel(ctx context.Context, tx db.Tx, locked store.LockedSession, cancel store.TurnCancel) error {
	current := locked.Session
	state, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, current)
	if err != nil {
		return err
	}
	state = state.AtSafePoint()
	if turncontrol.Completed(state) {
		return t.closeIfTurnOpen(ctx, tx)
	}
	if current.TurnOpen {
		t.session, err = t.store.ClaimSessionLeaseLocked(ctx, tx, current)
	} else {
		t.session, err = t.store.BeginTurnAndAppendLocked(ctx, tx, locked, current.TurnClock, locked.LeaseTokenHash, nil, time.Time{})
	}
	if err != nil {
		return err
	}
	stopID := turncontrol.ResolveCancelStopID(cancel, current)
	failure := cancel.Reason
	failure.StopCommandID = stopID
	failure.CancelID = stopID
	stop := domain.StopRequest{Failure: failure, UserMessage: failure.Message, ModelMessage: failure.Message}
	if _, err = statemachine.StopTx(ctx, tx, t.store, t.session, state, stop); err != nil {
		return err
	}
	t.outcome = failureTurnOutcome(failure)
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
	key := t.lease.TurnKey
	baseline, leaseUntil, err := t.verifiedBaseline(ctx)
	if err != nil {
		return err
	}
	if !baseline.Exists {
		return t.openMissingSession(ctx, first, view, leaseUntil)
	}
	var tail streamTailInfo
	if t.scope != store.ScopeSystem && view.MessageID != "" {
		var tailErr error
		tail, tailErr = t.readStreamTailInfo(ctx)
		if tailErr != nil {
			return tailErr
		}
	}
	var rejectedErr error
	if err := t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return t.openLocked(ctx, tx, first, view, baseline, tail, &rejectedErr)
	}); err != nil {
		return err
	}
	return rejectedErr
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

func (t *turn) openLocked(ctx context.Context, tx db.Tx, first turncontrol.Input, view store.TurnSnapshot, baseline store.SessionBaseline, tail streamTailInfo, rejected *error) error {
	t.result = store.TurnResult{}
	t.outcome = ""
	*rejected = nil
	t.knownState = nil
	t.initialCommits = nil
	t.completedSuccessAt = 0
	t.closedInStep = false
	locked, err := t.store.WithLease("").LockSessionStateMatchingBaseline(ctx, tx, t.lease.TenantID, t.lease.SessionID, baseline)
	if err != nil {
		return err
	}
	t.recordBaseline(locked.Session)
	t.streamStartCommitIndex = locked.Session.HeadCommitIndex
	state, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, locked.Session)
	if err != nil {
		return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to read turn state")
	}
	state = state.AtSafePoint()
	phase := turncontrol.ProjectPhase(state)
	// Recovery reads cannot reject a command that may already have committed.
	if done, recErr := t.reconcileClose(ctx, tx, first, view, state, phase); recErr != nil {
		return apperr.Wrap(recErr, apperr.KindInternal, public.CodeStoreFailed, "failed to recover turn result")
	} else if done {
		return nil
	}
	start, err := t.inputPosition(ctx, tx, first, view, state)
	if err != nil {
		return t.handleOpenRejection(ctx, tx, locked.Session, view, baseline, err, rejected)
	}
	if err = t.finalizeOpenLocked(ctx, tx, locked, first, baseline, state, start); err != nil {
		return err
	}
	if first.Text != "" && start == 0 {
		return nil
	}
	t.recovering = phase == turncontrol.PhaseToolPending || phase == turncontrol.PhaseNeedsResume
	return t.restoreProgress(ctx, tx, start, view.MessageID != "" || start > 0, tail)
}

func (t *turn) finalizeOpenLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	first turncontrol.Input,
	baseline store.SessionBaseline,
	state domain.AgentState,
	start int64,
) error {
	newMessage := start == 0 && first.Text != ""
	interruptWait := newMessage && state.Stage == domain.StateStageAwaitPending
	var commits []store.CommitInput
	if newMessage && !interruptWait {
		commits = statemachine.UserMessageCommits(t.messageID, first.Text, first.Settings)
	}
	var err error
	t.session, err = t.store.BeginTurnAndAppendLocked(ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash, commits, time.Time{})
	if err != nil {
		return err
	}
	if interruptWait {
		// The new input and all interrupted waits must share one commit group.
		_, _, err := statemachine.AppendUserTx(ctx, tx, t.store, t.session, t.messageID, first.Text, first.Settings)
		return err
	}
	if newMessage {
		state = domain.AgentState{Stage: domain.StateStageUserMessage}
	}
	t.knownState = &state
	return nil
}

func (t *turn) openMissingSession(ctx context.Context, first turncontrol.Input, view store.TurnSnapshot, leaseUntil time.Time) error {
	key := t.lease.TurnKey
	var rejection error
	if t.scope != store.ScopeSystem {
		rejection = t.createFirstTurn(ctx, first, view, leaseUntil)
		if rejection == nil || rejectionCode(rejection) == "" {
			return rejection
		}
	}
	// A rejection or stale system control can retire the last delivery. After
	// any attempted creation rolls back, wait for a previous owner's commit.
	if err := t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return t.store.ConfirmSessionAbsent(ctx, tx, key.TenantID, key.SessionID)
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
	}
	commits := statemachine.UserMessageCommits(t.messageID, first.Text, first.Settings)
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
	if _, claimErr := t.store.ClaimSessionLeaseLocked(ctx, tx, current); claimErr != nil {
		return claimErr
	}
	*rejected = cause
	return nil
}

// Before Ack a standalone control still sits at the queue head. Its own
// decision, not a previous turn's terminal state, identifies a lost Finish.
func (t *turn) reconcileClose(ctx context.Context, tx db.Tx, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState, phase turncontrol.WatchdogAgentPhase) (bool, error) {
	if view.Cancel != nil && (view.Cancel.CommandID != "" || (t.session.TurnOpen && view.MessageID != "")) {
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
		return true, t.stopLockedTurn(ctx, tx)
	}
	if phase == turncontrol.PhaseParked && (view.MessageID != "" || first.System != nil) && (view.Cancel == nil || turncontrol.Completed(state)) {
		if err := t.closeIfTurnOpen(ctx, tx); err != nil {
			return false, err
		}
		return true, t.readTerminal(ctx, tx, t.session, state)
	}
	if t.session.TurnOpen {
		return false, nil
	}
	return t.reconcileReceipt(ctx, tx, first, view, state)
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
	if first.Text != "" && turncontrol.Completed(state) {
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
	return t.recoverControl(ctx, r, current, *first.Command, state)
}

// While the turn is open, only an independent decision can defeat a stop.
// Once closed, a committed continuation belongs to that turn even if Join was lost.
func (t *turn) recoverControl(ctx context.Context, r db.Reader, current domain.Session, cmd turncontrol.Command, state domain.AgentState) (bool, error) {
	decision, found, err := t.findControl(ctx, r, t.messageID, cmd.Kind)
	if err != nil || !found {
		return false, err
	}
	code, join := staleReceipt(cmd, decision)
	if current.TurnOpen && !settlesIndependently(code, join, state) {
		return false, nil
	}
	if !join {
		t.result = store.TurnResult{Code: code}
		return true, nil
	}
	if current.TurnClock <= 0 || !turncontrol.Completed(state) {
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
	if first.Text == "" {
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
	// A closed turn can retain an old wait even without a live queue owner.
	// The pending snapshot takes precedence and is settled before inference.
	if !turncontrol.Completed(state) && (current.TurnOpen || state.Stage != domain.StateStageAwaitPending) {
		return turncontrol.Conflict()
	}
	if view.Cancel != nil {
		return nil
	}
	return turncontrol.CheckTargetLocked(ctx, t.store, r, current)
}

// restoreProgress reconstructs budget counters from the latest persisted budget-reset
// anchor in the current revert generation (independently of streamAnchor) and, on
// takeover of a customer stream, reconstructs monotonic requestIndex from anchored PG
// stream requests, the Redis stream tail (including committed requests after the tail
// frame's commit index), and the recorded stream-start commit index (never budgetRequests).
func (t *turn) restoreProgress(ctx context.Context, r db.Reader, streamAnchor int64, restoreStream bool, tail streamTailInfo) error {
	page := store.ListCommitsRangeParams{
		TenantID:            t.session.TenantID,
		SessionID:           t.session.ID,
		GroupLimit:          32,
		ExpectedRevertClock: &t.session.RevertClock,
		Range: store.CommitRange{
			AfterCommitIndex: 0,
			UpToCommitIndex:  &t.session.HeadCommitIndex,
			CommitTypes: []domain.CommitType{
				domain.CommitTypeLogProviderRequest,
				domain.CommitTypeCompactionPoint,
				domain.CommitTypeWorkCompletedTool,
				domain.CommitTypeResume,
				domain.CommitTypeCompletedFailure,
				domain.CommitTypeIndexEventSteer,
			},
		},
	}
	acc := progressAccumulator{
		streamAnchor:      streamAnchor,
		tailCommitIndex:   tail.commitIndex,
		streamStartCommit: tail.startCommitIndex,
		hasStreamStart:    tail.hasStartCommit,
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
	var restoredSeq int64
	if restoreStream && t.scope != store.ScopeSystem {
		restoredSeq = acc.restoredStreamSequence(tail)
	}
	if restoredSeq < 0 || restoredSeq > math.MaxInt32 || acc.budgetRequests < 0 || acc.budgetRequests > math.MaxInt32 {
		return errors.New("chat: restored request index out of range")
	}
	t.requestIndex = int32(restoredSeq)
	t.requestsSinceBudgetAnchor = int32(acc.budgetRequests)
	t.callsSinceBudgetAnchor = acc.budgetCalls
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

		requests, calls := groupExecutedSteps(group)
		if a.streamAnchor == 0 || index > a.streamAnchor {
			a.streamRequests += requests
		}
		if a.tailCommitIndex > 0 && index > a.tailCommitIndex {
			a.requestsAfterTail += requests
		}
		if a.hasStreamStart && index > a.streamStartCommit {
			a.requestsAfterStart += requests
		}
		a.budgetRequests += requests
		a.budgetCalls += calls

		if groupResetsBudget(group) {
			a.budgetRequests = 0
			a.budgetCalls = 0
		}
	}
}

// groupExecutedSteps counts non-compaction model requests and executed tool calls
// within one single commit_index group.
func groupExecutedSteps(group []domain.CommitRecord) (int64, int64) {
	var (
		logged          bool
		compacted       bool
		canceledGroup   bool
		executedInGroup int64
		legacyInGroup   int64
	)
	for _, rec := range group {
		switch rec.CommitType {
		case domain.CommitTypeLogProviderRequest:
			logged = true
		case domain.CommitTypeCompactionPoint:
			compacted = true
		case domain.CommitTypeWorkCompletedTool:
			p, ok := rec.Payload.(domain.CompletedToolPayload)
			if !ok {
				legacyInGroup++
				continue
			}
			switch p.SettlementKind {
			case domain.SettlementExecuted:
				executedInGroup++
			case domain.SettlementCancelled, domain.SettlementInterrupted:
				// Cancelled and interrupted tool settlements never consume tool execution budget.
			default:
				legacyInGroup++
			}
		case domain.CommitTypeResume, domain.CommitTypeCompletedFailure:
			canceledGroup = true
		default:
		}
	}
	var requests int64
	if logged && !compacted {
		requests = 1
	}
	calls := executedInGroup
	if !canceledGroup {
		calls += legacyInGroup
	}
	return requests, calls
}

// groupResetsBudget reports whether a committed group establishes a new customer
// turn-budget anchor: either a persisted user message or an explicit user-requested
// Resume outside a text-summary compaction checkpoint. Recovery, Handoff, no-op
// Resume, and CompactionSummary groups never reset budgets.
func groupResetsBudget(group []domain.CommitRecord) bool {
	var (
		hasUserMessage       bool
		hasUserRequestResume bool
		hasCompactionSummary bool
	)
	for _, rec := range group {
		switch p := rec.Payload.(type) {
		case domain.UserMessagePayload:
			hasUserMessage = true
		case domain.ResumePayload:
			if p.Reason == domain.ResumeReasonUserRequest {
				hasUserRequestResume = true
			}
		case domain.CompactionSummaryPayload:
			hasCompactionSummary = true
		default:
			if rec.CommitType == domain.CommitTypeCompactionPoint && !domain.IsTransparentSwitchCheckpoint(rec.Payload) {
				hasCompactionSummary = true
			}
		}
	}
	if hasUserMessage {
		return true
	}
	return hasUserRequestResume && !hasCompactionSummary
}

func (t *turn) machine(control, raw string) (domain.AgentStateMachine, error) {
	owned := t.store
	if control != "" {
		owned = owned.WithControl(control)
	}
	tx := t.pool
	spec := domain.ProviderTurn{
		TenantID: t.session.TenantID, SessionID: t.session.ID, Fence: t.session.Fence(),
		Tools: simulation.Tools(), LoadPrefix: prefix.Load,
		EnableTurnCache: control == "",
	}
	if spec.EnableTurnCache && len(t.initialCommits) > 0 && t.session.HeadCommitIndex == 1 && !t.recovering {
		sessCopy := t.session
		spec.InitialSession = &sessCopy
		spec.InitialCommits = t.initialCommits
		t.initialCommits = nil
	}
	if t.turns != nil {
		tx = fencedTransactor{TenantTransactor: t.pool, verify: t.verifyRunningLease}
		if control == "" {
			spec.BeforeModelDispatch = t.checkDispatchControls
			spec.BeforeCompactionDispatch = t.verifyRunningLease
			spec.BeforeTerminalCommit = t.sealBeforeTerminalCommit
			spec.OnTurnClosed = func() { t.closedInStep = true }
		} else {
			spec.BeforeModelDispatch = t.verifyRunningLease
			spec.BeforeCompactionDispatch = func(ctx context.Context) error {
				if err := t.verifyRunningLease(ctx); err != nil {
					return err
				}
				// Binding and validation alone do not start a manual summary.
				t.activeCompact = store.CancelCommand{CommandID: control, Raw: raw}
				return nil
			}
		}
	}
	return statemachine.New(spec, tx, owned, t.models)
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
	machine, err := t.machine("", "")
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
	// A queued control cannot authorize dispatch of a previous owner's tools.
	// Otherwise honor queued input and any committed resume, even an empty reason.
	if state.Stage == domain.StateStageToolPending {
		return true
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
		return t.closeLocked(txCtx, tx, current, view, runErr)
	})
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
	return t.stopLockedTurn(ctx, tx)
}

func (t *turn) closeParkedLocked(ctx context.Context, tx db.Tx, current domain.Session, safe domain.AgentState) error {
	if turncontrol.Completed(safe) {
		if err := t.readTerminal(ctx, tx, current, safe); err != nil {
			return err
		}
	} else if safe.Stage != domain.StateStageAwaitPending || safe.HasImmediateOutcome() {
		return turncontrol.Conflict()
	}
	return t.stopLockedTurn(ctx, tx)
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
		view, err := t.turns.SealForClose(ctx, t.lease, t.activeCompact, deferred)
		if err != nil {
			return store.TurnSnapshot{}, false, err
		}
		if view.Cancel != nil && view.Cancel.CommandID == "" {
			t.activeCompact = store.CancelCommand{}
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
	if bound := view.Cancel.CommandID; bound != "" && (bound != domain.ControlSourceID(head.MessageID) ||
		in.Command.Kind != turncontrol.CommandCompact || joinsTurn(*in.Command)) {
		return false, nil
	}
	return t.recoverControl(ctx, r, current, *in.Command, state)
}

// Rejections have no model decision. Record the code in the close transaction
// without changing the preceding outcome or exposing a provider diagnostic.
func (t *turn) settleCommand(ctx context.Context, tx db.Tx, current domain.Session) error {
	if t.result.Code == "" {
		return nil
	}
	_, err := t.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		Commits: []store.CommitInput{{
			SourceEventID: domain.ControlSourceID(t.messageID),
			Payload:       domain.DiagnosticLogPayload{Code: t.result.Code, Message: "Chat control rejected"},
		}},
	})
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
	t.setFailure(stop.Failure, stop.UserMessage)
	return nil
}

func (t *turn) ack(ctx context.Context, c store.TurnControl) error {
	start := t.streamStartCommitIndex
	if c.Scope == store.ScopeSystem {
		start = -1
	}
	return t.confirmEntry(ctx, c, func(entry store.TurnControl) (store.TurnSnapshot, error) {
		return t.turns.AckAndInspect(ctx, t.lease, entry, start)
	})
}

func (t *turn) release(ctx context.Context, result store.TurnResult) error {
	result.RevertClock = t.session.RevertClock
	// An unacknowledged control carries a clock only for a recovered Join.
	view := t.controls()
	target := store.TurnControl{MessageID: t.messageID, Scope: t.scope}
	if view.MessageID == "" {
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
	}
	return domain.StopRequest{Failure: failure}
}
