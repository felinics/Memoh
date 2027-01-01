package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"slices"
	"strings"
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
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

var wsStoreCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{})

func TestMain(m *testing.M) {
	os.Exit(wsStoreCluster.RunMain(m))
}

func TestWorkspaceCoreMigrationUpDownUpAndRoleGrantsAndRLS(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	testDB := wsStoreCluster.NewEmptyDatabase(t)

	// Run the core alone. No other migration or application data precedes it.
	migConnCfg, err := pgx.ParseConfig(testDB.Migrator)
	mustSucceed(t, err)
	sqlDB := stdlib.OpenDB(*migConnCfg)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	mustSucceed(t, err)

	const wsCoreVersion = 20261225204635
	const wsEnrollmentVersion = 20261229090000
	const wsScriptsVersion = 20261229120000
	const wsNativeBindingVersion = 20261231093040
	const wsNativeBindingValidateVersion = 20261231093041
	var sources []string
	var corePath, enrollmentPath, scriptsPath string
	for _, src := range provider.ListSources() {
		if strings.Contains(src.Path, "_workspace_") {
			sources = append(sources, src.Path)
			if src.Version == wsCoreVersion {
				corePath = src.Path
			}
			if src.Version == wsEnrollmentVersion {
				enrollmentPath = src.Path
			}
			if src.Version == wsScriptsVersion {
				scriptsPath = src.Path
			}
		}
	}
	if len(sources) != 17 || !strings.HasSuffix(sources[3], "_workspace_owner_scope.sql") ||
		!strings.HasSuffix(sources[10], "_workspace_retire_static.sql") ||
		!strings.HasSuffix(sources[11], "_workspace_validate_retirement.sql") ||
		!strings.HasSuffix(sources[12], "_workspace_native_only.sql") ||
		!strings.HasSuffix(sources[13], "_workspace_contract_credentials.sql") ||
		!strings.HasSuffix(sources[14], "_workspace_portal_approvals.sql") ||
		!strings.HasSuffix(sources[15], "_workspace_portal_approvals_validate.sql") ||
		!strings.HasSuffix(sources[16], "_workspace_enrollments_portal_indexes.sql") ||
		!strings.HasSuffix(sources[8], "_workspace_session_only.sql") ||
		!strings.HasSuffix(sources[9], "_workspace_session_only_validate.sql") ||
		!strings.HasSuffix(sources[6], "_workspace_native_session_binding.sql") ||
		!strings.HasSuffix(sources[7], "_workspace_native_session_binding_validate.sql") ||
		!strings.HasSuffix(corePath, "_workspace_core.sql") ||
		!strings.HasSuffix(enrollmentPath, "_workspace_enrollments.sql") ||
		!strings.HasSuffix(scriptsPath, "_workspace_scripts.sql") {
		t.Fatalf("expected workspace core, enrollment, scripts, ownership, and native binding migrations, got %v", sources)
	}

	tenantTables := []string{
		"ws_daemon_instances", "ws_workspace_credentials",
		"ws_workspace_enrollments",
		"ws_workspace_runtime", "ws_workspace_scripts", "ws_workspaces",
	}
	catalog := testDB.OpenMigrator(t)
	assertWorkspaceAbsent(t, catalog)
	for _, step := range []struct {
		version int64
		path    string
		up      bool
	}{
		{wsCoreVersion, corePath, true},
		{wsCoreVersion, corePath, false},
		{wsCoreVersion, corePath, true},
		{wsEnrollmentVersion, enrollmentPath, true},
		{wsEnrollmentVersion, enrollmentPath, false},
		{wsCoreVersion, corePath, false},
		{wsCoreVersion, corePath, true},
		{wsEnrollmentVersion, enrollmentPath, true},
		{wsScriptsVersion, scriptsPath, true},
		{wsScriptsVersion, scriptsPath, false},
		{wsScriptsVersion, scriptsPath, true},
		{20261229180000, sources[3], true},
		{20261229180001, sources[4], true},
		{20261229180002, sources[5], true},
		{20261229180002, sources[5], false},
		{20261229180001, sources[4], false},
		{20261229180000, sources[3], false},
		{20261229180000, sources[3], true},
		{20261229180001, sources[4], true},
		{20261229180002, sources[5], true},
		{wsNativeBindingVersion, sources[6], true},
		{wsNativeBindingValidateVersion, sources[7], true},
		{wsNativeBindingValidateVersion, sources[7], false},
		{wsNativeBindingVersion, sources[6], false},
		{wsNativeBindingVersion, sources[6], true},
		{wsNativeBindingValidateVersion, sources[7], true},
	} {
		result, applyErr := provider.ApplyVersion(ctx, step.version, step.up)
		mustSucceed(t, applyErr)
		if result == nil || result.Empty || result.Source == nil || result.Source.Version != step.version || result.Source.Path != step.path {
			t.Fatalf("expected %s (up=%t), got %+v", step.path, step.up, result)
		}
		switch {
		case step.version == wsCoreVersion && !step.up:
			assertWorkspaceAbsent(t, catalog)
		case step.version == wsEnrollmentVersion && !step.up:
			var enrollAbsent bool
			mustSucceed(t, catalog.QueryRow(ctx, `SELECT to_regclass('public.ws_workspace_enrollments') IS NULL`).Scan(&enrollAbsent))
			if !enrollAbsent {
				t.Fatal("ws_workspace_enrollments still exists after enrollment Down")
			}
		case step.version == wsScriptsVersion && !step.up:
			var scriptsAbsent bool
			mustSucceed(t, catalog.QueryRow(ctx, `SELECT to_regclass('public.ws_workspace_scripts') IS NULL`).Scan(&scriptsAbsent))
			if !scriptsAbsent {
				t.Fatal("ws_workspace_scripts still exists after scripts Down")
			}
		case step.version == wsNativeBindingValidateVersion && step.up:
			assertWorkspaceSchema(t, catalog, tenantTables)
		}
	}

	// Session-only grants require the IAM native session columns.
	applySessionOnlySchema(t, provider)
	// Seed only after the last Up, using the runtime roles.
	pools := testDB.OpenRolePools(t)
	mustSucceed(t, pools.App.RegisterExtraResetGUCs(gucEnrollmentDigest))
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
	memberA, memberB := uuid.NewV7(), uuid.NewV7()

	wsA := public.NewWorkspaceID()
	wsADeleted := public.NewWorkspaceID()
	wsADisabled := public.NewWorkspaceID()
	wsB := public.NewWorkspaceID()

	credA := domain.NewCredentialID()
	credB := domain.NewCredentialID()
	sessionA, sessionB := uuid.NewV7(), uuid.NewV7()
	enrollA, enrollB := uuid.NewV7(), uuid.NewV7()
	codeA := sha256.Sum256([]byte("ws-enrollment-a"))
	codeB := sha256.Sum256([]byte("ws-enrollment-b"))

	var installID uuid.UUID
	var assignA DaemonAssignment

	// Seed Tenant A across all tenant-scoped tables and exercise retained queries.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		var readErr error
		installID, readErr = s.GetInstallationID(txCtx, tx)
		if readErr != nil {
			return readErr
		}
		if installID == uuid.Nil() {
			t.Fatal("expected non-zero installation ID")
		}

		for _, reg := range []domain.Registration{
			{OwnerScope: domain.OwnerScopeTenant, ID: wsA, TenantID: tenantA, Name: strings.Repeat("\U00010000", 120), CreatedAt: now},
			{OwnerScope: domain.OwnerScopeTenant, ID: wsADeleted, TenantID: tenantA, Name: "Deleted A", CreatedAt: now},
			{OwnerScope: domain.OwnerScopeTenant, ID: wsADisabled, TenantID: tenantA, Name: "Disabled A", CreatedAt: now},
		} {
			if _, insertErr := s.InsertWorkspace(txCtx, tx, reg); insertErr != nil {
				return insertErr
			}
		}
		for _, transition := range []struct {
			id     public.WorkspaceID
			change domain.Change
		}{
			{wsADisabled, domain.Disable},
			{wsADeleted, domain.Delete},
		} {
			reg, lockErr := s.LockRegistration(txCtx, tx, tenantA, transition.id)
			if lockErr != nil {
				return lockErr
			}
			if changeErr := reg.Apply(transition.change, ""); changeErr != nil {
				return changeErr
			}
			if _, updErr := s.UpdateRegistration(txCtx, tx, reg); updErr != nil {
				return updErr
			}
		}

		var allocErr error
		assignA, allocErr = s.AllocateDaemon(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantA, WorkspaceID: wsA, InstanceID: "inst-a-1",
		})
		if allocErr != nil {
			return allocErr
		}
		if assignA.StartSequence != 1 || assignA.Epoch != 1 {
			t.Fatalf("unexpected initial assignment: %+v", assignA)
		}
		reconnected, reallocErr := s.AllocateDaemon(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantA, WorkspaceID: wsA, InstanceID: "inst-a-1",
		})
		if reallocErr != nil {
			return reallocErr
		}
		if reconnected.StartSequence != assignA.StartSequence || reconnected.Epoch <= assignA.Epoch {
			t.Fatalf("reconnect changed boot or did not advance epoch: first=%+v second=%+v", assignA, reconnected)
		}
		assignA = reconnected

		if chkErr := s.CheckDaemonInstance(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantA, WorkspaceID: wsA, InstanceID: "inst-a-1",
		}); chkErr != nil {
			return chkErr
		}
		if chkErr := s.CheckDaemonInstance(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantA, WorkspaceID: wsA, InstanceID: "inst-a-new",
		}); chkErr != nil {
			return chkErr
		}
		if chkErr := s.CheckCurrentBoot(txCtx, tx, tenantA, wsA, assignA.StartSequence); chkErr != nil {
			return chkErr
		}
		advanced, advErr := s.AdvanceGeneration(txCtx, tx, tenantA, wsA, assignA.Epoch)
		if advErr != nil || !advanced {
			t.Fatalf("AdvanceGeneration(%d) = (%t, %v), want (true, nil)", assignA.Epoch, advanced, advErr)
		}
		staleAdv, staleErr := s.AdvanceGeneration(txCtx, tx, tenantA, wsA, assignA.Epoch-1)
		if staleErr != nil || staleAdv {
			t.Fatalf("stale AdvanceGeneration returned (%t, %v), want (false, nil)", staleAdv, staleErr)
		}
		locked, lockGenErr := s.LockGeneration(txCtx, tx, tenantA, wsA, assignA.Epoch)
		if lockGenErr != nil || !locked {
			t.Fatalf("LockGeneration(%d) = (%t, %v), want (true, nil)", assignA.Epoch, locked, lockGenErr)
		}
		targetOK, targetErr := s.LockSpawnTarget(txCtx, tx, tenantA, wsA, assignA.StartSequence, assignA.Epoch)
		if targetErr != nil || !targetOK {
			t.Fatalf("LockSpawnTarget = (%t, %v), want (true, nil)", targetOK, targetErr)
		}
		staleTarget, staleTargetErr := s.LockSpawnTarget(txCtx, tx, tenantA, wsA, assignA.StartSequence, assignA.Epoch-1)
		if staleTargetErr != nil || staleTarget {
			t.Fatalf("stale LockSpawnTarget = (%t, %v), want (false, nil)", staleTarget, staleTargetErr)
		}

		if _, credErr := s.InsertNativeBindingCredential(txCtx, tx, domain.WorkspaceCredential{
			ID: credA, TenantID: tenantA, WorkspaceID: wsA,
			Environment: "live", CreatedBy: memberA, CreatedAt: now,
			NativeSessionID: sessionA,
		}); credErr != nil {
			return credErr
		}
		activeCred, getCredErr := s.GetActiveCredential(txCtx, tx, tenantA, wsA)
		if getCredErr != nil || activeCred.ID != credA {
			t.Fatalf("GetActiveCredential = (%+v, %v), want credA", activeCred, getCredErr)
		}
		boundWS, boundErr := s.CredentialWorkspace(txCtx, tx, tenantA, credA)
		if boundErr != nil || boundWS != wsA {
			t.Fatalf("CredentialWorkspace = (%v, %v), want wsA", boundWS, boundErr)
		}
		revoked, revErr := s.CredentialRevoked(txCtx, tx, tenantA, wsA, credA)
		if revErr != nil || revoked {
			t.Fatalf("CredentialRevoked = (%t, %v), want (false, nil)", revoked, revErr)
		}
		if srcErr := s.LockSource(txCtx, tx, tenantA, wsA, credA); srcErr != nil {
			return srcErr
		}
		src, activeSrcErr := s.ActiveSource(txCtx, tx, tenantA, wsA)
		if activeSrcErr != nil || !src.Matches(credA, assignA.StartSequence, assignA.Epoch) {
			t.Fatalf("ActiveSource = (%+v, %v), want match for (%v, %d, %d)", src, activeSrcErr, credA, assignA.StartSequence, assignA.Epoch)
		}
		if _, enrollErr := s.CreateEnrollment(txCtx, tx, Enrollment{
			ID: enrollA, TenantID: tenantA, TokenPrefix: "mc_enr_live_ABCDEF", Environment: "live", CreatedByActorID: memberA,
		}, codeA[:]); enrollErr != nil {
			return enrollErr
		}
		if _, scriptErr := s.InsertWorkspaceScript(txCtx, tx, domain.WorkspaceScript{
			TenantID: tenantA, WorkspaceID: wsA, Name: "pgsql", BaseExecutor: "python",
			Script: "import os; print(os.environ['MEMOH_CMD'])", Description: "SQL helper",
			CreatedAt: now, UpdatedAt: now,
		}); scriptErr != nil {
			return scriptErr
		}
		return nil
	}))

	// Verify CHECK and FOREIGN KEY constraints under role_app_tenant.
	const insertEnrollment = `INSERT INTO public.ws_workspace_enrollments
		(id, tenant_id, token_sha256, token_prefix, environment, created_by_actor_id, expires_at, redeemed_at, workspace_id)
		VALUES ($1, $2, $3, $4, 'live', $5, now() + interval '15 minutes', $6, $7)`
	freshDigest := sha256.Sum256([]byte("new enrollment"))
	for _, tc := range []struct {
		name  string
		query string
		args  []any
		code  string
	}{
		{
			name: "missing private owner", query: `UPDATE public.ws_workspaces SET owner_scope='user',owner_user_id=NULL WHERE id=$1`, args: []any{wsA.UUID()}, code: pgerrcode.CheckViolation,
		},
		{
			name: "zero private owner", query: `UPDATE public.ws_workspaces SET owner_scope='user',owner_user_id='00000000-0000-0000-0000-000000000000'::uuid WHERE id=$1`, args: []any{wsA.UUID()}, code: pgerrcode.CheckViolation,
		},
		{
			name: "shared with private owner", query: `UPDATE public.ws_workspaces SET owner_scope='tenant',owner_user_id=$2 WHERE id=$1`, args: []any{wsA.UUID(), memberA}, code: pgerrcode.CheckViolation,
		},
		{
			name:  "long workspace name",
			query: `UPDATE public.ws_workspaces SET name = name || 'x' WHERE id = $1`,
			args:  []any{wsA.UUID()},
			code:  pgerrcode.CheckViolation,
		},
		{
			name:  "zero credential id",
			query: `INSERT INTO public.ws_workspace_credentials (id, tenant_id, workspace_id, token_prefix, token_sha256, environment, created_by_actor_id) VALUES ('00000000-0000-0000-0000-000000000000'::uuid, $1, $2, 'mws_live_zero', sha256('zero'::bytea), 'live', $3)`,
			args:  []any{tenantA, wsA.UUID(), memberA},
			code:  pgerrcode.CheckViolation,
		},
		{
			name:  "invalid credential digest length",
			query: `INSERT INTO public.ws_workspace_credentials (id, tenant_id, workspace_id, token_prefix, token_sha256, environment, created_by_actor_id) VALUES (uuidv7(), $1, $2, 'mws_live_short', '\x0102'::bytea, 'live', $3)`,
			args:  []any{tenantA, wsA.UUID(), memberA},
			code:  pgerrcode.CheckViolation,
		},
		{
			name:  "non-positive daemon boot sequence",
			query: `INSERT INTO public.ws_daemon_instances (tenant_id, workspace_id, instance_id, boot_sequence) VALUES ($1, $2, 'inst-bad', 0)`,
			args:  []any{tenantA, wsA.UUID()},
			code:  pgerrcode.CheckViolation,
		},
		{
			name:  "runtime missing parent workspace foreign key",
			query: `INSERT INTO public.ws_workspace_runtime (tenant_id, workspace_id) VALUES ($1, $2)`,
			args:  []any{tenantA, uuid.NewV7()},
			code:  pgerrcode.ForeignKeyViolation,
		},
		{
			name:  "daemon instance missing parent workspace foreign key",
			query: `INSERT INTO public.ws_daemon_instances (tenant_id, workspace_id, instance_id, boot_sequence) VALUES ($1, $2, 'inst-orphan', 1)`,
			args:  []any{tenantA, uuid.NewV7()},
			code:  pgerrcode.ForeignKeyViolation,
		},
		{
			name: "zero enrollment id", query: insertEnrollment,
			args: []any{uuid.Nil(), tenantA, freshDigest[:], "prefix", memberA, nil, nil},
			code: pgerrcode.CheckViolation,
		},
		{
			name: "invalid enrollment digest length", query: insertEnrollment,
			args: []any{uuid.NewV7(), tenantA, []byte{1}, "prefix", memberA, nil, nil},
			code: pgerrcode.CheckViolation,
		},
		{
			name: "blank enrollment token prefix", query: insertEnrollment,
			args: []any{uuid.NewV7(), tenantA, freshDigest[:], " ", memberA, nil, nil},
			code: pgerrcode.CheckViolation,
		},
		{
			name: "missing issuer", query: insertEnrollment,
			args: []any{uuid.NewV7(), tenantA, freshDigest[:], "prefix", uuid.Nil(), nil, nil},
			code: pgerrcode.CheckViolation,
		},
		{
			name: "duplicate enrollment token", query: insertEnrollment,
			args: []any{uuid.NewV7(), tenantA, codeA[:], "prefix", memberA, nil, nil},
			code: pgerrcode.UniqueViolation,
		},
		{
			name: "redemption missing registration", query: insertEnrollment,
			args: []any{uuid.NewV7(), tenantA, freshDigest[:], "prefix", memberA, now, nil},
			code: pgerrcode.CheckViolation,
		},
		{
			name: "registration without redemption", query: insertEnrollment,
			args: []any{uuid.NewV7(), tenantA, freshDigest[:], "prefix", memberA, nil, wsA.UUID()},
			code: pgerrcode.CheckViolation,
		},
		{
			name: "redemption with unknown registration", query: insertEnrollment,
			args: []any{uuid.NewV7(), tenantA, freshDigest[:], "prefix", memberA, now, uuid.NewV7()},
			code: pgerrcode.ForeignKeyViolation,
		},
	} {
		writeErr := pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
			_, execErr := raw.UnwrapTx(tx).Exec(txCtx, tc.query, tc.args...)
			return execErr
		})
		if pgErr, ok := errors.AsType[*pgconn.PgError](writeErr); !ok || pgErr.Code != tc.code {
			t.Fatalf("%s: expected PostgreSQL error %s, got %v", tc.name, tc.code, writeErr)
		}
	}

	// Verify takeover advances boot and supersedes the replaced instance.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		nextAssign, allocErr := s.AllocateDaemon(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantA, WorkspaceID: wsA, InstanceID: "inst-a-2",
		})
		if allocErr != nil {
			return allocErr
		}
		if nextAssign.StartSequence <= assignA.StartSequence || nextAssign.Epoch <= assignA.Epoch {
			t.Fatalf("takeover did not advance boot and epoch: prev=%+v next=%+v", assignA, nextAssign)
		}
		_ = apperrtest.RequireCode(t, s.CheckDaemonInstance(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantA, WorkspaceID: wsA, InstanceID: "inst-a-1",
		}), public.CodeSuperseded)
		_ = apperrtest.RequireCode(t, s.CheckCurrentBoot(txCtx, tx, tenantA, wsA, assignA.StartSequence), public.CodeSuperseded)
		_, reAddErr := s.AllocateDaemon(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantA, WorkspaceID: wsA, InstanceID: "inst-a-1",
		})
		_ = apperrtest.RequireCode(t, reAddErr, public.CodeSuperseded)
		if _, advErr := s.AdvanceGeneration(txCtx, tx, tenantA, wsA, nextAssign.Epoch); advErr != nil {
			return advErr
		}
		assignA = nextAssign
		return nil
	}))

	// Seed a second tenant with its own workspace, runtime, instance, and active credential.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantB, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, insertErr := s.InsertWorkspace(txCtx, tx, domain.Registration{
			OwnerScope: domain.OwnerScopeTenant,
			ID:         wsB, TenantID: tenantB, Name: "Machine B", CreatedAt: now,
		}); insertErr != nil {
			return insertErr
		}
		if _, allocErr := s.AllocateDaemon(txCtx, tx, AllocateDaemonInput{
			TenantID: tenantB, WorkspaceID: wsB, InstanceID: "inst-b-1",
		}); allocErr != nil {
			return allocErr
		}
		_, credErr := s.InsertNativeBindingCredential(txCtx, tx, domain.WorkspaceCredential{
			ID: credB, TenantID: tenantB, WorkspaceID: wsB,
			Environment: "live", CreatedBy: memberB, CreatedAt: now,
			NativeSessionID: sessionB,
		})
		if credErr != nil {
			return credErr
		}
		_, enrollErr := s.CreateEnrollment(txCtx, tx, Enrollment{
			ID: enrollB, TenantID: tenantB, TokenPrefix: "mc_enr_live_ABCDEF", Environment: "live", CreatedByActorID: memberB,
		}, codeB[:])
		return enrollErr
	}))

	// Without a tenant or credential digest the application sees only the installation.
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

	// Native lookups must remain tenant scoped, even given the exact session ID.
	mustSucceed(t, pools.App.WithinTenantRead(ctx, tenantA, func(txCtx context.Context, tx db.Reader) error {
		found, findErr := s.GetActiveCredentialByNativeSession(txCtx, tx, tenantA, sessionA)
		if findErr != nil {
			return findErr
		}
		if found.ID != credA || found.TenantID != tenantA || found.WorkspaceID != wsA {
			t.Fatalf("binding = %+v, want credA in tenantA", found)
		}
		_, missErr := s.GetActiveCredentialByNativeSession(txCtx, tx, tenantB, sessionB)
		_ = apperrtest.RequireCode(t, missErr, public.CodeNotFound)
		return nil
	}))

	// Lookup by digest must not expose the other tenant or leak state between calls.
	mustSucceed(t, pools.App.WithinGlobalRead(ctx, nil, func(readCtx context.Context, r db.GlobalReader) error {
		found, err := s.FindEnrollmentByDigest(readCtx, r, codeA[:])
		if err != nil || found.ID != enrollA || found.TenantID != tenantA {
			t.Fatalf("unexpected enrollment: %+v, %v", found, err)
		}
		var count int
		mustSucceed(t, raw.UnwrapActiveGlobalTx(r).QueryRow(readCtx, `SELECT count(*) FROM public.ws_workspace_enrollments`).Scan(&count))
		if count != 0 {
			t.Fatal("enrollment lookup left its global scope active")
		}
		_, err = s.FindEnrollmentByDigest(readCtx, r, freshDigest[:])
		_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
		return nil
	}))

	// Disabled registrations remain visible. Rechecking never substitutes a
	// different registration for a deleted or out-of-tenant ID.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		rows, listErr := s.ListWorkspaces(txCtx, tx, tenantA, domain.Caller{MemberID: memberA}, nil, false, 10)
		if listErr != nil {
			return listErr
		}
		want := map[public.WorkspaceID]domain.Lifecycle{
			wsA: domain.Registered, wsADisabled: domain.Disabled,
		}
		for _, row := range rows {
			if row.TenantID != tenantA || want[row.ID] != row.Lifecycle || !row.CreatedAt.Equal(now) {
				t.Fatalf("unexpected registration in tenant A: %+v", row)
			}
			delete(want, row.ID)
		}
		if len(want) != 0 {
			t.Fatalf("missing registrations in tenant A: %v", want)
		}
		if len(rows) == 2 {
			firstCursor := rows[0].ID.UUID()
			descNext, descErr := s.ListWorkspaces(txCtx, tx, tenantA, domain.Caller{MemberID: memberA}, &firstCursor, false, 10)
			if descErr != nil || len(descNext) != 1 || descNext[0].ID != rows[1].ID {
				t.Fatalf("desc seek got (%+v, %v), want [%v]", descNext, descErr, rows[1].ID)
			}
			secondCursor := rows[1].ID.UUID()
			ascPrev, ascErr := s.ListWorkspaces(txCtx, tx, tenantA, domain.Caller{MemberID: memberA}, &secondCursor, true, 10)
			if ascErr != nil || len(ascPrev) != 1 || ascPrev[0].ID != rows[0].ID {
				t.Fatalf("asc seek got (%+v, %v), want [%v]", ascPrev, ascErr, rows[0].ID)
			}
		}
		page, checkErr := s.RecheckWorkspacePage(txCtx, tx, tenantA, []uuid.UUID{
			wsADisabled.UUID(), wsADeleted.UUID(), wsB.UUID(),
		})
		if checkErr != nil {
			return checkErr
		}
		if len(page) != 1 || page[wsADisabled].Lifecycle != domain.Disabled || page[wsADisabled].AccessRevision != 1 ||
			!page[wsADisabled].CreatedAt.Equal(now) {
			t.Fatalf("unexpected rechecked registrations: %+v", page)
		}
		return nil
	}))

	// Tenant B cannot see tenant A's rows in any tenant table.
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

	// The store rejects an out-of-range generation before sending it to PostgreSQL.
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
			name: "cross-tenant registration denied by RLS",
			fn: func(txCtx context.Context, tx db.Tx) error {
				_, insErr := s.InsertWorkspace(txCtx, tx, domain.Registration{
					OwnerScope: domain.OwnerScopeTenant,
					ID:         public.NewWorkspaceID(), TenantID: tenantB, Name: "Foreign", CreatedAt: now,
				})
				return insErr
			},
		},
		{
			name: "credential on disabled workspace denied by restrictive RLS",
			fn: func(txCtx context.Context, tx db.Tx) error {
				_, insErr := s.InsertNativeBindingCredential(txCtx, tx, domain.WorkspaceCredential{
					ID: domain.NewCredentialID(), TenantID: tenantA, WorkspaceID: wsADisabled,
					Environment: "live", CreatedBy: memberA, CreatedAt: now,
					NativeSessionID: uuid.NewV7(),
				})
				return insErr
			},
		},
		{
			name: "role_app_tenant cannot delete ws_workspaces",
			fn: func(txCtx context.Context, tx db.Tx) error {
				_, execErr := raw.UnwrapTx(tx).Exec(txCtx, `DELETE FROM public.ws_workspaces WHERE id = $1`, wsA.UUID())
				return execErr
			},
		},
		{
			name: "role_app_tenant cannot mutate credential digest",
			fn: func(txCtx context.Context, tx db.Tx) error {
				_, execErr := raw.UnwrapTx(tx).Exec(txCtx, `UPDATE public.ws_workspace_credentials SET token_sha256 = sha256('tamper'::bytea) WHERE id = $1`, credA.UUID())
				return execErr
			},
		},
		{
			name: "role_app_tenant cannot update ws_installation",
			fn: func(txCtx context.Context, tx db.Tx) error {
				_, execErr := raw.UnwrapTx(tx).Exec(txCtx, `UPDATE public.ws_installation SET installation_id = uuidv7()`)
				return execErr
			},
		},
		{
			name: "cross-tenant enrollment denied by RLS",
			fn: func(txCtx context.Context, tx db.Tx) error {
				_, err := raw.UnwrapTx(tx).Exec(txCtx, insertEnrollment, uuid.NewV7(), tenantB, freshDigest[:], "prefix", memberB, nil, nil)
				return err
			},
		},
	} {
		writeErr := pools.App.WithinTenantTx(ctx, tenantA, nil, tc.fn)
		requirePGInsufficientPrivilege(t, writeErr, tc.name)
	}

	for _, col := range []string{"id", "tenant_id", "token_sha256", "token_prefix", "environment", "created_by_actor_id", "owner_scope", "expires_at"} {
		writeErr := pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
			_, execErr := raw.UnwrapTx(tx).Exec(txCtx, `UPDATE public.ws_workspace_enrollments SET `+col+` = `+col+` WHERE id = $1`, enrollA)
			return execErr
		})
		requirePGInsufficientPrivilege(t, writeErr, "role_app_tenant updating enrollment "+col)
	}

	// Revoking a credential is idempotent and immediately removes it from active routes.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		revokedCred, changed, revErr := s.RevokeCredential(txCtx, tx, tenantA, credA, now)
		if revErr != nil || !changed || revokedCred.RevokedAt == nil {
			t.Fatalf("RevokeCredential = (%+v, %t, %v), want changed with revoked_at", revokedCred, changed, revErr)
		}
		_, again, againErr := s.RevokeCredential(txCtx, tx, tenantA, credA, now.Add(time.Minute))
		if againErr != nil || again {
			t.Fatalf("repeat RevokeCredential = (%t, %v), want (false, nil)", again, againErr)
		}
		revoked, chkErr := s.CredentialRevoked(txCtx, tx, tenantA, wsA, credA)
		if chkErr != nil || !revoked {
			t.Fatalf("CredentialRevoked after revoke = (%t, %v), want (true, nil)", revoked, chkErr)
		}
		at, timeErr := s.CredentialRevokedAt(txCtx, tx, tenantA, wsA, credA)
		if timeErr != nil || !at.Equal(*revokedCred.RevokedAt) {
			t.Fatalf("original revocation time changed on retry: %v, %v", at, timeErr)
		}
		_, lockErr := s.LockCredential(txCtx, tx, tenantA, credA)
		if lockErr == nil {
			t.Fatal("LockCredential succeeded after revocation")
		}
		routes, routesErr := s.ListActiveSources(txCtx, tx, tenantA, []uuid.UUID{wsA.UUID()})
		if routesErr != nil || len(routes) != 0 {
			t.Fatalf("ListActiveSources after revoke = (%v, %v), want empty", routes, routesErr)
		}
		return nil
	}))

	// Native-session bindings store NULL token_sha256, obey mutual exclusion, and allow at most
	// one active binding per native_session_id; role_admin_rw can revoke only within tenant RLS
	// while token_sha256 remains physically inaccessible.
	nativeSessionA := uuid.NewV7()
	nativeCredA := domain.NewCredentialID()
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		inserted, insErr := s.InsertNativeBindingCredential(txCtx, tx, domain.WorkspaceCredential{
			ID: nativeCredA, TenantID: tenantA, WorkspaceID: wsA,
			Environment: "live", CreatedBy: memberA, CreatedAt: now,
			NativeSessionID: nativeSessionA,
		})
		if insErr != nil {
			return insErr
		}
		if !inserted.IsNativeBinding() || inserted.NativeSessionID != nativeSessionA {
			t.Fatalf("InsertNativeBindingCredential = %+v, want native_session_id=%s", inserted, nativeSessionA)
		}
		var digestIsNull bool
		if scanErr := raw.UnwrapTx(tx).QueryRow(txCtx, `SELECT token_sha256 IS NULL FROM public.ws_workspace_credentials WHERE id = $1`, nativeCredA.UUID()).Scan(&digestIsNull); scanErr != nil {
			return scanErr
		}
		if !digestIsNull {
			t.Fatal("expected native binding token_sha256 IS NULL")
		}
		bySession, byErr := s.GetActiveCredentialByNativeSession(txCtx, tx, tenantA, nativeSessionA)
		if byErr != nil || bySession.ID != nativeCredA {
			t.Fatalf("GetActiveCredentialByNativeSession = (%+v, %v), want %s", bySession, byErr, nativeCredA)
		}
		return nil
	}))

	// role_admin_rw sees zero rows without tenant scope, cannot read token_sha256 or ws_workspaces.name,
	// cannot cross tenants, and can revoke tenantA's native binding inside tenantA RLS scope.
	for _, tbl := range []string{"ws_workspaces", "ws_workspace_credentials"} {
		var count int
		mustSucceed(t, raw.UnwrapGlobalReader(pools.AdminRW).QueryRow(ctx, `SELECT count(id) FROM public.`+tbl).Scan(&count))
		if count != 0 {
			t.Fatalf("bare role_admin_rw saw %d rows in public.%s, want 0", count, tbl)
		}
	}
	var adminRWHasTokenDigest bool
	mustSucceed(t, sqlDB.QueryRowContext(ctx,
		`SELECT has_column_privilege('role_admin_rw', 'public.ws_workspace_credentials', 'token_sha256', 'SELECT')`,
	).Scan(&adminRWHasTokenDigest))
	if adminRWHasTokenDigest {
		t.Fatal("role_admin_rw unexpectedly holds SELECT privilege on public.ws_workspace_credentials.token_sha256")
	}
	requirePGInsufficientPrivilege(
		t,
		pools.AdminRW.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
			var digest []byte
			return raw.UnwrapTx(tx).QueryRow(txCtx, `SELECT token_sha256 FROM public.ws_workspace_credentials LIMIT 1`).Scan(&digest)
		}),
		"role_admin_rw reading ws_workspace_credentials.token_sha256",
	)
	requirePGInsufficientPrivilege(
		t,
		pools.AdminRW.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
			var name string
			return raw.UnwrapTx(tx).QueryRow(txCtx, `SELECT name FROM public.ws_workspaces LIMIT 1`).Scan(&name)
		}),
		"role_admin_rw reading ws_workspaces.name",
	)
	requirePGInsufficientPrivilege(
		t,
		pools.AdminRW.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
			_, execErr := raw.UnwrapTx(tx).Exec(txCtx, `UPDATE public.ws_workspace_credentials SET token_prefix = 'tamper' WHERE id = $1`, nativeCredA.UUID())
			return execErr
		}),
		"role_admin_rw updating ws_workspace_credentials.token_prefix",
	)
	mustSucceed(t, pools.AdminRW.WithinTenantTx(ctx, tenantB, nil, func(txCtx context.Context, tx db.Tx) error {
		revoked, changed, revErr := s.RevokeActiveCredentialByNativeSession(txCtx, tx, tenantA, nativeSessionA, now.Add(time.Second))
		if revErr != nil || changed || !revoked.ID.IsZero() {
			t.Fatalf("role_admin_rw in tenantB unexpectedly revoked tenantA native binding: (%+v, %t, %v)", revoked, changed, revErr)
		}
		return nil
	}))
	mustSucceed(t, pools.AdminRW.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		revoked, changed, revErr := s.RevokeActiveCredentialByNativeSession(txCtx, tx, tenantA, nativeSessionA, now.Add(time.Second))
		if revErr != nil || !changed || revoked.ID != nativeCredA || revoked.RevokedAt == nil {
			t.Fatalf("role_admin_rw RevokeActiveCredentialByNativeSession = (%+v, %t, %v), want revoked %s", revoked, changed, revErr, nativeCredA)
		}
		return nil
	}))

	// role_worker has zero privileges on all workspace tables; role_admin_rw has zero privileges
	// on workspace tables other than its minimal tenant-scoped revocation columns on ws_workspaces
	// and ws_workspace_credentials.
	allTables := slices.Concat(tenantTables, []string{"ws_installation"})
	for _, tbl := range allTables {
		var allowed bool
		mustSucceed(t, sqlDB.QueryRowContext(ctx, `SELECT
			has_any_column_privilege('role_worker', $1, 'SELECT') OR
			has_any_column_privilege('role_worker', $1, 'INSERT') OR
			has_any_column_privilege('role_worker', $1, 'UPDATE') OR
			has_table_privilege('role_worker', $1, 'DELETE')`, "public."+tbl).Scan(&allowed))
		if allowed {
			t.Fatalf("role_worker unexpectedly holds privileges on public.%s", tbl)
		}
	}
	for _, tbl := range []string{"ws_daemon_instances", "ws_workspace_enrollments", "ws_workspace_runtime", "ws_workspace_scripts", "ws_installation"} {
		var allowed bool
		mustSucceed(t, sqlDB.QueryRowContext(ctx, `SELECT
			has_any_column_privilege('role_admin_rw', $1, 'SELECT') OR
			has_any_column_privilege('role_admin_rw', $1, 'INSERT') OR
			has_any_column_privilege('role_admin_rw', $1, 'UPDATE') OR
			has_table_privilege('role_admin_rw', $1, 'DELETE')`, "public."+tbl).Scan(&allowed))
		if allowed {
			t.Fatalf("role_admin_rw unexpectedly holds privileges on public.%s", tbl)
		}
	}
	for _, check := range []struct {
		label string
		sql   string
	}{
		{
			label: "role_admin_rw ws_workspaces write/delete denied",
			sql: `SELECT has_any_column_privilege('role_admin_rw', 'public.ws_workspaces', 'INSERT') OR
				has_any_column_privilege('role_admin_rw', 'public.ws_workspaces', 'UPDATE') OR
				has_table_privilege('role_admin_rw', 'public.ws_workspaces', 'DELETE')`,
		},
		{
			label: "role_admin_rw ws_workspace_credentials insert/delete denied",
			sql: `SELECT has_any_column_privilege('role_admin_rw', 'public.ws_workspace_credentials', 'INSERT') OR
				has_table_privilege('role_admin_rw', 'public.ws_workspace_credentials', 'DELETE')`,
		},
	} {
		var unexpected bool
		mustSucceed(t, sqlDB.QueryRowContext(ctx, check.sql).Scan(&unexpected))
		if unexpected {
			t.Fatalf("%s: unexpectedly granted", check.label)
		}
	}

	// Both read-only roles can see non-secret columns across tenants but not token_sha256.
	verifyReadOnlyTables := func(qCtx context.Context, label string, reader db.GlobalReader) {
		t.Helper()
		for _, q := range []struct {
			sql      string
			minCount int
		}{
			{`SELECT count(*) FROM public.ws_workspaces`, 4},
			{`SELECT count(*) FROM public.ws_workspace_runtime`, 2},
			{`SELECT count(*) FROM public.ws_daemon_instances`, 3},
			{`SELECT count(id) FROM public.ws_workspace_credentials`, 2},
			{`SELECT count(native_session_id) FROM public.ws_workspace_credentials`, 1},
			{`SELECT count(id) FROM public.ws_workspace_enrollments`, 2},
			{`SELECT count(*) FROM public.ws_workspace_scripts`, 1},
			{`SELECT count(*) FROM public.ws_installation`, 1},
		} {
			var count int
			mustSucceed(t, raw.UnwrapGlobalReader(reader).QueryRow(qCtx, q.sql).Scan(&count))
			if count < q.minCount {
				t.Fatalf("%s query %q returned %d, want >= %d", label, q.sql, count, q.minCount)
			}
		}
		var readID uuid.UUID
		mustSucceed(t, raw.UnwrapGlobalReader(reader).QueryRow(qCtx,
			`SELECT id FROM public.ws_workspace_enrollments WHERE environment IS NOT NULL AND token_prefix IS NOT NULL AND expires_at IS NOT NULL AND redeemed_at IS NULL AND workspace_id IS NULL LIMIT 1`,
		).Scan(&readID))
		if readID == uuid.Nil() {
			t.Fatalf("%s returned zero enrollment ID", label)
		}
	}

	verifyReadOnlyTables(ctx, "role_admin_ro", pools.AdminRO)
	var adminSecret []byte
	requirePGInsufficientPrivilege(
		t,
		raw.UnwrapGlobalReader(pools.AdminRO).QueryRow(ctx, `SELECT token_sha256 FROM public.ws_workspace_credentials LIMIT 1`).Scan(&adminSecret),
		"role_admin_ro reading token_sha256",
	)
	var enrollAdminSecret []byte
	requirePGInsufficientPrivilege(
		t,
		raw.UnwrapGlobalReader(pools.AdminRO).QueryRow(ctx, `SELECT token_sha256 FROM public.ws_workspace_enrollments LIMIT 1`).Scan(&enrollAdminSecret),
		"role_admin_ro reading ws_workspace_enrollments.token_sha256",
	)
	for _, tbl := range allTables {
		var writable bool
		mustSucceed(t, sqlDB.QueryRowContext(ctx, `SELECT
			has_any_column_privilege('role_admin_ro', $1, 'INSERT') OR
			has_any_column_privilege('role_admin_ro', $1, 'UPDATE') OR
			has_table_privilege('role_admin_ro', $1, 'DELETE') OR
			has_any_column_privilege('role_system_ro', $1, 'INSERT') OR
			has_any_column_privilege('role_system_ro', $1, 'UPDATE') OR
			has_table_privilege('role_system_ro', $1, 'DELETE')`, "public."+tbl).Scan(&writable))
		if writable {
			t.Fatalf("read-only role unexpectedly holds write privileges on public.%s", tbl)
		}
	}

	mustSucceed(t, pools.Worker.WithinSystemRead(ctx, func(sysCtx context.Context, r db.GlobalReader) error {
		verifyReadOnlyTables(sysCtx, "role_system_ro", r)
		return nil
	}))
	systemSecretErr := pools.Worker.WithinSystemRead(ctx, func(sysCtx context.Context, r db.GlobalReader) error {
		var secret []byte
		return raw.UnwrapGlobalReader(r).QueryRow(sysCtx, `SELECT token_sha256 FROM public.ws_workspace_credentials LIMIT 1`).Scan(&secret)
	})
	requirePGInsufficientPrivilege(t, systemSecretErr, "role_system_ro reading token_sha256")
	enrollSysSecretErr := pools.Worker.WithinSystemRead(ctx, func(sysCtx context.Context, r db.GlobalReader) error {
		var secret []byte
		return raw.UnwrapGlobalReader(r).QueryRow(sysCtx, `SELECT token_sha256 FROM public.ws_workspace_enrollments LIMIT 1`).Scan(&secret)
	})
	requirePGInsufficientPrivilege(t, enrollSysSecretErr, "role_system_ro reading ws_workspace_enrollments.token_sha256")
}

func assertWorkspaceAbsent(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	var relations, functions []string
	mustSucceed(t, conn.QueryRow(t.Context(), `SELECT
		ARRAY(SELECT relname::text FROM pg_class WHERE relnamespace = 'public'::regnamespace AND starts_with(relname, 'ws_')),
		ARRAY(SELECT proname::text FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND starts_with(proname, 'ws_'))`,
	).Scan(&relations, &functions))
	if len(relations)+len(functions) != 0 {
		t.Fatalf("expected an empty workspace schema, found relations %v and functions %v", relations, functions)
	}
}

func assertWorkspaceSchema(t *testing.T, conn *pgx.Conn, tenantTables []string) {
	t.Helper()
	ctx := t.Context()
	want := slices.Concat(tenantTables, []string{"ws_installation"})
	slices.Sort(want)
	var tables []string
	var forced bool
	mustSucceed(t, conn.QueryRow(ctx, `SELECT array_agg(relname::text ORDER BY relname COLLATE "C"),
		bool_and(relkind = 'r' AND relrowsecurity AND relforcerowsecurity)
		FROM pg_class WHERE relnamespace = 'public'::regnamespace AND starts_with(relname, 'ws_')
		AND relkind IN ('r', 'p', 'v', 'm')`).Scan(&tables, &forced))
	if !forced || !slices.Equal(tables, want) {
		t.Fatalf("workspace tables %v, forced RLS=%t, want %v with forced RLS", tables, forced, want)
	}
	var singletonRows int
	mustSucceed(t, conn.QueryRow(ctx, `SELECT count(*) FROM public.ws_installation`).Scan(&singletonRows))
	if singletonRows != 1 {
		t.Fatalf("ws_installation row count = %d, want 1", singletonRows)
	}

	var functions, triggers []string
	mustSucceed(t, conn.QueryRow(ctx, `SELECT
		ARRAY(SELECT proname::text FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND starts_with(proname, 'ws_') ORDER BY 1),
		ARRAY(SELECT tg.tgname::text FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid
			WHERE c.relnamespace = 'public'::regnamespace AND c.relname = ANY($1::text[]) AND NOT tg.tgisinternal ORDER BY 1)`,
		tables,
	).Scan(&functions, &triggers))
	if len(functions)+len(triggers) != 0 {
		t.Fatalf("unexpected workspace functions %v or triggers %v", functions, triggers)
	}

	var indexes []string
	var allValid bool
	mustSucceed(t, conn.QueryRow(ctx, `SELECT array_agg(i.relname::text ORDER BY i.relname COLLATE "C"),
		bool_and(x.indisvalid AND x.indisready)
		FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid
		JOIN pg_class t ON t.oid = x.indrelid
		WHERE t.relnamespace = 'public'::regnamespace AND t.relname = ANY($1::text[])`, tables).Scan(&indexes, &allValid))
	wantIndexes := []string{
		"idx_ws_workspace_enrollments_pending",
		"idx_ws_workspace_enrollments_redeemed",
		"idx_ws_workspaces_tenant_page", "idx_ws_workspaces_user_page",
		"pk_ws_daemon_instances",
		"pk_ws_workspace_runtime",
		"pk_ws_workspace_scripts",
		"uq_ws_daemon_instances_boot",
		"uq_ws_workspace_credentials_active",
		"uq_ws_workspace_credentials_active_native_session",
		"uq_ws_workspace_credentials_token",
		"uq_ws_workspace_enrollments_token",
		"uq_ws_workspaces_tenant_id",
		"ws_installation_pkey",
		"ws_workspace_credentials_pkey",
		"ws_workspace_enrollments_pkey",
		"ws_workspaces_pkey",
	}
	if !allValid || !slices.Equal(indexes, wantIndexes) {
		t.Fatalf("workspace indexes %v (valid=%t), want %v", indexes, allValid, wantIndexes)
	}

	var redundant []string
	mustSucceed(t, conn.QueryRow(ctx, `WITH btree AS (
		SELECT x.indrelid, x.indexrelid, i.relname::text AS name, x.indisunique, x.indisprimary,
		       x.indnkeyatts, x.indnatts, x.indkey::int2[] AS keys, x.indclass::oid[] AS opclasses,
		       x.indcollation::oid[] AS collations, x.indoption::int2[] AS options,
		       pg_get_expr(x.indpred, x.indrelid) AS pred
		FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid
		JOIN pg_class t ON t.oid = x.indrelid
		JOIN pg_am am ON am.oid = i.relam
		WHERE t.relnamespace = 'public'::regnamespace AND t.relname = ANY($1::text[])
		  AND am.amname = 'btree' AND x.indisvalid AND x.indisready
	)
	SELECT ARRAY(
		SELECT a.name || ' covered by ' || b.name
		FROM btree a JOIN btree b
		  ON a.indrelid = b.indrelid AND a.indexrelid <> b.indexrelid
		 AND a.pred IS NOT DISTINCT FROM b.pred
		 AND a.indnkeyatts <= b.indnkeyatts
		 AND a.indnatts = a.indnkeyatts
		 AND a.keys[1:a.indnkeyatts] = b.keys[1:a.indnkeyatts]
		 AND a.opclasses[1:a.indnkeyatts] = b.opclasses[1:a.indnkeyatts]
		 AND a.collations[1:a.indnkeyatts] = b.collations[1:a.indnkeyatts]
		 AND a.options[1:a.indnkeyatts] = b.options[1:a.indnkeyatts]
		 AND NOT a.indisunique AND NOT a.indisprimary
		ORDER BY 1
	)`, tables).Scan(&redundant))
	if len(redundant) != 0 {
		t.Fatalf("redundant workspace B-Tree indexes found: %v", redundant)
	}

	var registrationColumns []string
	mustSucceed(t, conn.QueryRow(ctx, `SELECT array_agg(attname::text ORDER BY attnum) FROM pg_attribute
		WHERE attrelid = 'public.ws_workspaces'::regclass AND attnum > 0 AND NOT attisdropped`).Scan(&registrationColumns))
	if !slices.Equal(registrationColumns, []string{"id", "tenant_id", "name", "registered_at", "lifecycle", "access_revision", "owner_scope", "owner_user_id"}) {
		t.Fatalf("unexpected registration columns: %v", registrationColumns)
	}

	var constraints []string
	var enforced bool
	mustSucceed(t, conn.QueryRow(ctx, `SELECT array_agg(c.conname::text ORDER BY c.conname COLLATE "C"), bool_and(c.convalidated AND c.conenforced)
		FROM pg_constraint c JOIN pg_class t ON t.oid = c.conrelid
		WHERE t.relnamespace = 'public'::regnamespace AND t.relname = ANY($1::text[])
		AND c.contype IN ('c', 'f')`, tables).Scan(&constraints, &enforced))
	wantConstraints := []string{
		"chk_ws_workspace_credentials_id",
		"chk_ws_workspace_credentials_kind",
		"chk_ws_workspace_enrollments_actor",
		"chk_ws_workspace_enrollments_id", "chk_ws_workspace_enrollments_owner_scope",
		"chk_ws_workspace_enrollments_redemption",
		"chk_ws_workspace_enrollments_workspace_id",
		"chk_ws_workspaces_lifecycle", "chk_ws_workspaces_owner_pair", "chk_ws_workspaces_owner_scope",
		"fk_ws_daemon_instances_workspace",
		"fk_ws_workspace_credentials_workspace",
		"fk_ws_workspace_enrollments_workspace",
		"fk_ws_workspace_runtime_workspace",
		"fk_ws_workspace_scripts_workspace",
		"ws_daemon_instances_boot_sequence_check",
		"ws_daemon_instances_instance_id_check",
		"ws_installation_singleton_check",
		"ws_workspace_credentials_environment_check",
		"ws_workspace_credentials_token_prefix_check",
		"ws_workspace_credentials_token_sha256_check",
		"ws_workspace_enrollments_display_name_check",
		"ws_workspace_enrollments_environment_check",
		"ws_workspace_enrollments_token_prefix_check",
		"ws_workspace_enrollments_token_sha256_check",
		"ws_workspace_runtime_connection_generation_check",
		"ws_workspace_runtime_epoch_counter_check",
		"ws_workspace_scripts_base_executor_check",
		"ws_workspace_scripts_description_check",
		"ws_workspace_scripts_name_check",
		"ws_workspace_scripts_script_check",
		"ws_workspaces_name_check",
	}
	if !enforced || !slices.Equal(constraints, wantConstraints) {
		t.Fatalf("workspace constraints %v (enforced=%t), want %v", constraints, enforced, wantConstraints)
	}

	var policies []string
	mustSucceed(t, conn.QueryRow(ctx, `SELECT array_agg(p.policyname::text ORDER BY p.policyname COLLATE "C")
		FROM pg_policies p WHERE p.schemaname = 'public' AND p.tablename = ANY($1::text[])`, tables).Scan(&policies))
	wantPolicies := []string{
		"ws_active_machine_credential",
		"ws_daemon_instances_admin_read",
		"ws_daemon_instances_system_read",
		"ws_daemon_instances_tenant_isolation",
		"ws_installation_read",
		"ws_workspace_credentials_admin_read",
		"ws_workspace_credentials_admin_rw_read",
		"ws_workspace_credentials_admin_rw_update",
		"ws_workspace_credentials_insert",
		"ws_workspace_credentials_read",
		"ws_workspace_credentials_system_read",
		"ws_workspace_credentials_update",
		"ws_workspace_enrollments_admin_read",
		"ws_workspace_enrollments_delete",
		"ws_workspace_enrollments_insert",
		"ws_workspace_enrollments_read",
		"ws_workspace_enrollments_system_read",
		"ws_workspace_enrollments_update",
		"ws_workspace_runtime_admin_read",
		"ws_workspace_runtime_system_read",
		"ws_workspace_runtime_tenant_isolation",
		"ws_workspace_scripts_admin_read",
		"ws_workspace_scripts_system_read",
		"ws_workspace_scripts_tenant_isolation",
		"ws_workspaces_admin_read",
		"ws_workspaces_admin_rw_read",
		"ws_workspaces_system_read",
		"ws_workspaces_tenant_isolation",
	}
	if !slices.Equal(policies, wantPolicies) {
		t.Fatalf("workspace policies %v, want %v", policies, wantPolicies)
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
