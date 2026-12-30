package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

var pendingWaitChecker eventbus.WaitStatusCheckerFunc = func(context.Context, domain.EventWaitKey) (eventbus.WaitStatus, error) {
	return eventbus.WaitStatusPending, nil
}

type recordingDelivery struct {
	turncontrol.SystemDelivery
	onDeliver func(store.TurnKey, turncontrol.EventReadyControl)
}

type stalledDelivery struct {
	turncontrol.SystemDelivery
	deadline time.Time
}

type unavailableTenant struct {
	eventbus.EventsTransactor
	tenant uuid.UUID
	block  bool
}

func (r *recordingDelivery) DeliverEventReady(ctx context.Context, key store.TurnKey, ctrl turncontrol.EventReadyControl) error {
	if r.SystemDelivery != nil {
		if err := r.SystemDelivery.DeliverEventReady(ctx, key, ctrl); err != nil {
			return err
		}
	}
	if r.onDeliver != nil {
		r.onDeliver(key, ctrl)
	}
	return nil
}

func (d *stalledDelivery) DeliverEventReady(ctx context.Context, _ store.TurnKey, _ turncontrol.EventReadyControl) error {
	d.deadline, _ = ctx.Deadline()
	<-ctx.Done()
	return ctx.Err()
}

func (p unavailableTenant) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	if tenant != p.tenant {
		return p.EventsTransactor.WithinTenantTx(ctx, tenant, opts, fn)
	}
	if p.block {
		<-ctx.Done()
		return ctx.Err()
	}
	return errors.New("tenant write unavailable")
}

// seedEventTurn returns an open turn. A terminal input closes its own turn to
// publish the completion, so the session reopens for the caller to continue.
func seedEventTurn(ctx context.Context, t *testing.T, env dualTestEnv, tenant uuid.UUID, id public.SessionID, now time.Time, last store.CommitInput) (domain.Session, store.AppendCommitGroupResult) {
	t.Helper()
	var turn domain.Session
	var result store.AppendCommitGroupResult
	if err := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
		if _, err := env.Store.CreateSession(c, tx, store.CreateSessionParams{ID: id, TenantID: tenant, Now: now}); err != nil {
			return err
		}
		var err error
		turn, err = env.Store.BeginTurn(c, tx, store.BeginTurnParams{TenantID: tenant, SessionID: id, Now: now})
		if err != nil {
			return err
		}
		settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
		_, terminal := last.Payload.(domain.CompletedSuccessPayload)
		for i, input := range []store.CommitInput{{Payload: settings}, last} {
			result, err = env.Store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: id, Fence: turn.Fence(), Now: now, Commits: []store.CommitInput{input},
				CloseTurn: terminal && i == 1,
			})
			if err != nil {
				return err
			}
			turn.HeadCommitIndex = result.CommitIndex
		}
		if terminal {
			turn, err = env.Store.BeginTurn(c, tx, store.BeginTurnParams{TenantID: tenant, SessionID: id, Now: now})
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return turn, result
}

func seedPrimaryAwaitSession(ctx context.Context, t *testing.T, env dualTestEnv, tenant uuid.UUID, id public.SessionID, instance string, timeout, now time.Time) (domain.Session, domain.PendingToolCall) {
	t.Helper()
	call := domain.PendingToolCall{InstanceID: instance, CallID: "call_" + instance, Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &timeout}
	turn, _ := seedEventTurn(ctx, t, env, tenant, id, now, store.CommitInput{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}})
	return turn, call
}

func TestDeliveryConservesUnsettledFactsAcrossOutages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := openDualTestEnv(t)
	pool := env.EventPool
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	delivery := turncontrol.NewSystemDeliverer(turns, ignoreWakeup)
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	bus := eventbus.New(pool, nil, delivery, eventbus.Config{Now: clock})
	check := eventbus.NewPrimaryWaitChecker(env.PrimaryPools.Worker, env.Store)
	cfg := eventbus.DeliveryWorkerConfig{Now: clock, DeliverTimeout: 5 * time.Millisecond}
	tenant := uuid.NewV7()
	wait := domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: "retry"}
	key := store.TurnKey{TenantID: tenant, SessionID: wait.SessionID}
	const id = "terminal:retry:exited"
	due := now.Add(time.Hour)
	turn, call := seedPrimaryAwaitSession(ctx, t, env, tenant, wait.SessionID, wait.InstanceID, due, now)
	registerPendingWait(ctx, t, bus, wait, due, id)
	before, _ := fetchListenerMeta(ctx, t, pool, wait, id)
	registerPendingWait(ctx, t, bus, wait, due, id)
	if after, _ := fetchListenerMeta(ctx, t, pool, wait, id); after != before {
		t.Fatal("duplicate registration changed the row version")
	}
	owner := store.TurnControl{Scope: store.ScopeClient, MessageID: "closing", Payload: `{}`}
	if _, err := turns.AdmitControl(ctx, key, "", owner); err != nil {
		t.Fatal(err)
	}
	lease, ok, acquireErr := turns.Acquire(ctx, key)
	if acquireErr != nil || !ok {
		t.Fatalf("acquire: %t %v", ok, acquireErr)
	}
	entry := inspectedControl(t, turns, lease, 0, owner.MessageID)
	if entry.Scope != owner.Scope || entry.Corrupted {
		t.Fatalf("unexpected opening delivery: %+v", entry)
	}
	if _, err := turns.AckAndInspect(ctx, lease, entry, -1); err != nil {
		t.Fatal(err)
	}
	sealed, sealErr := turns.SealForClose(ctx, lease, store.CancelCommand{}, false)
	if sealErr != nil || sealed.MessageID != owner.MessageID || sealed.Scope != owner.Scope || sealed.Cancel != nil || len(sealed.Pending) != 0 {
		t.Fatalf("seal closing owner: %+v %v", sealed, sealErr)
	}
	if r, err := bus.Occur(ctx, eventbus.OccurRequest{
		TenantID: tenant, EventID: id, Payload: jsontext.Value(`{"n":1}`),
	}); err != nil || r.NotifiedListeners != 1 || r.DeferredCount != 1 || r.DeliveredCount != 0 {
		t.Fatalf("publication during close: %+v %v", r, err)
	}
	published, at := fetchListenerMeta(ctx, t, pool, wait, id)
	if at == nil || !at.Equal(now) {
		t.Fatalf("occurrence: %v", at)
	}
	current := store.TurnControl{Scope: sealed.Scope, MessageID: sealed.MessageID}
	if more, err := turns.Finish(ctx, lease, current, store.TurnResult{Clock: 1}); err != nil || more {
		t.Fatalf("finish closing owner: more=%t err=%v", more, err)
	}
	stalled := eventbus.NewDeliveryWorker(pool, nil, &stalledDelivery{}, check, cfg)
	cfg.CheckTimeout = 60 * time.Millisecond
	unreachable := eventbus.NewDeliveryWorker(pool, nil, delivery, eventbus.WaitStatusCheckerFunc(func(c context.Context, _ domain.EventWaitKey) (eventbus.WaitStatus, error) {
		<-c.Done()
		return "", c.Err()
	}), cfg)
	for _, worker := range []*eventbus.DeliveryWorker{stalled, unreachable, stalled} {
		rep, err := worker.SweepListeners(ctx, new(sweep.Cursor[store.EventListenerCursor]))
		if err != nil || rep.Scanned != 1 || rep.PrimaryCheckErrors+rep.OccurredDeliveryErrors != 1 ||
			(rep.PrimaryCheckErrors == 1) != (worker == unreachable) || rep.ListenerUpdateErrors != 0 || rep.OccurredDelivered != 0 {
			t.Fatalf("failed delivery: %+v %v", rep, err)
		}
		requireReady(t, turns, wait)
	}
	// A late immediate hit must preserve the original timestamp too.
	now = now.Add(time.Hour)
	late := domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: "late:hit"}
	seedPrimaryAwaitSession(ctx, t, env, tenant, late.SessionID, late.InstanceID, now.Add(time.Hour), now)
	if after, _ := fetchListenerMeta(ctx, t, pool, wait, id); after != published {
		t.Fatal("delivery failure changed the event row")
	}
	if hit, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{Wait: late, EventIDs: []string{id}, TimeoutAt: now.Add(time.Hour)}); err != nil || !hit.Occurred {
		t.Fatalf("late hit: %+v %v", hit, err)
	}
	published, _ = fetchListenerMeta(ctx, t, pool, late, id)
	now = now.Add(48 * time.Hour)
	cfg = eventbus.DeliveryWorkerConfig{Now: clock}
	worker := eventbus.NewDeliveryWorker(pool, nil, delivery, check, cfg)
	if gc, err := worker.RunGC(ctx, new(sweep.Cursor[store.ExpiredEventCursor])); err != nil || gc.Deleted != 0 || gc.TenantErrors != 0 {
		t.Fatalf("GC while pinned: %+v %v", gc, err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 4 {
		replica := eventbus.NewDeliveryWorker(pool, nil, delivery, check, cfg)
		wg.Go(func() {
			<-start
			rep, err := replica.SweepListeners(ctx, new(sweep.Cursor[store.EventListenerCursor]))
			if err != nil || rep.OccurredDelivered != 2 {
				t.Errorf("replica: %+v %v", rep, err)
			}
		})
	}
	close(start)
	wg.Wait()
	for _, w := range []domain.EventWaitKey{wait, late} {
		requireReady(t, turns, w, turncontrol.EventReadyControl{InstanceID: w.InstanceID, EventID: id})
		if version, stamp := fetchListenerMeta(ctx, t, pool, w, id); version != published || stamp == nil || !stamp.Equal(*at) {
			t.Fatalf("redelivery changed %s: %s %v", w.InstanceID, version, stamp)
		}
	}
	if err := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
		_, err := env.Store.CompleteToolCall(c, tx, store.CompleteToolCallParams{
			TenantID: tenant, SessionID: wait.SessionID, Fence: turn.Fence(), ExpectedCall: call,
			Result: domain.ToolResult{Output: jsontext.Value(`{"status":"occurred"}`)}, Now: now,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rep, err := worker.SweepListeners(ctx, new(sweep.Cursor[store.EventListenerCursor]))
	if err != nil || rep.OccurredCleaned != 1 || countWaitListeners(ctx, t, pool, wait) != 0 || countWaitListeners(ctx, t, pool, late) != 1 {
		t.Fatalf("settlement: %+v %v", rep, err)
	}
}

func TestPendingListenerSetIsIntersectionWithPrimaryWaits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := openDualTestEnv(t)
	pool := env.EventPool
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	delivery := turncontrol.NewSystemDeliverer(turns, ignoreWakeup)
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	bus := eventbus.New(pool, nil, delivery, eventbus.Config{Now: clock})
	tenant := uuid.NewV7()
	var waits []domain.EventWaitKey
	for _, instance := range []string{"active", "settled", "reverted", "absent"} {
		w := domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: instance}
		waits = append(waits, w)
		due := now.Add(time.Minute)
		registerPendingWait(ctx, t, bus, w, due, "terminal:pending:exited")
		if instance == "absent" {
			continue
		}
		turn, call := seedPrimaryAwaitSession(ctx, t, env, tenant, w.SessionID, instance, due, now)
		if instance == "active" {
			continue
		}
		if err := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
			if instance == "reverted" {
				_, err := env.Store.RevertTo(c, tx, store.RevertToParams{TenantID: tenant, SessionID: w.SessionID, Fence: turn.Fence(), TargetCommitIndex: 1, Now: now})
				return err
			}
			_, err := env.Store.CompleteToolCall(c, tx, store.CompleteToolCallParams{
				TenantID: tenant, SessionID: w.SessionID, Fence: turn.Fence(), ExpectedCall: call,
				Result: domain.ToolResult{Output: jsontext.Value(`{"done":true}`)}, Now: now,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Hour)
	offline := eventbus.WaitStatusCheckerFunc(func(context.Context, domain.EventWaitKey) (eventbus.WaitStatus, error) {
		return "", errors.New("primary unavailable")
	})
	for _, tc := range []struct {
		checker         eventbus.WaitStatusChecker
		errors, orphans int
	}{
		{offline, 4, 0},
		{eventbus.NewPrimaryWaitChecker(env.PrimaryPools.Worker, env.Store), 0, 3},
	} {
		worker := eventbus.NewDeliveryWorker(pool, nil, delivery, tc.checker, eventbus.DeliveryWorkerConfig{Now: clock})
		rep, err := worker.SweepListeners(ctx, new(sweep.Cursor[store.EventListenerCursor]))
		if err != nil || rep.Scanned != len(waits) || rep.PrimaryCheckErrors != tc.errors || rep.PendingOrphansCleaned != tc.orphans || rep.OccurredDelivered != 0 {
			t.Fatalf("pending reconciliation: %+v %v", rep, err)
		}
		for _, w := range waits {
			want := int64(1)
			if tc.errors == 0 && w.InstanceID != "active" {
				want = 0
			}
			if got := countWaitListeners(ctx, t, pool, w); got != want {
				t.Fatalf("%s: %d listeners, want %d", w.InstanceID, got, want)
			}
			requireReady(t, turns, w)
		}
	}
}

// An unavailable prefix is still part of the next pass, but cannot displace
// healthy tenants from this one. Each handoff carries the original cutoff.
func TestSweepCoverageAcrossFailedTenants(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := openDualTestEnv(t)
	pool := env.EventPool
	off, live := uuid.NewV7(), uuid.NewV7()
	base := time.Now().UTC().Truncate(time.Microsecond)
	now := base
	clock := func() time.Time { return now }
	const failed, expired, free = 2100, 4200, 5
	seed := func(tenant uuid.UUID, query string, args ...any) {
		t.Helper()
		if err := withRawTenantTx(ctx, pool, tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, query, append([]any{tenant}, args...)...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed(off, `INSERT INTO public.pending_events(tenant_id,event_id,created_at,occurred_at,deadline,payload,listeners)
		SELECT $1, 'terminal:prefix-' || g || ':exited', $2::timestamptz + g * interval '1 millisecond',
			$2::timestamptz, $2::timestamptz + interval '1 day', '{}',
			jsonb_build_object($3::text || ':' || g, jsonb_build_object('created_at',$2::timestamptz,
				'timeout_at',$2::timestamptz + interval '2 hours','occurred_at',$2::timestamptz))
		FROM generate_series(1,$4::int) g`, base.Add(-time.Hour), public.NewSessionID().UUID().String(), failed)
	const empty = `INSERT INTO public.pending_events(tenant_id,event_id,deadline)
		SELECT $1, 'terminal:expired-' || g || ':exited', $2::timestamptz + g * interval '1 millisecond'
		FROM generate_series(1,$3::int) g`
	seed(off, empty, base.Add(-2*time.Hour), expired)
	seed(live, empty, base.Add(-time.Minute), free)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	deliver := turncontrol.NewSystemDeliverer(turns, ignoreWakeup)
	fault := unavailableTenant{EventsTransactor: pool, tenant: off}
	bus := eventbus.New(fault, nil, deliver, eventbus.Config{Now: clock})
	const id = "terminal:fanout:exited"
	tail := make([]domain.EventWaitKey, 24)
	for i := range tail {
		w := domain.EventWaitKey{TenantID: live, SessionID: public.NewSessionID(), InstanceID: fmt.Sprintf("tail-%02d", i)}
		seedPrimaryAwaitSession(ctx, t, env, live, w.SessionID, w.InstanceID, now.Add(time.Hour), now)
		registerPendingWait(ctx, t, bus, w, now.Add(time.Hour), id)
		tail[i] = w
	}
	pub, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: live, EventID: id})
	if err != nil || pub.NotifiedListeners != int64(len(tail)) || pub.DeliveredCount != int(eventbus.DefaultImmediateDeliveryMaxListeners) ||
		pub.DeferredCount+pub.DeliveredCount != len(tail) {
		t.Fatalf("fanout: %+v %v", pub, err)
	}
	primary := eventbus.NewPrimaryWaitChecker(env.PrimaryPools.Worker, env.Store)
	checker := eventbus.WaitStatusCheckerFunc(func(c context.Context, w domain.EventWaitKey) (eventbus.WaitStatus, error) {
		if w.TenantID == off {
			return "", errors.New("primary unavailable")
		}
		return primary.CheckWaitStatus(c, w)
	})
	cfg := eventbus.DeliveryWorkerConfig{Now: clock, ScanBatchSize: 128, GCBatchSize: 256, MaxPagesPerSweep: 4}
	var pos sweep.Cursor[store.EventListenerCursor]
	var gc sweep.Cursor[store.ExpiredEventCursor]
	for delivered, reclaimed := 0, 0; delivered < failed+len(tail) || reclaimed < expired+free; {
		worker := eventbus.NewDeliveryWorker(fault, nil, deliver, checker, cfg)
		if remaining := failed + len(tail) - delivered; remaining > 0 {
			rep, err := worker.SweepListeners(ctx, &pos)
			n := min(remaining, 512)
			if err != nil || rep.Pages != (n+127)/128 || rep.Scanned != n || rep.PrimaryCheckErrors != min(failed-delivered, n) ||
				rep.PrimaryCheckErrors+rep.OccurredDelivered != n || rep.PausedAtCursor != (n < remaining) ||
				(rep.PausedAtCursor && !pos.Cutoff.Equal(base)) {
				t.Fatalf("listener prefix %d: %+v %+v %v", delivered, rep, pos, err)
			}
			delivered += rep.Scanned
		}
		if remaining := expired + free - reclaimed; remaining > 0 {
			rep, err := worker.RunGC(ctx, &gc)
			n := min(remaining, 1024)
			if err != nil || rep.Pages != (n+255)/256 || rep.CandidatesScanned != n || rep.TenantErrors == 0 ||
				rep.Deleted != int64(max(0, reclaimed+n-expired)) || rep.PausedAtCursor != (n < remaining) ||
				(rep.PausedAtCursor && !gc.Cutoff.Equal(base)) {
				t.Fatalf("GC prefix %d: %+v %+v %v", reclaimed, rep, gc, err)
			}
			reclaimed += rep.CandidatesScanned
		}
		now = now.Add(6 * time.Minute)
	}
	for _, w := range tail {
		requireReady(t, turns, w, turncontrol.EventReadyControl{InstanceID: w.InstanceID, EventID: id})
	}
	if err := withRawTenantTx(ctx, pool, off, func(tx pgx.Tx) error {
		var listeners, candidates int
		err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE listeners <> '{}' AND created_at < $1),
			count(*) FILTER (WHERE listeners = '{}' AND deadline <= $2) FROM public.pending_events`,
			base.Add(-50*time.Minute), base).Scan(&listeners, &candidates)
		if listeners != failed || candidates != expired {
			t.Errorf("failed prefix changed: %d listeners, %d candidates", listeners, candidates)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= free; i++ {
		requireEvent(t, bus, live, fmt.Sprintf("terminal:expired-%d:exited", i), false)
	}
}

func TestRelayAcknowledgesOnlyCommittedFacts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := openDualTestEnv(t)
	off, live := uuid.NewV7(), uuid.NewV7()
	tenants := []uuid.UUID{off, off, off, off, off, live}
	intents := make([]domain.CompletionIntent, len(tenants))
	for i, tenant := range tenants {
		_, r := seedEventTurn(ctx, t, env, tenant, public.NewSessionID(), time.Now(), store.CommitInput{
			SourceEventID: uuid.NewV7().String(), Payload: domain.CompletedSuccessPayload{},
		})
		if len(r.CompletionIntents) != 1 {
			t.Fatalf("primary intents: %+v", r.CompletionIntents)
		}
		intents[i] = r.CompletionIntents[0]
	}
	now := time.Now().UTC().Add(time.Minute)
	cfg := eventbus.RelayConfig{ScanBatchSize: 2, MaxPagesPerSweep: 1, Now: func() time.Time { return now }}
	bus := eventbus.New(env.EventPool, nil, nil, eventbus.Config{})
	for _, block := range []bool{true, false} {
		fault := unavailableTenant{EventsTransactor: env.EventPool, tenant: off, block: block}
		if block {
			cfg.SweepBudget = 60 * time.Millisecond
		} else {
			cfg.SweepBudget = 0
		}
		relay := eventbus.NewCompletionRelay(env.PrimaryPools.Worker, env.Store, eventbus.New(fault, nil, nil, eventbus.Config{}), cfg)
		acked := 0
		for range 3 {
			rep, err := relay.SweepPendingIntents(ctx)
			if err != nil || (block && !rep.PausedAtCursor) {
				t.Fatalf("relay: %+v %v", rep, err)
			}
			acked += rep.IntentsAcked
			if block {
				break
			}
			now = now.Add(6 * time.Minute)
		}
		want := 1
		if block {
			want = 0
		}
		if acked != want || pendingIntentCount(ctx, t, env) != int64(len(intents)-want) {
			t.Fatalf("acknowledged %d, want %d with the rest pending", acked, want)
		}
		for _, intent := range intents {
			id := mustCompletionEventID(t, intent.SessionID).String()
			applied := !block && intent.TenantID == live
			ev := requireEvent(t, bus, intent.TenantID, id, applied)
			if applied && !matchesCompletion(&ev, id, intent.Seq, intent.SourceEventID, string(intent.ImmutableResult)) {
				t.Fatalf("acknowledged the wrong fact: %+v", ev)
			}
		}
	}
}

func TestGCAtDeadlinePreservesPinsWatermarksAndFutureFacts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: clock})
	worker := eventbus.NewDeliveryWorker(pool, nil, nil, nil, eventbus.DeliveryWorkerConfig{Now: clock, GCBatchSize: 2})
	a, b := uuid.NewV7(), uuid.NewV7()
	wait := domain.EventWaitKey{TenantID: a, SessionID: public.NewSessionID(), InstanceID: "gc"}
	protected := []string{"terminal:fact:exited", "terminal:placeholder:exited"}
	if r, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait: wait, EventIDs: protected, TimeoutAt: now.Add(time.Hour), EventDeadline: now,
	}); err != nil || r.Occurred {
		t.Fatalf("pending: %+v %v", r, err)
	}
	for _, row := range []struct {
		tenant uuid.UUID
		id     string
		due    time.Time
	}{
		{a, protected[0], now}, {a, "a", now}, {a, "b", now}, {b, "a", now}, {a, "future", now.Add(time.Microsecond)},
	} {
		if _, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: row.tenant, EventID: row.id, Deadline: row.due}); err != nil {
			t.Fatal(err)
		}
	}
	producer := public.NewSessionID()
	if _, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
		TenantID: a, SessionID: producer, Seq: 1, SourceEventID: "expired", Payload: jsontext.Value(`{}`), Deadline: now,
	}); err != nil {
		t.Fatal(err)
	}
	gc := func(deleted, retired int64) {
		t.Helper()
		r, err := worker.RunGC(ctx, new(sweep.Cursor[store.ExpiredEventCursor]))
		if err != nil || r.TenantErrors != 0 || r.PausedAtCursor || r.Deleted != deleted || r.CompletionCleared != retired ||
			r.CandidatesScanned != int(deleted+retired) || (r.CandidatesScanned > 2 && r.Pages < 2) {
			t.Fatalf("GC: %+v %v", r, err)
		}
		requireRetiredCompletion(ctx, t, pool, a, mustCompletionEventID(t, producer).String(), 1)
		ev, found, err := bus.GetEvent(ctx, a, "future")
		if err != nil || !found || ev.EventID != "future" || ev.Deadline == nil || !ev.Deadline.Equal(now.Add(time.Microsecond)) {
			t.Fatalf("future event after GC: %+v found=%t err=%v", ev, found, err)
		}
	}
	gc(3, 1)
	for _, id := range protected {
		requireEvent(t, bus, a, id, true)
	}
	requireRelease(t, bus, wait, 2, protected...)
	requireEvent(t, bus, a, protected[1], false)
	gc(1, 0)
	requireEvent(t, bus, a, protected[0], false)
	gc(0, 0)
}

// An interrupted item after a completed prefix belongs to the next attempt,
// including when it was the first item on a new page.
func TestListenerResumeCoversExactlyTheInterruptedSuffix(t *testing.T) {
	for _, batch := range []int32{1, 3} {
		t.Run(fmt.Sprintf("batch_%d", batch), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := openDualTestEnv(t).EventPool
			bus := eventbus.New(pool, nil, nil, eventbus.Config{})
			wait := domain.EventWaitKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
			const id = "terminal:budget:exited"
			for _, instance := range []string{"a", "b", "c"} {
				wait.InstanceID = instance
				registerPendingWait(ctx, t, bus, wait, time.Now().Add(time.Hour), id)
			}
			if _, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: wait.TenantID, EventID: id}); err != nil {
				t.Fatal(err)
			}
			check := eventbus.WaitStatusCheckerFunc(func(c context.Context, w domain.EventWaitKey) (eventbus.WaitStatus, error) {
				if w.InstanceID == "b" {
					<-c.Done()
					return "", c.Err()
				}
				return eventbus.WaitStatusPending, nil
			})
			turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
			delivery := turncontrol.NewSystemDeliverer(turns, ignoreWakeup)
			cfg := eventbus.DeliveryWorkerConfig{ScanBatchSize: batch, SweepBudget: 300 * time.Millisecond}
			var pos sweep.Cursor[store.EventListenerCursor]
			rep, err := eventbus.NewDeliveryWorker(pool, nil, delivery, check, cfg).SweepListeners(ctx, &pos)
			if err != nil || !rep.PausedAtCursor || rep.PrimaryCheckErrors != 0 || rep.OccurredDelivered != 1 ||
				pos.After == nil || pos.After.Key != wait.SessionID.UUID().String()+":a" {
				t.Fatalf("prefix: %+v %+v %v", rep, pos, err)
			}
			first := turncontrol.EventReadyControl{InstanceID: "a", EventID: id}
			requireReady(t, turns, wait, first)
			rep, err = eventbus.NewDeliveryWorker(pool, nil, delivery, pendingWaitChecker, cfg).SweepListeners(ctx, &pos)
			if err != nil || rep.PausedAtCursor || rep.Scanned != 2 || rep.OccurredDelivered != 2 || pos.After != nil || !pos.Cutoff.IsZero() {
				t.Fatalf("suffix: %+v %+v %v", rep, pos, err)
			}
			requireReady(t, turns, wait, first, turncontrol.EventReadyControl{InstanceID: "b", EventID: id}, turncontrol.EventReadyControl{InstanceID: "c", EventID: id})
		})
	}
}

func TestSlowPrefixLeavesUnsettledWaitsForTheNextPass(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	cutoff := time.Now().UTC().Truncate(time.Microsecond)
	now := cutoff
	clock := func() time.Time { return now }
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: clock})
	const id = "terminal:slow:exited"
	wait := domain.EventWaitKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	for _, instance := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		wait.InstanceID = instance
		registerPendingWait(ctx, t, bus, wait, cutoff.Add(-time.Minute), id)
	}
	version, _ := fetchListenerMeta(ctx, t, pool, wait, id)
	var pos sweep.Cursor[store.EventListenerCursor]
	check := eventbus.WaitStatusCheckerFunc(func(c context.Context, w domain.EventWaitKey) (eventbus.WaitStatus, error) {
		if w == wait {
			return eventbus.WaitStatusResolved, nil
		}
		<-c.Done()
		return "", c.Err()
	})
	worker := eventbus.NewDeliveryWorker(pool, nil, &recordingDelivery{}, check, eventbus.DeliveryWorkerConfig{
		Now: clock, SweepBudget: 90 * time.Millisecond, CheckTimeout: 10 * time.Second,
	})
	for _, instance := range []string{"a", "b", "c", "d", "e", "f"} {
		rep, err := worker.SweepListeners(ctx, &pos)
		if err != nil || !rep.PausedAtCursor || rep.ListenerUpdateErrors != 0 || !pos.Cutoff.Equal(cutoff) ||
			pos.After == nil || pos.After.Key != wait.SessionID.UUID().String()+":"+instance {
			t.Fatalf("slow prefix: %+v %+v %v", rep, pos, err)
		}
		if v, _ := fetchListenerMeta(ctx, t, pool, wait, id); v != version {
			t.Fatal("budget exhaustion changed unresolved listeners")
		}
		now = now.Add(time.Minute)
	}
	rep, err := worker.SweepListeners(ctx, &pos)
	if err != nil || rep.PausedAtCursor || rep.PendingOrphansCleaned != 1 || rep.ListenerUpdateErrors != 0 || countWaitListeners(ctx, t, pool, wait) != 0 {
		t.Fatalf("orphan tail: %+v %v", rep, err)
	}
	rows, next := scanListenerPage(t, pool, store.ScanListenersParams{Now: now})
	if len(rows) != 6 || next != nil {
		t.Fatalf("unsettled prefix: %+v %+v", rows, next)
	}
}

func TestGCResumeUsesContiguousPrefixNotLastDeletion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	a, b := uuid.NewV7(), uuid.NewV7()
	at := time.Now().UTC().Add(-time.Hour)
	bus := eventbus.New(pool, nil, nil, eventbus.Config{})
	for i, tenant := range []uuid.UUID{a, b, a, b} {
		_, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: fmt.Sprintf("gc-%d", i), Deadline: at.Add(time.Duration(i) * time.Second)})
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := eventbus.DeliveryWorkerConfig{SweepBudget: 300 * time.Millisecond}
	var pos sweep.Cursor[store.ExpiredEventCursor]
	blocked := unavailableTenant{EventsTransactor: pool, tenant: b, block: true}
	rep, err := eventbus.NewDeliveryWorker(blocked, nil, nil, nil, cfg).RunGC(ctx, &pos)
	if err != nil || !rep.PausedAtCursor || rep.TenantErrors != 0 || rep.Deleted != 2 || pos.After == nil || pos.After.EventID != "gc-0" {
		t.Fatalf("first GC: %+v %+v %v", rep, pos, err)
	}
	for i, tenant := range []uuid.UUID{a, b, a, b} {
		requireEvent(t, bus, tenant, fmt.Sprintf("gc-%d", i), tenant == b)
	}
	rep, err = eventbus.NewDeliveryWorker(pool, nil, nil, nil, cfg).RunGC(ctx, &pos)
	if err != nil || rep.PausedAtCursor || rep.TenantErrors != 0 || rep.Deleted != 2 || pos.After != nil || !pos.Cutoff.IsZero() {
		t.Fatalf("resumed GC: %+v %+v %v", rep, pos, err)
	}
}

func TestImmediateDeadlinePreservesCompletion(t *testing.T) {
	t.Parallel()
	ctx, pool := t.Context(), openDualTestEnv(t).EventPool
	producer := public.NewSessionID()
	id := mustCompletionEventID(t, producer).String()
	wait := domain.EventWaitKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), InstanceID: "deadline"}
	stall := &stalledDelivery{}
	bus := eventbus.New(pool, nil, stall, eventbus.Config{ImmediateDeliveryBudget: 5 * time.Second})
	registerPendingWait(ctx, t, bus, wait, time.Now().Add(time.Hour), id)
	caller, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	r, err := bus.OccurCompletion(caller, eventbus.OccurCompletionRequest{
		TenantID: wait.TenantID, SessionID: producer, Seq: 1, SourceEventID: "done", Payload: jsontext.Value(`{"ok":true}`),
	})
	limit, _ := caller.Deadline()
	if err != nil || r.NotifiedListeners != 1 || r.DeferredCount != 1 || r.DeliveredCount != 0 ||
		!stall.deadline.Equal(limit) || !errors.Is(caller.Err(), context.DeadlineExceeded) {
		t.Fatalf("deferred publication: %+v %v, deadline=%v want %v", r, err, stall.deadline, limit)
	}
	requireResolvedCompletion(ctx, t, bus, wait, id, 1, "done", `{"ok":true}`)
}

func TestFailedDiscoveryCannotAdvanceCutoff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := openDualTestEnv(t)
	pool := env.EventPool
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(ctx) }()
	lock, err := env.EventsDB.OpenSuperuser(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(context.WithoutCancel(ctx)) }()
	if _, err = lock.Exec(ctx, `LOCK TABLE public.pending_events IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	// Settlement races the first delivery. All addresses for the same wait
	// share one verdict in this attempt; a successor must see settlement.
	status := eventbus.WaitStatusPending
	check := eventbus.WaitStatusCheckerFunc(func(context.Context, domain.EventWaitKey) (eventbus.WaitStatus, error) {
		return status, nil
	})
	deliver := &recordingDelivery{onDeliver: func(store.TurnKey, turncontrol.EventReadyControl) { status = eventbus.WaitStatusResolved }}
	worker := eventbus.NewDeliveryWorker(pool, nil, deliver, check, eventbus.DeliveryWorkerConfig{
		MeterProvider: mp, SweepBudget: 400 * time.Millisecond, ScanBatchSize: 16, MaxPagesPerSweep: 2,
	})
	var pos sweep.Cursor[store.EventListenerCursor]
	var gc sweep.Cursor[store.ExpiredEventCursor]
	if rep, err := worker.SweepListeners(ctx, &pos); err == nil || kerneljobs.IsSnooze(err) || rep.Pages != 0 || rep.PausedAtCursor || pos.After != nil || !pos.Cutoff.IsZero() {
		t.Fatalf("failed discovery: %+v %+v %v", rep, pos, err)
	}
	if rep, err := worker.RunGC(ctx, &gc); err == nil || rep.Pages != 0 || rep.PausedAtCursor || gc.After != nil || !gc.Cutoff.IsZero() {
		t.Fatalf("failed GC: %+v %+v %v", rep, gc, err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	wait := domain.EventWaitKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), InstanceID: "many"}
	ids := make([]string, 64)
	for i := range ids {
		ids[i] = fmt.Sprintf("terminal:t%02d:exited", i)
	}
	bus := eventbus.New(pool, nil, nil, eventbus.Config{})
	registerPendingWait(ctx, t, bus, wait, time.Now().Add(time.Hour), ids...)
	if _, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: wait.TenantID, EventID: ids[0]}); err != nil {
		t.Fatal(err)
	}
	for _, partial := range []bool{true, false} {
		rep, err := worker.SweepListeners(ctx, &pos)
		if err != nil || rep.PausedAtCursor != partial || rep.Scanned != 32 ||
			(partial && (pos.After == nil || pos.After.EventID != ids[31] || rep.OccurredDelivered != 1 || rep.PendingOrphansCleaned != 0)) ||
			(!partial && rep.PendingOrphansCleaned != 32) {
			t.Fatalf("resume: %+v %+v %v", rep, pos, err)
		}
	}
	if n := countWaitListeners(ctx, t, pool, wait); n != 32 {
		t.Fatalf("remaining listeners: %d, want the original prefix", n)
	}
	if rep, err := worker.RunGC(ctx, &gc); err != nil || rep.PausedAtCursor || rep.Deleted != 0 {
		t.Fatalf("recovered GC: %+v %v", rep, err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "agentsession.eventbus.delivery_sweeps" && m.Name != "agentsession.eventbus.gc_runs" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s: expected integer counter, got %T", m.Name, m.Data)
			}
			for _, pt := range sum.DataPoints {
				outcome, _ := pt.Attributes.Value("outcome")
				got[strings.TrimPrefix(m.Name, "agentsession.eventbus.")+":"+outcome.AsString()] += pt.Value
			}
		}
	}
	if !maps.Equal(got, map[string]int64{"delivery_sweeps:error": 1, "delivery_sweeps:yielded": 1, "delivery_sweeps:ok": 1, "gc_runs:error": 1, "gc_runs:ok": 1}) {
		t.Fatalf("discovery outcomes: %v", got)
	}
}

// Run the plans captured from the store with the same RLS and column grants
// used for discovery and tenant mutations.
func TestEventDeliveryWorkerExplainPlans(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := openDualTestEnv(t)
	pool := env.EventPool
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant, session := uuid.NewV7(), public.NewSessionID()
	if err := withRawTenantTx(ctx, pool, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.pending_events(tenant_id,event_id,deadline,created_at,listeners)
			SELECT $1, 'evt-' || g, $2::timestamptz + g * interval '1 second',
				$2::timestamptz + g * interval '1 second',
				CASE WHEN g < 0 THEN '{}'::jsonb ELSE jsonb_build_object($3::text,
					jsonb_build_object('timeout_at',$2::timestamptz + g * interval '1 second','created_at',$2::timestamptz)) END
			FROM generate_series(-2000,2000) g WHERE g <> 0`, tenant, now, session.UUID().String()+":plan")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.EventsDB.OpenSuperuser(t).Exec(ctx, `VACUUM ANALYZE public.pending_events`); err != nil {
		t.Fatal(err)
	}
	traced, trace := tracedPool(t, pool)
	plan := func(index string) {
		t.Helper()
		if !strings.HasPrefix(trace.query.SQL, trace.prefix) {
			t.Fatalf("missing query %s", trace.prefix)
		}
		explain := func(tx pgx.Tx) error {
			var data []byte
			if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON)\n"+trace.query.SQL, trace.query.Args...).Scan(&data); err != nil {
				return err
			}
			assertExplainPlanTree(t, trace.prefix, data, index, 1, 0)
			return nil
		}
		var err error
		if index == "pending_events_pkey" {
			err = withRawTenantTx(ctx, pool, tenant, explain)
		} else {
			err = withRawSystemReadTx(ctx, pool, explain)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	st := store.NewEventStore()
	listeners := store.ScanListenersParams{Now: now.Add(500 * time.Second), Limit: 20}
	expired := store.ScanExpiredEventsParams{Now: now, Limit: 20}
	for _, name := range []string{"First", "After"} {
		trace.prefix = "-- name: ListEventListeners "
		page, next := scanListenerPage(t, traced, listeners)
		if len(page) != 20 || next == nil {
			t.Fatalf("listeners %s: %d, %+v", name, len(page), next)
		}
		listeners.After = next
		plan("idx_pending_events_listeners")
		trace.prefix = "-- name: ListExpiredEvents" + name + " "
		if err := traced.WithinSystemRead(ctx, func(c context.Context, r db.GlobalReader) error {
			page, next, err := st.ScanExpiredEvents(c, r, expired)
			if len(page) != 20 || next == nil {
				t.Errorf("expired %s: %d, %+v", name, len(page), next)
			}
			expired.After = next
			return err
		}); err != nil {
			t.Fatal(err)
		}
		plan("idx_pending_events_deadline")
	}
	trace.prefix = "-- name: GetListenerCompletionSource "
	l := domain.EventListener{TenantID: tenant, ListenerSessionID: session, InstanceID: "plan", EventID: "evt-1"}
	if err := traced.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		_, err := st.ListenerCompletionSource(c, r, l)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	plan("pending_events_pkey")
	if err := withRawTenantTx(ctx, pool, tenant, func(tx pgx.Tx) error {
		var data []byte
		if err := tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON)
			SELECT event_id, listeners -> $3::text FROM public.pending_events
			WHERE tenant_id = $1 AND event_id = $2 AND listeners ? $3::text`,
			tenant, l.EventID, session.UUID().String()+":plan").Scan(&data); err != nil {
			return err
		}
		assertExplainPlanTree(t, "ListenerByInstance", data, "pending_events_pkey", 1, 0)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(traced, st, nil, eventbus.Config{})
	for i, name := range []string{"LockEventListeners", "DeleteEmptyEventPlaceholders"} {
		trace.prefix = "-- name: " + name + " "
		requireRelease(t, bus, l.WaitKey(), 1, fmt.Sprintf("evt-%d", i+1))
		plan("pending_events_pkey")
	}
}
