package agentsession

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	roleAdminRW                 = "role_admin_rw"
	minWakeupRescueStuckAfter   = time.Minute
	wakeupRescueTimeoutMultiple = 3
	maxWakeupSoftDrainBudget    = 3 * time.Second
	maxWakeupCancelDrainBudget  = 2 * time.Second
	maxFinalRelayDrainBudget    = 3 * time.Second
	wakeupPhaseBudgetDivisor    = 3
)

type wakeupDrainHooks struct {
	stopLoops      func(context.Context) error
	flushRelay     func(context.Context) error
	drainTimeout   time.Duration
	handoffTimeout time.Duration
	beginDrain     func(context.Context)
	activeTurns    func() int
	handedOff      func() bool
	stopClient     func(context.Context) error
	stopAndCancel  func(context.Context) error
	drainTurns     func(context.Context) error
	stopTurns      func(context.Context) error
	logger         *slog.Logger
	metrics        *metrics.Recorder
}

// StartTurns prepares the runner before the isolated River worker accepts jobs.
func (m *Module) StartTurns(ctx context.Context) error {
	if m == nil || m.runner == nil {
		return errors.New("agentsession: no turn worker configured")
	}
	if err := m.runner.Start(ctx); err != nil {
		return err
	}
	if m.clientSvc != nil {
		m.clientSvc.StartProviderCache(ctx)
	}
	return nil
}

// StopTurns cancels and joins all handed-off executions before pools close.
func (m *Module) StopTurns(ctx context.Context) error {
	if m == nil {
		return nil
	}
	var err error
	if m.runner != nil {
		err = m.runner.Stop(ctx)
	}
	return m.finishTurnDrain(err)
}

// Close must not start another wait after either shutdown path timed out.
func (m *Module) finishTurnDrain(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		m.drainTimedOut.Store(true)
	}
	m.clientSvc.StopProviderCache()
	return err
}

// WakeupConfig returns the normalized settings for the isolated wakeup queue.
func (m *Module) WakeupConfig() WakeupConfig {
	if m == nil {
		return DefaultWakeupConfig()
	}
	return m.wakeupConfig
}

// RiverMigrateOptions targets the isolated wakeup schema and strips admin write roles
// (role_admin_rw) so the admin mutation pool cannot enqueue or mutate AgentCore wakeup jobs.
func (cfg WakeupConfig) RiverMigrateOptions(opts kerneljobs.MigrateOptions) kerneljobs.MigrateOptions {
	opts.Schema = normalizeWakeupConfig(cfg).WakeupRiverSchema
	opts.WorkerRoles = filterOutRole(opts.WorkerRoles, roleAdminRW)
	opts.EnqueuerRoles = filterOutRole(opts.EnqueuerRoles, roleAdminRW)
	opts.ReadOnlyRoles = filterOutRole(opts.ReadOnlyRoles, roleAdminRW)
	return opts
}

// WorkerSlots includes the two independent maintenance slots whenever the events pool is live.
func (cfg WakeupConfig) WorkerSlots(eventsEnabled bool) int {
	if eventsEnabled {
		return cfg.WakeupWorkers + eventbus.MaintenanceWorkers
	}
	return cfg.WakeupWorkers
}

// WakeupWorkerConfig returns a River WorkerConfig targeting the isolated WakeupRiverSchema
// with leader election enabled for maintenance/rescue, the platform scheduler disabled,
// FetchOnlyKnownKinds enabled, tight wakeup job/rescue timeouts, full observability handles,
// and queue overrides scoped strictly to public.WakeupQueueName.
func (m *Module) WakeupWorkerConfig(base kerneljobs.WorkerConfig) kerneljobs.WorkerConfig {
	out := applyIsolatedWakeupWorkerConfig(base, m.WakeupConfig())
	if m != nil {
		if out.Logger == nil {
			out.Logger = m.logger
		}
		if out.MeterProvider == nil {
			out.MeterProvider = m.meterProvider
		}
		if out.TracerProvider == nil {
			out.TracerProvider = m.tracerProvider
		}
	}
	return out
}

// BuildWakeupRegistry constructs the isolated session wakeup, await_timeout, and completion_relay
// registry with observability handles attached.
func (m *Module) BuildWakeupRegistry() *kerneljobs.Registry {
	reg := kerneljobs.NewRegistry()
	if m == nil {
		return reg
	}
	if m.logger != nil {
		reg.SetLogger(m.logger)
	}
	if m.meterProvider != nil {
		reg.SetMeterProvider(m.meterProvider)
	}
	var wake domain.WakeupHandler
	if m.runner != nil {
		wake = m.runner.Wake
	}
	agentjobs.RegisterWakeupWorkers(reg, agentjobs.WakeupWorkerOptions{
		Workers: m.wakeupConfig.WakeupWorkers,
		Timeout: m.wakeupConfig.WakeupTimeout,
		Handler: wake,
		Logger:  m.logger,
	})
	registerExecutionWaitWorker(m, reg, wake)
	m.registerRelayAndTimerWorkers(reg)
	if m.deliveryWorker != nil {
		m.deliveryWorker.RegisterPeriodic(reg)
	}
	if m.scheduleWorker != nil {
		m.scheduleWorker.Register(reg)
	}
	return reg
}

func (m *Module) registerRelayAndTimerWorkers(reg *kerneljobs.Registry) {
	var (
		timeoutHandler           domain.AwaitTimeoutHandler
		completionRelayHandler   domain.CompletionRelayHandler
		dynamicEventRelayHandler domain.DynamicEventRelayHandler
		subagentRelayHandler     domain.SubagentNotificationRelayHandler
	)
	if m.runner != nil {
		timeoutHandler = m.timeoutHandler
		completionRelayHandler = m.completionRelayHandler
		dynamicEventRelayHandler = m.dynamicEventRelayHandler
		subagentRelayHandler = m.subagentRelayHandler
	}
	agentjobs.RegisterAwaitTimeoutWorkers(reg, agentjobs.AwaitTimeoutWorkerOptions{
		Workers: m.wakeupConfig.WakeupWorkers,
		Timeout: m.wakeupConfig.WakeupTimeout,
		Handler: timeoutHandler,
	})
	agentjobs.RegisterCompletionRelayWorkers(reg, agentjobs.CompletionRelayWorkerOptions{
		Workers: m.wakeupConfig.WakeupWorkers,
		Timeout: m.wakeupConfig.WakeupTimeout,
		Handler: completionRelayHandler,
		Logger:  m.logger,
	})
	agentjobs.RegisterDynamicEventRelayWorkers(reg, agentjobs.DynamicEventRelayWorkerOptions{
		Workers: m.wakeupConfig.WakeupWorkers,
		Timeout: m.wakeupConfig.WakeupTimeout,
		Handler: dynamicEventRelayHandler,
		Logger:  m.logger,
	})
	agentjobs.RegisterSubagentNotificationRelayWorkers(reg, agentjobs.SubagentNotificationRelayWorkerOptions{
		Workers: m.wakeupConfig.WakeupWorkers,
		Timeout: m.wakeupConfig.WakeupTimeout,
		Handler: subagentRelayHandler,
		Logger:  m.logger,
	})
}

// StartWakeupWorker starts the isolated AgentCore River wakeup client and turn runner
// on the module's pool. Recovery sweeps run in the separate WatchdogModule. Shutdown
// drains the River client and active turns within a single shared DrainTimeout budget.
func (m *Module) StartWakeupWorker(ctx context.Context, baseCfg kerneljobs.WorkerConfig) (*kerneljobs.DrainStop, error) {
	stopFn, drainTimeout, logger, err := m.startWakeupWorkerLifecycle(ctx, baseCfg)
	if err != nil {
		return nil, err
	}
	m.wakeupDrain = kerneljobs.NewDrainStopWithTimeout(stopFn, drainTimeout, logger)
	return m.wakeupDrain, nil
}

// StartWakeupWorkerRunner starts the isolated AgentCore River wakeup client and turn runner
// and returns a synchronous stop function suitable for sequential composite draining.
func (m *Module) StartWakeupWorkerRunner(ctx context.Context, baseCfg kerneljobs.WorkerConfig) (func(context.Context) error, error) {
	stopFn, _, _, err := m.startWakeupWorkerLifecycle(ctx, baseCfg)
	if err != nil {
		return nil, err
	}
	// The assembly owns the drain result. Close may join it or initiate it on
	// startup failure, but must not run the final relay a second time.
	var once sync.Once
	var stopErr error
	m.stopWakeupRunner = func(stopCtx context.Context) error {
		once.Do(func() { stopErr = stopFn(stopCtx) })
		return stopErr
	}
	return m.stopWakeupRunner, nil
}

func (m *Module) startWakeupWorkerLifecycle(
	ctx context.Context,
	baseCfg kerneljobs.WorkerConfig,
) (func(context.Context) error, time.Duration, *slog.Logger, error) {
	if m == nil || m.runner == nil {
		return nil, 0, nil, errors.New("agentsession: wakeup worker requires a configured worker module with Redis and wakeup enqueuer")
	}
	if m.pool == nil {
		return nil, 0, nil, errors.New("agentsession: wakeup worker requires a non-nil database pool")
	}
	if err := m.wakeupConfig.Validate(); err != nil {
		return nil, 0, nil, err
	}

	workerCfg := m.WakeupWorkerConfig(baseCfg)
	if err := workerCfg.Validate(); err != nil {
		return nil, 0, nil, fmt.Errorf("agentsession: validate wakeup worker config: %w", err)
	}
	if m.wakeupConfig.TurnHandoffTimeout > workerCfg.DrainTimeout {
		return nil, 0, nil, fmt.Errorf(
			"agentsession: turn_handoff_timeout (%s) must be <= drain_timeout (%s)",
			m.wakeupConfig.TurnHandoffTimeout,
			workerCfg.DrainTimeout,
		)
	}
	client, err := kerneljobs.NewWorkerClient(m.pool, m.BuildWakeupRegistry(), workerCfg)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("agentsession: create wakeup worker client: %w", err)
	}

	if err := m.startWakeupServices(ctx, client, workerCfg.DrainTimeout); err != nil {
		return nil, 0, nil, err
	}

	hooks := wakeupDrainHooks{
		stopLoops:      m.stopBackgroundLoops,
		drainTimeout:   workerCfg.DrainTimeout,
		handoffTimeout: m.wakeupConfig.TurnHandoffTimeout,
		beginDrain:     m.runner.BeginDrain,
		activeTurns:    m.runner.ActiveTurns,
		handedOff:      m.runner.HandedOff,
		stopClient:     client.Stop,
		stopAndCancel:  client.StopAndCancel,
		drainTurns:     m.runner.Drain,
		stopTurns:      m.runner.Stop,
		logger:         workerCfg.Logger,
		metrics:        m.metrics,
	}
	if m.completionRelay != nil {
		hooks.flushRelay = m.drainCompletionIntentsFinal
	}
	stopFn := func(stopCtx context.Context) error {
		if m.deliveryWorker != nil {
			m.deliveryWorker.BeginDrain()
		}
		return m.finishTurnDrain(drainWakeupLifecycle(stopCtx, hooks))
	}
	return stopFn, workerCfg.DrainTimeout, workerCfg.Logger, nil
}

func (m *Module) startWakeupServices(ctx context.Context, client *kerneljobs.Client, drainTimeout time.Duration) error {
	live := context.WithoutCancel(ctx)
	if err := m.StartTurns(live); err != nil {
		return fmt.Errorf("agentsession: start session turns: %w", err)
	}
	if err := client.Start(live); err != nil {
		rollbackCtx, cancel := context.WithTimeout(live, drainTimeout)
		defer cancel()
		return errors.Join(fmt.Errorf("agentsession: start wakeup worker client: %w", err), m.StopTurns(rollbackCtx))
	}
	if err := m.startBackgroundLoops(live); err != nil {
		rollbackCtx, cancel := context.WithTimeout(live, drainTimeout)
		defer cancel()
		return errors.Join(
			fmt.Errorf("agentsession: start worker background loops: %w", err),
			m.stopBackgroundLoops(rollbackCtx),
			client.StopAndCancel(rollbackCtx),
			m.StopTurns(rollbackCtx),
		)
	}
	return nil
}

func drainWakeupLifecycle(ctx context.Context, h wakeupDrainHooks) error {
	started := time.Now()
	logCtx := context.WithoutCancel(ctx)
	shutdownDeadline := resolveWakeupDrainDeadline(ctx, h.drainTimeout)
	shutdownCtx, cancelShutdown := context.WithDeadline(logCtx, shutdownDeadline)
	defer cancelShutdown()
	deadline := shutdownDeadline
	if remaining := time.Until(deadline); h.flushRelay != nil && remaining > 0 {
		deadline = deadline.Add(-min(maxFinalRelayDrainBudget, remaining/wakeupPhaseBudgetDivisor))
	}
	totalCtx, cancelTotal := context.WithDeadline(shutdownCtx, deadline)
	defer cancelTotal()
	if h.beginDrain != nil {
		h.beginDrain(totalCtx)
	}
	activeAtStart := readActiveTurns(h.activeTurns)

	rem := time.Until(deadline)
	if rem <= 0 || totalCtx.Err() != nil {
		return expireWakeupDrain(ctx, logCtx, started, activeAtStart, h)
	}

	riverErr := stopWakeupClient(totalCtx, deadline, rem, h.stopClient, h.stopAndCancel)

	remAfterRiver := max(time.Duration(0), time.Until(deadline))
	handoffReserve := min(remAfterRiver, resolveHandoffTimeout(h.handoffTimeout))
	softBudget := max(time.Duration(0), remAfterRiver-handoffReserve)
	logAgentWorkerDraining(logCtx, h.logger, activeAtStart, softBudget, handoffReserve)

	remainingAtHandoff, turnErr := drainOrStopTurns(totalCtx, deadline, handoffReserve, h)
	cleanupErr := stopLoopsAndFlushRelay(shutdownCtx, totalCtx, deadline, h)
	err := errors.Join(riverErr, turnErr, cleanupErr)
	if !time.Now().Before(shutdownDeadline) && !errors.Is(err, context.DeadlineExceeded) {
		err = errors.Join(err, context.DeadlineExceeded)
	}
	finishAgentWorkerDrain(logCtx, h.logger, h.metrics, wakeupDrainOutcome(err, h), activeAtStart, remainingAtHandoff, time.Since(started))
	return err
}

func stopLoopsAndFlushRelay(shutdownCtx, totalCtx context.Context, deadline time.Time, h wakeupDrainHooks) error {
	var err error
	if h.stopLoops != nil {
		loopsCtx, cancel := wakeupTurnsContext(totalCtx, deadline)
		err = errors.Join(err, h.stopLoops(loopsCtx))
		cancel()
	}
	if h.flushRelay != nil && shutdownCtx.Err() == nil {
		relayCtx, cancel := context.WithTimeout(shutdownCtx, maxFinalRelayDrainBudget)
		err = errors.Join(err, h.flushRelay(relayCtx))
		cancel()
	}
	return err
}

func wakeupDrainOutcome(err error, h wakeupDrainHooks) metrics.DrainOutcome {
	outcome := metrics.DrainOutcomeDrained
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		outcome = metrics.DrainOutcomeTimeout
	case err != nil:
		outcome = metrics.DrainOutcomeFailed
	case h.handedOff != nil && h.handedOff():
		outcome = metrics.DrainOutcomeHandedOff
	}
	return outcome
}

func drainOrStopTurns(
	totalCtx context.Context,
	deadline time.Time,
	handoffReserve time.Duration,
	h wakeupDrainHooks,
) (int, error) {
	softDeadline := deadline.Add(-handoffReserve)
	if time.Now().Before(softDeadline) && h.drainTurns != nil {
		softCtx, cancelSoft := context.WithDeadline(totalCtx, softDeadline)
		softErr := h.drainTurns(softCtx)
		waitExpired := softCtx.Err() != nil && errors.Is(softErr, softCtx.Err())
		cancelSoft()
		if !waitExpired {
			return 0, softErr
		}
	}

	remainingAtHandoff := readActiveTurns(h.activeTurns)
	turnsCtx, cancelTurns := wakeupTurnsContext(totalCtx, deadline)
	defer cancelTurns()
	return remainingAtHandoff, h.stopTurns(turnsCtx)
}

func expireWakeupDrain(
	ctx context.Context,
	logCtx context.Context,
	started time.Time,
	activeAtStart int,
	h wakeupDrainHooks,
) error {
	logAgentWorkerDraining(logCtx, h.logger, activeAtStart, 0, 0)
	err := forceCancelExpiredWakeup(ctx, h)
	finishAgentWorkerDrain(logCtx, h.logger, h.metrics, metrics.DrainOutcomeTimeout, activeAtStart, activeAtStart, time.Since(started))
	return err
}

func stopWakeupClient(
	totalCtx context.Context,
	deadline time.Time,
	rem time.Duration,
	stopClient func(context.Context) error,
	stopAndCancel func(context.Context) error,
) error {
	softCtx, cancelSoft := context.WithTimeout(totalCtx, boundedWakeupPhaseBudget(rem, maxWakeupSoftDrainBudget))
	drainErr := stopClient(softCtx)
	cancelSoft()
	if drainErr != nil {
		forceCtx, cancelForce := wakeupForceCancelContext(totalCtx, deadline)
		drainErr = errors.Join(drainErr, stopAndCancel(forceCtx))
		cancelForce()
	}
	return drainErr
}

func readActiveTurns(fn func() int) int {
	if fn == nil {
		return 0
	}
	return fn()
}

func resolveHandoffTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return defaultTurnHandoffTimeout
	}
	return d
}

func logAgentWorkerDraining(ctx context.Context, logger *slog.Logger, activeTurns int, softBudget, handoffBudget time.Duration) {
	if logger == nil {
		return
	}
	logger.InfoContext(ctx, "agent_worker_draining",
		slog.Int("active_turns", activeTurns),
		slog.Int64("soft_drain_budget_ms", softBudget.Milliseconds()),
		slog.Int64("handoff_budget_ms", handoffBudget.Milliseconds()),
	)
}

func finishAgentWorkerDrain(
	ctx context.Context,
	logger *slog.Logger,
	rec *metrics.Recorder,
	outcome metrics.DrainOutcome,
	activeAtStart int,
	remainingAtHandoff int,
	dur time.Duration,
) {
	rec.RecordDrain(ctx, outcome, dur)
	if logger == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("outcome", string(outcome)),
		slog.Int("active_turns_at_start", activeAtStart),
		slog.Int("remaining_turns_at_handoff", remainingAtHandoff),
		slog.Int64("duration_ms", dur.Milliseconds()),
	}
	if outcome == metrics.DrainOutcomeTimeout || outcome == metrics.DrainOutcomeFailed {
		logger.LogAttrs(ctx, slog.LevelWarn, "agent_worker_drained", attrs...)
		return
	}
	logger.LogAttrs(ctx, slog.LevelInfo, "agent_worker_drained", attrs...)
}

func (m *Module) drainCompletionIntentsFinal(ctx context.Context) error {
	if m == nil || m.completionRelay == nil {
		return nil
	}
	_, err := m.completionRelay.DrainPending(ctx)
	return err
}

func (m *Module) startBackgroundLoops(ctx context.Context) error {
	if m.completionRelay != nil {
		if err := m.completionRelay.Start(ctx); err != nil {
			return fmt.Errorf("start completion lifecycle relay: %w", err)
		}
	}
	if m.dynamicEventRelay != nil {
		if err := m.dynamicEventRelay.Start(ctx); err != nil {
			return fmt.Errorf("start dynamic event relay: %w", err)
		}
	}
	if m.subagentRelay != nil {
		if err := m.subagentRelay.Start(ctx); err != nil {
			return fmt.Errorf("start subagent notification relay: %w", err)
		}
	}
	if m.timeoutScanner != nil {
		if err := m.timeoutScanner.Start(ctx); err != nil {
			return fmt.Errorf("start await timeout fallback scanner: %w", err)
		}
	}
	return nil
}

func (m *Module) stopBackgroundLoops(ctx context.Context) error {
	if m == nil {
		return nil
	}
	var (
		mu   sync.Mutex
		errs []error
		wg   sync.WaitGroup
	)
	stopOne := func(fn func(context.Context) error) {
		wg.Go(func() {
			if err := fn(ctx); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	if m.timeoutScanner != nil {
		stopOne(m.timeoutScanner.Stop)
	}
	if m.completionRelay != nil {
		stopOne(m.completionRelay.Stop)
	}
	if m.dynamicEventRelay != nil {
		stopOne(m.dynamicEventRelay.Stop)
	}
	if m.subagentRelay != nil {
		stopOne(m.subagentRelay.Stop)
	}
	wg.Wait()
	return errors.Join(errs...)
}

func forceCancelExpiredWakeup(ctx context.Context, h wakeupDrainHooks) error {
	expired, cancel := context.WithDeadline(context.WithoutCancel(ctx), time.Unix(0, 0))
	defer cancel()
	err := context.DeadlineExceeded
	for _, stop := range []func(context.Context) error{h.stopAndCancel, h.stopTurns, h.stopLoops} {
		if stop != nil {
			err = errors.Join(err, stop(expired))
		}
	}
	return err
}

func wakeupForceCancelContext(totalCtx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if totalCtx.Err() == nil {
		if forceRem := time.Until(deadline); forceRem > 0 {
			return context.WithTimeout(totalCtx, boundedWakeupPhaseBudget(forceRem, maxWakeupCancelDrainBudget))
		}
	}
	return context.WithDeadline(totalCtx, time.Unix(0, 0))
}

func wakeupTurnsContext(totalCtx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if totalCtx.Err() == nil && time.Until(deadline) <= 0 {
		return context.WithDeadline(totalCtx, time.Unix(0, 0))
	}
	return totalCtx, func() {}
}

func resolveWakeupDrainDeadline(ctx context.Context, drainTimeout time.Duration) time.Time {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return time.Unix(0, 0)
	}
	if drainTimeout <= 0 {
		drainTimeout = kerneljobs.DefaultWorkerConfig().DrainTimeout
	}
	deadline := time.Now().Add(drainTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		return dl
	}
	return deadline
}

func boundedWakeupPhaseBudget(remaining, maxBudget time.Duration) time.Duration {
	budget := min(remaining/wakeupPhaseBudgetDivisor, maxBudget)
	if budget <= 0 {
		return remaining
	}
	return budget
}

func filterOutRole(roles []string, excluded string) []string {
	if len(roles) == 0 {
		return nil
	}
	out := make([]string, 0, len(roles))
	for _, role := range roles {
		if strings.TrimSpace(role) == excluded {
			continue
		}
		out = append(out, role)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func fillWorkerConfigDefaults(base kerneljobs.WorkerConfig) kerneljobs.WorkerConfig {
	def := kerneljobs.DefaultWorkerConfig()
	out := base
	if out.FetchPollInterval <= 0 {
		out.FetchPollInterval = def.FetchPollInterval
	}
	if out.FetchCooldown <= 0 {
		out.FetchCooldown = def.FetchCooldown
	}
	if out.JobTimeout <= 0 {
		out.JobTimeout = def.JobTimeout
	}
	if out.RescueStuckJobsAfter <= 0 {
		out.RescueStuckJobsAfter = def.RescueStuckJobsAfter
	}
	if out.DefaultQueueWorkers < 1 {
		out.DefaultQueueWorkers = def.DefaultQueueWorkers
	}
	if out.DrainTimeout <= 0 {
		out.DrainTimeout = def.DrainTimeout
	}
	return out
}
