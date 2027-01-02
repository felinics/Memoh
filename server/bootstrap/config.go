// Package bootstrap explicitly wires kernel components and domain modules without reflection.
package bootstrap

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/storage"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	// DevInternalRPCSharedSecret is the local-development sentinel shared secret for :19090 internal RPCs.
	// Non-dev environments reject this sentinel and any dev/placeholder secret in APIConfig.Validate().
	//
	//nolint:gosec // G101: deterministic local-dev sentinel explicitly rejected outside dev environments.
	DevInternalRPCSharedSecret = "dev-internal-rpc-shared-secret-change-me"

	defaultRedisKeyPrefix         = "memoh:"
	workerPoolHeadroomNumerator   = 3
	workerPoolHeadroomDenominator = 5
	singleDSNAllInOneHTTPHeadroom = 8
)

var (
	envNamePattern               = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)
	errInternalRPCSecretRequired = errors.New("internal_rpc.shared_secret is required")
	errPublicReflectionNonDev    = errors.New("public_http.grpc_reflection_enabled must be false in non-dev environments")

	ossExtraResetGUCs = []string{
		"app.api_key_sha256",
		"app.iam_erasure_email",
		"app.invite_token_sha256",
		"app.portal_approval_poll_sha256",
		"app.workspace_enrollment_sha256",
	}
)

type defaultInternalRPCSecretError struct {
	env string
}

// ValidateOptions customizes host-level startup validation invariants (such as whether an outbound mailer enables email OTP
// or additional domain-owned River queues registered by a host overlay).
type ValidateOptions struct {
	// EmailOTPEnabled indicates that the host injects an iam/spi.OutboundMailer enabling email OTP delivery.
	EmailOTPEnabled bool
	// ExtraWorkerQueues optionally supplies default worker capacities for host-registered domain River queues
	// so worker DB connection pool headroom validation accounts for total effective concurrency.
	ExtraWorkerQueues map[string]int
}

// APIConfig is the least-privilege startup configuration for API processes (zero migrator or worker credentials).
type APIConfig struct {
	AgentMediaStorage storage.StoreConfig       `json:"agent_media_storage,omitzero" doc:"Private chat attachment storage shared with the agent worker; omit for inline attachments"`
	Env               string                    `json:"env" doc:"Lowercase deployment environment name (^[a-z][a-z0-9_-]{1,31}$); dev modes: dev, development, local, test"`
	CellID            string                    `json:"cell_id,omitzero" doc:"Optional share-nothing deployment cell identifier (empty for standalone OSS)"`
	Security          SecurityConfig            `json:"security,omitzero" doc:"Master secret HKDF derivation and transport TLS policy configuration"`
	Telemetry         telemetry.Config          `json:"telemetry" doc:"Structured logging and OpenTelemetry tracing configuration"`
	Diagnostics       httpkit.DiagnosticsConfig `json:"diagnostics,omitzero" doc:"Optional fail-closed runtime diagnostics listener configuration (loopback-only pprof)"`
	PublicHTTP        httpkit.ServerConfig      `json:"public_http" doc:"Public customer HTTP/SSE listener configuration (:18080)"`
	Edge              httpkit.EdgeConfig        `json:"edge,omitzero" doc:"CSRF, CORS, reverse-proxy CIDR, and edge request metadata configuration"`
	InternalRPC       rpckit.ServerConfig       `json:"internal_rpc" doc:"Optional internal ConnectRPC H2C server configuration (:19090)"`
	DB                db.PoolConfig             `json:"db" doc:"Primary OLTP PostgreSQL tenant connection pool (role_app_tenant)"`
	AgentEvents       AgentEventsConfig         `json:"agent_events,omitzero" doc:"Optional dedicated PostgreSQL 18 cluster configuration for dynamic AgentSession events (defaults to enabled=false; split API and client-connector processes require tenant-scoped role_app_tenant)"`
	Redis             redis.Config              `json:"redis" doc:"Optional Redis/Valkey multiplexed client and namespace configuration (omit addrs for single-node in-memory fallback)"`
	Events            events.Config             `json:"events,omitzero" doc:"Transactional domain event delivery, inbox schema, peer relay, and :19090 ingress allowlist settings"`
	I18N              i18n.Config               `json:"i18n" doc:"Platform BCP 47 locale negotiation and default fallback configuration"`
	IAM               iam.Config                `json:"iam" doc:"IAM domain configuration"`
	Notifications     notifications.Config      `json:"notifications" doc:"Personal in-app inbox and 4NF notification preference configuration"`
	LLMRequests       agentsession.Config       `json:"llm_requests,omitzero" doc:"Tenant-scoped LLM provider secret encryption and outbound streaming wire configuration"`
}

// WorkerProcessConfig is the least-privilege configuration for dedicated worker processes (zero HTTP or migrator credentials).
type WorkerProcessConfig struct {
	Env           string                    `json:"env" doc:"Lowercase deployment environment name (^[a-z][a-z0-9_-]{1,31}$); dev modes: dev, development, local, test"`
	CellID        string                    `json:"cell_id,omitzero" doc:"Optional share-nothing deployment cell identifier (empty for standalone OSS)"`
	Security      SecurityConfig            `json:"security,omitzero" doc:"Master secret HKDF derivation and transport TLS policy configuration"`
	Telemetry     telemetry.Config          `json:"telemetry" doc:"Structured logging and OpenTelemetry tracing configuration"`
	Diagnostics   httpkit.DiagnosticsConfig `json:"diagnostics,omitzero" doc:"Optional fail-closed runtime diagnostics listener configuration (loopback-only pprof)"`
	ProbeHTTP     httpkit.ServerConfig      `json:"probe_http" doc:"Kubernetes /healthz and /readyz HTTP probe listener (:18090)"`
	DB            db.PoolConfig             `json:"db" doc:"Primary OLTP PostgreSQL worker connection pool (role_worker)"`
	Redis         redis.Config              `json:"redis" doc:"Optional Redis/Valkey multiplexed client and namespace configuration (omit addrs for single-node in-memory fallback)"`
	Worker        jobs.WorkerConfig         `json:"worker" doc:"River worker polling and queue concurrency settings"`
	Events        events.Config             `json:"events,omitzero" doc:"Transactional domain event delivery settings"`
	I18N          i18n.Config               `json:"i18n" doc:"Platform BCP 47 locale negotiation and default fallback configuration"`
	IAM           iam.Config                `json:"iam" doc:"IAM domain configuration"`
	Notifications notifications.Config      `json:"notifications" doc:"Personal in-app inbox and 4NF notification preference configuration"`
}

// StandaloneConfig adds only the settings managed by the memoh-oss binary.
type StandaloneConfig struct {
	AllInOneConfig
	Workspace workspace.Config `json:"workspace,omitzero" doc:"User machine client release policy"`
}

// AllInOneConfig composes API, migrator, and least-privilege River worker configurations for single-binary deployments.
type AllInOneConfig struct {
	AgentMediaStorage   storage.StoreConfig       `json:"agent_media_storage,omitzero" doc:"Private chat attachment storage shared by the API and embedded agent worker; omit for inline attachments"`
	Env                 string                    `json:"env" doc:"Lowercase deployment environment name (^[a-z][a-z0-9_-]{1,31}$); dev modes: dev, development, local, test"`
	CellID              string                    `json:"cell_id,omitzero" doc:"Optional share-nothing deployment cell identifier (empty for standalone OSS)"`
	Security            SecurityConfig            `json:"security,omitzero" doc:"Master secret HKDF derivation and transport TLS policy configuration"`
	Telemetry           telemetry.Config          `json:"telemetry" doc:"Structured logging and OpenTelemetry tracing configuration"`
	Diagnostics         httpkit.DiagnosticsConfig `json:"diagnostics,omitzero" doc:"Optional fail-closed runtime diagnostics listener configuration (loopback-only pprof)"`
	PublicHTTP          httpkit.ServerConfig      `json:"public_http" doc:"Public customer HTTP/SSE listener configuration (:18080)"`
	Edge                httpkit.EdgeConfig        `json:"edge,omitzero" doc:"CSRF, CORS, reverse-proxy CIDR, and edge request metadata configuration"`
	InternalRPC         rpckit.ServerConfig       `json:"internal_rpc" doc:"Optional internal ConnectRPC H2C server configuration (:19090)"`
	DB                  db.PoolConfig             `json:"db" doc:"Primary OLTP PostgreSQL tenant connection pool (role_app_tenant)"`
	WorkerDB            db.PoolConfig             `json:"worker_db,omitzero" doc:"Optional PostgreSQL pool (role_worker) for River workers and system reads"`
	AgentWorkerDB       db.PoolConfig             `json:"agent_worker_db,omitzero" doc:"Optional dedicated PostgreSQL pool (role_worker) for the embedded AgentCore wakeup worker when agent_worker.enabled is true"`
	Migrator            db.MigrateConfig          `json:"migrator" doc:"Primary OLTP PostgreSQL Goose and River schema migration configuration (falls back to db.dsn when omitted)"`
	AgentEvents         AgentEventsConfig         `json:"agent_events,omitzero" doc:"Optional dedicated PostgreSQL 18 cluster configuration for dynamic AgentSession events (defaults to enabled=false)"`
	AgentEventsMigrator db.MigrateConfig          `json:"agent_events_migrator,omitzero" doc:"Dedicated PostgreSQL Goose migration configuration for the AgentSession events database (never falls back to primary db.dsn or migrator.dsn)"`
	Redis               redis.Config              `json:"redis" doc:"Optional Redis/Valkey multiplexed client and namespace configuration (omit addrs for single-node in-memory fallback)"`
	Worker              jobs.WorkerConfig         `json:"worker" doc:"River worker polling and queue concurrency settings"`
	AgentWorker         AllInOneAgentWorkerConfig `json:"agent_worker,omitzero" doc:"Optional embedded AgentCore session wakeup worker configuration (defaults to enabled=false; requires redis.addrs when enabled)"`
	Events              events.Config             `json:"events,omitzero" doc:"Transactional domain event delivery settings"`
	I18N                i18n.Config               `json:"i18n" doc:"Platform BCP 47 locale negotiation and default fallback configuration"`
	IAM                 iam.Config                `json:"iam" doc:"IAM domain configuration"`
	Notifications       notifications.Config      `json:"notifications" doc:"Personal in-app inbox and 4NF notification preference configuration"`
	LLMRequests         agentsession.Config       `json:"llm_requests,omitzero" doc:"Tenant-scoped LLM provider secret encryption and outbound streaming wire configuration"`
}

// DefaultStandaloneConfig returns standalone memoh-oss defaults.
func DefaultStandaloneConfig() StandaloneConfig {
	return StandaloneConfig{AllInOneConfig: DefaultAllInOneConfig(), Workspace: workspace.DefaultConfig()}
}

// Validate checks standalone configuration before opening any database connections.
func (c StandaloneConfig) Validate() error {
	return errors.Join(c.AllInOneConfig.Validate(), c.Workspace.Validate())
}

// DefaultAPIConfig returns fail-closed defaults for API processes and offline contract verification.
func DefaultAPIConfig() APIConfig {
	redisCfg := redis.DefaultConfig()
	redisCfg.Addrs = nil
	redisCfg.KeyPrefix = defaultRedisKeyPrefix

	return APIConfig{
		Env:               "",
		CellID:            "",
		Security:          DefaultSecurityConfig(),
		Telemetry:         telemetry.DefaultConfig("memoh-api"),
		Diagnostics:       httpkit.DefaultDiagnosticsConfig(),
		PublicHTTP:        httpkit.DefaultServerConfig(":18080"),
		Edge:              httpkit.DefaultEdgeConfig(),
		InternalRPC:       rpckit.DefaultServerConfig(":19090"),
		DB:                db.DefaultPoolConfig(),
		AgentEvents:       DefaultAgentEventsConfig(),
		Redis:             redisCfg,
		Events:            events.DefaultConfig(),
		I18N:              i18n.DefaultConfig(),
		IAM:               iam.DefaultConfig(),
		Notifications:     notifications.DefaultConfig(),
		LLMRequests:       agentsession.DefaultConfig(),
		AgentMediaStorage: storage.DefaultStoreConfig(),
	}
}

// DefaultWorkerProcessConfig returns fail-closed defaults for dedicated worker processes.
func DefaultWorkerProcessConfig() WorkerProcessConfig {
	redisCfg := redis.DefaultConfig()
	redisCfg.Addrs = nil
	redisCfg.KeyPrefix = defaultRedisKeyPrefix

	return WorkerProcessConfig{
		Env:           "",
		CellID:        "",
		Security:      DefaultSecurityConfig(),
		Telemetry:     telemetry.DefaultConfig("memoh-worker"),
		Diagnostics:   httpkit.DefaultDiagnosticsConfig(),
		ProbeHTTP:     httpkit.DefaultServerConfig(":18090"),
		DB:            db.DefaultPoolConfig(),
		Redis:         redisCfg,
		Worker:        jobs.DefaultWorkerConfig(),
		Events:        events.DefaultConfig(),
		I18N:          i18n.DefaultConfig(),
		IAM:           iam.DefaultConfig(),
		Notifications: notifications.DefaultConfig(),
	}
}

// DefaultAllInOneConfig returns fail-closed defaults for single-binary deployments.
func DefaultAllInOneConfig() AllInOneConfig {
	api := DefaultAPIConfig()
	api.Telemetry = telemetry.DefaultConfig("memoh-local-allinone")
	return AllInOneConfig{
		Env:                 api.Env,
		CellID:              api.CellID,
		Security:            api.Security,
		Telemetry:           api.Telemetry,
		Diagnostics:         api.Diagnostics,
		PublicHTTP:          api.PublicHTTP,
		Edge:                api.Edge,
		InternalRPC:         api.InternalRPC,
		DB:                  api.DB,
		WorkerDB:            db.DefaultPoolConfig(),
		AgentWorkerDB:       db.DefaultPoolConfig(),
		Migrator:            db.DefaultMigrateConfig(),
		AgentEvents:         DefaultAgentEventsConfig(),
		AgentEventsMigrator: db.DefaultMigrateConfig(),
		Redis:               api.Redis,
		Worker:              jobs.DefaultWorkerConfig(),
		AgentWorker:         DefaultAllInOneAgentWorkerConfig(),
		Events:              events.DefaultConfig(),
		I18N:                api.I18N,
		IAM:                 api.IAM,
		Notifications:       api.Notifications,
		LLMRequests:         api.LLMRequests,
		AgentMediaStorage:   api.AgentMediaStorage,
	}
}

// DefaultExtraResetGUCs returns a fresh copy of the domain-specific transaction-local app.* RLS GUCs
// used by OSS core domains that must be cleared on transaction entry and restored across nested scopes.
func DefaultExtraResetGUCs() []string {
	return slices.Clone(ossExtraResetGUCs)
}

// WithExtraResetGUCs returns a copy of cfg with extra appended to ExtraResetGUCs without mutating the caller's slice.
func WithExtraResetGUCs(cfg db.PoolConfig, extra ...string) db.PoolConfig {
	if len(extra) == 0 {
		return cfg
	}
	merged := make([]string, 0, len(cfg.ExtraResetGUCs)+len(extra))
	seen := make(map[string]struct{}, len(cfg.ExtraResetGUCs)+len(extra))
	for _, name := range cfg.ExtraResetGUCs {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, name)
	}
	for _, name := range extra {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, name)
	}
	cfg.ExtraResetGUCs = merged
	return cfg
}

// ApplyDefaultPoolHardening merges OSS core ExtraResetGUCs into cfg and enables RequireRLSNonSuperuser
// whenever the process runs outside dev environments in multi_tenant mode.
func ApplyDefaultPoolHardening(cfg db.PoolConfig, env string, tenancyMode iampub.TenancyMode) db.PoolConfig {
	cfg = WithExtraResetGUCs(cfg, ossExtraResetGUCs...)
	if !IsDevEnv(env) && tenancyMode == iampub.TenancyModeMulti {
		cfg.RequireRLSNonSuperuser = true
	}
	return cfg
}

// IsDevEnv reports whether env is an explicit local development or test environment.
func IsDevEnv(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "dev", "development", "local", "test":
		return true
	default:
		return false
	}
}

// ResolveI18NConfig returns cfg normalized to platform defaults when unset.
func ResolveI18NConfig(cfg i18n.Config) i18n.Config {
	if cfg.DefaultLocale == "" && len(cfg.SupportedLocales) == 0 {
		return i18n.DefaultConfig()
	}
	return cfg
}

// BuildLocaleMatcher constructs an i18n.Matcher from cfg, falling back to i18n.DefaultMatcher when cfg is unset or invalid.
func BuildLocaleMatcher(cfg i18n.Config) *i18n.Matcher {
	m, err := i18n.NewMatcher(ResolveI18NConfig(cfg))
	if err != nil {
		return i18n.DefaultMatcher()
	}
	return m
}

// IsDevEnv reports whether c.Env is an explicit local development or test environment.
func (c APIConfig) IsDevEnv() bool {
	return IsDevEnv(c.Env)
}

// ResolveSecurityDefaults returns a copy of c with omitted domain sub-keys derived via HKDF-SHA256 from Security.SecretKey.
// Explicitly configured sub-keys always take precedence.
func (c APIConfig) ResolveSecurityDefaults() (APIConfig, error) {
	resolved, _, err := c.resolveSecurityDefaultsWithDerived()
	return resolved, err
}

// Validate enforces all APIConfig startup invariants with default OSS options (EmailOTPEnabled=false).
func (c APIConfig) Validate() error {
	return c.ValidateWithOptions(ValidateOptions{})
}

// ValidateWithOptions enforces all APIConfig startup invariants using host-supplied ValidateOptions.
func (c APIConfig) ValidateWithOptions(opts ValidateOptions) error {
	isDev := c.IsDevEnv()
	allowPrivate := c.Security.IsPrivateNetwork()
	strictTLS := !isDev && !allowPrivate
	i18nCfg := ResolveI18NConfig(c.I18N)
	resolved, resolveErr := c.ResolveSecurityDefaults()

	errs := make([]error, 0, 22)
	errs = append(errs,
		validateEnvAndCell(c.Env, c.CellID),
		c.Security.ValidateEnv(c.Env, isDev),
		resolveErr,
		resolved.Security.PaginationCursor.ValidateEnv(c.Env, isDev, true),
		resolved.Security.WorkspaceForwarding.ValidateEnv(c.Env, isDev),
		c.Telemetry.Validate(),
		c.Diagnostics.ValidateEnv(isDev),
		c.PublicHTTP.Validate(),
		c.Edge.ValidateEnvWithTransport(isDev, allowPrivate),
		c.InternalRPC.Validate(),
		validateEnabledListenerAddrs(c),
		c.DB.Validate(),
		c.AgentEvents.ValidateEnv(c.Env, isDev, strictTLS),
		db.ValidateDistinctPostgresDSNs(primaryDBDSNLabel, c.DB.DSN, "agent_events.db.dsn", c.AgentEvents.DB.DSN),
		c.Redis.ValidateOptionalEnv(isDev, strictTLS),
		c.Events.Validate(),
		i18nCfg.Validate(),
		resolved.IAM.ValidateWithOptions(iam.ValidateOptions{
			IsDev:            isDev,
			AllowPrivateHTTP: allowPrivate,
			EmailOTPEnabled:  opts.EmailOTPEnabled,
		}),
		c.Notifications.Validate(),
		validateAgentMediaStorage(c.AgentMediaStorage, c.Env, c.Security),
		resolved.LLMRequests.ValidateWithOptions(agentsession.ValidateOptions{
			IsDev:            isDev,
			AllowPrivateHTTP: allowPrivate,
		}),
	)
	errs = append(errs, validateOptionalPlanes(c, isDev)...)
	errs = append(errs, validateAPINonDevRules(c, &resolved.IAM, isDev, strictTLS)...)
	return errors.Join(errs...)
}

func (c APIConfig) resolveSecurityDefaultsWithDerived() (APIConfig, []string, error) {
	secCfg, iamCfg, llmCfg, derivedKeys, err := deriveSecuritySubkeys(c.Security, c.IAM, c.LLMRequests)
	if err != nil {
		return c, nil, err
	}
	c.Security = secCfg
	c.IAM = iamCfg
	c.LLMRequests = llmCfg
	return c, derivedKeys, nil
}

// ResolveSecurityDefaults returns a copy of c with omitted domain sub-keys derived via HKDF-SHA256 from Security.SecretKey.
func (c WorkerProcessConfig) ResolveSecurityDefaults() (WorkerProcessConfig, error) {
	secCfg, iamCfg, _, err := deriveBaseSecuritySubkeys(c.Security, c.IAM)
	if err != nil {
		return c, err
	}
	c.Security = secCfg
	c.IAM = iamCfg
	return c, nil
}

// Validate enforces all WorkerProcessConfig startup invariants with default OSS options.
func (c WorkerProcessConfig) Validate() error {
	return c.ValidateWithOptions(ValidateOptions{})
}

// ValidateWithOptions enforces all WorkerProcessConfig startup invariants using host-supplied ValidateOptions.
func (c WorkerProcessConfig) ValidateWithOptions(opts ValidateOptions) error {
	isDev := IsDevEnv(c.Env)
	allowPrivate := c.Security.IsPrivateNetwork()
	strictTLS := !isDev && !allowPrivate
	i18nCfg := ResolveI18NConfig(c.I18N)
	resolved, resolveErr := c.ResolveSecurityDefaults()

	errs := []error{
		validateEnvAndCell(c.Env, c.CellID),
		c.Security.ValidateEnv(c.Env, isDev),
		resolveErr,
		resolved.Security.PaginationCursor.ValidateEnv(c.Env, isDev, false),
		c.Telemetry.Validate(),
		c.Diagnostics.ValidateEnv(isDev),
		c.ProbeHTTP.Validate(),
		c.DB.Validate(),
		c.Redis.ValidateOptionalEnv(isDev, strictTLS),
		validateSharedWorkerConfig(c.Worker, ""),
		c.Events.Validate(),
		validateWorkerPoolHeadroom(isDev, "db.max_conns", c.DB.MaxConns, false, c.Worker, opts.ExtraWorkerQueues),
		i18nCfg.Validate(),
		resolved.IAM.ValidateWithOptions(iam.ValidateOptions{
			IsDev:            isDev,
			AllowPrivateHTTP: allowPrivate,
			EmailOTPEnabled:  opts.EmailOTPEnabled,
		}),
		c.Notifications.Validate(),
	}
	if !isDev {
		if strictTLS {
			errs = append(errs, validateNonDevIAMURLs(c.Env, &resolved.IAM)...)
		}
		errs = append(errs, validateNonDevEventsConfig(c.Env, strictTLS, c.Events)...)
		errs = append(errs, ValidateNonDevPostgresDSN(c.Env, strictTLS, "db.dsn", c.DB.DSN)...)
	}
	return errors.Join(errs...)
}

// ToAPIConfig projects the API subset of AllInOneConfig for router and server assembly.
func (c AllInOneConfig) ToAPIConfig() APIConfig {
	return APIConfig{
		Env:               c.Env,
		CellID:            c.CellID,
		Security:          c.Security,
		Telemetry:         c.Telemetry,
		Diagnostics:       c.Diagnostics,
		PublicHTTP:        c.PublicHTTP,
		Edge:              c.Edge,
		InternalRPC:       c.InternalRPC,
		DB:                c.DB,
		AgentEvents:       c.AgentEvents,
		Redis:             c.Redis,
		Events:            c.Events,
		I18N:              c.I18N,
		IAM:               c.IAM,
		Notifications:     c.Notifications,
		LLMRequests:       c.LLMRequests,
		AgentMediaStorage: c.AgentMediaStorage,
	}
}

// ToWorkerProcessConfig projects the River worker subset of AllInOneConfig using WorkerDB when configured.
func (c AllInOneConfig) ToWorkerProcessConfig() WorkerProcessConfig {
	workerDB := c.WorkerDB
	if workerDB.DSN.IsEmpty() {
		workerDB = c.DB
	}
	return WorkerProcessConfig{
		Env:           c.Env,
		CellID:        c.CellID,
		Security:      c.Security,
		Telemetry:     c.Telemetry,
		Diagnostics:   c.Diagnostics,
		ProbeHTTP:     httpkit.DefaultServerConfig(":18090"),
		DB:            workerDB,
		Redis:         c.Redis,
		Worker:        c.Worker,
		Events:        c.Events,
		I18N:          c.I18N,
		IAM:           c.IAM,
		Notifications: c.Notifications,
	}
}

// ToAgentWorkerConfig projects the isolated AgentCore wakeup worker settings.
func (c AllInOneConfig) ToAgentWorkerConfig() AgentWorkerConfig {
	return AgentWorkerConfig{
		Env:               c.Env,
		CellID:            c.CellID,
		Security:          c.Security,
		Telemetry:         c.Telemetry,
		Diagnostics:       c.Diagnostics,
		ProbeHTTP:         httpkit.DefaultServerConfig(defaultAgentWorkerProbeAddr),
		DB:                c.agentPoolConfig(),
		Redis:             c.Redis,
		AgentWorker:       c.AgentWorker.AgentWorkerSettings,
		AgentEvents:       c.AgentEvents,
		LLMRequests:       c.LLMRequests,
		AgentMediaStorage: c.AgentMediaStorage,
	}
}

// ToAgentWatchdogConfig shares the embedded worker's pool, retry and drain budgets.
func (c AllInOneConfig) ToAgentWatchdogConfig() AgentWatchdogConfig {
	wd := DefaultAgentWatchdogSettings()
	if attempts := c.AgentWorker.WakeupMaxAttempts; attempts != nil {
		wd.WakeupMaxAttempts = *attempts
	} else {
		wd.WakeupMaxAttempts = cmp.Or(c.LLMRequests.WakeupMaxAttempts, wd.WakeupMaxAttempts)
	}
	if c.AgentWorker.DrainTimeout > 0 {
		wd.DrainTimeout = c.AgentWorker.DrainTimeout
	}
	return AgentWatchdogConfig{
		Env:           c.Env,
		CellID:        c.CellID,
		Security:      AgentWatchdogSecurity{TransportMode: c.Security.TransportMode},
		Telemetry:     c.Telemetry,
		Diagnostics:   c.Diagnostics,
		ProbeHTTP:     httpkit.DefaultServerConfig(defaultAgentWatchdogProbeAddr),
		DB:            c.agentPoolConfig(),
		Redis:         c.Redis,
		AgentWatchdog: wd,
	}
}

// EffectiveMigratorConfig returns Migrator with its DSN falling back to DB.DSN when migrator.dsn is omitted.
func (c AllInOneConfig) EffectiveMigratorConfig() db.MigrateConfig {
	mig := c.Migrator
	if mig.DSN.IsEmpty() && !c.DB.DSN.IsEmpty() {
		mig.DSN = c.DB.DSN
	}
	return mig
}

// ResolveSecurityDefaults returns a copy of c with omitted domain sub-keys derived via HKDF-SHA256 from Security.SecretKey.
func (c AllInOneConfig) ResolveSecurityDefaults() (AllInOneConfig, error) {
	secCfg, iamCfg, llmCfg, _, err := deriveSecuritySubkeys(c.Security, c.IAM, c.LLMRequests)
	if err != nil {
		return c, err
	}
	c.Security = secCfg
	c.IAM = iamCfg
	c.LLMRequests = llmCfg
	return c, nil
}

// IsDevEnv reports whether c.Env is an explicit local development or test environment.
func (c AllInOneConfig) IsDevEnv() bool {
	return IsDevEnv(c.Env)
}

// Validate enforces API, migration, worker pool, and River worker invariants with default OSS options.
func (c AllInOneConfig) Validate() error {
	return c.ValidateWithOptions(ValidateOptions{})
}

// ValidateWithOptions enforces API, migration, worker pool, optional agent worker, and River worker invariants
// using host-supplied ValidateOptions.
func (c AllInOneConfig) ValidateWithOptions(opts ValidateOptions) error {
	isDev := c.IsDevEnv()
	strictTLS := !isDev && !c.Security.IsPrivateNetwork()
	effMigrator := c.EffectiveMigratorConfig()
	var wakeupSchema string
	if c.AgentWorker.Enabled {
		wakeupSchema = strings.TrimSpace(c.AgentWorker.WakeupRiverSchema)
	}
	errs := []error{
		c.ToAPIConfig().ValidateWithOptions(opts),
		effMigrator.Validate(),
		validateSharedWorkerConfig(c.Worker, wakeupSchema),
	}
	errs = append(errs, ValidateOptionalPool(c.Env, isDev, strictTLS, "worker_db", c.WorkerDB)...)
	errs = append(errs, ValidateOptionalPool(c.Env, isDev, strictTLS, "agent_worker_db", c.AgentWorkerDB)...)
	if c.AgentWorker != (AllInOneAgentWorkerConfig{}) {
		producerAttempts := 0
		if c.AgentWorker.Enabled {
			producerAttempts = c.LLMRequests.WakeupMaxAttempts
		}
		errs = append(errs, c.AgentWorker.validate(producerAttempts))
	}
	errs = append(errs, validateAllInOneAgentEvents(c, isDev, strictTLS)...)

	errs = append(errs, validateAllInOneWorkerPools(isDev, c, opts.ExtraWorkerQueues)...)

	if !isDev && !c.Migrator.DSN.IsEmpty() {
		errs = append(errs, ValidateNonDevPostgresDSN(c.Env, strictTLS, "migrator.dsn", c.Migrator.DSN)...)
	}
	return errors.Join(errs...)
}

func validateAllInOneAgentEvents(c AllInOneConfig, isDev, strictTLS bool) []error {
	var errs []error
	if c.AgentEvents.Enabled && !c.AgentWorker.Enabled {
		errs = append(errs, errAgentEventsRequiresAgentWorker)
	}
	if c.AgentEvents.Enabled && c.AgentEventsMigrator.DSN.IsEmpty() {
		errs = append(errs, errAgentEventsMigratorDSNRequired)
	}
	if !c.AgentEventsMigrator.DSN.IsEmpty() {
		if err := c.AgentEventsMigrator.Validate(); err != nil {
			errs = append(errs, err)
		}
		if !isDev {
			errs = append(errs, ValidateNonDevPostgresDSN(c.Env, strictTLS, "agent_events_migrator.dsn", c.AgentEventsMigrator.DSN)...)
		}
	}

	primaryDSNs := []struct {
		label string
		dsn   config.Secret
	}{
		{label: primaryDBDSNLabel, dsn: c.DB.DSN},
		{label: "worker_db.dsn", dsn: c.WorkerDB.DSN},
		{label: "agent_worker_db.dsn", dsn: c.AgentWorkerDB.DSN},
		{label: "migrator.dsn", dsn: c.Migrator.DSN},
	}
	for _, primary := range primaryDSNs {
		if primary.dsn.IsEmpty() {
			continue
		}
		if primary.label != primaryDBDSNLabel {
			errs = append(errs, db.ValidateDistinctPostgresDSNs(primary.label, primary.dsn, "agent_events.db.dsn", c.AgentEvents.DB.DSN))
		}
		errs = append(errs, db.ValidateDistinctPostgresDSNs(primary.label, primary.dsn, "agent_events_migrator.dsn", c.AgentEventsMigrator.DSN))
	}
	errs = append(errs, db.ValidateSamePostgresDatabaseName("agent_events.db.dsn", c.AgentEvents.DB.DSN, "agent_events_migrator.dsn", c.AgentEventsMigrator.DSN))
	return errs
}

func (c AllInOneConfig) agentPoolConfig() db.PoolConfig {
	if !c.AgentWorkerDB.DSN.IsEmpty() {
		return c.AgentWorkerDB
	}
	if !c.WorkerDB.DSN.IsEmpty() {
		return c.WorkerDB
	}
	return c.DB
}

func validateSharedWorkerConfig(w jobs.WorkerConfig, embeddedWakeupSchema string) error {
	const reserved = sessionpub.DefaultWakeupRiverSchema
	errs := []error{w.Validate()}
	schema := cmp.Or(strings.TrimSpace(w.Schema), "public")
	switch schema {
	case reserved:
		errs = append(errs, fmt.Errorf("worker.schema %q is reserved for AgentCore wakeups", reserved))
	case embeddedWakeupSchema:
		errs = append(errs, fmt.Errorf("agent_worker.wakeup_river_schema %q must differ from worker.schema %q", embeddedWakeupSchema, schema))
	}
	if strings.TrimSpace(w.PeriodicSchema) == reserved {
		errs = append(errs, fmt.Errorf("worker.periodic_schema %q is reserved for AgentCore wakeups", reserved))
	}
	return errors.Join(errs...)
}

func validateAllInOneWorkerPools(isDev bool, c AllInOneConfig, extraQueues map[string]int) []error {
	platformSlots := EffectiveWorkerConcurrency(c.Worker, extraQueues)
	workerPoolLabel := "worker_db.max_conns"
	workerPoolMaxConns := c.WorkerDB.MaxConns
	sharedWithHTTP := false
	if c.WorkerDB.DSN.IsEmpty() {
		workerPoolLabel = "db.max_conns"
		workerPoolMaxConns = c.DB.MaxConns
		sharedWithHTTP = true
	}
	if !c.AgentWorker.Enabled {
		return []error{validateSlotPoolHeadroom(isDev, workerPoolLabel, workerPoolMaxConns, sharedWithHTTP, platformSlots)}
	}

	var errs []error
	if !c.Redis.Enabled() {
		errs = append(errs, errAgentWorkerRedisRequired)
	}
	agentSlots := c.AgentWorker.WakeupConfig().WorkerSlots(c.AgentEvents.Enabled)
	if !c.AgentWorkerDB.DSN.IsEmpty() {
		return append(errs,
			validateSlotPoolHeadroom(isDev, workerPoolLabel, workerPoolMaxConns, sharedWithHTTP, platformSlots),
			validateSlotPoolHeadroom(isDev, "agent_worker_db.max_conns", c.AgentWorkerDB.MaxConns, false, agentSlots),
		)
	}
	return append(errs,
		validateSlotPoolHeadroom(isDev, workerPoolLabel, workerPoolMaxConns, sharedWithHTTP, platformSlots+agentSlots),
	)
}

func (e defaultInternalRPCSecretError) Error() string {
	return fmt.Sprintf("internal_rpc.shared_secret must not use a dev or placeholder secret in %q environment", e.env)
}

func validateOptionalPlanes(c APIConfig, isDev bool) []error {
	var errs []error
	if c.InternalRPC.Enabled {
		errs = append(errs, validateInternalRPCSecret(c.Env, isDev, c.InternalRPC.SharedSecret))
	}
	return errs
}

func validateAPINonDevRules(c APIConfig, resolvedIAM *iam.Config, isDev, strictTLS bool) []error {
	if isDev {
		return nil
	}
	var errs []error
	if c.PublicHTTP.GRPCReflectionEnabled {
		errs = append(errs, errPublicReflectionNonDev)
	}
	if strictTLS {
		errs = append(errs, validateNonDevIAMURLs(c.Env, resolvedIAM)...)
	}
	errs = append(errs, validateNonDevEventsConfig(c.Env, strictTLS, c.Events)...)
	errs = append(errs, ValidateNonDevPostgresDSN(c.Env, strictTLS, "db.dsn", c.DB.DSN)...)
	return errs
}

func validateNonDevEventsConfig(env string, strictTLS bool, cfg events.Config) []error {
	var errs []error
	for i, peer := range cfg.Peers {
		if err := validateNonDevEventSecret(env, fmt.Sprintf("events.peers[%d].client.shared_secret", i), peer.Client.SharedSecret); err != nil {
			errs = append(errs, err)
		}
		if err := validateNonDevEventSecret(env, fmt.Sprintf("events.peers[%d].peer_token", i), peer.PeerToken); err != nil {
			errs = append(errs, err)
		}
		if strictTLS {
			if err := ValidateNonDevURL(env, fmt.Sprintf("events.peers[%d].client.base_url", i), peer.Client.BaseURL); err != nil {
				errs = append(errs, err)
			}
		}
	}
	for i, pol := range cfg.IngressPeers {
		if err := validateNonDevEventSecret(env, fmt.Sprintf("events.ingress_peers[%d].shared_secret", i), pol.SharedSecret); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func validateNonDevEventSecret(env, label string, secret config.Secret) error {
	if secret.IsEmpty() {
		return nil
	}
	raw := secret.ExposeSecret()
	if raw == DevInternalRPCSharedSecret || config.IsWeakDevSecret(raw) {
		return fmt.Errorf("%s must not use a dev or placeholder secret in %q environment", label, env)
	}
	return nil
}

func validateEnabledListenerAddrs(c APIConfig) error {
	named := map[string]string{
		"public_http.addr": c.PublicHTTP.Addr,
	}
	if c.InternalRPC.Enabled {
		named["internal_rpc.http.addr"] = c.InternalRPC.HTTP.Addr
	}
	return ValidateDistinctAddrs(named)
}

func validateEnvAndCell(env, cellID string) error {
	var errs []error
	trimmedEnv := strings.TrimSpace(env)
	if trimmedEnv == "" {
		errs = append(errs, errors.New("env is required"))
	} else if !envNamePattern.MatchString(trimmedEnv) {
		errs = append(errs, fmt.Errorf("env %q must match ^[a-z][a-z0-9_-]{1,31}$", env))
	}
	if trimmedCell := strings.TrimSpace(cellID); trimmedCell != "" && hasWhitespaceOrControl(trimmedCell) {
		errs = append(errs, fmt.Errorf("cell_id %q must not contain whitespace or control characters", cellID))
	}
	return errors.Join(errs...)
}

func validateInternalRPCSecret(env string, isDev bool, secret config.Secret) error {
	if secret.IsEmpty() {
		return errInternalRPCSecretRequired
	}
	if isDev {
		return nil
	}
	raw := secret.ExposeSecret()
	if raw == DevInternalRPCSharedSecret || config.IsWeakDevSecret(raw) {
		return defaultInternalRPCSecretError{env: env}
	}
	return nil
}

// EffectiveWorkerConcurrency computes total effective River worker slots across standard platform queues,
// optional host-registered domain queues, DefaultQueueWorkers, and explicit QueueWorkers overrides.
func EffectiveWorkerConcurrency(workerCfg jobs.WorkerConfig, extraQueues map[string]int) int {
	queues := app.StandardQueueCapacities()
	if workerCfg.DefaultQueueWorkers >= 1 {
		queues[jobs.QueueDefault] = workerCfg.DefaultQueueWorkers
	}
	for rawName, workers := range extraQueues {
		name := strings.TrimSpace(rawName)
		if name == "" || workers < 1 {
			continue
		}
		queues[name] = workers
	}
	for rawName, workers := range workerCfg.QueueWorkers {
		name := strings.TrimSpace(rawName)
		if name == "" || workers < 1 {
			continue
		}
		queues[name] = workers
	}
	total := 0
	for _, workers := range queues {
		total += workers
	}
	return total
}

func validateWorkerPoolHeadroom(
	isDev bool,
	poolLabel string,
	poolMaxConns int32,
	sharedWithHTTP bool,
	workerCfg jobs.WorkerConfig,
	extraQueues map[string]int,
) error {
	return validateSlotPoolHeadroom(isDev, poolLabel, poolMaxConns, sharedWithHTTP, EffectiveWorkerConcurrency(workerCfg, extraQueues))
}

func validateSlotPoolHeadroom(
	isDev bool,
	poolLabel string,
	poolMaxConns int32,
	sharedWithHTTP bool,
	totalWorkers int,
) error {
	if poolMaxConns <= 0 || totalWorkers <= 0 {
		return nil
	}
	workerMinConns := (totalWorkers*workerPoolHeadroomNumerator + workerPoolHeadroomDenominator - 1) / workerPoolHeadroomDenominator
	if sharedWithHTTP && !isDev {
		minConns := workerMinConns + singleDSNAllInOneHTTPHeadroom
		if int(poolMaxConns) < minConns {
			return fmt.Errorf(
				"%s (%d) is below required minimum %d for single-DSN all-in-one non-dev deployment (%d effective River worker slots -> %d worker conns + %d HTTP headroom); raise %s, configure worker_db, or lower worker concurrency",
				poolLabel,
				poolMaxConns,
				minConns,
				totalWorkers,
				workerMinConns,
				singleDSNAllInOneHTTPHeadroom,
				poolLabel,
			)
		}
		return nil
	}
	if int(poolMaxConns) < workerMinConns {
		return fmt.Errorf(
			"%s (%d) is below required minimum %d for %d effective River worker slots (ceil(workers * 0.6)); raise %s or lower worker concurrency",
			poolLabel,
			poolMaxConns,
			workerMinConns,
			totalWorkers,
			poolLabel,
		)
	}
	return nil
}

// ValidateOptionalPool validates an optional PostgreSQL pool configuration and enforces non-dev TLS/password hygiene when configured.
func ValidateOptionalPool(env string, isDev, strictTLS bool, label string, cfg db.PoolConfig) []error {
	if cfg.DSN.IsEmpty() {
		return nil
	}
	var errs []error
	if err := cfg.Validate(); err != nil {
		errs = append(errs, err)
	}
	if !isDev {
		errs = append(errs, ValidateNonDevPostgresDSN(env, strictTLS, label+".dsn", cfg.DSN)...)
	}
	return errs
}

// ValidateDistinctAddrs verifies that enabled TCP listener addresses do not collide.
func ValidateDistinctAddrs(named map[string]string) error {
	seen := make(map[string]string, len(named))
	var errs []error
	for label, addr := range named {
		trimmed := strings.TrimSpace(addr)
		if trimmed == "" || strings.HasSuffix(trimmed, ":0") {
			continue
		}
		if prev, dup := seen[trimmed]; dup {
			errs = append(errs, fmt.Errorf("listener addr %q is shared by %s and %s", trimmed, prev, label))
			continue
		}
		seen[trimmed] = label
	}
	return errors.Join(errs...)
}

func validateNonDevIAMURLs(env string, iamCfg *iam.Config) []error {
	if iamCfg == nil {
		return nil
	}
	var errs []error
	if httpclient.IsLoopbackHost(iamCfg.WebAuthn.RPID) {
		errs = append(errs, fmt.Errorf("iam.webauthn.rp_id must not be localhost/loopback in %q environment", env))
	}
	for _, origin := range iamCfg.WebAuthn.RPOrigins {
		if err := ValidateNonDevURL(env, "iam.webauthn.rp_origins", origin); err != nil {
			errs = append(errs, err)
		}
	}
	urls := map[string]string{
		"iam.public_base_url":   iamCfg.PublicBaseURL,
		"iam.frontend_base_url": iamCfg.FrontendBaseURL,
	}
	for label, rawURL := range urls {
		if err := ValidateNonDevURL(env, label, rawURL); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// ValidateNonDevURL enforces non-loopback HTTPS URLs in strict non-development environments.
func ValidateNonDevURL(env, label, rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL in %q environment: %w", label, env, err)
	}
	if httpclient.IsLoopbackHost(u.Hostname()) {
		return fmt.Errorf("%s must not use localhost/loopback in %q environment", label, env)
	}
	if strings.EqualFold(u.Scheme, httpkit.SchemeHTTP) {
		return fmt.Errorf("%s must use https:// in %q environment", label, env)
	}
	return nil
}

// ValidateNonDevPostgresDSN rejects weak dev database passwords and non-TLS sslmode values when strictTLS is true.
func ValidateNonDevPostgresDSN(env string, strictTLS bool, label string, dsn config.Secret) []error {
	raw := strings.TrimSpace(dsn.ExposeSecret())
	if raw == "" {
		return nil
	}
	sslMode, pw := inspectPostgresDSN(raw)
	var errs []error
	if strictTLS && isWeakSSLMode(sslMode) {
		errs = append(errs, fmt.Errorf("%s must require TLS (sslmode=require, verify-ca, or verify-full) in %q environment", label, env))
	}
	if isDevDBPassword(pw) {
		errs = append(errs, fmt.Errorf("%s must not use a local dev database password in %q environment", label, env))
	}
	return errs
}

func inspectPostgresDSN(raw string) (string, string) {
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", ""
		}
		var pw string
		if u.User != nil {
			pw, _ = u.User.Password()
		}
		return strings.TrimSpace(u.Query().Get("sslmode")), pw
	}
	var sslMode, pw string
	for field := range strings.FieldsSeq(raw) {
		key, val, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		val = strings.Trim(val, `"'`)
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "sslmode":
			sslMode = strings.TrimSpace(val)
		case "password":
			pw = val
		}
	}
	return sslMode, pw
}

func isWeakSSLMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "require", "verify-ca", "verify-full":
		return false
	default:
		return true
	}
}

func isDevDBPassword(pw string) bool {
	if strings.TrimSpace(pw) == "" {
		return false
	}
	return config.IsWeakDevSecret(pw)
}

func hasWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
