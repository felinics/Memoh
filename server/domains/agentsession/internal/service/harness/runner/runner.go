// Package runner executes turns under renewable session leases.
package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/prefix"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	heartbeat              = 5 * time.Second
	defaultEventsOpTimeout = 10 * time.Second
	defaultHandoffTimeout  = 5 * time.Second
	drainSnoozeDelay       = 50 * time.Millisecond
	busySnoozeDelay        = 250 * time.Millisecond
)

// AwaitTimeoutScheduler enqueues scheduled await_event deadline jobs into River.
type AwaitTimeoutScheduler interface {
	EnqueueScheduledAt(ctx context.Context, req domain.AwaitTimeoutRequest, scheduledAt time.Time) (kerneljobs.InsertResult, error)
	EnqueueTx(ctx context.Context, tx db.WriteTx, req domain.AwaitTimeoutRequest) (kerneljobs.InsertResult, error)
	EnqueueScheduledAtTx(ctx context.Context, tx db.WriteTx, req domain.AwaitTimeoutRequest, scheduledAt time.Time) (kerneljobs.InsertResult, error)
}

// AwaitAuthorizer verifies whether a session may watch the requested typed dynamic events.
// Implementations receive events in the caller's original array order so error fields preserve
// original events[n] positions.
type AwaitAuthorizer func(ctx context.Context, tenantID uuid.UUID, sessionID public.SessionID, events []eventbuspub.DynamicEventID) error

// ExecutionWaitScheduler inserts one durable deadline check inside the write
// transaction that binds an execution wait.
type ExecutionWaitScheduler func(context.Context, db.WriteTx, uuid.UUID, public.SessionID, domain.PendingToolCall) error

// Option configures optional Runner capabilities such as await_event scheduling and workspace tools.
type Option func(*Runner)

type leaseReleaseContext struct{ context.Context }

// MCPSummaryLoader loads lightweight enabled MCP server summaries for ContextPrefix injection.
type MCPSummaryLoader func(ctx context.Context, tenantID, userID uuid.UUID) ([]mcppub.ServerSummary, error)

// Runner owns executions independently of River job contexts and RPC streams.
type Runner struct {
	pool                   db.TenantTransactor
	store                  *store.Store
	models                 llm.ModelResolver
	retryDelay             func(context.Context, time.Duration) error
	workspaceOperations    public.WorkspaceOperations
	workspaceConnectIssuer public.WorkspaceConnectIssuer
	mediaStore             *media.Store
	acpBridge              public.ACPBridge
	mcpSummaryLoader       MCPSummaryLoader
	turns                  *store.TurnStore
	enqueue                domain.WakeupHandler
	events                 *eventbus.AgentEventBus
	timeouts               AwaitTimeoutScheduler
	scheduleExecutionWaits ExecutionWaitScheduler
	authorizeAwait         AwaitAuthorizer
	now                    func() time.Time
	eventsOpTimeout        time.Duration
	logger                 *slog.Logger
	metrics                *metrics.Recorder
	handoffTimeout         time.Duration
	slots                  chan struct{}
	draining               atomic.Bool
	mu                     sync.Mutex
	acceptCtx              context.Context
	acceptCancel           context.CancelFunc
	turnCtx                context.Context
	turnCancel             context.CancelFunc
	stopDeadline           time.Time
	cleanupCtx             context.Context
	expireCleanup          context.CancelFunc
	cleanupTimer           *time.Timer
	drainErrs              []error
	handedOff              bool
	launch                 func(store.TurnLease, *domain.PendingToolCall)
	wg                     sync.WaitGroup
	nudgeWG                sync.WaitGroup
}

type openBaseline struct {
	RevertClock          int64
	TurnClock            int64
	TurnOpen             bool
	MainTrackCommitIndex int64
}

// A turn has two cancellation scopes. Losing the lease aborts all work,
// while a user stop interrupts execution but leaves authority for StopTx.
type turn struct {
	prefix                 prefix.Cache
	pool                   db.TenantTransactor
	models                 llm.ModelResolver
	retryDelay             func(context.Context, time.Duration) error
	workspaceOperations    public.WorkspaceOperations
	workspaceConnectIssuer public.WorkspaceConnectIssuer
	mediaStore             *media.Store
	acpBridge              public.ACPBridge
	mcpSummaryLoader       MCPSummaryLoader
	sessionActorOverride   uuid.UUID
	turns                  *store.TurnStore
	wakePending            func(context.Context, store.TurnKey)
	events                 *eventbus.AgentEventBus
	timeouts               AwaitTimeoutScheduler
	scheduleExecutionWaits ExecutionWaitScheduler
	authorizeAwait         AwaitAuthorizer
	now                    func() time.Time
	eventsOpTimeout        time.Duration
	logger                 *slog.Logger
	lease                  store.TurnLease
	expectedWait           *domain.PendingToolCall
	// Opening and settlement share the lease but allow a pending user stop.
	store                   *store.Store
	session                 domain.Session
	hierarchyLoaded         bool
	hierarchy               *store.SessionHierarchy
	baseline                openBaseline
	messageID               string
	scope                   store.ControlDeduplicationScope
	openingRaw              string
	streamStartCommitIndex  int64
	streamMismatched        bool
	result                  store.TurnResult
	pendingRejection        *op.ControlReceipt
	outcome                 metrics.TurnOutcome
	closedInStep            bool
	parked                  bool
	releaseOnly             bool
	staleWaitParked         bool
	knownState              *domain.AgentState
	openingSubagentStart    *store.SubagentStart
	hasManagedSubagentStart bool
	initialCommits          []domain.CommitRecord
	completedSuccessAt      int64
	settledWaits            []domain.PendingToolCall
	armedWaits              []domain.PendingToolCall
	requestIndex            int32
	recovering              bool
	dispatchVersion         int64
	refreshMu               sync.Mutex
	mu                      sync.Mutex
	mirror                  store.TurnSnapshot
	interrupt               context.CancelFunc
	steerNotify             chan struct{}
}

// WithAwaitSupport injects the event bus, River timeout scheduler, and optional UTC clock.
func WithAwaitSupport(events *eventbus.AgentEventBus, timeouts AwaitTimeoutScheduler, now func() time.Time) Option {
	return func(r *Runner) {
		r.events = events
		r.timeouts = timeouts
		if now != nil {
			r.now = now
		}
	}
}

// WithExecutionWaitScheduler registers the transactional deadline scheduler for bound execution waits.
func WithExecutionWaitScheduler(schedule ExecutionWaitScheduler) Option {
	return func(r *Runner) {
		r.scheduleExecutionWaits = schedule
	}
}

// WithAwaitAuthorizer overrides the default fail-closed typed dynamic event authorizer.
func WithAwaitAuthorizer(authorizer AwaitAuthorizer) Option {
	return func(r *Runner) {
		if authorizer != nil {
			r.authorizeAwait = authorizer
		}
	}
}

// WithEventsOpTimeout overrides the per-operation timeout applied to events-database
// reads from Runner when positive.
func WithEventsOpTimeout(d time.Duration) Option {
	return func(r *Runner) {
		if d > 0 {
			r.eventsOpTimeout = d
		}
	}
}

// WithWorkspaceOperations enables workspace tools on workers with a connector.
func WithWorkspaceOperations(operations public.WorkspaceOperations) Option {
	return func(r *Runner) { r.workspaceOperations = operations }
}

// WithRetryDelay overrides the sleep function used during transient LLM retry backoff (for tests).
func WithRetryDelay(fn func(context.Context, time.Duration) error) Option {
	return func(r *Runner) { r.retryDelay = fn }
}

// WithWorkspaceConnectIssuer configures secret-free connect instructions for workspace_connect.
func WithWorkspaceConnectIssuer(issuer public.WorkspaceConnectIssuer) Option {
	return func(r *Runner) { r.workspaceConnectIssuer = issuer }
}

// WithMediaStore attaches optional tenant-isolated object storage for chat attachments and workspace media.
func WithMediaStore(store *media.Store) Option {
	return func(r *Runner) { r.mediaStore = store }
}

// WithACPBridge connects external ACP agent execution over connected workspace daemons.
func WithACPBridge(bridge public.ACPBridge) Option {
	return func(r *Runner) {
		if bridge != nil {
			r.acpBridge = bridge
		}
	}
}

// WithMCPSummaryLoader attaches a lightweight loader for enabled MCP server summaries in ContextPrefix.
func WithMCPSummaryLoader(loader MCPSummaryLoader) Option {
	return func(r *Runner) {
		r.mcpSummaryLoader = loader
	}
}

// WithMetrics attaches a worker metrics Recorder and registers live slot and drain gauges.
func WithMetrics(rec *metrics.Recorder) Option {
	return func(r *Runner) {
		r.metrics = rec
	}
}

// WithHandoffTimeout bounds shutdown handoffs, not ordinary turn recovery.
func WithHandoffTimeout(d time.Duration) Option {
	return func(r *Runner) {
		if d > 0 {
			r.handoffTimeout = d
		}
	}
}

// New binds worker dependencies independently of customer-facing services.
func New(
	pool db.TenantTransactor,
	st *store.Store,
	models llm.ModelResolver,
	turns *store.TurnStore,
	enqueue domain.WakeupHandler,
	logger *slog.Logger,
	workers int,
	opts ...Option,
) *Runner {
	if logger == nil {
		logger = slog.Default()
	}
	r := &Runner{
		pool:            pool,
		store:           st,
		models:          models,
		turns:           turns,
		enqueue:         enqueue,
		handoffTimeout:  defaultHandoffTimeout,
		eventsOpTimeout: defaultEventsOpTimeout,
		logger:          logger,
		slots:           make(chan struct{}, workers),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	if r.metrics != nil {
		_ = r.metrics.RegisterWorker(func() metrics.WorkerSnapshot {
			return metrics.WorkerSnapshot{
				ActiveTurns: r.ActiveTurns(),
				MaxTurns:    r.MaxTurns(),
				Draining:    r.Draining(),
			}
		})
	}
	return r
}

// Start binds turn execution to the worker lifetime, not the RPC stream.
func (r *Runner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.turnCtx != nil || r.turns == nil || r.pool == nil || r.enqueue == nil || r.store == nil || r.models == nil {
		return errors.New("chat: turn worker already started or not configured")
	}
	acceptCtx, acceptCancel := context.WithCancel(ctx)
	turnCtx, turnCancel := context.WithCancel(ctx)
	r.acceptCtx, r.acceptCancel = acceptCtx, acceptCancel
	r.turnCtx, r.turnCancel = turnCtx, turnCancel
	r.draining.Store(false)
	// Only the worker lifetime owns a turn. A River job hands over a lease,
	// not its cancellation scope or request-scoped values.
	r.launch = func(lease store.TurnLease, expected *domain.PendingToolCall) {
		r.wg.Go(func() { r.runTurn(turnCtx, lease, expected) })
	}
	r.nudgeWG.Go(func() { r.watchNudges(acceptCtx) })
	return nil
}

// BeginDrain closes intake and publishes the total deadline before River stops.
// In-flight turns keep running until Stop, including during the soft wait.
func (r *Runner) BeginDrain(total context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.beginDrainLocked(total)
}

// Drain stops accepting new wakeups and waits for in-flight turns to complete naturally up to ctx.Done().
// It leaves active turn contexts running if ctx expires so callers can fall back to Stop,
// and cancels turnCtx once all in-flight turns have finished.
func (r *Runner) Drain(ctx context.Context) error {
	// The soft wait must not consume the reserved handoff window.
	r.BeginDrain(context.WithoutCancel(ctx))
	if err := r.waitGroup(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.turnCancel != nil {
		r.turnCancel()
	}
	return errors.Join(r.drainErrs...)
}

// Stop cancels in-flight I/O and waits for lease owners up to ctx.Done().
func (r *Runner) Stop(ctx context.Context) error {
	r.mu.Lock()
	r.beginDrainLocked(ctx)
	if r.turnCancel != nil {
		r.turnCancel()
	}
	r.mu.Unlock()

	err := r.waitGroup(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	return errors.Join(err, errors.Join(r.drainErrs...))
}

// HandedOff reports a confirmed wakeup during this drain, not a slot count.
func (r *Runner) HandedOff() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handedOff
}

// ActiveTurns returns the number of currently occupied turn execution slots.
func (r *Runner) ActiveTurns() int {
	return len(r.slots)
}

// MaxTurns returns the configured maximum concurrent turn execution slots.
func (r *Runner) MaxTurns() int {
	return cap(r.slots)
}

// Draining reports whether the runner has entered draining state and stopped accepting new work.
func (r *Runner) Draining() bool {
	return r.draining.Load()
}

// Wake returns after handoff. Keep the River job pending when draining or when all slots are busy.
func (r *Runner) Wake(ctx context.Context, req domain.WakeupRequest) error {
	// Join shutdown before touching Redis, including the interval between
	// receiving the grant and starting its owner. Never hold mu across I/O.
	r.mu.Lock()
	if r.turnCtx == nil || r.turnCtx.Err() != nil {
		r.mu.Unlock()
		return errors.New("chat: turn worker is stopping")
	}
	if r.draining.Load() || (r.acceptCtx != nil && r.acceptCtx.Err() != nil) {
		r.mu.Unlock()
		return kerneljobs.Snooze(drainSnoozeDelay)
	}
	r.wg.Add(1)
	r.mu.Unlock()
	defer r.wg.Done()
	select {
	case r.slots <- struct{}{}:
	default:
		r.metrics.RecordSlotSaturated(ctx, metrics.SaturationSourceRiver)
		return kerneljobs.Snooze(busySnoozeDelay)
	}
	key := store.TurnKey{TenantID: req.TenantID, SessionID: req.SessionID}
	lease, acquired, err := r.turns.Acquire(ctx, key)
	if err != nil || !acquired {
		<-r.slots
		// Another signal can win after Inspect and then turn out to be
		// stale. It will release the lease without inspecting our wait.
		if err == nil && req.ExpectedWait != nil {
			return kerneljobs.Snooze(busySnoozeDelay)
		}
		return err
	}
	r.launch(lease, req.ExpectedWait)
	return nil
}

func (r *Runner) beginDrainLocked(total context.Context) {
	r.draining.Store(true)
	if r.acceptCancel != nil {
		r.acceptCancel()
	}
	dl, ok := total.Deadline()
	if errors.Is(total.Err(), context.DeadlineExceeded) || (ok && dl.IsZero()) {
		dl, ok = time.Unix(0, 0), true
	}
	if !ok || (!r.stopDeadline.IsZero() && !dl.Before(r.stopDeadline)) {
		return
	}
	r.stopDeadline = dl
	// A recovery already in Redis or Dispatch cannot have its deadline
	// changed. Cancel its shared parent when the tighter deadline arrives.
	if r.expireCleanup == nil {
		return
	}
	if r.cleanupTimer != nil {
		r.cleanupTimer.Stop()
	}
	if remaining := time.Until(dl); remaining > 0 {
		r.cleanupTimer = time.AfterFunc(remaining, r.expireCleanup)
	} else {
		r.expireCleanup()
	}
}

func (r *Runner) waitGroup(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		r.nudgeWG.Wait()
		r.wg.Wait()
		r.mu.Lock()
		if r.cleanupTimer != nil {
			r.cleanupTimer.Stop()
		}
		r.mu.Unlock()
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

func (r *Runner) watchNudges(ctx context.Context) {
	_ = r.turns.WatchWakeupNudge(ctx, func(sigCtx context.Context, _ redis.Signal) {
		r.drainNudges(sigCtx)
	})
}

func (r *Runner) drainNudges(ctx context.Context) {
	const maxNudgeBatch = 16
	for ctx.Err() == nil && !r.draining.Load() {
		free := cap(r.slots) - len(r.slots)
		if free <= 0 {
			r.metrics.RecordSlotSaturated(ctx, metrics.SaturationSourceNudge)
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
	if r.draining.Load() || ctx.Err() != nil {
		return false
	}
	select {
	case r.slots <- struct{}{}:
	default:
		r.metrics.RecordSlotSaturated(ctx, metrics.SaturationSourceNudge)
		return false
	}
	lease, acquired, err := r.turns.Acquire(ctx, key)
	if err != nil || !acquired {
		<-r.slots
		return true
	}
	r.launch(lease, nil)
	return true
}

func (r *Runner) runTurn(ctx context.Context, lease store.TurnLease, expected *domain.PendingToolCall) {
	started := time.Now()
	session := slog.String("session_id", lease.SessionID.String())
	t := &turn{
		pool:                   r.pool,
		turns:                  r.turns,
		wakePending:            r.wakePending,
		models:                 r.models,
		retryDelay:             r.retryDelay,
		workspaceOperations:    r.workspaceOperations,
		workspaceConnectIssuer: r.workspaceConnectIssuer,
		mediaStore:             r.mediaStore,
		acpBridge:              r.acpBridge,
		mcpSummaryLoader:       r.mcpSummaryLoader,
		events:                 r.events,
		timeouts:               r.timeouts,
		scheduleExecutionWaits: r.scheduleExecutionWaits,
		authorizeAwait:         r.authorizeAwait,
		now:                    r.now,
		eventsOpTimeout:        r.eventsOpTimeout,
		logger:                 r.logger,
		lease:                  lease,
		expectedWait:           expected,
	}
	outcome := metrics.TurnOutcomeHandoff
	var err error
	defer func() {
		<-r.slots
		if recovered := recover(); recovered != nil {
			outcome = metrics.TurnOutcomePanicked
			r.logger.ErrorContext(ctx, "turn panicked", session, slog.Any("panic", recovered), slog.String("stack", string(debug.Stack())))
			r.handoff(ctx, lease)
		} else if err != nil {
			outcome = metrics.TurnOutcomeHandoff
			r.handoff(ctx, lease)
		}
		r.metrics.RecordTurn(context.WithoutCancel(ctx), outcome, time.Since(started))
	}()
	if err = ctx.Err(); err != nil {
		return
	}
	outcome, err = r.run(ctx, t)
	if err != nil && ctx.Err() == nil {
		r.logger.WarnContext(ctx, "turn execution interrupted", session, slog.Any("error", err))
	}
}

// The River job has already handed off execution. Only the departing owner
// can request another wakeup, and only after releasing its grant.
func (r *Runner) handoff(ctx context.Context, lease store.TurnLease) {
	shutdown := ctx.Err() != nil
	cleanup, cancel := r.cleanupContext(ctx, shutdown)
	defer cancel()
	sent, err := r.transfer(cleanup, lease, shutdown)
	r.recordWakeup(cleanup, lease.TurnKey, domain.WakeupReasonHandoff, sent, err)
}

// Finish has already removed the lease. This is a signal for the next
// control, not an execution failure that can be retried via Relinquish.
func (r *Runner) wakePending(ctx context.Context, key store.TurnKey) {
	cleanup, cancel := r.cleanupContext(ctx, false)
	defer cancel()
	err := r.dispatch(cleanup, key, domain.WakeupReasonSteer)
	r.recordWakeup(cleanup, key, domain.WakeupReasonSteer, false, err)
}

func (r *Runner) recordWakeup(ctx context.Context, key store.TurnKey, reason domain.WakeupReason, handedOff bool, err error) {
	// Settle before logging and leaving the wait group. Do not carry
	// historical recovery failures into an unrelated future shutdown.
	r.mu.Lock()
	if r.draining.Load() || (r.turnCtx != nil && r.turnCtx.Err() != nil) {
		r.handedOff = r.handedOff || handedOff
		if !r.stopDeadline.IsZero() && !time.Now().Before(r.stopDeadline) && !errors.Is(err, context.DeadlineExceeded) {
			err = errors.Join(err, context.DeadlineExceeded)
		}
		if err != nil {
			r.drainErrs = append(r.drainErrs, fmt.Errorf("turn %s for %s: %w", reason, key.SessionID, err))
		}
	}
	r.mu.Unlock()
	if err != nil {
		r.logger.WarnContext(ctx, "turn wakeup failed", slog.String("session_id", key.SessionID.String()), slog.String("reason", string(reason)), slog.Any("error", err))
	}
}

func (r *Runner) cleanupContext(ctx context.Context, shutdown bool) (context.Context, context.CancelFunc) {
	budget := defaultHandoffTimeout
	if shutdown {
		budget = r.handoffTimeout
	}
	deadline := time.Now().Add(budget)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cleanupCtx == nil {
		r.cleanupCtx, r.expireCleanup = context.WithCancel(context.WithoutCancel(ctx))
	}
	if !r.stopDeadline.IsZero() && r.stopDeadline.Before(deadline) {
		deadline = r.stopDeadline
	}
	return context.WithDeadline(r.cleanupCtx, deadline)
}

// Keep Done and Err: a fixed socket deadline would prevent rueidis from
// observing a shorter drain deadline published during the lease release.
func withoutSocketDeadline(ctx context.Context) context.Context {
	return leaseReleaseContext{ctx}
}

func (leaseReleaseContext) Deadline() (time.Time, bool) { return time.Time{}, false }

func (r *Runner) transfer(ctx context.Context, lease store.TurnLease, shutdown bool) (bool, error) {
	deadline, _ := ctx.Deadline()
	if ctx.Err() != nil || !time.Now().Before(deadline) {
		return false, context.DeadlineExceeded
	}
	wake, err := r.turns.Relinquish(withoutSocketDeadline(ctx), lease, shutdown)
	if err != nil || !wake {
		return false, err
	}
	err = r.dispatch(ctx, lease.TurnKey, domain.WakeupReasonHandoff)
	return err == nil, err
}

// Dispatch shares the remaining budget with Relinquish. Wake would
// detach cancellation again and impose its own five-second timeout.
func (r *Runner) dispatch(ctx context.Context, key store.TurnKey, reason domain.WakeupReason) error {
	deadline, _ := ctx.Deadline()
	r.mu.Lock()
	stopDeadline := r.stopDeadline
	r.mu.Unlock()
	if !stopDeadline.IsZero() && stopDeadline.Before(deadline) {
		deadline = stopDeadline
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	if ctx.Err() != nil || !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return r.enqueue(ctx, domain.WakeupRequest{
		TenantID: key.TenantID, SessionID: key.SessionID, Reason: reason,
	})
}

func (r *Runner) run(ctx context.Context, t *turn) (metrics.TurnOutcome, error) {
	l := t.lease
	t.store = r.store.WithLease(l.Token)
	live, revoke := context.WithCancel(ctx)
	work, interrupt := context.WithCancel(live)
	t.interrupt = interrupt
	var watchers sync.WaitGroup
	defer func() {
		interrupt()
		revoke()
		watchers.Wait()
	}()
	sub, err := t.turns.SubscribeControl(live, l.TurnKey)
	if err != nil {
		return metrics.TurnOutcomeHandoff, err
	}
	defer turncontrol.CloseSubscription(live, r.logger, sub)
	if err := t.refresh(live); err != nil {
		return metrics.TurnOutcomeHandoff, err
	}
	// Long-queued receipts must not expire before the first heartbeat.
	if err := t.turns.RenewSnapshot(live, l, t.controls()); err != nil {
		return metrics.TurnOutcomeHandoff, err
	}
	watchers.Go(func() {
		tick := time.NewTicker(heartbeat)
		defer tick.Stop()
		for {
			select {
			case <-live.Done():
				return
			case <-tick.C:
				if err := t.turns.RenewSnapshot(live, l, t.controls()); err != nil {
					revoke()
					return
				}
			}
		}
	})
	watchers.Go(func() { t.listen(live, sub, revoke) })
	if err := t.execute(live, work); err != nil {
		return metrics.TurnOutcomeHandoff, err
	}
	if t.outcome == "" {
		return commandTurnOutcome(t.result.Code), nil
	}
	return t.outcome, nil
}

// No new request may start while tools from the previous one are pending.
func (t *turn) toolRequestIndex() int32 {
	return max(t.requestIndex, 1)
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
	return t.storeMirror(snapshot)
}

func (t *turn) storeMirror(snapshot store.TurnSnapshot) error {
	t.mu.Lock()
	if snapshot.Version < t.mirror.Version {
		t.mu.Unlock()
		return store.ErrTurnLeaseLost
	}
	changed := snapshot.Version > t.mirror.Version && (len(snapshot.Pending) > 0 || snapshot.Cancel != nil)
	t.mirror = snapshot
	notify := t.steerNotify
	if changed && notify != nil {
		close(notify)
		t.steerNotify = nil
	}
	t.mu.Unlock()
	if snapshot.Cancel != nil && t.interrupt != nil {
		t.interrupt()
	}
	return nil
}

// waitForSteer blocks until a new pending control arrives (version > dispatchVersion) or ctx ends.
func (t *turn) waitForSteer(ctx context.Context) error {
	if t.turns == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	for {
		t.mu.Lock()
		if t.mirror.Cancel != nil {
			t.mu.Unlock()
			return context.Canceled
		}
		if len(t.mirror.Pending) > 0 && t.mirror.Version > t.dispatchVersion {
			t.mu.Unlock()
			return domain.ErrDispatchYielded
		}
		ch := t.steerNotify
		if ch == nil {
			ch = make(chan struct{})
			t.steerNotify = ch
		}
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (t *turn) controls() store.TurnSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mirror
}

func positiveOr[T ~int | ~int32 | ~int64](value, fallback T) T {
	if value > 0 {
		return value
	}
	return fallback
}

func (t *turn) setPhase(ctx context.Context, phase string) error {
	if t.turns == nil {
		return nil
	}
	if err := t.turns.SetPhase(ctx, t.lease, phase); err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return handoff{err}
	}
	return nil
}

func (t *turn) notifyProgress(ctx context.Context) error {
	if t.turns != nil {
		if err := t.turns.Notify(ctx, t.lease); err != nil {
			return handoff{err}
		}
	}
	return nil
}

func (t *turn) log() *slog.Logger {
	if t.logger != nil {
		return t.logger
	}
	return slog.Default()
}
