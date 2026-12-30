package watchdog

import (
	"context"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// RecoverySnapshot describes the durable head after any matching parked turn was sealed.
type RecoverySnapshot struct {
	Exists        bool
	Session       domain.Session
	State         domain.AgentState
	StopPersisted bool
}

// SessionInspector checks a claimed session in its tenant scope.
type SessionInspector func(context.Context, store.RecoveryClaim) (RecoverySnapshot, error)

type pgSessionInspector struct {
	pool  db.TenantTransactor
	store *store.Store
	turns *store.TurnStore
}

// NewSessionInspector binds tenant-scoped recovery to Redis claim verification.
func NewSessionInspector(pool db.TenantTransactor, turns *store.TurnStore) SessionInspector {
	if pool == nil || turns == nil {
		return nil
	}
	// A watchdog owns a recovery claim, never a worker's execution lease.
	i := &pgSessionInspector{pool: pool, store: store.New(), turns: turns}
	return i.inspect
}

// Read the same fence as a worker, check Redis without holding a connection,
// then lock and compare that fence. If a successor has issued a turn or changed
// the lease digest, the comparison fails. If it is still waiting for the lock,
// it must re-read the closed baseline before it can take over.
func (i *pgSessionInspector) inspect(ctx context.Context, claim store.RecoveryClaim) (RecoverySnapshot, error) {
	var baseline store.SessionBaseline
	err := i.pool.WithinTenantRead(ctx, claim.TenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		baseline, err = i.store.GetSessionBaseline(ctx, r, claim.TenantID, claim.SessionID)
		return err
	})
	// A queued delivery goes to the runner even if its opening commit is not
	// visible yet. Only an empty queue can lead to removing a missing session.
	if err != nil || !baseline.Exists && len(claim.Pending) != 0 {
		return RecoverySnapshot{}, err
	}
	valid, err := i.turns.VerifyRecoveryClaim(ctx, claim)
	if err != nil {
		return RecoverySnapshot{}, err
	}
	if !valid {
		return RecoverySnapshot{}, store.ErrTurnLeaseLost
	}
	var snap RecoverySnapshot
	err = i.pool.WithinTenantTx(ctx, claim.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var inspectErr error
		snap, inspectErr = i.inspectLocked(ctx, tx, claim, baseline)
		return inspectErr
	})
	return snap, err
}

func (i *pgSessionInspector) inspectLocked(ctx context.Context, tx db.Tx, claim store.RecoveryClaim, baseline store.SessionBaseline) (RecoverySnapshot, error) {
	if !baseline.Exists {
		return RecoverySnapshot{}, i.store.ConfirmSessionAbsent(ctx, tx, claim.TenantID, claim.SessionID)
	}
	session, err := i.store.LockSessionMatchingBaseline(ctx, tx, claim.TenantID, claim.SessionID, baseline)
	if err != nil {
		return RecoverySnapshot{}, err
	}
	state, err := turncontrol.StateAtHeadLocked(ctx, i.store, tx, session)
	if err != nil {
		return RecoverySnapshot{}, err
	}
	_, stopped, err := turncontrol.ResolveStopRecordLocked(ctx, i.store, tx, session, state, claim.Cancel)
	if err != nil {
		return RecoverySnapshot{}, err
	}
	if i.shouldStopParkedTurn(claim, session, state, stopped) {
		session, err = i.store.StopTurnWithPendingLocked(ctx, tx, session, state.PendingCalls, time.Time{})
	} else if retiringIdleWait(claim, session, state) {
		// A worker may have verified a delivery before losing its lease and
		// queue entry. Invalidate its baseline before retiring the last hint.
		session, err = i.store.WithLease(claim.Token).ClaimSessionLeaseLocked(ctx, tx, session)
	}
	if err != nil {
		return RecoverySnapshot{}, err
	}
	return RecoverySnapshot{
		Exists: true, Session: session, State: state.AtSafePoint(),
		StopPersisted: stopped && !session.TurnOpen,
	}, nil
}

// Only the runner may commit a pending cancellation, an opening command,
// or a turn with a deferred completion awaiting publication.
// Open workspace execution waits keep turn_open until settlement or cancellation.
func (i *pgSessionInspector) shouldStopParkedTurn(claim store.RecoveryClaim, session domain.Session, state domain.AgentState, stopped bool) bool {
	return session.TurnOpen && (claim.Cancel == nil || stopped) &&
		turncontrol.ProjectPhase(state) == turncontrol.PhaseParked && !hasOpeningCommand(claim) &&
		!turncontrol.HasExecutionWait(state) && !needsRunnerClose(session, state)
}

func retiringIdleWait(claim store.RecoveryClaim, session domain.Session, state domain.AgentState) bool {
	return !session.TurnOpen && state.Stage == domain.StateStageAwaitPending &&
		len(state.PendingCalls) != 0 && !state.HasImmediateOutcome() &&
		claim.Current == "" && claim.Cancel == nil && len(claim.Pending) == 0
}

// A standalone command stays queued between BeginTurn and its decision. The
// parked head still belongs to its predecessor, not to the open command.
func hasOpeningCommand(claim store.RecoveryClaim) bool {
	if claim.Current != "" || len(claim.Pending) == 0 || claim.Pending[0].Scope != store.ScopeClient {
		return false
	}
	in, system, err := turncontrol.DecodeTurnControl(claim.Pending[0])
	return err == nil && !system && in.Command != nil
}
