package eventbus

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	// managedAwaitSweepGrace keeps polling CLI listeners slightly past their deadline
	// so late binding checks can observe frozen payloads before reclamation.
	managedAwaitSweepGrace = 5 * time.Second
	// MaintenanceWorkers lets GC progress while delivery is blocked.
	MaintenanceWorkers = 2
	// DefaultScanBatchSize bounds how many listeners are processed per keyset page.
	DefaultScanBatchSize int32 = 128
	// DefaultGCBatchSize bounds how many expired event candidates are scanned per keyset page.
	DefaultGCBatchSize int32 = 256
	// DefaultMaxPagesPerSweep caps pages visited per sweep tick before yielding to the next tick via resumeCursor.
	DefaultMaxPagesPerSweep = 16
	// DefaultSweepBudget caps wall-clock duration of one delivery or GC sweep pass before pausing at resumeCursor.
	DefaultSweepBudget = 30 * time.Second
	// DefaultCheckTimeout bounds one primary PG CheckWaitStatus read.
	DefaultCheckTimeout = 10 * time.Second
	// DefaultDeliverTimeout bounds one Redis + River DeliverEventReady call.
	DefaultDeliverTimeout = 10 * time.Second
	// DefaultWriteTimeout bounds one tenant-scoped event-DB listener delete.
	DefaultWriteTimeout = 2 * time.Second
	// DefaultGCTenantOpTimeout bounds one per-tenant GC reclamation transaction.
	DefaultGCTenantOpTimeout = 10 * time.Second
	// WaitStatusPending indicates exact wait instance W is still open in primary PostgreSQL.
	WaitStatusPending WaitStatus = "pending"
	// WaitStatusResolved indicates exact wait instance W is settled, cancelled, reverted, or absent in primary PostgreSQL.
	WaitStatusResolved WaitStatus = "resolved"

	outcomeOK      = "ok"
	outcomePartial = "partial"
	outcomeError   = "error"
)

var (
	errWorkerNotConfigured      = errors.New("eventbus: delivery worker requires events pool, delivery, and wait checker")
	errWaitCheckerNotConfigured = errors.New("eventbus: primary wait status checker is not configured")
	errUnknownWaitStatus        = errors.New("eventbus: unknown wait status")
)

// WaitStatus classifies the authoritative state of one exact wait instance W in primary PostgreSQL.
type WaitStatus string

// WaitStatusChecker checks primary PostgreSQL for the authoritative status of one exact wait instance W.
// Returning a non-nil error signals that primary PostgreSQL could not be queried safely; callers must
// preserve the listener and retry later rather than deleting it.
type WaitStatusChecker interface {
	CheckWaitStatus(ctx context.Context, wait domain.EventWaitKey) (WaitStatus, error)
}

// WaitStatusCheckerFunc adapts a function to WaitStatusChecker.
type WaitStatusCheckerFunc func(ctx context.Context, wait domain.EventWaitKey) (WaitStatus, error)

// PrimaryWaitChecker implements WaitStatusChecker against primary PostgreSQL using store.Store.GetStateAt.
type PrimaryWaitChecker struct {
	pool  db.TenantTransactor
	store *store.Store
}

// DeliveryWorkerConfig configures bounded delivery reconciliation and GC passes.
type DeliveryWorkerConfig struct {
	ScanBatchSize    int32
	GCBatchSize      int32
	MaxPagesPerSweep int
	SweepBudget      time.Duration
	CheckTimeout     time.Duration
	DeliverTimeout   time.Duration
	WriteTimeout     time.Duration
	GCOpTimeout      time.Duration
	Logger           *slog.Logger
	MeterProvider    metric.MeterProvider
	Now              func() time.Time
}

// DeliverySweepReport summarizes a listener reconciliation pass.
type DeliverySweepReport struct {
	sweep.Report
	OccurredDelivered      int
	OccurredConflicts      int
	OccurredDeliveryErrors int
	OccurredCleaned        int
	PendingOrphansCleaned  int
	PrimaryCheckErrors     int
	ListenerUpdateErrors   int
}

// GCReport summarizes one expired event garbage collection sweep.
type GCReport struct {
	Pages             int
	CandidatesScanned int
	Deleted           int64
	CompletionCleared int64
	TenantErrors      int
	PausedAtCursor    bool
}

type DeliveryWorker struct {
	listeners   *sweep.Pass[store.EventListenerCursor, domain.EventListener]
	expired     *sweep.Pass[store.ExpiredEventCursor, store.ExpiredEventCursor]
	eventsPool  EventsTransactor
	store       *store.EventStore
	delivery    turncontrol.SystemDelivery
	waitChecker WaitStatusChecker
	cfg         DeliveryWorkerConfig
	metrics     *workerMetrics
}

// NewPrimaryWaitChecker constructs a WaitStatusChecker backed by primary PostgreSQL's session store.
func NewPrimaryWaitChecker(primaryPool db.TenantTransactor, primaryStore *store.Store) *PrimaryWaitChecker {
	if primaryStore == nil {
		primaryStore = store.New()
	}
	return &PrimaryWaitChecker{pool: primaryPool, store: primaryStore}
}

// NewDeliveryWorker constructs a worker with bounded delivery reconciliation and GC passes.
func NewDeliveryWorker(
	eventsPool EventsTransactor,
	eventsStore *store.EventStore,
	delivery turncontrol.SystemDelivery,
	waitChecker WaitStatusChecker,
	cfg DeliveryWorkerConfig,
) *DeliveryWorker {
	if eventsStore == nil {
		eventsStore = store.NewEventStore()
	}
	cfg.Logger = eventLogger(cfg.Logger)
	cfg.ScanBatchSize = positiveOr(cfg.ScanBatchSize, DefaultScanBatchSize)
	cfg.GCBatchSize = positiveOr(cfg.GCBatchSize, DefaultGCBatchSize)
	cfg.MaxPagesPerSweep = positiveOr(cfg.MaxPagesPerSweep, DefaultMaxPagesPerSweep)
	cfg.SweepBudget = positiveOr(cfg.SweepBudget, DefaultSweepBudget)
	cfg.CheckTimeout = positiveOr(cfg.CheckTimeout, DefaultCheckTimeout)
	cfg.DeliverTimeout = positiveOr(cfg.DeliverTimeout, DefaultDeliverTimeout)
	cfg.WriteTimeout = positiveOr(cfg.WriteTimeout, DefaultWriteTimeout)
	cfg.GCOpTimeout = positiveOr(cfg.GCOpTimeout, DefaultGCTenantOpTimeout)
	w := &DeliveryWorker{
		eventsPool:  eventsPool,
		store:       eventsStore,
		delivery:    delivery,
		waitChecker: waitChecker,
		cfg:         cfg,
		metrics:     newWorkerMetrics(cfg.MeterProvider),
	}
	w.listeners = sweep.New(eventsPool, w.scanListenerPage)
	w.expired = sweep.New(eventsPool, w.scanExpiredPage)
	return w
}

// CheckWaitStatus implements WaitStatusChecker.
func (f WaitStatusCheckerFunc) CheckWaitStatus(ctx context.Context, wait domain.EventWaitKey) (WaitStatus, error) {
	return f(ctx, wait)
}

// CheckWaitStatus reads the session's projected AgentState from primary PostgreSQL and reports
// WaitStatusPending only when the exact wait InstanceID is still present in PendingCalls.
// Missing sessions return WaitStatusResolved; database connectivity errors propagate so listeners are preserved.
func (c *PrimaryWaitChecker) CheckWaitStatus(ctx context.Context, wait domain.EventWaitKey) (WaitStatus, error) {
	if c == nil || c.pool == nil || c.store == nil {
		return "", errWaitCheckerNotConfigured
	}
	norm, err := wait.Normalized()
	if err != nil {
		return "", err
	}
	var state domain.AgentState
	err = db.SingleTenantRead(ctx, c.pool, norm.TenantID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		state, readErr = c.store.GetStateAt(rCtx, r, store.GetStateAtParams{
			TenantID:  norm.TenantID,
			SessionID: norm.SessionID,
		})
		return readErr
	})
	if err != nil {
		if turncontrol.MissingSession(err) {
			return WaitStatusResolved, nil
		}
		return "", err
	}
	if waitIsPendingInState(state, norm.InstanceID) {
		return WaitStatusPending, nil
	}
	return WaitStatusResolved, nil
}

// BeginDrain lets River hand both unfinished passes to another replica.
func (w *DeliveryWorker) BeginDrain() {
	w.listeners.BeginDrain()
	w.expired.BeginDrain()
}

// RegisterPeriodic keeps maintenance off the turn handoff queue and the platform catalog.
func (w *DeliveryWorker) RegisterPeriodic(reg *jobs.Registry) {
	const queue = "agentcore_event_maintenance"
	const timeout = DefaultSweepBudget + 5*time.Second
	reg.DefineQueueWithConfigIfAbsent(queue, jobs.QueueConfig{
		MaxWorkers: MaintenanceWorkers, FetchPollInterval: time.Second, FetchCooldown: 5 * time.Millisecond,
	})
	jobs.RegisterIsolatedTicker(reg, "agentsession.event_delivery", queue, 5*time.Second, timeout,
		func(ctx context.Context, pos *sweep.Cursor[store.EventListenerCursor]) (bool, error) {
			report, err := w.SweepListeners(ctx, pos)
			return report.PausedAtCursor, err
		})
	jobs.RegisterIsolatedTicker(reg, "agentsession.event_gc", queue, 30*time.Second, timeout,
		func(ctx context.Context, pos *sweep.Cursor[store.ExpiredEventCursor]) (bool, error) {
			report, err := w.RunGC(ctx, pos)
			return report.PausedAtCursor, err
		})
}

func (w *DeliveryWorker) SweepListeners(ctx context.Context, cursor *sweep.Cursor[store.EventListenerCursor]) (DeliverySweepReport, error) {
	if w == nil || w.eventsPool == nil || w.delivery == nil || w.waitChecker == nil {
		return DeliverySweepReport{}, errWorkerNotConfigured
	}
	var rep DeliverySweepReport
	// One wait may watch many events across pages. Never cache a failed
	// lookup or reuse the snapshot across job attempts.
	checked := make(map[domain.EventWaitKey]WaitStatus)
	stats, err := w.listeners.Resume(ctx, cursor, w.cfg.Now, w.cfg.MaxPagesPerSweep, w.cfg.SweepBudget, w.cfg.CheckTimeout,
		func(c context.Context, cutoff time.Time, page []domain.EventListener, firstPage bool) *store.EventListenerCursor {
			var last *store.EventListenerCursor
			for _, l := range page {
				if c.Err() != nil {
					break
				}
				w.reconcile(c, l, cutoff, checked, &rep)
				if !sweep.CanAdvance(c, firstPage && last == nil) {
					break
				}
				last = store.ListenerCursor(l)
			}
			return last
		})
	rep.Report = stats
	w.metrics.recordDelivery(ctx, rep, err)
	return rep, err
}

func (w *DeliveryWorker) RunGC(ctx context.Context, cursor *sweep.Cursor[store.ExpiredEventCursor]) (GCReport, error) {
	if w == nil || w.eventsPool == nil || w.store == nil {
		return GCReport{}, errWorkerNotConfigured
	}
	var rep GCReport
	stats, err := w.expired.Resume(ctx, cursor, w.cfg.Now, w.cfg.MaxPagesPerSweep, w.cfg.SweepBudget, w.cfg.CheckTimeout,
		func(c context.Context, cutoff time.Time, page []store.ExpiredEventCursor, firstPage bool) *store.ExpiredEventCursor {
			return w.reclaimPage(c, page, cutoff, firstPage, &rep)
		})
	rep.Pages, rep.CandidatesScanned, rep.PausedAtCursor = stats.Pages, stats.Scanned, stats.PausedAtCursor
	w.metrics.gcRuns.add(ctx, maintenanceOutcome(err, stats.Scanned, rep.TenantErrors, rep.PausedAtCursor), 1)
	w.metrics.gcDeleted.Add(ctx, rep.Deleted+rep.CompletionCleared)
	return rep, err
}

func (w *DeliveryWorker) scanListenerPage(ctx context.Context, r db.GlobalReader, cutoff time.Time, after *store.EventListenerCursor) ([]domain.EventListener, *store.EventListenerCursor, error) {
	return w.store.ScanListeners(ctx, r, store.ScanListenersParams{Now: cutoff, After: after, Limit: w.cfg.ScanBatchSize})
}

func (w *DeliveryWorker) scanExpiredPage(ctx context.Context, r db.GlobalReader, cutoff time.Time, after *store.ExpiredEventCursor) ([]store.ExpiredEventCursor, *store.ExpiredEventCursor, error) {
	return w.store.ScanExpiredEvents(ctx, r, store.ScanExpiredEventsParams{Now: cutoff, After: after, Limit: w.cfg.GCBatchSize})
}

// Attempt each tenant once, in first-seen order. On interruption the cursor
// stops before the first unvisited tenant, even for interleaved rows.
func (w *DeliveryWorker) reclaimPage(ctx context.Context, page []store.ExpiredEventCursor, cutoff time.Time, firstPage bool, rep *GCReport) *store.ExpiredEventCursor {
	groups := make(map[uuid.UUID][]string)
	for _, row := range page {
		groups[row.TenantID] = append(groups[row.TenantID], row.EventID)
	}
	var last *store.ExpiredEventCursor
	for i, row := range page {
		if ctx.Err() != nil {
			break
		}
		if ids := groups[row.TenantID]; len(ids) > 0 {
			w.reclaim(ctx, row.TenantID, ids, cutoff, rep)
			if !sweep.CanAdvance(ctx, firstPage && last == nil) {
				break
			}
			delete(groups, row.TenantID)
		}
		last = &page[i]
	}
	return last
}

func (w *DeliveryWorker) reclaim(ctx context.Context, tenant uuid.UUID, ids []string, cutoff time.Time, rep *GCReport) {
	op, cancel := context.WithTimeout(ctx, w.cfg.GCOpTimeout)
	defer cancel()
	res, err := tenantWrite(op, w.eventsPool, tenant, func(c context.Context, tx db.Tx) (store.ReclaimExpiredEventsReport, error) {
		return w.store.ReclaimExpiredEventsByIDs(c, tx, tenant, ids, cutoff)
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		rep.TenantErrors++
		w.cfg.Logger.WarnContext(ctx, "expired event cleanup failed", slog.String("tenant_id", tenant.String()), slog.Any("error", err))
		return
	}
	rep.Deleted += res.NormalDeleted
	rep.CompletionCleared += res.CompletionCleared
}

func deliverReady(ctx context.Context, delivery turncontrol.SystemDelivery, l domain.EventListener) error {
	return delivery.DeliverEventReady(ctx, store.TurnKey{TenantID: l.TenantID, SessionID: l.ListenerSessionID}, turncontrol.EventReadyControl{
		InstanceID: l.InstanceID, EventID: l.EventID, CompletionSourceID: l.CompletionSourceID,
	})
}

func (w *DeliveryWorker) reconcile(ctx context.Context, l domain.EventListener, cutoff time.Time, checked map[domain.EventWaitKey]WaitStatus, rep *DeliverySweepReport) {
	// The CLI polls its own listeners. No pending tool in the primary
	// database represents that wait, even after a result has been frozen.
	if domain.IsManagedAwaitInstanceID(l.InstanceID) {
		if cutoff.After(l.TimeoutAt.Add(managedAwaitSweepGrace)) {
			w.deleteResolved(ctx, l, rep)
		}
		return
	}
	key := l.WaitKey()
	status, ok := checked[key]
	if !ok {
		check, cancel := context.WithTimeout(ctx, w.cfg.CheckTimeout)
		var err error
		status, err = w.waitChecker.CheckWaitStatus(check, key)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil && status != WaitStatusPending && status != WaitStatusResolved {
			err = errUnknownWaitStatus
		}
		if err != nil {
			rep.PrimaryCheckErrors++
			w.cfg.Logger.WarnContext(ctx, "primary wait status unavailable", slog.String("tenant_id", l.TenantID.String()), slog.Any("error", err))
			return
		}
		checked[key] = status
	}
	if status == WaitStatusResolved {
		w.deleteResolved(ctx, l, rep)
	} else if l.Occurred() {
		w.deliver(ctx, l, rep)
	}
}

func (w *DeliveryWorker) deliver(ctx context.Context, l domain.EventListener, rep *DeliverySweepReport) {
	op, cancel := context.WithTimeout(ctx, w.cfg.DeliverTimeout)
	defer cancel()
	var err error
	if l.Completion {
		err = db.SingleTenantRead(op, w.eventsPool, l.TenantID, func(c context.Context, r db.Reader) error {
			var readErr error
			l.CompletionSourceID, readErr = w.store.ListenerCompletionSource(c, r, l)
			return readErr
		})
		// The listener may have been removed after discovery.
		if err == nil && l.CompletionSourceID == "" {
			return
		}
	}
	if err == nil {
		err = deliverReady(op, w.delivery, l)
	}
	switch {
	case err == nil:
		rep.OccurredDelivered++
	case ctx.Err() != nil:
		return
	case errors.Is(err, store.ErrTurnConflict):
		rep.OccurredConflicts++
	default:
		rep.OccurredDeliveryErrors++
		w.cfg.Logger.WarnContext(ctx, "event delivery failed", slog.String("tenant_id", l.TenantID.String()), slog.String("instance_id", l.InstanceID), slog.Any("error", err))
	}
}

func (w *DeliveryWorker) deleteResolved(ctx context.Context, l domain.EventListener, rep *DeliverySweepReport) {
	op, cancel := context.WithTimeout(ctx, w.cfg.WriteTimeout)
	defer cancel()
	deleted, err := tenantWrite(op, w.eventsPool, l.TenantID, func(c context.Context, tx db.Tx) (int64, error) {
		return w.store.DeleteWaitListeners(c, tx, l.WaitKey(), []string{l.EventID})
	})
	switch {
	case err != nil && ctx.Err() != nil:
		return
	case err != nil:
		rep.ListenerUpdateErrors++
		w.cfg.Logger.WarnContext(ctx, "resolved listener cleanup failed", slog.Any("error", err))
	case deleted != 0 && l.Occurred():
		rep.OccurredCleaned++
	case deleted != 0:
		rep.PendingOrphansCleaned++
	}
}

func waitIsPendingInState(state domain.AgentState, instanceID string) bool {
	if state.Stage == domain.StateStageCompletedSuccess || state.Stage == domain.StateStageCompletedFailure {
		return false
	}
	return slices.ContainsFunc(state.PendingCalls, func(call domain.PendingToolCall) bool {
		return call.InstanceID == instanceID
	})
}
