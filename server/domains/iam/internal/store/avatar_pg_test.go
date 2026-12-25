package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

func TestAvatarMigrationUpDownUpAndRoleGrantsAndRLS(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	testDB := iamStoreCluster.NewDatabase(t)

	// 1. Verify Up -> Down -> Up on 20261221120000_iam_avatars.sql as role_migrator.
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

	assertAvatarColumnPresence(ctx, t, sqlDB, true)

	// Later migrations exist, so the version under test is addressed directly.
	const avatarVersion = 20261221120000
	downRes, err := provider.ApplyVersion(ctx, avatarVersion, false)
	mustSucceed(t, err)
	if downRes == nil || downRes.Source == nil || downRes.Source.Version != avatarVersion {
		t.Fatalf("expected Down to revert version %d, got %+v", int64(avatarVersion), downRes)
	}
	assertAvatarColumnPresence(ctx, t, sqlDB, false)

	upRes, err := provider.Up(ctx)
	mustSucceed(t, err)
	if len(upRes) != 1 || upRes[0].Source == nil || upRes[0].Source.Version != avatarVersion {
		t.Fatalf("expected Up to re-apply version %d, got %+v", int64(avatarVersion), upRes)
	}
	assertAvatarColumnPresence(ctx, t, sqlDB, true)

	// 2. Verify least-privilege role GRANTs, RLS tenant isolation, and tombstone/purge clearing across real PG18 roles.
	pools := testDB.OpenRolePools(t)
	s := New()
	at := time.Now().UTC().Truncate(time.Microsecond)

	userA, userB := public.NewUserID(), public.NewUserID()
	tenantA, tenantB := public.NewTenantID(), public.NewTenantID()

	_, err = s.InsertUserGlobal(ctx, pools.App, public.User{
		ID: userA, Email: userA.String() + "@example.test", DisplayName: "Alice", Handle: "alice-avatar", CreatedAt: at,
	})
	mustSucceed(t, err)
	_, err = s.InsertUserGlobal(ctx, pools.App, public.User{
		ID: userB, Email: userB.String() + "@example.test", DisplayName: "Bob", Handle: "bob-avatar", CreatedAt: at,
	})
	mustSucceed(t, err)

	for _, fx := range []struct {
		tid public.TenantID
		uid public.UserID
	}{{tenantA, userA}, {tenantB, userB}} {
		mustSucceed(t, pools.App.WithinTenantTx(ctx, fx.tid.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
			if _, insertErr := s.InsertTenant(txCtx, tx, public.Tenant{
				ID: fx.tid, Slug: fx.tid.String(), DisplayName: "Team " + fx.tid.String()[:8], CreatedBy: fx.uid, CreatedAt: at,
			}); insertErr != nil {
				return insertErr
			}
			_, memberErr := s.InsertTenantMember(txCtx, tx, public.TenantMember{
				TenantID: fx.tid, UserID: fx.uid, Role: public.RoleOwner, JoinedAt: at,
			})
			return memberErr
		}))
	}

	userAKey := "users/" + userA.String() + "/" + uuid.NewV7().String() + ".webp"
	tenantAKey := "tenants/" + tenantA.String() + "/" + uuid.NewV7().String() + ".webp"
	tenantBKey := "tenants/" + tenantB.String() + "/" + uuid.NewV7().String() + ".webp"

	// role_app_tenant updates own user avatar and own tenant avatar.
	mustSucceed(t, pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		updated, updErr := s.UpdateUserAvatar(txCtx, tx, userA, userAKey, at.Add(time.Second))
		if updErr != nil {
			return updErr
		}
		if updated.AvatarObjectKey != userAKey {
			t.Fatalf("UpdateUserAvatar key = %q, want %q", updated.AvatarObjectKey, userAKey)
		}
		locked, lockErr := s.LockCustomer(txCtx, tx, userA)
		if lockErr != nil {
			return lockErr
		}
		if locked.AvatarObjectKey != userAKey {
			t.Fatalf("LockCustomer key = %q, want %q", locked.AvatarObjectKey, userAKey)
		}
		return nil
	}))

	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		updated, updErr := s.UpdateTenantAvatar(txCtx, tx, tenantA, tenantAKey, at.Add(time.Second))
		if updErr != nil {
			return updErr
		}
		if updated.AvatarObjectKey != tenantAKey {
			t.Fatalf("UpdateTenantAvatar key = %q, want %q", updated.AvatarObjectKey, tenantAKey)
		}
		members, listErr := s.ListTenantMembers(txCtx, tx, tenantA)
		if listErr != nil {
			return listErr
		}
		if len(members) != 1 || members[0].AvatarObjectKey != userAKey {
			t.Fatalf("ListTenantMembers avatar = %+v, want %q", members, userAKey)
		}
		return nil
	}))

	// RLS negative check: role_app_tenant scoped to tenantB MUST NOT read or mutate tenantA's avatar_object_key.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantB.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		_, getErr := s.GetTenantByID(txCtx, tx, tenantA)
		_ = apperrtest.RequireCode(t, getErr, public.CodeTenantNotFound)

		_, updErr := s.UpdateTenantAvatar(txCtx, tx, tenantA, tenantBKey, at.Add(2*time.Second))
		_ = apperrtest.RequireCode(t, updErr, public.CodeTenantNotFound)
		return nil
	}))

	// Verify tenantA's avatar_object_key was completely untouched after the cross-tenant negative attempt.
	mustSucceed(t, pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, userA.UUID(), func(aCtx context.Context) error {
			memberships, listErr := s.ListUserMemberships(aCtx, tx, ListUserMembershipsFilter{UserID: userA, Limit: 10})
			if listErr != nil {
				return listErr
			}
			if len(memberships) != 1 || memberships[0].Tenant.AvatarObjectKey != tenantAKey || memberships[0].Member.AvatarObjectKey != userAKey {
				t.Fatalf("unexpected memberships after RLS negative test: %+v", memberships)
			}
			return nil
		})
	}))

	// role_admin_ro can read avatar_object_key on both iam_users and iam_tenants.
	adminUser, err := s.GetUserByID(ctx, pools.AdminRO, userA)
	mustSucceed(t, err)
	if adminUser.AvatarObjectKey != userAKey {
		t.Fatalf("role_admin_ro GetUserByID avatar = %q, want %q", adminUser.AvatarObjectKey, userAKey)
	}
	adminTenants, err := s.ListTenantsByIDs(ctx, pools.AdminRO, []public.TenantID{tenantA})
	mustSucceed(t, err)
	if len(adminTenants) != 1 || adminTenants[0].AvatarObjectKey != tenantAKey {
		t.Fatalf("role_admin_ro ListTenantsByIDs = %+v, want %q", adminTenants, tenantAKey)
	}

	// role_system_ro (assumed via role_worker WithinSystemRead) can read avatar_object_key on both tables.
	mustSucceed(t, pools.Worker.WithinSystemRead(ctx, func(sysCtx context.Context, r db.GlobalReader) error {
		var uKey, tKey string
		if scanErr := raw.UnwrapGlobalReader(r).QueryRow(sysCtx,
			`SELECT avatar_object_key FROM public.iam_users WHERE id = $1`, userA.UUID(),
		).Scan(&uKey); scanErr != nil {
			return scanErr
		}
		if scanErr := raw.UnwrapGlobalReader(r).QueryRow(sysCtx,
			`SELECT avatar_object_key FROM public.iam_tenants WHERE id = $1`, tenantA.UUID(),
		).Scan(&tKey); scanErr != nil {
			return scanErr
		}
		if uKey != userAKey || tKey != tenantAKey {
			t.Fatalf("role_system_ro keys = (%q, %q), want (%q, %q)", uKey, tKey, userAKey, tenantAKey)
		}
		return nil
	}))

	// role_worker can clear avatar_object_key on iam_tenants when transitioning status to DELETED.
	mustSucceed(t, pools.Worker.WithinTenantTx(ctx, tenantA.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		deleted, delErr := s.UpdateTenantStatus(txCtx, tx, tenantA, public.TenantDeleted, nil, at.Add(3*time.Second))
		if delErr != nil {
			return delErr
		}
		if deleted.Status != public.TenantDeleted || deleted.AvatarObjectKey != "" {
			t.Fatalf("role_worker UpdateTenantStatus(DELETED) = %+v, want empty avatar_object_key", deleted)
		}
		return nil
	}))

	// TombstoneCustomer clears avatar_object_key on iam_users under role_app_tenant.
	mustSucceed(t, pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return s.TombstoneCustomer(txCtx, tx, adminUser, at.Add(4*time.Second))
	}))
	tombstoned, err := s.GetUserByID(ctx, pools.AdminRO, userA)
	mustSucceed(t, err)
	if tombstoned.Status != public.UserDeletedTombstone || tombstoned.AvatarObjectKey != "" {
		t.Fatalf("TombstoneCustomer user = %+v, want DELETED_TOMBSTONE with empty avatar_object_key", tombstoned)
	}
}

func assertAvatarColumnPresence(ctx context.Context, t *testing.T, sqlDB *sql.DB, wantPresent bool) {
	t.Helper()
	for _, table := range []string{"iam_users", "iam_tenants"} {
		var count int
		err := sqlDB.QueryRowContext(ctx, `
SELECT count(*)
FROM information_schema.columns
WHERE table_schema = 'public'
  AND table_name = $1
  AND column_name = 'avatar_object_key'
  AND is_nullable = 'NO'
`, table).Scan(&count)
		mustSucceed(t, err)
		gotPresent := count == 1
		if gotPresent != wantPresent {
			t.Fatalf("table public.%s avatar_object_key present=%v, want %v", table, gotPresent, wantPresent)
		}
	}
}
