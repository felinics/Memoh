package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

var wsStoreCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	TemplateKey: dbtest.MigrationFingerprint("oss_full", jobs.MigrateOptionsFingerprint(app.RiverMigrateOptions()), migrations.FS),
	Migrate:     migrateWorkspaceStoreSchema,
})

func TestMain(m *testing.M) {
	os.Exit(wsStoreCluster.RunMain(m))
}

func migrateWorkspaceStoreSchema(ctx context.Context, cfg db.MigrateConfig) error {
	if err := db.MigrateUp(ctx, cfg, migrations.FS); err != nil {
		return err
	}
	return jobs.MigrateWithConfig(ctx, cfg, app.RiverMigrateOptions())
}

func TestWorkspaceCoreMigrationUpDownUpAndRoleGrantsAndRLS(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	testDB := wsStoreCluster.NewDatabase(t)

	// 1. Verify Up -> Down -> Up on 20261225204635_workspace_core.sql as role_migrator.
	migConnCfg, err := pgx.ParseConfig(testDB.Migrator)
	mustSucceed(t, err)
	sqlDB := stdlib.OpenDB(*migConnCfg)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	provider, err := goose.NewProvider(
		goose.DialectPostgres,
		sqlDB,
		migrations.FS,
		goose.WithAllowOutofOrder(true),
	)
	mustSucceed(t, err)

	wsTables := []string{
		"ws_workspaces",
		"ws_workspace_runtime",
		"ws_daemon_instances",
		"ws_workspace_credentials",
		"ws_workspace_grants",
		"ws_terminals",
		"ws_installation",
	}
	assertWorkspaceTablesState(ctx, t, sqlDB, wsTables, true)

	const wsCoreVersion = 20261225204635
	downRes, err := provider.ApplyVersion(ctx, wsCoreVersion, false)
	mustSucceed(t, err)
	if downRes == nil || downRes.Source == nil || downRes.Source.Version != wsCoreVersion {
		t.Fatalf("expected Down to revert version %d, got %+v", int64(wsCoreVersion), downRes)
	}
	assertWorkspaceTablesState(ctx, t, sqlDB, wsTables, false)

	upRes, err := provider.Up(ctx)
	mustSucceed(t, err)
	if len(upRes) != 1 || upRes[0].Source == nil || upRes[0].Source.Version != wsCoreVersion {
		t.Fatalf("expected Up to re-apply version %d, got %+v", int64(wsCoreVersion), upRes)
	}
	assertWorkspaceTablesState(ctx, t, sqlDB, wsTables, true)

	// 2. Verify real PG18 role grants, RLS tenant isolation, secret exclusion, and retention guardrails.
	pools := testDB.OpenRolePools(t)
	var isTenantRole bool
	mustSucceed(t, raw.UnwrapGlobalReader(pools.App).QueryRow(ctx,
		`SELECT NOT rolsuper AND NOT rolbypassrls AND rolname = 'role_app_tenant' FROM pg_roles WHERE rolname = current_user`,
	).Scan(&isTenantRole))
	if !isTenantRole {
		t.Fatal("store test requires real zero-BYPASSRLS role_app_tenant")
	}

	s := New()
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantA, tenantB := uuid.NewV7(), uuid.NewV7()
	ownerA, memberA, memberB := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()

	wsA := public.NewWorkspaceID()
	wsAPersonal := public.NewWorkspaceID()
	wsADisabled := public.NewWorkspaceID()
	wsAManaged := public.NewWorkspaceID()
	wsB := public.NewWorkspaceID()

	credA := domain.NewCredentialID()
	credB := domain.NewCredentialID()
	digestA := sha256.Sum256([]byte("ws-token-tenant-a"))
	digestB := sha256.Sum256([]byte("ws-token-tenant-b"))

	termUnfinished := domain.NewTerminalID()
	termRecent := domain.NewTerminalID()
	termExpired := domain.NewTerminalID()
	termB := domain.NewTerminalID()

	// Seed Tenant A rows across all 6 tenant-scoped tables.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		for _, reg := range []domain.Registration{
			{ID: wsA, TenantID: tenantA, Name: "Team A", CreatedAt: now, Provider: domain.UserMachine},
			{ID: wsAPersonal, TenantID: tenantA, Name: "Personal A", CreatedAt: now, Owner: &ownerA, Provider: domain.UserMachine},
			{ID: wsADisabled, TenantID: tenantA, Name: "Disabled A", CreatedAt: now, Provider: domain.UserMachine},
			{ID: wsAManaged, TenantID: tenantA, Name: "Managed A", CreatedAt: now, Provider: domain.Managed},
		} {
			if _, insertErr := s.InsertWorkspace(txCtx, tx, reg); insertErr != nil {
				return insertErr
			}
		}
		lockedDisabled, lockErr := s.LockRegistration(txCtx, tx, tenantA, wsADisabled)
		if lockErr != nil {
			return lockErr
		}
		lockedDisabled.Lifecycle = domain.Disabled
		if _, updErr := s.UpdateRegistration(txCtx, tx, lockedDisabled); updErr != nil {
			return updErr
		}

		assignment, allocErr := s.AllocateDaemon(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantA, WorkspaceID: wsA, InstanceID: "inst-a-1", Now: now,
		})
		if allocErr != nil {
			return allocErr
		}
		if _, credErr := s.InsertCredential(txCtx, tx, domain.WorkspaceCredential{
			ID: credA, TenantID: tenantA, WorkspaceID: wsA,
			TokenPrefix: "mws_live_aaaa", Environment: "live", CreatedBy: ownerA, CreatedAt: now,
		}, digestA[:]); credErr != nil {
			return credErr
		}
		if grantErr := s.SetWorkspaceAccess(txCtx, tx, tenantA, SetWorkspaceAccessInput{
			WorkspaceID: wsA, User: memberA, Access: domain.WriteExecuteAccess,
		}); grantErr != nil {
			return grantErr
		}
		for _, term := range []struct {
			id  domain.TerminalID
			ref public.ProcessRef
		}{
			{termUnfinished, "proc-unfinished"},
			{termRecent, "proc-recent"},
			{termExpired, "proc-expired"},
		} {
			if _, insErr := s.InsertTerminal(txCtx, tx, domain.Terminal{
				ID: term.id, TenantID: tenantA, WorkspaceID: wsA, CredentialID: credA,
				Ref: term.ref, BootSequence: assignment.StartSequence, CreatedAt: now.Add(-900 * time.Hour),
			}); insErr != nil {
				return insErr
			}
		}
		exitZero := int32(0)
		if _, _, finErr := s.FinalizeTerminal(txCtx, tx, tenantA, wsA, termRecent, "evt-recent", domain.TerminalResult{
			Result: domain.ResultExit, ExitCode: &exitZero, FinishedAt: now.Add(-1 * time.Hour),
		}); finErr != nil {
			return finErr
		}
		if _, _, finErr := s.FinalizeTerminal(txCtx, tx, tenantA, wsA, termExpired, "evt-expired", domain.TerminalResult{
			Result: domain.ResultExit, ExitCode: &exitZero, FinishedAt: now.Add(-800 * time.Hour),
		}); finErr != nil {
			return finErr
		}
		return nil
	}))

	// Seed Tenant B rows across all 6 tenant-scoped tables.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantB, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, insertErr := s.InsertWorkspace(txCtx, tx, domain.Registration{
			ID: wsB, TenantID: tenantB, Name: "Team B", CreatedAt: now, Provider: domain.UserMachine,
		}); insertErr != nil {
			return insertErr
		}
		assignment, allocErr := s.AllocateDaemon(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantB, WorkspaceID: wsB, InstanceID: "inst-b-1", Now: now,
		})
		if allocErr != nil {
			return allocErr
		}
		if _, credErr := s.InsertCredential(txCtx, tx, domain.WorkspaceCredential{
			ID: credB, TenantID: tenantB, WorkspaceID: wsB,
			TokenPrefix: "mws_live_bbbb", Environment: "live", CreatedBy: memberB, CreatedAt: now,
		}, digestB[:]); credErr != nil {
			return credErr
		}
		if grantErr := s.SetWorkspaceAccess(txCtx, tx, tenantB, SetWorkspaceAccessInput{
			WorkspaceID: wsB, User: memberB, Access: domain.ReadAccess,
		}); grantErr != nil {
			return grantErr
		}
		_, insErr := s.InsertTerminal(txCtx, tx, domain.Terminal{
			ID: termB, TenantID: tenantB, WorkspaceID: wsB, CredentialID: credB,
			Ref: "proc-b", BootSequence: assignment.StartSequence, CreatedAt: now,
		})
		return insErr
	}))

	// 2a. Bare role_app_tenant without app.tenant_id or digest GUC sees 0 rows in all 6 tenant tables and 1 in ws_installation.
	tenantTables := []string{
		"ws_workspaces",
		"ws_workspace_runtime",
		"ws_daemon_instances",
		"ws_workspace_credentials",
		"ws_workspace_grants",
		"ws_terminals",
	}
	for _, tbl := range tenantTables {
		var count int
		mustSucceed(t, raw.UnwrapGlobalReader(pools.App).QueryRow(ctx, `SELECT count(*) FROM public.`+tbl).Scan(&count))
		if count != 0 {
			t.Fatalf("bare role_app_tenant saw %d rows in public.%s, want 0", count, tbl)
		}
	}
	var instCount int
	mustSucceed(t, raw.UnwrapGlobalReader(pools.App).QueryRow(ctx, `SELECT count(*) FROM public.ws_installation`).Scan(&instCount))
	if instCount != 1 {
		t.Fatalf("bare role_app_tenant ws_installation count = %d, want 1", instCount)
	}

	// 2b. GUC digest lookup finds only the matching credential without tenant scope.
	mustSucceed(t, pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		found, findErr := s.FindCredential(txCtx, tx, digestA[:])
		if findErr != nil {
			return findErr
		}
		if found.ID != credA || found.TenantID != tenantA || found.WorkspaceID != wsA {
			t.Fatalf("FindCredential(digestA) = %+v, want credA in tenantA", found)
		}
		missingDigest := sha256.Sum256([]byte("ws-token-unknown"))
		_, missErr := s.FindCredential(txCtx, tx, missingDigest[:])
		_ = apperrtest.RequireCode(t, missErr, public.CodeNotFound)
		return nil
	}))

	// 2c. Cross-tenant RLS isolation: Tenant B cannot see any Tenant A rows across all 6 tables.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantB, nil, func(txCtx context.Context, tx db.Tx) error {
		_, getErr := s.GetWorkspace(txCtx, tx, tenantA, wsA)
		_ = apperrtest.RequireCode(t, getErr, public.CodeNotFound)
		for _, tbl := range tenantTables {
			var count int
			if scanErr := raw.UnwrapTx(tx).QueryRow(txCtx, `SELECT count(*) FROM public.`+tbl+` WHERE tenant_id = $1`, tenantA).Scan(&count); scanErr != nil {
				return scanErr
			}
			if count != 0 {
				t.Fatalf("tenantB transaction saw %d tenantA rows in public.%s, want 0", count, tbl)
			}
		}
		return nil
	}))

	// 2d. Policy invariants: personal workspaces reject grants; disabled/managed workspaces reject credentials; AdvanceGeneration rejects uint64 > MaxBootSequence.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		_, advErr := s.AdvanceGeneration(txCtx, tx, tenantA, wsA, domain.MaxBootSequence+1)
		_ = apperrtest.RequireCode(t, advErr, public.CodeInvalidInput)
		return nil
	}))
	for _, tc := range []struct {
		name string
		fn   func(txCtx context.Context, tx db.Tx) error
	}{
		{
			name: "grant on personal workspace denied by RLS",
			fn: func(txCtx context.Context, tx db.Tx) error {
				return s.SetWorkspaceAccess(txCtx, tx, tenantA, SetWorkspaceAccessInput{
					WorkspaceID: wsAPersonal, User: memberA, Access: domain.ReadAccess,
				})
			},
		},
		{
			name: "credential on disabled workspace denied by restrictive RLS",
			fn: func(txCtx context.Context, tx db.Tx) error {
				d := sha256.Sum256([]byte("disabled-cred"))
				_, insErr := s.InsertCredential(txCtx, tx, domain.WorkspaceCredential{
					ID: domain.NewCredentialID(), TenantID: tenantA, WorkspaceID: wsADisabled,
					TokenPrefix: "mws_live_disa", Environment: "live", CreatedBy: ownerA, CreatedAt: now,
				}, d[:])
				return insErr
			},
		},
		{
			name: "credential on managed workspace denied by restrictive RLS",
			fn: func(txCtx context.Context, tx db.Tx) error {
				d := sha256.Sum256([]byte("managed-cred"))
				_, insErr := s.InsertCredential(txCtx, tx, domain.WorkspaceCredential{
					ID: domain.NewCredentialID(), TenantID: tenantA, WorkspaceID: wsAManaged,
					TokenPrefix: "mws_live_mngd", Environment: "live", CreatedBy: ownerA, CreatedAt: now,
				}, d[:])
				return insErr
			},
		},
	} {
		err := pools.App.WithinTenantTx(ctx, tenantA, nil, tc.fn)
		requirePGInsufficientPrivilege(t, err, tc.name)
	}

	// 2e. role_admin_ro and role_system_ro can read non-secret columns across both tenants, and both are denied token_sha256.
	verifyReadOnlyTables := func(qCtx context.Context, label string, reader db.GlobalReader) {
		t.Helper()
		for _, q := range []struct {
			sql      string
			minCount int
		}{
			{`SELECT count(*) FROM public.ws_workspaces`, 5},
			{`SELECT count(*) FROM public.ws_workspace_runtime`, 2},
			{`SELECT count(*) FROM public.ws_daemon_instances`, 2},
			{`SELECT count(id) FROM public.ws_workspace_credentials`, 2},
			{`SELECT count(*) FROM public.ws_workspace_grants`, 2},
			{`SELECT count(*) FROM public.ws_terminals`, 4},
			{`SELECT count(*) FROM public.ws_installation`, 1},
		} {
			var count int
			mustSucceed(t, raw.UnwrapGlobalReader(reader).QueryRow(qCtx, q.sql).Scan(&count))
			if count < q.minCount {
				t.Fatalf("%s query %q returned %d, want >= %d", label, q.sql, count, q.minCount)
			}
		}
	}

	verifyReadOnlyTables(ctx, "role_admin_ro", pools.AdminRO)
	var adminSecret []byte
	requirePGInsufficientPrivilege(
		t,
		raw.UnwrapGlobalReader(pools.AdminRO).QueryRow(ctx, `SELECT token_sha256 FROM public.ws_workspace_credentials LIMIT 1`).Scan(&adminSecret),
		"role_admin_ro reading token_sha256",
	)

	mustSucceed(t, pools.Worker.WithinSystemRead(ctx, func(sysCtx context.Context, r db.GlobalReader) error {
		verifyReadOnlyTables(sysCtx, "role_system_ro", r)
		expiredByTenant, listErr := s.ListTerminalsFinishedBefore(sysCtx, r, now.Add(-720*time.Hour), 10)
		if listErr != nil {
			return listErr
		}
		if ids := expiredByTenant[tenantA]; len(ids) != 1 || ids[0] != termExpired {
			t.Fatalf("ListTerminalsFinishedBefore(tenantA) = %v, want [%v]", ids, termExpired)
		}
		return nil
	}))
	systemSecretErr := pools.Worker.WithinSystemRead(ctx, func(sysCtx context.Context, r db.GlobalReader) error {
		var secret []byte
		return raw.UnwrapGlobalReader(r).QueryRow(sysCtx, `SELECT token_sha256 FROM public.ws_workspace_credentials LIMIT 1`).Scan(&secret)
	})
	requirePGInsufficientPrivilege(t, systemSecretErr, "role_system_ro reading token_sha256")

	// 2f. role_worker DELETE policy enforces the 720-hour retention floor and rejects INSERT/UPDATE.
	mustSucceed(t, pools.Worker.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		deleted, delErr := s.DeleteTerminalsFinishedBefore(txCtx, tx, tenantA, []domain.TerminalID{termUnfinished, termRecent, termExpired}, now)
		if delErr != nil {
			return delErr
		}
		if deleted != 1 {
			t.Fatalf("role_worker DeleteTerminalsFinishedBefore deleted %d rows, want 1 (only >720h finished row)", deleted)
		}
		return nil
	}))
	workerUpdateErr := pools.Worker.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		_, execErr := raw.UnwrapTx(tx).Exec(txCtx, `UPDATE public.ws_terminals SET kill_requested = true WHERE id = $1`, termUnfinished.UUID())
		return execErr
	})
	requirePGInsufficientPrivilege(t, workerUpdateErr, "role_worker UPDATE ws_terminals")

	// Confirm termUnfinished and termRecent survived while termExpired was purged.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := s.GetTerminal(txCtx, tx, tenantA, termUnfinished); err != nil {
			return err
		}
		if _, err := s.GetTerminal(txCtx, tx, tenantA, termRecent); err != nil {
			return err
		}
		_, err := s.GetTerminal(txCtx, tx, tenantA, termExpired)
		_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
		return nil
	}))
}

func assertWorkspaceTablesState(ctx context.Context, t *testing.T, sqlDB *sql.DB, tables []string, wantPresent bool) {
	t.Helper()
	for _, tbl := range tables {
		var regclass sql.NullString
		mustSucceed(t, sqlDB.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, "public."+tbl).Scan(&regclass))
		if regclass.Valid != wantPresent {
			t.Fatalf("table public.%s present=%v, want %v", tbl, regclass.Valid, wantPresent)
		}
		if !wantPresent {
			continue
		}
		var rlsEnabled, rlsForced bool
		mustSucceed(t, sqlDB.QueryRowContext(ctx,
			`SELECT c.relrowsecurity, c.relforcerowsecurity
			 FROM pg_class c
			 JOIN pg_namespace n ON n.oid = c.relnamespace
			 WHERE n.nspname = 'public' AND c.relname = $1`, tbl,
		).Scan(&rlsEnabled, &rlsForced))
		if !rlsEnabled || !rlsForced {
			t.Fatalf("table public.%s RLS enabled=%v forced=%v, want both true", tbl, rlsEnabled, rlsForced)
		}
	}
	if wantPresent {
		var singletonRows int
		mustSucceed(t, sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM public.ws_installation`).Scan(&singletonRows))
		if singletonRows != 1 {
			t.Fatalf("ws_installation row count = %d, want 1", singletonRows)
		}
	}
}

func requirePGInsufficientPrivilege(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected PostgreSQL error %s, got nil", label, pgerrcode.InsufficientPrivilege)
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		t.Fatalf("%s: expected *pgconn.PgError %s, got %T (%v)", label, pgerrcode.InsufficientPrivilege, err, err)
	}
	if pgErr.Code != pgerrcode.InsufficientPrivilege {
		t.Fatalf("%s: PostgreSQL error code = %s (%s), want %s", label, pgErr.Code, pgErr.Message, pgerrcode.InsufficientPrivilege)
	}
}

func mustSucceed(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
