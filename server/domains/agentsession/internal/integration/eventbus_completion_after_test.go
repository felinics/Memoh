package integration_test

import (
	"encoding/json/jsontext"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

func TestCompletionAfterSeqExcludesVisibleCompletion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openDualTestEnv(t).EventPool
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: clock})

	tenant, producer := uuid.NewV7(), public.NewSessionID()
	id := mustCompletionEventID(t, producer).String()
	first, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
		TenantID: tenant, SessionID: producer, Seq: 1, SourceEventID: "A", Payload: jsontext.Value(`{"n":1}`),
	})
	if err != nil || first.Status != store.CompletionApplyApplied || first.Event == nil || first.Event.Deadline == nil {
		t.Fatalf("initial completion: %+v %v", first, err)
	}
	due := now.Add(time.Hour)
	wait := domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: "excluded"}
	registration := eventbus.RegisterAndReadRequest{
		Wait: wait, EventIDs: []string{id}, TimeoutAt: due,
		CompletionMinSeq: map[string]int64{id: 1}, CompletionAfterSeq: map[string]int64{id: 1},
	}
	if res, regErr := bus.RegisterAndRead(ctx, registration); regErr != nil || res.Occurred || res.Event != nil {
		t.Fatalf("excluded registration = (%+v, %v), want pending", res, regErr)
	}
	if countWaitListeners(ctx, t, pool, wait) != 1 {
		t.Fatal("excluded registration did not store a listener")
	}
	if _, occurred := fetchListenerMeta(ctx, t, pool, wait, id); occurred != nil {
		t.Fatal("excluded registration bound the visible completion")
	}
	for _, minSeq := range []map[string]int64{nil, {id: 1}} {
		inspected, inspErr := bus.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{
			Wait: wait, EventIDs: []string{id}, CompletionMinSeq: minSeq, RequireListeners: true,
		})
		if inspErr != nil || inspected.Occurred || inspected.Event != nil {
			t.Fatalf("timeout inspection (min=%v) = (%+v, %v), want pending", minSeq, inspected, inspErr)
		}
	}
	if res, reregErr := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait: wait, EventIDs: []string{id}, TimeoutAt: due,
	}); reregErr != nil || res.Occurred || res.Event != nil {
		t.Fatalf("re-registration = (%+v, %v), want pending", res, reregErr)
	}
	if _, occurred := fetchListenerMeta(ctx, t, pool, wait, id); occurred != nil {
		t.Fatal("re-registration bound the visible completion")
	}

	if _, resetErr := bus.ResetCompletion(ctx, eventbus.ResetCompletionRequest{TenantID: tenant, SessionID: producer, Seq: 2}); resetErr != nil {
		t.Fatalf("reset: %v", resetErr)
	}
	next, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
		TenantID: tenant, SessionID: producer, Seq: 3, SourceEventID: "B", Payload: jsontext.Value(`{"n":3}`),
	})
	if err != nil || next.NotifiedListeners != 1 {
		t.Fatalf("next completion: %+v %v", next, err)
	}
	requireResolvedCompletion(ctx, t, bus, wait, id, 3, "B", `{"n":3}`)
	if _, occurred := fetchListenerMeta(ctx, t, pool, wait, id); occurred == nil {
		t.Fatal("next completion did not bind the listener")
	}

	newer := wait
	newer.InstanceID = "newer"
	res, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait: newer, EventIDs: []string{id}, TimeoutAt: due,
		CompletionMinSeq: map[string]int64{id: 3}, CompletionAfterSeq: map[string]int64{id: 1},
	})
	if err != nil || !res.Occurred || !matchesCompletion(res.Event, id, 3, "B", `{"n":3}`) {
		t.Fatalf("newer completion = (%+v, %v), want sequence 3 immediate hit", res, err)
	}
	requireResolvedCompletion(ctx, t, bus, newer, id, 3, "B", `{"n":3}`)

	expiryTenant, expiryProducer := uuid.NewV7(), public.NewSessionID()
	expiryID := mustCompletionEventID(t, expiryProducer).String()
	expired, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
		TenantID: expiryTenant, SessionID: expiryProducer, Seq: 1, SourceEventID: "A", Payload: jsontext.Value(`{"n":1}`),
	})
	if err != nil || expired.Event == nil || expired.Event.Deadline == nil {
		t.Fatalf("expiry completion: %+v %v", expired, err)
	}
	expiryWait := domain.EventWaitKey{TenantID: expiryTenant, SessionID: public.NewSessionID(), InstanceID: "expiry"}
	if res, expireErr := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait: expiryWait, EventIDs: []string{expiryID}, TimeoutAt: due,
		CompletionMinSeq: map[string]int64{expiryID: 1}, CompletionAfterSeq: map[string]int64{expiryID: 1},
	}); expireErr != nil || res.Occurred {
		t.Fatalf("expiry registration = (%+v, %v), want pending", res, expireErr)
	}
	now = *expired.Event.Deadline
	worker := eventbus.NewDeliveryWorker(pool, nil, nil, nil, eventbus.DeliveryWorkerConfig{Now: clock})
	if rep, gcErr := worker.RunGC(ctx, new(sweep.Cursor[store.ExpiredEventCursor])); gcErr != nil || rep.CompletionCleared < 1 || rep.TenantErrors != 0 {
		t.Fatalf("expiry GC: %+v %v", rep, gcErr)
	}
	if countWaitListeners(ctx, t, pool, expiryWait) != 1 {
		t.Fatal("expiry removed the excluded listener")
	}
	if _, occurred := fetchListenerMeta(ctx, t, pool, expiryWait, expiryID); occurred != nil {
		t.Fatal("expiry bound the excluded listener")
	}
	if _, postResetErr := bus.ResetCompletion(ctx, eventbus.ResetCompletionRequest{TenantID: expiryTenant, SessionID: expiryProducer, Seq: 2}); postResetErr != nil {
		t.Fatalf("post-expiry reset: %v", postResetErr)
	}
	expiryNext, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
		TenantID: expiryTenant, SessionID: expiryProducer, Seq: 3, SourceEventID: "B", Payload: jsontext.Value(`{"n":3}`),
	})
	if err != nil || expiryNext.NotifiedListeners != 1 {
		t.Fatalf("post-expiry completion: %+v %v", expiryNext, err)
	}
	requireResolvedCompletion(ctx, t, bus, expiryWait, expiryID, 3, "B", `{"n":3}`)
}
