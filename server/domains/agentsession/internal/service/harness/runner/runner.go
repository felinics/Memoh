// Package runner executes turns under renewable session leases.
package runner

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const heartbeat = 5 * time.Second

// Runner owns executions independently of River job contexts and RPC streams.
type Runner struct {
	pool         db.TenantTransactor
	store        *store.Store
	models       llm.ModelResolver
	turns        *store.TurnStore
	enqueue      domain.WakeupHandler
	logger       *slog.Logger
	slots        chan struct{}
	mu           sync.Mutex
	ctx          context.Context
	cancel       context.CancelFunc
	stopDeadline time.Time
	launch       func(store.TurnLease)
	wg           sync.WaitGroup
	nudgeWG      sync.WaitGroup
}

// A turn has two cancellation scopes. Losing the lease aborts all work,
// while a user stop interrupts execution but leaves authority for StopTx.
type turn struct {
	pool    db.TenantTransactor
	models  llm.ModelResolver
	turns   *store.TurnStore
	enqueue domain.WakeupHandler
	lease   store.TurnLease
	// Only opening and settlement retain write authority after a user stop.
	store              *store.Store
	owner              *store.Store
	session            domain.Session
	messageID          string
	resultCode         string
	notice             string
	requests           int32
	calls              int64
	inFlight           bool
	recovering         bool
	completedAtOpen    bool
	wasOpenAtBaseline  bool
	closedInStep       bool
	knownState         *domain.AgentState
	initialCommits     []domain.CommitRecord
	completedSuccessAt int64
	refreshMu          sync.Mutex
	mu                 sync.Mutex
	mirror             store.TurnSnapshot
	interrupt          context.CancelFunc
}

// New binds worker dependencies independently of customer-facing services.
func New(pool db.TenantTransactor, st *store.Store, models llm.ModelResolver, turns *store.TurnStore, enqueue domain.WakeupHandler, logger *slog.Logger, workers int) *Runner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{
		pool: pool, store: st, models: models, turns: turns, enqueue: enqueue,
		logger: logger, slots: make(chan struct{}, workers),
	}
}

// Start binds turn execution to the worker lifetime, not the RPC stream.
func (r *Runner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx != nil || r.turns == nil || r.pool == nil || r.enqueue == nil || r.store == nil || r.models == nil {
		return errors.New("chat: turn worker already started or not configured")
	}
	worker, cancel := context.WithCancel(ctx)
	r.ctx, r.cancel = worker, cancel
	// Only the worker lifetime owns a turn. A River job hands over a lease,
	// not its cancellation scope or request-scoped values.
	r.launch = func(lease store.TurnLease) {
		r.wg.Go(func() { r.runTurn(worker, lease) })
	}
	r.nudgeWG.Go(func() { r.watchNudges(worker) })
	return nil
}

// Stop cancels in-flight I/O and waits for lease owners up to ctx.Done().
func (r *Runner) Stop(ctx context.Context) error {
	r.mu.Lock()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		r.stopDeadline = time.Unix(0, 0)
	} else if dl, ok := ctx.Deadline(); ok {
		if r.stopDeadline.IsZero() || dl.Before(r.stopDeadline) {
			r.stopDeadline = dl
		}
	}
	if r.cancel != nil {
		r.cancel()
	}
	r.mu.Unlock()

	done := make(chan struct{})
	go func() {
		r.nudgeWG.Wait()
		r.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Wake returns after handoff. Keep the River job pending when all slots are busy.
func (r *Runner) Wake(ctx context.Context, req domain.WakeupRequest) error {
	// Join shutdown before touching Redis, including the interval between
	// receiving the grant and starting its owner. Never hold mu across I/O.
	r.mu.Lock()
	if r.ctx == nil || r.ctx.Err() != nil {
		r.mu.Unlock()
		return errors.New("chat: turn worker is stopping")
	}
	r.wg.Add(1)
	r.mu.Unlock()
	defer r.wg.Done()
	select {
	case r.slots <- struct{}{}:
	default:
		return kerneljobs.Snooze(250 * time.Millisecond)
	}
	key := store.TurnKey{TenantID: req.TenantID, SessionID: req.SessionID}
	lease, acquired, err := r.turns.Acquire(ctx, key)
	if err != nil || !acquired {
		<-r.slots
		return err
	}
	r.launch(lease)
	return nil
}

func (r *Runner) watchNudges(ctx context.Context) {
	_ = r.turns.WatchWakeupNudge(ctx, func(sigCtx context.Context, _ redis.Signal) {
		r.drainNudges(sigCtx)
	})
}

func (r *Runner) drainNudges(ctx context.Context) {
	const maxNudgeBatch = 16
	for ctx.Err() == nil {
		free := cap(r.slots) - len(r.slots)
		if free <= 0 {
			return
		}
		batch := min(free, maxNudgeBatch)
		keys, err := r.turns.PopWakeupNudges(ctx, batch)
		if err != nil || len(keys) == 0 {
			return
		}
		for _, key := range keys {
			if !r.tryWake(ctx, key) {
				return
			}
		}
		if len(keys) < batch {
			return
		}
	}
}

func (r *Runner) tryWake(ctx context.Context, key store.TurnKey) bool {
	select {
	case r.slots <- struct{}{}:
	default:
		return false
	}
	lease, acquired, err := r.turns.Acquire(ctx, key)
	if err != nil || !acquired {
		<-r.slots
		return true
	}
	r.launch(lease)
	return true
}

func (r *Runner) runTurn(ctx context.Context, lease store.TurnLease) {
	session := slog.String("session_id", lease.SessionID.String())
	var err error
	defer func() {
		<-r.slots
		if recovered := recover(); recovered != nil {
			r.logger.ErrorContext(ctx, "turn panicked", session, slog.Any("panic", recovered), slog.String("stack", string(debug.Stack())))
		} else if err == nil && ctx.Err() == nil {
			return
		}
		r.handoff(ctx, lease)
	}()
	if ctx.Err() != nil {
		return
	}
	if err = r.run(ctx, lease); err != nil && ctx.Err() == nil {
		r.logger.WarnContext(ctx, "turn execution interrupted", session, slog.Any("error", err))
	}
}

// The River job has already handed off execution. Only the departing owner
// can request another wakeup, and only after releasing its grant.
func (r *Runner) handoff(ctx context.Context, lease store.TurnLease) {
	now := time.Now()
	deadline := now.Add(heartbeat)
	r.mu.Lock()
	stopDL := r.stopDeadline
	r.mu.Unlock()
	if !stopDL.IsZero() {
		if !stopDL.After(now) {
			return
		}
		if stopDL.Before(deadline) {
			deadline = stopDL
		}
	}
	cleanup, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	wake, err := r.turns.Relinquish(cleanup, lease, ctx.Err() != nil)
	if err == nil && wake {
		err = turncontrol.Wake(cleanup, r.enqueue, lease.TurnKey, domain.WakeupReasonHandoff)
	}
	if err != nil {
		r.logger.WarnContext(cleanup, "turn handoff failed", slog.String("session_id", lease.SessionID.String()), slog.Any("error", err))
	}
}

func (r *Runner) run(ctx context.Context, l store.TurnLease) error {
	live, revoke := context.WithCancel(ctx)
	work, interrupt := context.WithCancel(live)
	t := &turn{
		pool: r.pool, turns: r.turns, enqueue: r.enqueue, models: r.models,
		lease: l, interrupt: interrupt,
		store: r.store.WithLease(l.Token),
		owner: r.store.WithLease(l.Token),
	}
	var watchers sync.WaitGroup
	defer func() {
		interrupt()
		revoke()
		watchers.Wait()
	}()
	sub, err := t.turns.SubscribeControl(live, l.TurnKey)
	if err != nil {
		return err
	}
	defer turncontrol.CloseSubscription(live, r.logger, sub)
	if err := t.refresh(live); err != nil {
		return err
	}
	watchers.Go(func() {
		tick := time.NewTicker(heartbeat)
		defer tick.Stop()
		for {
			select {
			case <-live.Done():
				return
			case <-tick.C:
				if err := t.turns.Renew(live, l, t.activeReceiptIDs()...); err != nil {
					revoke()
					return
				}
			}
		}
	})
	watchers.Go(func() { t.listen(live, sub, revoke) })
	return t.execute(live, work)
}

func (t *turn) activeReceiptIDs() []string {
	view := t.controls()
	ids := make([]string, 0, 1+len(view.Pending))
	if view.MessageID != "" {
		ids = append(ids, view.MessageID)
	} else if len(view.Pending) > 0 && view.Pending[0].MessageID != "" {
		ids = append(ids, view.Pending[0].MessageID)
	}
	for _, c := range view.Pending {
		if c.MessageID != "" {
			ids = append(ids, c.MessageID)
		}
	}
	return ids
}

func (t *turn) listen(ctx context.Context, sub *redis.SignalSubscription, revoke context.CancelFunc) {
	for {
		if _, err := sub.Next(ctx); err != nil {
			revoke()
			return
		}
		if err := t.refresh(ctx); err != nil {
			revoke()
			return
		}
	}
}

// Serialize reads, including those after an ACK, so a late signal cannot
// overwrite a newer snapshot with an already consumed queue head.
// Never hold mu across Redis I/O so heartbeats and controls() reads never stall.
func (t *turn) refresh(ctx context.Context) error {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	snapshot, err := t.turns.Inspect(ctx, t.lease.TurnKey)
	if err != nil {
		return err
	}
	t.storeMirror(snapshot)
	return nil
}

func (t *turn) storeMirror(snapshot store.TurnSnapshot) {
	t.mu.Lock()
	t.mirror = snapshot
	t.mu.Unlock()
	if snapshot.Stop != nil {
		t.interrupt()
	}
}

func (t *turn) controls() store.TurnSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mirror
}
