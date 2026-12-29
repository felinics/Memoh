package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/db/agentevents"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	primaryAgentSessionsRelation = "public.agent_sessions"
	primaryIntentsRelation       = "public.agent_session_completion_intents"
	agentEventsTableRelation     = "public.pending_events"
	agentEventsWorkerRole        = "role_worker"
	agentEventsSystemReadRole    = "role_system_ro"
	sqlPrivilegeSelect           = "SELECT"

	// The system reader may inspect listeners only while the validated
	// metadata constraint depends on the expected validator.
	preflightSystemReadContractSQL = `
SELECT EXISTS (
    SELECT 1
    FROM pg_catalog.pg_constraint AS c
    JOIN pg_catalog.pg_depend AS d
      ON d.classid = 'pg_catalog.pg_constraint'::regclass AND d.objid = c.oid
    WHERE c.conrelid = 'public.pending_events'::regclass
      AND c.conname = 'chk_pending_events_listeners'
      AND c.contype = 'c' AND c.convalidated AND c.conenforced
      AND d.refclassid = 'pg_catalog.pg_proc'::regclass
      AND d.refobjid = pg_catalog.to_regprocedure(
          'public.pending_events_valid_listeners(jsonb,timestamptz,bigint,jsonb)')
) AND NOT EXISTS (
    SELECT tenant_id, event_id, occurred_at, deadline, completion_seq, listeners, created_at
    FROM public.pending_events WHERE false
)`
)

var (
	errAgentEventsDSNRequired          = errors.New("agent_events.db.dsn is required when agent_events.enabled is true")
	errAgentEventsDrainPrimaryRequired = errors.New("primary worker database DSN (agent_worker_db.dsn, worker_db.dsn, or db.dsn) is required to drain agent_events")
	errAgentEventsDrainEventsRequired  = errors.New("agent_events.db.dsn is required to drain agent_events")
	errAgentEventsMigratorDSNRequired  = errors.New("agent_events_migrator.dsn is required when agent_events.enabled is true")
	errAgentEventsAcceptWithoutEnabled = errors.New("agent_events.accept_new_dynamic_waits cannot be true when agent_events.enabled is false")
	errAgentEventsRequiresAgentWorker  = errors.New("agent_events.enabled requires agent_worker.enabled to be true")

	agentEventsRuntimeTablePrivileges = []string{sqlPrivilegeSelect, "INSERT", "UPDATE", "DELETE"}
)

// AgentEventsConfig configures the dedicated PostgreSQL 18 database (on a separate cluster or as a
// distinct database on the same PostgreSQL instance) for dynamic AgentSession events.
type AgentEventsConfig struct {
	// Enabled activates the dedicated AgentSession dynamic event database (defaults to false).
	Enabled bool `json:"enabled,omitzero" doc:"Enable the dedicated AgentSession dynamic event database (defaults to false; requires agent_events.db.dsn when enabled)"`
	// AcceptNewDynamicWaits controls admission of new dynamic waits independently from keeping the events pool alive.
	// Omit to inherit Enabled; set false alongside Enabled=true to drain existing dynamic waits before disabling the pool.
	AcceptNewDynamicWaits *bool `json:"accept_new_dynamic_waits,omitzero" doc:"Control admission of new dynamic await_event waits (omit to inherit enabled; set false with enabled=true for two-phase drain mode)"`
	// DB configures the least-privilege worker connection pool (role_worker with role_system_ro switch capability).
	DB db.PoolConfig `json:"db,omitzero" doc:"Dedicated PostgreSQL connection pool (role_worker with role_system_ro membership) for dynamic agent session events"`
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
	errs = append(errs, ValidateDistinctPostgresDSNs(label, primary.DSN, "agent_events_migrator.dsn", c.AgentEventsMigrator.DSN))
	errs = append(errs, validateEnvAndCell(c.Env, ""), c.Security.ValidateEnv(c.Env, isDev),
		ValidateDistinctPostgresDSNs(label, primary.DSN, "agent_events.db.dsn", c.AgentEvents.DB.DSN),
		ValidateSameEventDatabaseName("agent_events.db.dsn", c.AgentEvents.DB.DSN, "agent_events_migrator.dsn", c.AgentEventsMigrator.DSN))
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
		if err := PreflightAgentEventsMigrationTarget(ctx, primary, c.AgentEventsMigrator); err != nil {
			return err
		}
	}
	if !c.AgentEvents.DB.DSN.IsEmpty() {
		if err := db.VerifySameMigrateAndRuntimeTarget(ctx, c.AgentEventsMigrator, c.AgentEvents.DB); err != nil {
			return fmt.Errorf("agent events migrator and runtime target mismatch: %w", err)
		}
	}
	return RunAgentEventMigrations(ctx, c.AgentEventsMigrator)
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
	return "db.dsn", c.DB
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
	errs = append(errs, ValidateDistinctPostgresDSNs(primaryLabel, primaryCfg.DSN, "agent_events.db.dsn", c.AgentEvents.DB.DSN))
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
		if err := PreflightAgentEventsDB(ctx, primary, events); err != nil {
			return err
		}
		var drainErr error
		report, drainErr = agentsession.NewAgentEventsMaintenance(primary, events).Drain(ctx)
		return drainErr
	})
	return report, err
}

// PreflightAgentEventsMigrationTarget verifies BEFORE executing any DDL that the dedicated
// event migration target points to a distinct PostgreSQL database from primaryMig (either on
// a separate cluster or as a distinct non-empty database on the same PostgreSQL instance) and
// does not contain primary OLTP table public.agent_sessions.
func PreflightAgentEventsMigrationTarget(ctx context.Context, primaryMig, eventsMig db.MigrateConfig) error {
	if err := db.VerifyDistinctMigrateTargets(ctx, primaryMig, eventsMig, primaryAgentSessionsRelation); err != nil {
		return fmt.Errorf("bootstrap: agent events migration preflight failed: %w", err)
	}
	return nil
}

// PreflightAllInOneAgentEventsMigrationTarget verifies BEFORE executing any DDL in all-in-one
// deployments that:
//  1. eventsMig targets a distinct PostgreSQL database from primaryMig and lacks public.agent_sessions.
//  2. eventsMig and eventsRuntime target the exact same physical PostgreSQL cluster and current_database()
//     (never relying on database name string comparison alone).
func PreflightAllInOneAgentEventsMigrationTarget(
	ctx context.Context,
	primaryMig, eventsMig db.MigrateConfig,
	eventsRuntime db.PoolConfig,
) error {
	if err := PreflightAgentEventsMigrationTarget(ctx, primaryMig, eventsMig); err != nil {
		return err
	}
	if err := db.VerifySameMigrateAndRuntimeTarget(ctx, eventsMig, eventsRuntime); err != nil {
		return fmt.Errorf("bootstrap: agent events migrator and runtime target mismatch: %w", err)
	}
	return nil
}

// RunAgentEventMigrations applies the isolated Goose SQL migration stream for the dedicated
// AgentSession events PostgreSQL 18 database and grants least-privilege read access on
// public.goose_db_version (id, version_id, is_applied) to role_worker so standalone workers
// can verify the full required migration set at startup without migrator credentials.
func RunAgentEventMigrations(ctx context.Context, eventsMig db.MigrateConfig) error {
	hasPrimary, err := db.HasRelationMigrate(ctx, eventsMig, primaryAgentSessionsRelation)
	if err != nil {
		return fmt.Errorf("migrate agent events sql: preflight schema probe: %w", err)
	}
	if hasPrimary {
		return fmt.Errorf(
			"migrate agent events sql: target database contains primary table %s; verify agent_events_migrator.dsn points to the dedicated events database",
			primaryAgentSessionsRelation,
		)
	}
	if err := db.MigrateUp(ctx, eventsMig, agentevents.FS); err != nil {
		return fmt.Errorf("migrate agent events sql: %w", err)
	}
	if err := db.GrantGooseVersionReadOnly(ctx, eventsMig, agentEventsWorkerRole); err != nil {
		return fmt.Errorf("migrate agent events sql: grant worker goose history read: %w", err)
	}
	return nil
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

// ValidateDistinctPostgresDSNs parses both URI and keyword/value PostgreSQL DSNs offline (including
// all multi-host pgx Fallbacks) and rejects configurations where primary and events share any
// host:port endpoint with an empty or identical database name. Distinct non-empty database names
// on the same PostgreSQL instance and disjoint host:port clusters (even with the same database
// name) are both allowed.
func ValidateDistinctPostgresDSNs(primaryLabel string, primaryDSN config.Secret, eventsLabel string, eventsDSN config.Secret) error {
	primary, events := postgresTargets(primaryDSN, eventsDSN)
	if primary == nil {
		return nil
	}
	primaryDB := strings.TrimSpace(primary.Database)
	eventsDB := strings.TrimSpace(events.Database)
	eventHosts := postgresEndpoints(events)
	for _, host := range postgresEndpoints(primary) {
		if !slices.Contains(eventHosts, host) {
			continue
		}
		if primaryDB == "" || eventsDB == "" || primaryDB == eventsDB {
			return fmt.Errorf(
				"%s and %s must target distinct PostgreSQL databases (both resolve to %s with primary database %q and events database %q)",
				primaryLabel, eventsLabel, host, primaryDB, eventsDB,
			)
		}
	}
	return nil
}

// ValidateSameEventDatabaseName ensures that runtime and migrator DSNs for the dedicated events database
// target the same database name when both are configured.
func ValidateSameEventDatabaseName(runtimeLabel string, runtimeDSN config.Secret, migratorLabel string, migratorDSN config.Secret) error {
	runtime, migrator := postgresTargets(runtimeDSN, migratorDSN)
	if runtime == nil {
		return nil
	}
	a, b := strings.TrimSpace(runtime.Database), strings.TrimSpace(migrator.Database)
	if a != "" && b != "" && a != b {
		return fmt.Errorf("%s targets database %q while %s targets %q; both must target the same agent events database",
			runtimeLabel, a, migratorLabel, b)
	}
	return nil
}

// PreflightAgentEventsDB verifies isolation, schema, runtime privileges and watermarks without writes.
func PreflightAgentEventsDB(ctx context.Context, primary, events *db.Pool) error {
	return preflightAgentEventsDB(ctx, primary, events, nil)
}

func preflightAgentEventsDB(ctx context.Context, primary, events *db.Pool, stage func(string)) error {
	if err := verifyAgentEventsStores(ctx, primary, events); err != nil {
		return err
	}
	maintenance := agentsession.NewAgentEventsMaintenance(primary, events)
	maintenance.OnPreflightStage = stage
	if err := maintenance.VerifyWatermarks(ctx); err != nil {
		return fmt.Errorf("bootstrap: agent_events completion watermark preflight failed: %w", err)
	}
	return nil
}

func verifyAgentEventsStores(ctx context.Context, primaryPool, eventsPool *db.Pool) error {
	if primaryPool == nil || eventsPool == nil {
		return errors.New("bootstrap: primary and agent events pools are both required for preflight")
	}
	if err := db.VerifyDistinctDatabases(ctx, primaryPool, eventsPool); err != nil {
		return fmt.Errorf("bootstrap: agent events database isolation preflight failed: %w", err)
	}

	if err := verifyAgentEventsRelationIsolation(ctx, primaryPool, eventsPool); err != nil {
		return err
	}
	if err := eventsPool.VerifySystemReadRole(ctx, agentEventsTableRelation); err != nil {
		return fmt.Errorf("bootstrap: agent_events.db role_system_ro scan contract failed: %w", err)
	}
	if err := verifyAgentEventsMigrationsAndSchema(ctx, eventsPool); err != nil {
		return err
	}
	return verifyAgentEventsSystemReadContract(ctx, eventsPool)
}

// PreflightAgentEventsDisabled performs a fail-closed primary-DB check before starting an
// agent worker with agent_events.enabled=false. It refuses startup if any active dynamic
// await_event wait (parked or open-turn) or unacknowledged completion relay intent remains,
// or if the check cannot execute reliably.
func PreflightAgentEventsDisabled(ctx context.Context, primaryPool *db.Pool) error {
	return preflightAgentEventsDisabled(ctx, agentsession.NewAgentEventsMaintenance(primaryPool, nil))
}

func preflightAgentEventsDisabled(ctx context.Context, maintenance agentsession.AgentEventsMaintenance) error {
	if err := maintenance.VerifySafeToDisable(ctx); err != nil {
		return fmt.Errorf("bootstrap: agent_events disable preflight failed: %w", err)
	}
	return nil
}

func verifyAgentEventsRelationIsolation(ctx context.Context, primaryPool, eventsPool *db.Pool) error {
	for _, primaryRel := range []string{primaryAgentSessionsRelation, primaryIntentsRelation} {
		eventsHasPrimaryRel, eErr := eventsPool.HasRelation(ctx, primaryRel)
		if eErr != nil {
			return fmt.Errorf("bootstrap: probe agent events database schema for %s: %w", primaryRel, eErr)
		}
		if eventsHasPrimaryRel {
			return fmt.Errorf("bootstrap: agent_events.db contains primary table %s; verify it points to the dedicated events database", primaryRel)
		}
		primaryHasRel, pErr := primaryPool.HasRelation(ctx, primaryRel)
		if pErr != nil {
			return fmt.Errorf("bootstrap: probe primary database schema for %s: %w", primaryRel, pErr)
		}
		if !primaryHasRel {
			return fmt.Errorf("bootstrap: primary database is missing required table %s; apply primary migrations before starting", primaryRel)
		}
	}

	rel := agentEventsTableRelation
	primaryHasEventRel, pErr := primaryPool.HasRelation(ctx, rel)
	if pErr != nil {
		return fmt.Errorf("bootstrap: probe primary database schema for %s: %w", rel, pErr)
	}
	if primaryHasEventRel {
		return fmt.Errorf("bootstrap: primary database contains isolated event table %s; keep event migrations on the dedicated events database", rel)
	}
	eventsHasRel, eErr := eventsPool.HasRelation(ctx, rel)
	if eErr != nil {
		return fmt.Errorf("bootstrap: probe agent events database schema for %s: %w", rel, eErr)
	}
	if !eventsHasRel {
		return fmt.Errorf("bootstrap: agent_events.db is missing required table %s; run migrate-agent-events before starting", rel)
	}
	return nil
}

func verifyAgentEventsMigrationsAndSchema(ctx context.Context, eventsPool *db.Pool) error {
	requiredVersions, err := db.RequiredMigrationVersions(agentevents.FS)
	if err != nil {
		return fmt.Errorf("bootstrap: resolve required agent events migrations: %w", err)
	}
	if err := eventsPool.VerifyMigrationsApplied(ctx, requiredVersions); err != nil {
		return fmt.Errorf("bootstrap: agent_events.db migrations are incomplete; run migrate-agent-events before starting: %w", err)
	}

	if err := eventsPool.VerifyTablePrivilegesAndForceRLS(ctx, agentEventsTableRelation, agentEventsRuntimeTablePrivileges); err != nil {
		return fmt.Errorf("bootstrap: agent_events.db table privilege/RLS preflight failed: %w", err)
	}
	for _, col := range []string{"created_at", "updated_at"} {
		if err := eventsPool.VerifyColumnPrivilege(ctx, "", agentEventsTableRelation, col, sqlPrivilegeSelect, true); err != nil {
			return fmt.Errorf("bootstrap: agent_events.db worker timestamp columns: %w", err)
		}
	}
	return nil
}

func verifyAgentEventsSystemReadContract(ctx context.Context, eventsPool *db.Pool) error {
	for _, col := range []string{"payload", "frozen_payloads", "completion_source_id"} {
		if err := eventsPool.VerifyColumnPrivilege(ctx, agentEventsSystemReadRole, agentEventsTableRelation, col, sqlPrivilegeSelect, false); err != nil {
			return fmt.Errorf("bootstrap: agent_events.db role_system_ro column isolation check failed: %w", err)
		}
	}
	if err := eventsPool.VerifySystemReadContract(ctx, preflightSystemReadContractSQL); err != nil {
		return fmt.Errorf("bootstrap: agent_events.db role_system_ro scan contract failed; check scheduling columns and chk_pending_events_listeners: %w", err)
	}
	return nil
}

// DSN validation owns missing or malformed inputs. Compare only complete pairs.
func postgresTargets(a, b config.Secret) (*pgx.ConnConfig, *pgx.ConnConfig) {
	if a.IsEmpty() || b.IsEmpty() {
		return nil, nil
	}
	first, err := pgx.ParseConfig(strings.TrimSpace(a.ExposeSecret()))
	if err != nil {
		return nil, nil
	}
	second, err := pgx.ParseConfig(strings.TrimSpace(b.ExposeSecret()))
	if err != nil {
		return nil, nil
	}
	return first, second
}

func postgresEndpoints(cfg *pgx.ConnConfig) []string {
	endpoint := func(host string, port uint16) string {
		return net.JoinHostPort(normalizePostgresHost(host), strconv.Itoa(int(port)))
	}
	endpoints := []string{endpoint(cfg.Host, cfg.Port)}
	for _, fb := range cfg.Fallbacks {
		if fb != nil {
			endpoints = append(endpoints, endpoint(fb.Host, fb.Port))
		}
	}
	return endpoints
}

func normalizePostgresHost(raw string) string {
	host := strings.ToLower(strings.TrimSpace(raw))
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	if host == "localhost" || host == "::1" {
		return "127.0.0.1"
	}
	return host
}
