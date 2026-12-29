package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func registerPendingWait(ctx context.Context, t *testing.T, bus *eventbus.AgentEventBus, wait domain.EventWaitKey, timeout time.Time, ids ...string) {
	t.Helper()
	r, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{Wait: wait, EventIDs: ids, TimeoutAt: timeout})
	if err != nil || r.Occurred {
		t.Fatalf("register %s = (%+v, %v), want pending", wait.InstanceID, r, err)
	}
}

func scanListenerPage(t *testing.T, pool *db.Pool, p store.ScanListenersParams) ([]domain.EventListener, *store.EventListenerCursor) {
	t.Helper()
	var page []domain.EventListener
	var next *store.EventListenerCursor
	if err := pool.WithinSystemRead(t.Context(), func(ctx context.Context, r db.GlobalReader) error {
		var err error
		page, next, err = store.NewEventStore().ScanListeners(ctx, r, p)
		return err
	}); err != nil {
		t.Fatalf("scan listeners after %+v: %v", p.After, err)
	}
	return page, next
}

func TestEventListenerHighFanoutBoundedPages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := openDualTestEnv(t)
	pool, trace := tracedPool(t, env.EventPool)
	trace.prefix = "-- name: ListEventListeners "
	tenant, session := uuid.NewV7(), public.NewSessionID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	const fanout = 2051
	if err := withRawTenantTx(ctx, pool, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.pending_events (tenant_id,event_id,deadline,created_at,listeners)
            SELECT $1, 'a', $2::timestamptz + interval '1 hour', $2,
                jsonb_object_agg($3::text || ':' || lpad(i::text,4,'0'),
                    jsonb_build_object('created_at',$2::timestamptz,'timeout_at',$2::timestamptz + interval '1 hour'))
            FROM generate_series(1,$4::int) AS i`, tenant, now, session.UUID().String(), fanout)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: func() time.Time { return now }})
	registerPendingWait(ctx, t, bus, domain.EventWaitKey{TenantID: tenant, SessionID: session, InstanceID: "tail"}, now.Add(time.Hour), "z")
	p := store.ScanListenersParams{Now: now, Limit: 128}
	seen := 0
	for seen < fanout+1 {
		page, next := scanListenerPage(t, pool, p)
		if len(page) == 0 || len(page) > int(p.Limit) {
			t.Fatalf("page size: %d", len(page))
		}
		if seen == 0 {
			if err := withRawSystemReadTx(ctx, pool, func(tx pgx.Tx) error {
				rows, err := tx.Query(ctx, trace.query.SQL, trace.query.Args...)
				if err != nil {
					return err
				}
				defer rows.Close()
				n := 0
				for rows.Next() {
					n++
					if len(rows.RawValues()[4]) > 256 {
						t.Fatal("full listener set crossed the wire")
					}
				}
				if n != int(p.Limit)+2 {
					t.Fatalf("SQL returned %d entries", n)
				}
				return rows.Err()
			}); err != nil {
				t.Fatal(err)
			}
		}
		for _, l := range page {
			seen++
			id, instance := "a", fmt.Sprintf("%04d", seen)
			if seen == fanout+1 {
				id, instance = "z", "tail"
			}
			if l.EventID != id || l.InstanceID != instance || l.TenantID != tenant || l.ListenerSessionID != session || !l.EventCreatedAt.Equal(now) {
				t.Fatalf("listener %d: %+v", seen, l)
			}
		}
		p.After = next
		if next == nil {
			break
		}
	}
	if seen != fanout+1 || p.After != nil {
		t.Fatalf("saw %d listeners, cursor=%+v", seen, p.After)
	}
}

func TestEventListenerPageAfterEarliestListenerDeleted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	now := time.Now().UTC().Truncate(time.Microsecond)
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: func() time.Time { return now }})
	wait := domain.EventWaitKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	const id = "terminal:boundary:exited"
	for i, instance := range []string{"b", "a", "c", "tail"} {
		wait.InstanceID = instance
		eventID := id
		if instance == "tail" {
			eventID = "terminal:tail:exited"
		}
		registerPendingWait(ctx, t, bus, wait, now.Add(time.Duration(i+1)*time.Minute), eventID)
	}

	// Delete the oldest registration after the first page. A new key on
	// the same row belongs to the next pass, even if it sorts after the cursor.
	p := store.ScanListenersParams{Now: now, Limit: 1}
	for _, want := range []string{"a", "c", "tail"} {
		page, next := scanListenerPage(t, pool, p)
		if len(page) != 1 || page[0].InstanceID != want || !page[0].EventCreatedAt.Equal(p.Now) || (next == nil) != (want == "tail") {
			t.Fatalf("want %s, got %+v cursor=%+v", want, page, next)
		}
		p.After = next
		if want == "a" {
			wait.InstanceID = "b"
			requireRelease(t, bus, wait, 1, id)
			now = now.Add(time.Microsecond)
			wait.InstanceID = "z"
			registerPendingWait(ctx, t, bus, wait, now.Add(time.Hour), id)
		}
	}
	all, next := scanListenerPage(t, pool, store.ScanListenersParams{Now: now})
	if len(all) != 4 || all[0].InstanceID != "a" || all[1].InstanceID != "c" || all[2].InstanceID != "z" || all[3].InstanceID != "tail" || next != nil {
		t.Fatalf("new pass: %+v", all)
	}
}

func requireRetiredCompletion(ctx context.Context, t *testing.T, pool *db.Pool, tenant uuid.UUID, id string, seq int64, frozen ...string) {
	t.Helper()
	var keys, refs []string
	var empty bool
	err := withRawTenantTx(ctx, pool, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT ARRAY(SELECT jsonb_object_keys(frozen_payloads) ORDER BY 1),
		        ARRAY(SELECT DISTINCT v->>'completion_seq' FROM jsonb_each(listeners) l(k,v) WHERE v ? 'completion_seq' ORDER BY 1),
		        listeners = '{}'
		    FROM public.pending_events WHERE event_id = $1 AND completion_seq = $2
		      AND occurred_at IS NULL AND deadline IS NULL AND payload IS NULL AND completion_source_id IS NULL`,
			id, seq).Scan(&keys, &refs, &empty)
	})
	if err != nil || !slices.Equal(keys, frozen) || !slices.Equal(keys, refs) || empty != (len(frozen) == 0) {
		t.Fatalf("retired %s at %d: frozen=%v refs=%v want %v; empty=%t, err=%v", id, seq, keys, refs, frozen, empty, err)
	}
}

func TestEventListenerFrozenCompletionSequences(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	now := time.Now().UTC().Truncate(time.Microsecond)
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: func() time.Time { return now }})
	tenant, session := uuid.NewV7(), public.NewSessionID()
	first, second := public.NewSessionID(), public.NewSessionID()
	id, other := mustCompletionEventID(t, first).String(), mustCompletionEventID(t, second).String()
	w1 := domain.EventWaitKey{TenantID: tenant, SessionID: session, InstanceID: "w1"}
	w2 := domain.EventWaitKey{TenantID: tenant, SessionID: session, InstanceID: "w2"}
	w3 := domain.EventWaitKey{TenantID: tenant, SessionID: session, InstanceID: "w3"}
	cycle := func(producer public.SessionID, seq int64, source, payload string, notified int64) {
		t.Helper()
		r, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
			TenantID: tenant, SessionID: producer, Seq: seq, SourceEventID: source, Payload: jsontext.Value(payload),
		})
		if err != nil || r.Status != store.CompletionApplyApplied || r.NotifiedListeners != notified {
			t.Fatalf("complete %s = (%+v, %v)", source, r, err)
		}
		if _, err := bus.ResetCompletion(ctx, eventbus.ResetCompletionRequest{TenantID: tenant, SessionID: producer, Seq: seq + 1}); err != nil {
			t.Fatalf("reset %s: %v", source, err)
		}
	}
	registerPendingWait(ctx, t, bus, w1, now.Add(time.Hour), id, other)
	cycle(first, 1, "old", `{"n":1}`, 1)
	registerPendingWait(ctx, t, bus, w2, now.Add(time.Hour), other, id)
	cycle(first, 3, "new", `{"n":3}`, 1)
	cycle(second, 1, "other", `{"n":4}`, 2)
	registerPendingWait(ctx, t, bus, w3, now.Add(time.Hour), other)
	requireRetiredCompletion(ctx, t, pool, tenant, id, 4, "1", "3")
	requireRetiredCompletion(ctx, t, pool, tenant, other, 2, "1")

	due, next := scanListenerPage(t, pool, store.ScanListenersParams{Now: now})
	if len(due) != 5 || next != nil {
		t.Fatalf("due = %+v, cursor=%+v", due, next)
	}
	sources := map[string]string{id + ":w1": "old", id + ":w2": "new", other + ":w1": "other", other + ":w2": "other", other + ":w3": ""}
	for _, l := range due {
		if l.CompletionSourceID != "" {
			t.Fatal("source visible to system reader")
		}
		if err := pool.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
			var readErr error
			l.CompletionSourceID, readErr = store.NewEventStore().ListenerCompletionSource(c, r, l)
			return readErr
		}); err != nil {
			t.Fatal(err)
		}
		key := l.EventID + ":" + l.InstanceID
		if want, ok := sources[key]; !ok || l.Occurred() != (want != "") || l.CompletionSourceID != want {
			t.Fatalf("wrong completion source: %+v", l)
		}
		delete(sources, key)
	}
	requireRelease(t, bus, w1, 2, id, other, other)
	requireRetiredCompletion(ctx, t, pool, tenant, id, 4, "3")
	requireRetiredCompletion(ctx, t, pool, tenant, other, 2, "1")
	requireResolvedCompletion(ctx, t, bus, w2, id, 3, "new", `{"n":3}`)
	requireResolvedCompletion(ctx, t, bus, w2, other, 1, "other", `{"n":4}`)

	// The same deletion must release sequence 3 on one row and sequence 1 on the other.
	requireRelease(t, bus, w2, 2, other, id)
	requireRelease(t, bus, w2, 0, id, other)
	requireRetiredCompletion(ctx, t, pool, tenant, id, 4)
	if err := withRawTenantTx(ctx, pool, tenant, func(tx pgx.Tx) error {
		var unpinned bool
		err := tx.QueryRow(ctx, `SELECT frozen_payloads = '{}' AND listeners <> '{}'
			FROM public.pending_events WHERE event_id = $1 AND completion_seq = 2`, other).Scan(&unpinned)
		if !unpinned {
			t.Error("an unbound listener must not pin a retired result")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	requireRelease(t, bus, w3, 1, other)
	requireRetiredCompletion(ctx, t, pool, tenant, other, 2)
}
