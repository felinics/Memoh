package runner

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	// DefaultAwaitScannerInterval is the low-frequency cadence for primary-PG overdue await fallback scans.
	DefaultAwaitScannerInterval = 60 * time.Second
	// DefaultAwaitScannerGrace delays fallback re-enqueue behind River's normal scheduler window.
	DefaultAwaitScannerGrace = 30 * time.Second
	// DefaultAwaitScannerBatchSize bounds sessions fetched per keyset cursor page under role_system_ro.
	DefaultAwaitScannerBatchSize int32 = 128
	// DefaultAwaitScannerMaxPages bounds pages visited per sweep to prevent head-of-line starvation.
	DefaultAwaitScannerMaxPages = 16
	// DefaultAwaitScannerOpTimeout bounds per-session tenant inspection and River enqueue operations.
	DefaultAwaitScannerOpTimeout = 10 * time.Second
	// DefaultAwaitScannerSweepBudget caps wall-clock duration for a single overdue-await sweep pass.
	DefaultAwaitScannerSweepBudget = 30 * time.Second
)

var errScannerNotConfigured = errors.New("runner: await timeout scanner requires system reader, tenant transactions, store and enqueuers")

// AwaitTimeoutScannerConfig configures the low-frequency primary-PG overdue await fallback scanner.
type AwaitTimeoutScannerConfig struct {
	Interval        time.Duration
	GracePeriod     time.Duration
	BatchSize       int32
	MaxPagesPerTick int
	OpTimeout       time.Duration
	SweepBudget     time.Duration
	Logger          *slog.Logger
	Now             func() time.Time
}

// AwaitTimeoutSweepReport summarizes one keyset-paginated overdue-await scan pass.
type AwaitTimeoutSweepReport struct {
	sweep.Report
	Reenqueued   int
	Deduplicated int
	Skipped      int
	Errors       int
}

// AwaitTimeoutScanner periodically scans public.agent_sessions via WithinSystemRead using the
// narrow partial index idx_agent_sessions_next_await_timeout (next_await_timeout_at, tenant_id, id),
// then rechecks the locked head in tenant scope. Enqueueing a signal never clears the check.
type AwaitTimeoutScanner struct {
	loops     sweep.Group
	pass      *sweep.Pass[store.AwaitTimeoutCursor, store.OverdueAwaitSession]
	sysReader db.SystemReadRunner
	tenantTx  db.TenantTransactor
	store     *store.Store
	scheduler AwaitTimeoutScheduler
	wakeTx    func(context.Context, db.WriteTx, domain.WakeupRequest) (kerneljobs.InsertResult, error)
	cfg       AwaitTimeoutScannerConfig
}

func hasAwaitDeadline(call domain.PendingToolCall) bool {
	return call.IsAwaitCall() && call.TimeoutAt != nil && !call.TimeoutAt.IsZero()
}

func timeoutRequest(tenantID uuid.UUID, sessionID public.SessionID, call domain.PendingToolCall) domain.AwaitTimeoutRequest {
	return domain.AwaitTimeoutRequest{
		TenantID: tenantID, SessionID: sessionID, InstanceID: call.InstanceID, TimeoutAt: call.TimeoutAt.UTC(),
	}
}

func awaitClock(ctx context.Context, st *store.Store, r db.Reader, now func() time.Time) (time.Time, error) {
	if now != nil {
		return now().UTC(), nil
	}
	return st.AwaitClock(ctx, r)
}

// NewAwaitTimeoutHandler builds the River await_timeout business handler injected into internal/jobs.
// It treats primary PostgreSQL's immutable TimeoutAt as authoritative, snoozes River lookahead early
// wakeups, inspects dynamic events fail-closed before queuing Redis controls so Stop and user input
// are never blocked by an events database outage, and delivers AwaitTimeout (or EventReady when an
// event has already occurred) through turncontrol.SystemDelivery.
func NewAwaitTimeoutHandler(
	pool db.TenantTransactor,
	st *store.Store,
	events *eventbus.AgentEventBus,
	delivery turncontrol.SystemDelivery,
	enqueue domain.WakeupHandler,
	now func() time.Time,
	workerClock ...func() time.Time,
) domain.AwaitTimeoutHandler {
	if st == nil {
		st = store.New()
	}
	workerNow := time.Now
	if len(workerClock) > 0 && workerClock[0] != nil {
		workerNow = workerClock[0]
	}
	return func(ctx context.Context, req domain.AwaitTimeoutRequest) error {
		return handleAwaitTimeout(ctx, pool, st, events, delivery, enqueue, now, workerNow, req)
	}
}

func handleAwaitTimeout(
	ctx context.Context,
	pool db.TenantTransactor,
	st *store.Store,
	events *eventbus.AgentEventBus,
	delivery turncontrol.SystemDelivery,
	enqueue domain.WakeupHandler,
	now, workerNow func() time.Time,
	req domain.AwaitTimeoutRequest,
) error {
	if pool == nil || delivery == nil || enqueue == nil {
		return errors.New("runner: await timeout handler is not configured")
	}
	if err := req.Validate(); err != nil {
		return kerneljobs.Cancel(err)
	}
	budgetEnd := time.Now().Add(deferredTimeoutRetryDelay)
	budgetCtx, cancel := context.WithDeadline(ctx, budgetEnd)
	defer cancel()
	wake := enqueue
	for readCtx := ctx; ; readCtx = budgetCtx {
		call, turnOpen, canWake, currentNow, err := loadPendingAwaitForTimeout(readCtx, pool, st, req, now)
		if err = awaitRecheckError(ctx, readCtx, err); err != nil || call.InstanceID == "" {
			return err
		}
		targetAt := call.TimeoutAt.UTC()
		if turnOpen {
			// A sibling tool may still be running. Keep checking until the turn parks.
			targetAt = currentNow.Add(awaitRetryDelay(currentNow, targetAt))
		} else if !currentNow.Before(targetAt) {
			return deliverAwaitTimeoutOrEvent(ctx, pool, st, events, delivery, req, call)
		}
		remaining := targetAt.Sub(currentNow)
		if canWake {
			started := time.Now()
			key := store.TurnKey{TenantID: req.TenantID, SessionID: req.SessionID}
			err = turncontrol.Wake(budgetCtx, wake, key, domain.WakeupReasonHandoff)
			if err = awaitRecheckError(ctx, budgetCtx, err); err != nil {
				return err
			}
			remaining = max(time.Millisecond, remaining-time.Since(started))
		}
		if delay := awaitSnoozeDelay(targetAt, workerNow); delay > 0 {
			return kerneljobs.Snooze(delay)
		}
		if err := waitForPrimaryClock(ctx, remaining, budgetEnd); err != nil {
			return err
		}
		// Wake detaches cancellation for admitted work. A recheck can stop with the caller.
		wake = func(_ context.Context, req domain.WakeupRequest) error { return enqueue(budgetCtx, req) }
	}
}

func awaitRecheckError(ctx, readCtx context.Context, err error) error {
	if err == nil || kerneljobs.IsCancel(err) || kerneljobs.IsSnooze(err) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(readCtx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
		return kerneljobs.Snooze(0)
	}
	return err
}

// Snooze(0) would persist the fast worker's wall time, past the primary deadline.
// Wait outside the transaction, then reload the exact instance before delivery.
func waitForPrimaryClock(ctx context.Context, remaining time.Duration, budgetEnd time.Time) error {
	delay := max(time.Millisecond, remaining)
	if remaining <= 0 || delay > time.Until(budgetEnd) {
		return kerneljobs.Snooze(0)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

// River adds the delay to its worker clock after the handler returns.
func awaitSnoozeDelay(targetAt time.Time, workerNow func() time.Time) time.Duration {
	return targetAt.Sub(workerNow().UTC())
}

func loadPendingAwaitForTimeout(
	ctx context.Context,
	pool db.TenantTransactor,
	st *store.Store,
	req domain.AwaitTimeoutRequest,
	clock func() time.Time,
) (domain.PendingToolCall, bool, bool, time.Time, error) {
	var state domain.AgentState
	var turnOpen bool
	var now time.Time
	err := pool.WithinTenantRead(ctx, req.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, readErr := st.GetSession(rCtx, r, req.TenantID, req.SessionID)
		if readErr != nil {
			return readErr
		}
		state, readErr = turncontrol.StateAtHead(rCtx, st, r, sess)
		if readErr != nil {
			return readErr
		}
		turnOpen = sess.TurnOpen
		now, readErr = awaitClock(rCtx, st, r, clock)
		return readErr
	})
	if err != nil {
		if turncontrol.MissingSession(err) {
			err = nil
		}
		return domain.PendingToolCall{}, false, false, time.Time{}, err
	}
	for _, call := range state.PendingCalls {
		if call.InstanceID == req.InstanceID && hasAwaitDeadline(call) && call.TimeoutAt.Equal(req.TimeoutAt) {
			return call, turnOpen, turnOpen && isParkableAwaitState(state), now, nil
		}
	}
	return domain.PendingToolCall{}, false, false, time.Time{}, nil
}

func deliverAwaitTimeoutOrEvent(
	ctx context.Context,
	pool db.TenantTransactor,
	st *store.Store,
	events *eventbus.AgentEventBus,
	delivery turncontrol.SystemDelivery,
	req domain.AwaitTimeoutRequest,
	call domain.PendingToolCall,
) error {
	key := store.TurnKey{TenantID: req.TenantID, SessionID: req.SessionID}
	meta, metaErr := domain.ExtractAwaitMeta(call)
	if metaErr != nil {
		return metaErr
	}
	isDynamic := len(meta.EventIDs) > 0
	if isDynamic {
		ev, occurred, err := inspectDynamicAwaitForTimeout(ctx, pool, st, events, req, call, meta.EventIDs)
		if err != nil {
			return err
		}
		if occurred {
			return delivery.DeliverEventReady(ctx, key, turncontrol.EventReadyControl{
				InstanceID:         call.InstanceID,
				EventID:            ev.EventID,
				CompletionSourceID: ev.CompletionSourceID,
			})
		}
	}
	return delivery.DeliverAwaitTimeout(ctx, key, turncontrol.AwaitTimeoutControl{
		InstanceID: call.InstanceID,
		Dynamic:    isDynamic,
	})
}

func inspectDynamicAwaitForTimeout(
	ctx context.Context,
	pool db.TenantTransactor,
	st *store.Store,
	events *eventbus.AgentEventBus,
	req domain.AwaitTimeoutRequest,
	call domain.PendingToolCall,
	eventIDs []string,
) (domain.DynamicEvent, bool, error) {
	if !events.DynamicEnabled() {
		return domain.DynamicEvent{}, false, eventbus.ErrDynamicEventsDisabled
	}
	marks, err := eventbus.ReadCompletionWatermarks(ctx, pool, st, req.TenantID, eventIDs, nil)
	if err != nil {
		return domain.DynamicEvent{}, false, err
	}
	evCtx, cancel := context.WithTimeout(ctx, DefaultAwaitScannerOpTimeout)
	res, inspErr := events.InspectForTimeout(evCtx, eventbus.InspectForTimeoutRequest{
		Wait: domain.EventWaitKey{
			TenantID:   req.TenantID,
			SessionID:  req.SessionID,
			InstanceID: call.InstanceID,
		},
		EventIDs:            eventIDs,
		AllowPartial:        true,
		DeferredCompletions: marks.Deferred(),
		CompletionMinSeq:    marks.MinSeq,
		RequireListeners:    true,
	})
	cancel()
	if inspErr != nil {
		// Fail-closed in River without inserting a stuck Redis control so
		// StopTurn and new user messages on the same session remain unblocked.
		return domain.DynamicEvent{}, false, inspErr
	}
	if res.Occurred && res.Event != nil {
		return *res.Event, true, nil
	}
	if !res.Unconfirmed && marks.Ready() {
		return domain.DynamicEvent{}, false, nil
	}
	if !marks.Ready() {
		if recErr := eventbus.ReconcileCompletionWatermarks(ctx, pool, st, req.TenantID, marks); recErr != nil && !errors.Is(recErr, store.ErrProjectionBehind) {
			return domain.DynamicEvent{}, false, recErr
		}
	}
	return domain.DynamicEvent{}, false, store.ErrProjectionBehind
}

// NewAwaitTimeoutScanner constructs the primary-PG overdue await fallback scanner.
func NewAwaitTimeoutScanner(
	sysReader db.SystemReadRunner,
	tenantTx db.TenantTransactor,
	st *store.Store,
	scheduler AwaitTimeoutScheduler,
	wakeTx func(context.Context, db.WriteTx, domain.WakeupRequest) (kerneljobs.InsertResult, error),
	cfg AwaitTimeoutScannerConfig,
) *AwaitTimeoutScanner {
	if st == nil {
		st = store.New()
	}
	s := &AwaitTimeoutScanner{
		sysReader: sysReader,
		tenantTx:  tenantTx,
		store:     st,
		scheduler: scheduler,
		wakeTx:    wakeTx,
		cfg:       normalizeScannerConfig(cfg),
	}
	s.pass = sweep.New(sysReader, s.scanPage)
	return s
}

// Start launches the background overdue-await fallback scan loop bound to ctx.
func (s *AwaitTimeoutScanner) Start(ctx context.Context) error {
	if !s.configured() {
		return errScannerNotConfigured
	}
	return s.loops.Start(ctx, sweep.Every(s.cfg.Interval, s.cfg.Logger, s.Sweep))
}

func (s *AwaitTimeoutScanner) Stop(ctx context.Context) error {
	if s == nil {
		return nil
	}
	return s.loops.Stop(ctx)
}

func (s *AwaitTimeoutScanner) Sweep(ctx context.Context) (AwaitTimeoutSweepReport, error) {
	if !s.configured() {
		return AwaitTimeoutSweepReport{}, errScannerNotConfigured
	}
	var report AwaitTimeoutSweepReport
	cfg := s.cfg
	stats, err := s.pass.Run(ctx, cfg.Now, cfg.MaxPagesPerTick, cfg.SweepBudget, cfg.OpTimeout,
		func(c context.Context, cutoff time.Time, page []store.OverdueAwaitSession, firstPage bool) *store.AwaitTimeoutCursor {
			var last *store.AwaitTimeoutCursor
			for _, session := range page {
				if c.Err() != nil {
					break
				}
				s.reconcileSession(c, session, cutoff, &report)
				if !sweep.CanAdvance(c, firstPage && last == nil) {
					break
				}
				last = &store.AwaitTimeoutCursor{TenantID: session.TenantID, SessionID: session.SessionID, NextAwaitTimeoutAt: session.NextAwaitTimeoutAt}
			}
			return last
		})
	report.Report = stats
	return report, err
}

func (s *AwaitTimeoutScanner) configured() bool {
	return s != nil && s.sysReader != nil && s.tenantTx != nil && s.store != nil && s.scheduler != nil && s.wakeTx != nil
}

func (s *AwaitTimeoutScanner) scanPage(ctx context.Context, r db.GlobalReader, cutoff time.Time, after *store.AwaitTimeoutCursor) ([]store.OverdueAwaitSession, *store.AwaitTimeoutCursor, error) {
	return s.store.ScanOverdueAwaitSessions(ctx, r, store.ScanOverdueAwaitSessionsParams{Cutoff: cutoff.Add(-s.cfg.GracePeriod), After: after, Limit: s.cfg.BatchSize})
}

func (r *AwaitTimeoutSweepReport) countJob(result kerneljobs.InsertResult, err error) error {
	if result.Deduplicated {
		r.Deduplicated++
	} else if err == nil {
		r.Reenqueued++
	}
	return err
}

func (s *AwaitTimeoutScanner) reconcileSession(
	ctx context.Context,
	candidate store.OverdueAwaitSession,
	now time.Time,
	report *AwaitTimeoutSweepReport,
) {
	opCtx, cancel := context.WithTimeout(ctx, s.cfg.OpTimeout)
	defer cancel()

	var delta AwaitTimeoutSweepReport
	err := s.tenantTx.WithinTenantTx(opCtx, candidate.TenantID, nil, func(c context.Context, tx db.Tx) error {
		delta = AwaitTimeoutSweepReport{}
		sess, current, err := s.store.LockAwaitCandidate(c, tx, candidate)
		if err != nil || !current {
			return err
		}
		state, err := turncontrol.StateAtHeadLocked(c, s.store, tx, sess)
		if err != nil || !isParkableAwaitState(state) {
			return err
		}
		for _, call := range state.PendingCalls {
			if !hasAwaitDeadline(call) {
				continue
			}
			if sess.TurnOpen {
				// Recover the existing Redis work before it expires. Only the owner can park or settle it.
				return delta.countJob(s.wakeTx(c, tx, domain.WakeupRequest{TenantID: sess.TenantID, SessionID: sess.ID, Reason: domain.WakeupReasonHandoff}))
			}
			if call.TimeoutAt.After(now) {
				continue
			}
			if err := delta.countJob(s.scheduler.EnqueueTx(c, tx, timeoutRequest(sess.TenantID, sess.ID, call))); err != nil {
				return err
			}
		}
		return nil
	})
	switch {
	case err == nil && delta.Reenqueued+delta.Deduplicated > 0:
		report.Reenqueued += delta.Reenqueued
		report.Deduplicated += delta.Deduplicated
	case err == nil, turncontrol.MissingSession(err):
		report.Skipped++
	default:
		report.Errors++
		s.cfg.Logger.WarnContext(opCtx, "failed to recover pending waits",
			slog.String("tenant_id", candidate.TenantID.String()),
			slog.String("session_id", candidate.SessionID.String()),
			slog.Any("error", err),
		)
	}
}

func normalizeScannerConfig(cfg AwaitTimeoutScannerConfig) AwaitTimeoutScannerConfig {
	cfg.Interval = positiveOr(cfg.Interval, DefaultAwaitScannerInterval)
	cfg.BatchSize = positiveOr(cfg.BatchSize, DefaultAwaitScannerBatchSize)
	cfg.MaxPagesPerTick = positiveOr(cfg.MaxPagesPerTick, DefaultAwaitScannerMaxPages)
	cfg.OpTimeout = positiveOr(cfg.OpTimeout, DefaultAwaitScannerOpTimeout)
	cfg.SweepBudget = positiveOr(cfg.SweepBudget, DefaultAwaitScannerSweepBudget)
	if cfg.GracePeriod == 0 {
		cfg.GracePeriod = DefaultAwaitScannerGrace
	}
	cfg.GracePeriod = max(0, cfg.GracePeriod)
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return cfg
}
