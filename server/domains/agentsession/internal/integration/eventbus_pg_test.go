package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func ignoreWakeup(context.Context, domain.WakeupRequest) error { return nil }

func countWaitListeners(ctx context.Context, t *testing.T, pool *db.Pool, wait domain.EventWaitKey) int64 {
	t.Helper()
	var count int64
	if err := withRawTenantTx(ctx, pool, wait.TenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.pending_events WHERE listeners ? $1`,
			wait.SessionID.UUID().String()+":"+wait.InstanceID).Scan(&count)
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

func fetchListenerMeta(ctx context.Context, t *testing.T, pool *db.Pool, wait domain.EventWaitKey, id string) (string, *time.Time) {
	t.Helper()
	var version string
	var occurred *time.Time
	if err := withRawTenantTx(ctx, pool, wait.TenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT xmin::text, (listeners->$2::text->>'occurred_at')::timestamptz
			FROM public.pending_events WHERE event_id = $1 AND listeners ? $2`, id,
			wait.SessionID.UUID().String()+":"+wait.InstanceID).Scan(&version, &occurred)
	}); err != nil {
		t.Fatalf("listener %s on %s: %v", wait.InstanceID, id, err)
	}
	return version, occurred
}

func requireEvent(t *testing.T, bus *eventbus.AgentEventBus, tenant uuid.UUID, id string, exists bool) domain.DynamicEvent {
	t.Helper()
	ev, ok, err := bus.GetEvent(t.Context(), tenant, id)
	if err != nil || ok != exists || (ok && ev.EventID != id) {
		t.Fatalf("event %s: %+v, found=%t want %t, err=%v", id, ev, ok, exists, err)
	}
	return ev
}

func requireRelease(t *testing.T, bus *eventbus.AgentEventBus, wait domain.EventWaitKey, n int64, ids ...string) {
	t.Helper()
	if got, err := bus.DeleteWaitListeners(t.Context(), wait, ids); err != nil || got != n {
		t.Fatalf("release %s on %v: %d, want %d, err=%v", wait.InstanceID, ids, got, n, err)
	}
}

func matchesCompletion(ev *domain.DynamicEvent, id string, seq int64, source, payload string) bool {
	return ev != nil && ev.EventID == id && ev.Occurred() && ev.CompletionSeq != nil && *ev.CompletionSeq == seq &&
		ev.CompletionSourceID == source && domain.JSONValuesEqualLossless(ev.Payload, jsontext.Value(payload))
}

func requireResolvedCompletion(ctx context.Context, t *testing.T, bus *eventbus.AgentEventBus, wait domain.EventWaitKey, id string, seq int64, source, payload string) {
	t.Helper()
	ev, ok, err := bus.ResolveWaitEvent(ctx, eventbus.ResolveWaitEventRequest{Wait: wait, EventID: id, CompletionSourceID: source})
	if err != nil || !ok || !matchesCompletion(&ev, id, seq, source, payload) {
		t.Fatalf("resolve %s = (%+v, %t, %v), want %s at sequence %d", wait.InstanceID, ev, ok, err, source, seq)
	}
}

func requireReady(t *testing.T, turns *store.TurnStore, wait domain.EventWaitKey, want ...turncontrol.EventReadyControl) {
	t.Helper()
	snap, err := turns.Inspect(t.Context(), store.TurnKey{TenantID: wait.TenantID, SessionID: wait.SessionID})
	if err != nil || len(snap.Pending) != len(want) {
		t.Fatalf("pending for %+v: %+v, want %+v, err=%v", wait, snap.Pending, want, err)
	}
	got := make([]turncontrol.EventReadyControl, 0, len(snap.Pending))
	for i, raw := range snap.Pending {
		sc, ok, err := turncontrol.DecodeSystemControl(raw)
		if err != nil || !ok || sc.Kind != turncontrol.SystemKindEventReady || sc.EventReady == nil {
			t.Fatalf("control %d: %+v, err=%v", i, sc, err)
		}
		got = append(got, *sc.EventReady)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ready for %+v: %+v, want %+v", wait, got, want)
	}
}

func TestPublicPublicationIsFirstWriterPerTenant(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := openDualTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	cfg := agentsession.DefaultWakeupConfig()
	mod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		Pool: env.PrimaryPools.Worker, AgentEventsPool: env.EventPool, Redis: client,
		Worker: true, WakeupConfig: cfg, WakeupEnqueuer: newRiverQueue(t, env, cfg),
	})
	t.Cleanup(func() { _ = mod.Close() })
	pub := mod.EventPublisher()
	if pub == nil {
		t.Fatal("missing public publisher")
	}
	bus := eventbus.New(env.EventPool, nil, nil, eventbus.Config{})
	a := domain.EventWaitKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), InstanceID: "shared"}
	b := a
	b.TenantID = uuid.NewV7()
	if _, err := pub.Occur(ctx, eventbuspub.OccurRequest{
		TenantID: a.TenantID, EventID: mustCompletionEventID(t, a.SessionID), Payload: jsontext.Value(`{}`),
	}); !errors.Is(err, eventbuspub.ErrUnsupportedEventKind) {
		t.Fatalf("external completion: %v", err)
	}
	id := mustTerminalEventID(t, "shared")
	registerPendingWait(ctx, t, bus, b, time.Now().Add(time.Hour), id.String())
	for i, wait := range []domain.EventWaitKey{a, b} {
		payload := jsontext.Value(fmt.Sprintf(`{"owner":%d}`, i))
		if i == 1 {
			r, err := bus.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{Wait: b, EventIDs: []string{id.String()}, RequireListeners: true})
			if err != nil || r.Occurred {
				t.Fatalf("foreign publication visible: %+v %v", r, err)
			}
			requireReady(t, turns, b)
		}
		for j, body := range []jsontext.Value{payload, jsontext.Value(`{"overwrite":true}`)} {
			r, err := pub.Occur(ctx, eventbuspub.OccurRequest{TenantID: wait.TenantID, EventID: id, Payload: body})
			if err != nil || r.AlreadyOccurred != (j != 0) {
				t.Fatalf("publish %+v: %+v %v", wait, r, err)
			}
		}
	}
	for i, wait := range []domain.EventWaitKey{a, b} {
		ev := requireEvent(t, bus, wait.TenantID, id.String(), true)
		if !domain.JSONValuesEqualLossless(ev.Payload, jsontext.Value(fmt.Sprintf(`{"owner":%d}`, i))) {
			t.Fatalf("tenant %d stored %s", i, ev.Payload)
		}
	}
	requireReady(t, turns, a)
	requireReady(t, turns, b, turncontrol.EventReadyControl{InstanceID: b.InstanceID, EventID: id.String()})
}

// A completion advances a contiguous prefix. A wait that bound before retirement
// keeps the same fact whether it registered before or after publication.
func TestCompletionPrefixAndBinding(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: clock})
	tenant, producer := uuid.NewV7(), public.NewSessionID()
	id := mustCompletionEventID(t, producer).String()
	early := domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: "early"}
	late, fresh := early, early
	late.InstanceID, fresh.InstanceID = "late", "fresh"
	due := now.Add(time.Hour)
	first := eventbus.OccurCompletionRequest{TenantID: tenant, SessionID: producer, Seq: 1, SourceEventID: "A", Payload: jsontext.Value(`{"n":1}`)}
	reset := eventbus.ResetCompletionRequest{TenantID: tenant, SessionID: producer, Seq: 2}
	if _, err := bus.ResetCompletion(ctx, reset); !errors.Is(err, store.ErrCompletionSequenceGap) {
		t.Fatalf("reset across gap: %v", err)
	}
	requireEvent(t, bus, tenant, id, false)
	registerPendingWait(ctx, t, bus, early, due, id)
	apply := func(req eventbus.OccurCompletionRequest, status store.CompletionApplyStatus, seq, notified int64) {
		t.Helper()
		r, err := bus.OccurCompletion(ctx, req)
		if err != nil || r.Status != status || r.AppliedSeq != seq || r.NotifiedListeners != notified {
			t.Fatalf("completion %s: %+v %v, want %s at %d with %d newly bound", req.SourceEventID, r, err, status, seq, notified)
		}
	}
	apply(first, store.CompletionApplyApplied, 1, 1)
	apply(first, store.CompletionApplyAlreadyApplied, 1, 0)
	second := first
	second.SourceEventID, second.Payload = "B", jsontext.Value(`{"n":3}`)
	for seq, want := range map[int64]error{1: store.ErrCompletionSequenceConflict, 2: store.ErrCompletionProtocolViolation} {
		second.Seq = seq
		if _, err := bus.OccurCompletion(ctx, second); !errors.Is(err, want) {
			t.Fatalf("completion %d without reset: %v, want %v", seq, err, want)
		}
	}
	bound := func(wait domain.EventWaitKey, minSeq int64) {
		t.Helper()
		minimum := map[string]int64{id: minSeq}
		check := func(r domain.EventResolution, err error) {
			t.Helper()
			if err != nil || !r.Occurred || !matchesCompletion(r.Event, id, 1, "A", `{"n":1}`) {
				t.Fatalf("%s at watermark %d: %+v %v", wait.InstanceID, minSeq, r.Event, err)
			}
		}
		check(bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{Wait: wait, EventIDs: []string{id}, TimeoutAt: due, CompletionMinSeq: minimum}))
		check(bus.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{Wait: wait, EventIDs: []string{id}, RequireListeners: true, CompletionMinSeq: minimum}))
		requireResolvedCompletion(ctx, t, bus, wait, id, 1, "A", `{"n":1}`)
	}
	bound(late, 1)
	bound(late, 1)
	next := eventbus.RegisterAndReadRequest{Wait: fresh, EventIDs: []string{id}, TimeoutAt: due, CompletionMinSeq: map[string]int64{id: 2}}
	if _, err := bus.RegisterAndRead(ctx, next); !errors.Is(err, store.ErrProjectionBehind) || countWaitListeners(ctx, t, pool, fresh) != 0 {
		t.Fatalf("stale registration: %v", err)
	}
	if _, err := bus.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{
		Wait: fresh, EventIDs: next.EventIDs, CompletionMinSeq: next.CompletionMinSeq,
	}); !errors.Is(err, store.ErrProjectionBehind) {
		t.Fatalf("stale timeout verdict: %v", err)
	}
	if r, err := bus.ResetCompletion(ctx, reset); err != nil || r.Status != store.CompletionApplyApplied || r.AppliedSeq != 2 {
		t.Fatalf("reset: %+v %v", r, err)
	}
	requireRetiredCompletion(ctx, t, pool, tenant, id, 2, "1")
	bound(early, 2)
	bound(late, 2)
	if r, err := bus.RegisterAndRead(ctx, next); err != nil || r.Occurred {
		t.Fatalf("new cycle: %+v %v", r, err)
	}
	if r, err := bus.ResetCompletion(ctx, reset); err != nil || r.Status != store.CompletionApplyAlreadyApplied || r.AppliedSeq != 2 {
		t.Fatalf("replayed reset: %+v %v", r, err)
	}
	second.Seq, second.Deadline = 3, now.Add(time.Minute)
	apply(second, store.CompletionApplyApplied, 3, 1)
	apply(first, store.CompletionApplyStale, 3, 0)
	current := requireEvent(t, bus, tenant, id, true)
	if !matchesCompletion(&current, id, 3, "B", `{"n":3}`) {
		t.Fatalf("stale replay changed current fact: %+v", current)
	}
	if _, ok, err := bus.ResolveWaitEvent(ctx, eventbus.ResolveWaitEventRequest{Wait: fresh, EventID: id, CompletionSourceID: "A"}); err != nil || ok {
		t.Fatalf("new wait matched retired source: %t %v", ok, err)
	}
	requireResolvedCompletion(ctx, t, bus, fresh, id, 3, "B", `{"n":3}`)
	requireRelease(t, bus, early, 1, id, id)
	bound(late, 3)
	now = second.Deadline
	worker := eventbus.NewDeliveryWorker(pool, nil, nil, nil, eventbus.DeliveryWorkerConfig{Now: clock})
	if r, err := worker.RunGC(ctx, new(sweep.Cursor[store.ExpiredEventCursor])); err != nil || r.CandidatesScanned != 1 || r.CompletionCleared != 1 || r.TenantErrors != 0 {
		t.Fatalf("retirement: %+v %v", r, err)
	}
	apply(second, store.CompletionApplyStale, 3, 0)
	requireRetiredCompletion(ctx, t, pool, tenant, id, 3, "1", "3")
	requireResolvedCompletion(ctx, t, bus, fresh, id, 3, "B", `{"n":3}`)
	requireRelease(t, bus, fresh, 1, id)
	requireRetiredCompletion(ctx, t, pool, tenant, id, 3, "1")
	requireRelease(t, bus, late, 1, id)
	requireRetiredCompletion(ctx, t, pool, tenant, id, 3)
}

func TestOccurrenceRetentionAndReuse(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	now := time.Now().UTC().Truncate(time.Microsecond)
	bus := eventbus.New(pool, nil, turncontrol.NewSystemDeliverer(turns, ignoreWakeup), eventbus.Config{Now: func() time.Time { return now }})
	const id = "terminal:retention:exited"
	tenant := uuid.NewV7()
	wait := func(instance string, timeout time.Time) eventbus.RegisterAndReadRequest {
		return eventbus.RegisterAndReadRequest{
			Wait:     domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: instance},
			EventIDs: []string{id}, TimeoutAt: timeout,
		}
	}
	early := wait("early", now.Add(71*time.Hour))
	early.EventDeadline = now.Add(72 * time.Hour)
	if r, err := bus.RegisterAndRead(ctx, early); err != nil || r.Occurred {
		t.Fatalf("pending: %+v %v", r, err)
	}
	if ev := requireEvent(t, bus, tenant, id, true); ev.Deadline == nil || !ev.Deadline.Equal(early.EventDeadline) {
		t.Fatalf("pending deadline: %+v", ev)
	}
	now = now.Add(10 * time.Minute)
	at, expiry := now, now.Add(24*time.Hour)
	payload := jsontext.Value(`{"exit_code":0}`)
	original := func(ev *domain.DynamicEvent) bool {
		return ev != nil && ev.Occurred() && ev.OccurredAt.Equal(at) && ev.Deadline != nil && ev.Deadline.Equal(expiry) && domain.JSONValuesEqualLossless(ev.Payload, payload)
	}
	if r, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: id, Payload: payload}); err != nil || r.AlreadyOccurred || !original(&r.Event) {
		t.Fatalf("first occurrence: %+v %v", r, err)
	}
	now = expiry.Add(-time.Microsecond)
	reuse := eventbus.OccurRequest{TenantID: tenant, EventID: id, Payload: jsontext.Value(`{"exit_code":77}`), Deadline: now.Add(96 * time.Hour)}
	if r, err := bus.Occur(ctx, reuse); err != nil || !r.AlreadyOccurred || !original(&r.Event) {
		t.Fatalf("duplicate changed occurrence: %+v %v", r, err)
	}
	late := wait("late", now.Add(48*time.Hour))
	hit := func() {
		t.Helper()
		if r, err := bus.RegisterAndRead(ctx, late); err != nil || !r.Occurred || !original(r.Event) {
			t.Fatalf("immediate hit at %s: %+v %v", now, r.Event, err)
		}
	}
	hit()
	fresh := wait("fresh", expiry.Add(time.Hour))
	for _, old := range []eventbus.RegisterAndReadRequest{early, late} {
		now = expiry
		if old.Wait == late.Wait {
			now = now.Add(time.Microsecond)
			if err := pool.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
				r, err := store.NewEventStore().ReclaimExpiredEventsByIDs(c, tx, tenant, old.EventIDs, now)
				if r.Total() != 0 {
					t.Errorf("GC reclaimed a pinned event: %+v", r)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			hit()
		}
		if _, err := bus.Occur(ctx, reuse); !errors.Is(err, store.ErrEventStillInUse) {
			t.Fatalf("reuse while pinned: %v", err)
		}
		if _, err := bus.RegisterAndRead(ctx, fresh); !errors.Is(err, store.ErrEventStillInUse) || countWaitListeners(ctx, t, pool, fresh.Wait) != 0 {
			t.Fatalf("new wait while pinned: %v", err)
		}
		for _, w := range []domain.EventWaitKey{old.Wait, fresh.Wait} {
			bound := w == old.Wait
			ev, ok, err := bus.ResolveWaitEvent(ctx, eventbus.ResolveWaitEventRequest{Wait: w, EventID: id})
			if err != nil || ok != bound || (bound && !original(&ev)) {
				t.Fatalf("expired occurrence for %s: %+v %t %v", w.InstanceID, ev, ok, err)
			}
			r, err := bus.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{Wait: w, EventIDs: old.EventIDs, RequireListeners: true})
			if (bound && (err != nil || !r.Occurred || !original(r.Event))) || (!bound && !errors.Is(err, store.ErrWaitListenersMissing)) {
				t.Fatalf("expired verdict for %s: %+v %v", w.InstanceID, r, err)
			}
		}
		requireRelease(t, bus, old.Wait, 1, id)
	}
	registerPendingWait(ctx, t, bus, fresh.Wait, fresh.TimeoutAt, id)
	if ev := requireEvent(t, bus, tenant, id, true); ev.Occurred() || len(ev.Payload) != 0 || ev.Deadline == nil || !ev.Deadline.Equal(fresh.TimeoutAt.Add(time.Hour)) {
		t.Fatalf("reused address still has the old fact: %+v", ev)
	}
	r, err := bus.Occur(ctx, reuse)
	if err != nil || r.AlreadyOccurred || r.NotifiedListeners != 1 || r.DeliveredCount != 1 {
		t.Fatalf("new occurrence: %+v %v", r, err)
	}
	ev, ok, err := bus.ResolveWaitEvent(ctx, eventbus.ResolveWaitEventRequest{Wait: fresh.Wait, EventID: id})
	if err != nil || !ok || !domain.JSONValuesEqualLossless(ev.Payload, reuse.Payload) {
		t.Fatalf("new binding: %+v %t %v", ev, ok, err)
	}
	requireReady(t, turns, fresh.Wait, turncontrol.EventReadyControl{InstanceID: fresh.Wait.InstanceID, EventID: id})
}

// Binding takes priority over visibility; within each class the first listed
// address wins, independently of lock order, duplicates and publication order.
func TestWaitBatchPriorityAndAtomicity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	const ttl = 17 * time.Hour
	bus := eventbus.New(pool, nil, nil, eventbus.Config{DefaultEventTTL: ttl})
	tenant, session := uuid.NewV7(), public.NewSessionID()
	key := func(instance string) domain.EventWaitKey {
		return domain.EventWaitKey{TenantID: tenant, SessionID: session, InstanceID: instance}
	}
	const a, z, p, q = "terminal:a:exited", "terminal:z:exited", "terminal:p:exited", "terminal:q:exited"
	if _, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: a, Deadline: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	publish := func(id string, listeners int64) {
		t.Helper()
		r, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: id, Payload: jsontext.Value(`{"fresh":true}`)})
		if err != nil || r.AlreadyOccurred || r.NotifiedListeners != listeners || r.Event.Deadline.Sub(*r.Event.OccurredAt) != ttl {
			t.Fatalf("publish %s: %+v %v", id, r, err)
		}
	}
	publish(a, 0)
	publish(z, 0)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const existing = "terminal:existing:exited"
	registerPendingWait(ctx, t, bus, key("existing"), now.Add(time.Hour), existing)
	temp := []string{"terminal:0:exited", "terminal:zz:exited", mustCompletionEventID(t, public.NewSessionID()).String()}
	batch := []eventbus.RegisterAndReadRequest{
		{Wait: key("direct"), EventIDs: slices.Concat(temp, []string{p, existing, z, a, z}), TimeoutAt: now.Add(2 * time.Hour)},
		{Wait: key("short"), EventIDs: []string{q, p}, TimeoutAt: now.Add(30 * time.Second)},
		{Wait: key("long"), EventIDs: []string{p, q}, TimeoutAt: now.Add(time.Hour)},
		{Wait: key("timer"), TimeoutAt: now.Add(time.Minute)},
	}
	inspect := make([]eventbus.InspectForTimeoutRequest, len(batch))
	for i, req := range batch {
		inspect[i] = eventbus.InspectForTimeoutRequest{Wait: req.Wait, EventIDs: req.EventIDs, RequireListeners: true}
	}
	for _, id := range []string{a, q} {
		if _, err := bus.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{Wait: key("missing"), EventIDs: []string{id}, RequireListeners: true}); !errors.Is(err, store.ErrWaitListenersMissing) {
			t.Fatalf("unregistered %s: %v", id, err)
		}
	}
	winners := []string{z, "", "", ""}
	check := func(results []domain.EventResolution, err error) {
		t.Helper()
		if err != nil || len(results) != len(winners) {
			t.Fatalf("batch: %+v %v", results, err)
		}
		for i, id := range winners {
			r := results[i]
			if r.Occurred != (id != "") || (r.Event != nil) != r.Occurred || (r.Occurred && r.Event.EventID != id) {
				t.Fatalf("wait %d: %+v, want %q", i, r, id)
			}
		}
	}
	check(bus.RegisterAndReadBatch(ctx, batch))
	check(bus.InspectForTimeoutBatch(ctx, inspect))
	if ev := requireEvent(t, bus, tenant, p, true); ev.Deadline == nil || !ev.Deadline.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("shared pending deadline: %+v", ev)
	}
	for _, id := range temp {
		requireEvent(t, bus, tenant, id, false)
	}
	publish(p, 2)
	publish(q, 2)
	winners[1], winners[2] = q, p
	check(bus.InspectForTimeoutBatch(ctx, inspect))
	check(bus.RegisterAndReadBatch(ctx, batch))
	inspect[1].Wait = key("missing")
	if _, err := bus.InspectForTimeoutBatch(ctx, inspect); !errors.Is(err, store.ErrWaitListenersMissing) {
		t.Fatalf("sibling substituted for missing wait: %v", err)
	}
	batch[1].EventIDs = temp
	batch[1].CompletionMinSeq = map[string]int64{temp[2]: 1}
	if _, err := bus.RegisterAndReadBatch(ctx, batch); !errors.Is(err, store.ErrProjectionBehind) {
		t.Fatalf("winner hid a lagging projection: %v", err)
	}
	for _, id := range temp {
		requireEvent(t, bus, tenant, id, false)
	}
	for instance, ids := range map[string][]string{"direct": {z}, "short": {q, p}, "long": {p, q}, "timer": {}, "existing": {existing}} {
		w := key(instance)
		if n := countWaitListeners(ctx, t, pool, w); int(n) != len(ids) {
			t.Fatalf("%s has %d listeners, want %v", instance, n, ids)
		}
		for _, id := range ids {
			ev := requireEvent(t, bus, tenant, id, true)
			_, stamp := fetchListenerMeta(ctx, t, pool, w, id)
			if (stamp != nil) != ev.Occurred() || (stamp != nil && !stamp.Equal(*ev.OccurredAt)) {
				t.Fatalf("listener %s on %s: stamp=%v, event=%+v", instance, id, stamp, ev)
			}
		}
	}
}

// Hold the first mutation open until the second transaction is waiting for
// its row. Both transactions and the lock observer use the worker role.
func behindEventLock(t *testing.T, pool *db.Pool, tenant uuid.UUID, first func(context.Context, db.Tx) error, second func() error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var secondErr error
	err := pool.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
		if err := first(c, tx); err != nil {
			return err
		}
		wg.Go(func() { secondErr = second() })
		for {
			var blocked bool
			if err := pool.RawPool().QueryRow(ctx, `SELECT EXISTS (
				SELECT FROM pg_stat_activity WHERE datname = current_database() AND state = 'active'
				AND wait_event_type = 'Lock' AND wait_event IN ('transactionid','tuple') AND query LIKE '%pending_events%'
			)`).Scan(&blocked); err != nil || blocked {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	})
	wg.Wait()
	if err != nil || secondErr != nil {
		t.Fatalf("serialized mutations: first=%v second=%v", err, secondErr)
	}
}

func TestLastListenerAndFirstPublicationSerialize(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	st := store.NewEventStore()
	now := time.Now().UTC().Truncate(time.Microsecond)
	bus := eventbus.New(pool, st, nil, eventbus.Config{Now: func() time.Time { return now }})
	tenant, producer := uuid.NewV7(), public.NewSessionID()
	id := mustCompletionEventID(t, producer).String()
	wait := domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: "last"}
	ids := []string{id, "terminal:pending:exited"}
	for _, timeout := range []time.Time{now.Add(time.Minute), now.Add(-time.Minute)} {
		registerPendingWait(ctx, t, bus, wait, timeout, ids...)
		if ev := requireEvent(t, bus, tenant, id, true); ev.CompletionSeq == nil || *ev.CompletionSeq != 0 {
			t.Fatalf("unpublished watermark: %+v", ev)
		}
		r, err := bus.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{Wait: wait, EventIDs: ids, RequireListeners: true})
		if err != nil || r.Occurred {
			t.Fatalf("unpublished verdict: %+v %v", r, err)
		}
		requireRelease(t, bus, wait, 2, ids...)
		for _, addr := range ids {
			requireEvent(t, bus, tenant, addr, false)
		}
	}
	for _, race := range ids {
		const retained = "terminal:retained:exited"
		all := []string{retained, race, "terminal:empty:exited"}
		other := wait
		other.InstanceID = "other"
		registerPendingWait(ctx, t, bus, wait, now.Add(72*time.Hour), all...)
		registerPendingWait(ctx, t, bus, other, now.Add(72*time.Hour), all...)
		requireRelease(t, bus, other, 3, all...)
		if countWaitListeners(ctx, t, pool, wait) != 3 {
			t.Fatal("removed shared listeners")
		}
		published, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: retained})
		if err != nil {
			t.Fatal(err)
		}
		behindEventLock(t, pool, tenant, func(c context.Context, tx db.Tx) error {
			n, err := st.DeleteWaitListeners(c, tx, wait, all)
			if err != nil {
				return err
			}
			if n != 3 {
				return fmt.Errorf("removed %d listeners, want 3", n)
			}
			return nil
		}, func() error {
			if race == id {
				r, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
					TenantID: tenant, SessionID: producer, Seq: 1, SourceEventID: "first", Payload: jsontext.Value(`{"n":1}`),
				})
				if err != nil {
					return err
				}
				if r.Status != store.CompletionApplyApplied || r.NotifiedListeners != 0 {
					return fmt.Errorf("completion: %+v", r)
				}
				return nil
			}
			_, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: race})
			return err
		})
		requireEvent(t, bus, tenant, all[2], false)
		ev := requireEvent(t, bus, tenant, race, true)
		if !ev.Occurred() || ev.Deadline == nil || (race == id && !matchesCompletion(&ev, id, 1, "first", `{"n":1}`)) || countWaitListeners(ctx, t, pool, wait) != 0 {
			t.Fatalf("publication after release: %+v", ev)
		}
		ev = requireEvent(t, bus, tenant, retained, true)
		if !ev.Occurred() || ev.Deadline == nil || !ev.Deadline.Equal(*published.Event.Deadline) {
			t.Fatalf("release changed retention: %+v", ev)
		}
		now = now.Add(25 * time.Hour)
	}

	// Publication first: a reverse-ordered registration sees the committed
	// completion, without a placeholder for the losing address.
	producer = public.NewSessionID()
	id = mustCompletionEventID(t, producer).String()
	seed := wait
	seed.InstanceID = "seed"
	registerPendingWait(ctx, t, bus, seed, now.Add(time.Hour), id)
	behindEventLock(t, pool, tenant, func(c context.Context, tx db.Tx) error {
		_, err := st.OccurCompletion(c, tx, store.OccurCompletionParams{
			TenantID: tenant, SessionID: producer, Seq: 1, SourceEventID: "first", Payload: jsontext.Value(`{"n":1}`), Now: now,
		})
		return err
	}, func() error {
		r, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
			Wait: wait, EventIDs: []string{"terminal:unused:exited", id}, TimeoutAt: now.Add(time.Hour),
		})
		if err != nil {
			return err
		}
		if !r.Occurred || !matchesCompletion(r.Event, id, 1, "first", `{"n":1}`) {
			return fmt.Errorf("register behind completion: %+v", r.Event)
		}
		return nil
	})
	requireEvent(t, bus, tenant, "terminal:unused:exited", false)
}

func TestConcurrentRegistrationHasExactlyOneWinner(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	st := store.NewEventStore()
	bus := eventbus.New(pool, st, turncontrol.NewSystemDeliverer(turns, ignoreWakeup), eventbus.Config{})
	const id = "terminal:race:exited"
	for _, publishFirst := range []bool{false, true} {
		wait := domain.EventWaitKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), InstanceID: "race"}
		due := time.Now().Add(time.Hour)
		behindEventLock(t, pool, wait.TenantID, func(c context.Context, tx db.Tx) error {
			if publishFirst {
				r, err := st.Occur(c, tx, store.OccurEventParams{TenantID: wait.TenantID, EventID: id})
				if err != nil {
					return err
				}
				if r.NotifiedCount != 0 || len(r.ImmediateCandidates) != 0 {
					return fmt.Errorf("unobserved publication: %+v", r)
				}
				return nil
			}
			r, err := st.ResolveWaitBatch(c, tx, []store.EventWaitParams{{Wait: wait, EventIDs: []string{id}, TimeoutAt: due}}, true, time.Time{})
			if err != nil {
				return err
			}
			if len(r) != 1 || r[0].Occurred {
				return fmt.Errorf("first registration: %+v", r)
			}
			return nil
		}, func() error {
			if publishFirst {
				r, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{Wait: wait, EventIDs: []string{id}, TimeoutAt: due})
				if err != nil {
					return err
				}
				if !r.Occurred || r.Event == nil || r.Event.EventID != id {
					return fmt.Errorf("direct hit: %+v", r)
				}
				return nil
			}
			r, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: wait.TenantID, EventID: id})
			if err != nil {
				return err
			}
			if r.NotifiedListeners != 1 || r.DeliveredCount != 1 {
				return fmt.Errorf("queued hit: %+v", r)
			}
			return nil
		})
		ev := requireEvent(t, bus, wait.TenantID, id, true)
		_, stamp := fetchListenerMeta(ctx, t, pool, wait, id)
		if !ev.Occurred() || stamp == nil || !stamp.Equal(*ev.OccurredAt) || countWaitListeners(ctx, t, pool, wait) != 1 {
			t.Fatalf("publish first=%t: listener=%v fact=%+v", publishFirst, stamp, ev)
		}
		if publishFirst {
			requireReady(t, turns, wait)
		} else {
			requireReady(t, turns, wait, turncontrol.EventReadyControl{InstanceID: wait.InstanceID, EventID: id})
		}
	}
}

// GC has already discovered the candidates. Reclaim, reverse-order registration,
// release and publication must converge regardless of who obtains each lock.
func TestConcurrentGCConservesFreshFactsAndFrozenReferences(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: clock})
	tenant, producer, old := uuid.NewV7(), public.NewSessionID(), public.NewSessionID()
	current, retired := mustCompletionEventID(t, producer).String(), mustCompletionEventID(t, old).String()
	const a, z, reuse, discard = "terminal:a:exited", "terminal:z:exited", "terminal:reuse:exited", "terminal:discard:exited"
	ids := []string{a, current, z, retired, reuse}
	rev := slices.Clone(ids)
	slices.Reverse(rev)
	wait := func(instance string) domain.EventWaitKey {
		return domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: instance}
	}
	pin, left, right, late := wait("pin"), wait("left"), wait("right"), wait("late")
	timeout := now.Add(time.Hour)
	registerPendingWait(ctx, t, bus, pin, timeout, retired)
	registerPendingWait(ctx, t, bus, left, timeout, ids[:4]...)
	registerPendingWait(ctx, t, bus, right, timeout, rev[1:]...)
	expired := now.Add(-time.Minute)
	if r, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
		TenantID: tenant, SessionID: old, Seq: 1, SourceEventID: "old", Payload: jsontext.Value(`{"old":true}`), Deadline: expired,
	}); err != nil || r.NotifiedListeners != 3 {
		t.Fatalf("pinned result: %+v %v", r, err)
	}
	for _, id := range []string{z, reuse, discard} {
		if _, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: id, Deadline: expired}); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	release := sync.OnceFunc(func() { close(start) })
	gcPool := struct {
		db.TenantTransactor
		db.SystemReadRunner
	}{&preTxHook{TenantTransactor: pool, beforeTx: release}, pool}
	worker := eventbus.NewDeliveryWorker(gcPool, nil, nil, nil, eventbus.DeliveryWorkerConfig{Now: clock})
	var wg sync.WaitGroup
	race := func(fn func() error) {
		wg.Go(func() {
			<-start
			if err := fn(); err != nil {
				t.Errorf("concurrent write: %v", err)
			}
		})
	}
	race(func() error {
		if _, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
			TenantID: tenant, SessionID: producer, Seq: 1, SourceEventID: "new", Payload: jsontext.Value(`{}`),
		}); err != nil {
			return err
		}
		_, err := bus.ResetCompletion(ctx, eventbus.ResetCompletionRequest{TenantID: tenant, SessionID: producer, Seq: 2})
		return err
	})
	for w, addresses := range map[domain.EventWaitKey][]string{left: ids, right: rev, late: rev} {
		race(func() error {
			if w == late {
				_, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{Wait: w, EventIDs: addresses, TimeoutAt: timeout})
				if err != nil && !errors.Is(err, store.ErrEventStillInUse) {
					return err
				}
			}
			_, err := bus.DeleteWaitListeners(ctx, w, addresses)
			return err
		})
	}
	payload := jsontext.Value(`{"fresh":true}`)
	publish := func(id string) error {
		_, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: id, Payload: payload})
		return err
	}
	var pinned bool
	for _, id := range []string{a, z, reuse} {
		race(func() error {
			err := publish(id)
			if id == z && errors.Is(err, store.ErrEventStillInUse) {
				pinned = true
				return nil
			}
			return err
		})
	}
	gc := func() (eventbus.GCReport, error) {
		return worker.RunGC(ctx, new(sweep.Cursor[store.ExpiredEventCursor]))
	}
	first, gcErr := gc()
	release()
	wg.Wait()
	if gcErr != nil || first.CandidatesScanned != 3 || first.PausedAtCursor || first.TenantErrors != 0 || first.Deleted < 1 || first.Deleted > 2 {
		t.Fatalf("concurrent GC: %+v %v", first, gcErr)
	}
	requireEvent(t, bus, tenant, discard, false)
	if pinned {
		if err := publish(z); err != nil {
			t.Fatal(err)
		}
	}
	last, err := gc()
	if err != nil || last.TenantErrors != 0 || last.PausedAtCursor || last.Deleted != 0 ||
		first.CompletionCleared+last.CompletionCleared != 1 || last.CandidatesScanned != int(last.CompletionCleared) {
		t.Fatalf("GC closure: %+v %+v %v", first, last, err)
	}
	for _, id := range []string{a, z, reuse} {
		ev := requireEvent(t, bus, tenant, id, true)
		if !ev.Occurred() || ev.Deadline == nil || !ev.Deadline.After(now) || !domain.JSONValuesEqualLossless(ev.Payload, payload) {
			t.Fatalf("lost publication: %+v", ev)
		}
	}
	requireRetiredCompletion(ctx, t, pool, tenant, current, 2)
	requireResolvedCompletion(ctx, t, bus, pin, retired, 1, "old", `{"old":true}`)
	requireRelease(t, bus, pin, 1, retired)
	requireRetiredCompletion(ctx, t, pool, tenant, retired, 1)
	if rows, next := scanListenerPage(t, pool, store.ScanListenersParams{Now: now}); len(rows) != 0 || next != nil {
		t.Fatalf("orphan listeners: %+v %+v", rows, next)
	}
}

func TestCompletionRelayPreservesCommittedPrefix(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := openDualTestEnv(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	bus := eventbus.New(env.EventPool, nil, turncontrol.NewSystemDeliverer(turns, ignoreWakeup), eventbus.Config{})
	relay := eventbus.NewCompletionRelay(env.PrimaryPools.Worker, env.Store, bus, eventbus.RelayConfig{})
	tenant, producer := uuid.NewV7(), public.NewSessionID()
	id := mustCompletionEventID(t, producer).String()
	wait := domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: "relay"}
	now := time.Now().UTC().Truncate(time.Microsecond)
	registerPendingWait(ctx, t, bus, wait, now.Add(time.Hour), id)
	turn, result := seedEventTurn(ctx, t, env, tenant, producer, now, store.CommitInput{SourceEventID: "done", Payload: domain.CompletedSuccessPayload{}})
	if len(result.CompletionIntents) != 1 {
		t.Fatalf("primary completion: %+v", result.CompletionIntents)
	}
	intent := result.CompletionIntents[0]
	if r, err := relay.RelaySession(ctx, tenant, producer); err != nil || r.Applied != 1 || r.Acked != 1 {
		t.Fatalf("relay: %+v %v", r, err)
	}
	ev := requireEvent(t, bus, tenant, id, true)
	if !matchesCompletion(&ev, id, 1, intent.SourceEventID, string(intent.ImmutableResult)) {
		t.Fatalf("projected completion: %+v, intent=%+v", ev, intent)
	}
	requireReady(t, turns, wait, turncontrol.EventReadyControl{InstanceID: wait.InstanceID, EventID: id, CompletionSourceID: intent.SourceEventID})
	// A fast application clock cannot hide a committed reset from the primary scan.
	if err := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
		_, err := env.Store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: producer, Fence: turn.Fence(), Now: now.Add(time.Hour),
			Commits: []store.CommitInput{{SourceEventID: "resume", Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rep, err := relay.SweepPendingIntents(ctx)
	if err != nil || rep.SessionsRelayed != 1 || rep.IntentsApplied != 1 || rep.IntentsAcked != 1 || pendingIntentCount(ctx, t, env) != 0 {
		t.Fatalf("reset sweep: %+v %v", rep, err)
	}
	requireRetiredCompletion(ctx, t, env.EventPool, tenant, id, 2, "1")
	requireResolvedCompletion(ctx, t, bus, wait, id, 1, intent.SourceEventID, string(intent.ImmutableResult))
}
