package integration_test

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// Capture the actual catalog statement for EXPLAIN under the tenant role.
type pageTrace struct {
	seeks int
	last  pgx.TraceQueryStartData
}

func TestWorkspacePagesRecheckMembershipAndBindCursors(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant, user := uuid.NewV7(), uuid.NewV7()
	f.svc.registryService = registry.New(registry.Dependencies{Base: f.svc.registryService.Base, Credentials: f.svc.credentialService, CursorSealer: catalogSealer(t, f)})
	first, second := f.registerWorkspace(t, tenant), f.registerWorkspace(t, tenant)
	f.registerWorkspace(t, uuid.NewV7())
	ctx := authctxtest.WithCustomer(t.Context(), user, tenant, public.PermUse)
	page, err := f.svc.ListWorkspaces(ctx, 1, "")
	if err != nil || len(page.Items) != 1 || page.NextPageToken == "" {
		t.Fatal("missing shared registrations", err)
	}
	for _, other := range []context.Context{tenantMember(t.Context(), tenant), authctxtest.WithCustomer(t.Context(), user, uuid.NewV7(), public.PermUse)} {
		_, err = f.svc.ListWorkspaces(other, 1, page.NextPageToken)
		_ = apperrtest.RequireCode(t, err, pagination.CodeInvalidPageToken)
	}
	f.tenants.removeMember(tenant, user)
	for _, token := range []string{"", page.NextPageToken} {
		denied, e := f.svc.ListWorkspaces(ctx, 1, token)
		_ = apperrtest.RequireCode(t, e, authctx.CodeForbidden)
		if len(denied.Items) != 0 || denied.NextPageToken != "" || denied.PrevPageToken != "" {
			t.Fatal("removed member received a page")
		}
	}
	_, err = f.svc.GetWorkspace(ctx, registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: first.ID})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = f.svc.Open(ctx, first.ID)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = f.svc.RegisterMachine(ctx, registry.RegisterMachineInput{TenantID: tenant, Name: "unexpected"})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = f.svc.IssueCredential(ctx, credential.IssueCredentialInput{TenantID: tenant, WorkspaceID: first.ID})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = f.svc.RevokeCredential(ctx, credential.RevokeCredentialInput{TenantID: tenant, CredentialID: first.credentialID})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	f.tenants.restoreMember(tenant, user)
	next, err := f.svc.ListWorkspaces(ctx, 1, page.NextPageToken)
	if err != nil || len(next.Items) != 1 || next.NextPageToken != "" || next.PrevPageToken == "" || next.Items[0].ID == page.Items[0].ID {
		t.Fatal("rejoining did not restore the next page", err)
	}
	for _, w := range []domain.WorkspaceInfo{page.Items[0], next.Items[0]} {
		if w.TenantID != tenant || (w.ID != first.ID && w.ID != second.ID) {
			t.Fatal("another tenant's workspace appeared on the page")
		}
	}
}

func TestWorkspaceMembersShareUserMachine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant := uuid.NewV7()
	creator, member := tenantMember(t.Context(), tenant), tenantMember(t.Context(), tenant)
	f.svc.registryService = registry.New(registry.Dependencies{Base: f.svc.registryService.Base, Credentials: f.svc.credentialService, CursorSealer: catalogSealer(t, f)})
	machine, err := f.svc.RegisterMachine(creator, registry.RegisterMachineInput{OwnerScope: "tenant", TenantID: tenant, Name: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{creator, member} {
		page, e := f.svc.ListWorkspaces(ctx, 10, "")
		if e != nil || len(page.Items) != 1 {
			t.Fatal("missing registration", e)
		}
		item := page.Items[0]
		detail, e := f.svc.GetWorkspace(ctx, registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: item.ID})
		if e != nil || item != detail || item.ID != machine.ID {
			t.Fatal("inconsistent registration", item, e)
		}
	}
}

func TestWorkspaceAndExecutionPersistenceOnPostgres(t *testing.T) {
	ctx := t.Context()
	dbtest.RequirePostgres(t)
	pools := workspaceCluster.NewDatabase(t).OpenRolePools(t)
	st := store.New()
	tenantID, otherTenant := uuid.NewV7(), uuid.NewV7()
	workspace := domain.Registration{OwnerScope: domain.OwnerScopeTenant, ID: public.NewWorkspaceID(), TenantID: tenantID, Name: "builder", CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	credential := domain.WorkspaceCredential{
		ID: domain.NewCredentialID(), TenantID: tenantID, WorkspaceID: workspace.ID,
		TokenPrefix: "mc_wk_test", Environment: iampub.EnvTest, CreatedBy: uuid.NewV7(), CreatedAt: workspace.CreatedAt,
	}
	executionID := domain.NewExecutionID()
	execution := domain.Execution{
		Initiator: uuid.NewV7(), InitiatorType: string(authctx.PlaneCustomer),
		ID: executionID, TenantID: tenantID, WorkspaceID: workspace.ID, CredentialID: credential.ID,
		BootSequence: 3, CreatedAt: workspace.CreatedAt,
	}

	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		created, err := st.InsertWorkspace(txCtx, tx, workspace)
		if err != nil || created.ID != workspace.ID || created.TenantID != workspace.TenantID || created.Name != workspace.Name || !created.CreatedAt.Equal(workspace.CreatedAt) {
			t.Fatalf("InsertWorkspace = (%+v, %v)", created, err)
		}
		if _, err = st.InsertCredential(txCtx, tx, credential, make([]byte, 32)); err != nil {
			t.Fatalf("InsertCredential: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinTenantTx: %v", err)
	}

	termStore := terminals.New(redistest.Connect(t).NewClient(t))
	if _, err := termStore.Register(ctx, terminals.RegisterRequest{
		Execution: execution, ConnectionEpoch: 1, ExpiresAt: time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatalf("Register terminal: %v", err)
	}
	if _, err := termStore.Claim(ctx, terminals.ClaimRequest{
		TenantID: tenantID, WorkspaceID: workspace.ID, ExecutionID: executionID,
		CredentialID: credential.ID, BootSequence: 3, ConnectionEpoch: 1,
	}); err != nil {
		t.Fatalf("Claim terminal: %v", err)
	}
	code, stdout := int32(0), int64(8)
	result := domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &code, StdoutOffset: &stdout, OutputMayBeIncomplete: true, FinishedAt: workspace.CreatedAt.Add(time.Minute)}
	res, err := termStore.Finish(ctx, terminals.FinishRequest{
		TenantID: tenantID, WorkspaceID: workspace.ID, ExecutionID: executionID,
		CredentialID: credential.ID, BootSequence: 3, EventID: "event", Result: result,
	})
	if err != nil || res.Outcome != terminals.FinishRecorded || res.Record.Result == nil || res.Record.Result.Result != domain.ResultExit {
		t.Fatalf("Finish(first) = (%+v, %v)", res, err)
	}
	dup, err := termStore.Finish(ctx, terminals.FinishRequest{
		TenantID: tenantID, WorkspaceID: workspace.ID, ExecutionID: executionID,
		CredentialID: credential.ID, BootSequence: 3, EventID: "event", Result: result,
	})
	if err != nil || dup.Outcome != terminals.FinishDuplicate || dup.Record.Result == nil || dup.Record.Result.Result != domain.ResultExit || dup.Record.Result.StdoutOffset == nil || *dup.Record.Result.StdoutOffset != 8 {
		t.Fatalf("Finish(duplicate) = (%+v, %v)", dup, err)
	}
	conflict, err := termStore.Finish(ctx, terminals.FinishRequest{
		TenantID: tenantID, WorkspaceID: workspace.ID, ExecutionID: executionID,
		CredentialID: credential.ID, BootSequence: 3, EventID: "event", Result: domain.ExecutionResult{Result: domain.ResultKill},
	})
	if err != nil || conflict.Outcome != terminals.FinishAlreadyFinished || conflict.Record.Result == nil || conflict.Record.Result.Result != domain.ResultExit {
		t.Fatalf("Finish(conflict) = (%+v, %v)", conflict, err)
	}

	if txErr := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		crossTenant := workspace
		crossTenant.ID = public.NewWorkspaceID()
		crossTenant.TenantID = otherTenant
		_, insertErr := st.InsertWorkspace(txCtx, tx, crossTenant)
		if insertErr == nil {
			t.Fatal("cross-tenant Workspace insert succeeded")
		}
		return insertErr
	}); txErr == nil {
		t.Fatal("expected tenant RLS to reject the Workspace insert")
	}

	if readErr := pools.App.WithinTenantRead(ctx, tenantID, func(readCtx context.Context, r db.Reader) error {
		gotWorkspace, getErr := st.GetWorkspace(readCtx, r, tenantID, workspace.ID)
		if getErr != nil || gotWorkspace.ID != workspace.ID || gotWorkspace.TenantID != workspace.TenantID || gotWorkspace.Name != workspace.Name || !gotWorkspace.CreatedAt.Equal(workspace.CreatedAt) {
			t.Fatalf("GetWorkspace = (%+v, %v)", gotWorkspace, getErr)
		}
		return nil
	}); readErr != nil {
		t.Fatalf("WithinTenantRead: %v", readErr)
	}
	gotRec, found, err := termStore.Get(ctx, tenantID, workspace.ID, executionID)
	if err != nil || !found || !gotRec.SameAttempt(execution) || gotRec.Result == nil || gotRec.Result.Result != domain.ResultExit {
		t.Fatalf("Get terminal = (%+v, %t, %v)", gotRec, found, err)
	}
	if _, found, err = termStore.Get(ctx, otherTenant, workspace.ID, executionID); err != nil || found {
		t.Fatalf("cross-tenant terminal read = (found=%t, err=%v)", found, err)
	}
}

func (q *pageTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(query.SQL, "-- name: ListWorkspaces") {
		q.seeks++
		q.last = query
	}
	return ctx
}

func (*pageTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestWorkspacePageSeeksUseOrderedIndexes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant := uuid.NewV7()
	ctx := t.Context()
	admin := f.db.OpenSuperuser(t)
	var inserted int64
	err := pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
		// Flush the seed commit's WAL so VACUUM can mark the pages all-visible
		// even when the test server defaults to asynchronous commits.
		if _, err := tx.Exec(ctx, `SET LOCAL synchronous_commit = on`); err != nil {
			return err
		}
		// Interleave four tenants in UUID order. With just one tenant a primary
		// key scan can satisfy the page without seeking to the tenant's range.
		tag, err := tx.Exec(ctx, `INSERT INTO public.ws_workspaces(id,tenant_id,name,lifecycle,owner_scope,owner_user_id)
  SELECT uuidv7(), (ARRAY[$1::uuid,$2::uuid,$3::uuid,$4::uuid])[1 + n%4],
   (n/4+1)::text, CASE WHEN (n/4+1)%3=0 THEN 'deleted' WHEN (n/4+1)%7=0 THEN 'disabled' ELSE 'registered' END, CASE WHEN (n/4)%2=0 THEN 'tenant' ELSE 'user' END, CASE WHEN (n/4)%2=0 THEN NULL ELSE $5::uuid END
  FROM generate_series(0,399999) n`, tenant, uuid.NewV7(), uuid.NewV7(), uuid.NewV7(), f.memberID)
		inserted = tag.RowsAffected()
		return err
	})
	if err != nil || inserted != 400000 {
		t.Fatal("seed interleaved registrations", inserted, err)
	}
	var count int64
	if err = admin.QueryRow(ctx, `SELECT count(*) FROM public.ws_workspaces WHERE tenant_id=$1`, tenant).Scan(&count); err != nil || count != 100000 {
		t.Fatalf("expected 100,000 registrations for the selected tenant, got %d: %v", count, err)
	}
	if _, err = admin.Exec(ctx, `VACUUM ANALYZE public.ws_workspaces`); err != nil {
		t.Fatal(err)
	}
	var middle uuid.UUID
	if err = admin.QueryRow(ctx, `SELECT id FROM public.ws_workspaces WHERE tenant_id=$1 AND name='50000'`, tenant).Scan(&middle); err != nil {
		t.Fatal(err)
	}
	trace := &pageTrace{}
	cfg := f.pools.App.RawPool().Config()
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	reads := db.NewPool(pool)
	delivery := &executionTrace{}
	deliveryPool := delivery.pool(t, f.pools.App)
	seek := func(cursor *uuid.UUID, backward bool, limit int32) []domain.Registration {
		t.Helper()
		trace.seeks = 0
		var rows []domain.Registration
		seekErr := reads.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
			var e error
			rows, e = f.store.ListWorkspaces(c, tx, tenant, domain.Caller{MemberID: f.memberID}, cursor, backward, limit)
			return e
		})
		if seekErr != nil || len(rows) != int(limit) || trace.seeks != 1 {
			t.Fatal("page failed", len(rows), trace.seeks, seekErr)
		}
		for _, row := range rows {
			if row.TenantID != tenant || row.Lifecycle == domain.Deleted {
				t.Fatal("page included a foreign or deleted registration", row.ID)
			}
		}
		return rows
	}
	ids := make([]uuid.UUID, 20)
	for i, row := range seek(nil, false, 20) {
		ids[i] = row.ID.UUID()
	}
	delivery.reads = 0
	err = deliveryPool.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		page, e := f.store.RecheckWorkspacePage(c, r, tenant, ids)
		if e != nil {
			return e
		}
		for _, id := range ids {
			row := page[public.WorkspaceIDFromUUID(id)]
			if row.ID.UUID() != id || row.Lifecycle == domain.Deleted || row.TenantID != tenant {
				t.Fatal("delivery returned a stale or foreign registration")
			}
		}
		if len(page) != len(ids) {
			t.Fatalf("delivery disagrees with selection: %d of %d registrations", len(page), len(ids))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	plan := delivery.sourcePlan(t, deliveryPool, tenant, "RecheckWorkspacePage")
	indexed := strings.Contains(plan, "idx_ws_workspaces_user_page") || strings.Contains(plan, "idx_ws_workspaces_tenant_page") || strings.Contains(plan, "uq_ws_workspaces_tenant_id") || strings.Contains(plan, "ws_workspaces_pkey")
	if strings.Contains(plan, "Seq Scan") || !indexed {
		t.Fatalf("delivery must use indexed lookups for the selected page:\n%s", plan)
	}
	var cursor *uuid.UUID
	for _, backward := range []bool{false, false, true} {
		rows := seek(cursor, backward, pagination.MaxPageSize+1)
		trace.requireOrderedSeek(ctx, t, f.pools.App.RawPool(), tenant)
		next := rows[len(rows)-2].ID.UUID()
		cursor = &next
	}
	// A one-item page deep in either direction must not walk the prefix.
	for _, backward := range []bool{false, true} {
		rows := seek(&middle, backward, 2)
		prev := middle
		for _, row := range rows {
			id := row.ID.UUID()
			if row.TenantID != tenant || row.Lifecycle == domain.Deleted || id == prev || (id.Compare(prev) > 0) != backward {
				t.Fatal("wrong tenant, lifecycle or seek order", row)
			}
			prev = id
		}
		trace.requireSmallRead(ctx, t, f.pools.App.RawPool(), tenant)
	}
}

func pageExplainTx(ctx context.Context, t *testing.T, pool *pgxpool.Pool, tenant uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	return tx
}

func (q *pageTrace) requireOrderedSeek(ctx context.Context, t *testing.T, pool *pgxpool.Pool, tenant uuid.UUID) {
	t.Helper()
	tx := pageExplainTx(ctx, t, pool, tenant)
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF)\n"+q.last.SQL, q.last.Args...)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(lines, "\n")
	if !strings.Contains(plan, "idx_ws_workspaces_user_page") || !strings.Contains(plan, "idx_ws_workspaces_tenant_page") || strings.Contains(plan, "Seq Scan") || strings.Contains(plan, "Sort  (") {
		t.Fatalf("catalog must seek the tenant index without a full scan or sort:\n%s", plan)
	}
}

// A statement count alone cannot detect a scan from the start of the index.
// Count both cache hits and reads so the bound is independent of warmup.
func (q *pageTrace) requireSmallRead(ctx context.Context, t *testing.T, pool *pgxpool.Pool, tenant uuid.UUID) {
	t.Helper()
	tx := pageExplainTx(ctx, t, pool, tenant)
	defer func() { _ = tx.Rollback(ctx) }()
	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON)\n"+q.last.SQL, q.last.Args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan struct {
			Hits  int64 `json:"Shared Hit Blocks"`
			Reads int64 `json:"Shared Read Blocks"`
		} `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatal("invalid page plan", err)
	}
	blocks := plans[0].Plan.Hits + plans[0].Plan.Reads
	// Fetch one result and one lookahead. Allow 2 MiB of 8 KiB buffer
	// accesses for the ordered seek, including heap reads.
	if blocks <= 0 || blocks > 256 {
		t.Fatalf("single-row page visited %d shared blocks:\n%s", blocks, raw)
	}
	t.Logf("one-row seek at the middle of 100,000 registrations: %d shared blocks", blocks)
}
