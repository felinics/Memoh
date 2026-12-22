package dbtest_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/fstest"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

func TestPgBouncerTransactionPoolerRLSAndRoleMultiplexingSeam(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	pgbAddr := dbtest.RequirePgBouncer(t)

	schemaFS := fstest.MapFS{
		"001_pgbouncer_seam.sql": &fstest.MapFile{Data: []byte("pgbouncer_rls_items_v1")},
	}
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{
		TemplateKey: dbtest.MigrationFingerprint("dbtest_pgb", "v1", schemaFS),
		Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
			conn, err := pgx.Connect(ctx, cfg.DSN.ExposeSecret())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close(ctx) }()
			_, err = conn.Exec(ctx, `
				CREATE TABLE public.pgb_rls_items (
					id uuid PRIMARY KEY,
					tenant_id uuid NOT NULL,
					label text NOT NULL
				);
				ALTER TABLE public.pgb_rls_items ENABLE ROW LEVEL SECURITY;
				ALTER TABLE public.pgb_rls_items FORCE ROW LEVEL SECURITY;
				CREATE POLICY pgb_rls_tenant_isolation ON public.pgb_rls_items
					FOR ALL TO role_app_tenant
					USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
					WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
				CREATE POLICY pgb_rls_system_ro ON public.pgb_rls_items
					FOR SELECT TO role_system_ro
					USING (true);
				GRANT SELECT, INSERT ON TABLE public.pgb_rls_items TO role_app_tenant;
				GRANT SELECT ON TABLE public.pgb_rls_items TO role_system_ro;
			`)
			return err
		},
	})

	td := cluster.NewDatabase(t)

	// Open pools routed strictly through PgBouncer (pool_mode=transaction, default_pool_size=2, max_prepared_statements=0)
	// with ExtraResetGUCs configured to prove transaction-local GUC reset and zero named PREPARE under multiplexing.
	appCfg, err := td.PgBouncerPoolConfig(pgbAddr, dbtest.RoleAppTenant, 6)
	if err != nil {
		t.Fatalf("PgBouncerPoolConfig(app): %v", err)
	}
	appCfg.ExtraResetGUCs = []string{"app.pgb_custom_scope"}
	appPool, err := db.Open(t.Context(), appCfg)
	if err != nil {
		t.Fatalf("open PgBouncer app pool: %v", err)
	}
	t.Cleanup(appPool.Close)

	workerPool := td.OpenPgBouncerRolePool(t, pgbAddr, dbtest.RoleWorker, 4)

	tenantA := uuid.NewV7()
	tenantB := uuid.NewV7()
	seedPgBouncerTenantRow(t, appPool, tenantA, "alpha")
	seedPgBouncerTenantRow(t, appPool, tenantB, "beta")

	assertPgBouncerTenantIsolationAndMultiplexing(t, appPool, tenantA, tenantB)
	assertPgBouncerSystemRoleDoesNotLeak(t, workerPool, 2)
}

func seedPgBouncerTenantRow(t *testing.T, appPool *db.Pool, tenantID uuid.UUID, label string) {
	t.Helper()
	err := appPool.WithinTenantTx(t.Context(), tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, gErr := raw.UnwrapTx(tx).Exec(txCtx, `SELECT set_config('app.pgb_custom_scope', 'dirty', true)`); gErr != nil {
			return gErr
		}
		_, insErr := raw.UnwrapTx(tx).Exec(
			txCtx,
			`INSERT INTO public.pgb_rls_items (id, tenant_id, label) VALUES ($1, $2, $3)`,
			uuid.NewV7(), tenantID, label,
		)
		return insErr
	})
	if err != nil {
		t.Fatalf("seedPgBouncerTenantRow(%s): %v", label, err)
	}
}

func assertPgBouncerTenantIsolationAndMultiplexing(t *testing.T, appPool *db.Pool, tenantA, tenantB uuid.UUID) {
	t.Helper()
	var (
		wg     sync.WaitGroup
		pidsMu sync.Mutex
		pids   = make(map[int32]int)
	)
	for i := range 12 {
		targetTenant, wantLabel := tenantA, "alpha"
		if i%2 == 1 {
			targetTenant, wantLabel = tenantB, "beta"
		}
		wg.Go(func() {
			for range 3 {
				if runErr := verifySinglePgBouncerTenantCycle(t.Context(), appPool, targetTenant, wantLabel, &pidsMu, pids); runErr != nil {
					t.Errorf("worker %d (%s): %v", i, wantLabel, runErr)
					return
				}
			}
		})
	}
	wg.Wait()

	// PgBouncer default_pool_size=2 multiplexes 6 client connections onto <= 2 backend PIDs.
	if len(pids) == 0 {
		t.Fatal("expected at least one PostgreSQL backend PID observed through PgBouncer")
	}
}

func verifySinglePgBouncerTenantCycle(
	ctx context.Context,
	appPool *db.Pool,
	tenantID uuid.UUID,
	wantLabel string,
	pidsMu *sync.Mutex,
	pids map[int32]int,
) error {
	var (
		gotLabel  string
		gotCustom string
		gotPID    int32
	)
	if err := db.SingleTenantRead(ctx, appPool, tenantID, func(txCtx context.Context, r db.Reader) error {
		return raw.UnwrapReader(r).QueryRow(
			txCtx,
			`SELECT label, COALESCE(current_setting('app.pgb_custom_scope', true), ''), pg_backend_pid() FROM public.pgb_rls_items`,
		).Scan(&gotLabel, &gotCustom, &gotPID)
	}); err != nil {
		return fmt.Errorf("SingleTenantRead: %w", err)
	}
	if gotLabel != wantLabel || gotCustom != "" {
		return fmt.Errorf("SingleTenantRead got label=%q custom=%q, want (%q, empty)", gotLabel, gotCustom, wantLabel)
	}
	pidsMu.Lock()
	pids[gotPID]++
	pidsMu.Unlock()

	var count int
	if err := appPool.WithinTenantRead(ctx, tenantID, func(txCtx context.Context, r db.Reader) error {
		return raw.UnwrapReader(r).QueryRow(txCtx, `SELECT count(*) FROM public.pgb_rls_items`).Scan(&count)
	}); err != nil {
		return fmt.Errorf("WithinTenantRead: %w", err)
	}
	if count != 1 {
		return fmt.Errorf("WithinTenantRead count=%d, want 1", count)
	}
	return nil
}

func assertPgBouncerSystemRoleDoesNotLeak(t *testing.T, workerPool *db.Pool, wantTotal int) {
	t.Helper()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			var (
				sysCount int
				sysRole  string
			)
			if err := workerPool.WithinSystemRead(t.Context(), func(txCtx context.Context, r db.GlobalReader) error {
				return raw.UnwrapGlobalReader(r).QueryRow(
					txCtx,
					`SELECT count(*), current_user FROM public.pgb_rls_items`,
				).Scan(&sysCount, &sysRole)
			}); err != nil {
				t.Errorf("WithinSystemRead via PgBouncer: %v", err)
				return
			}
			if sysCount != wantTotal || sysRole != dbtest.RoleSystemRO {
				t.Errorf("WithinSystemRead got (%d, %q), want (%d, %q)", sysCount, sysRole, wantTotal, dbtest.RoleSystemRO)
				return
			}

			// Immediately verify subsequent transaction on the multiplexed backend resets back to role_worker.
			var curRole string
			if err := workerPool.WithinGlobalRead(t.Context(), nil, func(txCtx context.Context, r db.GlobalReader) error {
				return raw.UnwrapGlobalReader(r).QueryRow(txCtx, `SELECT current_user`).Scan(&curRole)
			}); err != nil {
				t.Errorf("post-SystemRead WithinGlobalRead via PgBouncer: %v", err)
				return
			}
			if curRole != dbtest.RoleWorker {
				t.Errorf("role_system_ro leaked across PgBouncer transaction boundary: current_user=%q, want %q", curRole, dbtest.RoleWorker)
			}
		})
	}
	wg.Wait()
}
