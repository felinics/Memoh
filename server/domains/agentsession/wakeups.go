package agentsession

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	roleAdminRW                  = "role_admin_rw"
	minWakeupRescueStuckAfter    = time.Minute
	maxWakeupSoftDrainBudget     = 3 * time.Second
	maxWakeupCancelDrainBudget   = 2 * time.Second
	wakeupRescueTimeoutMultiple  = 3
	wakeupSoftDrainBudgetDivisor = 3
)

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
	if m.clientSvc != nil {
		m.clientSvc.StopProviderCache()
	}
	if m.runner == nil {
		return nil
	}
	return m.runner.Stop(ctx)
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

// WakeupWorkerConfig returns a River WorkerConfig targeting the isolated WakeupRiverSchema
// with periodic scheduling disabled, FetchOnlyKnownKinds enabled, tight wakeup job/rescue
// timeouts, full observability handles, and queue overrides scoped strictly to public.WakeupQueueName.
func (m *Module) WakeupWorkerConfig(base kerneljobs.WorkerConfig) kerneljobs.WorkerConfig {
	cfg := m.WakeupConfig()
	out := fillWorkerConfigDefaults(base)
	out.Schema = cfg.WakeupRiverSchema
	out.PeriodicSchema = ""
	out.PeriodicSchedulerDisabled = true
	out.FetchOnlyKnownKinds = true
	out.JobTimeout = cfg.WakeupTimeout
	out.RescueStuckJobsAfter = max(cfg.WakeupTimeout*wakeupRescueTimeoutMultiple, minWakeupRescueStuckAfter)
	if out.RescueStuckJobsAfter <= out.JobTimeout {
		out.RescueStuckJobsAfter = out.JobTimeout + minWakeupRescueStuckAfter
	}
	out.QueueWorkers = map[string]int{
		public.WakeupQueueName: cfg.WakeupWorkers,
	}
	if polling, ok := base.QueuePolling[public.WakeupQueueName]; ok {
		out.QueuePolling = map[string]kerneljobs.QueuePollingConfig{
			public.WakeupQueueName: polling,
		}
	} else {
		out.QueuePolling = nil
	}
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

// BuildWakeupRegistry constructs the isolated session wakeup registry with observability handles attached.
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
	return reg
}

// StartWakeupWorker starts the isolated AgentCore River wakeup client and turn runner on the module's pool.
// Shutdown drains the River client and active turns within a single shared DrainTimeout budget.
func (m *Module) StartWakeupWorker(ctx context.Context, baseCfg kerneljobs.WorkerConfig) (*kerneljobs.DrainStop, error) {
	if m == nil || m.runner == nil {
		return nil, errors.New("agentsession: wakeup worker requires a configured worker module with Redis and wakeup enqueuer")
	}
	if m.pool == nil {
		return nil, errors.New("agentsession: wakeup worker requires a non-nil database pool")
	}
	if err := m.wakeupConfig.Validate(); err != nil {
		return nil, err
	}

	reg := m.BuildWakeupRegistry()
	workerCfg := m.WakeupWorkerConfig(baseCfg)
	if err := workerCfg.Validate(); err != nil {
		return nil, fmt.Errorf("agentsession: validate wakeup worker config: %w", err)
	}
	client, err := kerneljobs.NewWorkerClient(m.pool, reg, workerCfg)
	if err != nil {
		return nil, fmt.Errorf("agentsession: create wakeup worker client: %w", err)
	}

	live := context.WithoutCancel(ctx)
	if err := m.StartTurns(live); err != nil {
		return nil, fmt.Errorf("agentsession: start session turns: %w", err)
	}
	if err := client.Start(live); err != nil {
		rollbackCtx, cancel := context.WithTimeout(live, workerCfg.DrainTimeout)
		defer cancel()
		return nil, errors.Join(fmt.Errorf("agentsession: start wakeup worker client: %w", err), m.StopTurns(rollbackCtx))
	}

	drainTimeout := workerCfg.DrainTimeout
	return kerneljobs.NewDrainStopWithTimeout(func(stopCtx context.Context) error {
		return drainWakeupWorker(stopCtx, drainTimeout, client, m.StopTurns)
	}, drainTimeout, workerCfg.Logger), nil
}

func drainWakeupWorker(
	ctx context.Context,
	drainTimeout time.Duration,
	client *kerneljobs.Client,
	stopTurns func(context.Context) error,
) error {
	return drainWakeupLifecycle(ctx, drainTimeout, client.Stop, client.StopAndCancel, stopTurns)
}

func drainWakeupLifecycle(
	ctx context.Context,
	drainTimeout time.Duration,
	stopClient func(context.Context) error,
	stopAndCancelClient func(context.Context) error,
	stopTurns func(context.Context) error,
) error {
	deadline, ok := resolveWakeupDrainDeadline(ctx, drainTimeout)
	if !ok {
		return forceCancelExpiredWakeup(ctx, stopAndCancelClient, stopTurns)
	}
	totalCtx, cancelTotal := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancelTotal()

	rem := time.Until(deadline)
	if rem <= 0 || totalCtx.Err() != nil {
		return forceCancelExpiredWakeup(ctx, stopAndCancelClient, stopTurns)
	}
	softCtx, cancelSoft := context.WithTimeout(totalCtx, boundedWakeupPhaseBudget(rem, maxWakeupSoftDrainBudget))
	drainErr := stopClient(softCtx)
	cancelSoft()

	if drainErr != nil {
		forceCtx, cancelForce := wakeupForceCancelContext(totalCtx, deadline)
		drainErr = errors.Join(drainErr, stopAndCancelClient(forceCtx))
		cancelForce()
	}

	// No new wakeup handoffs can start after client shutdown; stop turns with the remaining shared budget.
	turnsCtx, cancelTurns := wakeupTurnsContext(totalCtx, deadline)
	defer cancelTurns()
	return errors.Join(drainErr, stopTurns(turnsCtx))
}

func forceCancelExpiredWakeup(
	ctx context.Context,
	stopAndCancelClient func(context.Context) error,
	stopTurns func(context.Context) error,
) error {
	expiredCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), time.Unix(0, 0))
	defer cancel()
	return errors.Join(
		context.DeadlineExceeded,
		stopAndCancelClient(expiredCtx),
		stopTurns(expiredCtx),
	)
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

func resolveWakeupDrainDeadline(ctx context.Context, drainTimeout time.Duration) (time.Time, bool) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return time.Time{}, false
	}
	if drainTimeout <= 0 {
		drainTimeout = kerneljobs.DefaultWorkerConfig().DrainTimeout
	}
	now := time.Now()
	deadline := now.Add(drainTimeout)
	if dl, hasDeadline := ctx.Deadline(); hasDeadline {
		if !dl.After(now) {
			return time.Time{}, false
		}
		if dl.Before(deadline) {
			deadline = dl
		}
	}
	return deadline, true
}

func boundedWakeupPhaseBudget(remaining, maxBudget time.Duration) time.Duration {
	budget := min(remaining/wakeupSoftDrainBudgetDivisor, maxBudget)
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
