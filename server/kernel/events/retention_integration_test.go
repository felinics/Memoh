package events_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

func TestRetentionPurgePostgres18RoleIsolation(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(migCtx context.Context, cfg db.MigrateConfig) error {
			return db.MigrateUp(migCtx, cfg, migrations.FS, ".")
		},
	})
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-90 * 24 * time.Hour)
	expiredAtA := cutoff.Add(-2 * time.Hour)
	expiredAtB := cutoff.Add(-time.Hour)
	freshAt := cutoff.Add(time.Hour)

	evtOldA := uuid.NewV7()
	evtOldB := uuid.NewV7()
	evtFresh := uuid.NewV7()

	err := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, eErr := raw.UnwrapGlobalTx(tx).Exec(
			txCtx,
			`INSERT INTO public.sys_event_inbox (consumer_name, event_id, processed_at)
			 VALUES ('consumer.alpha', $1, $2), ('consumer.beta', $3, $4), ('consumer.alpha', $5, $6)`,
			evtOldA, expiredAtA, evtOldB, expiredAtB, evtFresh, freshAt,
		)
		return eErr
	})
	if err != nil {
		t.Fatalf("seed sys_event_inbox: %v", err)
	}

	// 1. Non-worker roles (role_app_tenant, role_admin_ro, role_admin_rw, role_system_ro) must be denied DELETE on sys_event_inbox.
	for _, tc := range []struct {
		name string
		dsn  string
	}{
		{name: dbtest.RoleAppTenant, dsn: td.App},
		{name: dbtest.RoleAdminRO, dsn: td.AdminRO},
		{name: dbtest.RoleAdminRW, dsn: td.AdminRW},
	} {
		conn, connErr := pgx.Connect(ctx, tc.dsn)
		if connErr != nil {
			t.Fatalf("connect %s: %v", tc.name, connErr)
		}
		_, delErr := conn.Exec(ctx, `DELETE FROM public.sys_event_inbox WHERE event_id = $1`, evtOldA)
		_ = conn.Close(ctx)
		dbtest.AssertSQLState(t, delErr, pgerrcode.InsufficientPrivilege)
	}

	bareWorkerConn, err := pgx.Connect(ctx, td.Worker)
	if err != nil {
		t.Fatalf("connect bare role_worker: %v", err)
	}
	t.Cleanup(func() { _ = bareWorkerConn.Close(context.WithoutCancel(ctx)) })

	sysTx, err := bareWorkerConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin role_system_ro probe tx: %v", err)
	}
	if _, roleErr := sysTx.Exec(ctx, `SET LOCAL ROLE role_system_ro`); roleErr != nil {
		_ = sysTx.Rollback(ctx)
		t.Fatalf("SET LOCAL ROLE role_system_ro: %v", roleErr)
	}
	_, sysDelErr := sysTx.Exec(ctx, `DELETE FROM public.sys_event_inbox WHERE event_id = $1`, evtOldA)
	_ = sysTx.Rollback(ctx)
	dbtest.AssertSQLState(t, sysDelErr, pgerrcode.InsufficientPrivilege)

	// 2. PurgeEventInboxBatch as role_worker in WithinGlobalTx deletes expired rows in bounded batches
	//    while preserving rows at or after cutoff.
	deletedBatch1, err := events.PurgeEventInboxBatch(ctx, pools.Worker, cutoff, 1)
	if err != nil || deletedBatch1 != 1 {
		t.Fatalf("PurgeEventInboxBatch(limit=1) = (%d, %v), want (1, nil)", deletedBatch1, err)
	}
	deletedBatch2, err := events.PurgeEventInboxBatch(ctx, pools.Worker, cutoff, 10)
	if err != nil || deletedBatch2 != 1 {
		t.Fatalf("PurgeEventInboxBatch(limit=10) = (%d, %v), want (1, nil)", deletedBatch2, err)
	}
	deletedAgain, err := events.PurgeEventInboxBatch(ctx, pools.Worker, cutoff, 10)
	if err != nil || deletedAgain != 0 {
		t.Fatalf("third PurgeEventInboxBatch = (%d, %v), want (0, nil)", deletedAgain, err)
	}

	var remainingInbox int
	if cntErr := bareWorkerConn.QueryRow(ctx, `SELECT count(*) FROM public.sys_event_inbox`).Scan(&remainingInbox); cntErr != nil {
		t.Fatalf("count remaining sys_event_inbox: %v", cntErr)
	}
	if remainingInbox != 1 {
		t.Fatalf("remaining sys_event_inbox = %d, want 1 (fresh row preserved)", remainingInbox)
	}
}
