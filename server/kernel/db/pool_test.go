package db_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

var kernelDBCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{})

func TestMain(m *testing.M) {
	os.Exit(kernelDBCluster.RunMain(m))
}

func TestVerifyTenantPoolEnforcesRLSPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	testDB := kernelDBCluster.NewDatabase(t)
	ctx := t.Context()

	// 1. Opening a superuser pool with RequireRLSNonSuperuser=true fails closed with ErrRLSBypassRole.
	suCfg := db.DefaultPoolConfig()
	suCfg.DSN = config.NewSecret(testDB.Superuser)
	suCfg.MinConns = 0
	suCfg.MaxConns = 2
	suCfg.DisablePoolStats = true
	suCfg.RequireRLSNonSuperuser = true
	if pool, err := db.Open(ctx, suCfg); !errors.Is(err, db.ErrRLSBypassRole) {
		if pool != nil {
			pool.Close()
		}
		t.Fatalf("db.Open(superuser, RequireRLSNonSuperuser=true) err = %v, want ErrRLSBypassRole", err)
	}

	// 2. Direct VerifyTenantPoolEnforcesRLS on an opened superuser pool also fails closed.
	suCfg.RequireRLSNonSuperuser = false
	suPool, err := db.Open(ctx, suCfg)
	if err != nil {
		t.Fatalf("db.Open(superuser): %v", err)
	}
	t.Cleanup(suPool.Close)
	if verifyErr := suPool.VerifyTenantPoolEnforcesRLS(ctx); !errors.Is(verifyErr, db.ErrRLSBypassRole) {
		t.Fatalf("VerifyTenantPoolEnforcesRLS(superuser) = %v, want ErrRLSBypassRole", verifyErr)
	}

	// 3. Least-privilege role_app_tenant and role_worker pools pass RequireRLSNonSuperuser=true.
	for _, role := range []string{dbtest.RoleAppTenant, dbtest.RoleWorker} {
		roleCfg := testDB.PoolConfig(role, 2)
		roleCfg.RequireRLSNonSuperuser = true
		pool, openErr := db.Open(ctx, roleCfg)
		if openErr != nil {
			t.Fatalf("db.Open(%s, RequireRLSNonSuperuser=true) failed: %v", role, openErr)
		}
		t.Cleanup(pool.Close)
		if verifyErr := pool.VerifyTenantPoolEnforcesRLS(ctx); verifyErr != nil {
			t.Fatalf("VerifyTenantPoolEnforcesRLS(%s) failed: %v", role, verifyErr)
		}
	}

	// 4. When initial probe fails (e.g., canceled context at Open time), EnforceTenantPoolRLS fails closed
	// with ErrRLSRoleUnverified and EnforceTenantPoolRLSContext synchronously verifies against PostgreSQL.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	unprobedSuCfg := suCfg
	unprobedSuCfg.RequireRLSNonSuperuser = false
	unprobedSuPool, err := db.Open(canceledCtx, unprobedSuCfg)
	if err != nil {
		t.Fatalf("db.Open(superuser, canceled probe ctx): %v", err)
	}
	t.Cleanup(unprobedSuPool.Close)
	if enforceErr := unprobedSuPool.EnforceTenantPoolRLS(); !errors.Is(enforceErr, db.ErrRLSRoleUnverified) {
		t.Fatalf("EnforceTenantPoolRLS(unprobed superuser) = %v, want ErrRLSRoleUnverified", enforceErr)
	}
	if enforceErr := unprobedSuPool.EnforceTenantPoolRLSContext(ctx); !errors.Is(enforceErr, db.ErrRLSBypassRole) {
		t.Fatalf("EnforceTenantPoolRLSContext(unprobed superuser) = %v, want ErrRLSBypassRole", enforceErr)
	}
	if enforceErr := unprobedSuPool.EnforceTenantPoolRLS(); !errors.Is(enforceErr, db.ErrRLSBypassRole) {
		t.Fatalf("EnforceTenantPoolRLS(post-verify superuser) = %v, want ErrRLSBypassRole", enforceErr)
	}

	unprobedTenantCfg := testDB.PoolConfig(dbtest.RoleAppTenant, 2)
	unprobedTenantCfg.RequireRLSNonSuperuser = false
	unprobedTenantPool, err := db.Open(canceledCtx, unprobedTenantCfg)
	if err != nil {
		t.Fatalf("db.Open(role_app_tenant, canceled probe ctx): %v", err)
	}
	t.Cleanup(unprobedTenantPool.Close)
	if enforceErr := unprobedTenantPool.EnforceTenantPoolRLS(); !errors.Is(enforceErr, db.ErrRLSRoleUnverified) {
		t.Fatalf("EnforceTenantPoolRLS(unprobed role_app_tenant) = %v, want ErrRLSRoleUnverified", enforceErr)
	}
	if enforceErr := unprobedTenantPool.EnforceTenantPoolRLSContext(ctx); enforceErr != nil {
		t.Fatalf("EnforceTenantPoolRLSContext(unprobed role_app_tenant) = %v, want nil", enforceErr)
	}
	if enforceErr := unprobedTenantPool.EnforceTenantPoolRLS(); enforceErr != nil {
		t.Fatalf("EnforceTenantPoolRLS(post-verify role_app_tenant) = %v, want nil", enforceErr)
	}
}

func TestEnforceTenantPoolRLSFailsClosedOnUnreachableServer(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	closedAddr := ln.Addr().String()
	if closeErr := ln.Close(); closeErr != nil {
		t.Fatalf("close ephemeral listener: %v", closeErr)
	}

	cfg := db.DefaultPoolConfig()
	cfg.DSN = config.NewSecret(fmt.Sprintf("postgres://role_app_tenant:secret@%s/memoh?sslmode=disable", closedAddr))
	cfg.MinConns = 0
	cfg.MaxConns = 1
	cfg.ConnectTimeout = 200 * time.Millisecond
	cfg.DisablePoolStats = true
	cfg.RequireRLSNonSuperuser = false

	pool, err := db.Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("db.Open(unreachable, RequireRLSNonSuperuser=false): %v", err)
	}
	t.Cleanup(pool.Close)

	if enforceErr := pool.EnforceTenantPoolRLS(); !errors.Is(enforceErr, db.ErrRLSRoleUnverified) {
		t.Fatalf("EnforceTenantPoolRLS() = %v on unreachable pool, want ErrRLSRoleUnverified", enforceErr)
	}
	if enforceErr := pool.EnforceTenantPoolRLSContext(t.Context()); enforceErr == nil {
		t.Fatal("EnforceTenantPoolRLSContext() = nil on unreachable pool, want fail-closed error")
	}
}

func TestWithScopedGUCAndExtraResetGUCsPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	testDB := kernelDBCluster.NewDatabase(t)
	ctx := t.Context()

	poolCfg := testDB.PoolConfig(dbtest.RoleAppTenant, 4)
	poolCfg.ExtraResetGUCs = []string{"app.test_initial_scope"}
	pool, err := db.Open(ctx, poolCfg)
	if err != nil {
		t.Fatalf("db.Open(role_app_tenant): %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.RegisterExtraResetGUCs("app.test_registered_scope"); err != nil {
		t.Fatalf("RegisterExtraResetGUCs: %v", err)
	}

	readGUC := func(qCtx context.Context, r db.GlobalReader, name string) string {
		t.Helper()
		var val *string
		if scanErr := raw.UnwrapGlobalReader(r).QueryRow(qCtx, "SELECT current_setting($1, true)", name).Scan(&val); scanErr != nil {
			t.Fatalf("read GUC %s: %v", name, scanErr)
		}
		if val == nil {
			return ""
		}
		return *val
	}

	// 1. WithScopedGUC sets, nests, restores prior values, and works across GlobalTx and GlobalRead.
	if err := pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if got := readGUC(txCtx, tx, "app.test_initial_scope"); got != "" {
			t.Fatalf("entry GUC app.test_initial_scope = %q, want empty", got)
		}
		if err := db.WithScopedGUC(txCtx, tx, "app.test_initial_scope", "outer-val", func(outerCtx context.Context) error {
			if got := readGUC(outerCtx, tx, "app.test_initial_scope"); got != "outer-val" {
				t.Fatalf("outer GUC = %q, want outer-val", got)
			}
			// Nested WithScopedGUC overrides and restores outer-val on exit.
			if err := db.WithScopedGUC(outerCtx, tx, "app.test_initial_scope", "inner-val", func(innerCtx context.Context) error {
				if got := readGUC(innerCtx, tx, "app.test_initial_scope"); got != "inner-val" {
					t.Fatalf("inner GUC = %q, want inner-val", got)
				}
				return nil
			}); err != nil {
				return err
			}
			if got := readGUC(outerCtx, tx, "app.test_initial_scope"); got != "outer-val" {
				t.Fatalf("restored outer GUC = %q, want outer-val", got)
			}

			// Nested WithTenantScope and WithTenantReadScope clear both configured and registered ExtraResetGUCs,
			// then restore them upon exiting the tenant scope.
			if err := db.WithScopedGUC(outerCtx, tx, "app.test_registered_scope", "reg-val", func(regCtx context.Context) error {
				tenantID := uuid.NewV7()
				if err := db.WithTenantScope(regCtx, tx, tenantID, func(tCtx context.Context, tTx db.Tx) error {
					if got := readGUC(tCtx, tTx, "app.test_initial_scope"); got != "" {
						t.Fatalf("WithTenantScope leaked app.test_initial_scope = %q", got)
					}
					if got := readGUC(tCtx, tTx, "app.test_registered_scope"); got != "" {
						t.Fatalf("WithTenantScope leaked app.test_registered_scope = %q", got)
					}
					return nil
				}); err != nil {
					return err
				}
				if got := readGUC(regCtx, tx, "app.test_initial_scope"); got != "outer-val" {
					t.Fatalf("post-WithTenantScope app.test_initial_scope = %q, want outer-val", got)
				}
				if got := readGUC(regCtx, tx, "app.test_registered_scope"); got != "reg-val" {
					t.Fatalf("post-WithTenantScope app.test_registered_scope = %q, want reg-val", got)
				}
				if err := db.WithTenantReadScope(regCtx, tx, tenantID, func(rCtx context.Context, r db.Reader) error {
					if got := readGUC(rCtx, r, "app.test_initial_scope"); got != "" {
						t.Fatalf("WithTenantReadScope leaked app.test_initial_scope = %q", got)
					}
					if got := readGUC(rCtx, r, "app.test_registered_scope"); got != "" {
						t.Fatalf("WithTenantReadScope leaked app.test_registered_scope = %q", got)
					}
					return nil
				}); err != nil {
					return err
				}
				if got := readGUC(regCtx, tx, "app.test_registered_scope"); got != "reg-val" {
					t.Fatalf("post-WithTenantReadScope app.test_registered_scope = %q, want reg-val", got)
				}
				return nil
			}); err != nil {
				return err
			}
			if got := readGUC(outerCtx, tx, "app.test_registered_scope"); got != "" {
				t.Fatalf("post-WithScopedGUC app.test_registered_scope = %q, want empty", got)
			}
			return nil
		}); err != nil {
			return err
		}
		if got := readGUC(txCtx, tx, "app.test_initial_scope"); got != "" {
			t.Fatalf("final app.test_initial_scope = %q, want empty", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinGlobalTx: %v", err)
	}

	// 2. WithScopedGUC works on read-only transactions (WithinGlobalRead) and clears even when inner ctx is canceled.
	if err := pool.WithinGlobalRead(ctx, nil, func(rCtx context.Context, r db.GlobalReader) error {
		innerCtx, cancel := context.WithCancel(rCtx)
		if err := db.WithScopedGUC(innerCtx, r, "app.test_registered_scope", "read-only-val", func(scopeCtx context.Context) error {
			if got := readGUC(scopeCtx, r, "app.test_registered_scope"); got != "read-only-val" {
				t.Fatalf("WithinGlobalRead GUC = %q, want read-only-val", got)
			}
			cancel()
			return nil
		}); err != nil {
			return err
		}
		if got := readGUC(rCtx, r, "app.test_registered_scope"); got != "" {
			t.Fatalf("WithinGlobalRead post-cancel GUC = %q, want empty", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinGlobalRead: %v", err)
	}
}
