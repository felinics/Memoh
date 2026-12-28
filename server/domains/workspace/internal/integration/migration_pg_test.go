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
	for _, role := range []string{dbtest.RoleAdminRO, dbtest.RoleSystemRO} {
		if role == dbtest.RoleSystemRO {
			var canSelect bool
			if err := database.OpenSuperuser(t).QueryRow(ctx, `SELECT has_column_privilege($1, 'public.ws_workspace_credentials', 'token_sha256', 'SELECT')`, role).Scan(&canSelect); err != nil || canSelect {
				t.Fatalf("%s token_sha256 SELECT privilege = %t, err=%v", role, canSelect, err)
			}
			continue
		}
		reader := database.OpenConn(t, role)
		var secret []byte
		dbtest.AssertSQLState(t, reader.QueryRow(ctx, `SELECT token_sha256 FROM public.ws_workspace_credentials LIMIT 1`).Scan(&secret), pgerrcode.InsufficientPrivilege)
	}
	appConn := database.OpenConn(t, dbtest.RoleAppTenant)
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
