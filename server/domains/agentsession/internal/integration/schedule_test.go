package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	schedules "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/schedule"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/schedule"
)

type scheduleFixture struct {
	ctx    context.Context
	target store.ScheduleTarget
	pools  dbtest.RolePools
	op     *schedules.Service
	st     *store.Store
	admin  *pgx.Conn
}

func newScheduleFixture(t *testing.T) scheduleFixture {
	t.Helper()
	testDB, pools, st := openTestEnv(t)
	owner, tenant, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), owner, tenant, public.PermChatUse)
	id, err := turncontrol.SessionID(tenant, owner, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	err = pools.App.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, createErr := st.CreateSession(ctx, tx, store.CreateSessionParams{
			ID: id, TenantID: tenant, ActorID: &owner, ConversationID: &conversation,
		})
		return createErr
	})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgx.Connect(ctx, testDB.Superuser)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.WithoutCancel(ctx)) })
	return scheduleFixture{
		ctx: ctx, pools: pools, st: st, admin: admin, op: schedules.New(pools.App, st, nil),
		target: store.ScheduleTarget{Tenant: tenant, Session: id, Owner: owner, Conversation: conversation},
	}
}

func (f scheduleFixture) change(t *testing.T, request uuid.UUID, change domain.ScheduleChange) domain.Schedule {
	t.Helper()
	item, err := f.op.ChangeSchedule(f.ctx, f.target.Conversation, request, change)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func newReminder() domain.ScheduleChange {
	return domain.ScheduleChange{
		Action: domain.ScheduleCreate, Description: new("morning report"), Message: new(" original \n"),
		Trigger: &schedule.Trigger{DelaySeconds: new(int64(3600))},
	}
}

func (f scheduleFixture) due(t *testing.T) []store.ScheduleCandidate {
	t.Helper()
	if _, err := f.admin.Exec(f.ctx, `UPDATE public.sys_dynamic_schedules
		SET trigger_at = now() - interval '3 days',
		    once_at = CASE WHEN cron = '' THEN now() - interval '3 days' END
		WHERE scope_id = $1 AND topic = $2 AND trigger_at IS NOT NULL`, f.target.Session.UUID(), store.ScheduleTopic); err != nil {
		t.Fatal(err)
	}
	var keys []store.ScheduleCandidate
	err := f.pools.Worker.WithinTenantRead(f.ctx, f.target.Tenant, func(ctx context.Context, r db.Reader) error {
		var readErr error
		keys, readErr = f.st.DueSchedules(ctx, r, f.target.Tenant, nil)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func (f scheduleFixture) fire(key store.ScheduleCandidate) (bool, error) {
	var fired bool
	err := f.pools.Worker.WithinTenantTx(f.ctx, f.target.Tenant, nil, func(ctx context.Context, tx db.Tx) error {
		var fireErr error
		fired, fireErr = f.st.FireSchedule(ctx, tx, key)
		return fireErr
	})
	return fired, err
}

func (f scheduleFixture) pending(t *testing.T) []store.ScheduleDelivery {
	t.Helper()
	var items []store.ScheduleDelivery
	err := f.pools.Worker.WithinTenantRead(f.ctx, f.target.Tenant, func(ctx context.Context, r db.Reader) error {
		var readErr error
		items, readErr = store.New().PendingScheduleDeliveries(ctx, r, f.target.Tenant, nil)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func TestScheduleReceiptsAndScope(t *testing.T) {
	f := newScheduleFixture(t)
	id, req := uuid.NewV7(), newReminder()
	created := f.change(t, id, req)
	if replay := f.change(t, id, req); replay != created {
		t.Fatal("replayed creation changed the recorded result")
	}
	req.Message = new("different")
	if _, err := f.op.ChangeSchedule(f.ctx, f.target.Conversation, id, req); !errors.Is(err, store.ErrScheduleConflict) {
		t.Fatalf("changed request: %v", err)
	}
	for _, tc := range []struct {
		ctx  context.Context
		deny bool
	}{
		{t.Context(), true},
		{authctxtest.WithCustomer(t.Context(), uuid.NewV7(), f.target.Tenant, public.PermChatUse), false},
		{authctxtest.WithCustomer(t.Context(), f.target.Owner, uuid.NewV7(), public.PermChatUse), false},
		{authctxtest.WithCustomer(t.Context(), f.target.Owner, f.target.Tenant), true},
	} {
		if _, err := f.op.ChangeSchedule(tc.ctx, f.target.Conversation, id, newReminder()); err == nil {
			t.Fatal("unauthorized receipt replay")
		}
		items, listErr := f.op.ListSchedules(tc.ctx, f.target.Conversation, nil, 10)
		if len(items) != 0 || (listErr != nil) != tc.deny {
			t.Fatalf("unauthorized list: %d rows, err=%v", len(items), listErr)
		}
	}
	err := f.pools.App.WithinTenantRead(f.ctx, uuid.NewV7(), func(ctx context.Context, r db.Reader) error {
		items, readErr := f.st.ListSchedules(ctx, r, f.target, nil, 10)
		if len(items) != 0 {
			return errors.New("foreign tenant visible through RLS")
		}
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestScheduleWorkerAuthorization(t *testing.T) {
	f := newScheduleFixture(t)
	item := f.change(t, uuid.NewV7(), newReminder())
	f.due(t)
	timers := jobs.ScheduleService{Topic: store.ScheduleTopic}
	keys, err := timers.ScanDue(f.ctx, f.pools.Worker, nil, 10)
	if err != nil || len(keys) != 1 || keys[0].ID != item.ID {
		t.Fatalf("scan: %+v %v", keys, err)
	}
	w := schedules.Worker{Pool: f.pools.Worker, Reader: f.pools.Worker, Store: f.st}
	if err = w.Visit(f.ctx, keys[0]); err == nil {
		t.Fatal("worker fired without an authorizer")
	}
	denied := errors.New("denied")
	w.Authorize = func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error { return denied }
	if err = w.Visit(f.ctx, keys[0]); !errors.Is(err, denied) || len(f.pending(t)) != 0 {
		t.Fatalf("denied: %v", err)
	}
	w.Authorize = func(_ context.Context, tenant, owner, conversation uuid.UUID) error {
		if tenant != f.target.Tenant || owner != f.target.Owner || conversation != f.target.Conversation {
			return denied
		}
		return nil
	}
	for range 2 {
		if err = w.Visit(f.ctx, keys[0]); err != nil {
			t.Fatal(err)
		}
	}
	if rows := f.pending(t); len(rows) != 1 || rows[0].Message != item.Message {
		t.Fatalf("unexpected submitted input: %+v", rows)
	}
}

func TestScheduleWorkerRetiresRemovedScope(t *testing.T) {
	f := newScheduleFixture(t)
	f.change(t, uuid.NewV7(), newReminder())
	paused := f.change(t, uuid.NewV7(), newReminder())
	f.change(t, uuid.NewV7(), domain.ScheduleChange{ID: paused.ID, Action: domain.ScheduleUpdate, Enabled: new(false)})
	keys := f.due(t)
	if len(keys) != 1 {
		t.Fatalf("due keys: %+v", keys)
	}
	if _, err := f.admin.Exec(f.ctx, `DELETE FROM public.agent_sessions WHERE id = $1`, f.target.Session.UUID()); err != nil {
		t.Fatal(err)
	}
	if fired, err := f.fire(keys[0]); fired || err != nil {
		t.Fatalf("deleted owner: fired=%v err=%v", fired, err)
	}
	var count int
	if err := f.admin.QueryRow(f.ctx, `SELECT count(*) FROM public.sys_dynamic_schedules
		WHERE tenant_id = $1 AND topic = $2 AND scope_id = $3`, f.target.Tenant, store.ScheduleTopic, f.target.Session.UUID()).Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphaned timers=%d err=%v", count, err)
	}
}

func TestScheduleStaleCandidates(t *testing.T) {
	f := newScheduleFixture(t)
	for _, patch := range []domain.ScheduleChange{
		{Action: domain.ScheduleDelete},
		{Action: domain.ScheduleUpdate, Enabled: new(false)},
		{Action: domain.ScheduleUpdate, Trigger: newReminder().Trigger},
	} {
		item := f.change(t, uuid.NewV7(), newReminder())
		keys := f.due(t)
		if len(keys) != 1 || keys[0].ID != item.ID {
			t.Fatalf("unexpected candidates: %+v", keys)
		}
		patch.ID = item.ID
		f.change(t, uuid.NewV7(), patch)
		if fired, err := f.fire(keys[0]); fired || err != nil {
			t.Fatalf("stale scan fired=%v err=%v", fired, err)
		}
	}
	if len(f.pending(t)) != 0 {
		t.Fatal("stale scan left pending deliveries")
	}
}

func TestScheduleExplicitOwnerTarget(t *testing.T) {
	f := newScheduleFixture(t)
	other := uuid.NewV7()
	id, err := turncontrol.SessionID(f.target.Tenant, f.target.Owner, other.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.op.ChangeSchedule(f.ctx, other, uuid.NewV7(), newReminder()); !errors.Is(err, store.ErrScheduleNotFound) {
		t.Fatalf("missing target: %v", err)
	}
	if rows, listErr := f.op.ListSchedules(f.ctx, other, nil, 0); listErr != nil || len(rows) != 0 {
		t.Fatalf("missing target list: %+v %v", rows, listErr)
	}
	err = f.pools.App.WithinTenantTx(f.ctx, f.target.Tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, createErr := f.st.CreateSession(ctx, tx, store.CreateSessionParams{
			ID: id, TenantID: f.target.Tenant, ActorID: &f.target.Owner, ConversationID: &other,
		})
		return createErr
	})
	if err != nil {
		t.Fatal(err)
	}
	item, err := f.op.ChangeSchedule(f.ctx, other, uuid.NewV7(), newReminder())
	if err != nil || item.ConversationID != other || item.CreatedAt.IsZero() {
		t.Fatalf("second target: %+v %v", item, err)
	}
	if _, err = f.op.ChangeSchedule(f.ctx, f.target.Conversation, uuid.NewV7(), domain.ScheduleChange{
		Action: domain.ScheduleDelete, ID: item.ID,
	}); !errors.Is(err, store.ErrScheduleNotFound) {
		t.Fatalf("deleted another conversation's schedule: %v", err)
	}
	if rows, listErr := f.op.ListSchedules(f.ctx, f.target.Conversation, nil, 0); listErr != nil || len(rows) != 0 {
		t.Fatalf("first conversation sees schedule: %+v %v", rows, listErr)
	}
	if rows, listErr := f.op.ListSchedules(f.ctx, other, nil, 0); listErr != nil || len(rows) != 1 || rows[0] != item {
		t.Fatalf("second conversation: %+v %v", rows, listErr)
	}
	f.target.Session, f.target.Conversation = id, other
	keys := f.due(t)
	if len(keys) != 1 || keys[0].Target != f.target {
		t.Fatalf("wrong routing: %+v", keys)
	}
	if fired, fireErr := f.fire(keys[0]); !fired || fireErr != nil {
		t.Fatalf("fired=%v err=%v", fired, fireErr)
	}
	if pending := f.pending(t); len(pending) != 1 || pending[0].Session != id {
		t.Fatalf("wrong destination: %+v", pending)
	}
}

func TestScheduleCrossTenantWritesDenied(t *testing.T) {
	f := newScheduleFixture(t)
	foreign := uuid.NewV7()
	for _, tc := range []struct {
		name string
		pool *db.Pool
		sql  string
	}{
		{"definition", f.pools.App, `INSERT INTO public.agent_session_schedules
			(id, tenant_id, agent_session_id, description, message)
			VALUES (uuidv7(), $1, $2, 'test', 'test')`},
		{"timer", f.pools.App, `INSERT INTO public.sys_dynamic_schedules
			(id, tenant_id, scope_id, topic, cron, once_at, trigger_at, created_at)
			VALUES (uuidv7(), $1, $2, 'test', '', now(), NULL, statement_timestamp())`},
		{"receipt", f.pools.App, `INSERT INTO public.agent_session_schedule_receipts
			(tenant_id, agent_session_id, request_id, intent_digest, result)
			VALUES ($1, $2, uuidv7(), 'test', '{}')`},
		{"delivery", f.pools.Worker, `INSERT INTO public.agent_session_schedule_deliveries
			(tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message)
			VALUES ($1, $2, uuidv7(), 1, 0, now(), 'test', 'test')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := tc.pool.RawPool().Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(f.ctx) }()
			if _, err = tx.Exec(f.ctx, `SELECT set_config('app.tenant_id', $1, true)`, foreign.String()); err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(f.ctx, tc.sql, f.target.Tenant, f.target.Session.UUID())
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
				t.Fatalf("foreign tenant write: got %v, want SQLSTATE 42501", err)
			}
		})
	}
}

func TestScheduleOneShotCommitAndRecovery(t *testing.T) {
	f := newScheduleFixture(t)
	request := uuid.NewV7()
	item := f.change(t, request, newReminder())
	keys := f.due(t)
	if len(keys) != 1 {
		t.Fatalf("got %d due schedules", len(keys))
	}
	abort := errors.New("abort before commit")
	err := f.pools.Worker.WithinTenantTx(f.ctx, f.target.Tenant, nil, func(ctx context.Context, tx db.Tx) error {
		if fired, fireErr := f.st.FireSchedule(ctx, tx, keys[0]); !fired || fireErr != nil {
			return errors.New("expected pending occurrence before rollback")
		}
		return abort
	})
	if !errors.Is(err, abort) || len(f.pending(t)) != 0 {
		t.Fatalf("rollback failed: %v", err)
	}
	var wg sync.WaitGroup
	var results [2]bool
	for i := range results {
		wg.Go(func() {
			fired, fireErr := f.fire(keys[0])
			if fireErr != nil {
				t.Error(fireErr)
			}
			results[i] = fired
		})
	}
	wg.Wait()
	pending := f.pending(t)
	if results[0] == results[1] || len(pending) != 1 || pending[0].Message != *newReminder().Message ||
		pending[0].ID != item.ID || pending[0].Sequence != 1 || pending[0].Session != f.target.Session {
		t.Fatalf("duplicate or lost occurrence: %v %+v", results, pending)
	}
	if f.change(t, request, newReminder()) != item {
		t.Fatal("lost receipt after one-shot retirement")
	}
	if items, listErr := f.op.ListSchedules(f.ctx, f.target.Conversation, nil, 10); listErr != nil || len(items) != 0 {
		t.Fatalf("one-shot reappeared: %+v %v", items, listErr)
	}
}

func TestScheduleCronCatchUpAndDelete(t *testing.T) {
	f := newScheduleFixture(t)
	req := newReminder()
	req.Trigger = &schedule.Trigger{Cron: "CRON_TZ=Asia/Shanghai 0 9 * * *"}
	item := f.change(t, uuid.NewV7(), req)
	for i := range 2 {
		keys := f.due(t)
		if len(keys) != 1 {
			t.Fatalf("got %d candidates", len(keys))
		}
		if _, err := f.admin.Exec(f.ctx, `UPDATE public.agent_sessions SET revert_clock = revert_clock + 1 WHERE id = $1`, f.target.Session.UUID()); err != nil {
			t.Fatal(err)
		}
		if fired, err := f.fire(keys[0]); !fired || err != nil {
			t.Fatalf("due cron fired=%v err=%v", fired, err)
		}
		if fired, err := f.fire(keys[0]); fired || err != nil {
			t.Fatalf("duplicate cron fired=%v err=%v", fired, err)
		}
		if i == 0 {
			f.change(t, uuid.NewV7(), domain.ScheduleChange{Action: domain.ScheduleUpdate, ID: item.ID, Message: new("edited")})
		}
	}
	f.change(t, uuid.NewV7(), domain.ScheduleChange{Action: domain.ScheduleDelete, ID: item.ID})
	pending := f.pending(t)
	if len(pending) != 2 || pending[0].TargetRevertClock != 1 || pending[1].TargetRevertClock != 2 ||
		pending[0].SourceID() == pending[1].SourceID() ||
		pending[0].Message != *req.Message || pending[1].Message != "edited" {
		t.Fatalf("bad delivery snapshots: %+v", pending)
	}
}

func TestSchedulePageBoundaries(t *testing.T) {
	f := newScheduleFixture(t)
	f.st = store.NewWithOptions(store.Options{DefaultPageSize: 1, MaxPageSize: 2})
	f.op = schedules.New(f.pools.App, f.st, nil)
	for range 2 {
		f.change(t, uuid.NewV7(), newReminder())
	}
	first := f.due(t)
	if len(first) != 1 {
		t.Fatalf("first due page: %v", first)
	}
	items, err := f.op.ListSchedules(f.ctx, f.target.Conversation, nil, 0)
	if err != nil || len(items) != 1 || items[0].ID != first[0].ID {
		t.Fatalf("default page: %v %v", items, err)
	}
	cursor := domain.ScheduleCursor{ID: items[0].ID, TriggerAt: items[0].Time.TriggerAt}
	page, err := f.op.ListSchedules(f.ctx, f.target.Conversation, &cursor, 1)
	if err != nil || len(page) != 1 || page[0].ID == items[0].ID {
		t.Fatalf("second list page: %v %v", page, err)
	}
	items = append(items, page...)
	var second []store.ScheduleCandidate
	err = f.pools.Worker.WithinTenantRead(f.ctx, f.target.Tenant, func(ctx context.Context, r db.Reader) error {
		var readErr error
		second, readErr = f.st.DueSchedules(ctx, r, f.target.Tenant, &first[0])
		return readErr
	})
	if err != nil || len(second) != 1 || second[0].ID != items[1].ID {
		t.Fatalf("second due page: %v %v", second, err)
	}
	for _, key := range []store.ScheduleCandidate{first[0], second[0]} {
		if fired, fireErr := f.fire(key); !fired || fireErr != nil {
			t.Fatalf("fire=%v err=%v", fired, fireErr)
		}
	}
	err = f.pools.Worker.WithinTenantRead(f.ctx, f.target.Tenant, func(ctx context.Context, r db.Reader) error {
		var after *store.ScheduleDelivery
		for _, want := range items {
			deliveries, readErr := f.st.PendingScheduleDeliveries(ctx, r, f.target.Tenant, after)
			if readErr != nil || len(deliveries) != 1 || deliveries[0].ID != want.ID {
				return errors.New("lost or repeated pending delivery")
			}
			after = &deliveries[0]
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSchedulePausedPage(t *testing.T) {
	f := newScheduleFixture(t)
	active := f.change(t, uuid.NewV7(), newReminder())
	paused := make([]domain.Schedule, 0, 2)
	for _, seconds := range []int64{7200, 60} {
		req := newReminder()
		req.Trigger.DelaySeconds = &seconds
		item := f.change(t, uuid.NewV7(), req)
		paused = append(paused, f.change(t, uuid.NewV7(), domain.ScheduleChange{
			Action: domain.ScheduleUpdate, ID: item.ID, Enabled: new(false),
		}))
	}
	if paused[0].ID.String() > paused[1].ID.String() {
		paused[0], paused[1] = paused[1], paused[0]
	}
	page, err := f.op.ListSchedules(f.ctx, f.target.Conversation, nil, 2)
	if err != nil || len(page) != 2 || page[0] != active || page[1] != paused[0] {
		t.Fatalf("cross-partition page: %+v %v", page, err)
	}
	for i, want := range paused {
		last := page[0]
		cursor := domain.ScheduleCursor{ID: last.ID, TriggerAt: last.Time.TriggerAt}
		page, err = f.op.ListSchedules(f.ctx, f.target.Conversation, &cursor, 1)
		if err != nil || len(page) != 1 || page[0] != want || !want.Paused() || want.Time.At.IsZero() {
			t.Fatalf("paused page %d: %+v %v", i, page, err)
		}
	}
	if due := f.due(t); len(due) != 1 || due[0].ID != active.ID {
		t.Fatalf("unexpected eligible rows: %+v", due)
	}
}

func TestScheduleOverdueOneShotKeepsRule(t *testing.T) {
	f := newScheduleFixture(t)
	item := f.change(t, uuid.NewV7(), newReminder())
	keys := f.due(t)
	if len(keys) != 1 {
		t.Fatalf("got %d due schedules", len(keys))
	}
	toggle := func(enabled bool) domain.Schedule {
		return f.change(t, uuid.NewV7(), domain.ScheduleChange{
			ID: item.ID, Action: domain.ScheduleUpdate, Enabled: &enabled,
		})
	}
	before := toggle(false)
	resumed := toggle(true)
	again := toggle(false)
	if !before.Paused() || !again.Paused() || !resumed.Time.TriggerAt.After(keys[0].TriggerAt) ||
		before.Time.At != keys[0].TriggerAt || again.Time.At != before.Time.At || resumed.Time.At != before.Time.At {
		t.Fatalf("one-shot rule changed: %+v %+v %+v", before, resumed, again)
	}
	active := toggle(true)
	keys[0].TriggerAt = active.Time.TriggerAt
	if fired, err := f.fire(keys[0]); err != nil || !fired {
		t.Fatalf("resumed timer: %v %v", fired, err)
	}
	if got := f.pending(t); len(got) != 1 || got[0].DueAt != active.Time.TriggerAt {
		t.Fatalf("expected effective due time, got %+v", got)
	}
}

func TestScheduleDueEvenWithoutFutureOccurrence(t *testing.T) {
	f := newScheduleFixture(t)
	item := f.change(t, uuid.NewV7(), newReminder())
	// Model a stored rule whose next wall time cannot be computed anymore.
	key := store.ScheduleCandidate{ID: item.ID, Target: f.target}
	err := f.admin.QueryRow(f.ctx, `UPDATE public.sys_dynamic_schedules
		SET cron = 'CRON_TZ=UTC 0 0 31 FEB *', once_at = NULL, trigger_at = now() - interval '1 minute'
		WHERE id = $1 RETURNING trigger_at`, item.ID).Scan(&key.TriggerAt)
	if err != nil {
		t.Fatal(err)
	}
	if fired, fireErr := f.fire(key); !fired || fireErr != nil {
		t.Fatalf("due occurrence blocked by successor: %v %v", fired, fireErr)
	}
	if fired, fireErr := f.fire(key); fired || fireErr != nil {
		t.Fatalf("repeated due occurrence: %v %v", fired, fireErr)
	}
	rows, err := f.op.ListSchedules(f.ctx, f.target.Conversation, nil, 1)
	if err != nil || len(rows) != 1 || rows[0].Time.TriggerAt != (time.Time{}) || rows[0].Time.Cron == "" || len(f.pending(t)) != 1 {
		t.Fatalf("want paused rule and one delivery, got %+v %v", rows, err)
	}
}

func (f scheduleFixture) seedSchedulePlans(t *testing.T) uuid.UUID {
	t.Helper()
	// Distribute rows across both tenants and resources so a topic-wide scan
	// cannot substitute for either a tenant scan or a single resource lookup.
	_, err := f.admin.Exec(f.ctx, `INSERT INTO public.agent_sessions
		(id, tenant_id, actor_id, conversation_id)
		SELECT uuidv7(), CASE WHEN n < 10 THEN $1::uuid ELSE uuidv7() END, $2, uuidv7()
		FROM generate_series(1, 99) AS n`, f.target.Tenant, f.target.Owner)
	if err != nil {
		t.Fatal(err)
	}
	// Use distinct directories within the same tenant, otherwise a tenant-wide
	// scan would be as selective as a directory lookup.
	_, err = f.admin.Exec(f.ctx, `INSERT INTO public.sys_dynamic_schedules
		(id, tenant_id, scope_id, directory_id, topic, cron, once_at, trigger_at, created_at)
		SELECT uuidv7(), a.tenant_id, a.id, CASE WHEN a.id = $3 THEN a.actor_id ELSE a.id END, $2, '', now() - n * interval '1 second',
		       CASE WHEN n % 9 <> 0 THEN now() - n * interval '1 second' END, now()
		FROM public.agent_sessions a CROSS JOIN generate_series(1, 1000) AS n
		WHERE a.actor_id = $1`, f.target.Owner, store.ScheduleTopic, f.target.Session.UUID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.admin.Exec(f.ctx, `ANALYZE public.sys_dynamic_schedules`); err != nil {
		t.Fatal(err)
	}
	var paused uuid.UUID
	if err = f.admin.QueryRow(f.ctx, `SELECT id FROM public.sys_dynamic_schedules
		WHERE tenant_id = $1 AND scope_id = $2 AND trigger_at IS NULL
		ORDER BY id LIMIT 1`, f.target.Tenant, f.target.Session.UUID()).Scan(&paused); err != nil {
		t.Fatal(err)
	}
	return paused
}

func TestScheduleIndexPlans(t *testing.T) {
	f := newScheduleFixture(t)
	tenant := f.target.Tenant
	paused := f.seedSchedulePlans(t)
	timers := jobs.ScheduleService{Topic: store.ScheduleTopic}
	scope := jobs.ScheduleScope{TenantID: tenant, ResourceID: f.target.Session.UUID()}
	reads, tracer := traceSessionQueries(t, f.pools.Worker)
	err := reads.WithinTenantRead(f.ctx, tenant, func(ctx context.Context, r db.Reader) error {
		_, readErr := timers.Due(ctx, r, tenant, nil, 20)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	f.explain(t, f.pools.Worker, tracer.query, "idx_sys_dynamic_schedules_due")
	reads, tracer = traceSessionQueries(t, f.pools.App)
	err = reads.WithinTenantRead(f.ctx, tenant, func(ctx context.Context, r db.Reader) error {
		_, readErr := timers.List(ctx, r, scope, nil, 20)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	f.explain(t, f.pools.App, tracer.query, "idx_sys_dynamic_schedules_list")
	err = reads.WithinTenantRead(f.ctx, tenant, func(ctx context.Context, r db.Reader) error {
		_, readErr := timers.List(ctx, r, scope, &jobs.TimerCursor{ID: paused}, 20)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	f.explain(t, f.pools.App, tracer.query, "idx_sys_dynamic_schedules_paused")
}

func TestScheduleDirectoryIndexPlans(t *testing.T) {
	f := newScheduleFixture(t)
	paused := f.seedSchedulePlans(t)
	timers := jobs.ScheduleService{Topic: store.ScheduleTopic}
	reads, tracer := traceSessionQueries(t, f.pools.App)
	for _, tc := range []struct {
		cur   *pagination.Cursor
		index string
	}{
		{nil, "idx_sys_dynamic_schedules_directory"},
		{new(pagination.NullableTimeUUIDCursor(nil, paused)), "idx_sys_dynamic_schedules_directory_paused"},
	} {
		err := reads.WithinTenantRead(f.ctx, f.target.Tenant, func(ctx context.Context, r db.Reader) error {
			_, readErr := timers.Directory(ctx, r, f.target.Tenant, f.target.Owner, tc.cur, 20)
			return readErr
		})
		if err != nil {
			t.Fatal(err)
		}
		f.explain(t, f.pools.App, tracer.query, tc.index)
	}
}

func (f scheduleFixture) explain(t *testing.T, pool *db.Pool, query pgx.TraceQueryStartData, index string) {
	t.Helper()
	tx, err := pool.RawPool().Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err = tx.Exec(f.ctx, `SELECT set_config('app.tenant_id', $1, true)`, f.target.Tenant.String()); err != nil {
		t.Fatal(err)
	}
	var plan []byte
	if err = tx.QueryRow(f.ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON)\n"+query.SQL, query.Args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	assertExplainPlanTree(t, index, plan, index, 1, 0)
	assertExplainNoSort(t, index, plan)
	var summary []struct {
		Plan struct {
			Hits  int `json:"Shared Hit Blocks"`
			Reads int `json:"Shared Read Blocks"`
		}
	}
	if err = json.Unmarshal(plan, &summary); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: shared hits=%d reads=%d", index, summary[0].Plan.Hits, summary[0].Plan.Reads)
}

func TestScheduleArchiveMutualExclusion(t *testing.T) {
	f := newScheduleFixture(t)
	setArchived := func(archived bool) error {
		return f.pools.App.WithinTenantTx(f.ctx, f.target.Tenant, nil, func(ctx context.Context, tx db.Tx) error {
			return f.st.SetConversationArchived(ctx, tx, f.target.Tenant, f.target.Owner, f.target.Conversation, f.target.Session, archived, time.Now().UTC())
		})
	}

	// 1. A conversation with an existing schedule cannot be archived.
	created, err := f.op.ChangeSchedule(f.ctx, f.target.Conversation, uuid.NewV7(), newReminder())
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	_ = apperrtest.RequireError(t, setArchived(true), apperr.KindPrecondition, public.CodeScheduleArchiveConflict)

	// Even a paused schedule blocks archiving until deleted.
	if _, err = f.op.ChangeSchedule(f.ctx, f.target.Conversation, uuid.NewV7(), domain.ScheduleChange{
		Action: domain.ScheduleUpdate, ID: created.ID, Enabled: new(false),
	}); err != nil {
		t.Fatalf("pause schedule: %v", err)
	}
	_ = apperrtest.RequireError(t, setArchived(true), apperr.KindPrecondition, public.CodeScheduleArchiveConflict)

	// Deleting the last schedule allows archiving.
	if _, err = f.op.ChangeSchedule(f.ctx, f.target.Conversation, uuid.NewV7(), domain.ScheduleChange{
		Action: domain.ScheduleDelete, ID: created.ID,
	}); err != nil {
		t.Fatalf("delete schedule: %v", err)
	}
	if err = setArchived(true); err != nil {
		t.Fatalf("archive after deleting schedules: %v", err)
	}

	// 2. An archived conversation cannot create a schedule.
	_, err = f.op.ChangeSchedule(f.ctx, f.target.Conversation, uuid.NewV7(), newReminder())
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeScheduleArchiveConflict)

	// Unarchiving allows creating schedules again.
	if err = setArchived(false); err != nil {
		t.Fatalf("unarchive: %v", err)
	}
	if _, err = f.op.ChangeSchedule(f.ctx, f.target.Conversation, uuid.NewV7(), newReminder()); err != nil {
		t.Fatalf("create schedule after unarchive: %v", err)
	}
}
