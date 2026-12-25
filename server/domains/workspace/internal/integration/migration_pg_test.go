package integration_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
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

	var coreVersion int64
	for _, src := range provider.ListSources() {
		if strings.HasSuffix(src.Path, "_workspace_core.sql") {
			coreVersion = src.Version
			break
		}
	}
	if coreVersion == 0 {
		t.Fatal("workspace core migration not found")
	}
	if _, err := provider.ApplyVersion(t.Context(), coreVersion, false); err != nil {
		t.Fatalf("Down workspace core migration: %v", err)
	}
	var regclass sql.NullString
	if err := sqlDB.QueryRowContext(t.Context(), `SELECT to_regclass('public.ws_workspaces')::text`).Scan(&regclass); err != nil || regclass.Valid {
		t.Fatalf("expected public.ws_workspaces to be dropped after Down, got valid=%t err=%v", regclass.Valid, err)
	}
	if _, err := provider.Up(t.Context()); err != nil {
		t.Fatalf("Up workspace core migration: %v", err)
	}
	var singleton int
	if err := sqlDB.QueryRowContext(t.Context(), `SELECT count(*) FROM public.ws_installation`).Scan(&singleton); err != nil || singleton != 1 {
		t.Fatalf("ws_installation count after re-apply = %d, err=%v", singleton, err)
	}
}

func TestWorkspaceDatabaseRejectsPersonalGrants(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant, owner, viewer := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), owner, tenant, public.DefaultOwnerPermissions()...)
	item, err := f.svc.CreateWorkspace(ctx, registry.CreateWorkspaceInput{TenantID: tenant, Name: "personal"})
	if err != nil {
		t.Fatal(err)
	}
	for _, access := range []string{domain.ReadAccess, domain.ExecuteAccess, domain.WriteExecuteAccess, domain.NoAccess} {
		err = f.pools.App.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
			return f.store.SetWorkspaceAccess(c, tx, tenant, store.SetWorkspaceAccessInput{WorkspaceID: item.ID, User: viewer, Access: access})
		})
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
	_, err = f.svc.Open(authctxtest.WithCustomer(ctx, viewer, tenant, public.PermRead), item.ID)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	info, err := f.svc.GetWorkspace(ctx, registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: item.ID})
	if err != nil || info.Owner == nil || *info.Owner != owner {
		t.Fatal("grant attempt changed ownership", info, err)
	}
}
