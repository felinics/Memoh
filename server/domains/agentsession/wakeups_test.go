package agentsession_test

import (
	"context"
	"log/slog"
	"reflect"
	"slices"
	"testing"
	"time"
	"uuid"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type (
	stubTenantTransactor struct{}
	stubWakeupEnqueuer   struct{}
)

func (stubTenantTransactor) WithinTenantTx(context.Context, uuid.UUID, *db.TxOptions, func(context.Context, db.Tx) error) error {
	return nil
}

func (stubTenantTransactor) WithinTenantRead(context.Context, uuid.UUID, func(context.Context, db.Reader) error) error {
	return nil
}

func (stubWakeupEnqueuer) Insert(context.Context, kerneljobs.JobArgs, *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, nil
}

func (stubWakeupEnqueuer) InsertTx(context.Context, db.WriteTx, kerneljobs.JobArgs, *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, nil
}

func (stubWakeupEnqueuer) InsertMany(context.Context, []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	return kerneljobs.BatchResult{}, nil
}

func (stubWakeupEnqueuer) InsertManyTx(context.Context, db.WriteTx, []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	return kerneljobs.BatchResult{}, nil
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()

	if err := agentsession.DefaultWakeupConfig().Validate(); err != nil {
		t.Fatalf("DefaultWakeupConfig().Validate() failed: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*agentsession.WakeupConfig)
	}{
		{name: "public schema rejected", mutate: func(c *agentsession.WakeupConfig) { c.WakeupRiverSchema = "public" }},
		{name: "invalid schema ident", mutate: func(c *agentsession.WakeupConfig) { c.WakeupRiverSchema = "AgentCore-Jobs" }},
		{name: "zero wakeup workers", mutate: func(c *agentsession.WakeupConfig) { c.WakeupWorkers = 0 }},
		{name: "zero max active turns", mutate: func(c *agentsession.WakeupConfig) { c.MaxActiveTurns = 0 }},
		{name: "non-positive wakeup timeout", mutate: func(c *agentsession.WakeupConfig) { c.WakeupTimeout = 0 }},
		{name: "zero wakeup max attempts", mutate: func(c *agentsession.WakeupConfig) { c.WakeupMaxAttempts = 0 }},
		{name: "zero turn handoff timeout", mutate: func(c *agentsession.WakeupConfig) { c.TurnHandoffTimeout = 0 }},
		{name: "negative turn handoff timeout", mutate: func(c *agentsession.WakeupConfig) { c.TurnHandoffTimeout = -time.Second }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := agentsession.DefaultWakeupConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestWakeupRiverMigrateOptionsStripAdminWriteRole(t *testing.T) {
	t.Parallel()

	t.Run("isolated_worker_options_keep_only_non_admin_enqueuer", func(t *testing.T) {
		t.Parallel()
		base := app.IsolatedWorkerRiverMigrateOptions()
		origEnqueuers := slices.Clone(base.EnqueuerRoles)
		origReadOnly := slices.Clone(base.ReadOnlyRoles)

		got := agentsession.DefaultWakeupConfig().RiverMigrateOptions(base)
		if got.Schema != public.DefaultWakeupRiverSchema {
			t.Fatalf("Schema = %q, want %q", got.Schema, public.DefaultWakeupRiverSchema)
		}
		if got.LockNamespace != base.LockNamespace {
			t.Fatalf("LockNamespace = %q, want %q", got.LockNamespace, base.LockNamespace)
		}
		if !slices.Equal(got.WorkerRoles, []string{"role_worker"}) {
			t.Fatalf("WorkerRoles = %v, want [role_worker]", got.WorkerRoles)
		}
		if !slices.Equal(got.EnqueuerRoles, []string{"role_app_tenant"}) {
			t.Fatalf("EnqueuerRoles = %v, want [role_app_tenant] without role_admin_rw", got.EnqueuerRoles)
		}
		if !slices.Equal(got.ReadOnlyRoles, []string{"role_admin_ro", "role_system_ro"}) {
			t.Fatalf("ReadOnlyRoles = %v, want [role_admin_ro role_system_ro] without role_admin_rw", got.ReadOnlyRoles)
		}
		if !slices.Equal(base.EnqueuerRoles, origEnqueuers) || !slices.Equal(base.ReadOnlyRoles, origReadOnly) {
			t.Fatal("RiverMigrateOptions mutated caller role slices")
		}
	})

	t.Run("oss_default_options_strip_role_admin_rw", func(t *testing.T) {
		t.Parallel()
		base := app.RiverMigrateOptions()
		got := agentsession.DefaultWakeupConfig().RiverMigrateOptions(base)
		if got.Schema != public.DefaultWakeupRiverSchema {
			t.Fatalf("Schema = %q, want %q", got.Schema, public.DefaultWakeupRiverSchema)
		}
		if !slices.Equal(got.WorkerRoles, []string{"role_worker", "role_app_tenant"}) {
			t.Fatalf("WorkerRoles = %v, want [role_worker role_app_tenant]", got.WorkerRoles)
		}
		if len(got.EnqueuerRoles) != 0 {
			t.Fatalf("EnqueuerRoles = %v, want empty after stripping role_admin_rw", got.EnqueuerRoles)
		}
		if slices.Contains(got.ReadOnlyRoles, "role_admin_rw") {
			t.Fatalf("ReadOnlyRoles must not include role_admin_rw: %v", got.ReadOnlyRoles)
		}
	})

	t.Run("custom_non_admin_options_preserved", func(t *testing.T) {
		t.Parallel()
		for _, base := range []kerneljobs.MigrateOptions{
			{},
			{Schema: "shared", LockNamespace: "custom.migrate"},
			{ReadOnlyRoles: []string{"reader"}},
		} {
			want := base
			want.Schema = public.DefaultWakeupRiverSchema
			got := agentsession.DefaultWakeupConfig().RiverMigrateOptions(base)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("RiverMigrateOptions(%+v) = %+v, want %+v", base, got, want)
			}
		}
	})
}

func TestModuleIsolatedRiverWiringAndFailClosedRunner(t *testing.T) {
	t.Parallel()

	const schema = "session_jobs"
	logger := slog.New(slog.DiscardHandler)
	mp := metricnoop.NewMeterProvider()
	tp := tracenoop.NewTracerProvider()
	wakeupCfg := agentsession.WakeupConfig{
		WakeupRiverSchema: schema,
		WakeupWorkers:     8,
		WakeupTimeout:     15 * time.Second,
		WakeupMaxAttempts: 3,
	}

	mod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		WakeupConfig:   wakeupCfg,
		Logger:         logger,
		MeterProvider:  mp,
		TracerProvider: tp,
	})

	// Module must never implement app.WorkerRegistrar so wakeup jobs cannot accidentally bind to public.river_*.
	if _, ok := any(mod).(app.WorkerRegistrar); ok {
		t.Fatal("agentsession.Module must not implement app.WorkerRegistrar")
	}

	// WakeupWorkerConfig must enforce tight wakeup job and rescue timeouts even when given
	// long-running platform report worker settings (such as 20m rescue timeout).
	base := kerneljobs.DefaultWorkerConfig()
	base.JobTimeout = 10 * time.Minute
	base.RescueStuckJobsAfter = 20 * time.Minute
	base.QueueWorkers = map[string]int{
		app.QueueDefault:     8,
		app.QueueMaintenance: 2,
	}
	base.QueuePolling = map[string]kerneljobs.QueuePollingConfig{
		app.QueueEventRelay:    {FetchPollInterval: 50 * time.Millisecond},
		public.WakeupQueueName: {FetchPollInterval: 40 * time.Millisecond, FetchCooldown: 10 * time.Millisecond},
	}
	workerCfg := mod.WakeupWorkerConfig(base)
	if err := workerCfg.Validate(); err != nil {
		t.Fatalf("WakeupWorkerConfig().Validate() failed: %v", err)
	}
	if workerCfg.Schema != schema || !workerCfg.PeriodicSchedulerDisabled || !workerCfg.FetchOnlyKnownKinds {
		t.Fatalf("unexpected WakeupWorkerConfig isolation settings: %+v", workerCfg)
	}
	if workerCfg.JobTimeout != 15*time.Second {
		t.Fatalf("JobTimeout = %v, want 15s (must not inherit platform 10m timeout)", workerCfg.JobTimeout)
	}
	if workerCfg.RescueStuckJobsAfter != time.Minute {
		t.Fatalf("RescueStuckJobsAfter = %v, want 1m (must not inherit platform 20m timeout)", workerCfg.RescueStuckJobsAfter)
	}
	if workerCfg.Logger != logger || workerCfg.MeterProvider != mp || workerCfg.TracerProvider != tp {
		t.Fatal("WakeupWorkerConfig must propagate module Logger, MeterProvider, and TracerProvider")
	}
	if len(workerCfg.QueueWorkers) != 1 || workerCfg.QueueWorkers[public.WakeupQueueName] != 8 {
		t.Fatalf("QueueWorkers = %v, want only %q=8", workerCfg.QueueWorkers, public.WakeupQueueName)
	}
	if len(workerCfg.QueuePolling) != 1 || workerCfg.QueuePolling[public.WakeupQueueName].FetchPollInterval != 40*time.Millisecond {
		t.Fatalf("QueuePolling = %v, want only %q override preserved", workerCfg.QueuePolling, public.WakeupQueueName)
	}
	if _, leaked := base.QueueWorkers[public.WakeupQueueName]; leaked {
		t.Fatal("WakeupWorkerConfig mutated caller base QueueWorkers map")
	}

	// Larger wakeup timeout scales RescueStuckJobsAfter to 3x WakeupTimeout.
	longTimeoutMod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		WakeupConfig: agentsession.WakeupConfig{
			WakeupRiverSchema: schema,
			WakeupWorkers:     4,
			WakeupTimeout:     30 * time.Second,
			WakeupMaxAttempts: 3,
		},
	})
	longWorkerCfg := longTimeoutMod.WakeupWorkerConfig(base)
	if longWorkerCfg.JobTimeout != 30*time.Second || longWorkerCfg.RescueStuckJobsAfter != 90*time.Second {
		t.Fatalf("long timeout config = (job=%v, rescue=%v), want (30s, 90s)", longWorkerCfg.JobTimeout, longWorkerCfg.RescueStuckJobsAfter)
	}

	// API module (Worker=false) must fail closed on BuildWakeupRegistry and StartWakeupWorker.
	if err := mod.BuildWakeupRegistry().Validate(workerCfg.RescueStuckJobsAfter); err == nil {
		t.Fatal("BuildWakeupRegistry().Validate() with nil WakeupHandler must fail closed")
	}
	if _, err := mod.StartWakeupWorker(t.Context(), base); err == nil {
		t.Fatal("StartWakeupWorker on API module must fail closed")
	}

	// Worker module missing Redis or TenantTx or WakeupEnqueuer must NOT build a half-initialized runner.
	redisClient, err := redis.Open(redis.DefaultConfig())
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

	for name, incompleteDeps := range map[string]agentsession.Dependencies{
		"missing_redis": {
			WakeupConfig:   wakeupCfg,
			Worker:         true,
			TenantTx:       stubTenantTransactor{},
			WakeupEnqueuer: stubWakeupEnqueuer{},
		},
		"missing_enqueuer": {
			WakeupConfig: wakeupCfg,
			Worker:       true,
			TenantTx:     stubTenantTransactor{},
			Redis:        redisClient,
		},
		"missing_tenant_tx": {
			WakeupConfig:   wakeupCfg,
			Worker:         true,
			Redis:          redisClient,
			WakeupEnqueuer: stubWakeupEnqueuer{},
		},
	} {
		t.Run("incomplete_worker_"+name, func(t *testing.T) {
			t.Parallel()
			incomplete := agentsession.New(agentsession.DefaultConfig(), incompleteDeps)
			if err := incomplete.BuildWakeupRegistry().Validate(workerCfg.RescueStuckJobsAfter); err == nil {
				t.Fatalf("%s: BuildWakeupRegistry().Validate() must fail closed when runner dependencies are missing", name)
			}
			if err := incomplete.StartTurns(t.Context()); err == nil {
				t.Fatalf("%s: StartTurns() must fail closed when runner dependencies are missing", name)
			}
			if _, err := incomplete.StartWakeupWorker(t.Context(), base); err == nil {
				t.Fatalf("%s: StartWakeupWorker() must fail closed when runner dependencies are missing", name)
			}
		})
	}

	// Complete worker module validates its wakeup registry and starts/stops turns cleanly.
	completeWorker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		WakeupConfig:   wakeupCfg,
		Worker:         true,
		TenantTx:       stubTenantTransactor{},
		Redis:          redisClient,
		WakeupEnqueuer: stubWakeupEnqueuer{},
		Logger:         logger,
		MeterProvider:  mp,
		TracerProvider: tp,
	})
	if completeWorker.Operator() != nil {
		t.Fatal("worker module must not expose Operator")
	}
	if completeWorker.EventPublisher() != nil {
		t.Fatal("worker module without AgentEventsPool must expose nil EventPublisher")
	}
	if len(completeWorker.BuildWakeupRegistry().PeriodicIDs()) != 0 || !completeWorker.WakeupWorkerConfig(base).PeriodicSchedulerDisabled {
		t.Fatal("disabled event pool scheduled maintenance")
	}
	for _, accept := range []bool{true, false} {
		enabled := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
			WakeupConfig: wakeupCfg, Worker: true, TenantTx: stubTenantTransactor{}, Redis: redisClient,
			WakeupEnqueuer: stubWakeupEnqueuer{}, AgentEventsPool: new(db.Pool), AcceptNewDynamicWaits: &accept,
		})
		cfg := enabled.WakeupWorkerConfig(base)
		reg := enabled.BuildWakeupRegistry()
		if cfg.Schema != schema || cfg.PeriodicSchema != "" || !cfg.PeriodicSchedulerDisabled || cfg.LeaderElectionDisabled || !cfg.FetchOnlyKnownKinds ||
			!slices.Equal(reg.PeriodicIDs(), []string{"agentsession.event_delivery", "agentsession.event_gc"}) {
			t.Fatalf("event maintenance isolation (accept=%t): %+v %v", accept, cfg, reg.PeriodicIDs())
		}
		if err := reg.Validate(cfg.RescueStuckJobsAfter); err != nil {
			t.Fatal(err)
		}
		if err := enabled.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if mod.EventPublisher() != nil {
		t.Fatal("API module must expose nil EventPublisher")
	}
	if err := completeWorker.Close(); err != nil {
		t.Fatalf("completeWorker.Close() failed: %v", err)
	}
	if err := completeWorker.BuildWakeupRegistry().Validate(workerCfg.RescueStuckJobsAfter); err != nil {
		t.Fatalf("complete worker BuildWakeupRegistry().Validate() failed: %v", err)
	}
	if err := completeWorker.StartTurns(t.Context()); err != nil {
		t.Fatalf("complete worker StartTurns() failed: %v", err)
	}
	if err := completeWorker.StopTurns(t.Context()); err != nil {
		t.Fatalf("complete worker StopTurns() failed: %v", err)
	}
	if _, err := completeWorker.StartWakeupWorker(t.Context(), base); err == nil {
		t.Fatal("StartWakeupWorker with nil pool must fail closed")
	}
	if err := completeWorker.Close(); err != nil {
		t.Fatalf("completeWorker.Close() failed: %v", err)
	}
}

func TestModuleCloseUnregistersWorkerMetricCallbacksIdempotently(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })

	redisClient, err := redis.Open(redis.DefaultConfig())
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

	var _ app.Closer = (*agentsession.Module)(nil)
	workerMod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		WakeupConfig: agentsession.WakeupConfig{
			WakeupRiverSchema:  public.DefaultWakeupRiverSchema,
			WakeupWorkers:      12,
			MaxActiveTurns:     256,
			WakeupTimeout:      10 * time.Second,
			WakeupMaxAttempts:  5,
			TurnHandoffTimeout: 5 * time.Second,
		},
		Worker:         true,
		TenantTx:       stubTenantTransactor{},
		Redis:          redisClient,
		WakeupEnqueuer: stubWakeupEnqueuer{},
		MeterProvider:  mp,
	})

	collectWorkerGaugeCount := func() (map[string]int64, error) {
		var rm metricdata.ResourceMetrics
		if collectErr := reader.Collect(t.Context(), &rm); collectErr != nil {
			return nil, collectErr
		}
		out := make(map[string]int64)
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if g, ok := m.Data.(metricdata.Gauge[int64]); ok && len(g.DataPoints) == 1 {
					out[m.Name] = g.DataPoints[0].Value
				}
			}
		}
		return out, nil
	}

	before, err := collectWorkerGaugeCount()
	if err != nil {
		t.Fatalf("Collect before Close: %v", err)
	}
	if before["agentsession.worker.turns.limit"] != 256 ||
		before["agentsession.worker.turns.active"] != 0 ||
		before["agentsession.worker.draining"] != 0 {
		t.Fatalf("unexpected worker gauges before Close: %v", before)
	}

	if closeErr := workerMod.Close(); closeErr != nil {
		t.Fatalf("first Module.Close(): %v", closeErr)
	}
	if closeErr := workerMod.Close(); closeErr != nil {
		t.Fatalf("second Module.Close(): %v", closeErr)
	}

	after, err := collectWorkerGaugeCount()
	if err != nil {
		t.Fatalf("Collect after Close: %v", err)
	}
	if len(after) != 0 {
		t.Fatalf("expected 0 worker gauges after Module.Close(), got %v", after)
	}

	// Nil module and API module Close() remain safe no-ops.
	var nilMod *agentsession.Module
	if closeErr := nilMod.Close(); closeErr != nil {
		t.Fatalf("nil Module.Close() = %v, want nil", closeErr)
	}
	apiMod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{MeterProvider: mp})
	if closeErr := apiMod.Close(); closeErr != nil {
		t.Fatalf("API Module.Close() = %v, want nil", closeErr)
	}
}
