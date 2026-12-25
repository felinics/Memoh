package sessionoperator

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestObservationDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := &Operator{turns: &store.TurnStore{}}
		drain := svc.BindObservationDrain()
		defer drain()
		request, disconnect := context.WithCancel(t.Context())
		defer disconnect()
		first, release := svc.observationContext(request)
		defer release()
		idle, cancel := svc.observationContext(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			<-idle.Done()
			close(done)
		}()
		disconnect()
		synctest.Wait()
		if !errors.Is(first.Err(), context.Canceled) || idle.Err() != nil {
			t.Fatalf("disconnect: first=%v idle=%v", first.Err(), idle.Err())
		}
		drain()
		synctest.Wait()
		select {
		case <-done:
			if !errors.Is(idle.Err(), context.Canceled) || t.Context().Err() != nil {
				t.Fatalf("drain: idle=%v parent=%v", idle.Err(), t.Context().Err())
			}
		default:
			t.Fatal("idle observation still waiting after drain")
		}
		o := observer{svc: svc, tenant: uuid.NewV7(), actor: uuid.NewV7()}
		ctx := customerContext(t.Context(), o.tenant, o.actor)
		if err := o.Observe(ctx, uuid.NewV7().String(), nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("new observation during drain: %v", err)
		}
		key := store.TurnKey{TenantID: o.tenant, SessionID: public.NewSessionID()}
		if _, err := svc.watch(t.Context(), key, uuid.NewV7().String(), "", nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("new display subscription during drain: %v", err)
		}
	})
}

func TestDrainDetachesDisplayWithoutStoppingTurn(t *testing.T) {
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	svc := &Operator{turns: turns}
	drain := svc.BindObservationDrain()
	defer drain()
	ctx := t.Context()
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	id := uuid.NewV7().String()
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: id, Payload: `{"text":"hello"}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t %v", ok, err)
	}
	if err = turns.Ack(ctx, lease, id); err != nil {
		t.Fatal(err)
	}
	if err = turns.Append(ctx, lease, id, `{"request":1,"text":"started"}`); err != nil {
		t.Fatal(err)
	}
	request, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var offset string
	_, err = svc.watch(request, key, id, "", func(event op.Event) error {
		offset = event.Offset
		drain()
		return nil
	})
	if !errors.Is(err, context.Canceled) || request.Err() != nil {
		t.Fatalf("display after drain: %v, request: %v", err, request.Err())
	}
	snapshot, err := turns.Inspect(ctx, key)
	if err != nil || !snapshot.Running || snapshot.MessageID != id || snapshot.Stop != nil {
		t.Fatalf("worker disturbed by drain: %+v, %v", snapshot, err)
	}
	if err = turns.Renew(ctx, lease); err != nil {
		t.Fatalf("worker lease after drain: %v", err)
	}
	if _, err = turns.Finish(ctx, lease, id, store.TurnResult{Clock: 1}); err != nil {
		t.Fatal(err)
	}
	next := New(nil, nil, turns, nil, nil)
	result, err := next.watch(request, key, id, offset, func(op.Event) error { return errors.New("replayed delivered frame") })
	if err != nil || offset == "" || result.CompletedTurnClock == nil || *result.CompletedTurnClock != 1 {
		t.Fatalf("settlement after drain: %+v, %v", result, err)
	}
}
