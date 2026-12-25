package integration_test

import (
	"context"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestTerminalMigrationDownAndUpOnPostgres(t *testing.T) {
	dbtest.RequirePostgres(t)
	database := workspaceCluster.NewDatabase(t)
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
	if _, err := provider.DownTo(t.Context(), 0); err != nil {
		t.Fatalf("DownTo(0): %v", err)
	}
	if _, err := provider.Up(t.Context()); err != nil {
		t.Fatalf("Up after down: %v", err)
	}
}

func TestTerminalRollbackCannotDiscardInteractiveMode(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.pty = true
	in := domain.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: domain.NewTerminalID(), Argv: []string{"sh"}, PTY: domain.PTYSize{Rows: 24, Cols: 80}}
	ctx := t.Context()
	if _, err := p.svc.Launch(teamManager(ctx, p.tenantID), in); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(p.db.Migrator)
	if err != nil {
		t.Fatal(err)
	}
	conn := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = conn.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, conn, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatal(err)
	}
	sources := provider.ListSources()
	var before int64
	for i, src := range sources {
		if i > 0 && strings.HasSuffix(src.Path, "_workspace_terminal_pty.sql") {
			before = sources[i-1].Version
			break
		}
	}
	if before == 0 {
		t.Fatal("interactive migration not found")
	}
	if _, err = provider.DownTo(ctx, before); err == nil || !strings.Contains(err.Error(), "chk_ws_terminals_no_interactive") {
		t.Fatalf("rollback must refuse interactive rows: %v", err)
	}
	if got := p.storedTerminal(t, p.tenantID, in.TerminalID); got.PTY != in.PTY {
		t.Fatal("failed rollback discarded the original size")
	}
	p.finish(t, in.TerminalID)
	if _, err = provider.Up(ctx); err != nil {
		t.Fatalf("restore validated schema after cancellation: %v", err)
	}
	requireResult(t, p.storedTerminal(t, p.tenantID, in.TerminalID), domain.ResultKill)
	if _, err = p.db.OpenSuperuser(t).Exec(ctx, `DELETE FROM public.ws_terminals WHERE id=$1`, in.TerminalID.UUID()); err != nil {
		t.Fatal(err)
	}
	if _, err = provider.DownTo(ctx, before); err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceRollbackPreservesBoundInstallation(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	probe := p.db.OpenSuperuser(t)
	readIdentity := func() string {
		t.Helper()
		var identity string
		if err := probe.QueryRow(ctx, `SELECT installation_id::text FROM public.ws_installation`).Scan(&identity); err != nil {
			t.Fatal(err)
		}
		return identity
	}
	before := readIdentity()
	pending := p.start(t)
	if e := p.connections.ReportUnresolved(ctx, connection.ReportUnresolvedInput{TenantID: p.tenantID, CredentialID: p.credentialID, TerminalIDs: []domain.TerminalID{pending}}); e != nil {
		t.Fatal(e)
	}
	cfg, err := pgx.ParseConfig(p.db.Migrator)
	if err != nil {
		t.Fatal(err)
	}
	conn := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = conn.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, conn, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range provider.ListSources() {
		if !strings.HasSuffix(src.Path, "_workspace_event_replies.sql") {
			continue
		}
		if _, e := provider.ApplyVersion(ctx, src.Version, false); e == nil || !strings.Contains(e.Error(), "ws_no_bound_installation") {
			t.Fatal("downgrade did not protect a registered machine", e)
		}
		if readIdentity() != before {
			t.Fatal("installation changed on failed downgrade")
		}
		identity, e := p.connections.Identify(ctx, p.tenantID, p.credentialID)
		if e != nil || identity.InstallationID.String() != before || identity.WorkspaceID != p.ID {
			t.Fatal("machine lost its original binding", e)
		}
		if got := p.storedTerminal(t, p.tenantID, pending); !got.UnresolvedReported || got.Result != nil {
			t.Fatal("rollback lost unresolved process evidence")
		}
		p.finish(t, pending)
		requireResult(t, p.storedTerminal(t, p.tenantID, pending), domain.ResultKill)
		return
	}
	t.Fatal("installation migration not found")
}

func TestWorkspaceDatabaseRejectsPersonalGrants(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant, owner, viewer := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), owner, tenant, public.DefaultOwnerPermissions()...)
	item, err := f.svc.CreateWorkspace(ctx, domain.CreateWorkspaceInput{TenantID: tenant, Name: "personal"})
	if err != nil {
		t.Fatal(err)
	}
	for _, access := range []string{domain.ReadAccess, domain.ExecuteAccess, domain.WriteExecuteAccess, domain.NoAccess} {
		err = f.pools.App.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
			return f.store.SetWorkspaceAccess(c, tx, tenant, domain.AccessInput{WorkspaceID: item.ID, User: viewer, Access: access})
		})
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
	_, err = f.svc.Open(authctxtest.WithCustomer(ctx, viewer, tenant, public.PermRead), item.ID)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	info, err := f.svc.GetWorkspace(ctx, domain.GetWorkspaceInput{TenantID: tenant, WorkspaceID: item.ID})
	if err != nil || info.Owner == nil || *info.Owner != owner {
		t.Fatal("grant attempt changed ownership", info, err)
	}
}
