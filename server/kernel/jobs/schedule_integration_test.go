package jobs

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/schedule"
)

type dynamicFixture struct {
	service ScheduleService
	scope   ScheduleScope
	pools   dbtest.RolePools
	admin   *pgx.Conn
}

func newDynamicFixture(t *testing.T) dynamicFixture {
	t.Helper()
	dbtest.RequirePostgres(t)
	td := jobsCluster.NewDatabase(t)
	return dynamicFixture{
		service: ScheduleService{Topic: "test.dynamic"},
		scope:   ScheduleScope{TenantID: uuid.NewV7(), ResourceID: uuid.NewV7()},
		pools:   td.OpenRolePools(t), admin: td.OpenSuperuser(t),
	}
}

func (f dynamicFixture) register(t *testing.T, trigger schedule.Trigger, data string) Timer {
	t.Helper()
	var timer Timer
	err := f.pools.App.WithinTenantTx(t.Context(), f.scope.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var addErr error
		timer, addErr = f.service.ScheduleTx(ctx, tx, f.scope, trigger, []byte(data))
		return addErr
	})
	if err != nil {
		t.Fatal(err)
	}
	return timer
}

func (f dynamicFixture) expire(t *testing.T, timer Timer) DueTimer {
	t.Helper()
	var due DueTimer
	due.ScheduleScope, due.ID = f.scope, timer.ID
	err := f.admin.QueryRow(t.Context(), `UPDATE public.sys_dynamic_schedules
		SET trigger_at = now() - interval '1 day', once_at = CASE WHEN cron = '' THEN now() - interval '1 day' END
		WHERE id = $1 RETURNING trigger_at`, timer.ID).Scan(&due.TriggerAt)
	if err != nil {
		t.Fatal(err)
	}
	return due
}

func (f dynamicFixture) fire(ctx context.Context, due DueTimer, handler ScheduleHandler) (bool, error) {
	var fired bool
	err := f.pools.Worker.WithinTenantTx(ctx, due.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var fireErr error
		fired, fireErr = f.service.FireTx(ctx, tx, due, handler)
		return fireErr
	})
	return fired, err
}

func TestDynamicScheduleRiverCommit(t *testing.T) {
	f := newDynamicFixture(t)
	ctx := t.Context()
	client, err := NewEnqueuer(f.pools.Worker)
	if err != nil {
		t.Fatal(err)
	}
	timer := f.register(t, schedule.Trigger{DelaySeconds: new(int64(600))}, "opaque")
	due := f.expire(t, timer)
	fail := errors.New("after transactional enqueue")
	enqueue := func(ctx context.Context, tx db.Tx, event Occurrence) error {
		if !event.OneShot || event.ID != timer.ID || event.Sequence != 1 || string(event.Payload) != "opaque" {
			return errors.New("unexpected occurrence")
		}
		_, insertErr := client.InsertTx(ctx, tx, pgScopedJobArgs{Key: event.ID.String(), TenantID: event.TenantID.String()}, nil)
		if insertErr != nil {
			return insertErr
		}
		return fail
	}
	if fired, fireErr := f.fire(ctx, due, enqueue); fired || !errors.Is(fireErr, fail) {
		t.Fatalf("failed handler fired=%v err=%v", fired, fireErr)
	}
	f.assertRows(t, 1, 0)
	fail = nil
	if fired, fireErr := f.fire(ctx, due, enqueue); !fired || fireErr != nil {
		t.Fatalf("retry fired=%v err=%v", fired, fireErr)
	}
	if fired, fireErr := f.fire(ctx, due, enqueue); fired || fireErr != nil {
		t.Fatalf("duplicate fired=%v err=%v", fired, fireErr)
	}
	f.assertRows(t, 0, 1)
}

func (f dynamicFixture) assertRows(t *testing.T, timers, jobs int) {
	t.Helper()
	var timerCount, jobCount int
	err := f.admin.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM public.sys_dynamic_schedules WHERE tenant_id = $1),
		(SELECT count(*) FROM public.river_job WHERE kind = $2)`, f.scope.TenantID, pgScopedJobArgs{}.Kind()).Scan(&timerCount, &jobCount)
	if err != nil || timerCount != timers || jobCount != jobs {
		t.Fatalf("timer and queue rows: %d %d, want %d %d: %v", timerCount, jobCount, timers, jobs, err)
	}
}

func TestDynamicScheduleDiscoveryScope(t *testing.T) {
	f := newDynamicFixture(t)
	other := f
	other.scope.TenantID = uuid.NewV7()
	rule := schedule.Trigger{Cron: "CRON_TZ=Asia/Shanghai 0 9 * * *"}
	first := f.expire(t, f.register(t, rule, "private"))
	second := other.expire(t, other.register(t, rule, "other"))
	foreignTopic := f
	foreignTopic.service.Topic = "test.other"
	foreignTopic.expire(t, foreignTopic.register(t, rule, "separate"))
	page, err := f.service.ScanDue(t.Context(), f.pools.Worker, nil, 1)
	if err != nil || len(page) != 1 || page[0].ID != first.ID {
		t.Fatalf("discovery first: %v %v", page, err)
	}
	page, err = f.service.ScanDue(t.Context(), f.pools.Worker, &page[0].TimerCursor, 2)
	if err != nil || len(page) != 1 || page[0].ID != second.ID {
		t.Fatalf("discovery seek: %v %v", page, err)
	}
	err = f.pools.Worker.WithinSystemRead(t.Context(), func(ctx context.Context, r db.GlobalReader) error {
		var data []byte
		return raw.UnwrapGlobalReader(r).QueryRow(ctx, `SELECT payload FROM public.sys_dynamic_schedules LIMIT 1`).Scan(&data)
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
		t.Fatalf("metadata reader accessed payload: %v", err)
	}
	for _, bad := range []dynamicFixture{other, foreignTopic} {
		err = bad.pools.App.WithinTenantTx(t.Context(), bad.scope.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
			_, cancelErr := bad.service.CancelTx(ctx, tx, bad.scope, first.ID)
			return cancelErr
		})
		if !errors.Is(err, ErrScheduleMissing) {
			t.Fatalf("cancel outside scope: %v", err)
		}
	}
}

func TestDynamicScheduleTicker(t *testing.T) {
	f := newDynamicFixture(t)
	due := f.expire(t, f.register(t, schedule.Trigger{DelaySeconds: new(int64(3600))}, "before"))
	err := f.pools.App.WithinTenantTx(t.Context(), f.scope.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		data := []byte("after")
		_, editErr := f.service.UpdateTx(ctx, tx, f.scope, due.ID, ScheduleEdit{Payload: &data})
		return editErr
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	reg.DefineQueue("dynamic_test", 1)
	var calls int
	f.service.RegisterIsolatedScan(reg, f.pools.Worker, "dynamic_test", time.Second, time.Minute, 8,
		func(ctx context.Context, key DueTimer) error {
			_, fireErr := f.fire(ctx, key, func(_ context.Context, _ db.Tx, hit Occurrence) error {
				if hit.ID != due.ID || string(hit.Payload) != "after" {
					return errors.New("incorrect route or stale content")
				}
				calls++
				return nil
			})
			return fireErr
		})
	cfg := DefaultWorkerConfig()
	cfg.Schema, cfg.PeriodicSchedulerDisabled, cfg.LeaderElectionDisabled = "private_jobs", true, false
	rc, err := buildRiverConfig(reg, cfg)
	if err != nil || len(rc.PeriodicJobs) != 1 || len(reg.snapshotPeriodicEntries()) != 0 {
		t.Fatalf("unexpected catalog or timer registration: %v", err)
	}
	run := reg.tickerRunners["dynamic."+f.service.Topic].resume
	for range 2 {
		if err = run(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("got %d firings", calls)
	}
}
