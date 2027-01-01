package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func newEnrollmentTestDB(t *testing.T) (*dbtest.TestDatabase, dbtest.RolePools) {
	t.Helper()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	testDB := wsStoreCluster.NewEmptyDatabase(t)

	migConnCfg, err := pgx.ParseConfig(testDB.Migrator)
	mustSucceed(t, err)
	sqlDB := stdlib.OpenDB(*migConnCfg)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	mustSucceed(t, err)
	for _, ver := range []int64{20261225204635, 20261229090000, 20261229180000, 20261229180001, 20261229180002, 20261231093040, 20261231093041} {
		_, applyErr := provider.ApplyVersion(ctx, ver, true)
		mustSucceed(t, applyErr)
	}
	applySessionOnlySchema(t, provider)
	return testDB, testDB.OpenRolePools(t)
}

func applySessionOnlySchema(t *testing.T, provider *goose.Provider) {
	t.Helper()
	for _, ver := range []int64{20261204083201, 20261204083202, 20261231093038, 20261231190735, 20261231190736, 20270101153803, 20270101153804, 20270101153805} {
		_, err := provider.ApplyVersion(t.Context(), ver, true)
		mustSucceed(t, err)
	}
}

func createTestEnrollment(ctx context.Context, pool *db.Pool, tenant, id uuid.UUID) error {
	digest := sha256.Sum256([]byte(id.String()))
	return pool.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
		_, err := New().CreateEnrollment(c, tx, Enrollment{
			ID: id, TenantID: tenant, CreatedByActorID: uuid.NewV7(),
			TokenPrefix: "mc_enr_live_ABCDEF", Environment: "live",
		}, digest[:])
		return err
	})
}

func TestEnrollmentInFlightCapAndBoundedPrune(t *testing.T) {
	t.Parallel()
	testDB, pools := newEnrollmentTestDB(t)
	ctx := t.Context()
	tenant := uuid.NewV7()
	ids := make([]uuid.UUID, maxActiveEnrollments-2)
	for i := range ids {
		ids[i] = uuid.NewV7()
		mustSucceed(t, createTestEnrollment(ctx, pools.App, tenant, ids[i]))
	}

	// Six contenders for two remaining places; another tenant is independent.
	var admitted, exhausted atomic.Int32
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			err := createTestEnrollment(ctx, pools.App, tenant, uuid.NewV7())
			if err == nil {
				admitted.Add(1)
			} else if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindResourceExhausted {
				exhausted.Add(1)
			} else {
				t.Errorf("concurrent issuance: %v", err)
			}
		})
	}
	wg.Wait()
	if admitted.Load() != 2 || exhausted.Load() != 4 {
		t.Fatalf("admitted=%d exhausted=%d, want 2 and 4", admitted.Load(), exhausted.Load())
	}
	mustSucceed(t, createTestEnrollment(ctx, pools.App, uuid.NewV7(), uuid.NewV7()))

	// One cleanup batch covers both expired codes and redeemed receipts.
	admin := testDB.OpenSuperuser(t)
	var ws uuid.UUID
	mustSucceed(t, admin.QueryRow(ctx, `INSERT INTO public.ws_workspaces(id, tenant_id, name, owner_scope) VALUES (uuidv7(), $1, 'box', 'tenant') RETURNING id`, tenant).Scan(&ws))
	_, err := admin.Exec(ctx, `UPDATE public.ws_workspace_enrollments SET expires_at = now() - interval '25 hours' WHERE id = ANY($1::uuid[])`, ids[:30])
	mustSucceed(t, err)
	_, err = admin.Exec(ctx, `UPDATE public.ws_workspace_enrollments SET redeemed_at = now() - interval '25 hours', workspace_id = $2 WHERE id = ANY($1::uuid[])`, ids[30:60], ws)
	mustSucceed(t, err)
	mustSucceed(t, createTestEnrollment(ctx, pools.App, tenant, uuid.NewV7()))
	var remaining int
	mustSucceed(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.ws_workspace_enrollments WHERE id = ANY($1::uuid[])`, ids[:60]).Scan(&remaining))
	if remaining != 60-enrollmentPruneBatchLimit {
		t.Fatalf("remaining stale rows = %d, want %d", remaining, 60-enrollmentPruneBatchLimit)
	}
}

func TestEnrollmentExpiryAndReceiptWindow(t *testing.T) {
	t.Parallel()
	testDB, pools := newEnrollmentTestDB(t)
	ctx := t.Context()
	s := New()
	tenant, expired, used := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ws := public.NewWorkspaceID()
	attempt := uuid.NewV7()
	for _, id := range []uuid.UUID{expired, used} {
		mustSucceed(t, createTestEnrollment(ctx, pools.App, tenant, id))
	}
	admin := testDB.OpenSuperuser(t)
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
		if _, err := s.InsertWorkspace(c, tx, domain.Registration{
			ID: ws, TenantID: tenant, OwnerScope: domain.OwnerScopeTenant, Name: "receipt", CreatedAt: time.Now().UTC(),
			RegistrationAttemptID: &attempt,
		}); err != nil {
			return err
		}
		// Expire the code after the transaction began: transaction-start time is too old.
		_, err := admin.Exec(ctx, `UPDATE public.ws_workspace_enrollments SET expires_at = clock_timestamp() WHERE id = $1`, expired)
		if err != nil {
			return err
		}
		locked, err := s.LockEnrollmentForRedeem(c, tx, tenant, expired)
		if err != nil || locked.Status != EnrollmentStatusExpired {
			t.Fatalf("expected expired at lock time, got %q, %v", locked.Status, err)
		}
		_, err = s.RedeemEnrollment(c, tx, tenant, expired, ws.UUID())
		_ = apperrtest.RequireCode(t, err, public.CodeConflict)
		_, err = s.RedeemEnrollment(c, tx, tenant, used, ws.UUID())
		return err
	}))
	mustSucceed(t, pools.App.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		pending, err := s.GetEnrollment(c, r, tenant, expired)
		if err != nil || pending.Status != EnrollmentStatusExpired || pending.RedeemedAt != nil || pending.WorkspaceID != uuid.Nil() {
			t.Fatalf("expired enrollment = %+v, %v", pending, err)
		}
		receipt, err := s.GetEnrollment(c, r, tenant, used)
		if err != nil || receipt.Status != EnrollmentStatusRedeemed || receipt.WorkspaceID != ws.UUID() {
			t.Fatalf("redeemed enrollment = %+v, %v", receipt, err)
		}
		return nil
	}))
	_, err := admin.Exec(ctx, `UPDATE public.ws_workspace_enrollments SET
		expires_at = now() - interval '25 hours', redeemed_at = redeemed_at - interval '25 hours' WHERE tenant_id = $1`, tenant)
	mustSucceed(t, err)
	mustSucceed(t, pools.App.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		for _, id := range []uuid.UUID{expired, used} {
			_, getErr := s.GetEnrollment(c, r, tenant, id)
			_ = apperrtest.RequireCode(t, getErr, public.CodeNotFound)
		}
		receipt, getErr := s.GetWorkspaceByRegistrationAttempt(c, r, tenant, attempt)
		if getErr != nil || receipt.ID != ws || receipt.RegistrationAttemptID == nil || *receipt.RegistrationAttemptID != attempt {
			t.Fatalf("lost registration after enrollment expiry: %+v, %v", receipt, getErr)
		}
		return nil
	}))
}

func TestDuplicateAttemptPreservesSecondEnrollment(t *testing.T) {
	t.Parallel()
	_, pools := newEnrollmentTestDB(t)
	s := New()
	ctx := t.Context()
	tenant, attempt, first, second := uuid.NewV7(), uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	redeem := func(id uuid.UUID, ws public.WorkspaceID) error {
		mustSucceed(t, createTestEnrollment(ctx, pools.App, tenant, id))
		return pools.App.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
			enrollment, err := s.LockEnrollmentForRedeem(c, tx, tenant, id)
			if err != nil {
				return err
			}
			_, err = s.InsertWorkspace(c, tx, domain.Registration{
				ID: ws, TenantID: tenant, Name: "test", OwnerScope: enrollment.OwnerScope, OwnerUserID: enrollment.CreatedByActorID,
				RegistrationAttemptID: &attempt, CreatedAt: time.Now().UTC(),
			})
			if err != nil {
				return err
			}
			_, err = s.RedeemEnrollment(c, tx, tenant, id, ws.UUID())
			return err
		})
	}
	ws := public.NewWorkspaceID()
	mustSucceed(t, redeem(first, ws))
	_ = apperrtest.RequireCode(t, redeem(second, public.NewWorkspaceID()), public.CodeConflict)
	mustSucceed(t, pools.App.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		pending, err := s.GetEnrollment(c, r, tenant, second)
		if err != nil || pending.Status != EnrollmentStatusPending || pending.RedeemedAt != nil || pending.WorkspaceID != uuid.Nil() {
			t.Fatalf("duplicate attempt consumed enrollment: %+v, %v", pending, err)
		}
		receipt, err := s.GetWorkspaceByRegistrationAttempt(c, r, tenant, attempt)
		if err != nil || receipt.ID != ws {
			t.Fatalf("original receipt changed: %+v, %v", receipt, err)
		}
		return nil
	}))
}
