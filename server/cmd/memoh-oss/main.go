// Command memoh-oss runs the self-contained Open-Source Memoh server and River workers in a single binary.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/buildinfo"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/procboot"
)

const (
	serviceName              = "memoh-oss"
	defaultProductionEnv     = "production"
	envPrefix                = "MEMOH_"
	publicHTTPAddrEnv        = envPrefix + "PUBLIC_HTTP__ADDR"
	telemetryShutdownTimeout = 5 * time.Second
)

type ossRuntimeDeps struct {
	pool            *db.Pool
	workerPool      *db.Pool
	agentWorkerPool *db.Pool
	agentEventsPool *db.Pool
	ownerTimers     bool
	redisClient     *redis.Client
	enqueuer        jobs.Enqueuer
	readyChecks     []httpkit.ReadinessCheck
	mp              metric.MeterProvider
	tp              trace.TracerProvider
	logger          *slog.Logger
}

type ossBackgroundHandle struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
	errMu  sync.Mutex
	err    error
}

func defaultOSSConfig() bootstrap.StandaloneConfig {
	cfg := bootstrap.DefaultStandaloneConfig()
	cfg.Env = defaultProductionEnv
	cfg.Security.TransportMode = bootstrap.TransportModePrivateNetwork
	cfg.Telemetry = telemetry.DefaultConfig(serviceName)
	return cfg
}

func loadOSSConfig(cfgPath string) (bootstrap.StandaloneConfig, error) {
	var paths []string
	if trimmed := strings.TrimSpace(cfgPath); trimmed != "" {
		paths = []string{trimmed}
	}
	return config.Load(defaultOSSConfig(), paths, envPrefix)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == resetPasswordSubcommand {
		os.Exit(runResetPasswordCommand(context.Background(), os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == resetMFASubcommand {
		os.Exit(runResetMFACommand(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == transferTenantOwnerSubcommand {
		os.Exit(runTransferTenantOwnerCommand(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == migrateAgentEventsSubcommand {
		os.Exit(runMigrateAgentEventsCommand(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == drainAgentEventsSubcommand {
		os.Exit(runDrainAgentEventsCommand(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}

	cfgPath := flag.String("config", "", "optional path to Memoh OSS YAML configuration file (omit to load purely from MEMOH_* environment variables)")
	showVersion := flag.Bool("version", false, "print binary build version metadata and exit")
	healthcheck := flag.Bool("healthcheck", false, "probe local /readyz endpoint and exit 0 on HTTP 200 or 1 otherwise")
	healthcheckURL := flag.String("healthcheck-url", "", "override readiness probe URL for -healthcheck")
	flag.Parse()

	if *showVersion {
		if err := printVersion(os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}
	if *healthcheck {
		os.Exit(runHealthcheck(context.Background(), *cfgPath, *healthcheckURL, os.Stderr))
	}

	bootLogger := telemetry.NewLogger(os.Stdout, slog.LevelInfo)
	if err := run(*cfgPath); err != nil {
		bootLogger.ErrorContext(context.Background(), "memoh_oss_failed", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func runHealthcheck(ctx context.Context, cfgPath, explicitURL string, stderr io.Writer) int {
	targetURL := procboot.ResolveHealthcheckURL(
		explicitURL,
		cfgPath,
		"public_http",
		publicHTTPAddrEnv,
		defaultOSSConfig().PublicHTTP.Addr,
	)
	if err := procboot.RunHealthcheck(ctx, targetURL); err != nil {
		_, _ = fmt.Fprintf(stderr, "healthcheck failed: %v\n", err)
		return 1
	}
	return 0
}

func (d *ossRuntimeDeps) Close(ctx context.Context) {
	if d.redisClient != nil {
		if err := d.redisClient.Close(); err != nil && d.logger != nil {
			d.logger.WarnContext(context.WithoutCancel(ctx), "oss_redis_close_failed", slog.String("error", err.Error()))
		}
	}
	if d.agentEventsPool != nil {
		d.agentEventsPool.Close()
	}
	if d.agentWorkerPool != nil {
		d.agentWorkerPool.Close()
	}
	if d.workerPool != nil {
		d.workerPool.Close()
	}
	if d.pool != nil {
		d.pool.Close()
	}
}

func (d *ossRuntimeDeps) effectiveWorkerPool() *db.Pool {
	if d.workerPool != nil {
		return d.workerPool
	}
	return d.pool
}

func (d *ossRuntimeDeps) effectiveAgentWorkerPool() *db.Pool {
	if d.agentWorkerPool != nil {
		return d.agentWorkerPool
	}
	return d.effectiveWorkerPool()
}

func (d *ossRuntimeDeps) systemReader() db.SystemReadRunner {
	if d.workerPool != nil {
		return d.workerPool
	}
	return nil
}

func openOSSRuntimeDeps(ctx context.Context, cfg bootstrap.AllInOneConfig, logger *slog.Logger, telRuntime *telemetry.Runtime) (*ossRuntimeDeps, error) {
	mp := telRuntime.MeterProvider()
	tp := telRuntime.TracerProvider()
	deps, err := openOSSDBPools(ctx, cfg, logger, mp, tp)
	if err != nil {
		return nil, err
	}

	if cfg.Redis.Enabled() {
		cfg.Redis.Logger = logger
		cfg.Redis.MeterProvider = mp
		cfg.Redis.TracerProvider = tp
		redisClient, redisErr := redis.Open(cfg.Redis)
		if redisErr != nil {
			deps.Close(ctx)
			return nil, redisErr
		}
		deps.redisClient = redisClient
	} else if logger != nil {
		logger.InfoContext(ctx, "memoh_oss_redis_disabled",
			slog.String("redis_mode", "in_memory_fallback"),
		)
	}

	enqueuer, err := jobs.NewEnqueuer(deps.pool)
	if err != nil {
		deps.Close(ctx)
		return nil, err
	}
	deps.enqueuer = enqueuer
	deps.readyChecks = buildOSSReadinessChecks(deps)
	return deps, nil
}

func openOSSDBPools(
	ctx context.Context,
	cfg bootstrap.AllInOneConfig,
	logger *slog.Logger,
	mp metric.MeterProvider,
	tp trace.TracerProvider,
) (*ossRuntimeDeps, error) {
	deps := &ossRuntimeDeps{mp: mp, tp: tp, logger: logger}
	appPoolCfg := bootstrap.ApplyDefaultPoolHardening(cfg.DB, cfg.Env, cfg.IAM.Tenancy.Mode)
	pool, err := openNamedPool(ctx, appPoolCfg, "app", logger, mp, tp)
	if err != nil {
		return nil, err
	}
	deps.pool = pool

	if !cfg.WorkerDB.DSN.IsEmpty() {
		workerPoolCfg := bootstrap.ApplyDefaultPoolHardening(cfg.WorkerDB, cfg.Env, cfg.IAM.Tenancy.Mode)
		deps.workerPool, err = openNamedPool(ctx, workerPoolCfg, "worker", logger, mp, tp)
		if err != nil {
			deps.Close(ctx)
			return nil, err
		}
	} else if logger != nil {
		logger.InfoContext(ctx, "memoh_oss_worker_db_fallback",
			slog.String("worker_db_mode", "fallback_app_dsn"),
			slog.Bool("system_reader_enabled", false),
		)
	}
	if cfg.AgentWorker.Enabled && !cfg.AgentWorkerDB.DSN.IsEmpty() {
		agentPoolCfg := bootstrap.ApplyDefaultPoolHardening(cfg.AgentWorkerDB, cfg.Env, cfg.IAM.Tenancy.Mode)
		deps.agentWorkerPool, err = openNamedPool(ctx, agentPoolCfg, "agent_worker", logger, mp, tp)
		if err != nil {
			deps.Close(ctx)
			return nil, err
		}
	}
	if err = initOSSAgentEventsPool(ctx, cfg, deps, logger, mp, tp); err != nil {
		deps.Close(ctx)
		return nil, err
	}
	return deps, nil
}

func initOSSAgentEventsPool(
	ctx context.Context,
	cfg bootstrap.AllInOneConfig,
	deps *ossRuntimeDeps,
	logger *slog.Logger,
	mp metric.MeterProvider,
	tp trace.TracerProvider,
) error {
	if !cfg.AgentWorker.Enabled {
		return nil
	}
	singleDSN := deps.workerPool == nil && deps.agentWorkerPool == nil && cfg.IAM.Tenancy.Mode == iampub.TenancyModeSingle
	var err error
	deps.agentEventsPool, deps.ownerTimers, err = cfg.ToAgentWorkerConfig().PreflightEvents(ctx,
		deps.effectiveAgentWorkerPool(), singleDSN, logger, func(check context.Context, events db.PoolConfig) (*db.Pool, error) {
			return openNamedPool(check, events, "agent_events", logger, mp, tp)
		})
	return err
}

func openNamedPool(
	ctx context.Context,
	cfg db.PoolConfig,
	defaultName string,
	logger *slog.Logger,
	mp metric.MeterProvider,
	tp trace.TracerProvider,
) (*db.Pool, error) {
	if strings.TrimSpace(cfg.PoolName) == "" {
		cfg.PoolName = defaultName
	}
	if logger != nil {
		cfg.Logger = logger
	}
	cfg.MeterProvider = mp
	cfg.TracerProvider = tp
	return db.Open(ctx, cfg)
}

func buildOSSReadinessChecks(deps *ossRuntimeDeps) []httpkit.ReadinessCheck {
	checks := []httpkit.ReadinessCheck{
		{Name: "db", Check: deps.pool.Ping},
	}
	if deps.redisClient != nil {
		checks = append(checks, httpkit.ReadinessCheck{Name: "redis", Check: deps.redisClient.Ping})
	}
	if deps.workerPool != nil {
		checks = append(checks, httpkit.ReadinessCheck{Name: "worker_db", Check: deps.workerPool.Ping})
	}
	if deps.agentWorkerPool != nil {
		checks = append(checks, httpkit.ReadinessCheck{Name: "agent_worker_db", Check: deps.agentWorkerPool.Ping})
	}
	// Event maintenance reports outages separately. Keep user input and cancellation available.
	return checks
}

func run(cfgPath string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := loadOSSConfig(cfgPath)
	if err != nil {
		return err
	}
	applyBuildInfoDefaults(&cfg)

	telRuntime, err := telemetry.Setup(ctx, cfg.Telemetry, bootstrap.TelemetryOptions()...)
	if err != nil {
		return err
	}
	logger := buildProcessLogger(telRuntime.Logger(), cfg.Env, cfg.CellID)
	slog.SetDefault(logger)
	defer func() {
		sCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), telemetryShutdownTimeout)
		defer cancel()
		if shutErr := telRuntime.Shutdown(sCtx); shutErr != nil {
			logger.WarnContext(sCtx, "telemetry_shutdown_failed", slog.String("error", shutErr.Error()))
		}
	}()

	logger.InfoContext(ctx, "memoh_oss_starting",
		slog.String("version", buildinfo.ServiceVersion()),
		slog.Bool("otlp_enabled", telRuntime.Enabled()),
		slog.Bool("error_tracking_enabled", telRuntime.ErrorTrackingEnabled()),
		slog.Bool("internal_rpc_enabled", cfg.InternalRPC.Enabled),
		slog.String("tenancy_mode", string(cfg.IAM.Tenancy.Mode)),
		slog.Bool("open_signup", cfg.IAM.Admission.OpenSignup),
		slog.Bool("allow_tenant_invite_signup", cfg.IAM.Admission.AllowTenantInviteSignup),
		slog.String("transport_mode", cfg.Security.EffectiveTransportMode()),
		slog.Bool("redis_enabled", cfg.Redis.Enabled()),
		slog.Bool("worker_db_configured", !cfg.WorkerDB.DSN.IsEmpty()),
		slog.Bool("agent_worker_enabled", cfg.AgentWorker.Enabled),
	)

	if runErr := runOSSWithTelemetry(ctx, stop, cfg, logger, telRuntime); runErr != nil {
		if !errors.Is(runErr, context.Canceled) {
			telRuntime.CaptureFatalError(ctx, runErr)
		}
		return runErr
	}
	logger.InfoContext(context.WithoutCancel(ctx), "memoh_oss_stopped")
	return nil
}

func printVersion(w io.Writer) error {
	_, err := fmt.Fprintln(w, buildinfo.Current().String())
	return err
}

func applyBuildInfoDefaults(cfg *bootstrap.StandaloneConfig) {
	if strings.TrimSpace(cfg.Telemetry.Environment) == "" {
		cfg.Telemetry.Environment = cfg.Env
	}
	if strings.TrimSpace(cfg.Telemetry.SentryRelease) == "" {
		cfg.Telemetry.SentryRelease = buildinfo.ServiceVersion()
	}
}

func buildProcessLogger(base *slog.Logger, env, cellID string) *slog.Logger {
	attrs := []any{slog.String("env", env)}
	if trimmed := strings.TrimSpace(cellID); trimmed != "" {
		attrs = append(attrs, slog.String("cell_id", trimmed))
	}
	return base.With(attrs...)
}

func runOSSWithTelemetry(
	ctx context.Context,
	stopSignals func(),
	cfg bootstrap.StandaloneConfig,
	logger *slog.Logger,
	telRuntime *telemetry.Runtime,
) error {
	migCfg := cfg.EffectiveMigratorConfig()
	if cfg.Migrator.DSN.IsEmpty() {
		logger.InfoContext(ctx, "memoh_oss_migrator_dsn_fallback",
			slog.String("fallback_dsn_field", "db.dsn"),
		)
	}
	if cfg.AgentWorker.Enabled && cfg.AgentEvents.Enabled {
		if preflightErr := agentsession.PreflightAllInOneAgentEventsMigrationTarget(ctx, migCfg, cfg.AgentEventsMigrator, cfg.AgentEvents.DB); preflightErr != nil {
			return preflightErr
		}
	}
	logger.InfoContext(ctx, "memoh_oss_migrating_database")
	if migErr := bootstrap.RunMigrations(ctx, migCfg); migErr != nil {
		return migErr
	}
	if cfg.AgentWorker.Enabled && cfg.AgentEvents.Enabled {
		logger.InfoContext(ctx, "memoh_oss_migrating_agent_events_database")
		if eventsMigErr := agentsession.RunAgentEventMigrations(ctx, cfg.AgentEventsMigrator); eventsMigErr != nil {
			return eventsMigErr
		}
	}

	deps, err := openOSSRuntimeDeps(ctx, cfg.AllInOneConfig, logger, telRuntime)
	if err != nil {
		return err
	}
	defer deps.Close(ctx)

	return serveOSSRuntime(ctx, stopSignals, cfg, logger, deps)
}

func serveOSSRuntime(ctx context.Context, stopSignals func(), cfg bootstrap.StandaloneConfig, logger *slog.Logger, deps *ossRuntimeDeps) error {
	cfg.Worker.Logger = logger
	cfg.Worker.MeterProvider = deps.mp
	cfg.Worker.TracerProvider = deps.tp
	apiCfg := cfg.ToAPIConfig()
	asm, err := bootstrap.AssembleStandalone(cfg, buildOSSAPIInfraDeps(cfg, logger, deps))
	if err != nil {
		return err
	}
	defer logOSSCloseErr(ctx, logger, "api", asm.Close)

	workerAsm, err := assembleOSSWorkerAssembly(cfg.AllInOneConfig, logger, deps, asm)
	if err != nil {
		return err
	}
	defer logOSSCloseErr(ctx, logger, "worker", workerAsm.Close)

	agentAsm, watchdogAsm, err := assembleOSSAgentComponents(ctx, cfg.AllInOneConfig, logger, deps, asm)
	if err != nil {
		return err
	}
	if agentAsm != nil {
		defer logOSSCloseErr(ctx, logger, "agent_worker", agentAsm.Close)
	}
	if watchdogAsm != nil {
		defer logOSSCloseErr(ctx, logger, "agent_watchdog", watchdogAsm.Close)
	}

	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()

	bg := startManagedOSSBackground(ctx, asm, logger, cancelServe)
	drainers, err := startOSSWorkers(serveCtx, cfg.AllInOneConfig, logger, deps, workerAsm, agentAsm, watchdogAsm)
	if err != nil {
		return errors.Join(err, bg.Stop())
	}

	serveErr := runOSSServers(serveCtx, stopSignals, apiCfg, asm, drainers, func() {
		_ = bg.Stop()
	}, logger)
	return errors.Join(serveErr, bg.Err())
}

func logOSSCloseErr(ctx context.Context, logger *slog.Logger, component string, closeFn func() error) {
	_ = closeOSSAssembly(ctx, logger, component, closeFn)
}

func closeOSSAssembly(ctx context.Context, logger *slog.Logger, component string, closeFn func() error) error {
	closeErr := closeFn()
	if closeErr != nil && logger != nil {
		logger.WarnContext(context.WithoutCancel(ctx), "oss_assembly_close_failed",
			slog.String("component", component),
			slog.String("error", closeErr.Error()),
		)
	}
	return closeErr
}

func assembleOSSAgentComponents(
	ctx context.Context,
	cfg bootstrap.AllInOneConfig,
	logger *slog.Logger,
	deps *ossRuntimeDeps,
	asm *bootstrap.Assembly,
) (*bootstrap.AgentWorkerAssembly, *bootstrap.AgentWatchdogAssembly, error) {
	if !cfg.AgentWorker.Enabled {
		return nil, nil, nil
	}
	pool := deps.effectiveAgentWorkerPool()
	var connectIssuer sessionpub.WorkspaceConnectIssuer
	if asm.Workspace != nil && asm.Workspace.CanIssueConnect() {
		connectIssuer = asm.Workspace.IssueAgentConnectCommand
	}
	agentAsm, err := bootstrap.AssembleAgentWorker(cfg.ToAgentWorkerConfig(), bootstrap.AgentWorkerDeps{
		WorkspaceOperations:    asm.WorkspaceOperations,
		WorkspaceConnectIssuer: connectIssuer,
		ACPBridge:              asm.Workspace,
		Pool:                   pool,
		ScanTimersAsOwner:      deps.ownerTimers,
		AgentEventsPool:        deps.agentEventsPool,
		Redis:                  deps.redisClient,
		Logger:                 logger,
		MeterProvider:          deps.mp,
		TracerProvider:         deps.tp,
	})
	if err != nil {
		return nil, nil, err
	}
	watchdogAsm, err := bootstrap.AssembleAgentWatchdog(cfg.ToAgentWatchdogConfig(), bootstrap.AgentWatchdogDeps{
		Pool:          pool,
		Redis:         deps.redisClient,
		Logger:        logger,
		MeterProvider: deps.mp,
	})
	if err != nil {
		return nil, nil, errors.Join(err, closeOSSAssembly(ctx, logger, "agent_worker", agentAsm.Close))
	}
	return agentAsm, watchdogAsm, nil
}

func startOSSWorkers(
	ctx context.Context,
	cfg bootstrap.AllInOneConfig,
	logger *slog.Logger,
	deps *ossRuntimeDeps,
	workerAsm *bootstrap.WorkerAssembly,
	agentAsm *bootstrap.AgentWorkerAssembly,
	watchdogAsm *bootstrap.AgentWatchdogAssembly,
) ([]*jobs.DrainStop, error) {
	workerClient, err := jobs.NewWorkerClient(deps.effectiveWorkerPool(), workerAsm.Registry, cfg.Worker)
	if err != nil {
		return nil, err
	}
	if err := workerClient.Start(context.WithoutCancel(ctx)); err != nil {
		return nil, err
	}
	platformDrainer := jobs.NewDrainStop(workerClient, logger)
	logger.InfoContext(ctx, "worker_client_started")

	drainers := []*jobs.DrainStop{platformDrainer}
	if agentAsm != nil || watchdogAsm != nil {
		orderedAgentDrainer, startErr := agentAsm.StartWithWatchdog(ctx, watchdogAsm)
		if startErr != nil {
			return nil, errors.Join(startErr, platformDrainer.Wait(context.WithoutCancel(ctx)))
		}
		drainers = append(drainers, orderedAgentDrainer)
	}
	return drainers, nil
}

func runOSSServers(
	ctx context.Context,
	stopSignals func(),
	apiCfg bootstrap.APIConfig,
	asm *bootstrap.Assembly,
	drainers []*jobs.DrainStop,
	stopBG func(),
	logger *slog.Logger,
) error {
	servers := bootstrap.NewHTTPServers(apiCfg, asm, logger)
	httpErr := servers.StartAndServe(ctx, logger, func() {
		if stopSignals != nil {
			stopSignals()
		}
		for _, d := range drainers {
			d.Start(ctx)
		}
	})

	var workerStopErr error
	for _, d := range drainers {
		workerStopErr = errors.Join(workerStopErr, d.Wait(ctx))
	}
	stopBG()
	return errors.Join(httpErr, workerStopErr)
}

func buildOSSAPIInfraDeps(
	cfg bootstrap.StandaloneConfig,
	logger *slog.Logger,
	deps *ossRuntimeDeps,
) bootstrap.InfraDeps {
	wakeup := cfg.AgentWorker.WakeupConfig()
	return bootstrap.InfraDeps{
		Pool:               deps.pool,
		WorkerPool:         deps.workerPool,
		SystemReader:       deps.systemReader(),
		Redis:              deps.redisClient,
		Enqueuer:           deps.enqueuer,
		Logger:             logger,
		ReadyChecks:        deps.readyChecks,
		Env:                cfg.Env,
		Security:           &cfg.Security,
		Worker:             &cfg.Worker,
		AgentWakeup:        &wakeup,
		DisableAgentWakeup: !cfg.AgentWorker.Enabled,
		Events:             &cfg.Events,
		MeterProvider:      deps.mp,
		TracerProvider:     deps.tp,

		AgentEventsPool:       deps.agentEventsPool,
		AcceptNewDynamicWaits: cfg.AgentEvents.AcceptNewDynamicWaits,
	}
}

func buildOSSWorkerInfraDeps(
	cfg bootstrap.WorkerProcessConfig,
	logger *slog.Logger,
	deps *ossRuntimeDeps,
	enqueuer jobs.Enqueuer,
) bootstrap.InfraDeps {
	return bootstrap.InfraDeps{
		Pool:           deps.effectiveWorkerPool(),
		WorkerPool:     deps.workerPool,
		SystemReader:   deps.systemReader(),
		Redis:          deps.redisClient,
		Enqueuer:       enqueuer,
		Logger:         logger,
		Env:            cfg.Env,
		Security:       &cfg.Security,
		Worker:         &cfg.Worker,
		Events:         &cfg.Events,
		I18N:           &cfg.I18N,
		IAM:            &cfg.IAM,
		Notifications:  &cfg.Notifications,
		MeterProvider:  deps.mp,
		TracerProvider: deps.tp,
	}
}

func assembleOSSWorkerAssembly(
	cfg bootstrap.AllInOneConfig,
	logger *slog.Logger,
	deps *ossRuntimeDeps,
	asm *bootstrap.Assembly,
) (*bootstrap.WorkerAssembly, error) {
	workerPool := deps.effectiveWorkerPool()
	workerEnqueuer, err := jobs.NewEnqueuer(workerPool)
	if err != nil {
		return nil, err
	}
	workerDeps := buildOSSWorkerInfraDeps(cfg.ToWorkerProcessConfig(), logger, deps, workerEnqueuer)
	wakeup := cfg.AgentWorker.WakeupConfig()
	workerDeps.AgentWakeup = &wakeup
	workerDeps.AgentEventsPool = deps.agentEventsPool
	workerDeps.BreakerRegistry = asm.BreakerRegistry
	return bootstrap.AssembleWorkers(workerDeps)
}

func startManagedOSSBackground(
	parent context.Context,
	asm *bootstrap.Assembly,
	logger *slog.Logger,
	cancelServe context.CancelFunc,
) *ossBackgroundHandle {
	bgCtx, cancelBG := context.WithCancel(context.WithoutCancel(parent))
	h := &ossBackgroundHandle{cancel: cancelBG}
	startOSSBackgroundRunners(bgCtx, &h.wg, asm, logger, func(runErr error) {
		markOSSAssemblyDraining(asm)
		h.errMu.Lock()
		h.err = errors.Join(h.err, runErr)
		h.errMu.Unlock()
		cancelServe()
	})
	return h
}

func (h *ossBackgroundHandle) Stop() error {
	h.once.Do(func() {
		h.cancel()
		h.wg.Wait()
	})
	return h.Err()
}

func (h *ossBackgroundHandle) Err() error {
	h.errMu.Lock()
	defer h.errMu.Unlock()
	return h.err
}

func markOSSAssemblyDraining(asm *bootstrap.Assembly) {
	if asm == nil {
		return
	}
	if asm.PublicRouter != nil {
		asm.PublicRouter.SetDraining(true)
	}
	if asm.InternalRouter != nil {
		asm.InternalRouter.SetDraining(true)
	}
	if asm.Container != nil {
		asm.Container.NotifyDrain()
	}
}

func startOSSBackgroundRunners(
	ctx context.Context,
	wg *sync.WaitGroup,
	asm *bootstrap.Assembly,
	logger *slog.Logger,
	onFailure func(error),
) {
	wg.Go(func() {
		var (
			done   bool
			runErr error
		)
		defer func() {
			if !done {
				runErr = errors.New("oss.background_runners panicked")
			}
			if runErr != nil && (ctx.Err() == nil || !errors.Is(runErr, context.Canceled)) {
				if logger != nil {
					logger.ErrorContext(ctx, "oss_background_runners_failed", slog.String("error", runErr.Error()))
				}
				if onFailure != nil {
					onFailure(runErr)
				}
			}
		}()
		defer telemetry.RecoverGoroutine(ctx, logger, "oss.background_runners")
		runErr = asm.RunBackground(ctx)
		done = true
	})
}
