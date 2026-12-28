package agentsession

import (
	"context"
	"errors"
	"slices"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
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
		waits, next, err := st.FindExecutionWaits(ctx, tx, tenant, notice.WorkspaceID, notice.ExecutionID, after)
		if err != nil {
			return err
		}
		if len(waits) != 0 {
			items := make([]kerneljobs.BatchItem, len(waits))
			for i, wait := range waits {
				args := notice
				args.SessionID, args.InstanceID = wait.SessionID.String(), wait.InstanceID
				items[i].Args = args
			}
			if _, err := s.queue.InsertManyTx(ctx, tx, items); err != nil {
				return err
			}
		}
		if next == uuid.Nil() {
			return nil
		}
		after = next
	}
}

func configureExecutionWaits(m *Module, turns *store.TurnStore, deps Dependencies) {
	if !deps.Worker {
		return
	}
	m.executionTurns = turns
	queue := deps.WakeupEnqueuer
	turns.SetWaitScheduler(func(ctx context.Context, key store.TurnKey, calls []domain.PendingToolCall) error {
		return agentjobs.ScheduleExecutionWaits(ctx, queue, key.TenantID, key.SessionID, calls)
	})
}

func registerExecutionWaitWorker(m *Module, reg *kerneljobs.Registry, wake domain.WakeupHandler) {
	if wake == nil {
		return
	}
	agentjobs.RegisterExecutionWaitWorker(reg, m.wakeupConfig.WakeupTimeout, m.logger, func(ctx context.Context, req domain.WakeupRequest, args agentjobs.ExecutionWaitJobArgs) error {
		return m.wakeExecution(ctx, req, args, wake)
	})
}

func (m *Module) wakeExecution(ctx context.Context, req domain.WakeupRequest, args agentjobs.ExecutionWaitJobArgs, wake domain.WakeupHandler) error {
	if m.pool == nil || m.executionTurns == nil {
		return errors.New("agentsession: execution wait worker is not configured")
	}
	var snapshot store.TurnSnapshotResult
	err := db.SingleTenantRead(ctx, m.pool, req.TenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		snapshot, err = store.New().GetTurnSnapshot(ctx, r, store.TurnSnapshotParams{TenantID: req.TenantID, SessionID: req.SessionID})
		return err
	})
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
		restored, err := m.recoverExecutionWait(ctx, snapshot.Session, expected)
		if err != nil || !restored {
			return err
		}
	}
	req.ExpectedWait = &expected
	return args.AfterWake(wake(ctx, req))
}

// Redis I/O stays outside the row lock. Reserve only a vacant slot, bound
// the transaction below the lease lifetime and publish only after commit.
func (m *Module) recoverExecutionWait(ctx context.Context, session domain.Session, expected domain.PendingToolCall) (bool, error) {
	st := store.New()
	key := store.TurnKey{TenantID: session.TenantID, SessionID: session.ID}
	var baseline store.SessionBaseline
	err := db.SingleTenantRead(ctx, m.pool, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		baseline, err = st.GetSessionBaseline(ctx, r, key.TenantID, key.SessionID)
		return err
	})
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
	var messageID string
	err = m.pool.WithinTenantTx(repair, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		locked, lockErr := st.LockSessionStateMatchingBaseline(ctx, tx, key.TenantID, key.SessionID, baseline)
		if lockErr != nil {
			return lockErr
		}
		if locked.Session.CommitSeq != session.CommitSeq {
			return store.ErrTurnLeaseLost
		}
		var recoverErr error
		messageID, recoverErr = agentcore.RecoverExecutionWaitTx(ctx, tx, st, locked, expected)
		return recoverErr
	})
	if err != nil {
		messageID = ""
	}
	if releaseErr := m.executionTurns.ReleaseExecutionWait(ctx, lease, messageID); releaseErr != nil {
		return false, errors.Join(err, releaseErr)
	}
	if errors.Is(err, store.ErrTurnLeaseLost) {
		return false, kerneljobs.Snooze(time.Second)
	}
	return messageID != "", err
}
