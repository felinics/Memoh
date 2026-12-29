package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	defaultAgentWatchdogProbeAddr  = ":18092"
	agentWatchdogServiceName       = "memoh-agent-watchdog"
	defaultAgentWatchdogDBMaxConns = 4
)

var errAgentWatchdogRedisRequired = errors.New("agent_watchdog requires non-empty redis.addrs")

// AgentWatchdogSettings configures recovery and graceful shutdown.
type AgentWatchdogSettings struct {
	agentsession.WatchdogConfig
	DrainTimeout time.Duration `json:"drain_timeout,omitzero" doc:"Shutdown deadline for stopping recovery sweeps (defaults to 15s)"`
}

// AgentWatchdogSecurity accepts only transport policy, never application keys.
type AgentWatchdogSecurity struct {
	TransportMode string `json:"transport_mode,omitzero" schema:"enum=strict_tls|private_network" doc:"Transport TLS policy for PostgreSQL and Redis (defaults to strict_tls)"`
}

// AgentWatchdogConfig is the least-privilege startup configuration for dedicated
// AgentCore recovery Watchdog processes. It excludes LLM encryption keys, outbound
// streaming HTTP wires, River worker consumer slots, and public/admin HTTP listeners.
type AgentWatchdogConfig struct {
	Env           string                    `json:"env" doc:"Lowercase deployment environment name (^[a-z][a-z0-9_-]{1,31}$); dev modes: dev, development, local, test"`
	CellID        string                    `json:"cell_id,omitzero" doc:"Optional share-nothing deployment cell identifier (empty for standalone OSS)"`
	Security      AgentWatchdogSecurity     `json:"security,omitzero" doc:"Transport TLS policy configuration"`
	Telemetry     telemetry.Config          `json:"telemetry" doc:"Structured logging and OpenTelemetry tracing configuration"`
	Diagnostics   httpkit.DiagnosticsConfig `json:"diagnostics,omitzero" doc:"Optional fail-closed runtime diagnostics listener configuration (loopback-only pprof)"`
	ProbeHTTP     httpkit.ServerConfig      `json:"probe_http" doc:"Kubernetes /healthz and /readyz HTTP probe listener (:18092)"`
	DB            db.PoolConfig             `json:"db" doc:"Dedicated PostgreSQL pool (role_worker) for tenant-scoped recovery and River wakeup enqueue"`
	Redis         redis.Config              `json:"redis" doc:"Required Redis/Valkey client for 256-bucket recovery sweeps and per-session claims"`
	AgentWatchdog AgentWatchdogSettings     `json:"agent_watchdog" doc:"Recovery cadence, backoff, probe and claim durations, wakeup attempts and shutdown deadline (fixed agentcore_jobs schema)"`
}

// AgentWatchdogDeps supplies the same minimal handles in dedicated and embedded processes.
type AgentWatchdogDeps struct {
	Pool          *db.Pool
	Redis         *redis.Client
	Logger        *slog.Logger
	MeterProvider metric.MeterProvider
	Now           func() time.Time
}

// AgentWatchdogAssembly binds the recovery module to the standalone drain budget.
type AgentWatchdogAssembly struct {
	Watchdog     *agentsession.WatchdogModule
	drainTimeout time.Duration
}

// EffectiveTransportMode uses the same fail-closed default as other processes.
func (c AgentWatchdogSecurity) EffectiveTransportMode() string {
	return SecurityConfig{TransportMode: c.TransportMode}.EffectiveTransportMode()
}

// DefaultAgentWatchdogSettings returns recovery and drain defaults.
func DefaultAgentWatchdogSettings() AgentWatchdogSettings {
	return AgentWatchdogSettings{
		WatchdogConfig: agentsession.DefaultWatchdogConfig(),
		DrainTimeout:   jobs.DefaultWorkerConfig().DrainTimeout,
	}
}

// DefaultAgentWatchdogConfig returns fail-closed least-privilege defaults for dedicated
// AgentCore Watchdog processes.
func DefaultAgentWatchdogConfig() AgentWatchdogConfig {
	dbCfg := db.DefaultPoolConfig()
	dbCfg.MaxConns = defaultAgentWatchdogDBMaxConns
	if dbCfg.MinConns > dbCfg.MaxConns {
		dbCfg.MinConns = dbCfg.MaxConns
	}
	redisCfg := redis.DefaultConfig()
	redisCfg.Addrs = nil
	redisCfg.KeyPrefix = defaultRedisKeyPrefix

	return AgentWatchdogConfig{
		Env:           "",
		CellID:        "",
		Security:      AgentWatchdogSecurity{TransportMode: TransportModeStrictTLS},
		Telemetry:     telemetry.DefaultConfig(agentWatchdogServiceName),
		Diagnostics:   httpkit.DefaultDiagnosticsConfig(),
		ProbeHTTP:     httpkit.DefaultServerConfig(defaultAgentWatchdogProbeAddr),
		DB:            dbCfg,
		Redis:         redisCfg,
		AgentWatchdog: DefaultAgentWatchdogSettings(),
	}
}

// Validate enforces recovery and shutdown bounds.
func (c AgentWatchdogSettings) Validate() error {
	var errs []error
	if err := c.WatchdogConfig.Validate(); err != nil {
		errs = append(errs, err)
	}
	if c.DrainTimeout <= 0 {
		errs = append(errs, errors.New("agent_watchdog.drain_timeout must be > 0"))
	}
	return errors.Join(errs...)
}

// IsDevEnv reports whether c.Env is an explicit local development or test environment.
func (c AgentWatchdogConfig) IsDevEnv() bool {
	return IsDevEnv(c.Env)
}

// Validate enforces all startup invariants for a dedicated AgentCore recovery Watchdog process.
func (c AgentWatchdogConfig) Validate() error {
	isDev := c.IsDevEnv()
	security := SecurityConfig{TransportMode: c.Security.TransportMode}
	strictTLS := !isDev && !security.IsPrivateNetwork()

	errs := []error{
		validateEnvAndCell(c.Env, c.CellID),
		security.ValidateEnv(c.Env, isDev),
		c.Telemetry.Validate(),
		c.Diagnostics.ValidateEnv(isDev),
		c.ProbeHTTP.Validate(),
		c.DB.Validate(),
		c.Redis.ValidateOptionalEnv(isDev, strictTLS),
		c.AgentWatchdog.Validate(),
	}
	if !c.Redis.Enabled() {
		errs = append(errs, errAgentWatchdogRedisRequired)
	}
	if !isDev {
		errs = append(errs, ValidateNonDevPostgresDSN(c.Env, strictTLS, "db.dsn", c.DB.DSN)...)
	}
	return errors.Join(errs...)
}

// AssembleAgentWatchdog constructs a least-privilege AgentCore Watchdog assembly with an
// enqueue-only isolated-schema River client and zero Runner or LLM provider wiring.
func AssembleAgentWatchdog(cfg AgentWatchdogConfig, deps AgentWatchdogDeps) (*AgentWatchdogAssembly, error) {
	if deps.Pool != nil {
		if gucErr := deps.Pool.RegisterExtraResetGUCs(DefaultExtraResetGUCs()...); gucErr != nil {
			return nil, fmt.Errorf("bootstrap: register OSS extra reset GUCs on agent watchdog pool: %w", gucErr)
		}
	}

	wdMod, err := agentsession.NewWatchdog(cfg.AgentWatchdog.WatchdogConfig, deps.Pool, agentsession.WatchdogDependencies{
		Redis:         deps.Redis,
		Logger:        deps.Logger,
		MeterProvider: deps.MeterProvider,
		Now:           deps.Now,
	})
	if err != nil {
		return nil, fmt.Errorf("bootstrap: assemble agent watchdog module: %w", err)
	}

	return &AgentWatchdogAssembly{
		Watchdog:     wdMod,
		drainTimeout: cfg.AgentWatchdog.DrainTimeout,
	}, nil
}

// Start launches the standalone watchdog's recovery index loop.
func (a *AgentWatchdogAssembly) Start(ctx context.Context) (*jobs.DrainStop, error) {
	if a == nil || a.Watchdog == nil {
		return nil, errors.New("bootstrap: agent watchdog assembly is nil")
	}
	return a.Watchdog.Start(ctx, a.drainTimeout)
}

// Close stops recovery without closing the caller's database or Redis handles.
func (a *AgentWatchdogAssembly) Close() error {
	if a == nil {
		return nil
	}
	return a.Watchdog.Close()
}
