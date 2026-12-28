package agentsession

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"

	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

// ErrWatchdogStopped is returned when starting a stopped watchdog.
var ErrWatchdogStopped = errors.New("agentsession: watchdog stopped")

// WatchdogDependencies supplies Redis and instrumentation for recovery.
type WatchdogDependencies struct {
	Redis         *redis.Client
	Logger        *slog.Logger
	MeterProvider metric.MeterProvider
	Now           func() time.Time
}

// WatchdogModule adapts the recovery loop to standalone and embedded shutdown.
type WatchdogModule struct {
	watchdog      *watchdog.Watchdog
	logger        *slog.Logger
	drainTimedOut atomic.Bool
}

// NewWatchdog binds the inspector and the enqueue-only River client to the worker pool.
// Missing runtime handles allow offline assembly but never a running loop.
func NewWatchdog(cfg WatchdogConfig, pool *db.Pool, deps WatchdogDependencies) (*WatchdogModule, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	m := &WatchdogModule{logger: deps.Logger}
	if pool == nil || !deps.Redis.Enabled() {
		return m, nil
	}
	enqueuer, err := kerneljobs.NewEnqueuer(pool, kerneljobs.WithSchema(public.DefaultWakeupRiverSchema))
	if err != nil {
		return nil, fmt.Errorf("agentsession: create isolated watchdog wakeup enqueuer: %w", err)
	}
	turns := store.NewTurnStore(deps.Redis)
	// A recovery wakeup must not outlive the probe that owns its claim.
	enqueue := agentjobs.NewWakeupEnqueuer(enqueuer, cfg.WakeupMaxAttempts).WithoutBatching().Dispatch
	m.watchdog = watchdog.New(
		turns,
		watchdog.NewSessionInspector(pool, turns),
		enqueue,
		watchdog.Config{
			Interval:      cfg.Interval,
			BaseBackoff:   cfg.BaseBackoff,
			MaxBackoff:    cfg.MaxBackoff,
			ProbeTimeout:  cfg.ProbeTimeout,
			ClaimTTL:      cfg.ClaimTTL,
			Logger:        deps.Logger,
			MeterProvider: deps.MeterProvider,
			Now:           deps.Now,
		},
	)
	return m, nil
}

// Configured reports whether the module has all required runtime handles.
func (m *WatchdogModule) Configured() bool {
	return m != nil && m.watchdog != nil
}

// Ready reports the health of the recovery index loop.
func (m *WatchdogModule) Ready() bool {
	return m.Configured() && m.watchdog.Ready()
}

// Done closes when the loop exits. Before startup it is already closed.
func (m *WatchdogModule) Done() <-chan struct{} {
	if m == nil {
		return (*watchdog.Watchdog)(nil).Done()
	}
	return m.watchdog.Done()
}

// Start launches the standalone watchdog with a shared drain budget.
func (m *WatchdogModule) Start(ctx context.Context, drainTimeout time.Duration) (*kerneljobs.DrainStop, error) {
	if err := m.StartRunner(ctx); err != nil {
		return nil, err
	}
	if drainTimeout <= 0 {
		drainTimeout = kerneljobs.DefaultWorkerConfig().DrainTimeout
	}
	return kerneljobs.NewDrainStopWithTimeout(m.Stop, drainTimeout, m.logger), nil
}

// StartRunner leaves cancellation to Stop so signals cannot bypass ordered drain.
func (m *WatchdogModule) StartRunner(ctx context.Context) error {
	if !m.Configured() {
		return errors.New("agentsession: watchdog requires PostgreSQL and Redis")
	}
	err := m.watchdog.Start(context.WithoutCancel(ctx))
	if errors.Is(err, watchdog.ErrStopped) {
		return ErrWatchdogStopped
	}
	return err
}

// Stop joins the loop, including after a previous caller timed out.
func (m *WatchdogModule) Stop(ctx context.Context) error {
	if !m.Configured() {
		return nil
	}
	err := m.watchdog.Stop(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		m.drainTimedOut.Store(true)
	}
	return err
}

// Close covers startup failures without granting a timed-out drain a second budget.
func (m *WatchdogModule) Close() error {
	if !m.Configured() || m.drainTimedOut.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultModuleCloseTimeout)
	defer cancel()
	return m.Stop(ctx)
}

// NewOrderedAgentDrainStop stops the producer before the consumer. Even if the
// producer exhausts the deadline, the consumer must still cancel active turns.
func NewOrderedAgentDrainStop(
	watchdogStop func(context.Context) error,
	agentStop func(context.Context) error,
	drainTimeout time.Duration,
	logger *slog.Logger,
) *kerneljobs.DrainStop {
	if drainTimeout <= 0 {
		drainTimeout = kerneljobs.DefaultWorkerConfig().DrainTimeout
	}
	return kerneljobs.NewDrainStopWithTimeout(func(ctx context.Context) error {
		watchdogErr := watchdogStop(ctx)
		return errors.Join(watchdogErr, agentStop(ctx))
	}, drainTimeout, logger)
}
