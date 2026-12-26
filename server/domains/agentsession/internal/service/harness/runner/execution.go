package runner

import (
	"context"
	"encoding/json/v2"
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
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var errInterrupted = errors.New("chat: lost worker during a model request")

// Unconfirmed writes leave the work intact.
// The next owner decides from PG, never from a missing receipt.
type handoff struct{ error }

// fencedTransactor verifies the Redis lease before acquiring any PostgreSQL write
// transaction so Redis network I/O never executes while holding a PG connection or lock.
type fencedTransactor struct {
	db.TenantTransactor
	verify func(context.Context) error
}

// fencedModelResolver verifies the Redis lease and stop state right before dispatching
// an outbound model stream, after SetRequestInFlight has committed in PostgreSQL.
type fencedModelResolver struct {
	llm.ModelResolver
	verify func(context.Context) error
}

type fencedBoundModel struct {
	llm.BoundModel
	verify func(context.Context) error
}

func (r fencedModelResolver) BindModel(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID, model string) (llm.BoundModel, error) {
	bound, err := r.ModelResolver.BindModel(ctx, tenantID, providerID, model)
	if err != nil {
		return nil, err
	}
	return fencedBoundModel{BoundModel: bound, verify: r.verify}, nil
}

func (m fencedBoundModel) Stream(ctx context.Context, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
	if m.verify != nil {
		if err := m.verify(ctx); err != nil {
			return llm.StreamResult{}, err
		}
	}
	return m.BoundModel.Stream(ctx, req, onEvent)
}

func (t *turn) execute(live, work context.Context) error {
	ready, err := t.startExecution(live, t.controls())
	if err != nil || !ready {
		return err
	}
	if err = t.runOpenTurn(live, work); err != nil {
		return err
	}
	return t.release(live, t.resultCode)
}

func (t *turn) runOpenTurn(live, work context.Context) error {
	if !t.session.TurnOpen {
		return nil
	}
	runErr := t.advance(work)
	if live.Err() != nil {
		return live.Err()
	}
	if t.closedInStep {
		return runErr
	}
	return t.close(live, runErr)
}

func (t *turn) startExecution(ctx context.Context, view store.TurnSnapshot) (bool, error) {
	t.messageID = view.MessageID
	var first turncontrol.Input
	if t.messageID == "" {
		if len(view.Pending) == 0 {
			return false, store.ErrTurnLeaseLost
		}
		head := view.Pending[0]
		t.messageID = head.MessageID
		if err := json.Unmarshal([]byte(head.Payload), &first); err != nil {
			t.outcome = metrics.TurnOutcomeFailed
			return false, t.release(ctx, public.CodeInvalidPayload)
		}
	}
	if err := t.open(ctx, first, view); err != nil {
		if code := rejectionCode(err); code != "" && view.MessageID == "" {
			t.outcome = metrics.TurnOutcomeFailed
			return false, t.release(ctx, code)
		}
		return false, err
	}
	if !t.session.TurnOpen {
		return true, nil
	}
	if t.turns != nil && t.wasOpenAtBaseline && !t.completedAtOpen && !t.inFlight {
		if err := t.turns.UnsealClose(ctx, t.lease); err != nil {
			return false, err
		}
	}
	if first.Text != "" {
		return true, t.ack(ctx)
	}
	return true, t.refresh(ctx)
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
	var baseline store.SessionBaseline
	if err := db.SingleTenantRead(ctx, t.pool, key.TenantID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		baseline, readErr = t.owner.GetSessionBaseline(rCtx, r, key.TenantID, key.SessionID)
		return readErr
	}); err != nil {
		return err
	}
	if t.turns != nil {
		if err := t.turns.Verify(ctx, t.lease); err != nil {
			return err
		}
	}
	var rejectedErr error
	if err := t.pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return t.openLocked(ctx, tx, first, view, baseline, &rejectedErr)
	}); err != nil {
		return err
	}
	return rejectedErr
}

func (t *turn) openLocked(ctx context.Context, tx db.Tx, first turncontrol.Input, view store.TurnSnapshot, baseline store.SessionBaseline, rejected *error) error {
	t.knownState = nil
	t.initialCommits = nil
	t.completedSuccessAt = 0
	t.wasOpenAtBaseline = baseline.TurnOpen
	t.closedInStep = false
	if !baseline.Exists {
		return t.openNewSessionLocked(ctx, tx, first, view, baseline)
	}
	locked, err := t.owner.WithLease("").LockSessionStateMatchingBaseline(ctx, tx, t.lease.TenantID, t.lease.SessionID, baseline)
	if err != nil {
		return err
	}
	t.session = locked.Session
	state, err := turncontrol.StateAtHeadLocked(ctx, t.store, tx, locked.Session)
	if err != nil {
		return err
	}
	state = state.AtSafePoint()
	if done, recErr := t.reconcileClose(ctx, tx, first, view, state); recErr != nil || done {
		return recErr
	}
	start, err := t.inputPosition(ctx, tx, first, view, state)
	if err != nil {
		return t.handleOpenRejection(ctx, tx, locked.Session, view, baseline, err, rejected)
	}
	return t.finalizeOpenLocked(ctx, tx, locked, first, view, baseline, state, start)
}

func (t *turn) finalizeOpenLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	first turncontrol.Input,
	view store.TurnSnapshot,
	baseline store.SessionBaseline,
	state domain.AgentState,
	start int64,
) error {
	t.completedAtOpen = locked.Session.TurnOpen && turncontrol.Completed(state) && len(view.Pending) == 0
	t.recovering = locked.Session.TurnOpen && view.MessageID != ""
	t.inFlight = locked.RequestInFlight
	var commits []store.CommitInput
	if start == 0 && first.Text != "" {
		commits = statemachine.UserMessageCommits(t.messageID, first.Text, first.Settings)
	}
	var err error
	t.session, err = t.owner.BeginTurnAndAppendLocked(ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash, commits, time.Time{})
	if err != nil {
		return err
	}
	if start != 0 {
		return t.restoreProgress(ctx, tx, start)
	}
	if len(commits) > 0 && len(state.PendingCalls) == 0 {
		t.knownState = &domain.AgentState{Stage: domain.StateStageUserMessage}
	} else if !t.recovering {
		stateCopy := state
		t.knownState = &stateCopy
	}
	return nil
}

func (t *turn) openNewSessionLocked(ctx context.Context, tx db.Tx, first turncontrol.Input, view store.TurnSnapshot, baseline store.SessionBaseline) error {
	key := t.lease.TurnKey
	if first.Settings == nil {
		return apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "agent session not found")
	}
	unleased := t.owner.WithLease("")
	if err := unleased.LockSessionCreation(ctx, tx, key.SessionID); err != nil {
		return err
	}
	id, parseErr := turncontrol.SessionID(key.TenantID, first.Actor, first.Conversation.String())
	if parseErr != nil || id != key.SessionID {
		return turncontrol.Conflict()
	}
	actor, conv := first.Actor, first.Conversation
	createParams := store.CreateSessionParams{
		ID:             id,
		TenantID:       key.TenantID,
		ActorID:        &actor,
		ConversationID: &conv,
	}
	if first.Text != "" && first.Command == nil && view.MessageID == "" {
		return t.createSessionFastPath(ctx, tx, createParams, first, view)
	}
	current, err := unleased.CreateSession(ctx, tx, createParams)
	if err != nil {
		return mapCreateSessionErr(err)
	}
	t.session = current
	state := domain.AgentState{Stage: domain.StateStageEmpty}
	start, err := t.inputPosition(ctx, tx, first, view, state)
	if err != nil {
		return err
	}
	return t.finalizeOpenLocked(ctx, tx, store.LockedSession{Session: current}, first, view, baseline, state, start)
}

func (t *turn) createSessionFastPath(
	ctx context.Context,
	tx db.Tx,
	createParams store.CreateSessionParams,
	first turncontrol.Input,
	view store.TurnSnapshot,
) error {
	if first.Predecessor == "" && len(view.Pending) > 0 && view.Pending[0].ExpectedTurnClock != 0 {
		return turncontrol.Conflict()
	}
	commits := statemachine.UserMessageCommits(t.messageID, first.Text, first.Settings)
	current, records, err := t.owner.CreateSessionAndOpenTurn(ctx, tx, createParams, commits)
	if err != nil {
		return mapCreateSessionErr(err)
	}
	t.session = current
	t.initialCommits = records
	t.inFlight = false
	t.recovering = false
	t.completedAtOpen = false
	t.knownState = &domain.AgentState{Stage: domain.StateStageUserMessage}
	return nil
}

func mapCreateSessionErr(err error) error {
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeSessionAlreadyExists {
		return store.ErrTurnLeaseLost
	}
	return err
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
	if _, claimErr := t.owner.ClaimSessionLease(ctx, tx, current.TenantID, current.ID, time.Time{}); claimErr != nil {
		return claimErr
	}
	*rejected = cause
	return nil
}

// Before Ack a standalone control still sits at the queue head. Its own
// decision, not a previous turn's terminal state, identifies a lost Finish.
func (t *turn) reconcileClose(ctx context.Context, r db.Reader, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) (bool, error) {
	current := t.session
	if current.TurnOpen {
		return false, nil
	}
	if view.MessageID != "" && turncontrol.Completed(state) {
		return true, t.readTerminal(ctx, r, current, state)
	}
	if first.Text != "" && turncontrol.Completed(state) {
		if _, found, err := t.owner.FindInput(ctx, r, current.TenantID, current.ID, t.messageID); err != nil {
			return false, err
		} else if found {
			return true, t.readTerminal(ctx, r, current, state)
		}
	}
	if first.Command == nil {
		return false, nil
	}
	source := controlSource(t.messageID)
	stopKey := "stop:" + string(domain.CommitTypeCompletedFailure) + ":" + source
	stop, found, err := t.owner.FindInput(ctx, r, current.TenantID, current.ID, stopKey)
	if err != nil {
		return false, err
	}
	if found {
		return true, t.readFailure(ctx, r, *stop)
	}
	decision, found, err := t.findControl(ctx, r, t.messageID, first.Command.Kind)
	t.resultCode = controlRejection(decision)
	if found {
		t.outcome = commandTurnOutcome(t.resultCode)
	}
	return found, err
}

func (t *turn) inputPosition(ctx context.Context, r db.Reader, first turncontrol.Input, view store.TurnSnapshot, state domain.AgentState) (int64, error) {
	current := t.session
	if first.Command != nil {
		// An open fence can belong to this unacknowledged command. A closed
		// fence without its decision must still match the admission clock.
		if !current.TurnOpen && current.TurnClock != view.Pending[0].ExpectedTurnClock {
			return 0, turncontrol.Conflict()
		}
		return 0, nil
	}
	original, found, err := t.owner.FindInput(ctx, r, current.TenantID, current.ID, t.messageID)
	if err == nil && !found && view.MessageID != "" {
		original, found, err = t.owner.FindInput(ctx, r, current.TenantID, current.ID, controlSource(t.messageID))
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
	if first.Predecessor == "" && current.TurnClock != view.Pending[0].ExpectedTurnClock {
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
	if view.Stop != nil {
		return nil
	}
	return turncontrol.CheckTargetLocked(ctx, t.store, r, current)
}

func (t *turn) restoreProgress(ctx context.Context, r db.Reader, start int64) error {
	page := store.ListCommitsRangeParams{
		TenantID: t.session.TenantID, SessionID: t.session.ID, GroupLimit: 32,
		Range: store.CommitRange{
			AfterCommitIndex: start, UpToCommitIndex: &t.session.HeadCommitIndex,
			CommitTypes: []domain.CommitType{
				domain.CommitTypeLogProviderRequest, domain.CommitTypeCompactionPoint,
				domain.CommitTypeWorkCompletedTool, domain.CommitTypeResume, domain.CommitTypeCompletedFailure,
			},
		},
	}
	var requests, calls int64
	for {
		records, next, err := t.store.ListCommitPage(ctx, r, page)
		if err != nil {
			return err
		}
		generated, executed := completedSteps(records)
		requests += generated
		calls += executed
		if next == nil {
			break
		}
		page.Range = *next
	}
	if requests < 0 || requests > math.MaxInt32 {
		return errors.New("chat: restored request index out of range")
	}
	t.requests, t.calls = int32(requests), calls
	return nil
}

// Count the same steps as drive. A summary has its own usage log, and
// resume or stop settles canceled tools together with its decision. A tool
// actually run by the worker costs one step even if it returned an error.
func completedSteps(records []domain.CommitRecord) (int64, int64) {
	var requests, calls int64
	for len(records) != 0 {
		index := records[0].CommitIndex
		var logged, compacted, canceled bool
		var settled int64
		for len(records) != 0 && records[0].CommitIndex == index {
			kind := records[0].CommitType
			records = records[1:]
			switch kind {
			case domain.CommitTypeLogProviderRequest:
				logged = true
			case domain.CommitTypeCompactionPoint:
				compacted = true
			case domain.CommitTypeWorkCompletedTool:
				settled++
			case domain.CommitTypeResume, domain.CommitTypeCompletedFailure:
				canceled = true
			default:
				continue
			}
		}
		if logged && !compacted {
			requests++
		}
		if settled > 0 && !canceled {
			calls += settled
		}
	}
	return requests, calls
}

func (t *turn) machine(owned *store.Store) (domain.AgentStateMachine, error) {
	tx := t.pool
	models := t.models
	if t.turns != nil {
		verifyRunning := func(ctx context.Context) error { return t.turns.VerifyRunning(ctx, t.lease) }
		tx = fencedTransactor{
			TenantTransactor: t.pool,
			verify:           verifyRunning,
		}
		if models != nil {
			models = fencedModelResolver{
				ModelResolver: models,
				verify:        verifyRunning,
			}
		}
	}
	spec := domain.ProviderTurn{
		TenantID: t.session.TenantID, SessionID: t.session.ID, Fence: t.session.Fence(),
		Tools: simulation.Tools(), LoadPrefix: prefix.Load,
		EnableTurnCache: owned == t.store,
	}
	if owned == t.store && len(t.initialCommits) > 0 && t.session.HeadCommitIndex == 1 && !t.recovering {
		sessCopy := t.session
		spec.InitialSession = &sessCopy
		spec.InitialCommits = t.initialCommits
		t.initialCommits = nil
	}
	if t.turns != nil {
		spec.BeforeTerminalCommit = t.sealBeforeTerminalCommit
		spec.OnTurnClosed = func() {
			t.closedInStep = true
			t.outcome = metrics.TurnOutcomeCompleted
		}
	}
	return statemachine.New(spec, tx, owned, models)
}

func (t *turn) sealBeforeTerminalCommit(ctx context.Context) (bool, error) {
	if len(t.controls().Pending) != 0 {
		return false, nil
	}
	t.refreshMu.Lock()
	snapshot, err := t.turns.SealAndInspect(ctx, t.lease)
	if err == nil {
		t.storeMirror(snapshot)
	}
	t.refreshMu.Unlock()
	if err != nil {
		return false, err
	}
	if snapshot.Stop != nil {
		return false, context.Canceled
	}
	if len(snapshot.Pending) != 0 {
		if unsealErr := t.turns.UnsealClose(ctx, t.lease); unsealErr != nil {
			return false, unsealErr
		}
		return false, nil
	}
	return true, nil
}

func (t *turn) advance(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if t.inFlight {
		return errInterrupted
	}
	machine, err := t.machine(t.store)
	if err != nil {
		return err
	}
	if t.recovering {
		if err = t.resumeAfterLoss(ctx, machine); err != nil {
			return handoff{err}
		}
	}
	return t.drive(ctx, machine)
}

func (t *turn) resumeAfterLoss(ctx context.Context, machine domain.AgentStateMachine) error {
	state, err := machine.State(ctx)
	if err != nil || !needsRecovery(state.AtSafePoint(), t.hasPendingInput()) {
		return err
	}
	if _, err = machine.Resume(ctx, domain.ResumeReasonRecovery); err != nil {
		return err
	}
	return t.turns.Notify(ctx, t.lease)
}

// Stale commands only need receipts: any committed effect is already in the
// snapshot. A follow-up behind them still takes precedence over recovery.
func (t *turn) hasPendingInput() bool {
	for _, c := range t.controls().Pending {
		var in turncontrol.Input
		if json.Unmarshal([]byte(c.Payload), &in) != nil || !t.staleCommand(c, in) {
			return true
		}
	}
	return false
}

func needsRecovery(state domain.AgentState, queued bool) bool {
	// A queued control cannot authorize dispatch of a previous owner's tools.
	// Otherwise honor queued input and any committed resume, even an empty reason.
	if state.Stage == domain.StateStageToolPending {
		return true
	}
	return !queued && state.Stage != domain.StateStageResuming && state.CanResume(domain.ResumeReasonRecovery)
}

func (t *turn) locked(ctx context.Context, st *store.Store, fn func(context.Context, db.Tx, domain.Session) error) error {
	if t.turns != nil {
		var verifyErr error
		if st == t.store {
			verifyErr = t.turns.VerifyRunning(ctx, t.lease)
		} else {
			verifyErr = t.turns.Verify(ctx, t.lease)
		}
		if verifyErr != nil {
			return verifyErr
		}
	}
	return t.lockedPG(ctx, st, fn)
}

func (t *turn) lockedPG(ctx context.Context, st *store.Store, fn func(context.Context, db.Tx, domain.Session) error) error {
	return t.pool.WithinTenantTx(ctx, t.session.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		current, err := st.LockTurn(ctx, tx, t.stopParams())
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

func (t *turn) close(ctx context.Context, runErr error) error {
	view, proceed, err := t.prepareClose(ctx, runErr)
	if err != nil {
		return err
	}
	if !proceed {
		return runErr
	}
	return t.pool.WithinTenantTx(ctx, t.session.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		locked, lockErr := t.owner.LockTurnState(ctx, tx, t.stopParams())
		if lockErr != nil {
			return lockErr
		}
		if !locked.Session.TurnOpen {
			return turncontrol.Conflict()
		}
		if !locked.RequestInFlight &&
			runErr == nil &&
			t.completedSuccessAt > 0 &&
			locked.Session.HeadCommitIndex == t.completedSuccessAt &&
			(view.Stop == nil || view.MessageID != "") {
			t.outcome = metrics.TurnOutcomeCompleted
			_, stopErr := t.owner.StopTurnLocked(ctx, tx, locked.Session, time.Time{})
			return stopErr
		}
		state, stateErr := turncontrol.StateAtHeadLocked(ctx, t.store, tx, locked.Session)
		if stateErr != nil {
			return stateErr
		}
		if err = t.settleHead(ctx, tx, locked, state.AtSafePoint(), view, runErr); err != nil {
			return err
		}
		_, stopErr := t.owner.StopTurnLocked(ctx, tx, locked.Session, time.Time{})
		return stopErr
	})
}

func (t *turn) prepareClose(ctx context.Context, runErr error) (store.TurnSnapshot, bool, error) {
	_, deferred := errors.AsType[handoff](runErr)
	if err := t.refreshForClose(ctx, deferred); err != nil {
		return store.TurnSnapshot{}, false, err
	}
	view := t.controls()
	if deferred && view.Stop == nil {
		return view, false, nil
	}
	return view, true, nil
}

func (t *turn) refreshForClose(ctx context.Context, deferred bool) error {
	if t.turns == nil {
		return nil
	}
	if deferred {
		return t.refresh(ctx)
	}
	// Atomically check for an already-accepted stop or seal the turn against
	// late stops/appends in Redis and read the resulting snapshot in one round-trip.
	t.refreshMu.Lock()
	snapshot, err := t.turns.SealAndInspect(ctx, t.lease)
	if err == nil {
		t.storeMirror(snapshot)
	}
	t.refreshMu.Unlock()
	return err
}

func (t *turn) settleHead(ctx context.Context, tx db.Tx, locked store.LockedSession, state domain.AgentState, view store.TurnSnapshot, runErr error) error {
	current := locked.Session
	active := locked.RequestInFlight
	if view.Stop != nil {
		// Once this acknowledged turn has already committed a terminal outcome with no
		// request in flight, preserve that durable outcome instead of appending a
		// contradictory Completed.Failure after Completed.Success.
		if view.MessageID != "" && turncontrol.Completed(state) && !active {
			return t.readTerminal(ctx, tx, current, state)
		}
		stop := domain.StopRequest{Failure: *view.Stop, UserMessage: view.Stop.Message, ModelMessage: view.Stop.Message}
		return t.commitStop(ctx, tx, locked, state, stop)
	}
	switch {
	case errors.Is(runErr, errCommandDone) && !active:
		return t.settleCommand(ctx, tx, current)
	case runErr != nil && (!turncontrol.Completed(state) || active || view.MessageID == ""):
		return t.commitStop(ctx, tx, locked, state, stopRequest(current.TurnClock, runErr))
	case !turncontrol.Completed(state):
		return turncontrol.Conflict()
	default:
		return t.readTerminal(ctx, tx, current, state)
	}
}

// Rejections have no model decision. Record the code in the close transaction
// without changing the preceding outcome or exposing a provider diagnostic.
func (t *turn) settleCommand(ctx context.Context, tx db.Tx, current domain.Session) error {
	t.outcome = commandTurnOutcome(t.resultCode)
	if t.resultCode == "" {
		return nil
	}
	_, err := t.owner.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		Commits: []store.CommitInput{{
			SourceEventID: controlSource(t.messageID),
			Payload:       domain.DiagnosticLogPayload{Code: t.resultCode, Message: "Chat control rejected"},
		}},
	})
	return err
}

func (t *turn) commitStop(ctx context.Context, tx db.Tx, locked store.LockedSession, state domain.AgentState, stop domain.StopRequest) error {
	current := locked.Session
	source := locked.RequestSource
	switch {
	case source != "":
		stop.Failure.StopCommandID = source
	case t.controls().MessageID == "":
		stop.Failure.StopCommandID = controlSource(t.messageID)
	case stop.Failure.StopCommandID == "":
		stop.Failure.StopCommandID = "chat:" + t.messageID
	}
	index, err := statemachine.StopTx(ctx, tx, t.owner, current, state, stop)
	if err != nil {
		return err
	}
	if index <= current.HeadCommitIndex {
		return turncontrol.Conflict()
	}
	t.resultCode = turnview.ErrorCode(turnview.FailureOutcome(stop.Failure))
	t.notice = stop.UserMessage
	t.outcome = failureTurnOutcome(stop.Failure)
	return nil
}

func (t *turn) ack(ctx context.Context) error {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	snapshot, err := t.turns.AckAndInspect(ctx, t.lease, t.messageID)
	if err != nil {
		return err
	}
	t.storeMirror(snapshot)
	return nil
}

func (t *turn) release(ctx context.Context, code string) error {
	result := store.TurnResult{Code: code, Notice: t.notice}
	// Only an acknowledged stream owns a turn result. Standalone controls
	// use the database clock to fence writes but never claim that stream.
	if t.controls().MessageID == t.messageID {
		result.Clock = t.session.TurnClock
	}
	more, err := t.turns.Finish(ctx, t.lease, t.messageID, result)
	if err == nil && more {
		t.wakePending(ctx, t.lease.TurnKey)
	}
	return err
}

func (t *turn) readTerminal(ctx context.Context, r db.Reader, current domain.Session, state domain.AgentState) error {
	if state.Stage != domain.StateStageCompletedFailure {
		t.outcome = metrics.TurnOutcomeCompleted
		return nil
	}
	record, _, err := t.owner.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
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
	t.resultCode = turnview.ErrorCode(turnview.FailureOutcome(failure))
	t.outcome = failureTurnOutcome(failure)
	var err error
	t.notice, err = turnview.FailureNotice(ctx, t.store, r, record)
	return err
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
	case errors.Is(runErr, errInterrupted):
		failure.AbortReason = domain.AbortReasonInterrupted
	case errors.Is(runErr, context.DeadlineExceeded), ae != nil && ae.Kind == apperr.KindTimeout:
		failure.AbortReason = domain.AbortReasonDeadlineExceeded
	case errors.Is(runErr, context.Canceled), ae != nil && ae.Kind == apperr.KindCanceled:
		failure.Kind = domain.FailureKindCancelled
	case ae != nil && ae.Code == public.CodeRequestLimit:
		failure.AbortReason = domain.AbortReasonRequestLimit
	case ae != nil && ae.Code == public.CodeToolLimit:
		failure.AbortReason = domain.AbortReasonToolLimit
	case protocolError, ae != nil && ae.Code == llm.CodeUpstreamFailed:
		failure.AbortReason = domain.AbortReasonUpstreamFailed
	}
	return domain.StopRequest{Failure: failure}
}
