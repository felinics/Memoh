package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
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
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// Capture the actual catalog statement for EXPLAIN under the tenant role.
type pageTrace struct {
	seeks int
	last  pgx.TraceQueryStartData
}

// Leave commits between reading the member role and looking up its limits.
type departingAdmin struct {
	*fakeTenants
	leave func() error
}

func (m *departingAdmin) MemberAccessTx(ctx context.Context, r db.Reader, actor iampub.TenantActor) (iampub.MemberAccess, error) {
	if m.leave == nil {
		return iampub.MemberAccess{}, nil
	}
	role, err := m.fakeTenants.MemberAccessTx(ctx, r, actor)
	if err != nil {
		return role, err
	}
	role.Owner = false
	leave := m.leave
	m.leave = nil
	return role, leave()
}

func TestWorkspaceRemovalCannotTurnAnAdminDenialIntoAccess(t *testing.T) {
	for _, operation := range []string{"list", "detail", "open"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tenant, user := uuid.NewV7(), uuid.NewV7()
			sealer, err := pagination.NewSealer(f.keyring)
			if err != nil {
				t.Fatal(err)
			}
			f.svc.registryService = registry.New(registry.Dependencies{Base: f.svc.registryService.Base, Credentials: f.svc.credentialService, CursorSealer: sealer})
			item := f.registerWorkspace(t, tenant)
			if err = f.svc.SetWorkspaceAccess(teamManager(t.Context(), tenant), registry.AccessInput{WorkspaceID: item.ID, User: user, Access: domain.NoAccess}); err != nil {
				t.Fatal(err)
			}
			ctx := authctxtest.WithCustomer(t.Context(), user, tenant, public.DefaultOwnerPermissions()...)
			member := &departingAdmin{fakeTenants: f.tenants, leave: func() error {
				return f.pools.App.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
					return f.svc.RemoveMemberTx(c, tx, iampub.TenantIDFromUUID(tenant), iampub.UserIDFromUUID(user))
				})
			}}
			f.svc.registryService.Members = member
			switch operation {
			case "detail":
				_, err = f.svc.GetWorkspace(ctx, registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: item.ID})
				_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
			case "open":
				_, err = f.svc.Open(ctx, item.ID)
				_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
			case "list":
				page, e := f.svc.ListWorkspaces(ctx, 1, "")
				if e != nil || len(page.Items) != 0 {
					t.Fatal("removal exposed a hidden workspace", e)
				}
			}
			if member.leave != nil {
				t.Fatal("membership was not checked")
			}
			_, err = f.svc.Open(ctx, item.ID)
			_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
		})
	}
}

func TestWorkspacePagesRecheckRoleWithoutDroppingIndividualGrants(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	sealer, err := pagination.NewSealer(f.keyring)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.registryService = registry.New(registry.Dependencies{Base: f.svc.registryService.Base, Credentials: f.svc.credentialService, CursorSealer: sealer})
	kept := f.registerWorkspace(t, tenant)
	hidden := f.registerWorkspace(t, tenant)
	ctx := authctxtest.WithCustomer(t.Context(), actor, tenant, public.DefaultOwnerPermissions()...)
	if err = f.svc.SetWorkspaceAccess(teamManager(t.Context(), tenant), registry.AccessInput{WorkspaceID: kept.ID, User: actor, Access: domain.ReadAccess}); err != nil {
		t.Fatal(err)
	}
	page, err := f.svc.ListWorkspaces(ctx, 1, "")
	if err != nil || len(page.Items) != 1 || page.NextPageToken == "" {
		t.Fatal("team scope did not include both workspaces", err)
	}
	f.tenants.demoted = actor
	_, err = f.svc.CreateWorkspace(ctx, registry.CreateWorkspaceInput{TenantID: tenant, Name: "unexpected", Ownership: domain.Team})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = f.svc.IssueCredential(ctx, credential.IssueCredentialInput{TenantID: tenant, WorkspaceID: kept.ID})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = f.svc.RevokeCredential(ctx, credential.RevokeCredentialInput{TenantID: tenant, CredentialID: kept.credentialID})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	visible, err := f.svc.ListWorkspaces(ctx, 1, "")
	if err != nil || len(visible.Items) != 1 || visible.Items[0].ID != kept.ID || visible.NextPageToken != "" {
		t.Fatal("demotion did not preserve the correct grant", err)
	}
	_, err = f.svc.ListWorkspaces(ctx, 1, page.NextPageToken)
	_ = apperrtest.RequireCode(t, err, pagination.CodeInvalidPageToken)
	if err = f.svc.SetWorkspaceAccess(ctx, registry.AccessInput{WorkspaceID: hidden.ID, User: uuid.NewV7(), Access: domain.WriteAccess}); err == nil {
		t.Fatal("stale team scope allowed a grant")
	}
}

func TestWorkspaceProviderAndOwnershipAreIndependent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant, owner, viewer := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	manager := authctxtest.WithCustomer(t.Context(), owner, tenant, public.DefaultOwnerPermissions()...)
	member := authctxtest.WithCustomer(t.Context(), viewer, tenant, public.PermRead, public.PermWrite)
	sealer, err := pagination.NewSealer(f.keyring)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.registryService = registry.New(registry.Dependencies{Base: f.svc.registryService.Base, Credentials: f.svc.credentialService, CursorSealer: sealer})
	expected := map[public.WorkspaceID]domain.Registration{}
	for _, provider := range []domain.Provider{domain.UserMachine, domain.Managed} {
		for _, individual := range []*uuid.UUID{nil, &owner} {
			record, e := domain.NewRegistration(tenant, "project", time.Now())
			if e != nil {
				t.Fatal(e)
			}
			record.Provider, record.Owner = provider, individual
			if e = f.pools.App.WithinTenantTx(manager, tenant, nil, func(ctx context.Context, tx db.Tx) error {
				_, insertErr := f.store.InsertWorkspace(ctx, tx, record)
				return insertErr
			}); e != nil {
				t.Fatal(e)
			}
			expected[record.ID] = record
			get := registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: record.ID}
			_, e = f.svc.GetWorkspace(member, get)
			_ = apperrtest.RequireCode(t, e, public.CodeNotFound)
			reader := member
			e = f.svc.SetWorkspaceAccess(manager, registry.AccessInput{WorkspaceID: record.ID, User: viewer, Access: domain.WriteAccess})
			if individual != nil {
				_ = apperrtest.RequireCode(t, e, authctx.CodeForbidden)
				_, e = f.svc.Open(member, record.ID)
				_ = apperrtest.RequireCode(t, e, public.CodeNotFound)
				reader = manager
			} else if e != nil {
				t.Fatal(e)
			}
			info, e := f.svc.GetWorkspace(reader, get)
			if e != nil || info.Provider != provider || info.Ownership() != record.Ownership() {
				t.Fatal("wrong backend or ownership", info, e)
			}
			if provider == domain.Managed {
				if info.Environment.Availability != public.UnknownAvailability {
					t.Fatal("observed an unrelated machine")
				}
				_, e = f.svc.IssueCredential(manager, credential.IssueCredentialInput{TenantID: tenant, WorkspaceID: record.ID})
				_ = apperrtest.RequireCode(t, e, public.CodeProtocolUnsupported)
				if _, e = f.svc.Open(reader, record.ID); !errors.Is(e, public.ErrUnsupported) {
					t.Fatal("managed registration used the machine provider", e)
				}
			}
		}
	}
	granted, err := f.svc.ListWorkspaces(member, 10, "")
	if err != nil || len(granted.Items) != 2 || granted.Items[0].Provider == granted.Items[1].Provider {
		t.Fatal("expected one team registration per provider", granted, err)
	}
	for _, got := range granted.Items {
		if got.Owner != nil || expected[got.ID].Provider != got.Provider {
			t.Fatal("personal registration visible through a grant", got)
		}
	}
	page, err := f.svc.ListWorkspaces(manager, 10, "")
	if err != nil || len(page.Items) != len(expected) {
		t.Fatal("unexpected mixed provider list", err)
	}
	for _, item := range page.Items {
		if record, ok := expected[item.ID]; !ok || record.Provider != item.Provider || record.Ownership() != item.Ownership() {
			t.Fatal("inconsistent registration", item)
		}
		delete(expected, item.ID)
	}
}

func TestWorkspaceAndTerminalPersistenceOnPostgres(t *testing.T) {
	ctx := t.Context()
	dbtest.RequirePostgres(t)
	pools := workspaceCluster.NewDatabase(t).OpenRolePools(t)
	st := store.New()
	tenantID, otherTenant := uuid.NewV7(), uuid.NewV7()
	workspace := domain.Registration{Provider: domain.UserMachine, ID: public.NewWorkspaceID(), TenantID: tenantID, Name: "builder", CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	terminalID := domain.NewTerminalID()
	terminal := domain.Terminal{CredentialID: domain.NewCredentialID(), ID: terminalID, TenantID: tenantID, WorkspaceID: workspace.ID, Ref: "opaque", BootSequence: 3, SpawnMayHaveBeenSent: true, CreatedAt: workspace.CreatedAt}

	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		created, err := st.InsertWorkspace(txCtx, tx, workspace)
		if err != nil || created.ID != workspace.ID || created.TenantID != workspace.TenantID || created.Name != workspace.Name || !created.CreatedAt.Equal(workspace.CreatedAt) {
			t.Fatalf("InsertWorkspace = (%+v, %v)", created, err)
		}
		inserted, err := st.InsertTerminal(txCtx, tx, terminal)
		if err != nil || inserted.ID != terminalID {
			t.Fatalf("InsertTerminal = (%+v, %v)", inserted, err)
		}
		code, stdout, stderr := int32(0), int64(8), int64(2)
		result := domain.TerminalResult{Result: domain.ResultExit, ExitCode: &code, StdoutOffset: &stdout, StderrOffset: &stderr, OutputMayBeIncomplete: true, FinishedAt: workspace.CreatedAt.Add(time.Minute)}
		final, changedResult, err := st.FinalizeTerminal(txCtx, tx, tenantID, workspace.ID, terminalID, "event", result)
		if err != nil || !changedResult || final.Result == nil || final.Result.Result != domain.ResultExit {
			t.Fatalf("FinalizeTerminal(first) = (%+v, %v, %v)", final, changedResult, err)
		}
		duplicateResult, changedResult, err := st.FinalizeTerminal(txCtx, tx, tenantID, workspace.ID, terminalID, "event", domain.TerminalResult{Result: domain.ResultKill})
		if err != nil || changedResult || duplicateResult.Result == nil || duplicateResult.Result.Result != domain.ResultExit || duplicateResult.Result.StdoutOffset == nil || *duplicateResult.Result.StdoutOffset != 8 {
			t.Fatalf("FinalizeTerminal(duplicate) = (%+v, %v, %v)", duplicateResult, changedResult, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinTenantTx: %v", err)
	}

	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		failed := terminal
		failed.ID = domain.NewTerminalID()
		failed.Result = nil
		if _, err := st.InsertTerminal(txCtx, tx, failed); err != nil {
			return err
		}
		_, _, err := st.FinalizeTerminal(txCtx, tx, tenantID, workspace.ID, failed.ID, "event", domain.TerminalResult{Result: domain.ResultStartFailed, FinishedAt: workspace.CreatedAt.Add(time.Minute)})
		if err == nil {
			t.Fatal("start_failed without a reason was accepted")
		}
		return err
	}); err == nil {
		t.Fatal("expected start_failed reason constraint to roll back its transaction")
	}

	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		crossTenant := workspace
		crossTenant.ID = public.NewWorkspaceID()
		crossTenant.TenantID = otherTenant
		_, err := st.InsertWorkspace(txCtx, tx, crossTenant)
		if err == nil {
			t.Fatal("cross-tenant Workspace insert succeeded")
		}
		return err
	}); err == nil {
		t.Fatal("expected tenant RLS to reject the Workspace insert")
	}

	if err := pools.App.WithinTenantRead(ctx, tenantID, func(readCtx context.Context, r db.Reader) error {
		gotWorkspace, err := st.GetWorkspace(readCtx, r, tenantID, workspace.ID)
		if err != nil || gotWorkspace.ID != workspace.ID || gotWorkspace.TenantID != workspace.TenantID || gotWorkspace.Name != workspace.Name || !gotWorkspace.CreatedAt.Equal(workspace.CreatedAt) {
			t.Fatalf("GetWorkspace = (%+v, %v)", gotWorkspace, err)
		}
		gotTerminal, err := st.GetTerminal(readCtx, r, tenantID, terminalID)
		if err != nil || gotTerminal.Result == nil || gotTerminal.Result.Result != domain.ResultExit {
			t.Fatalf("GetTerminal = (%+v, %v)", gotTerminal, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinTenantRead: %v", err)
	}

	if err := pools.App.WithinTenantRead(ctx, otherTenant, func(readCtx context.Context, r db.Reader) error {
		_, err := st.GetTerminal(readCtx, r, otherTenant, terminalID)
		if err == nil {
			t.Fatal("cross-tenant terminal read succeeded")
		}
		return nil
	}); err != nil {
		t.Fatalf("cross-tenant read: %v", err)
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
	tenant, dense, sparse := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := t.Context()
	admin := f.db.OpenSuperuser(t)
	_, err := admin.Exec(ctx, `WITH created AS (
 INSERT INTO public.ws_workspaces(id,tenant_id,name,owner_user_id)
 SELECT uuidv7(),$1,i::text,CASE WHEN i%3=0 THEN uuidv7() END
 FROM generate_series(1,100000) i RETURNING id,tenant_id,owner_user_id,name)
 INSERT INTO public.ws_workspace_grants(tenant_id,user_id,workspace_id,can_write,denied,restrict_team)
 SELECT tenant_id,$2::uuid,id,false,name::int%5=0,true FROM created WHERE owner_user_id IS NULL
 UNION ALL SELECT tenant_id,$3::uuid,id,false,false,false FROM created WHERE owner_user_id IS NULL AND name::int%50=0`, tenant, dense, sparse)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = admin.Exec(ctx, `VACUUM ANALYZE public.ws_workspaces, public.ws_workspace_grants`); err != nil {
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
	for _, v := range []domain.Visibility{{Viewer: &dense, Team: true, TeamSubject: &dense}, {Viewer: &dense}, {Viewer: &sparse}} {
		seek := func(cursor *uuid.UUID, backward bool, limit int32) []domain.Registration {
			t.Helper()
			trace.seeks = 0
			var rows []domain.Registration
			err := reads.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
				var e error
				rows, e = f.store.ListWorkspaces(c, tx, tenant, v, cursor, backward, limit)
				return e
			})
			if err != nil || len(rows) != int(limit) || trace.seeks != 1 {
				t.Fatal("page failed", len(rows), trace.seeks, err)
			}
			return rows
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
				if row.Owner != nil || id == prev || (id.Compare(prev) > 0) != backward {
					t.Fatal("wrong ownership or seek order", row)
				}
				prev = id
			}
			trace.requireSmallRead(ctx, t, f.pools.App.RawPool(), tenant)
		}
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
	if !strings.Contains(plan, "idx_ws_personal_owner") || !strings.Contains(plan, "idx_ws_team_page") || strings.Contains(plan, "Seq Scan") || strings.Contains(plan, "Sort  (") {
		t.Fatalf("catalog must seek both ordered scopes without a full scan or sort:\n%s", plan)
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
	// accesses for both ordered seeks, including heap and grant checks.
	if blocks <= 0 || blocks > 256 {
		t.Fatalf("single-row page visited %d shared blocks:\n%s", blocks, raw)
	}
	t.Logf("one-row seek at the middle of 100,000 registrations: %d shared blocks", blocks)
}
