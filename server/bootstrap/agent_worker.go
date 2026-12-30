package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/clientconnector"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	sessionspi "github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/storage"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	defaultAgentWorkerProbeAddr         = ":18091"
	agentWorkerServiceName              = "memoh-agent-worker"
	defaultAgentWorkerFetchPollInterval = 150 * time.Millisecond
	defaultAgentWorkerFetchCooldown     = 5 * time.Millisecond
)

var errAgentWorkerRedisRequired = errors.New("agent_worker requires non-empty redis.addrs")

// AgentWorkerSettings configures isolated AgentCore River wakeup execution, polling cadence, and shutdown draining.
type AgentWorkerSettings struct {
	WakeupRiverSchema string        `json:"-"`
	WakeupWorkers     int           `json:"wakeup_workers" doc:"Maximum concurrent River workers processing agentcore_wakeups (defaults to 16)"`
	MaxActiveTurns    int           `json:"max_active_turns,omitzero" doc:"Maximum concurrent active AgentCore turns owned by this worker (defaults to 1024)"`
	WakeupTimeout     time.Duration `json:"wakeup_timeout" doc:"Per-attempt timeout for AgentCore session wakeup jobs (defaults to 10s)"`
	WakeupMaxAttempts *int          `json:"wakeup_max_attempts,omitzero" schema:"range=1..8" doc:"Total attempts per new wakeup job including the first (1..8). Omit to inherit a positive llm_requests.wakeup_max_attempts or use 5. Conflicting positive values prevent startup when the worker is enabled or standalone."`
	// FetchPollInterval sets how often PollOnly wakeup workers poll PostgreSQL for available wakeups.
	FetchPollInterval time.Duration `json:"fetch_poll_interval,omitzero" doc:"PollOnly PostgreSQL polling interval for AgentCore wakeup jobs (defaults to 150ms)"`
	// FetchCooldown sets the minimum delay between consecutive wakeup fetch cycles.
	FetchCooldown time.Duration `json:"fetch_cooldown,omitzero" doc:"Minimum delay between consecutive AgentCore wakeup fetch cycles (defaults to 5ms)"`
	// EventPreflightTimeout covers the entire startup check, including the disabled path.
	EventPreflightTimeout time.Duration `json:"event_preflight_timeout,omitzero" doc:"Total startup budget for event checks, including all pages and disable checks (trial default 60s; must be > 0). Review against data volume and probe limits before production."`
	// DrainTimeout bounds the single shared shutdown deadline for stopping wakeup intake, soft-draining active turns, and handing off remaining turns.
	DrainTimeout time.Duration `json:"drain_timeout,omitzero" doc:"Single shared shutdown deadline for stopping AgentCore wakeup intake, soft-draining active turns, and handing off remaining turns (defaults to 15s)"`
	// Only an omitted reserve may be shortened to fit the drain budget.
	TurnHandoffTimeout *time.Duration `json:"turn_handoff_timeout,omitzero" doc:"Time reserved for handing off remaining active turns during shutdown (defaults to the smaller of 5s and drain_timeout; must be > 0 and <= drain_timeout)"`
}

// AllInOneAgentWorkerConfig configures the optional embedded AgentCore wakeup worker in single-binary deployments.
type AllInOneAgentWorkerConfig struct {
	// Enabled opts in to running the isolated AgentCore wakeup worker inside the all-in-one binary (defaults to false).
	Enabled bool `json:"enabled,omitzero" doc:"Enable the isolated AgentCore session wakeup worker inside the single-binary process (defaults to false; requires redis.addrs when enabled)"`
	AgentWorkerSettings
}

// AgentWorkerConfig is the least-privilege startup configuration for dedicated AgentCore wakeup worker processes.
type AgentWorkerConfig struct {
	WorkspaceOperations clientconnector.ClientConfig `json:"workspace_operations,omitzero" doc:"Dedicated connector for workspace operations; required outside development"`
	AgentMediaStorage   storage.StoreConfig          `json:"agent_media_storage,omitzero" doc:"Private chat attachment storage shared with the API and connector; omit for inline attachments"`
	Env                 string                       `json:"env" doc:"Lowercase deployment environment name (^[a-z][a-z0-9_-]{1,31}$); dev modes: dev, development, local, test"`
	CellID              string                       `json:"cell_id,omitzero" doc:"Optional share-nothing deployment cell identifier (empty for standalone OSS)"`
	Security            SecurityConfig               `json:"security,omitzero" doc:"Master secret HKDF derivation and transport TLS policy configuration"`
	Telemetry           telemetry.Config             `json:"telemetry" doc:"Structured logging and OpenTelemetry tracing configuration"`
	Diagnostics         httpkit.DiagnosticsConfig    `json:"diagnostics,omitzero" doc:"Optional fail-closed runtime diagnostics listener configuration (loopback-only pprof)"`
	ProbeHTTP           httpkit.ServerConfig         `json:"probe_http" doc:"Kubernetes /healthz and /readyz HTTP probe listener (:18091)"`
	DB                  db.PoolConfig                `json:"db" doc:"Dedicated PostgreSQL connection pool (role_worker) for AgentCore session wakeups and turn execution"`
	Redis               redis.Config                 `json:"redis" doc:"Required Redis/Valkey multiplexed client configuration for AgentCore turn control and lease state"`
	AgentWorker         AgentWorkerSettings          `json:"agent_worker" doc:"Isolated AgentCore River wakeup concurrency, timeout, polling, and drain configuration (fixed agentcore_jobs schema)"`
	AgentEvents         AgentEventsConfig            `json:"agent_events,omitzero" doc:"Optional dedicated PostgreSQL 18 cluster configuration for dynamic AgentSession events (defaults to enabled=false)"`
	LLMRequests         agentsession.Config          `json:"llm_requests,omitzero" doc:"Tenant-scoped LLM provider secret encryption and outbound streaming wire configuration"`
}

// AgentWorkerDeps carries live runtime handles injected by dedicated agent-worker or all-in-one entrypoints.
type AgentWorkerDeps struct {
	WorkspaceOperations    sessionpub.WorkspaceOperations
	WorkspaceConnectIssuer sessionpub.WorkspaceConnectIssuer
	AgentMediaStorage      storage.Store
	ACPBridge              sessionpub.ACPBridge
	Pool                   *db.Pool
	AgentEventsPool        *db.Pool
	ScanTimersAsOwner      bool
	// AuthorizeSchedule optionally overrides background membership verification for due schedules.
	// When nil and Pool is configured, AssembleAgentWorker verifies active tenant membership via IAM.
	AuthorizeSchedule func(ctx context.Context, tenant, owner, conversation uuid.UUID) error
	Redis             *redis.Client
	Logger            *slog.Logger
	MeterProvider     metric.MeterProvider
	TracerProvider    trace.TracerProvider
	Now               func() time.Time
	Extension         sessionspi.Extension
}

// AgentWorkerAssembly holds the isolated AgentCore worker module, River base settings, and closable container.
type AgentWorkerAssembly struct {
	AgentSession *agentsession.Module
	workerCfg    jobs.WorkerConfig
	container    *app.Container
	drain        *jobs.DrainStop
}

// DefaultAgentWorkerSettings returns fail-safe polling, drain, and isolated wakeup queue defaults.
func DefaultAgentWorkerSettings() AgentWorkerSettings {
	def := agentsession.DefaultWakeupConfig()
	return AgentWorkerSettings{
		WakeupRiverSchema:     def.WakeupRiverSchema,
		WakeupWorkers:         def.WakeupWorkers,
		MaxActiveTurns:        def.MaxActiveTurns,
		WakeupTimeout:         def.WakeupTimeout,
		FetchPollInterval:     defaultAgentWorkerFetchPollInterval,
		FetchCooldown:         defaultAgentWorkerFetchCooldown,
		EventPreflightTimeout: time.Minute,
		DrainTimeout:          jobs.DefaultWorkerConfig().DrainTimeout,
	}
}

// DefaultAllInOneAgentWorkerConfig returns fail-closed embedded AgentCore worker defaults (Enabled=false).
func DefaultAllInOneAgentWorkerConfig() AllInOneAgentWorkerConfig {
	return AllInOneAgentWorkerConfig{
		Enabled:             false,
		AgentWorkerSettings: DefaultAgentWorkerSettings(),
	}
}

// DefaultAgentWorkerConfig returns fail-closed defaults for dedicated AgentCore wakeup worker processes.
func DefaultAgentWorkerConfig() AgentWorkerConfig {
	redisCfg := redis.DefaultConfig()
	redisCfg.Addrs = nil
	redisCfg.KeyPrefix = defaultRedisKeyPrefix

	return AgentWorkerConfig{
		Env:               "",
		CellID:            "",
		Security:          DefaultSecurityConfig(),
		Telemetry:         telemetry.DefaultConfig(agentWorkerServiceName),
		Diagnostics:       httpkit.DefaultDiagnosticsConfig(),
		ProbeHTTP:         httpkit.DefaultServerConfig(defaultAgentWorkerProbeAddr),
		DB:                db.DefaultPoolConfig(),
		Redis:             redisCfg,
		AgentWorker:       DefaultAgentWorkerSettings(),
		AgentMediaStorage: storage.DefaultStoreConfig(),
		AgentEvents:       DefaultAgentEventsConfig(),
		LLMRequests:       agentsession.DefaultConfig(),
	}
}

// WakeupConfig leaves an omitted attempt budget at zero for agentsession.New to resolve.
func (c AgentWorkerSettings) WakeupConfig() agentsession.WakeupConfig {
	wakeup := agentsession.WakeupConfig{
		WakeupRiverSchema:  c.WakeupRiverSchema,
		WakeupWorkers:      c.WakeupWorkers,
		MaxActiveTurns:     c.MaxActiveTurns,
		WakeupTimeout:      c.WakeupTimeout,
		TurnHandoffTimeout: agentsession.DefaultWakeupConfig().TurnHandoffTimeout,
	}
	if c.WakeupMaxAttempts != nil {
		wakeup.WakeupMaxAttempts = *c.WakeupMaxAttempts
	}
	if c.TurnHandoffTimeout != nil {
		wakeup.TurnHandoffTimeout = *c.TurnHandoffTimeout
	} else if c.DrainTimeout > 0 {
		wakeup.TurnHandoffTimeout = min(wakeup.TurnHandoffTimeout, c.DrainTimeout)
	}
	return wakeup
}

// Validate enforces isolated wakeup schema, concurrency, timeout, polling, and drain bounds.
func (c AgentWorkerSettings) Validate() error {
	return c.validate(0)
}

// ToBaseWorkerConfig builds the River polling and drain base config for agentsession.Module.StartWakeupWorker.
func (c AgentWorkerSettings) ToBaseWorkerConfig(logger *slog.Logger, mp metric.MeterProvider, tp trace.TracerProvider) jobs.WorkerConfig {
	base := jobs.DefaultWorkerConfig()
	if c.FetchPollInterval > 0 {
		base.FetchPollInterval = c.FetchPollInterval
	}
	if c.FetchCooldown >= 0 {
		base.FetchCooldown = c.FetchCooldown
	}
	if c.DrainTimeout > 0 {
		base.DrainTimeout = c.DrainTimeout
	}
	base.Logger = logger
	base.MeterProvider = mp
	base.TracerProvider = tp
	return base
}

func (c AgentWorkerSettings) validate(producerAttempts int) error {
	wakeup := c.WakeupConfig()
	conflict := validateWakeupAttemptConflict(producerAttempts, wakeup.WakeupMaxAttempts)
	if c.WakeupMaxAttempts == nil {
		wakeup.WakeupMaxAttempts = sessionpub.DefaultWakeupMaxAttempts
	}
	errs := []error{wakeup.Validate(), conflict}
	if c.FetchPollInterval <= 0 {
		errs = append(errs, errors.New("agent_worker.fetch_poll_interval must be > 0"))
	}
	if c.FetchCooldown < 0 {
		errs = append(errs, errors.New("agent_worker.fetch_cooldown must be >= 0"))
	}
	if c.EventPreflightTimeout <= 0 {
		errs = append(errs, errors.New("agent_worker.event_preflight_timeout must be > 0"))
	}
	if c.DrainTimeout <= 0 {
		errs = append(errs, errors.New("agent_worker.drain_timeout must be > 0"))
	} else if wakeup.TurnHandoffTimeout > c.DrainTimeout {
		errs = append(errs, errors.New("agent_worker.turn_handoff_timeout must be <= agent_worker.drain_timeout"))
	}
	return errors.Join(errs...)
}

func validateWakeupAttemptConflict(llm, worker int) error {
	if llm > 0 && worker > 0 && llm != worker {
		return fmt.Errorf("agent_worker.wakeup_max_attempts (%d) must match llm_requests.wakeup_max_attempts (%d)", worker, llm)
	}
	return nil
}

// IsDevEnv reports whether c.Env is an explicit local development or test environment.
func (c AgentWorkerConfig) IsDevEnv() bool {
	return IsDevEnv(c.Env)
}

// ResolveSecurityDefaults derives omitted llm_requests.secret_encryption_key via HKDF-SHA256 from Security.SecretKey.
func (c AgentWorkerConfig) ResolveSecurityDefaults() (AgentWorkerConfig, error) {
	resolved, _, err := c.resolveSecurityDefaultsWithDerived()
	return resolved, err
}

// Validate enforces all startup invariants for a dedicated AgentCore wakeup worker process.
func (c AgentWorkerConfig) Validate() error {
	isDev := c.IsDevEnv()
	allowPrivate := c.Security.IsPrivateNetwork()
	strictTLS := !isDev && !allowPrivate
	resolved, resolveErr := c.ResolveSecurityDefaults()

	errs := []error{
		validateEnvAndCell(c.Env, c.CellID),
		c.Security.ValidateEnv(c.Env, isDev),
		resolveErr,
		c.Telemetry.Validate(),
		c.Diagnostics.ValidateEnv(isDev),
		c.ProbeHTTP.Validate(),
		c.DB.Validate(),
		c.Redis.ValidateOptionalEnv(isDev, strictTLS),
		c.AgentWorker.validate(c.LLMRequests.WakeupMaxAttempts),
		c.WorkspaceOperations.Validate(isDev),
		validateAgentMediaStorage(c.AgentMediaStorage, c.Env, c.Security),
		c.AgentEvents.ValidateEnv(c.Env, isDev, strictTLS),
		db.ValidateDistinctPostgresDSNs("db.dsn", c.DB.DSN, "agent_events.db.dsn", c.AgentEvents.DB.DSN),
		validateSlotPoolHeadroom(isDev, "db.max_conns", c.DB.MaxConns, false, c.AgentWorker.WakeupConfig().WorkerSlots(c.AgentEvents.Enabled)),
		resolved.LLMRequests.ValidateWithOptions(agentsession.ValidateOptions{
			IsDev:            isDev,
			AllowPrivateHTTP: allowPrivate,
		}),
	}
	if !c.Redis.Enabled() {
		errs = append(errs, errAgentWorkerRedisRequired)
	}
	if !isDev {
		errs = append(errs, ValidateNonDevPostgresDSN(c.Env, strictTLS, "db.dsn", c.DB.DSN)...)
	}
	return errors.Join(errs...)
}

// PreflightEvents returns a verified events pool or the single-DSN timer mode.
// No worker resources are handed off until the whole startup check succeeds.
func (c AgentWorkerConfig) PreflightEvents(
	parent context.Context, primary *db.Pool, singleDSN bool, logger *slog.Logger,
	open func(context.Context, db.PoolConfig) (*db.Pool, error),
) (*db.Pool, bool, error) {
	var pool *db.Pool
	var openEvents func(context.Context) (agentsession.AgentEventsMaintenance, error)
	if open != nil {
		hardened := ApplyAgentEventsPoolHardening(c.AgentEvents.DB, c.Env)
		openEvents = func(ctx context.Context) (agentsession.AgentEventsMaintenance, error) {
			opened, err := open(ctx, hardened)
			if err != nil {
				return agentsession.AgentEventsMaintenance{}, err
			}
			pool = opened
			return agentsession.NewAgentEventsMaintenance(primary, opened), nil
		}
	}
	owner, err := agentsession.NewAgentEventsMaintenance(primary, nil).RunStartupPreflight(parent, agentsession.StartupEventPreflightOptions{
		Timeout:    c.AgentWorker.EventPreflightTimeout,
		Enabled:    c.AgentEvents.Enabled,
		SingleDSN:  singleDSN,
		Logger:     logger,
		OpenEvents: openEvents,
	})
	if err != nil {
		if pool != nil {
			pool.Close()
		}
		return nil, false, err
	}
	return pool, owner, nil
}

func (c AgentWorkerConfig) resolveSecurityDefaultsWithDerived() (AgentWorkerConfig, []string, error) {
	llmCfg, derivedKeys, err := deriveLLMRequestsSecretKey(c.Security, c.LLMRequests)
	if err != nil {
		return c, nil, err
	}
	c.LLMRequests = llmCfg
	return c, derivedKeys, nil
}

// AssembleAgentWorker constructs an isolated AgentCore session worker assembly with its own
// isolated-schema River wakeup enqueuer and module container.
func AssembleAgentWorker(cfg AgentWorkerConfig, deps AgentWorkerDeps) (*AgentWorkerAssembly, error) {
	resolvedCfg, derivedKeys, err := cfg.resolveSecurityDefaultsWithDerived()
	if err != nil {
		return nil, err
	}
	logDerivedSecurityKeys(deps.Logger, "agent_worker", derivedKeys)

	if gucErr := registerAgentWorkerPoolGUCs(deps); gucErr != nil {
		return nil, gucErr
	}

	if err = deps.wireWorkspace(resolvedCfg); err != nil {
		return nil, fmt.Errorf("bootstrap: configure client connector: %w", err)
	}
	container := app.NewContainer(app.WithLogger(deps.Logger))
	var closeMedia func() error
	deps.AgentMediaStorage, closeMedia, err = resolveAgentMediaStorage(resolvedCfg.AgentMediaStorage, resolvedCfg.Env, resolvedCfg.Security, deps.AgentMediaStorage, deps.MeterProvider, deps.TracerProvider)
	if err != nil {
		return nil, err
	}
	if closeMedia != nil {
		container.Add(closerFunc(closeMedia))
	}
	var agentEventsPool *db.Pool
	if resolvedCfg.AgentEvents.Enabled {
		agentEventsPool = deps.AgentEventsPool
	}
	authorizeSchedule := deps.AuthorizeSchedule
	if authorizeSchedule == nil && deps.Pool != nil {
		authorizeSchedule = defaultScheduleAuthorizer(deps.Pool, deps.Logger, deps.Now)
	}
	sessionMod, err := assembleAgentSession(resolvedCfg.LLMRequests, agentsession.Dependencies{
		WorkspaceOperations:    deps.WorkspaceOperations,
		WorkspaceConnectIssuer: deps.WorkspaceConnectIssuer,
		MediaStorage:           deps.AgentMediaStorage,
		ACPBridge:              deps.ACPBridge,
		Pool:                   deps.Pool,
		AgentEventsPool:        agentEventsPool,
		ScanTimersAsOwner:      deps.ScanTimersAsOwner,
		AuthorizeSchedule:      authorizeSchedule,
		AcceptNewDynamicWaits:  resolvedCfg.AgentEvents.AcceptNewDynamicWaits,
		Redis:                  deps.Redis,
		MeterProvider:          deps.MeterProvider,
		TracerProvider:         deps.TracerProvider,
		Logger:                 deps.Logger,
		Now:                    deps.Now,
		Extension:              deps.Extension,
	}, &resolvedCfg.AgentWorker, false)
	if err != nil {
		return nil, errors.Join(err, container.Close())
	}

	container.Add(sessionMod)

	return &AgentWorkerAssembly{
		AgentSession: sessionMod,
		workerCfg:    resolvedCfg.AgentWorker.ToBaseWorkerConfig(deps.Logger, deps.MeterProvider, deps.TracerProvider),
		container:    container,
	}, nil
}

func registerAgentWorkerPoolGUCs(deps AgentWorkerDeps) error {
	if deps.Pool != nil {
		if gucErr := deps.Pool.RegisterExtraResetGUCs(DefaultExtraResetGUCs()...); gucErr != nil {
			return fmt.Errorf("bootstrap: register OSS extra reset GUCs on agent worker pool: %w", gucErr)
		}
	}
	if deps.AgentEventsPool != nil {
		if gucErr := deps.AgentEventsPool.RegisterExtraResetGUCs(DefaultExtraResetGUCs()...); gucErr != nil {
			return fmt.Errorf("bootstrap: register OSS extra reset GUCs on agent events pool: %w", gucErr)
		}
	}
	return nil
}

func (deps *AgentWorkerDeps) wireWorkspace(cfg AgentWorkerConfig) error {
	if deps.WorkspaceOperations != nil {
		if cfg.WorkspaceOperations != (clientconnector.ClientConfig{}) {
			return errors.New("bootstrap: cannot combine local and remote workspace operations")
		}
		return nil
	}
	client, err := cfg.WorkspaceOperations.Open(cfg.IsDevEnv())
	if err != nil || client == nil {
		return err
	}
	deps.WorkspaceOperations = client
	if deps.WorkspaceConnectIssuer == nil {
		deps.WorkspaceConnectIssuer = client.IssueConnectCommand
	}
	if deps.ACPBridge == nil {
		deps.ACPBridge = client
	}
	return nil
}

func defaultScheduleAuthorizer(pool *db.Pool, logger *slog.Logger, now func() time.Time) func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
	iamMod := iam.New(iam.Config{}, iam.Dependencies{
		Pool:   pool,
		Logger: logger,
		Now:    now,
	})
	return agentsession.NewScheduleMemberAuthorizer(iamMod)
}

// Start launches the isolated AgentCore River wakeup client and turn runner.
func (a *AgentWorkerAssembly) Start(ctx context.Context) (*jobs.DrainStop, error) {
	if a == nil || a.AgentSession == nil {
		return nil, errors.New("bootstrap: agent worker assembly is nil")
	}
	stopWorker, err := a.AgentSession.StartWakeupWorkerRunner(ctx, a.workerCfg)
	if err != nil {
		return nil, err
	}
	if a.workerCfg.Logger != nil {
		wakeup := a.AgentSession.WakeupConfig()
		a.workerCfg.Logger.InfoContext(ctx, "agent_worker_started",
			slog.String("wakeup_river_schema", wakeup.WakeupRiverSchema),
			slog.Int("wakeup_workers", wakeup.WakeupWorkers),
		)
	}
	a.drain = jobs.NewDrainStopWithTimeout(stopWorker, a.workerCfg.DrainTimeout, a.workerCfg.Logger)
	return a.drain, nil
}

// StartWithWatchdog starts the embedded consumer before the producer. Both stop
// in reverse order within the worker's single drain budget.
func (a *AgentWorkerAssembly) StartWithWatchdog(ctx context.Context, wd *AgentWatchdogAssembly) (*jobs.DrainStop, error) {
	if a == nil || a.AgentSession == nil || wd == nil || !wd.Watchdog.Configured() {
		return nil, errors.New("bootstrap: embedded agent worker and watchdog must both be configured")
	}
	wakeups := a.AgentSession.WakeupConfig()
	if wakeups.WakeupRiverSchema != sessionpub.DefaultWakeupRiverSchema {
		return nil, errors.New("bootstrap: embedded agent worker and watchdog require the same wakeup schema")
	}
	stopWorker, err := a.AgentSession.StartWakeupWorkerRunner(ctx, a.workerCfg)
	if err != nil {
		return nil, err
	}
	if err := wd.Watchdog.StartRunner(ctx); err != nil {
		return nil, errors.Join(err, stopWorker(context.WithoutCancel(ctx)))
	}
	if logger := a.workerCfg.Logger; logger != nil {
		logger.InfoContext(ctx, "agent_worker_started", slog.String("wakeup_river_schema", wakeups.WakeupRiverSchema), slog.Int("wakeup_workers", wakeups.WakeupWorkers))
		logger.InfoContext(ctx, "agent_watchdog_started")
	}
	a.drain = agentsession.NewOrderedAgentDrainStop(wd.Watchdog.Stop, stopWorker, a.workerCfg.DrainTimeout, a.workerCfg.Logger)
	return a.drain, nil
}

// Close releases all agent worker assembly-owned resources in LIFO order.
func (a *AgentWorkerAssembly) Close() error {
	if a == nil || a.container == nil {
		return nil
	}
	// A caller's Wait can expire before the ordered stop reaches the worker.
	// Join that same drain before closing the container, without extending it.
	_ = a.drain.Wait(context.Background())
	return a.container.Close()
}
