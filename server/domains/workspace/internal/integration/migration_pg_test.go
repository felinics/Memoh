package integration_test

import (
	"testing"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

// Exercise the full migration order on a fresh database, before any tenant writes.
func TestWorkspaceMigrationRoundTripOnPostgres(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := workspaceCluster.NewEmptyDatabase(t)
	connConfig, err := pgx.ParseConfig(database.Migrator)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	sqlDB := stdlib.OpenDB(*connConfig)
	t.Cleanup(func() { _ = sqlDB.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, err = provider.Up(ctx); err != nil {
		t.Fatalf("initial Up: %v", err)
	}
	if _, err = provider.DownTo(ctx, 0); err != nil {
		t.Fatalf("DownTo(0): %v", err)
	}
	var absent bool
	if err = sqlDB.QueryRowContext(ctx, `SELECT to_regclass('public.ws_workspaces') IS NULL`).Scan(&absent); err != nil || !absent {
		t.Fatalf("workspace registration table absent after Down=%t: %v", absent, err)
	}
	if _, err = provider.Up(ctx); err != nil {
		t.Fatalf("Up after Down: %v", err)
	}
	var singleton int
	if err = sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM public.ws_installation`).Scan(&singleton); err != nil || singleton != 1 {
		t.Fatalf("ws_installation count after re-apply = %d, err=%v", singleton, err)
	}
	var legacyExists bool
	if err = sqlDB.QueryRowContext(ctx, `SELECT to_regclass('public.ws_executions') IS NOT NULL`).Scan(&legacyExists); err != nil || legacyExists {
		t.Fatalf("legacy ws_executions table exists=%t err=%v", legacyExists, err)
	}
	requireWorkspaceRoleGrants(t, database)
}

func requireWorkspaceRoleGrants(t *testing.T, database *dbtest.TestDatabase) {
	t.Helper()
	ctx := t.Context()
	appConn := database.OpenConn(t, dbtest.RoleAppTenant)
	requireContractSchema(t, appConn)
	for _, role := range []string{dbtest.RoleAppTenant, dbtest.RoleAdminRO, dbtest.RoleSystemRO, dbtest.RoleAdminRW, dbtest.RoleWorker} {
		requireBindingState(t, appConn, `SELECT bool_and(
			has_column_privilege($1,attrelid,attnum,'SELECT')=($1<>'role_worker')
			AND has_column_privilege($1,attrelid,attnum,'INSERT')=($1='role_app_tenant')
			AND has_column_privilege($1,attrelid,attnum,'UPDATE')=($1 IN ('role_app_tenant','role_admin_rw') AND attname='revoked_at')
			AND NOT has_table_privilege($1,attrelid,'DELETE,TRUNCATE,TRIGGER,REFERENCES'))
			FROM pg_attribute WHERE attrelid='public.ws_workspace_credentials'::regclass AND attnum>0 AND NOT attisdropped`, role)
	}
	for _, tbl := range []string{
		"ws_workspaces",
		"ws_workspace_runtime",
		"ws_daemon_instances",
		"ws_workspace_credentials",
	} {
		var count int
		if err := appConn.QueryRow(ctx, `SELECT count(*) FROM public.`+tbl).Scan(&count); err != nil || count != 0 {
			t.Fatalf("bare role_app_tenant on public.%s = (%d, %v), want (0, nil)", tbl, count, err)
		}
	}
}

func TestWorkspaceInstallationCannotBeReboundByRuntimeRoles(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	app := p.db.OpenConn(t, dbtest.RoleAppTenant)
	var installation uuid.UUID
	if err := app.QueryRow(ctx, `SELECT installation_id FROM public.ws_installation`).Scan(&installation); err != nil || installation == uuid.Nil() {
		t.Fatal("missing installation identity", err)
	}
	for _, role := range []string{dbtest.RoleAppTenant, dbtest.RoleWorker, dbtest.RoleAdminRO, dbtest.RoleAdminRW} {
		conn := p.db.OpenConn(t, role)
		for _, stmt := range []string{
			`UPDATE public.ws_installation SET installation_id = uuidv7()`,
			`DELETE FROM public.ws_installation`,
			`INSERT INTO public.ws_installation DEFAULT VALUES`,
		} {
			_, err := conn.Exec(ctx, stmt)
			dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
		}
	}
	identity, err := p.connections.Identify(ctx, p.tenantID, p.credentialID)
	if err != nil || identity.InstallationID != installation || identity.TenantID != p.tenantID || identity.WorkspaceID != p.ID {
		t.Fatal("machine lost its original binding", err)
	}
}

func TestWorkspaceOwnerBackfill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := workspaceCluster.NewEmptyDatabase(t)
	cfg, err := pgx.ParseConfig(database.Migrator)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = sqlDB.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.UpTo(ctx, 20261229120000); err != nil {
		t.Fatal(err)
	}
	admin := database.OpenSuperuser(t)
	tenant, active, revoked := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	if _, err = admin.Exec(ctx, `INSERT INTO public.ws_workspaces(id,tenant_id,name)
 SELECT uuidv7(),$1, label FROM unnest(ARRAY['active','revoked','no issuer']) AS label`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err = admin.Exec(ctx, `INSERT INTO public.ws_workspace_credentials(id,tenant_id,workspace_id,token_prefix,token_sha256,environment,created_by_actor_id,created_at,revoked_at)
 SELECT uuidv7(),tenant_id,id,'test',sha256(uuid_send(uuidv7())),'test',
 CASE WHEN n=1 THEN $2::uuid ELSE $3::uuid END,now()+n*interval '1 minute',
 CASE WHEN n=1 AND name='active' THEN NULL ELSE now() END
 FROM public.ws_workspaces CROSS JOIN generate_series(1,2) AS n
 WHERE tenant_id=$1 AND name<>'no issuer'`, tenant, active, revoked); err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	var correct int
	err = admin.QueryRow(ctx, `SELECT count(*) FROM public.ws_workspaces WHERE tenant_id=$1 AND (
 (name='active' AND owner_scope='user' AND owner_user_id=$2) OR
 (name='revoked' AND owner_scope='user' AND owner_user_id=$3) OR
 (name='no issuer' AND owner_scope='tenant' AND owner_user_id IS NULL))`, tenant, active, revoked).Scan(&correct)
	if err != nil || correct != 3 {
		t.Fatalf("backfilled %d/3 registrations: %v", correct, err)
	}
}
