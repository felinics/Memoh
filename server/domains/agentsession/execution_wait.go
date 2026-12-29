package agentsession

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

type executionSubscriber struct {
	queue kerneljobs.Enqueuer
	err   error
}

// NewExecutionWaitSubscriber lets the shared event worker deliver notices
// without mounting a session API, constructing a runner or owning a turn.
func NewExecutionWaitSubscriber(deps Dependencies) app.EventRegistrar {
	settings := deps.WakeupConfig.Normalized()
	if err := settings.Validate(); err != nil {
		return executionSubscriber{err: err}
	}
	queue, err := kerneljobs.NewEnqueuer(deps.Pool, kerneljobs.WithSchema(settings.WakeupRiverSchema))
	return executionSubscriber{queue: queue, err: err}
}

// RegisterEventSubscribers supplies the same routing topology to publishers.
func (*Module) RegisterEventSubscribers(reg *events.SubscriberRegistry) {
	executionSubscriber{err: errors.New("agentsession: execution events require the shared worker")}.RegisterEventSubscribers(reg)
}

func (s executionSubscriber) RegisterEventSubscribers(reg *events.SubscriberRegistry) {
	agentjobs.RegisterExecutionResults(reg, s.enqueue)
}

// The inbox claim and all matching signals commit together. An event before
// registration needs no mailbox: the runner inspects after committing the wait.
func (s executionSubscriber) enqueue(ctx context.Context, tx db.Tx, notice agentjobs.ExecutionWaitJobArgs) error {
	if s.err != nil {
		return s.err
	}
	tenant, err := uuid.Parse(notice.TenantID)
	if err != nil {
		return events.Terminal(err)
	}
	st := store.New()
	var after uuid.UUID
	for {
		waits, next, findErr := st.FindExecutionWaits(ctx, tx, tenant, notice.WorkspaceID, notice.ExecutionID, after)
		if findErr != nil {
			return findErr
		}
		if len(waits) != 0 {
			items := make([]kerneljobs.BatchItem, len(waits))
			for i, wait := range waits {
				args := notice
				args.SessionID, args.InstanceID = wait.SessionID.String(), wait.InstanceID
				items[i].Args = args
			}
			if _, insertErr := s.queue.InsertManyTx(ctx, tx, items); insertErr != nil {
				return insertErr
			}
		}
		if next == uuid.Nil() {
			break
		}
		after = next
	}
	return s.enqueueOwnerNotify(ctx, tx, st, tenant, notice)
}

func (s executionSubscriber) enqueueOwnerNotify(
	ctx context.Context,
	tx db.Tx,
	st *store.Store,
	tenant uuid.UUID,
	notice agentjobs.ExecutionWaitJobArgs,
) error {
	owner, found, err := st.FindExecutionOwner(ctx, tx, tenant, notice.WorkspaceID, notice.ExecutionID)
	if err != nil {
		return err
	}
	termEventID, err := eventbuspub.TerminalExited(notice.ExecutionID)
	if err != nil {
		return events.Terminal(err)
	}
	var (
		ownerSessionID *public.SessionID
		notifyOwner    bool
		name           string
	)
	if found {
		sid := owner.SessionID
		ownerSessionID = &sid
		notifyOwner = owner.NotifyOnExit
		name = owner.Name
	}
	rawPayload, err := json.Marshal(domain.TerminalExitedEventPayload{
		WorkspaceID: notice.WorkspaceID,
		ExecutionID: notice.ExecutionID,
		EventID:     notice.EventID,
		Name:        name,
	})
	if err != nil {
		return err
	}
	inserted, err := st.InsertDynamicEventIntent(ctx, tx, domain.DynamicEventIntent{
		TenantID:       tenant,
		EventID:        termEventID.String(),
		EventKind:      eventbuspub.KindTerminalExited,
		OwnerSessionID: ownerSessionID,
		NotifyOwner:    notifyOwner,
		EventPublished: false,
		WorkspaceID:    notice.WorkspaceID,
		ExecutionID:    notice.ExecutionID,
		Payload:        rawPayload,
	})
	if err != nil {
		return err
	}
	if !inserted {
		return nil
	}
	_, err = agentjobs.NewDynamicEventRelayEnqueuer(s.queue).EnqueueTx(ctx, tx, domain.DynamicEventRelayRequest{
		TenantID: tenant,
		EventID:  termEventID.String(),
	})
	return err
}

func registerExecutionWaitWorker(m *Module, reg *kerneljobs.Registry, wake domain.WakeupHandler) {
	if wake == nil {
		return
	}
	agentjobs.RegisterExecutionWaitWorker(reg, m.wakeupConfig.WakeupTimeout, m.logger, func(ctx context.Context, req domain.WakeupRequest, args agentjobs.ExecutionWaitJobArgs) error {
		return m.wakeExecution(ctx, req, args, wake)
	})
	agentjobs.RegisterExecutionOwnerNotifyWorker(reg, m.wakeupConfig.WakeupTimeout, m.logger, func(ctx context.Context, tenantID uuid.UUID, sessionID public.SessionID, args agentjobs.ExecutionOwnerNotifyJobArgs) error {
		return m.notifyExecutionOwner(ctx, tenantID, sessionID, args)
	})
}

// notifyExecutionOwner delivers a SystemKindExecutionUpdated control to the originating
// session when a background script exits after its spawn_script call already settled.
func (m *Module) notifyExecutionOwner(ctx context.Context, tenantID uuid.UUID, sessionID public.SessionID, args agentjobs.ExecutionOwnerNotifyJobArgs) error {
	if m.pool == nil || m.systemDelivery == nil {
		return errors.New("agentsession: execution owner notifier is not configured")
	}
	snapshot, origin, eligible, err := m.loadExecutionOwnerStatus(ctx, tenantID, sessionID, args)
	if turncontrol.MissingSession(err) {
		return nil
	}
	if err != nil || !eligible {
		return err
	}
	// If the session is currently starting or actively waiting on this exact execution,
	// let that call settle first so we do not emit a duplicate background notice.
	termEventID := "terminal:" + args.ExecutionID + ":exited"
	if slices.ContainsFunc(snapshot.State.PendingCalls, func(call domain.PendingToolCall) bool {
		if call.ExecutionID == args.ExecutionID && call.WorkspaceID == args.WorkspaceID {
			return true
		}
		if call.IsEventAwait() {
			meta, metaErr := domain.ExtractAwaitMeta(call)
			return metaErr == nil && slices.Contains(meta.EventIDs, termEventID)
		}
		return false
	}) {
		return kerneljobs.Snooze(500 * time.Millisecond)
	}
	err = m.systemDelivery.DeliverExecutionUpdated(ctx, store.TurnKey{TenantID: tenantID, SessionID: sessionID}, turncontrol.ExecutionUpdatedControl{
		InstanceID:  origin.InstanceID,
		DispatchID:  origin.DispatchID,
		WorkspaceID: origin.WorkspaceID,
		ExecutionID: origin.ExecutionID,
		EventID:     args.EventID,
		Name:        origin.Name,
	})
	if errors.Is(err, store.ErrTurnConflict) {
		return kerneljobs.Snooze(250 * time.Millisecond)
	}
	return err
}

func (m *Module) loadExecutionOwnerStatus(
	ctx context.Context,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	args agentjobs.ExecutionOwnerNotifyJobArgs,
) (store.TurnSnapshotResult, store.ExecutionOwner, bool, error) {
	st := store.New()
	var (
		snapshot store.TurnSnapshotResult
		origin   store.ExecutionOwner
		eligible bool
	)
	err := m.pool.WithinTenantRead(ctx, tenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		snapshot, readErr = st.GetTurnSnapshot(ctx, r, store.TurnSnapshotParams{TenantID: tenantID, SessionID: sessionID})
		if readErr != nil {
			return readErr
		}
		var found bool
		origin, found, readErr = st.FindSessionExecutionOrigin(ctx, r, snapshot.Session, args.WorkspaceID, args.ExecutionID)
		if readErr != nil || !found || !matchesOwnerNotify(origin, args) {
			return readErr
		}
		absorbed, readErr := st.IsExecutionNotifiedOrTerminal(ctx, r, snapshot.Session, origin.CommitIndex, origin.InstanceID, origin.ExecutionID)
		if readErr == nil && !absorbed {
			eligible = true
		}
		return readErr
	})
	return snapshot, origin, eligible, err
}

func matchesOwnerNotify(origin store.ExecutionOwner, args agentjobs.ExecutionOwnerNotifyJobArgs) bool {
	return origin.NotifyOnExit && origin.InstanceID == args.InstanceID && origin.DispatchID == args.DispatchID
}

func (m *Module) wakeExecution(ctx context.Context, req domain.WakeupRequest, args agentjobs.ExecutionWaitJobArgs, wake domain.WakeupHandler) error {
	tx := m.tenantTx
	if tx == nil {
		tx = m.pool
	}
	if tx == nil || m.executionTurns == nil {
		return errors.New("agentsession: execution wait worker is not configured")
	}
	snapshot, err := loadExecutionWaitSnapshot(ctx, tx, req.TenantID, req.SessionID)
	if turncontrol.MissingSession(err) {
		return nil
	}
	if err != nil {
		return err
	}
	index := slices.IndexFunc(snapshot.State.PendingCalls, args.Matches)
	if !snapshot.Session.TurnOpen || index < 0 {
		return nil
	}
	view, err := m.executionTurns.Inspect(ctx, store.TurnKey{TenantID: req.TenantID, SessionID: req.SessionID})
	if err != nil {
		return err
	}
	// A result may arrive between the last inspect and Park. Wake would
	// acknowledge a busy lease without launching a successor in that gap.
	if view.Running {
		return kerneljobs.Snooze(time.Second)
	}
	expected := snapshot.State.PendingCalls[index]
	if view.MessageID == "" {
		snooze, recErr := m.wakeEmptyExecutionSlot(ctx, req, snapshot.Session, expected, view, wake)
		if recErr != nil || snooze {
			return recErr
		}
	}
	req.ExpectedWait = &expected
	return args.AfterWake(wake(ctx, req))
}

func loadExecutionWaitSnapshot(ctx context.Context, tx db.TenantTransactor, tenantID uuid.UUID, sessionID public.SessionID) (store.TurnSnapshotResult, error) {
	var snapshot store.TurnSnapshotResult
	err := db.SingleTenantRead(ctx, tx, tenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		snapshot, readErr = store.New().GetTurnSnapshot(ctx, r, store.TurnSnapshotParams{TenantID: tenantID, SessionID: sessionID})
		return readErr
	})
	return snapshot, err
}

func (m *Module) wakeEmptyExecutionSlot(
	ctx context.Context,
	req domain.WakeupRequest,
	session domain.Session,
	expected domain.PendingToolCall,
	view store.TurnSnapshot,
	wake domain.WakeupHandler,
) (bool, error) {
	if view.Active() {
		req.ExpectedWait = &expected
		req.Reason = domain.WakeupReasonHandoff
		if err := wake(ctx, req); err != nil {
			return true, err
		}
		return true, kerneljobs.Snooze(time.Second)
	}
	restored, err := m.recoverExecutionWait(ctx, session, expected)
	if err != nil || !restored {
		return true, err
	}
	return false, nil
}

// Redis I/O stays outside the row lock. Reserve only a vacant slot, bound
// the transaction below the lease lifetime and publish only after commit.
func (m *Module) recoverExecutionWait(ctx context.Context, session domain.Session, expected domain.PendingToolCall) (bool, error) {
	txRunner := m.tenantTx
	if txRunner == nil {
		txRunner = m.pool
	}
	st := store.New()
	key := store.TurnKey{TenantID: session.TenantID, SessionID: session.ID}
	baseline, err := readRecoveryBaseline(ctx, txRunner, st, key)
	if err != nil || !baseline.TurnOpen {
		return false, err
	}
	if baseline.TurnClock != session.TurnClock || baseline.RevertClock != session.RevertClock || baseline.CommitSeq != session.CommitSeq {
		return false, kerneljobs.Snooze(time.Second)
	}
	repair, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lease, reserved, err := m.executionTurns.ReserveExecutionWait(repair, key)
	if err != nil {
		return false, err
	}
	if !reserved {
		return false, kerneljobs.Snooze(time.Second)
	}
	result, txErr := runExecutionWaitRecoveryTx(repair, txRunner, st, key, baseline, session.CommitSeq, lease.Token, expected)
	if txErr != nil {
		// Preserve recovery indexing conservatively on any transaction or commit error
		// so a stale concurrent repairer cannot remove an index entry kept by another repairer.
		result = store.ExecutionWaitRecovery{KeepRecovery: true}
	}
	restored, releaseErr := m.executionTurns.ReleaseExecutionWait(ctx, lease, result)
	return classifyExecutionWaitRecovery(txErr, releaseErr, restored)
}

func readRecoveryBaseline(ctx context.Context, txRunner db.TenantTransactor, st *store.Store, key store.TurnKey) (store.SessionBaseline, error) {
	var baseline store.SessionBaseline
	err := db.SingleTenantRead(ctx, txRunner, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		baseline, readErr = st.GetSessionBaseline(ctx, r, key.TenantID, key.SessionID)
		return readErr
	})
	return baseline, err
}

func runExecutionWaitRecoveryTx(
	ctx context.Context,
	txRunner db.TenantTransactor,
	st *store.Store,
	key store.TurnKey,
	baseline store.SessionBaseline,
	expectedCommitSeq int64,
	leaseToken string,
	expected domain.PendingToolCall,
) (store.ExecutionWaitRecovery, error) {
	var result store.ExecutionWaitRecovery
	err := txRunner.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		result = store.ExecutionWaitRecovery{}
		locked, lockErr := st.LockSessionStateMatchingBaseline(ctx, tx, key.TenantID, key.SessionID, baseline)
		if lockErr != nil {
			return lockErr
		}
		if locked.Session.CommitSeq != expectedCommitSeq {
			return store.ErrTurnLeaseLost
		}
		var (
			recoverErr error
			stillOpen  bool
		)
		result, stillOpen, recoverErr = agentcore.RecoverExecutionWaitTx(ctx, tx, st, locked, expected)
		if recoverErr != nil {
			return recoverErr
		}
		if stillOpen {
			_, recoverErr = st.WithLease(leaseToken).ClaimSessionLeaseLocked(ctx, tx, locked.Session)
		}
		return recoverErr
	})
	return result, err
}

func isExactTurnErr(err, target error) bool {
	if _, multi := errors.AsType[interface {
		error
		Unwrap() []error
	}](err); multi || errors.Unwrap(err) != nil {
		return false
	}
	return errors.Is(err, target)
}

func classifyExecutionWaitRecovery(txErr, releaseErr error, restored bool) (bool, error) {
	if txErr == nil {
		if releaseErr == nil {
			return restored, nil
		}
		if isExactTurnErr(releaseErr, store.ErrTurnConflict) || isExactTurnErr(releaseErr, store.ErrTurnLeaseLost) {
			return false, kerneljobs.Snooze(time.Second)
		}
		return false, releaseErr
	}
	if isExactTurnErr(txErr, store.ErrTurnLeaseLost) && (releaseErr == nil || isExactTurnErr(releaseErr, store.ErrTurnLeaseLost)) {
		return false, kerneljobs.Snooze(time.Second)
	}
	return false, errors.Join(txErr, releaseErr)
}
