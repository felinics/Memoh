package dbtest_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

func TestDefaultRoleSpecsAndAssertSQLState(t *testing.T) {
	t.Parallel()

	specs := dbtest.DefaultRoleSpecs()
	if len(specs) != 6 {
		t.Fatalf("DefaultRoleSpecs() len = %d, want 6", len(specs))
	}
	byName := make(map[string]dbtest.RoleSpec, len(specs))
	for _, spec := range specs {
		if !spec.NoSuperuser || !spec.NoBypassRLS || !spec.NoCreateDB || !spec.NoCreateRole {
			t.Fatalf("role %s must enforce least-privilege flags: %+v", spec.Name, spec)
		}
		byName[spec.Name] = spec
	}
	if byName[dbtest.RoleSystemRO].Login {
		t.Fatal("role_system_ro must be NOLOGIN")
	}
	if !byName[dbtest.RoleMigrator].DatabaseCreate || !byName[dbtest.RoleMigrator].SchemaPublicAll {
		t.Fatalf("role_migrator missing CREATE/SCHEMA ALL grants: %+v", byName[dbtest.RoleMigrator])
	}
	workerGrants := byName[dbtest.RoleWorker].GrantMemberships
	if len(workerGrants) != 1 || workerGrants[0].Role != dbtest.RoleSystemRO || !workerGrants[0].InheritFalse {
		t.Fatalf("role_worker grants = %+v, want role_system_ro WITH INHERIT FALSE", workerGrants)
	}

	wrapped := fmt.Errorf("wrap: %w", &pgconn.PgError{Code: pgerrcode.InsufficientPrivilege, Message: "permission denied"})
	dbtest.AssertSQLState(t, wrapped, pgerrcode.InsufficientPrivilege)
}

func TestMigrationFingerprintDeterminismAndSensitivity(t *testing.T) {
	t.Parallel()

	fsA := fstest.MapFS{
		"001_init.sql": &fstest.MapFile{Data: []byte("CREATE TABLE a (id int);")},
		"002_idx.sql":  &fstest.MapFile{Data: []byte("CREATE INDEX idx_a ON a(id);")},
	}
	fsACopy := fstest.MapFS{
		"002_idx.sql":  &fstest.MapFile{Data: []byte("CREATE INDEX idx_a ON a(id);")},
		"001_init.sql": &fstest.MapFile{Data: []byte("CREATE TABLE a (id int);")},
	}
	fsChanged := fstest.MapFS{
		"001_init.sql": &fstest.MapFile{Data: []byte("CREATE TABLE a (id bigint);")},
		"002_idx.sql":  &fstest.MapFile{Data: []byte("CREATE INDEX idx_a ON a(id);")},
	}

	fp1 := dbtest.MigrationFingerprint("oss_full", "salt-v1", fsA)
	fp2 := dbtest.MigrationFingerprint("oss_full", "salt-v1", fsACopy)
	if fp1 != fp2 {
		t.Fatalf("fingerprint not deterministic: %q != %q", fp1, fp2)
	}
	if len(fp1) > 50 || !strings.HasPrefix(fp1, "memoh_tpl_oss_full_") {
		t.Fatalf("unexpected fingerprint format/length: %q (len=%d)", fp1, len(fp1))
	}
	if fpSalt := dbtest.MigrationFingerprint("oss_full", "salt-v2", fsA); fpSalt == fp1 {
		t.Fatalf("fingerprint did not change when salt changed: %q", fpSalt)
	}
	if fpSQL := dbtest.MigrationFingerprint("oss_full", "salt-v1", fsChanged); fpSQL == fp1 {
		t.Fatalf("fingerprint did not change when SQL content changed: %q", fpSQL)
	}
	if fpLong := dbtest.MigrationFingerprint("very_long_namespace_exceeding_twenty_three_chars", "", fsA); len(fpLong) > 50 {
		t.Fatalf("long namespace fingerprint exceeded 50 chars: %q (len=%d)", fpLong, len(fpLong))
	}
}

func TestExternalPostgresDSNSafetyGuards(t *testing.T) {
	cases := []struct {
		name        string
		dsn         string
		allowRemote string
		devPort     string
		wantErr     string
	}{
		{
			name:    "rejects_empty_dsn",
			dsn:     "",
			wantErr: dbtest.PostgresDSNEnv,
		},
		{
			name:    "rejects_invalid_scheme",
			dsn:     "mysql://postgres:pw@127.0.0.1:25432/postgres",
			wantErr: "scheme",
		},
		{
			name:    "rejects_remote_host_by_default",
			dsn:     "postgres://postgres:pw@db.example.com:5432/postgres?sslmode=disable",
			wantErr: "non-loopback",
		},
		{
			name:    "rejects_default_dev_port_15432",
			dsn:     "postgres://postgres:pw@127.0.0.1:15432/postgres?sslmode=disable",
			wantErr: "15432",
		},
		{
			name:    "rejects_worktree_dev_pg_port",
			dsn:     "postgres://postgres:pw@127.0.0.1:16432/postgres?sslmode=disable",
			devPort: "16432",
			wantErr: "DEV_PG_PORT",
		},
		{
			name:    "rejects_non_postgres_database_name",
			dsn:     "postgres://postgres:pw@127.0.0.1:25432/memoh?sslmode=disable",
			wantErr: `maintenance database "postgres"`,
		},
		{
			name:    "rejects_missing_username",
			dsn:     "postgres://127.0.0.1:25432/postgres?sslmode=disable",
			wantErr: "username",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(dbtest.PostgresDSNEnv, tc.dsn)
			t.Setenv("MEMOH_TEST_ALLOW_REMOTE_POSTGRES", tc.allowRemote)
			t.Setenv("DEV_PG_PORT", tc.devPort)

			_, err := dbtest.OpenTemplateCluster(t.Context(), dbtest.ClusterSpec{})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("OpenTemplateCluster err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestTestDatabasePoolConfigAndManagedClusterLazyLifecycle(t *testing.T) {
	t.Parallel()

	td := &dbtest.TestDatabase{
		Name:     "test_db_unit",
		HostPort: "127.0.0.1:54321",
		Migrator: "postgres://role_migrator:pw@127.0.0.1:54321/test_db_unit?sslmode=disable",
		App:      "postgres://role_app_tenant:pw@127.0.0.1:54321/test_db_unit?sslmode=disable",
		AdminRO:  "postgres://role_admin_ro:pw@127.0.0.1:54321/test_db_unit?sslmode=disable",
		AdminRW:  "postgres://role_admin_rw:pw@127.0.0.1:54321/test_db_unit?sslmode=disable",
		Worker:   "postgres://role_worker:pw@127.0.0.1:54321/test_db_unit?sslmode=disable",
	}

	cases := []struct {
		role     string
		maxConns int32
		wantMax  int32
		wantDSN  string
	}{
		{role: dbtest.RoleMigrator, maxConns: 2, wantMax: 2, wantDSN: td.Migrator},
		{role: dbtest.RoleAppTenant, maxConns: 0, wantMax: 4, wantDSN: td.App},
		{role: dbtest.RoleAdminRO, maxConns: -1, wantMax: 4, wantDSN: td.AdminRO},
		{role: dbtest.RoleAdminRW, maxConns: 6, wantMax: 6, wantDSN: td.AdminRW},
		{role: dbtest.RoleWorker, maxConns: 8, wantMax: 8, wantDSN: td.Worker},
	}
	for _, tc := range cases {
		cfg := td.PoolConfig(tc.role, tc.maxConns)
		if cfg.DSN.ExposeSecret() != tc.wantDSN || cfg.PoolName != tc.role || cfg.MaxConns != tc.wantMax || cfg.MinConns != 0 || !cfg.DisablePoolStats {
			t.Fatalf("PoolConfig(%q, %d) = %+v, want dsn=%q max=%d min=0 disableStats=true",
				tc.role, tc.maxConns, cfg, tc.wantDSN, tc.wantMax)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("PoolConfig(%q, %d).Validate() failed: %v", tc.role, tc.maxConns, err)
		}
	}

	pgbCfg, err := td.PgBouncerPoolConfig("127.0.0.1:26432", dbtest.RoleAppTenant, 4)
	if err != nil {
		t.Fatalf("PgBouncerPoolConfig valid: %v", err)
	}
	if !strings.Contains(pgbCfg.DSN.ExposeSecret(), "@127.0.0.1:26432/test_db_unit") {
		t.Fatalf("PgBouncerPoolConfig DSN = %q, want rewritten host:port", pgbCfg.DSN.ExposeSecret())
	}

	for _, badAddr := range []string{"", "   ", "not-host-port", ":26432", "127.0.0.1:"} {
		if _, pgbErr := td.PgBouncerPoolConfig(badAddr, dbtest.RoleAppTenant, 4); pgbErr == nil {
			t.Fatalf("PgBouncerPoolConfig(%q) succeeded, want fail-closed error", badAddr)
		}
	}
	if _, pgbErr := td.PgBouncerPoolConfig("127.0.0.1:26432", dbtest.RoleSystemRO, 4); pgbErr == nil {
		t.Fatal("PgBouncerPoolConfig(NOLOGIN role) succeeded, want fail-closed error")
	}
	malformedTD := &dbtest.TestDatabase{App: "://bad-dsn"}
	if _, pgbErr := malformedTD.PgBouncerPoolConfig("127.0.0.1:26432", dbtest.RoleAppTenant, 4); pgbErr == nil {
		t.Fatal("PgBouncerPoolConfig(malformed DSN) succeeded, want fail-closed error")
	}

	if badCfg := td.PoolConfig(dbtest.RoleSystemRO, 2); !badCfg.DSN.IsEmpty() || badCfg.Validate() == nil {
		t.Fatalf("NOLOGIN role %s must produce empty DSN failing Validate(), got %+v", dbtest.RoleSystemRO, badCfg)
	}

	// ManagedCluster must open zero connections when constructed and closed without Acquire.
	mc := dbtest.NewManagedCluster(dbtest.ClusterSpec{})
	if err := mc.Close(); err != nil {
		t.Fatalf("unused ManagedCluster.Close() = %v, want nil", err)
	}
	if err := mc.Close(); err != nil {
		t.Fatalf("second ManagedCluster.Close() = %v, want nil", err)
	}
	var nilMC *dbtest.ManagedCluster
	if err := nilMC.Close(); err != nil {
		t.Fatalf("nil ManagedCluster.Close() = %v, want nil", err)
	}
}

func TestOpenTemplateClusterClonesAndEnforcesLeastPrivilegeRoles(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{
		Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
			conn, err := pgx.Connect(ctx, cfg.DSN.ExposeSecret())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close(ctx) }()
			_, err = conn.Exec(ctx, `
				CREATE TABLE public.template_items (id integer PRIMARY KEY, label text NOT NULL);
				GRANT SELECT, INSERT ON TABLE public.template_items TO role_app_tenant, role_admin_rw, role_worker;
				GRANT SELECT ON TABLE public.template_items TO role_admin_ro, role_system_ro;
			`)
			return err
		},
	})

	dbA := cluster.NewDatabase(t)
	dbB := cluster.NewDatabase(t)
	if dbA.Name == dbB.Name {
		t.Fatalf("expected distinct cloned database names, both got %q", dbA.Name)
	}

	poolsA := dbA.OpenRolePools(t)
	poolsB := dbB.OpenRolePools(t)
	extraAppPool := dbA.OpenRolePool(t, dbtest.RoleAppTenant, 2)
	if extraAppPool == nil {
		t.Fatal("OpenRolePool returned nil")
	}
	migA := dbA.OpenMigrator(t)
	if migA == nil {
		t.Fatal("OpenMigrator returned nil")
	}

	if _, err := poolsA.App.RawPool().Exec(t.Context(), `INSERT INTO public.template_items (id, label) VALUES (1, 'only-in-a')`); err != nil {
		t.Fatalf("insert into dbA: %v", err)
	}

	var countB int
	if err := poolsB.AdminRO.RawPool().QueryRow(t.Context(), `SELECT count(*) FROM public.template_items`).Scan(&countB); err != nil {
		t.Fatalf("query dbB: %v", err)
	}
	if countB != 0 {
		t.Fatalf("dbB saw %d rows from dbA, want 0 (full DB isolation)", countB)
	}

	// Verify role_worker can SET LOCAL ROLE role_system_ro inside WithinSystemRead.
	if err := poolsA.Worker.WithinSystemRead(t.Context(), func(context.Context, db.GlobalReader) error {
		return nil
	}); err != nil {
		t.Fatalf("WithinSystemRead on role_worker failed: %v", err)
	}

	// Verify OpenConn (with role verification) and OpenSuperuser helpers work cleanly on isolated DBs.
	appConn := dbA.OpenConn(t, dbtest.RoleAppTenant)
	var currentRole string
	if err := appConn.QueryRow(t.Context(), `SELECT current_user`).Scan(&currentRole); err != nil || currentRole != dbtest.RoleAppTenant {
		t.Fatalf("OpenConn(RoleAppTenant) current_user = (%q, %v), want %q", currentRole, err, dbtest.RoleAppTenant)
	}
	suConn := dbA.OpenSuperuser(t)
	var isSuper bool
	if err := suConn.QueryRow(t.Context(), `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&isSuper); err != nil || !isSuper {
		t.Fatalf("OpenSuperuser rolsuper = (%v, %v), want true", isSuper, err)
	}

	// Verify NewEmptyDatabase clones the shared pre-granted empty template cleanly without template_items.
	emptyDB := cluster.NewEmptyDatabase(t)
	emptyPools := emptyDB.OpenRolePools(t)
	var exists bool
	if err := emptyPools.AdminRO.RawPool().QueryRow(t.Context(), `SELECT to_regclass('public.template_items') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("query emptyDB: %v", err)
	}
	if exists {
		t.Fatal("NewEmptyDatabase unexpectedly contained migrated table public.template_items")
	}
}

func TestOpenTemplateClusterConcurrentSharedCloningZero55006(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	tplFS := fstest.MapFS{
		"001_concurrent.sql": &fstest.MapFile{Data: []byte("CREATE TABLE public.concurrent_probe (id int PRIMARY KEY);")},
	}
	spec := dbtest.ClusterSpec{
		TemplateKey: dbtest.MigrationFingerprint("dbtest_conc", "v1", tplFS),
		Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
			conn, err := pgx.Connect(ctx, cfg.DSN.ExposeSecret())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close(ctx) }()
			_, err = conn.Exec(ctx, `
				CREATE TABLE public.concurrent_probe (id integer PRIMARY KEY);
				GRANT SELECT, INSERT ON TABLE public.concurrent_probe TO role_app_tenant;
			`)
			return err
		},
	}

	var wg sync.WaitGroup
	for workerID := range 6 {
		wg.Go(func() {
			c := dbtest.OpenCluster(t, spec)
			td := c.NewDatabase(t)
			appPool := td.OpenRolePool(t, dbtest.RoleAppTenant, 2)
			if _, err := appPool.RawPool().Exec(t.Context(), `INSERT INTO public.concurrent_probe (id) VALUES ($1)`, workerID+1); err != nil {
				t.Errorf("worker %d insert failed: %v", workerID, err)
				return
			}
			var count int
			if err := appPool.RawPool().QueryRow(t.Context(), `SELECT count(*) FROM public.concurrent_probe`).Scan(&count); err != nil || count != 1 {
				t.Errorf("worker %d count = (%d, %v), want (1, nil)", workerID, count, err)
			}
		})
	}
	wg.Wait()
}

func TestWithinGlobalReadEnforcesStatementTimeoutOnPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{})
	testDB := cluster.NewDatabase(t)
	adminRO := testDB.OpenRolePool(t, dbtest.RoleAdminRO, 1)

	err := adminRO.WithinGlobalRead(
		t.Context(),
		&db.TxOptions{StatementTimeout: 50 * time.Millisecond},
		func(ctx context.Context, r db.GlobalReader) error {
			return raw.UnwrapGlobalReader(r).QueryRow(ctx, "SELECT pg_sleep(1)").Scan(new([]byte))
		},
	)
	dbtest.AssertSQLState(t, err, pgerrcode.QueryCanceled)

	// Verify transaction-local set_config did not leak onto subsequent pooled queries.
	var ok int
	if err := adminRO.WithinGlobalRead(t.Context(), nil, func(ctx context.Context, r db.GlobalReader) error {
		return raw.UnwrapGlobalReader(r).QueryRow(ctx, "SELECT 1").Scan(&ok)
	}); err != nil || ok != 1 {
		t.Fatalf("post-timeout WithinGlobalRead = (%d, %v), want (1, nil)", ok, err)
	}
}

func TestAgentEventsRoleSpecsAndCustomDSNEnvGuards(t *testing.T) {
	specs := dbtest.AgentEventsRoleSpecs()
	if len(specs) != 4 {
		t.Fatalf("AgentEventsRoleSpecs() len = %d, want 4", len(specs))
	}
	byName := make(map[string]dbtest.RoleSpec, len(specs))
	for _, spec := range specs {
		if !spec.NoSuperuser || !spec.NoBypassRLS || !spec.NoCreateDB || !spec.NoCreateRole {
			t.Fatalf("event role %s must enforce least-privilege flags: %+v", spec.Name, spec)
		}
		byName[spec.Name] = spec
	}
	for _, want := range []struct {
		name              string
		login, ddl, usage bool
	}{
		{name: dbtest.RoleMigrator, login: true, ddl: true},
		{name: dbtest.RoleWorker, login: true, usage: true},
		{name: dbtest.RoleSystemRO, usage: true},
		{name: dbtest.RoleAppTenant, login: true, usage: true},
	} {
		spec, ok := byName[want.name]
		if !ok || spec.Login != want.login || spec.DatabaseCreate != want.ddl ||
			spec.SchemaPublicAll != want.ddl || spec.SchemaPublicUsage != want.usage {
			t.Fatalf("event role = %+v, want %+v", spec, want)
		}
		if want.name != dbtest.RoleWorker && len(spec.GrantMemberships) != 0 {
			t.Fatalf("event role %s must not receive memberships: %+v", want.name, spec.GrantMemberships)
		}
	}
	grants := byName[dbtest.RoleWorker].GrantMemberships
	if len(grants) != 1 || grants[0].Role != dbtest.RoleSystemRO || !grants[0].InheritFalse {
		t.Fatalf("event role_worker grants = %+v, want role_system_ro WITH INHERIT FALSE", grants)
	}

	fsA := fstest.MapFS{"001_events.sql": &fstest.MapFile{Data: []byte("SELECT 1;")}}
	fpDefault := dbtest.MigrationFingerprint("events", "v1", fsA)
	fpEvents := dbtest.MigrationFingerprintForRoles("events", "v1", specs, fsA)
	if fpDefault == fpEvents {
		t.Fatalf("expected distinct fingerprints for different role topologies, both got %q", fpEvents)
	}

	cases := []struct {
		name         string
		dsn          string
		devEventsEnv string
		wantErr      string
	}{
		{
			name:    "rejects_empty_events_dsn",
			dsn:     "",
			wantErr: dbtest.AgentEventsPostgresDSNEnv,
		},
		{
			name:    "rejects_default_dev_events_port_15433",
			dsn:     "postgres://postgres:pw@127.0.0.1:15433/postgres?sslmode=disable",
			wantErr: "15433",
		},
		{
			name:         "rejects_worktree_dev_events_pg_port",
			dsn:          "postgres://postgres:pw@127.0.0.1:16433/postgres?sslmode=disable",
			devEventsEnv: "16433",
			wantErr:      "DEV_EVENTS_PG_PORT",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(dbtest.AgentEventsPostgresDSNEnv, tc.dsn)
			t.Setenv("DEV_EVENTS_PG_PORT", tc.devEventsEnv)
			_, err := dbtest.OpenTemplateCluster(t.Context(), dbtest.ClusterSpec{
				DSNEnv:    dbtest.AgentEventsPostgresDSNEnv,
				RoleSpecs: dbtest.AgentEventsRoleSpecs(),
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("OpenTemplateCluster(events) err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestOpenAgentEventsClusterEnforcesThreeRoleTopology(t *testing.T) {
	t.Parallel()
	dbtest.RequireAgentEventsPostgres(t)

	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{
		DSNEnv:    dbtest.AgentEventsPostgresDSNEnv,
		RoleSpecs: dbtest.AgentEventsRoleSpecs(),
	})
	eventsDB := cluster.NewEmptyDatabase(t)
	if eventsDB.App == "" || eventsDB.AdminRO != "" || eventsDB.AdminRW != "" {
		t.Fatal("events TestDatabase must expose role_app_tenant and leave admin role DSNs empty")
	}
	worker := eventsDB.OpenRolePool(t, dbtest.RoleWorker, 0)
	var canSet, inherits, login, superuser, bypassRLS bool
	if err := worker.RawPool().QueryRow(t.Context(), `
		SELECT pg_has_role(current_user, oid, 'SET'), pg_has_role(current_user, oid, 'USAGE'),
		       rolcanlogin, rolsuper, rolbypassrls
		FROM pg_catalog.pg_roles WHERE rolname = $1`, dbtest.RoleSystemRO).
		Scan(&canSet, &inherits, &login, &superuser, &bypassRLS); err != nil {
		t.Fatal(err)
	}
	if !canSet || inherits || login || superuser || bypassRLS {
		t.Fatalf("events role_system_ro: worker SET=%t INHERIT=%t, LOGIN=%t SUPERUSER=%t BYPASSRLS=%t",
			canSet, inherits, login, superuser, bypassRLS)
	}
	if err := worker.VerifySystemReadRole(t.Context()); err != nil {
		t.Fatalf("events worker VerifySystemReadRole failed: %v", err)
	}
	migrator := eventsDB.OpenRolePool(t, dbtest.RoleMigrator, 1)
	dbtest.AssertSQLState(t, migrator.VerifySystemReadRole(t.Context()), pgerrcode.InsufficientPrivilege)
	appTenant := eventsDB.OpenRolePool(t, dbtest.RoleAppTenant, 1)
	dbtest.AssertSQLState(t, appTenant.VerifySystemReadRole(t.Context()), pgerrcode.InsufficientPrivilege)
}
