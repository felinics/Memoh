// Package harness supplies live PostgreSQL 18 and Redis 8 infrastructure for Memoh and host-module E2E tests
// using a shared pre-migrated template database and per-test Redis key prefixes.
package harness

import (
	"context"
	"flag"
	"fmt"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

const (
	infraStartTimeout         = 2 * time.Minute
	infraCloseTimeout         = 30 * time.Second
	testRolePoolMaxConns      = int32(8)
	defaultTestFrontendOrigin = "http://localhost:3000"
	defaultTestLoopbackOrigin = "http://127.0.0.1:3000"
)

var sharedInfra = &sharedInfraState{}

// Stack holds isolated per-test API, migrator, and worker connection settings backed by PostgreSQL 18 and Redis 8.
type Stack struct {
	// API holds the customer/staff API process configuration for this isolated test stack.
	API bootstrap.APIConfig
	// Migrator holds the role_migrator configuration for applying schema migrations.
	Migrator db.MigrateConfig
	// WorkerDB holds the role_worker pool configuration for background River workers.
	WorkerDB db.PoolConfig
	// DB is the isolated cloned PostgreSQL 18 TestDatabase backing this stack.
	DB *dbtest.TestDatabase
	// PreMigrated reports whether DB was cloned from a pre-migrated template database.
	PreMigrated bool
}

// OSSApp bundles a live PostgreSQL 18 and Redis 8 OSS application stack with running HTTP test servers.
type OSSApp struct {
	// Stack holds the isolated database, migrator, worker, and API configuration.
	Stack Stack
	// Deps holds the opened PostgreSQL 18 role pools, Redis client, River enqueuer, and optional overrides.
	Deps bootstrap.InfraDeps
	// Assembly holds the wired OSS bootstrap domain modules and routers.
	Assembly *bootstrap.Assembly
	// Servers holds the constructed Public and InternalRPC http.Server instances.
	Servers bootstrap.HTTPServers
	// Public is the running customer-plane httptest.Server (TLS by default, or plain HTTP with WithPlainHTTP).
	Public *httptest.Server
	// Flags is the mutable in-memory feature flag store wired into Deps.Flags.
	Flags *flags.Store
	// Mailer captures IAM transactional emails delivered through River when WithMemoryMailer is enabled.
	Mailer *MemoryMailer
}

// OSSAppOption customizes StartOSSApp boot behavior.
type OSSAppOption func(*ossAppOptions)

type ossAppOptions struct {
	withMemoryMailer         bool
	withWorker               bool
	withAgentWorker          bool
	withRedis                bool
	plainHTTP                bool
	noviceOSSDefaults        bool
	configMutators           []func(*bootstrap.APIConfig)
	workspaceConfig          *workspace.Config
	registerEventSubscribers []func(*events.SubscriberRegistry)
}

type (
	workerFuncModule   func(*jobs.Registry)
	eventSubFuncModule func(*events.SubscriberRegistry)
)

type sharedInfraState struct {
	mu          sync.Mutex
	managed     bool
	clusterSpec dbtest.ClusterSpec
	pg          *dbtest.TemplateCluster
	rd          *redistest.TestRedis
	initErr     error
	initialized bool
	preMigrated bool
}

// OSSClusterSpec includes all OSS River schemas (platform + isolated AgentCore wakeups).
func OSSClusterSpec() dbtest.ClusterSpec {
	return dbtest.ClusterSpec{
		TemplateKey: dbtest.MigrationFingerprint(
			"oss_full",
			bootstrap.RiverMigrationFingerprint(app.RiverMigrateOptions()),
			migrations.FS,
		),
		Migrate: bootstrap.RunMigrations,
	}
}

// WithMemoryMailer injects a test-only transactional MemoryMailer via IAM SPI and registers its
// River worker task so OSS IAM tests can exercise OTP, email-change, break-glass, and invitation flows
// without external email providers or notifications dependencies.
func WithMemoryMailer() OSSAppOption {
	return func(o *ossAppOptions) {
		o.withMemoryMailer = true
	}
}

// WithWorker starts the OSS platform River worker against the isolated stack using bootstrap.AssembleWorkers.
func WithWorker() OSSAppOption {
	return func(o *ossAppOptions) {
		o.withWorker = true
	}
}

// WithAgentWorker starts an isolated AgentCore session wakeup worker on its own role_worker pool.
func WithAgentWorker() OSSAppOption {
	return func(o *ossAppOptions) {
		o.withAgentWorker = true
	}
}

// WithWorkspaceConfig supplies the standalone host's workspace release policy.
func WithWorkspaceConfig(c workspace.Config) OSSAppOption {
	return func(o *ossAppOptions) { o.workspaceConfig = &c }
}

// WithConfigMutator registers a callback to customize bootstrap.APIConfig before assembly and server startup.
func WithConfigMutator(fn func(*bootstrap.APIConfig)) OSSAppOption {
	return func(o *ossAppOptions) {
		if fn != nil {
			o.configMutators = append(o.configMutators, fn)
		}
	}
}

// WithEventSubscribers registers additional domain event subscribers on both the API publisher
// and the optional background River worker in StartOSSApp.
func WithEventSubscribers(fn func(*events.SubscriberRegistry)) OSSAppOption {
	return func(o *ossAppOptions) {
		if fn != nil {
			o.registerEventSubscribers = append(o.registerEventSubscribers, fn)
		}
	}
}

// WithPlainHTTP starts Public and Admin test servers over plain HTTP with AllowLocalPlainHTTP enabled.
func WithPlainHTTP() OSSAppOption {
	return func(o *ossAppOptions) {
		o.plainHTTP = true
	}
}

// WithRedis preserves the isolated test Redis configuration allocated for the stack,
// allowing WithNoviceOSSDefaults tests to opt into Redis-backed capabilities such as terminals.
func WithRedis() OSSAppOption {
	return func(o *ossAppOptions) {
		o.withRedis = true
	}
}

// WithNoviceOSSDefaults boots the OSS stack from pure novice self-hosting defaults:
// env=production, security.transport_mode=private_network, single security.secret_key (HKDF),
// no admin plane, internal_rpc.enabled=false, tenancy.mode=single_tenant,
// admission={open_signup:false, waitlist_enabled:false, allow_tenant_invite_signup:true},
// local_password.enabled=true, WebAuthn disabled, and zero Redis.
func WithNoviceOSSDefaults() OSSAppOption {
	return func(o *ossAppOptions) {
		o.noviceOSSDefaults = true
	}
}

// RunWithSharedInfra runs m with lazily initialized, process-wide shared PostgreSQL 18 (pre-migrated once
// via spec when spec.Migrate is non-nil) and Redis 8 connections, releasing both automatically when m finishes.
// Pure unit-test runs that never invoke Start or StartEmpty open zero external connections.
func RunWithSharedInfra(m *testing.M, spec dbtest.ClusterSpec) int {
	flag.Parse()

	sharedInfra.mu.Lock()
	sharedInfra.managed = true
	sharedInfra.clusterSpec = spec
	sharedInfra.pg = nil
	sharedInfra.rd = nil
	sharedInfra.initErr = nil
	sharedInfra.initialized = false
	sharedInfra.preMigrated = spec.Migrate != nil
	sharedInfra.mu.Unlock()

	defer teardownSharedInfra()
	return m.Run()
}

// Start clones an isolated database from the shared pre-migrated PostgreSQL 18 template cluster and allocates
// an isolated Redis 8 key prefix. When RunWithSharedInfra is not active, Start connects directly to
// MEMOH_TEST_POSTGRES_DSN and MEMOH_TEST_REDIS_ADDR for the test and cleans up via t.Cleanup.
func Start(t *testing.T) Stack {
	t.Helper()
	return startStack(t, true)
}

// StartEmpty creates an isolated unmigrated database with the canonical 6-role PostgreSQL 18 topology
// and an isolated Redis 8 key prefix, suitable for tests exercising RunMigrations from scratch.
func StartEmpty(t *testing.T) Stack {
	t.Helper()
	return startStack(t, false)
}

// StartOSSApp boots a complete live OSS API stack (migrated database, role pools, Redis, flags store,
// assembled modules, Public and Admin HTTP test servers, plus optional MemoryMailer and River worker)
// and registers all shutdown hooks on t.Cleanup.
func StartOSSApp(t *testing.T, opts ...OSSAppOption) *OSSApp {
	t.Helper()

	cfg := parseOSSAppOptions(opts)
	stack := Start(t)
	configureOSSAppStack(t, &stack, cfg)

	deps := OpenAPI(t, stack.API)
	if cfg.workspaceConfig != nil {
		deps.Workspace = cfg.workspaceConfig
		// The API host borrows the worker pool only to assume role_system_ro.
		deps.SystemReader = stack.DB.OpenRolePool(t, dbtest.RoleWorker, testRolePoolMaxConns)
	}
	modes := flags.NewStore(nil, nil)
	deps.FlagStore = modes

	ext, mailer := buildOSSAppExtension(cfg)

	asm, err := bootstrap.AssembleWithExtension(stack.API, deps, ext)
	if err != nil {
		t.Fatalf("harness: bootstrap.AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	servers := bootstrap.NewHTTPServers(stack.API, asm, nil)
	pubSrv := startOSSAppServers(t, servers, cfg.plainHTTP)
	if cfg.withWorker {
		assembleWorkers := func(d bootstrap.InfraDeps) (*bootstrap.WorkerAssembly, error) {
			return bootstrap.AssembleWorkersWithExtension(d, ext)
		}
		startWorker(t, stack, assembleWorkers)
	}
	if cfg.withAgentWorker {
		StartAgentWorker(t, stack)
	}

	return &OSSApp{
		Stack:    stack,
		Deps:     deps,
		Assembly: asm,
		Servers:  servers,
		Public:   pubSrv,
		Flags:    modes,
		Mailer:   mailer,
	}
}

func buildOSSAppExtension(cfg ossAppOptions) (bootstrap.Extension, *MemoryMailer) {
	var (
		mailer  *MemoryMailer
		iamExt  iamspi.Extension
		modules []any
	)
	if cfg.withMemoryMailer {
		mailer = NewMemoryMailer()
		iamExt.Mailer = mailer
		modules = append(modules, workerFuncModule(mailer.RegisterWorker))
	}
	if len(cfg.registerEventSubscribers) > 0 {
		callbacks := cfg.registerEventSubscribers
		modules = append(modules, eventSubFuncModule(func(reg *events.SubscriberRegistry) {
			for _, fn := range callbacks {
				fn(reg)
			}
		}))
	}
	if iamExt.Mailer == nil && len(modules) == 0 {
		return bootstrap.Extension{}, mailer
	}
	return bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				IAM:     iamExt,
				Modules: modules,
			}
		},
	}, mailer
}

func (fn workerFuncModule) RegisterWorkers(reg *jobs.Registry) {
	fn(reg)
}

func (fn eventSubFuncModule) RegisterEventSubscribers(reg *events.SubscriberRegistry) {
	fn(reg)
}

func parseOSSAppOptions(opts []OSSAppOption) ossAppOptions {
	var cfg ossAppOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func configureOSSAppStack(t *testing.T, stack *Stack, cfg ossAppOptions) {
	t.Helper()

	if cfg.noviceOSSDefaults {
		isolatedRedis := stack.API.Redis
		novice := bootstrap.DefaultAllInOneConfig().ToAPIConfig()
		novice.Env = "production"
		novice.Security = bootstrap.SecurityConfig{
			SecretKey:     config.NewSecret("novice-selfhost-master-key-32-chars-minimum!"),
			TransportMode: bootstrap.TransportModePrivateNetwork,
		}
		novice.DB = stack.DB.PoolConfig(dbtest.RoleAppTenant, testRolePoolMaxConns)
		if cfg.withRedis {
			novice.Redis = isolatedRedis
		} else {
			novice.Redis = redis.Config{}
		}
		novice.Edge.TrustedOrigins = []string{defaultTestFrontendOrigin, defaultTestLoopbackOrigin}
		novice.Edge.AllowLocalPlainHTTP = true
		novice.IAM.PublicBaseURL = "http://localhost:18080"
		novice.IAM.FrontendBaseURL = defaultTestFrontendOrigin
		stack.API = novice
	}
	if cfg.plainHTTP {
		stack.API.Edge.AllowLocalPlainHTTP = true
	}
	for _, mutate := range cfg.configMutators {
		mutate(&stack.API)
	}
	if cfg.noviceOSSDefaults {
		if err := stack.API.Validate(); err != nil {
			t.Fatalf("harness: novice APIConfig.Validate: %v", err)
		}
	}
	if !stack.PreMigrated {
		if err := bootstrap.RunMigrations(t.Context(), stack.Migrator); err != nil {
			t.Fatalf("harness: run migrations: %v", err)
		}
	}
}

func startOSSAppServers(t *testing.T, servers bootstrap.HTTPServers, plainHTTP bool) *httptest.Server {
	t.Helper()
	pubSrv := httptest.NewTestServer(t, servers.Public.Handler)
	startTestServer(pubSrv, plainHTTP)
	return pubSrv
}

// NewBrowser returns an independent browser session targeting a.Public.
func (a *OSSApp) NewBrowser(t *testing.T) Browser {
	t.Helper()
	return NewBrowser(t, a.Public)
}

// OpenMigrator opens a verified role_migrator connection targeting a.Stack.Migrator.
func (a *OSSApp) OpenMigrator(t *testing.T) *pgx.Conn {
	t.Helper()
	return OpenMigrator(t, a.Stack.Migrator)
}

// OpenAPI opens real tenant pool plus optional Redis for bootstrap assembly.
func OpenAPI(t *testing.T, cfg bootstrap.APIConfig) bootstrap.InfraDeps {
	t.Helper()
	testDB := &dbtest.TestDatabase{
		App: cfg.DB.DSN.ExposeSecret(),
	}
	pool := testDB.OpenRolePool(t, dbtest.RoleAppTenant, cfg.DB.MaxConns)
	client := openOptionalTestRedis(t, cfg.Redis, true)
	enq, err := jobs.NewEnqueuer(pool)
	if err != nil {
		t.Fatal(err)
	}
	return bootstrap.InfraDeps{
		Pool:          pool,
		Redis:         client,
		Enqueuer:      enq,
		Env:           cfg.Env,
		I18N:          &cfg.I18N,
		IAM:           &cfg.IAM,
		Notifications: &cfg.Notifications,
	}
}

func startWorker(
	t *testing.T,
	cfg Stack,
	assemble func(bootstrap.InfraDeps) (*bootstrap.WorkerAssembly, error),
) {
	t.Helper()
	testDB := cfg.DB
	if testDB == nil {
		testDB = &dbtest.TestDatabase{Worker: cfg.WorkerDB.DSN.ExposeSecret()}
	}
	pool := testDB.OpenRolePool(t, dbtest.RoleWorker, cfg.WorkerDB.MaxConns)
	enq, err := jobs.NewEnqueuer(pool)
	if err != nil {
		t.Fatal(err)
	}
	workerCfg := jobs.DefaultWorkerConfig()
	workerCfg.FetchPollInterval = 50 * time.Millisecond
	workerCfg.FetchCooldown = 25 * time.Millisecond
	workerCfg.DrainTimeout = 5 * time.Second
	client := openOptionalTestRedis(t, cfg.API.Redis, false)
	wa, err := assemble(bootstrap.InfraDeps{
		Pool:          pool,
		WorkerPool:    pool,
		SystemReader:  pool,
		Enqueuer:      enq,
		Redis:         client,
		Env:           cfg.API.Env,
		Worker:        &workerCfg,
		Security:      &cfg.API.Security,
		I18N:          &cfg.API.I18N,
		IAM:           &cfg.API.IAM,
		Notifications: &cfg.API.Notifications,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wa.Close() })
	workerClient, err := jobs.NewWorkerClient(pool, wa.Registry, workerCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := workerClient.Start(context.WithoutCancel(t.Context())); err != nil {
		t.Fatal(err)
	}
	drainer := jobs.NewDrainStop(workerClient, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		if err := drainer.Wait(ctx); err != nil {
			t.Errorf("stop River worker: %v", err)
		}
	})
}

// StartAgentWorker starts an isolated AgentCore wakeup worker against stack on its own role_worker pool.
func StartAgentWorker(t *testing.T, cfg Stack) {
	t.Helper()
	testDB := cfg.DB
	if testDB == nil {
		testDB = &dbtest.TestDatabase{Worker: cfg.WorkerDB.DSN.ExposeSecret()}
	}
	pool := testDB.OpenRolePool(t, dbtest.RoleWorker, cfg.WorkerDB.MaxConns)
	redisClient := openOptionalTestRedis(t, cfg.API.Redis, true)
	agentCfg := bootstrap.DefaultAgentWorkerConfig()
	agentCfg.Env = cfg.API.Env
	agentCfg.Security = cfg.API.Security
	agentCfg.Redis = cfg.API.Redis
	agentCfg.LLMRequests = cfg.API.LLMRequests
	agentCfg.AgentWorker.FetchPollInterval = 50 * time.Millisecond
	agentCfg.AgentWorker.FetchCooldown = 25 * time.Millisecond
	agentCfg.AgentWorker.DrainTimeout = 5 * time.Second

	agentAsm, err := bootstrap.AssembleAgentWorker(agentCfg, bootstrap.AgentWorkerDeps{
		Pool:  pool,
		Redis: redisClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agentAsm.Close() })
	drainer, err := agentAsm.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		if err := drainer.Wait(ctx); err != nil {
			t.Errorf("stop AgentCore wakeup worker: %v", err)
		}
	})
}

// OpenMigrator returns the non-bypass schema owner connection for test setup and FORCE RLS assertions.
func OpenMigrator(t *testing.T, cfg db.MigrateConfig) *pgx.Conn {
	t.Helper()
	return (&dbtest.TestDatabase{Name: "migrator", Migrator: cfg.DSN.ExposeSecret()}).OpenMigrator(t)
}

func openOptionalTestRedis(t *testing.T, cfg redis.Config, ping bool) *redis.Client {
	t.Helper()
	if !cfg.Enabled() {
		return nil
	}
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if ping {
		if pingErr := client.Ping(t.Context()); pingErr != nil {
			t.Fatalf("ping Redis: %v", pingErr)
		}
	}
	return client
}

func startTestServer(srv *httptest.Server, plainHTTP bool) {
	if plainHTTP {
		srv.Start()
	} else {
		srv.StartTLS()
	}
}

func startStack(t *testing.T, fromTemplate bool) Stack {
	t.Helper()
	dbtest.RequirePostgres(t)
	redistest.RequireRedis(t)

	cluster, rd, preMigrated := acquireInfra(t)
	var testDB *dbtest.TestDatabase
	if fromTemplate {
		testDB = cluster.NewDatabase(t)
	} else {
		testDB = cluster.NewEmptyDatabase(t)
		preMigrated = false
	}
	return buildStackConfig(t, testDB, rd.NewConfig(), preMigrated)
}

func acquireInfra(t *testing.T) (*dbtest.TemplateCluster, *redistest.TestRedis, bool) {
	t.Helper()

	sharedInfra.mu.Lock()
	if sharedInfra.pg != nil && sharedInfra.rd != nil {
		pg, rd, preMig := sharedInfra.pg, sharedInfra.rd, sharedInfra.preMigrated
		sharedInfra.mu.Unlock()
		return pg, rd, preMig
	}
	if sharedInfra.managed {
		if !sharedInfra.initialized {
			sharedInfra.pg, sharedInfra.rd, sharedInfra.initErr = openInfraPair(context.WithoutCancel(t.Context()), sharedInfra.clusterSpec)
			sharedInfra.initialized = true
		}
		pg, rd, err, preMig := sharedInfra.pg, sharedInfra.rd, sharedInfra.initErr, sharedInfra.preMigrated
		sharedInfra.mu.Unlock()
		if err != nil {
			t.Fatalf("harness: open shared PostgreSQL 18 + Redis 8 infrastructure: %v", err)
		}
		return pg, rd, preMig
	}
	sharedInfra.mu.Unlock()

	pg, rd, err := openInfraPair(t.Context(), dbtest.ClusterSpec{})
	if err != nil {
		t.Fatalf("harness: open PostgreSQL 18 + Redis 8 infrastructure: %v", err)
	}
	t.Cleanup(func() {
		closeInfraPair(context.WithoutCancel(t.Context()), pg, rd)
	})
	return pg, rd, false
}

func openInfraPair(
	ctx context.Context,
	spec dbtest.ClusterSpec,
) (*dbtest.TemplateCluster, *redistest.TestRedis, error) {
	startCtx, cancel := context.WithTimeout(ctx, infraStartTimeout)
	defer cancel()

	var (
		pg    *dbtest.TemplateCluster
		rd    *redistest.TestRedis
		pgErr error
		rdErr error
		wg    sync.WaitGroup
	)
	wg.Go(func() {
		pg, pgErr = dbtest.OpenTemplateCluster(startCtx, spec)
	})
	wg.Go(func() {
		rd, rdErr = redistest.OpenRedis(startCtx)
	})
	wg.Wait()

	if pgErr != nil || rdErr != nil {
		closeInfraPair(context.WithoutCancel(ctx), pg, rd)
		if pgErr != nil {
			return nil, nil, fmt.Errorf("postgres: %w", pgErr)
		}
		return nil, nil, fmt.Errorf("redis: %w", rdErr)
	}
	return pg, rd, nil
}

func teardownSharedInfra() {
	sharedInfra.mu.Lock()
	pg, rd := sharedInfra.pg, sharedInfra.rd
	sharedInfra.pg = nil
	sharedInfra.rd = nil
	sharedInfra.managed = false
	sharedInfra.initialized = false
	sharedInfra.mu.Unlock()

	closeInfraPair(context.Background(), pg, rd)
}

func closeInfraPair(ctx context.Context, pg *dbtest.TemplateCluster, rd *redistest.TestRedis) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), infraCloseTimeout)
	defer cancel()

	var wg sync.WaitGroup
	if pg != nil {
		wg.Go(func() {
			if err := pg.Close(closeCtx); err != nil {
				fmt.Fprintf(os.Stderr, "harness: close shared postgres: %v\n", err)
			}
		})
	}
	if rd != nil {
		wg.Go(func() {
			if err := rd.Close(closeCtx); err != nil {
				fmt.Fprintf(os.Stderr, "harness: close shared redis: %v\n", err)
			}
		})
	}
	wg.Wait()
}

func buildStackConfig(t *testing.T, testDB *dbtest.TestDatabase, redisCfg redis.Config, preMigrated bool) Stack {
	t.Helper()
	all := bootstrap.DefaultAllInOneConfig()
	all.Env = "test"
	all.Security.TransportMode = bootstrap.TransportModePrivateNetwork
	all.Edge.TrustedOrigins = []string{defaultTestFrontendOrigin, defaultTestLoopbackOrigin}
	all.Edge.AllowLocalPlainHTTP = true
	all.InternalRPC.Enabled = true
	all.InternalRPC.SharedSecret = config.NewSecret(uuid.NewV4().String())
	all.DB = testDB.PoolConfig(dbtest.RoleAppTenant, testRolePoolMaxConns)
	all.WorkerDB = testDB.PoolConfig(dbtest.RoleWorker, testRolePoolMaxConns)
	all.Migrator.DSN = config.NewSecret(testDB.Migrator)
	all.Redis = redisCfg
	all.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	all.IAM.Admission = iam.AdmissionConfig{
		OpenSignup:              true,
		AllowTenantInviteSignup: true,
	}
	all.IAM.LocalPassword.Enabled = false
	all.IAM.WebAuthn = iam.WebAuthnConfig{
		RPID:             "localhost",
		RPDisplayName:    "Memoh",
		RPOrigins:        []string{defaultTestFrontendOrigin},
		AllowLegacyES256: new(true),
	}
	all.IAM.TOTPEncryptionKey = config.NewSecret("dev-only-totp-encryption-key-32bytes!")
	all.IAM.OTPPepper = config.NewSecret(uuid.NewV4().String())
	all.Security.PaginationCursor.EncryptionKey = config.NewSecret("dev-only-pagination-cursor-key-32b!")
	all.Security.WorkspaceForwarding.EncryptionKey = config.NewSecret("dev-only-workspace-forwarding-32b!")
	return Stack{
		API:         all.ToAPIConfig(),
		Migrator:    all.Migrator,
		WorkerDB:    all.WorkerDB,
		DB:          testDB,
		PreMigrated: preMigrated,
	}
}
