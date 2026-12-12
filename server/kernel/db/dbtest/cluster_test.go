package dbtest_test

import (
	"context"
	"fmt"
	"testing"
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

	if badCfg := td.PoolConfig(dbtest.RoleSystemRO, 2); !badCfg.DSN.IsEmpty() || badCfg.Validate() == nil {
		t.Fatalf("NOLOGIN role %s must produce empty DSN failing Validate(), got %+v", dbtest.RoleSystemRO, badCfg)
	}

	// ManagedCluster must start zero containers when constructed and closed without Acquire.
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

func TestStartTemplatePostgresClonesAndEnforcesLeastPrivilegeRoles(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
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
}

func TestWithinGlobalReadEnforcesStatementTimeoutOnPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{})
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
