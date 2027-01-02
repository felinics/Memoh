package bootstrap_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/db/agentevents"
	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

var ossBootstrapEventsCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	DSNEnv:    dbtest.AgentEventsPostgresDSNEnv,
	RoleSpecs: dbtest.AgentEventsRoleSpecs(),
	Migrate:   agentsession.RunAgentEventMigrations,
})

// Settle the targeted wait after its primary snapshot has supplied the
// listener key, but before PostgreSQL takes the event read snapshot.
type settleBeforeRead struct {
	key    string
	settle func()
}

type appliedPageProbe struct {
	deadlines []time.Time
	cancel    context.CancelFunc
}

type cancelDrainCount string

func (name cancelDrainCount) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: "+string(name)+" ") {
		query, cancel := context.WithCancel(ctx)
		cancel()
		return query
	}
	return ctx
}

func (cancelDrainCount) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (p *appliedPageProbe) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	for _, arg := range data.Args {
		if _, ok := arg.([]int64); ok {
			deadline, _ := ctx.Deadline()
			p.deadlines = append(p.deadlines, deadline)
			if len(p.deadlines) == 2 {
				p.cancel()
			}
			break
		}
	}
	return ctx
}

func (*appliedPageProbe) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (s settleBeforeRead) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	for _, arg := range data.Args {
		if keys, ok := arg.([]string); ok && slices.Contains(keys, s.key) {
			s.settle()
			break
		}
	}
	return ctx
}

func (settleBeforeRead) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func preflightPrimary(t *testing.T) (*db.Pool, *dbtest.TestDatabase) {
	t.Helper()
	dbtest.RequirePostgres(t)
	database := ossBootstrapCluster.NewDatabase(t)
	cfg := db.DefaultMigrateConfig()
	cfg.DSN = config.NewSecret(database.Migrator)
	if err := db.MigrateUp(t.Context(), cfg, migrations.FS); err != nil {
		t.Fatal(err)
	}
	return database.OpenRolePool(t, dbtest.RoleWorker, 1), database
}

func preflightEvents(t *testing.T) *db.Pool {
	t.Helper()
	dbtest.RequireAgentEventsPostgres(t)
	return ossBootstrapEventsCluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleWorker, 1)
}

func requireCheck(t *testing.T, err error, reasons ...string) {
	t.Helper()
	if len(reasons) == 0 && err != nil {
		t.Fatal(err)
	}
	for _, reason := range reasons {
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("want rejection for %q, got %v", reason, err)
		}
	}
}

func requirePreflight(t *testing.T, primary, events *db.Pool, reasons ...string) {
	t.Helper()
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primary, events).PreflightDB(t.Context()), reasons...)
}

func tenantExec(t *testing.T, pool *db.Pool, tenant uuid.UUID, sql string, args ...any) {
	t.Helper()
	ctx := t.Context()
	err := pgx.BeginFunc(ctx, pool.RawPool(), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
	requireCheck(t, err)
}

func requireState(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	var ok bool
	if err := conn.QueryRow(t.Context(), sql, args...).Scan(&ok); err != nil || !ok {
		t.Fatalf("%s: %t, %v", sql, ok, err)
	}
}

func openPreflightPool(t *testing.T, cfg *pgxpool.Config) *db.Pool {
	t.Helper()
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	requireCheck(t, err)
	t.Cleanup(pool.Close)
	return db.NewPool(pool)
}

func installPreflightRole(t *testing.T, admin *pgx.Conn, setup, teardown string) {
	t.Helper()
	// Role membership is cluster-wide. Create and grant in one transaction.
	_, err := admin.Exec(t.Context(), setup)
	requireCheck(t, err)
	t.Cleanup(func() {
		if _, err := admin.Exec(context.WithoutCancel(t.Context()), teardown); err != nil {
			t.Errorf("remove preflight role: %v", err)
		}
	})
}

func TestEventMigrationGrantsOnlyLeastPrivilegeRoles(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	ctx := t.Context()
	// The standard fixture has all primary roles (including role_admin_ro,
	// role_admin_rw, and role_app_tenant). Use an empty, disposable database
	// with no primary schema; never edit shared roles.
	legacy := ossBootstrapCluster.NewEmptyDatabase(t)
	cfg := db.DefaultMigrateConfig()
	cfg.DSN = config.NewSecret(legacy.Migrator)
	requireCheck(t, agentsession.RunAgentEventMigrations(ctx, cfg))
	su := legacy.OpenSuperuser(t)

	// role_app_tenant receives strictly FORCE-RLS-bound DML on public.pending_events
	// and read-only goose_db_version metadata, never role_system_ro or DDL/excess table privileges.
	app := legacy.OpenRolePool(t, dbtest.RoleAppTenant, 1)
	dbtest.AssertSQLState(t, app.VerifySystemReadRole(ctx), "42501")
	requireCheck(t, app.VerifyNoSystemReadRole(ctx))
	requireState(t, su, `
		SELECT has_table_privilege($1, 'public.pending_events', 'SELECT')
		   AND has_table_privilege($1, 'public.pending_events', 'INSERT')
		   AND has_table_privilege($1, 'public.pending_events', 'UPDATE')
		   AND has_table_privilege($1, 'public.pending_events', 'DELETE')
		   AND NOT has_table_privilege($1, 'public.pending_events', 'TRUNCATE')
		   AND NOT has_table_privilege($1, 'public.pending_events', 'REFERENCES')
		   AND NOT has_table_privilege($1, 'public.pending_events', 'TRIGGER')
		   AND NOT has_schema_privilege($1, 'public', 'CREATE')`, dbtest.RoleAppTenant)

	// Primary-only admin roles must never receive any privileges on public.pending_events.
	for _, forbiddenRole := range []string{dbtest.RoleAdminRO, dbtest.RoleAdminRW} {
		adminPool := legacy.OpenRolePool(t, forbiddenRole, 1)
		requireState(t, su, `
			SELECT NOT has_any_column_privilege($1, 'public.pending_events', 'SELECT, INSERT, UPDATE')
			   AND NOT has_table_privilege($1, 'public.pending_events', 'DELETE')`, forbiddenRole)
		for _, statement := range []string{
			`SELECT event_id FROM public.pending_events`,
			`INSERT INTO public.pending_events (tenant_id, event_id, deadline)
			 VALUES (current_setting('app.tenant_id')::uuid, 'probe', now())`,
			`UPDATE public.pending_events SET deadline = now()`,
			`DELETE FROM public.pending_events`,
		} {
			err := pgx.BeginFunc(ctx, adminPool.RawPool(), func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, uuid.NewV7().String()); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, statement)
				return err
			})
			dbtest.AssertSQLState(t, err, "42501")
		}
	}
}

func TestAgentEventsLeastPrivilegePostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequireAgentEventsPostgres(t)
	ctx := t.Context()
	p, primary := preflightPrimary(t)
	events := ossBootstrapEventsCluster.NewDatabase(t)
	e := events.OpenRolePool(t, dbtest.RoleWorker, 1)
	requirePreflight(t, p, e)
	requirePreflight(t, p, events.OpenRolePool(t, dbtest.RoleMigrator, 1), "role_system_ro scan contract")
	requirePreflight(t, primary.OpenRolePool(t, dbtest.RoleAppTenant, 1), p, "same PostgreSQL cluster and database")

	for _, tc := range []struct {
		pool      *db.Pool
		table     string
		allowed   []string
		forbidden []string
	}{
		{
			p, "public.agent_session_completion_intents",
			[]string{"created_at", "operation", "seq", "session_id", "tenant_id"},
			[]string{"immutable_result", "source_event_id"},
		},
		{
			e, "public.pending_events",
			[]string{"completion_seq", "created_at", "deadline", "event_id", "listeners", "occurred_at", "tenant_id"},
			[]string{"payload", "frozen_payloads", "completion_source_id"},
		},
	} {
		requireCheck(t, tc.pool.VerifySystemReadContract(ctx, `
			SELECT array_agg(attname::text ORDER BY attname::text COLLATE "C") = $2::text[]
			FROM pg_attribute WHERE attrelid = $1::text::regclass AND attnum > 0 AND NOT attisdropped
			  AND has_column_privilege(current_user, attrelid, attnum, 'SELECT')`, tc.table, tc.allowed))
		for _, col := range tc.forbidden {
			err := tc.pool.VerifySystemReadContract(ctx, `SELECT NOT EXISTS (SELECT `+col+` FROM `+tc.table+` WHERE false)`)
			dbtest.AssertSQLState(t, err, "42501")
		}
	}

	// Membership permits SET ROLE, never the union of worker payloads and global visibility.
	admin := events.OpenSuperuser(t)
	cfg := e.RawPool().Config()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = "event_worker_"+rand.Text(), rand.Text()
	login := pgx.Identifier{cfg.ConnConfig.User}.Sanitize()
	installPreflightRole(t, admin, `
		CREATE ROLE `+login+` LOGIN PASSWORD '`+cfg.ConnConfig.Password+`';
		GRANT role_worker TO `+login+` WITH INHERIT TRUE;
		GRANT role_system_ro TO `+login+` WITH INHERIT FALSE`, `DROP ROLE `+login)
	worker := openPreflightPool(t, cfg)
	requirePreflight(t, p, worker)
	_, err := admin.Exec(ctx, `GRANT role_system_ro TO `+login+` WITH INHERIT TRUE`)
	requireCheck(t, err)
	requirePreflight(t, p, worker, "must not inherit role_system_ro")
}

func TestAgentEventsSchemaAndScanDomainPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequireAgentEventsPostgres(t)
	p, _ := preflightPrimary(t)
	reject := func(name, ddl string, reasons ...string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			database := ossBootstrapEventsCluster.NewDatabase(t)
			_, err := database.OpenSuperuser(t).Exec(t.Context(), ddl)
			requireCheck(t, err)
			requirePreflight(t, p, database.OpenRolePool(t, dbtest.RoleWorker, 1), reasons...)
		})
	}
	reject("missing_table", `DROP TABLE public.pending_events`, "missing required table public.pending_events")
	for _, col := range []string{"listeners", "frozen_payloads", "created_at", "updated_at"} {
		reject("missing_"+col, `ALTER TABLE public.pending_events DROP COLUMN `+col+` CASCADE`, col)
	}
	for _, grant := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
		reject("missing_"+grant, `REVOKE `+grant+` ON public.pending_events FROM role_worker`, "lacks "+grant)
	}
	for _, rls := range []string{"DISABLE", "NO FORCE"} {
		reject(rls, `ALTER TABLE public.pending_events `+rls+` ROW LEVEL SECURITY`, "ENABLE and FORCE")
	}
	for _, col := range []string{"payload", "frozen_payloads", "completion_source_id"} {
		reject("exposed_"+col, `GRANT SELECT (`+col+`) ON public.pending_events TO role_system_ro`, "column isolation", col)
	}
	const drop = `ALTER TABLE public.pending_events DROP CONSTRAINT chk_pending_events_listeners;`
	const add = `ALTER TABLE public.pending_events ADD CONSTRAINT chk_pending_events_listeners CHECK `
	for name, replacement := range map[string]string{
		"missing":     "",
		"unrelated":   add + `(event_id <> '')`,
		"unvalidated": add + `(public.pending_events_valid_listeners(listeners, occurred_at, completion_seq, frozen_payloads)) NOT VALID`,
	} {
		reject("listener_constraint_"+name, drop+replacement, "chk_pending_events_listeners")
	}
	// A higher version does not fill a gap in the set of applied migrations.
	versions, err := db.RequiredMigrationVersions(agentevents.FS)
	requireCheck(t, err)
	reject("migration_gap", fmt.Sprintf(`INSERT INTO public.goose_db_version (version_id, is_applied)
		VALUES (20990101000000, true), (%d, false)`, versions[0]), "migrations are incomplete")

	for name, role := range map[string]string{"missing_policy": "", "restricted": "PUBLIC", "inherited": "group"} {
		t.Run(name, func(t *testing.T) {
			database := ossBootstrapEventsCluster.NewDatabase(t)
			admin := database.OpenSuperuser(t)
			ddl := `DROP POLICY pending_events_system_read ON public.pending_events`
			if role == "group" {
				role = pgx.Identifier{"event_readers_" + rand.Text()}.Sanitize()
				installPreflightRole(t, admin, `CREATE ROLE `+role+` NOLOGIN; GRANT `+role+` TO role_system_ro WITH INHERIT TRUE`,
					`DROP POLICY IF EXISTS hide_events ON public.pending_events; DROP ROLE `+role)
			}
			if role != "" {
				ddl = `CREATE POLICY hide_events ON public.pending_events AS RESTRICTIVE FOR SELECT TO ` + role + ` USING (false)`
			}
			_, err := admin.Exec(t.Context(), ddl)
			requireCheck(t, err)
			e := database.OpenRolePool(t, dbtest.RoleWorker, 1)
			requirePreflight(t, p, e, "role_system_ro scan contract", "pending_events")
			requireCheck(t, agentsession.NewAgentEventsMaintenance(p, e).VerifyWatermarks(t.Context()), "public.pending_events")
		})
	}
}

func TestUnsafePrimaryScansPreserveUnrelayedIntentsPostgres18(t *testing.T) {
	t.Parallel()
	e := preflightEvents(t)
	p, primary := preflightPrimary(t)
	tenant, session := uuid.NewV7(), uuid.NewV7()
	tenantExec(t, p, tenant, `INSERT INTO public.agent_sessions (tenant_id, id, completion_seq) VALUES ($1, $2, 1)`, tenant, session)
	tenantExec(t, p, tenant, `INSERT INTO public.agent_session_completion_intents (tenant_id, session_id, seq, operation)
		VALUES ($1, $2, 1, 'reset')`, tenant, session)
	requirePreflight(t, p, e)
	maintenance := agentsession.NewAgentEventsMaintenance(p, e)
	admin := primary.OpenSuperuser(t)
	check := func(t *testing.T, reason string) {
		t.Helper()
		ctx := t.Context()
		requirePreflight(t, p, e, "role_system_ro", reason)
		requireCheck(t, maintenance.VerifyWatermarks(ctx), "role_system_ro", reason)
		requireCheck(t, agentsession.NewAgentEventsMaintenance(p, nil).PreflightDisabled(ctx), "role_system_ro", reason)
		requireCheck(t, maintenance.VerifySafeToDisable(ctx), "role_system_ro", reason)
		_, err := maintenance.Drain(ctx)
		requireCheck(t, err, "role_system_ro", reason)
		requireState(t, admin, `SELECT EXISTS (SELECT FROM public.agent_session_completion_intents
			WHERE tenant_id = $1 AND session_id = $2 AND seq = 1 AND operation = 'reset')`, tenant, session)
		requireCheck(t, e.VerifySystemReadContract(ctx, `SELECT NOT EXISTS (SELECT tenant_id FROM public.pending_events)`))
	}
	const intents = "public.agent_session_completion_intents"
	for _, table := range []string{"agent_sessions", "agent_session_completion_intents"} {
		t.Run("hidden_"+table, func(t *testing.T) {
			policy := table + "_system_read ON public." + table
			_, err := admin.Exec(t.Context(), `DROP POLICY `+policy)
			requireCheck(t, err)
			t.Cleanup(func() {
				_, err := admin.Exec(context.WithoutCancel(t.Context()), `CREATE POLICY `+policy+` FOR SELECT TO role_system_ro USING (true)`)
				requireCheck(t, err)
			})
			check(t, table)
		})
	}
	for _, col := range []string{"immutable_result", "source_event_id"} {
		for _, grant := range []string{"direct", "inherited"} {
			t.Run(grant+"_"+col, func(t *testing.T) {
				role := "role_system_ro"
				if grant == "inherited" {
					role = pgx.Identifier{"intent_readers_" + rand.Text()}.Sanitize()
					installPreflightRole(t, admin, `CREATE ROLE `+role+` NOLOGIN; GRANT `+role+` TO role_system_ro WITH INHERIT TRUE`,
						`REVOKE ALL ON `+intents+` FROM `+role+`; DROP ROLE `+role)
				}
				permission := `SELECT (` + col + `) ON ` + intents
				_, err := admin.Exec(t.Context(), `GRANT `+permission+` TO `+role)
				requireCheck(t, err)
				t.Cleanup(func() {
					_, err := admin.Exec(context.WithoutCancel(t.Context()), `REVOKE `+permission+` FROM `+role)
					requireCheck(t, err)
				})
				check(t, intents+"."+col)
			})
		}
	}
	requirePreflight(t, p, e)
	tenantExec(t, p, tenant, `DELETE FROM public.agent_session_completion_intents WHERE session_id = $1`, session)
	requirePreflight(t, p, e, "expected>=1 got=0")
}

func completionAddress(t *testing.T, session public.SessionID) string {
	t.Helper()
	id, err := eventbus.SessionCompleted(session)
	requireCheck(t, err)
	return id.String()
}

func requireCanceledWatermarkPage(t *testing.T, primary, events *db.Pool, tenant uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	probe := &appliedPageProbe{cancel: cancel}
	pg := primary.RawPool().Config()
	pg.ConnConfig.Tracer = probe
	p := openPreflightPool(t, pg)
	e := openPreflightPool(t, events.RawPool().Config())
	cfg := bootstrap.DefaultAgentWorkerConfig()
	cfg.AgentEvents.Enabled = true
	var deadline time.Time
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	pool, owner, err := cfg.PreflightEvents(ctx, p, false, logger, func(check context.Context, _ db.PoolConfig) (*db.Pool, error) {
		deadline, _ = check.Deadline()
		return e, nil
	})
	if !errors.Is(err, context.Canceled) || pool != nil || owner || e.Ping(t.Context()) == nil {
		t.Fatalf("incomplete verification must close the event pool and reject startup: %v", err)
	}
	if deadline.IsZero() || !slices.Equal(probe.deadlines, []time.Time{deadline, deadline}) {
		t.Fatalf("expected shared deadline %v, got %v", deadline, probe.deadlines)
	}
	if !strings.Contains(err.Error(), "applied_watermarks") || strings.Contains(err.Error()+logs.String(), tenant.String()) {
		t.Fatalf("unsafe or missing cancellation stage: %v", err)
	}
	for _, stage := range []string{"parked_listeners", "acknowledged_watermarks", "applied_watermarks"} {
		if !strings.Contains(logs.String(), "stage="+stage) {
			t.Fatalf("missing stage %s", stage)
		}
	}
}

func TestAgentEventsPITRWatermarkIntervalPostgres18(t *testing.T) {
	t.Parallel()
	e := preflightEvents(t)
	p, _ := preflightPrimary(t)
	first, last := uuid.NewV7(), uuid.NewV7()
	if first.String() > last.String() {
		first, last = last, first
	}
	// Matching rows for another tenant put the restored session past a full
	// page in both scans. Neither tenant nor session watermarks are fungible.
	sessions := make([]uuid.UUID, 130)
	ids := make([]string, len(sessions))
	for i := range sessions {
		session := public.NewSessionID()
		sessions[i], ids[i] = session.UUID(), completionAddress(t, session)
	}
	tenantExec(t, p, first, `INSERT INTO public.agent_sessions (tenant_id, id, completion_seq)
		SELECT $1, unnest($2::uuid[]), 1`, first, sessions)
	tenantExec(t, e, first, `INSERT INTO public.pending_events (tenant_id, event_id, completion_seq)
		SELECT $1, unnest($2::text[]), 1`, first, ids)
	requireCanceledWatermarkPage(t, p, e, first)
	session, other := public.NewSessionID(), public.NewSessionID()
	address := completionAddress(t, session)
	// A positive projection with no primary session is not a placeholder.
	const insert = `INSERT INTO public.pending_events (tenant_id, event_id, completion_seq) VALUES ($1, $2, $3)`
	tenantExec(t, e, last, insert, last, completionAddress(t, other), 1)
	requirePreflight(t, p, e, other.String(), "ahead of primary")
	tenantExec(t, e, last, `UPDATE public.pending_events SET completion_seq = 0 WHERE event_id = $1`, completionAddress(t, other))
	requirePreflight(t, p, e)
	tenantExec(t, p, last, `INSERT INTO public.agent_sessions (tenant_id, id, completion_seq) VALUES ($1, $2, 2)`, last, session.UUID())
	tenantExec(t, p, last, `INSERT INTO public.agent_session_completion_intents (tenant_id, session_id, seq, operation)
		VALUES ($1, $2, 2, 'reset')`, last, session.UUID())
	requirePreflight(t, p, e, session.String(), "expected>=1 got=0")

	// A pending suffix may already have reached either end of the interval.
	for _, tc := range []struct{ acked, applied, current int }{
		{0, 0, 0},
		{1, 0, 2},
		{1, 1, 3},
		{1, 2, 3},
		{1, 3, 3},
		{3, 3, 3},
		{3, 2, 3},
		{2, 3, 2},
		{0, 3, 0},
	} {
		tenantExec(t, p, last, `UPDATE public.agent_sessions SET completion_seq = $2 WHERE id = $1`, session.UUID(), tc.current)
		tenantExec(t, p, last, `DELETE FROM public.agent_session_completion_intents WHERE session_id = $1`, session.UUID())
		tenantExec(t, p, last, `INSERT INTO public.agent_session_completion_intents (tenant_id, session_id, seq, operation)
			SELECT $1, $2, seq, 'reset' FROM generate_series($3::int, $4::int) AS seq`, last, session.UUID(), tc.acked+1, tc.current)
		tenantExec(t, e, last, insert+` ON CONFLICT (tenant_id, event_id) DO UPDATE SET completion_seq = excluded.completion_seq`,
			last, address, tc.applied)
		switch {
		case tc.applied < tc.acked:
			requirePreflight(t, p, e, session.String(), fmt.Sprintf("expected>=%d got=%d", tc.acked, tc.applied))
		case tc.applied > tc.current:
			requirePreflight(t, p, e, session.String(), fmt.Sprintf("applied_seq=%d primary_completion_seq=%d", tc.applied, tc.current))
		default:
			requirePreflight(t, p, e)
		}
	}
}

func seedAwait(t *testing.T, p *db.Pool, tenant uuid.UUID, session public.SessionID, event string, open bool) time.Time {
	t.Helper()
	deadline := time.Now().UTC().Truncate(time.Microsecond).Add(5 * time.Minute)
	tenantExec(t, p, tenant, `INSERT INTO public.agent_sessions (tenant_id, id, turn_clock, turn_open, next_await_timeout_at)
		VALUES ($1, $2, 1, $3, CASE WHEN $3 THEN NULL ELSE $4::timestamptz END)`, tenant, session.UUID(), open, deadline)
	args, meta := "", ""
	if event != "" {
		args, meta = `"events":["`+event+`"],`, `"event_ids":["`+event+`"],`
	}
	payload := `{"type":"Snapshot.PendingTools","calls":[{"instance_id":"inst-7","call_id":"call","name":"await_event",
		"kind":"await_event","arguments":{` + args + `"message":"wait","timeout":300},"await_meta":{` + meta + `"message":"wait"},
		"timeout_at":"` + deadline.Format(time.RFC3339Nano) + `"}]}`
	tenantExec(t, p, tenant, `INSERT INTO public.agent_session_commits
		(id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload)
		VALUES ($1, $2, $3, 1, 0, 'Snapshot.PendingTools', $4::jsonb)`, uuid.NewV7(), tenant, session.UUID(), payload)
	return deadline
}

func TestCanceledStartupClosesLatePool(t *testing.T) {
	t.Parallel()
	events := preflightEvents(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := bootstrap.DefaultAgentWorkerConfig()
	cfg.AgentEvents.Enabled = true
	pool, owner, err := cfg.PreflightEvents(ctx, nil, false, nil, func(context.Context, db.PoolConfig) (*db.Pool, error) {
		cancel()
		return events, nil
	})
	if pool != nil || owner || !errors.Is(err, context.Canceled) || events.Ping(t.Context()) == nil {
		t.Fatalf("late success after cancellation: %v", err)
	}
}

func TestBlockedDisablePreflightRejectsStartup(t *testing.T) {
	t.Parallel()
	p, _ := preflightPrimary(t)
	// Hold the sole connection. Neither path can certify an empty primary.
	conn, err := p.RawPool().Acquire(t.Context())
	requireCheck(t, err)
	defer conn.Release()
	cfg := bootstrap.DefaultAgentWorkerConfig()
	cfg.AgentWorker.EventPreflightTimeout = 100 * time.Millisecond
	for _, single := range []bool{false, true} {
		pool, owner, checkErr := cfg.PreflightEvents(t.Context(), p, single, nil, nil)
		if !errors.Is(checkErr, context.DeadlineExceeded) || pool != nil || owner {
			t.Fatalf("blocked disable check (single=%t): %v", single, checkErr)
		}
	}
}

func TestDrainObservesEachRemainingCountIndependently(t *testing.T) {
	t.Parallel()
	primary, _ := preflightPrimary(t)
	events := preflightEvents(t)
	for _, tc := range []struct {
		cancel             string
		intents, listeners bool
	}{
		{"CountPendingCompletionIntents", false, true},
		{"CountPendingEventListeners", true, false},
		{"", true, true},
	} {
		p, e := primary.RawPool().Config(), events.RawPool().Config()
		p.ConnConfig.Tracer = cancelDrainCount(tc.cancel)
		e.ConnConfig.Tracer = cancelDrainCount(tc.cancel)
		maintenance := agentsession.NewAgentEventsMaintenance(openPreflightPool(t, p), openPreflightPool(t, e))
		report, err := maintenance.Drain(t.Context())
		if (err != nil) != (tc.cancel != "") || !report.RelayCounted ||
			report.IntentsCounted != tc.intents || report.ListenersCounted != tc.listeners ||
			report.RemainingIntents != 0 || report.RemainingListeners != 0 {
			t.Fatalf("cancel %q: %+v, %v", tc.cancel, report, err)
		}
	}
}

func TestAgentEventsDisableDomainPostgres18(t *testing.T) {
	t.Parallel()
	p, primary := preflightPrimary(t)
	ctx := t.Context()
	requireCheck(t, agentsession.NewAgentEventsMaintenance(p, nil).PreflightDisabled(ctx))
	tenant, session := uuid.NewV7(), public.NewSessionID()
	seedAwait(t, p, tenant, session, "", false)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(p, nil).PreflightDisabled(ctx))
	if agentsession.NewAgentEventsMaintenance(primary.OpenRolePool(t, dbtest.RoleAppTenant, 1), nil).PreflightDisabled(ctx) == nil {
		t.Fatal("tenant visibility cannot prove drain safety")
	}
	tenantExec(t, p, tenant, `UPDATE public.agent_sessions SET completion_seq = 1 WHERE id = $1`, session.UUID())
	tenantExec(t, p, tenant, `INSERT INTO public.agent_session_completion_intents (tenant_id, session_id, seq, operation)
		VALUES ($1, $2, 1, 'reset')`, tenant, session.UUID())
	requireCheck(t, agentsession.NewAgentEventsMaintenance(p, nil).PreflightDisabled(ctx), "unacknowledged completion relay intents")
	tenantExec(t, p, tenant, `DELETE FROM public.agent_session_completion_intents WHERE session_id = $1`, session.UUID())
	requireCheck(t, agentsession.NewAgentEventsMaintenance(p, nil).PreflightDisabled(ctx))

	dynamic := public.NewSessionID()
	deadline := seedAwait(t, p, tenant, dynamic, "terminal:job:exited", true)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(p, nil).PreflightDisabled(ctx), dynamic.String(), "inst-7")
	tenantExec(t, p, tenant, `UPDATE public.agent_sessions SET turn_open = false, next_await_timeout_at = $2 WHERE id = $1`,
		dynamic.UUID(), deadline)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(p, nil).PreflightDisabled(ctx), dynamic.String(), "inst-7")
}

func TestParkedWaitRequiresItsOwnListenerUntilSettlementPostgres18(t *testing.T) {
	t.Parallel()
	e := preflightEvents(t)
	p, _ := preflightPrimary(t)
	tenant, session := uuid.NewV7(), public.NewSessionID()
	event := "ask:" + session.String() + ":1:answered"
	key := session.UUID().String() + ":inst-7"
	seedAwait(t, p, tenant, public.NewSessionID(), "", false)
	requirePreflight(t, p, e)
	deadline := seedAwait(t, p, tenant, session, event, true)
	requirePreflight(t, p, e)
	tenantExec(t, p, tenant, `UPDATE public.agent_sessions SET turn_open = false, commit_seq = 1, next_await_timeout_at = $2 WHERE id = $1`,
		session.UUID(), deadline)
	requirePreflight(t, p, e, "missing an expected listener", event)

	tenantExec(t, e, tenant, `INSERT INTO public.pending_events (tenant_id, event_id, deadline, listeners)
		SELECT $1, $2, $3::timestamptz + interval '1 hour',
		       jsonb_object_agg(k, jsonb_build_object('timeout_at', $3::timestamptz, 'created_at', now()))
		FROM unnest($4::text[]) AS k`, tenant, event, deadline,
		[]string{key, session.UUID().String() + ":other", uuid.NewV7().String() + ":inst-7"})
	requirePreflight(t, p, e)
	remove := func() {
		tenantExec(t, e, tenant, `UPDATE public.pending_events SET listeners = listeners - $2::text WHERE event_id = $1`, event, key)
	}
	remove()
	requirePreflight(t, p, e, "missing an expected listener", session.String(), "instance=inst-7", event)

	// A concurrent settlement can legitimately make the same listener disappear.
	tenantExec(t, e, tenant, `UPDATE public.pending_events SET listeners = listeners ||
		jsonb_build_object($2::text, jsonb_build_object('timeout_at', $3::timestamptz, 'created_at', now()))
		WHERE event_id = $1`, event, key, deadline)
	cfg := e.RawPool().Config()
	cfg.ConnConfig.Tracer = settleBeforeRead{key, func() {
		// User input settles the sole pending instance. Append its result and
		// the residual snapshot atomically with clearing the scheduling index.
		const settle = `WITH settled AS (
			UPDATE public.agent_sessions s
			SET next_await_timeout_at = NULL, turn_clock = 2, commit_seq = s.commit_seq + 1, updated_at = now()
			FROM public.agent_session_commits c
			WHERE s.id = $1 AND s.next_await_timeout_at = $2 AND s.turn_clock = 1
			  AND c.tenant_id = s.tenant_id AND c.agent_session_id = s.id AND c.commit_index = s.commit_seq
			  AND c.commit_type = 'Snapshot.PendingTools' AND c.payload #>> '{calls,0,instance_id}' = 'inst-7'
			RETURNING s.tenant_id, s.id, s.commit_seq, c.payload->'calls' AS pending
		)
		INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload)
		SELECT uuidv7(), tenant_id, id, commit_seq, 0, 'Work.CompletedTool', jsonb_build_object(
			'type', 'Work.CompletedTool', 'call', (pending->0) - ARRAY['kind','await_meta','timeout_at'],
			'result', jsonb_build_object('output', jsonb_build_object('status', 'interrupted', 'reason', 'user_input',
				'timestamp', now(), 'events', pending #> '{0,await_meta,event_ids}', 'message', 'Wait interrupted by new user message.')))
		FROM settled
		UNION ALL
		SELECT uuidv7(), tenant_id, id, commit_seq, 1, 'Snapshot.PendingTools',
			jsonb_build_object('type', 'Snapshot.PendingTools', 'calls', pending - 0)
		FROM settled`
		const settled = `SELECT
			done.payload #>> '{call,instance_id}' = 'inst-7' AND done.payload #>> '{result,output,status}' = 'interrupted'
			AND rest.payload->'calls' = '[]'::jsonb AND s.next_await_timeout_at IS NULL
			FROM public.agent_session_commits done
			JOIN public.agent_session_commits rest USING (tenant_id, agent_session_id, commit_index)
			JOIN public.agent_sessions s ON s.tenant_id = done.tenant_id AND s.id = done.agent_session_id AND s.commit_seq = done.commit_index
			WHERE s.id = $1 AND done.commit_type = 'Work.CompletedTool' AND rest.commit_type = 'Snapshot.PendingTools'`
		requireCheck(t, pgx.BeginFunc(t.Context(), p.RawPool(), func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); err != nil {
				return err
			}
			if _, err := tx.Exec(t.Context(), settle, session.UUID(), deadline); err != nil {
				return err
			}
			requireState(t, tx.Conn(), settled, session.UUID())
			return nil
		}))
		remove()
	}}
	requirePreflight(t, p, openPreflightPool(t, cfg))
	requireCheck(t, agentsession.NewAgentEventsMaintenance(p, nil).PreflightDisabled(t.Context()))
	requireCheck(t, e.VerifySystemReadContract(t.Context(), `SELECT NOT (listeners ? $2) FROM public.pending_events WHERE event_id = $1`, event, key))
}

func TestEventMigrationIsIsolatedIdempotentAndUnboundPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequireAgentEventsPostgres(t)
	ctx := t.Context()
	p, primary := preflightPrimary(t)
	events := ossBootstrapEventsCluster.NewEmptyDatabase(t)
	e := events.OpenRolePool(t, dbtest.RoleWorker, 1)
	requirePreflight(t, p, e, "missing required table public.pending_events")
	cfg := bootstrap.DefaultAgentEventsMigrateConfig()
	cfg.Env = "test"
	cfg.AgentWorkerDB.DSN = config.NewSecret(primary.Worker)
	cfg.AgentEvents.DB.DSN = config.NewSecret(events.Worker)
	cfg.AgentEventsMigrator.DSN = config.NewSecret(events.Migrator)
	mig := db.DefaultMigrateConfig()
	mig.DSN = config.NewSecret(primary.Migrator)
	requireCheck(t, cfg.Validate())
	requireCheck(t, agentsession.PreflightAllInOneAgentEventsMigrationTarget(ctx, mig, cfg.AgentEventsMigrator, cfg.AgentEvents.DB))

	// Change just the database, then just the cluster. Neither is the same target.
	other := ossBootstrapEventsCluster.NewDatabase(t)
	admin := primary.OpenSuperuser(t)
	name := pgx.Identifier{events.Name}.Sanitize()
	_, err := admin.Exec(ctx, `CREATE DATABASE `+name)
	requireCheck(t, err)
	t.Cleanup(func() {
		if _, err := admin.Exec(context.WithoutCancel(ctx), `DROP DATABASE `+name+` WITH (FORCE)`); err != nil {
			t.Errorf("drop same-name database: %v", err)
		}
	})
	for _, dsn := range []string{other.Worker, strings.Replace(primary.Worker, "/"+primary.Name, "/"+events.Name, 1)} {
		bad := cfg
		bad.AgentEvents.DB.DSN = config.NewSecret(dsn)
		requireCheck(t, agentsession.PreflightAllInOneAgentEventsMigrationTarget(ctx, mig, bad.AgentEventsMigrator, bad.AgentEvents.DB),
			"migrator and runtime target mismatch", "do not resolve")
		requireCheck(t, bad.Migrate(ctx), "runtime target mismatch", "do not resolve")
	}
	eventAdmin := events.OpenSuperuser(t)
	requireState(t, eventAdmin, `SELECT to_regclass('public.pending_events') IS NULL AND to_regclass('public.goose_db_version') IS NULL`)

	// Neither an endpoint alias nor a direct migration may contaminate the primary.
	history := func(conn *pgx.Conn) string {
		t.Helper()
		var rows string
		requireCheck(t, conn.QueryRow(ctx, `SELECT jsonb_agg(v ORDER BY id)::text FROM public.goose_db_version v`).Scan(&rows))
		return rows
	}
	before := history(admin)
	alias := mig
	alias.DSN = config.NewSecret(strings.Replace(primary.Migrator, "127.0.0.1", "localhost", 1))
	requireCheck(t, agentsession.PreflightAgentEventsMigrationTarget(ctx, mig, alias), "same PostgreSQL cluster and database")
	requireCheck(t, agentsession.RunAgentEventMigrations(ctx, alias), "public.agent_sessions")
	requireCheck(t, cfg.Migrate(ctx))
	applied := history(eventAdmin)
	requireCheck(t, cfg.Migrate(ctx))
	requirePreflight(t, p, e)
	requirePreflight(t, p, other.OpenRolePool(t, dbtest.RoleWorker, 1))
	another, _ := preflightPrimary(t)
	requirePreflight(t, another, e)

	// A distinct database on the same PostgreSQL instance is allowed for both migration and runtime preflight.
	sameClusterEvents := ossBootstrapCluster.NewEmptyDatabase(t)
	sameClusterCfg := bootstrap.DefaultAgentEventsMigrateConfig()
	sameClusterCfg.Env = "test"
	sameClusterCfg.AgentWorkerDB.DSN = config.NewSecret(primary.Worker)
	sameClusterCfg.AgentEvents.DB.DSN = config.NewSecret(sameClusterEvents.Worker)
	sameClusterCfg.AgentEventsMigrator.DSN = config.NewSecret(sameClusterEvents.Migrator)
	requireCheck(t, sameClusterCfg.Validate())
	requireCheck(t, agentsession.PreflightAllInOneAgentEventsMigrationTarget(ctx, mig, sameClusterCfg.AgentEventsMigrator, sameClusterCfg.AgentEvents.DB))
	requireCheck(t, sameClusterCfg.Migrate(ctx))
	requirePreflight(t, p, sameClusterEvents.OpenRolePool(t, dbtest.RoleWorker, 1))

	if history(admin) != before || history(eventAdmin) != applied {
		t.Fatal("isolation or replay changed migration history")
	}
	requireState(t, admin, `SELECT to_regclass('public.agent_events_binding') IS NULL AND to_regclass('public.pending_events') IS NULL`)
	requireState(t, eventAdmin, `SELECT to_regclass('public.agent_events_meta') IS NULL AND NOT EXISTS (SELECT FROM public.pending_events)`)
}

func TestAgentEventsTenantPreflightAndReversibleGrantsPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequireAgentEventsPostgres(t)
	ctx := t.Context()

	_, primary := preflightPrimary(t)
	primaryAppPool := primary.OpenRolePool(t, dbtest.RoleAppTenant, 2)
	events := ossBootstrapEventsCluster.NewEmptyDatabase(t)

	// 1. Run official RunAgentEventMigrations (Up) and verify role_app_tenant passes PreflightTenantDB.
	migCfg := db.DefaultMigrateConfig()
	migCfg.DSN = config.NewSecret(events.Migrator)
	requireCheck(t, agentsession.RunAgentEventMigrations(ctx, migCfg))

	appEventsPool := events.OpenRolePool(t, dbtest.RoleAppTenant, 2)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, appEventsPool).PreflightTenantDB(ctx))

	// 2. Startup preflight rejects misconfigured role_worker (holds role_system_ro), role_migrator,
	// custom non-role_app_tenant logins, superuser, same-cluster different DB, and primary DB reuse.
	workerEventsPool := events.OpenRolePool(t, dbtest.RoleWorker, 2)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, workerEventsPool).PreflightTenantDB(ctx), "role_system_ro")

	migratorEventsPool := events.OpenRolePool(t, dbtest.RoleMigrator, 2)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, migratorEventsPool).PreflightTenantDB(ctx), `tenant runtime session_user must be "role_app_tenant"`)

	// Reject same physical PostgreSQL cluster even when targeting a different database name.
	sameClusterDB := ossBootstrapCluster.NewEmptyDatabase(t)
	sameClusterMig := db.DefaultMigrateConfig()
	sameClusterMig.DSN = config.NewSecret(sameClusterDB.Migrator)
	requireCheck(t, agentsession.RunAgentEventMigrations(ctx, sameClusterMig))
	sameClusterAppPool := sameClusterDB.OpenRolePool(t, dbtest.RoleAppTenant, 2)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, sameClusterAppPool).PreflightTenantDB(ctx), "same PostgreSQL cluster")

	// Reject a custom non-role_app_tenant login even if it only holds pending_events DML.
	customRole := "role_custom_tenant_" + strings.ReplaceAll(uuid.NewV7().String(), "-", "")[:12]
	eventsSU := events.OpenSuperuser(t)
	installPreflightRole(t, eventsSU,
		fmt.Sprintf(`
			CREATE ROLE %s LOGIN PASSWORD 'custom_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
			GRANT USAGE ON SCHEMA public TO %s;
			GRANT SELECT, INSERT, UPDATE, DELETE ON public.pending_events TO %s;
			GRANT SELECT (id, version_id, is_applied) ON public.goose_db_version TO %s;`,
			customRole, customRole, customRole, customRole),
		fmt.Sprintf(`
			REVOKE ALL ON public.pending_events FROM %s;
			REVOKE ALL ON public.goose_db_version FROM %s;
			REVOKE USAGE ON SCHEMA public FROM %s;
			DROP ROLE IF EXISTS %s;`,
			customRole, customRole, customRole, customRole),
	)
	customPgxCfg, err := pgxpool.ParseConfig(events.App)
	requireCheck(t, err)
	customPgxCfg.ConnConfig.User = customRole
	customPgxCfg.ConnConfig.Password = "custom_dev"
	customPgxCfg.MaxConns = 1
	customPool := openPreflightPool(t, customPgxCfg)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, customPool).PreflightTenantDB(ctx), `tenant runtime session_user must be "role_app_tenant"`)

	// Reject a login role whose session_user differs from current_user (e.g. SET ROLE role_app_tenant
	// at connection startup while session_user is a distinct login role that can RESET ROLE).
	impersonatorRole := "role_impersonator_" + strings.ReplaceAll(uuid.NewV7().String(), "-", "")[:12]
	installPreflightRole(t, eventsSU,
		fmt.Sprintf(`
			CREATE ROLE %s LOGIN PASSWORD 'impersonator_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
			GRANT role_app_tenant TO %s;
			ALTER ROLE %s SET role TO 'role_app_tenant';`,
			impersonatorRole, impersonatorRole, impersonatorRole),
		fmt.Sprintf(`
			REVOKE role_app_tenant FROM %s;
			DROP ROLE IF EXISTS %s;`,
			impersonatorRole, impersonatorRole),
	)
	impPgxCfg, err := pgxpool.ParseConfig(events.App)
	requireCheck(t, err)
	impPgxCfg.ConnConfig.User = impersonatorRole
	impPgxCfg.ConnConfig.Password = "impersonator_dev"
	impPgxCfg.MaxConns = 1
	impPool := openPreflightPool(t, impPgxCfg)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, impPool).PreflightTenantDB(ctx), "session_user must equal current_user")

	suCfg := db.DefaultPoolConfig()
	suCfg.DSN = config.NewSecret(events.Superuser)
	suCfg.MinConns = 0
	suCfg.MaxConns = 2
	suCfg.DisablePoolStats = true
	suPool, err := db.Open(ctx, suCfg)
	requireCheck(t, err)
	t.Cleanup(suPool.Close)
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, suPool).PreflightTenantDB(ctx), db.ErrRLSBypassRole.Error())
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, primaryAppPool).PreflightTenantDB(ctx), "same PostgreSQL cluster")

	// 3. Verify FORCE RLS isolation and 42501 on SET LOCAL ROLE role_system_ro for role_app_tenant.
	tenantA, tenantB := uuid.NewV7(), uuid.NewV7()
	deadline := time.Now().UTC().Add(time.Hour)
	runWithTenant := func(pool *db.Pool, tenant uuid.UUID, fn func(pgx.Tx) error) error {
		tx, beginErr := pool.RawPool().Begin(ctx)
		if beginErr != nil {
			return beginErr
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, setErr := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); setErr != nil {
			return setErr
		}
		if fnErr := fn(tx); fnErr != nil {
			return fnErr
		}
		return tx.Commit(ctx)
	}
	for _, tc := range []struct {
		tenant  uuid.UUID
		eventID string
	}{
		{tenantA, "ask:tenant-a:1"},
		{tenantB, "ask:tenant-b:1"},
	} {
		requireCheck(t, runWithTenant(appEventsPool, tc.tenant, func(tx pgx.Tx) error {
			_, insErr := tx.Exec(ctx, `
INSERT INTO public.pending_events (tenant_id, event_id, deadline)
VALUES ($1, $2, $3)`, tc.tenant, tc.eventID, deadline)
			return insErr
		}))
	}

	// Without app.tenant_id set, role_app_tenant sees 0 rows.
	var noTenantCount int
	requireCheck(t, appEventsPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.pending_events`).Scan(&noTenantCount))
	if noTenantCount != 0 {
		t.Fatalf("role_app_tenant saw %d rows without app.tenant_id, want 0", noTenantCount)
	}
	// Under tenantA, only tenantA's row is visible.
	requireCheck(t, runWithTenant(appEventsPool, tenantA, func(tx pgx.Tx) error {
		var ids []string
		rows, qErr := tx.Query(ctx, `SELECT event_id FROM public.pending_events ORDER BY event_id`)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if sErr := rows.Scan(&id); sErr != nil {
				return sErr
			}
			ids = append(ids, id)
		}
		if len(ids) != 1 || ids[0] != "ask:tenant-a:1" {
			t.Fatalf("tenantA visible event_ids = %v, want [ask:tenant-a:1]", ids)
		}
		return rows.Err()
	}))
	// SET LOCAL ROLE role_system_ro must fail with 42501.
	setRoleErr := runWithTenant(appEventsPool, tenantA, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `SET LOCAL ROLE role_system_ro`)
		return execErr
	})
	dbtest.AssertSQLState(t, setRoleErr, "42501")

	// 4. Reversible migration Up -> Down -> Up for app_tenant grants.
	migPgxCfg, err := pgx.ParseConfig(events.Migrator)
	requireCheck(t, err)
	migSQLDB := stdlib.OpenDB(*migPgxCfg)
	t.Cleanup(func() { _ = migSQLDB.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, migSQLDB, agentevents.FS)
	requireCheck(t, err)

	if _, err = provider.Down(ctx); err != nil {
		t.Fatalf("goose Down(app_tenant grants): %v", err)
	}
	// After Down, role_app_tenant loses pending_events DML (42501) and fails PreflightTenantDB
	// (missing required migration version), while role_worker keeps full worker DML + role_system_ro.
	// Note: public.goose_db_version metadata grants are managed outside SQL migrations by
	// RunAgentEventMigrations (migrationlint forbids referencing goose_db_version in domain SQL).
	var dummy int
	downErr := appEventsPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.pending_events`).Scan(&dummy)
	dbtest.AssertSQLState(t, downErr, "42501")
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, appEventsPool).PreflightTenantDB(ctx), "migrations are incomplete")
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, workerEventsPool).PreflightDB(ctx), "migrations are incomplete")
	requireCheck(t, workerEventsPool.VerifySystemReadRole(ctx, "public.pending_events"))
	requireCheck(t, runWithTenant(workerEventsPool, tenantA, func(tx pgx.Tx) error {
		var n int
		if qErr := tx.QueryRow(ctx, `SELECT count(*) FROM public.pending_events`).Scan(&n); qErr != nil {
			return qErr
		}
		if n != 1 {
			t.Fatalf("worker tenantA row count after Down = %d, want 1", n)
		}
		return nil
	}))

	// Re-apply Up via RunAgentEventMigrations and verify full recovery.
	requireCheck(t, agentsession.RunAgentEventMigrations(ctx, migCfg))
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, appEventsPool).PreflightTenantDB(ctx))
	requireCheck(t, runWithTenant(appEventsPool, tenantA, func(tx pgx.Tx) error {
		var n int
		if qErr := tx.QueryRow(ctx, `SELECT count(*) FROM public.pending_events`).Scan(&n); qErr != nil {
			return qErr
		}
		if n != 1 {
			t.Fatalf("tenantA row count after Up = %d, want 1", n)
		}
		return nil
	}))

	// 5. Legacy 3-role upgrade path: when migration 20270102095500 is already recorded in
	// goose_db_version before role_app_tenant received grants, re-running RunAgentEventMigrations
	// idempotently restores both pending_events DML and goose_db_version metadata grants.
	_, err = eventsSU.Exec(ctx, `
		REVOKE SELECT, INSERT, UPDATE, DELETE ON public.pending_events FROM role_app_tenant;
		REVOKE SELECT ON public.goose_db_version FROM role_app_tenant;`)
	requireCheck(t, err)
	dbtest.AssertSQLState(t, appEventsPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.pending_events`).Scan(&dummy), "42501")
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, appEventsPool).PreflightTenantDB(ctx), "permission denied")
	requireCheck(t, agentsession.RunAgentEventMigrations(ctx, migCfg))
	requireCheck(t, agentsession.NewAgentEventsMaintenance(primaryAppPool, appEventsPool).PreflightTenantDB(ctx))
	requireCheck(t, runWithTenant(appEventsPool, tenantA, func(tx pgx.Tx) error {
		var n int
		if qErr := tx.QueryRow(ctx, `SELECT count(*) FROM public.pending_events`).Scan(&n); qErr != nil {
			return qErr
		}
		if n != 1 {
			t.Fatalf("tenantA row count after legacy 3-role migration repair = %d, want 1", n)
		}
		return nil
	}))
}
