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
	// Reproduce the transitional writer's scoped retirement before binding.
	// The other workspace must keep its historical active slot until retirement.
	execPG(t, app, `UPDATE public.ws_workspace_credentials SET revoked_at=statement_timestamp()
		WHERE tenant_id=$1 AND workspace_id=$2 AND native_session_id IS NULL AND revoked_at IS NULL`, tenant, target)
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
	live := f.devices.bind(t, f.svc.credentialService, device, id)
	empty := uuid.NewV7()
	execPG(t, app, `INSERT INTO public.ws_workspaces(id,tenant_id,name,owner_scope) VALUES($1,$2,'empty','tenant')`, empty, tenant)
	var active, untouched, retiredOnce, native int
	err = app.QueryRow(ctx, `SELECT count(*) FILTER(WHERE native_session_id IS NULL AND revoked_at IS NULL AND workspace_id=$1),
		count(*) FILTER(WHERE revoked_at=$2), count(*) FILTER(WHERE revoked_at=$3 AND native_session_id IS NULL AND workspace_id=$4),
		count(*) FILTER(WHERE native_session_id IS NOT NULL AND workspace_id=$4 AND revoked_at IS NULL)
		FROM public.ws_workspace_credentials`, other, historical, retired, target).Scan(&active, &untouched, &retiredOnce, &native)
	if err != nil || active != 1 || untouched != 1 || retiredOnce != 1 || native != 1 {
		t.Fatalf("legacy=%d historical=%d retired=%d native=%d: %v", active, untouched, retiredOnce, native, err)
	}
	t.Run("NativeBindingContract", func(t *testing.T) {
		verifyBindingContract(t, database, provider, app, tenant, other, empty, historical, func() {
			if _, authErr := f.devices.Authenticate(t.Context(), live.token); authErr != nil {
				t.Fatal("native authorization lost", authErr)
			}
		})
	})
}

func bindingSnapshot(t *testing.T, app *pgx.Conn, native bool) string {
	t.Helper()
	var rows string
	err := app.QueryRow(t.Context(), `SELECT jsonb_agg(jsonb_build_array(id,tenant_id,workspace_id,
		native_session_id,environment,created_by_actor_id,created_at,revoked_at) ORDER BY id)::text
		FROM public.ws_workspace_credentials WHERE (native_session_id IS NOT NULL)=$1`, native).Scan(&rows)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func requireBindingState(t *testing.T, c *pgx.Conn, query string, args ...any) {
	t.Helper()
	var ok bool
	if err := c.QueryRow(t.Context(), query, args...).Scan(&ok); err != nil || !ok {
		t.Fatalf("binding invariant failed: %s: %v", query, err)
	}
}

func verifyBindingContract(t *testing.T, database *dbtest.TestDatabase, p *goose.Provider, app *pgx.Conn,
	tenant, other, empty uuid.UUID, historical time.Time, authenticate func(),
) {
	t.Helper()
	const expanded, retired, cleaned, contracted = 20261231190736, 20261231224045, 20261231224046, 20261231224047
	ctx := t.Context()
	migrator := database.OpenConn(t, dbtest.RoleMigrator)
	requireBindingState(t, app, `SELECT count(*)=2 AND count(revoked_at)=1 FROM public.ws_workspace_credentials
		WHERE native_session_id IS NOT NULL`)
	native := bindingSnapshot(t, app, true)
	check := func() {
		t.Helper()
		if bindingSnapshot(t, app, true) != native {
			t.Fatal("native binding metadata or revocations changed")
		}
		authenticate()
		requireBindingState(t, app, `SELECT EXISTS(SELECT FROM public.ws_workspaces WHERE id=$1)
			AND NOT EXISTS(SELECT FROM public.ws_workspace_credentials WHERE workspace_id=$1)`, empty)
		requireBindingState(t, migrator, `SELECT relrowsecurity AND relforcerowsecurity
			AND NOT EXISTS(SELECT FROM pg_policy WHERE polrelid=pg_class.oid AND polname LIKE 'tmp%')
			AND NOT EXISTS(SELECT FROM public.ws_workspace_credentials)
			FROM pg_class WHERE oid='public.ws_workspace_credentials'::regclass`)
	}
	up := func(version int64) {
		t.Helper()
		if _, err := p.UpTo(ctx, version); err != nil {
			t.Fatal(err)
		}
		check()
	}
	down := func(version int64) {
		t.Helper()
		if _, err := p.DownTo(ctx, version); err != nil {
			t.Fatal(err)
		}
		check()
	}
	up(retired)
	requireBindingState(t, app, `SELECT count(*)=3 AND count(revoked_at)=3
		AND count(*) FILTER(WHERE revoked_at=$1)=1 AND count(*) FILTER(WHERE workspace_id=$2)=1
		FROM public.ws_workspace_credentials WHERE native_session_id IS NULL`, historical, other)
	static := bindingSnapshot(t, app, false)
	down(expanded)
	if bindingSnapshot(t, app, false) != static {
		t.Fatal("rollback changed static revocations")
	}
	up(retired)
	if bindingSnapshot(t, app, false) != static {
		t.Fatal("retirement changed historical timestamps")
	}
	requireBindingState(t, app, `SELECT convalidated FROM pg_constraint WHERE conrelid='public.ws_workspace_credentials'::regclass
		AND conname='chk_ws_workspace_credentials_no_new_static'`)

	up(cleaned)
	requireBindingState(t, app, `SELECT NOT convalidated AND NOT EXISTS(
		SELECT FROM public.ws_workspace_credentials WHERE native_session_id IS NULL)
		FROM pg_constraint WHERE conrelid='public.ws_workspace_credentials'::regclass
		AND conname='chk_ws_workspace_credentials_native_session_id'`)
	// Exercise contraction alone, then the complete rollback and re-apply.
	for _, rollback := range []int64{retired, expanded} {
		up(contracted)
		requireContractSchema(t, app)
		down(rollback)
		requireBindingState(t, app, `SELECT count(*)=2 AND bool_and(native_session_id IS NOT NULL
			AND token_sha256 IS NULL AND token_prefix='native_session') FROM public.ws_workspace_credentials`)
		requireBindingState(t, app, `SELECT NOT attnotnull AND EXISTS(SELECT FROM pg_constraint
				WHERE conrelid=attrelid AND conname='chk_ws_workspace_credentials_no_new_static')
				AND EXISTS(SELECT FROM pg_policies WHERE policyname='ws_workspace_credentials_read'
					AND qual LIKE '%app.workspace_credential_sha256%')
				FROM pg_attribute WHERE attrelid='public.ws_workspace_credentials'::regclass AND attname='native_session_id'`)
		requireBindingState(t, app, `SELECT count(*)=4 AND bool_and(convalidated)
				FROM pg_constraint WHERE conrelid='public.ws_workspace_credentials'::regclass
				AND conname IN (
					'ws_workspace_credentials_token_prefix_check',
					'ws_workspace_credentials_token_sha256_check',
					'chk_ws_workspace_credentials_kind',
					'chk_ws_workspace_credentials_no_new_static'
				)`)
		for _, role := range []string{dbtest.RoleAdminRO, dbtest.RoleAdminRW, dbtest.RoleSystemRO} {
			requireBindingState(t, app, `SELECT has_column_privilege($1,'public.ws_workspace_credentials','token_prefix','SELECT')
				AND NOT has_column_privilege($1,'public.ws_workspace_credentials','token_sha256','SELECT')`, role)
		}
		requireLegacyRollback(t, app, tenant)
	}
	up(contracted)
	requireWorkspaceRoleGrants(t, database)
	const insert = `INSERT INTO public.ws_workspace_credentials
		(id,tenant_id,workspace_id,native_session_id,environment,created_by_actor_id)
		VALUES(uuidv7(),$1,$2,$3,'test',uuidv7())`
	_, err := app.Exec(ctx, insert, tenant, empty, nil)
	dbtest.AssertSQLState(t, err, pgerrcode.NotNullViolation)
	_, err = app.Exec(ctx, insert, tenant, empty, uuid.Nil())
	dbtest.AssertSQLState(t, err, pgerrcode.CheckViolation)
}

func requireContractSchema(t *testing.T, app *pgx.Conn) {
	t.Helper()
	requireBindingState(t, app, `SELECT count(*)=8 AND count(*) FILTER(WHERE attname IN ('token_prefix','token_sha256'))=0
		AND count(*) FILTER(WHERE attname='native_session_id' AND attnotnull)=1
		FROM pg_attribute WHERE attrelid='public.ws_workspace_credentials'::regclass AND attnum>0 AND NOT attisdropped`)
	requireBindingState(t, app, `SELECT convalidated FROM pg_constraint WHERE conrelid='public.ws_workspace_credentials'::regclass
		AND conname='chk_ws_workspace_credentials_native_session_id'`)
	requireBindingState(t, app, `SELECT qual LIKE '%app.tenant_id%' AND qual NOT LIKE '%workspace_credential_sha256%'
		FROM pg_policies WHERE schemaname='public' AND policyname='ws_workspace_credentials_read'`)
	execPG(t, app, `BEGIN`)
	execPG(t, app, `SET LOCAL app.tenant_id=''`)
	execPG(t, app, `SET LOCAL app.workspace_credential_sha256='not-hex'`)
	requireBindingState(t, app, `SELECT NOT EXISTS(SELECT FROM public.ws_workspace_credentials)`)
	execPG(t, app, `ROLLBACK`)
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
	for _, stmt := range []string{`SELECT id FROM public.ws_workspace_credentials`, `UPDATE public.ws_workspace_credentials SET revoked_at=now()`, `DELETE FROM public.ws_workspace_credentials`, `INSERT INTO public.ws_workspace_credentials DEFAULT VALUES`} {
		checkDenied(worker, stmt)
	}
	execPG(t, worker, `SET ROLE role_system_ro`)
	requireBindingState(t, worker, `SELECT NOT rolcanlogin FROM pg_roles WHERE rolname=current_user`)
	for _, c := range []*pgx.Conn{reader, worker} {
		requireBindingState(t, c, `SELECT EXISTS(SELECT FROM public.ws_workspace_credentials WHERE id=$1
			AND native_session_id=$2 AND revoked_at IS NULL)`, p.credentialID.UUID(), p.device.input.NativeSessionID.UUID())
		checkDenied(c, `UPDATE public.ws_workspace_credentials SET revoked_at=now()`)
	}
	execPG(t, worker, `SELECT id,user_id,session_source,revoked_at,expires_at,link_tenant_id FROM public.iam_sessions`)
	checkDenied(worker, `SELECT token_sha256 FROM public.iam_sessions`)
	var columns int
	if err = worker.QueryRow(ctx, `SELECT count(*) FROM pg_attribute WHERE attrelid='public.iam_sessions'::regclass AND attnum>0 AND NOT attisdropped
		AND has_column_privilege(attrelid,attnum,'SELECT')`).Scan(&columns); err != nil || columns != 6 {
		t.Fatal("session grants", columns, err)
	}
	for _, c := range []*pgx.Conn{worker, reader, admin} {
		_, err = c.Exec(ctx, `SELECT token_sha256 FROM public.ws_workspace_credentials`)
		dbtest.AssertSQLState(t, err, pgerrcode.UndefinedColumn)
	}
	requireBindingState(t, admin, `SELECT NOT EXISTS(SELECT id FROM public.ws_workspace_credentials)`)
	checkDenied(admin, `UPDATE public.ws_workspace_credentials SET native_session_id=uuidv7()`)
	for _, scope := range []uuid.UUID{uuid.NewV7(), p.tenantID} {
		execPG(t, admin, `SELECT set_config('app.tenant_id',$1,false)`, scope.String())
		tag, err = admin.Exec(ctx, `UPDATE public.ws_workspace_credentials SET revoked_at=now() WHERE id=$1 AND native_session_id=$2`, p.credentialID.UUID(), p.device.input.NativeSessionID.UUID())
		if err != nil || (tag.RowsAffected() == 1) != (scope == p.tenantID) {
			t.Fatal("admin scoped revoke", tag, err)
		}
	}
}
