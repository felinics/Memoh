package integration_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestWorkerCannotReplaceResultsOrRemoveRunningCommands(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	running := p.start(t)
	sent, unsent, finished := p.start(t), p.start(t), p.start(t)
	p.setSpawnState(t, sent, true, false)
	p.setSpawnState(t, unsent, false, false)
	canceling := p.start(t)
	p.setSpawnState(t, canceling, false, true)
	p.finish(t, finished)
	ctx := t.Context()
	worker := p.db.OpenConn(t, dbtest.RoleWorker)
	if _, err := p.db.OpenSuperuser(t).Exec(ctx, `UPDATE public.ws_terminals SET finished_at=now() WHERE id=$1`, finished.UUID()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, query string
		target      any
		denied      bool
	}{
		{"confirmed spawn", `UPDATE public.ws_terminals SET result='exit', finished_at=now() WHERE id=$1`, running.UUID(), true},
		{"late result", `UPDATE public.ws_terminals SET result='start_failed', failure_reason='unavailable', finished_at=now() WHERE id=$1`, sent.UUID(), true},
		{"never dispatched", `UPDATE public.ws_terminals SET result='start_failed', failure_reason='unavailable', finished_at=now() WHERE id=$1`, unsent.UUID(), true},
		{"cancel before send", `UPDATE public.ws_terminals SET result='canceled', finished_at=now() WHERE id=$1`, canceling.UUID(), true},
		{"invented exit", `UPDATE public.ws_terminals SET result='exit', finished_at=now() WHERE id=$1`, unsent.UUID(), true},
		{"lost without evidence", `UPDATE public.ws_terminals SET result='lost', finished_at=now() WHERE id=$1`, unsent.UUID(), true},
		{"overwrite", `UPDATE public.ws_terminals SET result='exit' WHERE id=$1`, finished.UUID(), true},
		{"delete recent", `DELETE FROM public.ws_terminals WHERE id=$1`, finished.UUID(), false},
		{"delete running", `DELETE FROM public.ws_terminals WHERE id=$1`, running.UUID(), false},
		{"rewrite access", `UPDATE public.ws_terminals SET access_revoked_at=now() WHERE workspace_id=$1`, p.ID.UUID(), true},
		{"daemon columns", `UPDATE public.ws_terminals SET exit_code=0, final_event_id='event', stdout_offset=0 WHERE id=$1`, running.UUID(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := worker.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id',$1,true)`, p.tenantID.String()); err != nil {
				t.Fatal(err)
			}
			tag, err := tx.Exec(ctx, tc.query, tc.target)
			if tc.denied {
				dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
				return
			}
			if err != nil || tag.RowsAffected() != 0 {
				t.Fatalf("worker changed %d rows, error %v; expected the row to be excluded", tag.RowsAffected(), err)
			}
		})
	}
}

func TestWorkspaceCoreMigrationWorkerPrivilegesAndRLS(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	database := workspaceCluster.NewDatabase(t)
	cfg, err := pgx.ParseConfig(database.Migrator)
	if err != nil {
		t.Fatal(err)
	}
	conn := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = conn.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, conn, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatal(err)
	}
	var coreVersion int64
	for _, source := range provider.ListSources() {
		if strings.HasSuffix(source.Path, "_workspace_core.sql") {
			coreVersion = source.Version
			break
		}
	}
	if coreVersion == 0 {
		t.Fatal("workspace core migration not found")
	}
	ctx := t.Context()
	if _, err = provider.ApplyVersion(ctx, coreVersion, false); err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	var canRead, canDelete, canUpdate, canInsert bool
	const check = `SELECT has_table_privilege('role_worker','public.ws_terminals','SELECT'),
		has_table_privilege('role_worker','public.ws_terminals','DELETE'),
		has_any_column_privilege('role_worker','public.ws_terminals','UPDATE'),
		has_table_privilege('role_worker','public.ws_terminals','INSERT')`
	if err = conn.QueryRowContext(ctx, check).Scan(&canRead, &canDelete, &canUpdate, &canInsert); err != nil || !canRead || !canDelete || canUpdate || canInsert {
		t.Fatalf("after core re-apply: read=%t delete=%t update=%t insert=%t err=%v", canRead, canDelete, canUpdate, canInsert, err)
	}
	adminRO := database.OpenConn(t, dbtest.RoleAdminRO)
	var secret []byte
	dbtest.AssertSQLState(t, adminRO.QueryRow(ctx, `SELECT token_sha256 FROM public.ws_workspace_credentials LIMIT 1`).Scan(&secret), pgerrcode.InsufficientPrivilege)

	worker := database.OpenConn(t, dbtest.RoleWorker)
	dbtest.AssertSQLState(t, worker.QueryRow(ctx, `SELECT token_sha256 FROM public.ws_workspace_credentials LIMIT 1`).Scan(&secret), pgerrcode.InsufficientPrivilege)

	appConn := database.OpenConn(t, dbtest.RoleAppTenant)
	for _, tbl := range []string{
		"ws_workspaces",
		"ws_workspace_runtime",
		"ws_daemon_instances",
		"ws_workspace_credentials",
		"ws_workspace_grants",
		"ws_terminals",
	} {
		var count int
		if err = appConn.QueryRow(ctx, `SELECT count(*) FROM public.`+tbl).Scan(&count); err != nil || count != 0 {
			t.Fatalf("bare role_app_tenant on public.%s = (%d, %v), want (0, nil)", tbl, count, err)
		}
	}
}
