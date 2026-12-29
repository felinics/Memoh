package integration_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

const (
	mcpTestToken  = "mcp-test-bearer-value"
	mcpTestHeader = "mcp-test-header-value"
)

func TestMCPServerPermissionsAndScopePG18(t *testing.T) {
	ctx := t.Context()
	testDB, pools, _ := openTestEnv(t)
	verifyMCPMigrationRoundTrip(t, testDB)

	cfg := agentsession.DefaultConfig()
	cfg.SecretEncryptionKeyID = "v1"
	cfg.SecretEncryptionKey = config.NewSecret(testSecretKeyV1)
	svc := agentsession.New(cfg, agentsession.Dependencies{Pool: pools.App}).MCP()
	owner := mcp.Actor{TenantID: uuid.NewV7(), UserID: uuid.NewV7()}
	peer := mcp.Actor{TenantID: owner.TenantID, UserID: uuid.NewV7()}
	input := mcp.CreateInput{
		Actor: owner, Name: "docs", OwnerScope: mcp.OwnerScopeTenant, Enabled: new(false),
		StreamableHTTP: &mcp.StreamableHTTPInput{
			URL:         "https://mcp.example.com/docs",
			BearerToken: new(mcpTestToken),
			Headers:     map[string]string{"X-Project": mcpTestHeader},
		},
	}
	_, err := svc.CreateServer(ctx, input)
	requireMCPCode(t, err, mcp.CodeForbidden)
	input.OwnerScope = mcp.OwnerScopeUser
	created, err := svc.CreateServer(ctx, input)
	if err != nil {
		t.Fatalf("create personal server: %v", err)
	}
	srv := created.Server
	if srv.ID.IsZero() || srv.ReadOnly || srv.OwnerScope != mcp.OwnerScopeUser || srv.OwnerUserID == nil || *srv.OwnerUserID != owner.UserID {
		t.Fatal("personal server must be writable by its owner")
	}
	if srv.Enabled || srv.Status != mcp.ServerStatusDisabled || srv.StreamableHTTP == nil ||
		!srv.StreamableHTTP.HasBearerToken || !slices.Equal(srv.StreamableHTTP.HeaderNames, []string{"X-Project"}) {
		t.Fatal("expected a disabled HTTPS server with bearer and custom header metadata")
	}
	target := mcp.Target{ServerID: srv.ID}
	_, err = svc.GetServer(ctx, peer, target)
	requireMCPCode(t, err, mcp.CodeServerNotFound)
	_, err = svc.TransferScope(ctx, owner, target, mcp.OwnerScopeTenant)
	requireMCPCode(t, err, mcp.CodeForbidden)

	admin := owner
	admin.CanWriteTenant = true
	shared, err := svc.TransferScope(ctx, admin, target, mcp.OwnerScopeTenant)
	if err != nil || shared.ID != srv.ID || shared.OwnerScope != mcp.OwnerScopeTenant || shared.OwnerUserID != nil || shared.ReadOnly {
		t.Fatalf("share personal server: expected same ID, no personal owner and admin write access: %v", err)
	}
	list, err := svc.ListServers(ctx, mcp.ListParams{Actor: peer})
	if err != nil || len(list) != 1 || list[0].ID != srv.ID || !list[0].ReadOnly {
		t.Fatalf("peer should see one read-only shared server: %v", err)
	}
	_, err = svc.UpdateServer(ctx, mcp.UpdateInput{Actor: peer, Target: target, Name: new("renamed")})
	requireMCPCode(t, err, mcp.CodeForbidden)
	_, err = svc.DeleteServer(ctx, peer, target)
	requireMCPCode(t, err, mcp.CodeForbidden)
	_, err = svc.TransferScope(ctx, peer, target, mcp.OwnerScopeUser)
	requireMCPCode(t, err, mcp.CodeForbidden)
	foreign := mcp.Actor{TenantID: uuid.NewV7(), UserID: owner.UserID, CanWriteTenant: true}
	_, err = svc.GetServer(ctx, foreign, target)
	requireMCPCode(t, err, mcp.CodeServerNotFound)
	verifyMCPIsolation(t, pools, owner.TenantID, srv.ID)

	// The receiving administrator, not the original creator, owns the private server.
	peer.CanWriteTenant = true
	private, err := svc.TransferScope(ctx, peer, target, mcp.OwnerScopeUser)
	if err != nil || private.ID != srv.ID || private.OwnerScope != mcp.OwnerScopeUser || private.OwnerUserID == nil || *private.OwnerUserID != peer.UserID {
		t.Fatalf("transfer to receiving administrator: %v", err)
	}
	_, err = svc.GetServer(ctx, admin, target)
	requireMCPCode(t, err, mcp.CodeServerNotFound)
	list, err = svc.ListServers(ctx, mcp.ListParams{Actor: admin})
	if err != nil || len(list) != 0 {
		t.Fatalf("former owner should no longer see the private server: count=%d err=%v", len(list), err)
	}
	peer.CanWriteTenant = false
	if _, err := svc.DeleteServer(ctx, peer, target); err != nil {
		t.Fatalf("new owner deleting personal server: %v", err)
	}
}

func requireMCPCode(t *testing.T, err error, want string) {
	t.Helper()
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != want {
		t.Fatalf("got %v, want %s", err, want)
	}
}

func verifyMCPMigrationRoundTrip(t *testing.T, testDB *dbtest.TestDatabase) {
	t.Helper()
	ctx := t.Context()
	cfg, err := pgx.ParseConfig(testDB.Migrator)
	if err != nil {
		t.Fatal(err)
	}
	conn := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = conn.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, conn, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatal(err)
	}
	const version = 20261229160000
	// The template database has already applied the first Up.
	for _, up := range []bool{false, true} {
		if _, err := provider.ApplyVersion(ctx, version, up); err != nil {
			t.Fatalf("MCP migration up=%t: %v", up, err)
		}
		var exists bool
		if err := conn.QueryRowContext(ctx, `SELECT to_regclass('public.agent_mcp_servers') IS NOT NULL`).Scan(&exists); err != nil || exists != up {
			t.Fatalf("MCP migration up=%t: table exists=%t err=%v", up, exists, err)
		}
	}
}

func verifyMCPIsolation(t *testing.T, pools dbtest.RolePools, tenant uuid.UUID, id mcp.ServerID) {
	t.Helper()
	ctx := t.Context()
	var ciphertext, metadata []byte
	err := withRawTenantTx(ctx, pools.App, tenant, func(tx pgx.Tx) error {
		var forced, active bool
		if err := tx.QueryRow(ctx, `SELECT relforcerowsecurity, row_security_active(oid)
			FROM pg_class WHERE oid = 'public.agent_mcp_servers'::regclass`).Scan(&forced, &active); err != nil {
			return err
		}
		if !forced || !active {
			t.Fatalf("MCP RLS forced=%t active=%t", forced, active)
		}
		return tx.QueryRow(ctx, `SELECT secret_ciphertext, to_jsonb(s) - 'secret_ciphertext'
			FROM public.agent_mcp_servers s WHERE id = $1`, id.UUID()).Scan(&ciphertext, &metadata)
	})
	if err != nil {
		t.Fatalf("read stored MCP server: %v", err)
	}
	for _, value := range []string{mcpTestToken, mcpTestHeader} {
		if bytes.Contains(metadata, []byte(value)) || bytes.Contains(ciphertext, []byte(value)) {
			t.Fatal("plaintext credential in stored MCP row")
		}
	}
	keyring, err := crypto.NewKeyringFromSecret("v1", testSecretKeyV1, nil)
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := domain.DecryptMCPSecrets(keyring, tenant, id, ciphertext)
	if err != nil || secrets.BearerToken != mcpTestToken || secrets.Headers["X-Project"] != mcpTestHeader {
		t.Fatalf("stored credentials did not round-trip after scope transfer: %v", err)
	}

	// Omit the tenant predicate so only the database policy can hide this row.
	other := uuid.NewV7()
	var count int
	err = withRawTenantTx(ctx, pools.App, other, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.agent_mcp_servers WHERE id = $1`, id.UUID()).Scan(&count)
	})
	if err != nil || count != 0 {
		t.Fatalf("foreign tenant read: count=%d err=%v", count, err)
	}
	err = withRawTenantTx(ctx, pools.App, tenant, func(tx pgx.Tx) error {
		_, insertErr := tx.Exec(ctx, `INSERT INTO public.agent_mcp_servers
			(id, tenant_id, owner_scope, name, transport, config_json, enabled, status)
			SELECT uuidv7(), $1, owner_scope, name, transport, config_json, enabled, status
			FROM public.agent_mcp_servers WHERE id = $2`, other, id.UUID())
		return insertErr
	})
	if !isPGInsufficientPrivilege(err) {
		t.Fatalf("cross-tenant insert: got %v, want PG 42501", err)
	}
	err = withRawTenantTx(ctx, pools.App, tenant, func(tx pgx.Tx) error {
		_, updateErr := tx.Exec(ctx, `UPDATE public.agent_mcp_servers SET tenant_id = $1 WHERE id = $2`, other, id.UUID())
		return updateErr
	})
	if !isPGInsufficientPrivilege(err) {
		t.Fatalf("cross-tenant update: got %v, want PG 42501", err)
	}

	verifyMCPColumnGrants(t, pools, tenant, id)
}

func verifyMCPColumnGrants(t *testing.T, pools dbtest.RolePools, tenant uuid.UUID, id mcp.ServerID) {
	t.Helper()
	ctx := t.Context()
	checkColumns := func(tx pgx.Tx) error {
		var name string
		if err := tx.QueryRow(ctx, `SELECT name FROM public.agent_mcp_servers WHERE id = $1`, id.UUID()).Scan(&name); err != nil || name != "docs" {
			t.Fatalf("read safe MCP metadata: name=%q err=%v", name, err)
		}
		var leaked []byte
		return tx.QueryRow(ctx, `SELECT secret_ciphertext FROM public.agent_mcp_servers WHERE id = $1`, id.UUID()).Scan(&leaked)
	}
	if err := withRawTenantTx(ctx, pools.Worker, tenant, checkColumns); !isPGInsufficientPrivilege(err) {
		t.Fatalf("role_worker reading ciphertext: got %v, want PG 42501", err)
	}
	if err := withRawSystemReadTx(ctx, pools.Worker, checkColumns); !isPGInsufficientPrivilege(err) {
		t.Fatalf("role_system_ro reading ciphertext: got %v, want PG 42501", err)
	}
	if err := pgx.BeginFunc(ctx, pools.AdminRO.RawPool(), checkColumns); !isPGInsufficientPrivilege(err) {
		t.Fatalf("role_admin_ro reading ciphertext: got %v, want PG 42501", err)
	}
	if _, err := pools.AdminRW.RawPool().Exec(ctx, `SELECT id FROM public.agent_mcp_servers`); !isPGInsufficientPrivilege(err) {
		t.Fatalf("role_admin_rw reading MCP servers: got %v, want PG 42501", err)
	}
}

func TestMCPDirectoryExplainPG18(t *testing.T) {
	ctx := t.Context()
	testDB, pools, st := openTestEnv(t)
	tenant, user := uuid.NewV7(), uuid.NewV7()
	// Seed directly: no discovery is needed for either directory query.
	tag, err := testDB.OpenSuperuser(t).Exec(ctx, `
		INSERT INTO public.agent_mcp_servers
			(id, tenant_id, owner_scope, owner_user_id, name, transport, config_json, enabled, status)
		SELECT uuidv7(), CASE WHEN i % 2 = 0 THEN $1::uuid ELSE $2::uuid END,
			CASE WHEN i % 3 = 0 THEN 'tenant' ELSE 'user' END,
			CASE WHEN i % 3 = 0 THEN NULL WHEN i % 3 = 1 THEN $3::uuid ELSE $4::uuid END,
			'docs-' || i, 'streamable_http', '{"url":"https://mcp.example.com/docs"}',
			i % 5 <> 0, CASE WHEN i % 5 = 0 THEN 'disabled' ELSE 'idle' END
		FROM generate_series(1, 100000) i`, tenant, uuid.NewV7(), user, uuid.NewV7())
	if err != nil || tag.RowsAffected() != 100_000 {
		t.Fatalf("seed MCP directory: rows=%d err=%v", tag.RowsAffected(), err)
	}
	if _, err = testDB.OpenMigrator(t).Exec(ctx, `VACUUM ANALYZE public.agent_mcp_servers`); err != nil {
		t.Fatal(err)
	}

	app, management := tracedPool(t, pools.App)
	svc := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{Pool: app}).MCP()
	rows, err := svc.ListServers(ctx, mcp.ListParams{Actor: mcp.Actor{TenantID: tenant, UserID: user}})
	if err != nil || len(rows) != 200 {
		t.Fatalf("management directory: count=%d err=%v", len(rows), err)
	}
	for _, row := range rows {
		if row.TenantID != tenant || (row.OwnerScope == mcp.OwnerScopeUser && (row.OwnerUserID == nil || *row.OwnerUserID != user)) {
			t.Fatalf("unexpected MCP server in management directory: %s", row.ID)
		}
	}
	explainMCPDirectory(t, pools.App, tenant, "ListVisibleMcpServers", management.query)

	worker, prompt := tracedPool(t, pools.Worker)
	var summaries []mcp.ServerSummary
	err = worker.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
		var readErr error
		summaries, readErr = st.ListMCPPromptIndex(ctx, r, tenant, user)
		return readErr
	})
	if err != nil || len(summaries) != 16 {
		t.Fatalf("worker prompt directory: count=%d err=%v", len(summaries), err)
	}
	explainMCPDirectory(t, pools.Worker, tenant, "ListMcpPromptIndex", prompt.query)
}

func explainMCPDirectory(t *testing.T, pool *db.Pool, tenant uuid.UUID, name string, query pgx.TraceQueryStartData) {
	t.Helper()
	if !strings.HasPrefix(query.SQL, "-- name: "+name+" ") {
		t.Fatalf("did not capture %s", name)
	}
	ctx := t.Context()
	var plan []byte
	err := withRawTenantTx(ctx, pool, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON)\n"+query.SQL, query.Args...).Scan(&plan)
	})
	if err != nil {
		t.Fatalf("EXPLAIN %s: %v", name, err)
	}
	assertExplainPlanTree(t, name, plan, "idx_agent_mcp_servers_directory", 1, 0)
	assertExplainNoSort(t, name, plan)
}
