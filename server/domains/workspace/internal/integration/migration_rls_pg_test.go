package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
)

const legacyInsert = `INSERT INTO public.ws_workspace_credentials
	(id,tenant_id,workspace_id,token_prefix,token_sha256,environment,created_by_actor_id,native_session_id,revoked_at)
	VALUES(uuidv7(),$1,$2,'mc_wk_test',sha256(uuid_send($2)),'test',uuidv7(),NULL,NULL)`

func execPG(t *testing.T, c *pgx.Conn, stmt string, args ...any) {
	t.Helper()
	if _, err := c.Exec(t.Context(), stmt, args...); err != nil {
		t.Fatal(err)
	}
}

func TestSessionOnlyMigrationLegacyWriteFence(t *testing.T) {
	t.Parallel()
	const baseline, expanded = 20261231093041, 20261231190736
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
	if _, err = provider.UpTo(ctx, baseline); err != nil {
		t.Fatal(err)
	}
	app := database.OpenConn(t, dbtest.RoleAppTenant)
	tenant, target, other := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	execPG(t, app, `SELECT set_config('app.tenant_id',$1,false)`, tenant.String())
	for _, id := range []uuid.UUID{target, other} {
		execPG(t, app, `INSERT INTO public.ws_workspaces(id,tenant_id,name,owner_scope) VALUES($1,$2,'legacy','tenant')`, id, tenant)
		execPG(t, app, legacyInsert, tenant, id)
		execPG(t, app, `INSERT INTO public.ws_daemon_instances(tenant_id,workspace_id,instance_id,boot_sequence) VALUES($1,$2,'old',1)`, tenant, id)
		execPG(t, app, `INSERT INTO public.ws_workspace_runtime(tenant_id,workspace_id,current_instance_id,epoch_counter,connection_generation) VALUES($1,$2,'old',1,1)`, tenant, id)
	}
	historical := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	execPG(t, app, `INSERT INTO public.ws_workspace_credentials(id,tenant_id,workspace_id,token_prefix,token_sha256,environment,created_by_actor_id,revoked_at)
		VALUES(uuidv7(),$1,$2,'old',sha256(uuid_send(uuidv7())),'test',uuidv7(),$3)`, tenant, target, historical)
	for round := range 2 {
		if _, err = provider.UpTo(ctx, expanded); err != nil {
			t.Fatal(err)
		}
		var ready bool
		err = app.QueryRow(ctx, `SELECT to_regclass('public.uq_ws_workspaces_registration_attempt') IS NOT NULL
			AND (SELECT convalidated FROM pg_constraint WHERE conname='chk_ws_workspaces_registration_attempt')
			AND NOT (SELECT convalidated FROM pg_constraint WHERE conname='chk_ws_workspace_credentials_no_new_static')`).Scan(&ready)
		if err != nil || !ready {
			t.Fatal("incomplete expansion", err)
		}
		requireLegacyRollback(t, app, tenant)
		if round == 0 {
			if _, err = provider.DownTo(ctx, baseline); err != nil {
				t.Fatal(err)
			}
			err = app.QueryRow(ctx, `SELECT has_table_privilege('public.ws_workspaces','UPDATE')
				AND to_regclass('public.uq_ws_workspaces_registration_attempt') IS NULL
				AND NOT EXISTS(SELECT FROM pg_attribute WHERE attrelid='public.ws_workspaces'::regclass AND attname='registration_attempt_id')
				AND NOT EXISTS(SELECT FROM pg_constraint WHERE conname='chk_ws_workspace_credentials_no_new_static')`).Scan(&ready)
			if err != nil || !ready {
				t.Fatal("incomplete rollback", err)
			}
		}
	}
	f := fixture{db: database, pools: database.OpenRolePools(t), tenants: newActiveTenants(), store: store.New(), events: &eventstest.FakePublisher{}, closed: &closedCredentials{}, daemon: &fakeDaemon{}}
	f.devices = newDevices(t, database, f.pools.App, f.tenants)
	f.svc = f.buildAPI()
	ids := []uuid.UUID{target, other}
	if err = f.pools.App.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		rows, e := f.store.ListActiveSources(c, r, tenant, ids)
		if e != nil || len(rows) != 0 {
			t.Fatal("legacy route source", e)
		}
		verified, e := f.svc.registryService.ActiveVerifiedRoutes(c, r, tenant, ids)
		if len(verified) != 0 {
			t.Fatal("legacy route was verified")
		}
		return e
	}); err != nil {
		t.Fatal(err)
	}
	device := f.devices.approve(t, tenant, uuid.NewV7())
	id := public.WorkspaceIDFromUUID(target)
	bound := f.devices.bind(t, f.svc.credentialService, device, id)
	if _, err = f.devices.Authenticate(ctx, bound.token); err != nil {
		t.Fatal(err)
	}
	var retired time.Time
	err = app.QueryRow(ctx, `SELECT revoked_at FROM public.ws_workspace_credentials WHERE workspace_id=$1 AND token_sha256=sha256(uuid_send($1))`, target).Scan(&retired)
	if err != nil || retired.IsZero() {
		t.Fatal("legacy slot was not retired", err)
	}
	if _, err = f.svc.RevokeNativeBinding(device.ctx, tenant, id, bound.credentialID); err != nil {
		t.Fatal(err)
	}
	// Leave the active slot free: the check, not the unique index, must
	// prevent an old writer from clearing the historical revocation.
	_, err = app.Exec(ctx, `UPDATE public.ws_workspace_credentials SET revoked_at=NULL
		WHERE workspace_id=$1 AND token_sha256=sha256(uuid_send($1))`, target)
	dbtest.AssertSQLState(t, err, pgerrcode.CheckViolation)
	f.devices.bind(t, f.svc.credentialService, device, id)
	var active, untouched, retiredOnce, native int
	err = app.QueryRow(ctx, `SELECT count(*) FILTER(WHERE native_session_id IS NULL AND revoked_at IS NULL AND workspace_id=$1),
		count(*) FILTER(WHERE revoked_at=$2), count(*) FILTER(WHERE revoked_at=$3 AND native_session_id IS NULL AND workspace_id=$4),
		count(*) FILTER(WHERE native_session_id IS NOT NULL AND workspace_id=$4 AND revoked_at IS NULL)
		FROM public.ws_workspace_credentials`, other, historical, retired, target).Scan(&active, &untouched, &retiredOnce, &native)
	if err != nil || active != 1 || untouched != 1 || retiredOnce != 1 || native != 1 {
		t.Fatalf("legacy=%d historical=%d retired=%d native=%d: %v", active, untouched, retiredOnce, native, err)
	}
}

func requireLegacyRollback(t *testing.T, app *pgx.Conn, tenant uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	code, id := uuid.NewV7(), uuid.NewV7()
	execPG(t, app, `INSERT INTO public.ws_workspace_enrollments(id,tenant_id,token_prefix,token_sha256,environment,created_by_actor_id,expires_at,owner_scope)
		VALUES($1,$2,'mc_enr_test',sha256(uuid_send($1)),'test',uuidv7(),now()+interval '1 hour','tenant')`, code, tenant)
	err := pgx.BeginFunc(ctx, app, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, `INSERT INTO public.ws_workspaces(id,tenant_id,name,owner_scope) VALUES($1,$2,'legacy pod','tenant')`, id, tenant); e != nil {
			return e
		}
		tag, e := tx.Exec(ctx, `UPDATE public.ws_workspace_enrollments SET workspace_id=$1,redeemed_at=now() WHERE id=$2 AND redeemed_at IS NULL`, id, code)
		if e != nil || tag.RowsAffected() != 1 {
			t.Fatal("old redemption failed before fence", e)
		}
		_, e = tx.Exec(ctx, legacyInsert, tenant, id)
		return e
	})
	pg, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pg.Code != pgerrcode.CheckViolation || pg.ConstraintName != "chk_ws_workspace_credentials_no_new_static" {
		t.Fatal("wrong write failure", err)
	}
	var clean bool
	err = app.QueryRow(ctx, `SELECT redeemed_at IS NULL AND workspace_id IS NULL
		AND NOT EXISTS(SELECT FROM public.ws_workspaces WHERE id=$1)
		AND NOT EXISTS(SELECT FROM public.ws_workspace_credentials WHERE workspace_id=$1)
		FROM public.ws_workspace_enrollments WHERE id=$2`, id, code).Scan(&clean)
	if err != nil || !clean {
		t.Fatal("partial legacy redemption", err)
	}
}

func TestNativeRoleBoundaries(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	app := p.db.OpenConn(t, dbtest.RoleAppTenant)
	worker := p.db.OpenConn(t, dbtest.RoleWorker)
	admin := p.db.OpenConn(t, dbtest.RoleAdminRW)
	reader := p.db.OpenConn(t, dbtest.RoleAdminRO)
	checkDenied := func(c *pgx.Conn, stmt string) {
		t.Helper()
		_, err := c.Exec(ctx, stmt)
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
	for _, scope := range []string{"", uuid.NewV7().String()} {
		execPG(t, app, `SELECT set_config('app.tenant_id',$1,false),set_config('app.workspace_credential_sha256',repeat('aa',32),false)`, scope)
		var count int
		if err := app.QueryRow(ctx, `SELECT count(*) FROM public.ws_workspace_credentials`).Scan(&count); err != nil || count != 0 {
			t.Fatal("cross-tenant binding", count, err)
		}
	}
	execPG(t, app, `SELECT set_config('app.tenant_id',$1,false)`, p.tenantID.String())
	checkDenied(app, `UPDATE public.ws_workspaces SET registration_attempt_id=uuidv7()`)
	tag, err := app.Exec(ctx, `UPDATE public.ws_workspaces SET name='updated',lifecycle=lifecycle,access_revision=access_revision+1,
		owner_scope='user',owner_user_id=$1 WHERE id=$2`, p.device.user.UUID(), p.ID.UUID())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatal("mutable columns", err)
	}
	for _, stmt := range []string{`UPDATE public.ws_workspace_credentials SET revoked_at=now()`, `DELETE FROM public.ws_workspace_credentials`, `INSERT INTO public.ws_workspace_credentials DEFAULT VALUES`} {
		checkDenied(worker, stmt)
	}
	execPG(t, worker, `SET ROLE role_system_ro`)
	execPG(t, worker, `SELECT id,user_id,session_source,revoked_at,expires_at,link_tenant_id FROM public.iam_sessions`)
	checkDenied(worker, `SELECT token_sha256 FROM public.iam_sessions`)
	var columns int
	if err = worker.QueryRow(ctx, `SELECT count(*) FROM pg_attribute WHERE attrelid='public.iam_sessions'::regclass AND attnum>0 AND NOT attisdropped
		AND has_column_privilege(attrelid,attnum,'SELECT')`).Scan(&columns); err != nil || columns != 6 {
		t.Fatal("session grants", columns, err)
	}
	for _, c := range []*pgx.Conn{worker, reader, admin} {
		checkDenied(c, `SELECT token_sha256 FROM public.ws_workspace_credentials`)
	}
	checkDenied(reader, `UPDATE public.ws_workspace_credentials SET revoked_at=now()`)
	checkDenied(admin, `UPDATE public.ws_workspace_credentials SET native_session_id=uuidv7()`)
	for _, scope := range []uuid.UUID{uuid.NewV7(), p.tenantID} {
		execPG(t, admin, `SELECT set_config('app.tenant_id',$1,false)`, scope.String())
		tag, err = admin.Exec(ctx, `UPDATE public.ws_workspace_credentials SET revoked_at=now() WHERE id=$1 AND native_session_id=$2`, p.credentialID.UUID(), p.device.input.NativeSessionID.UUID())
		if err != nil || (tag.RowsAffected() == 1) != (scope == p.tenantID) {
			t.Fatal("admin scoped revoke", tag, err)
		}
	}
}
