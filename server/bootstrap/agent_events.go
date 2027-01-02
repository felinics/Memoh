package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	defaultTenantEventsPreflightTimeout = 30 * time.Second
	primaryDBDSNLabel                   = "db.dsn"
)

var (
	errAgentEventsDSNRequired          = errors.New("agent_events.db.dsn is required when agent_events.enabled is true")
	errAgentEventsDrainPrimaryRequired = errors.New("primary worker database DSN (agent_worker_db.dsn, worker_db.dsn, or db.dsn) is required to drain agent_events")
	errAgentEventsDrainEventsRequired  = errors.New("agent_events.db.dsn is required to drain agent_events")
	errAgentEventsMigratorDSNRequired  = errors.New("agent_events_migrator.dsn is required when agent_events.enabled is true")
	errAgentEventsAcceptWithoutEnabled = errors.New("agent_events.accept_new_dynamic_waits cannot be true when agent_events.enabled is false")
	errAgentEventsRequiresAgentWorker  = errors.New("agent_events.enabled requires agent_worker.enabled to be true")
)

// AgentEventsConfig configures the dedicated PostgreSQL 18 database (on a separate cluster or as a
// distinct database on the same PostgreSQL instance) for dynamic AgentSession events.
type AgentEventsConfig struct {
	// Enabled activates the dedicated AgentSession dynamic event database (defaults to false).
	Enabled bool `json:"enabled,omitzero" doc:"Enable the dedicated AgentSession dynamic event database (defaults to false; requires agent_events.db.dsn when enabled)"`
	// AcceptNewDynamicWaits controls admission of new dynamic waits independently from keeping the events pool alive.
	// Omit to inherit Enabled; set false alongside Enabled=true to drain existing dynamic waits before disabling the pool.
	AcceptNewDynamicWaits *bool `json:"accept_new_dynamic_waits,omitzero" doc:"Control admission of new dynamic await_event waits (omit to inherit enabled; set false with enabled=true for two-phase drain mode)"`
	// DB configures the least-privilege dedicated PostgreSQL pool for dynamic agent session events
	// (role_worker with role_system_ro switch capability on agent-worker; tenant-scoped role_app_tenant on split API and client-connector).
	DB db.PoolConfig `json:"db,omitzero" doc:"Dedicated PostgreSQL connection pool for dynamic agent session events (role_worker with role_system_ro on agent-worker; tenant-scoped role_app_tenant on split API and client-connector)"`
}

// AgentEventsMigrateConfig checks any supplied runtime targets before applying DDL.
type AgentEventsMigrateConfig struct {
	AgentEventsDrainConfig
	// AgentEventsMigrator configures Goose migration credentials and DDL timeouts for the dedicated events database.
	AgentEventsMigrator db.MigrateConfig `json:"agent_events_migrator" doc:"Dedicated PostgreSQL Goose migration configuration for the AgentSession events database"`
}

// AgentEventsDrainConfig holds minimal settings for running a zero-producer completion intent drain
// and disable-safety verification before disabling agent_events.
type AgentEventsDrainConfig struct {
	Env           string            `json:"env"`
	Security      SecurityConfig    `json:"security,omitzero"`
	DB            db.PoolConfig     `json:"db,omitzero"`
	WorkerDB      db.PoolConfig     `json:"worker_db,omitzero"`
	AgentWorkerDB db.PoolConfig     `json:"agent_worker_db,omitzero"`
	AgentEvents   AgentEventsConfig `json:"agent_events,omitzero"`
}

// DefaultAgentEventsConfig returns fail-closed defaults for the dedicated AgentSession events database.
func DefaultAgentEventsConfig() AgentEventsConfig {
	return AgentEventsConfig{
		Enabled: false,
		DB:      db.DefaultPoolConfig(),
	}
}

// DefaultAgentEventsMigrateConfig returns fail-closed defaults for standalone event-database migrations.
func DefaultAgentEventsMigrateConfig() AgentEventsMigrateConfig {
	return AgentEventsMigrateConfig{
		AgentEventsDrainConfig: DefaultAgentEventsDrainConfig(),
		AgentEventsMigrator:    db.DefaultMigrateConfig(),
	}
}

// DefaultAgentEventsDrainConfig returns fail-closed defaults for standalone zero-producer event draining.
func DefaultAgentEventsDrainConfig() AgentEventsDrainConfig {
	return AgentEventsDrainConfig{
		Env:           "",
		Security:      DefaultSecurityConfig(),
		DB:            db.DefaultPoolConfig(),
		WorkerDB:      db.DefaultPoolConfig(),
		AgentWorkerDB: db.DefaultPoolConfig(),
		AgentEvents:   DefaultAgentEventsConfig(),
	}
}

// EffectiveAcceptNewDynamicWaits reports whether new dynamic waits should be admitted under c.
// When AcceptNewDynamicWaits is nil it inherits c.Enabled; when Enabled is false it is always false.
func (c AgentEventsConfig) EffectiveAcceptNewDynamicWaits() bool {
	return c.Enabled && (c.AcceptNewDynamicWaits == nil || *c.AcceptNewDynamicWaits)
}

// ValidateEnv enforces drain-flag consistency, required DSN when enabled, pool bounds, and non-dev TLS/password hygiene.
func (c AgentEventsConfig) ValidateEnv(env string, isDev, strictTLS bool) error {
	var errs []error
	if !c.Enabled && c.AcceptNewDynamicWaits != nil && *c.AcceptNewDynamicWaits {
		errs = append(errs, errAgentEventsAcceptWithoutEnabled)
	}
	if c.Enabled && c.DB.DSN.IsEmpty() {
		errs = append(errs, errAgentEventsDSNRequired)
	}
	errs = append(errs, ValidateOptionalPool(env, isDev, strictTLS, "agent_events.db", c.DB)...)
	return errors.Join(errs...)
}

// Validate enforces environment, TLS transport policy, and dedicated event migrator DSN/timeout bounds.
func (c AgentEventsMigrateConfig) Validate() error {
	isDev := c.IsDevEnv()
	strictTLS := !isDev && !c.Security.IsPrivateNetwork()
	errs := []error{c.AgentEventsMigrator.Validate()}
	label, primary := c.EffectivePrimaryPool()
	errs = append(errs, db.ValidateDistinctPostgresDSNs(label, primary.DSN, "agent_events_migrator.dsn", c.AgentEventsMigrator.DSN))
	errs = append(errs, validateEnvAndCell(c.Env, ""), c.Security.ValidateEnv(c.Env, isDev),
		db.ValidateDistinctPostgresDSNs(label, primary.DSN, "agent_events.db.dsn", c.AgentEvents.DB.DSN),
		db.ValidateSamePostgresDatabaseName("agent_events.db.dsn", c.AgentEvents.DB.DSN, "agent_events_migrator.dsn", c.AgentEventsMigrator.DSN))
	errs = append(errs, ValidateOptionalPool(c.Env, isDev, strictTLS, strings.TrimSuffix(label, ".dsn"), primary)...)
	errs = append(errs, ValidateOptionalPool(c.Env, isDev, strictTLS, "agent_events.db", c.AgentEvents.DB)...)
	if !isDev {
		errs = append(errs, ValidateNonDevPostgresDSN(c.Env, strictTLS, "agent_events_migrator.dsn", c.AgentEventsMigrator.DSN)...)
	}
	return errors.Join(errs...)
}

// LoadAgentEventsMigrateConfig does not require unrelated service settings.
func LoadAgentEventsMigrateConfig(defaults AgentEventsMigrateConfig, yamlPaths []string, envPrefix string) (AgentEventsMigrateConfig, error) {
	return config.LoadTopLevelKeys(defaults, yamlPaths, envPrefix, "env", "security", "agent_events_migrator", "db", "worker_db", "agent_worker_db", "agent_events")
}

// Migrate checks configured targets without requiring worker write permissions.
func (c AgentEventsMigrateConfig) Migrate(ctx context.Context) error {
	_, primaryCfg := c.EffectivePrimaryPool()
	if !primaryCfg.DSN.IsEmpty() {
		primary := db.DefaultMigrateConfig()
		primary.DSN = primaryCfg.DSN
		primary.TLSAllowTLS12 = primaryCfg.TLSAllowTLS12
		if primaryCfg.ConnectTimeout > 0 {
			primary.ConnectTimeout = primaryCfg.ConnectTimeout
		}
		if err := agentsession.PreflightAgentEventsMigrationTarget(ctx, primary, c.AgentEventsMigrator); err != nil {
			return err
		}
	}
	if !c.AgentEvents.DB.DSN.IsEmpty() {
		if err := db.VerifySameMigrateAndRuntimeTarget(ctx, c.AgentEventsMigrator, c.AgentEvents.DB); err != nil {
			return fmt.Errorf("agent events migrator and runtime target mismatch: %w", err)
		}
	}
	return agentsession.RunAgentEventMigrations(ctx, c.AgentEventsMigrator)
}

// IsDevEnv reports whether c.Env is an explicit local development or test environment.
func (c AgentEventsDrainConfig) IsDevEnv() bool {
	return IsDevEnv(c.Env)
}

// EffectivePrimaryPool returns the worker-capable primary pool configuration (preferring
// agent_worker_db, then worker_db, then db) along with its configuration field label.
func (c AgentEventsDrainConfig) EffectivePrimaryPool() (string, db.PoolConfig) {
	if !c.AgentWorkerDB.DSN.IsEmpty() {
		return "agent_worker_db.dsn", c.AgentWorkerDB
	}
	if !c.WorkerDB.DSN.IsEmpty() {
		return "worker_db.dsn", c.WorkerDB
	}
	return primaryDBDSNLabel, c.DB
}

// Validate enforces environment, TLS transport policy, required primary/events DSNs, and distinct database isolation.
func (c AgentEventsDrainConfig) Validate() error {
	isDev := c.IsDevEnv()
	strictTLS := !isDev && !c.Security.IsPrivateNetwork()
	errs := []error{
		validateEnvAndCell(c.Env, ""),
		c.Security.ValidateEnv(c.Env, isDev),
	}
	primaryLabel, primaryCfg := c.EffectivePrimaryPool()
	if primaryCfg.DSN.IsEmpty() {
		errs = append(errs, errAgentEventsDrainPrimaryRequired)
	}
	errs = append(errs, ValidateOptionalPool(c.Env, isDev, strictTLS, strings.TrimSuffix(primaryLabel, ".dsn"), primaryCfg)...)
	if c.AgentEvents.DB.DSN.IsEmpty() {
		errs = append(errs, errAgentEventsDrainEventsRequired)
	}
	errs = append(errs, ValidateOptionalPool(c.Env, isDev, strictTLS, "agent_events.db", c.AgentEvents.DB)...)
	errs = append(errs, db.ValidateDistinctPostgresDSNs(primaryLabel, primaryCfg.DSN, "agent_events.db.dsn", c.AgentEvents.DB.DSN))
	return errors.Join(errs...)
}

func (c AgentEventsDrainConfig) withWorkerPools(ctx context.Context, extra []string, run func(*db.Pool, *db.Pool) error) error {
	_, primaryCfg := c.EffectivePrimaryPool()
	primaryCfg = WithExtraResetGUCs(ApplyAgentEventsPoolHardening(primaryCfg, c.Env), extra...)
	eventsCfg := WithExtraResetGUCs(ApplyAgentEventsPoolHardening(c.AgentEvents.DB, c.Env), extra...)
	primaryCfg.PoolName = "agent_events_drain_primary"
	eventsCfg.PoolName = "agent_events_drain_events"
	primary, err := db.Open(ctx, primaryCfg)
	if err != nil {
		return fmt.Errorf("open primary pool for drain: %w", err)
	}
	defer primary.Close()
	events, err := db.Open(ctx, eventsCfg)
	if err != nil {
		return fmt.Errorf("open agent events pool for drain: %w", err)
	}
	defer events.Close()
	return run(primary, events)
}

// LoadAgentEventsDrainConfig loads only env, security, primary DB pools, and agent_events from YAML files
// and environment variables so maintenance drain commands do not require HTTP/OIDC/Redis settings.
func LoadAgentEventsDrainConfig(defaults AgentEventsDrainConfig, yamlPaths []string, envPrefix string) (AgentEventsDrainConfig, error) {
	return config.LoadTopLevelKeys(defaults, yamlPaths, envPrefix, "env", "security", "db", "worker_db", "agent_worker_db", "agent_events")
}

// DrainAgentEvents opens only the primary worker pool and dedicated events pool (starting zero
// Runner or River workers), verifies dual-DB preflight invariants, drains all remaining completion
// intents, and verifies that both databases are safe to disable agent_events.
func DrainAgentEvents(ctx context.Context, cfg AgentEventsDrainConfig, extraResetGUCs ...string) (agentsession.DrainAgentEventsReport, error) {
	if err := cfg.Validate(); err != nil {
		return agentsession.DrainAgentEventsReport{}, err
	}
	var report agentsession.DrainAgentEventsReport
	err := cfg.withWorkerPools(ctx, extraResetGUCs, func(primary, events *db.Pool) error {
		maint := agentsession.NewAgentEventsMaintenance(primary, events)
		if err := maint.PreflightDB(ctx); err != nil {
			return err
		}
		var drainErr error
		report, drainErr = maint.Drain(ctx)
		return drainErr
	})
	return report, err
}

// ApplyAgentEventsPoolHardening merges OSS core ExtraResetGUCs into cfg and enforces non-superuser,
// non-BYPASSRLS role verification in every non-dev deployment (regardless of tenancy mode).
func ApplyAgentEventsPoolHardening(cfg db.PoolConfig, env string) db.PoolConfig {
	cfg = WithExtraResetGUCs(cfg, ossExtraResetGUCs...)
	if !IsDevEnv(env) {
		cfg.RequireRLSNonSuperuser = true
	}
	return cfg
}

// ApplyTenantAgentEventsPoolHardening enforces tenant-only RLS hardening on the
// dedicated agent_events pool for split API and client-connector processes
// regardless of environment.
func ApplyTenantAgentEventsPoolHardening(cfg db.PoolConfig, env string) db.PoolConfig {
	cfg = ApplyAgentEventsPoolHardening(cfg, env)
	cfg.RequireRLSNonSuperuser = true
	return cfg
}

// PreflightTenantEvents opens and verifies the dedicated tenant-scoped
// agent_events pool for split API or client-connector processes when
// c.AgentEvents.Enabled is true. When disabled, it returns (nil, nil) without
// opening any network connections.
func (c APIConfig) PreflightTenantEvents(
	parent context.Context,
	primary *db.Pool,
	open func(context.Context, db.PoolConfig) (*db.Pool, error),
) (*db.Pool, error) {
	if !c.AgentEvents.Enabled {
		var disabled *db.Pool
		return disabled, nil
	}
	if open == nil {
		return nil, errors.New("bootstrap: tenant agent events pool opener is required")
	}
	ctx, cancel := context.WithTimeout(parent, defaultTenantEventsPreflightTimeout)
	defer cancel()
	hardened := ApplyTenantAgentEventsPoolHardening(c.AgentEvents.DB, c.Env)
	pool, err := open(ctx, hardened)
	if err != nil {
		return nil, err
	}
	if err := agentsession.NewAgentEventsMaintenance(primary, pool).PreflightTenantDB(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}
