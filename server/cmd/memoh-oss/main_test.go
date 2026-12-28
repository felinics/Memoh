package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/db/migrations"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/buildinfo"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

var ossRuntimeCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	TemplateKey: dbtest.MigrationFingerprint("oss_full", jobs.MigrateOptionsFingerprint(app.RiverMigrateOptions()), migrations.FS),
	Migrate:     bootstrap.RunMigrations,
})

type ossTestBGModule struct {
	fn func(context.Context) error
}

func TestMain(m *testing.M) {
	os.Exit(ossRuntimeCluster.RunMain(m))
}

func (m ossTestBGModule) RunBackground(ctx context.Context) error {
	return m.fn(ctx)
}

func TestOSSConfigAndOfflineAssembly(t *testing.T) {
	t.Parallel()

	ossYAML := filepath.Join("..", "..", "..", "deploy", "configs", "oss.yaml")
	cfg, err := config.Load(defaultOSSConfig(), []string{ossYAML}, "")
	if err != nil {
		t.Fatalf("load oss.yaml failed: %v", err)
	}
	if cfg.Telemetry.ServiceName != "memoh-oss" {
		t.Fatalf("service_name = %q, want memoh-oss", cfg.Telemetry.ServiceName)
	}
	if cfg.Telemetry.LogFormat != "text" {
		t.Fatalf("log_format = %q, want text", cfg.Telemetry.LogFormat)
	}
	if cfg.InternalRPC.Enabled {
		t.Fatalf("expected internal_rpc disabled by default in oss.yaml, got %v", cfg.InternalRPC.Enabled)
	}
	if cfg.Redis.Enabled() {
		t.Fatalf("expected zero-Redis default in oss.yaml, got %v", cfg.Redis.Addrs)
	}
	if !cfg.Security.IsPrivateNetwork() {
		t.Fatalf("expected security.transport_mode=private_network in oss.yaml, got %q", cfg.Security.TransportMode)
	}
	if !slices.Contains(cfg.Edge.TrustedOrigins, "http://127.0.0.1:3000") || !slices.Contains(cfg.Edge.TrustedOrigins, "http://localhost:3000") {
		t.Fatalf("expected localhost and 127.0.0.1 trusted origins in oss.yaml, got %v", cfg.Edge.TrustedOrigins)
	}
	if !cfg.IAM.WebAuthn.Enabled() || cfg.IAM.WebAuthn.RPID != "localhost" || !slices.Contains(cfg.IAM.WebAuthn.RPOrigins, "http://localhost:3000") {
		t.Fatalf("expected localhost WebAuthn config in oss.yaml, got %+v", cfg.IAM.WebAuthn)
	}
	if cfg.DB.DSN.IsEmpty() || cfg.WorkerDB.DSN.IsEmpty() || cfg.Migrator.DSN.IsEmpty() {
		t.Fatal("expected non-empty db.dsn, worker_db.dsn, and migrator.dsn in 6-role local oss.yaml")
	}
	if !strings.Contains(cfg.WorkerDB.DSN.ExposeSecret(), "role_worker") {
		t.Fatalf("expected oss.yaml worker_db.dsn to use role_worker, got redacted non-worker DSN")
	}
	if cfg.IAM.Tenancy.Mode != iampub.TenancyModeSingle ||
		cfg.IAM.Admission.OpenSignup || !cfg.IAM.Admission.AllowTenantInviteSignup ||
		!cfg.IAM.LocalPassword.Enabled {
		t.Fatalf("unexpected OSS IAM defaults: tenancy=%q admission=%+v password=%v",
			cfg.IAM.Tenancy.Mode, cfg.IAM.Admission, cfg.IAM.LocalPassword.Enabled)
	}
	if cfg.IAM.AvatarStorage.Driver != storage.DriverLocal || cfg.IAM.AvatarStorage.Local.Dir != "/tmp/memoh-oss-avatars" {
		t.Fatalf("unexpected OSS avatar_storage defaults: %+v", cfg.IAM.AvatarStorage)
	}
	cfg.IAM.AvatarStorage.Local.Dir = t.TempDir()

	asm, err := bootstrap.AssembleWithExtension(cfg.ToAPIConfig(), bootstrap.InfraDeps{}, bootstrap.Extension{})
	if err != nil {
		t.Fatalf("AssembleWithExtension failed: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })
	if err := asm.PublicRegistrar.ValidateAllAnnotated(); err != nil {
		t.Fatalf("PublicRegistrar.ValidateAllAnnotated failed: %v", err)
	}
	if asm.InternalRegistrar != nil {
		t.Fatal("expected nil InternalRegistrar when optional plane is disabled")
	}
	if asm.IAM == nil || asm.Notifications == nil || asm.Site == nil {
		t.Fatal("expected non-nil IAM, Notifications, and Site modules on OSS assembly")
	}

	// Readiness checks omit Redis cleanly when redisClient is nil and include it when configured.
	checksNoRedis := buildOSSReadinessChecks(&ossRuntimeDeps{pool: &db.Pool{}})
	if len(checksNoRedis) != 1 || checksNoRedis[0].Name != "db" {
		t.Fatalf("expected only db readiness check without Redis, got %+v", checksNoRedis)
	}
	checksWithRedis := buildOSSReadinessChecks(&ossRuntimeDeps{
		pool:            &db.Pool{},
		redisClient:     &redis.Client{},
		workerPool:      &db.Pool{},
		agentWorkerPool: &db.Pool{},
		agentEventsPool: &db.Pool{},
	})
	if len(checksWithRedis) != 4 || checksWithRedis[1].Name != "redis" || checksWithRedis[2].Name != "worker_db" || checksWithRedis[3].Name != "agent_worker_db" {
		t.Fatalf("expected db + redis + worker_db + agent_worker_db readiness checks, got %+v", checksWithRedis)
	}
}

// clearMemohEnv isolates tests that load MEMOH_* environment variables from inherited shell state.
func clearMemohEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(key, "MEMOH_") {
			continue
		}
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
	}
}

func TestZeroFilePureEnvBootAndStrictExplicitMissingConfig(t *testing.T) {
	clearMemohEnv(t)
	t.Setenv("MEMOH_DB__DSN", "postgres://memoh:StrongSelfHostPass#2026@postgres:5432/memoh?sslmode=disable")
	t.Setenv("MEMOH_SECURITY__SECRET_KEY", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08")

	cfg, err := loadOSSConfig("")
	if err != nil {
		t.Fatalf("zero-file loadOSSConfig(\"\") failed: %v", err)
	}
	if cfg.Env != "production" || !cfg.Security.IsPrivateNetwork() {
		t.Fatalf("unexpected default OSS env/transport: env=%q transport=%q", cfg.Env, cfg.Security.TransportMode)
	}
	if cfg.InternalRPC.Enabled || cfg.Redis.Enabled() {
		t.Fatalf("unexpected optional planes/redis in zero-file boot: internal=%v redis=%v",
			cfg.InternalRPC.Enabled, cfg.Redis.Enabled())
	}
	if !cfg.Migrator.DSN.IsEmpty() || cfg.EffectiveMigratorConfig().DSN.ExposeSecret() != cfg.DB.DSN.ExposeSecret() {
		t.Fatal("expected zero-file boot to fall back migrator.dsn to db.dsn")
	}

	// Explicit missing -config path MUST fail strictly.
	missingPath := filepath.Join(t.TempDir(), "missing.yaml")
	if _, missingErr := loadOSSConfig(missingPath); !errors.Is(missingErr, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for missing explicit -config path, got %v", missingErr)
	}
}

// Enabling Redis alone (with agent_worker.enabled=false) keeps existing 28-conn single-DSN deployments valid.
func setOperatorPoolEnv(t *testing.T) {
	t.Helper()
	t.Setenv("MEMOH_REDIS__ADDRS", "redis:6379")
	t.Setenv("MEMOH_DB__MAX_CONNS", "28")
}

func TestResetPasswordCommandValidationAndNoSecretLeak(t *testing.T) {
	clearMemohEnv(t)
	t.Setenv("MEMOH_DB__DSN", "postgres://memoh:StrongSelfHostPass#2026@postgres:5432/memoh?sslmode=disable")
	t.Setenv("MEMOH_SECURITY__SECRET_KEY", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08")

	var stdout, stderr bytes.Buffer
	if code := runResetPasswordWithRunner(t.Context(), nil, strings.NewReader("pass\n"), &stdout, &stderr, nil); code != 2 {
		t.Fatalf("missing -email exit code = %d, want 2", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runResetPasswordWithRunner(t.Context(), []string{"-email", "admin@example.com", "extra-arg"}, strings.NewReader("pass\n"), &stdout, &stderr, nil); code != 2 {
		t.Fatalf("unexpected positional arg exit code = %d, want 2", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runResetPasswordWithRunner(t.Context(), []string{"-email", "admin@example.com", "-password-stdin"}, strings.NewReader("\r\n"), &stdout, &stderr, nil); code != 1 {
		t.Fatalf("empty stdin password exit code = %d, want 1", code)
	}

	const (
		targetEmail    = "owner@example.com"
		secretPassword = "Correct Horse Battery Staple 2026!"
	)
	setOperatorPoolEnv(t)
	var gotEmail, gotPassword string
	stdout.Reset()
	stderr.Reset()
	code := runResetPasswordWithRunner(
		t.Context(),
		[]string{"-email", " " + targetEmail + " ", "-password-stdin"},
		strings.NewReader(secretPassword+"\r\n"),
		&stdout,
		&stderr,
		func(_ context.Context, cfg bootstrap.AllInOneConfig, email, newPassword string, _ *slog.Logger) error {
			if cfg.DB.DSN.IsEmpty() {
				t.Error("expected loaded DB DSN in reset-password runner")
			}
			gotEmail = email
			gotPassword = newPassword
			return nil
		},
	)
	if code != 0 {
		t.Fatalf("valid reset-password exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if gotEmail != targetEmail || gotPassword != secretPassword {
		t.Fatalf("runner received email=%q password_match=%v", gotEmail, gotPassword == secretPassword)
	}
	combinedOut := stdout.String() + "\n" + stderr.String()
	if strings.Contains(combinedOut, secretPassword) || strings.Contains(combinedOut, targetEmail) {
		t.Fatalf("reset-password output leaked sensitive input: %q", combinedOut)
	}

	// Runner error propagates cleanly as exit code 1 without leaking password.
	stdout.Reset()
	stderr.Reset()
	failCode := runResetPasswordWithRunner(
		t.Context(),
		[]string{"-email", targetEmail, "-password-stdin"},
		strings.NewReader(secretPassword+"\n"),
		&stdout,
		&stderr,
		func(context.Context, bootstrap.AllInOneConfig, string, string, *slog.Logger) error {
			return errors.New("user not found")
		},
	)
	if failCode != 1 || !strings.Contains(stderr.String(), "user not found") || strings.Contains(stderr.String(), secretPassword) {
		t.Fatalf("unexpected failure handling: code=%d stderr=%q", failCode, stderr.String())
	}
}

func TestVersionFlagOutputAndTelemetryDefault(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	if err := printVersion(&out); err != nil {
		t.Fatalf("printVersion: %v", err)
	}
	want := buildinfo.Current().String() + "\n"
	if out.String() != want {
		t.Fatalf("version output = %q, want %q", out.String(), want)
	}

	cfg := defaultOSSConfig()
	applyBuildInfoDefaults(&cfg)
	if strings.TrimSpace(cfg.Telemetry.SentryRelease) != buildinfo.ServiceVersion() {
		t.Fatalf("default Telemetry.SentryRelease = %q, want %q", cfg.Telemetry.SentryRelease, buildinfo.ServiceVersion())
	}

	cfg.Telemetry.SentryRelease = "v9.9.9"
	applyBuildInfoDefaults(&cfg)
	if cfg.Telemetry.SentryRelease != "v9.9.9" {
		t.Fatalf("explicit Telemetry.SentryRelease overwritten: got %q", cfg.Telemetry.SentryRelease)
	}
}

func TestWorkerInfraDepsDoesNotPromoteTenantPoolToSystemReader(t *testing.T) {
	t.Parallel()

	tenantPool := &db.Pool{}
	workerPool := &db.Pool{}
	cfg := defaultOSSConfig().ToWorkerProcessConfig()

	// Without a dedicated workerPool (role_worker), SystemReader and WorkerPool must stay nil.
	withoutWorker := buildOSSWorkerInfraDeps(cfg, nil, &ossRuntimeDeps{pool: tenantPool}, nil)
	if withoutWorker.Pool != tenantPool {
		t.Fatalf("expected fallback execution Pool=tenantPool, got %p", withoutWorker.Pool)
	}
	if withoutWorker.WorkerPool != nil || withoutWorker.SystemReader != nil {
		t.Fatalf("must not promote tenant pool to WorkerPool/SystemReader: worker=%v sys=%v", withoutWorker.WorkerPool, withoutWorker.SystemReader)
	}

	// With a dedicated workerPool (role_worker), both WorkerPool and SystemReader point to workerPool.
	withWorker := buildOSSWorkerInfraDeps(cfg, nil, &ossRuntimeDeps{pool: tenantPool, workerPool: workerPool}, nil)
	if withWorker.Pool != workerPool || withWorker.WorkerPool != workerPool || withWorker.SystemReader != workerPool {
		t.Fatalf("expected dedicated workerPool wired across Pool/WorkerPool/SystemReader")
	}

	// Offline worker assembly returns a closable WorkerAssembly cleanly.
	workerAsm, err := bootstrap.AssembleWorkers(buildOSSWorkerInfraDeps(cfg, nil, &ossRuntimeDeps{}, nil))
	if err != nil {
		t.Fatalf("AssembleWorkers failed: %v", err)
	}
	if workerAsm == nil || workerAsm.Registry == nil {
		t.Fatal("expected non-nil WorkerAssembly and Registry")
	}
	if err := workerAsm.Close(); err != nil {
		t.Fatalf("workerAsm.Close failed: %v", err)
	}
}

func TestOSSReadinessDuringEventStoreOutage(t *testing.T) {
	dbtest.RequirePostgres(t)
	dbtest.RequireAgentEventsPostgres(t)
	primary := ossRuntimeCluster.NewDatabase(t)
	events := dbtest.OpenCluster(t, dbtest.ClusterSpec{
		DSNEnv: dbtest.AgentEventsPostgresDSNEnv, RoleSpecs: dbtest.AgentEventsRoleSpecs(), Migrate: bootstrap.RunAgentEventMigrations,
	}).NewDatabase(t)
	cfg := defaultOSSConfig().AllInOneConfig
	cfg.AgentWorker.Enabled, cfg.AgentEvents.Enabled = true, true
	cfg.AgentEvents.DB = events.PoolConfig(dbtest.RoleWorker, 2)
	deps := &ossRuntimeDeps{pool: primary.OpenRolePool(t, dbtest.RoleAppTenant, 2), workerPool: primary.OpenRolePool(t, dbtest.RoleWorker, 2)}
	if err := initOSSAgentEventsPool(t.Context(), cfg, deps, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	router := httpkit.NewRouter()
	router.RegisterProbes(buildOSSReadinessChecks(deps)...)
	for _, tc := range []struct {
		pool *db.Pool
		want int
	}{{deps.agentEventsPool, http.StatusOK}, {deps.pool, http.StatusServiceUnavailable}} {
		tc.pool.Close()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
		if rec.Code != tc.want {
			t.Fatalf("/readyz = %d %s, want %d", rec.Code, rec.Body, tc.want)
		}
	}
}

func TestCanceledSingleDSNPreflightCannotEnableOwnerTimers(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := defaultOSSConfig().AllInOneConfig
	deps := &ossRuntimeDeps{}
	if err := initOSSAgentEventsPool(ctx, cfg, deps, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	cfg.AgentWorker.Enabled = true
	if err := initOSSAgentEventsPool(ctx, cfg, deps, nil, nil, nil); !errors.Is(err, context.Canceled) || deps.ownerTimers || deps.agentEventsPool != nil {
		t.Fatalf("canceled single DSN preflight: %v", err)
	}
}

func TestEmbeddedAwaitReaderRequiresCompleteVisibility(t *testing.T) {
	dbtest.RequirePostgres(t)
	database := ossRuntimeCluster.NewDatabase(t)
	cfg := defaultOSSConfig().AllInOneConfig
	cfg.AgentWorker.Enabled = true
	deps := &ossRuntimeDeps{pool: database.OpenRolePool(t, dbtest.RoleAppTenant, 2)}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	if err := initOSSAgentEventsPool(t.Context(), cfg, deps, logger, nil, nil); err == nil || deps.ownerTimers {
		t.Fatal("a tenant connection alone must not certify a drained database")
	}
	if strings.Contains(logs.String(), "stage=pending_intents result=ok") || !strings.Contains(logs.String(), "stage=disable_system_reads result=failed") {
		t.Fatalf("owner fallback must not certify intent visibility: %s", logs.String())
	}
	deps.workerPool = database.OpenRolePool(t, dbtest.RoleWorker, 2)
	if err := initOSSAgentEventsPool(t.Context(), cfg, deps, nil, nil, nil); err != nil || deps.ownerTimers {
		t.Fatalf("dedicated worker preflight: %v", err)
	}
	shared := &ossRuntimeDeps{pool: deps.workerPool}
	if err := initOSSAgentEventsPool(t.Context(), cfg, shared, nil, nil, nil); err != nil || shared.ownerTimers {
		t.Fatalf("a shared worker role must still switch roles: %v", err)
	}
}

func TestWorkspaceRetentionUsesDedicatedWorkerPool(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	ctx := t.Context()
	database := ossRuntimeCluster.NewDatabase(t)
	deps := &ossRuntimeDeps{pool: database.OpenRolePool(t, dbtest.RoleAppTenant, 2)}
	cfg := defaultOSSConfig()
	cfg.Security.SecretKey = config.NewSecret("self-hosted-test-master-secret-32-chars")
	cfg.DB = database.PoolConfig(dbtest.RoleAppTenant, 2)
	const retention = "workspace.terminal.retention"
	assemble := func() *bootstrap.WorkerAssembly {
		t.Helper()
		api, err := assembleOSSAPIAssembly(cfg, nil, deps)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = api.Close() })
		workers, err := assembleOSSWorkerAssembly(cfg.AllInOneConfig, nil, deps, api)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = workers.Close() })
		if slices.Contains(workers.Registry.Kinds(), "workspace.terminal.spawn") {
			t.Fatal("a background worker could start a command")
		}
		return workers
	}
	if slices.Contains(assemble().Registry.PeriodicIDs(), retention) {
		t.Fatal("single-DSN deployment scheduled a cross-tenant scan")
	}

	cfg.WorkerDB = database.PoolConfig(dbtest.RoleWorker, 2)
	deps.workerPool = database.OpenRolePool(t, dbtest.RoleWorker, 2)
	workers := assemble()
	// The API pool must not be needed for the scan or the tenant delete.
	deps.pool.Close()
	conn := database.OpenConn(t, dbtest.RoleAppTenant)
	tenant := uuid.NewV7()
	beginTenant := func() {
		t.Helper()
		if _, err := conn.Exec(ctx, `BEGIN`); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); err != nil {
			t.Fatal(err)
		}
	}
	beginTenant()
	id := uuid.NewV7()
	if _, err := conn.Exec(ctx, `INSERT INTO public.ws_workspaces (id, tenant_id, name) VALUES ($1, $2, 'builder')`, id, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.ws_terminals (id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence, result, finished_at)
		VALUES (gen_random_uuid(), $1, $2, gen_random_uuid(), 'old', 1, 'exit', now() - interval '31 days'),
		       (gen_random_uuid(), $1, $2, gen_random_uuid(), 'recent', 1, 'exit', now()),
		       (gen_random_uuid(), $1, $2, gen_random_uuid(), 'running', 1, NULL, NULL)`, tenant, id); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	if err := workers.Registry.RunPeriodic(ctx, retention); err != nil {
		t.Fatal(err)
	}
	beginTenant()
	defer func() { _, _ = conn.Exec(ctx, `ROLLBACK`) }()
	var remaining []string
	if err := conn.QueryRow(ctx, `SELECT array_agg(process_ref ORDER BY process_ref) FROM public.ws_terminals`).Scan(&remaining); err != nil || !slices.Equal(remaining, []string{"recent", "running"}) {
		t.Fatalf("remaining processes = %v, err = %v", remaining, err)
	}
}

func TestRunHealthcheckFlag(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(okSrv.Close)

	unreadySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unreadySrv.Close)

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	closedAddr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close ephemeral listener: %v", err)
	}

	var stderr bytes.Buffer
	if code := runHealthcheck(t.Context(), "nonexistent.yaml", okSrv.URL+"/readyz", &stderr); code != 0 {
		t.Fatalf("200 OK exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on 200 OK, got %q", stderr.String())
	}

	t.Setenv(publicHTTPAddrEnv, okSrv.Listener.Addr().String())
	stderr.Reset()
	if code := runHealthcheck(t.Context(), "nonexistent.yaml", "", &stderr); code != 0 {
		t.Fatalf("env-resolved 200 OK exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}

	stderr.Reset()
	if code := runHealthcheck(t.Context(), "nonexistent.yaml", unreadySrv.URL+"/readyz", &stderr); code != 1 {
		t.Fatalf("503 exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "healthcheck failed:") || !strings.Contains(stderr.String(), "503") {
		t.Fatalf("unexpected 503 stderr = %q", stderr.String())
	}

	stderr.Reset()
	if code := runHealthcheck(t.Context(), "nonexistent.yaml", bootstrap.ReadyzURLFromListenAddr(closedAddr), &stderr); code != 1 {
		t.Fatalf("refused exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "healthcheck failed:") {
		t.Fatalf("unexpected refused stderr = %q", stderr.String())
	}
}

func TestStartOSSBackgroundRunnersDrainsAndCancelsOnUnexpectedExit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		run       func(context.Context) error
		wantMatch func(error) bool
	}{
		{
			name: "error",
			run:  func(context.Context) error { return errors.New("runner failed") },
			wantMatch: func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "runner failed")
			},
		},
		{
			name: "unexpected_context_canceled",
			run:  func(context.Context) error { return context.Canceled },
			wantMatch: func(err error) bool {
				return errors.Is(err, context.Canceled)
			},
		},
		{
			name: "panic",
			run:  func(context.Context) error { panic("boom") },
			wantMatch: func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "panicked")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pubRouter := httpkit.NewRouter()
			pubRouter.RegisterProbes()
			container := app.NewContainer()
			container.Add(ossTestBGModule{fn: tc.run})
			asm := &bootstrap.Assembly{
				Container:    container,
				PublicRouter: pubRouter,
			}

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, nil))
			failedCh := make(chan error, 1)

			bgCtx, cancelBG := context.WithCancel(t.Context())
			defer cancelBG()
			var wg sync.WaitGroup
			startOSSBackgroundRunners(bgCtx, &wg, asm, logger, func(err error) {
				markOSSAssemblyDraining(asm)
				failedCh <- err
			})

			gotErr := <-failedCh
			wg.Wait()
			if !tc.wantMatch(gotErr) {
				t.Fatalf("unexpected onFailure err = %v", gotErr)
			}
			rec := httptest.NewRecorder()
			pubRouter.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("/readyz status = %d, want 503 after unexpected background exit", rec.Code)
			}
			if !strings.Contains(logBuf.String(), "msg=oss_background_runners_failed") {
				t.Fatalf("expected oss_background_runners_failed error log, got: %s", logBuf.String())
			}
		})
	}

	t.Run("graceful_shutdown_cancel_does_not_fail", func(t *testing.T) {
		t.Parallel()

		pubRouter := httpkit.NewRouter()
		pubRouter.RegisterProbes()
		started := make(chan struct{})
		container := app.NewContainer()
		container.Add(ossTestBGModule{fn: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}})
		asm := &bootstrap.Assembly{
			Container:    container,
			PublicRouter: pubRouter,
		}

		bgCtx, cancelBG := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		failed := false
		startOSSBackgroundRunners(bgCtx, &wg, asm, slog.New(slog.DiscardHandler), func(error) {
			failed = true
		})

		<-started
		cancelBG()
		wg.Wait()
		if failed {
			t.Fatal("expected graceful shutdown context cancellation not to trigger onFailure")
		}
		rec := httptest.NewRecorder()
		pubRouter.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("/readyz status = %d, want 200 after graceful shutdown cancel", rec.Code)
		}
	})
}

func TestOSSDisabledAgentWorkerAllowsLegacyAttemptMismatch(t *testing.T) {
	clearMemohEnv(t)
	ossYAML := filepath.Join("..", "..", "..", "deploy", "configs", "oss.yaml")
	legacyOverlay := filepath.Join(t.TempDir(), "legacy-attempts.yaml")
	if err := os.WriteFile(legacyOverlay, []byte("agent_worker:\n  wakeup_max_attempts: 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMOH_LLM_REQUESTS__WAKEUP_MAX_ATTEMPTS", "3")

	cfg, err := config.Load(defaultOSSConfig(), []string{ossYAML, legacyOverlay}, "MEMOH_")
	if err != nil {
		t.Fatalf("memoh-oss disabled agent_worker must load legacy 5 + env 3: %v", err)
	}
	cfg.IAM.AvatarStorage.Local.Dir = t.TempDir()
	asm, err := assembleOSSAPIAssembly(cfg, slog.New(slog.DiscardHandler), &ossRuntimeDeps{})
	if err != nil {
		t.Fatalf("assembleOSSAPIAssembly(disabled agent_worker) failed: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	// Enabling embedded agent_worker on the same config must reject the conflict.
	t.Setenv("MEMOH_AGENT_WORKER__ENABLED", "true")
	t.Setenv("MEMOH_REDIS__ADDRS", "127.0.0.1:6379")
	if _, enabledErr := config.Load(defaultOSSConfig(), []string{ossYAML, legacyOverlay}, "MEMOH_"); enabledErr == nil || !strings.Contains(enabledErr.Error(), "must match llm_requests.wakeup_max_attempts") {
		t.Fatalf("memoh-oss enabled agent_worker err = %v, want conflict", enabledErr)
	}
}
