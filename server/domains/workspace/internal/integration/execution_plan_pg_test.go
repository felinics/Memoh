package integration_test

import (
	"context"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type sourceTrace struct {
	query pgx.TraceQueryStartData
	reads int
}

type executionTrace struct{ sourceTrace }

func (q *sourceTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	q.capture(query.SQL, query.Args)
	return ctx
}

func (*sourceTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (*sourceTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (q *sourceTrace) TraceBatchQuery(_ context.Context, _ *pgx.Conn, query pgx.TraceBatchQueryData) {
	q.capture(query.SQL, query.Args)
}

func (*sourceTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (q *sourceTrace) capture(sql string, args []any) {
	if strings.HasPrefix(sql, "-- name: ") {
		q.query = pgx.TraceQueryStartData{SQL: sql, Args: args}
		q.reads++
	}
}

func (q *sourceTrace) sourcePlan(t *testing.T, role *db.Pool, tenant uuid.UUID, name string) string {
	t.Helper()
	if q.reads != 1 || !strings.HasPrefix(q.query.SQL, "-- name: "+name+" ") {
		header, _, _ := strings.Cut(q.query.SQL, "\n")
		t.Fatalf("expected one %s query, observed %d reads, last query: %q", name, q.reads, header)
	}
	ctx := t.Context()
	tx := executionRoleTx(ctx, t, role, tenant)
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF)\n"+q.query.SQL, q.query.Args...)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func executionRoleTx(ctx context.Context, t *testing.T, pool *db.Pool, tenant uuid.UUID) pgx.Tx {
	t.Helper()
	return pageExplainTx(ctx, t, pool.RawPool(), tenant)
}

func (tr *executionTrace) pool(t *testing.T, role *db.Pool) *db.Pool {
	t.Helper()
	cfg := role.RawPool().Config()
	cfg.ConnConfig.Tracer = tr
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return db.NewPool(pool)
}

func TestActiveSourcesPageUsesTenantIndexes(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	other := p.createWorkspace(t, p.tenantID)
	otherBoot, otherEpoch := p.daemon.bootSequence, p.daemon.epoch
	p.connect(t)
	pBoot, pEpoch := p.daemon.bootSequence, p.daemon.epoch
	ctx, tenant := t.Context(), p.tenantID
	admin := p.db.OpenSuperuser(t)
	_, err := admin.Exec(ctx, `WITH registrations AS (
		INSERT INTO public.ws_workspaces (id, tenant_id, name,owner_scope)
		SELECT uuidv7(), $1, i::text,'tenant'
		FROM generate_series(1, 100000) i RETURNING id, tenant_id
	),
	creds AS (
		INSERT INTO public.ws_workspace_credentials
			(id, tenant_id, workspace_id, token_prefix, token_sha256, environment, created_by_actor_id)
		SELECT uuidv7(), tenant_id, id, 'test', sha256(uuid_send(id)), 'test', uuidv7()
		FROM registrations
	),
	instances AS (
		INSERT INTO public.ws_daemon_instances (tenant_id, workspace_id, instance_id, boot_sequence)
		SELECT tenant_id, id, 'inst', 1 FROM registrations
	)
	INSERT INTO public.ws_workspace_runtime (tenant_id, workspace_id, current_instance_id, epoch_counter, connection_generation)
	SELECT tenant_id, id, 'inst', 1, 1 FROM registrations`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = admin.Exec(ctx, `VACUUM ANALYZE public.ws_workspaces, public.ws_workspace_credentials, public.ws_workspace_runtime, public.ws_daemon_instances`); err != nil {
		t.Fatal(err)
	}
	trace := &executionTrace{}
	reads := trace.pool(t, p.pools.App)
	err = reads.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		routes, e := p.store.ActiveRoutes(c, r, tenant, []uuid.UUID{other.ID.UUID(), p.ID.UUID()})
		wantP := store.RouteSource{CredentialID: p.credentialID, StartSequence: pBoot, Epoch: pEpoch}
		wantOther := store.RouteSource{CredentialID: other.credentialID, StartSequence: otherBoot, Epoch: otherEpoch}
		if e != nil || len(routes) != 2 || routes[p.ID] != wantP || routes[other.ID] != wantOther {
			t.Fatalf("expected user machine page (%+v, %+v), got %+v: %v", wantP, wantOther, routes, e)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	plan := trace.sourcePlan(t, reads, tenant, "ListActiveSources")
	workspaceIndexed := strings.Contains(plan, "idx_ws_workspaces_tenant_page") || strings.Contains(plan, "ws_workspaces_pkey") || strings.Contains(plan, "uq_ws_workspaces_tenant_id")
	instanceIndexed := strings.Contains(plan, "pk_ws_daemon_instances") || strings.Contains(plan, "uq_ws_daemon_instances_boot")
	if !workspaceIndexed || !instanceIndexed {
		t.Fatalf("expected indexed workspace and daemon instance lookups in source plan:\n%s", plan)
	}
	for _, want := range []string{"uq_ws_workspace_credentials_active", "pk_ws_workspace_runtime"} {
		if !strings.Contains(plan, want) {
			t.Fatalf("expected %s in user machine source plan:\n%s", want, plan)
		}
	}
	if strings.Contains(plan, "Seq Scan") {
		t.Fatalf("unexpected sequential scan in source plan:\n%s", plan)
	}
}
