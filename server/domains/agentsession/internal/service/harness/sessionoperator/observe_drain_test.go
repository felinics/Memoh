package sessionoperator

import (
	"context"
	"errors"
	"slices"
	"sync"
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
	if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, id), -1); err != nil {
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
	if err != nil || !snapshot.Running || snapshot.MessageID != id || snapshot.Cancel != nil {
		t.Fatalf("worker disturbed by drain: %+v, %v", snapshot, err)
	}
	if err = turns.Renew(ctx, lease); err != nil {
		t.Fatalf("worker lease after drain: %v", err)
	}
	if _, err = turns.Finish(ctx, lease, store.TurnControl{MessageID: id}, store.TurnResult{Clock: 1}); err != nil {
		t.Fatal(err)
	}
	next := New(nil, nil, turns, nil, nil)
	result, err := next.watch(request, key, id, offset, func(op.Event) error { return errors.New("replayed delivered frame") })
	if err != nil || offset == "" || result.CompletedTurnClock == nil || *result.CompletedTurnClock != 1 {
		t.Fatalf("settlement after drain: %+v, %v", result, err)
	}
}

func TestWatchTurnSharedFanoutHub(t *testing.T) {
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	svc := New(nil, nil, turns, nil, nil)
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
	if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, id), -1); err != nil {
		t.Fatal(err)
	}

	const watchers = 3
	gotTexts := make([][]string, watchers)
	gotClocks := make([]int64, watchers)
	errs := make([]error, watchers)
	var wg sync.WaitGroup
	for i := range watchers {
		wg.Go(func() {
			watchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			res, wErr := svc.watch(watchCtx, key, id, "", func(ev op.Event) error {
				if d, isDelta := ev.Content.(op.TextDelta); isDelta {
					gotTexts[i] = append(gotTexts[i], d.Text)
				}
				return nil
			})
			errs[i] = wErr
			if res.CompletedTurnClock != nil {
				gotClocks[i] = *res.CompletedTurnClock
			}
		})
	}
	if err = turns.AppendBatch(ctx, lease, id,
		`{"request":1,"text":"chunk-1"}`,
		`{"request":1,"text":"chunk-2"}`,
	); err != nil {
		t.Fatal(err)
	}
	if err = turns.Append(ctx, lease, id, `{"request":1,"text":"chunk-3"}`); err != nil {
		t.Fatal(err)
	}
	if _, err = turns.Finish(ctx, lease, store.TurnControl{MessageID: id}, store.TurnResult{Clock: 1}); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	wantTexts := []string{"chunk-1", "chunk-2", "chunk-3"}
	for i := range watchers {
		if errs[i] != nil {
			t.Fatalf("watcher %d err = %v", i, errs[i])
		}
		if gotClocks[i] != 1 {
			t.Fatalf("watcher %d clock = %d, want 1", i, gotClocks[i])
		}
		if !slices.Equal(gotTexts[i], wantTexts) {
			t.Fatalf("watcher %d texts = %v, want %v", i, gotTexts[i], wantTexts)
		}
	}
}

func TestWatchTurnSharedFanoutHubOverflowFallback(t *testing.T) {
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	svc := New(nil, nil, turns, nil, nil)
	svc.streams.maxFrames = 2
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
	if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, id), -1); err != nil {
		t.Fatal(err)
	}

	const watchers = 3
	gotTexts := make([][]string, watchers)
	gotClocks := make([]int64, watchers)
	errs := make([]error, watchers)
	var wg sync.WaitGroup
	for i := range watchers {
		wg.Go(func() {
			watchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			res, wErr := svc.watch(watchCtx, key, id, "", func(ev op.Event) error {
				if d, isDelta := ev.Content.(op.TextDelta); isDelta {
					gotTexts[i] = append(gotTexts[i], d.Text)
				}
				return nil
			})
			errs[i] = wErr
			if res.CompletedTurnClock != nil {
				gotClocks[i] = *res.CompletedTurnClock
			}
		})
	}
	if err = turns.AppendBatch(ctx, lease, id,
		`{"request":1,"text":"c1"}`,
		`{"request":1,"text":"c2"}`,
		`{"request":1,"text":"c3"}`,
		`{"request":1,"text":"c4"}`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err = turns.Finish(ctx, lease, store.TurnControl{MessageID: id}, store.TurnResult{Clock: 1}); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	wantTexts := []string{"c1", "c2", "c3", "c4"}
	for i := range watchers {
		if errs[i] != nil {
			t.Fatalf("watcher %d err = %v", i, errs[i])
		}
		if gotClocks[i] != 1 {
			t.Fatalf("watcher %d clock = %d, want 1", i, gotClocks[i])
		}
		if !slices.Equal(gotTexts[i], wantTexts) {
			t.Fatalf("watcher %d texts = %v, want %v", i, gotTexts[i], wantTexts)
		}
	}
}

func TestWatchTurnSharedFanoutHubLeaderCancelHandsOffRead(t *testing.T) {
	t.Run("cancel_after_subscribe_before_read", func(t *testing.T) {
		verifyLeaderCancelHandsOffRead(t, false)
	})
	t.Run("cancel_after_sub_next_before_read", func(t *testing.T) {
		verifyLeaderCancelHandsOffRead(t, true)
	})
}

func setupActiveTurnForWatch(t *testing.T) (*store.TurnStore, *Operator, store.TurnKey, string, store.TurnLease) {
	t.Helper()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	svc := New(nil, nil, turns, nil, nil)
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
	if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, id), -1); err != nil {
		t.Fatal(err)
	}
	return turns, svc, key, id, lease
}

func publishHandoffFinish(t *testing.T, turns *store.TurnStore, lease store.TurnLease, id string) {
	t.Helper()
	ctx := t.Context()
	if err := turns.Append(ctx, lease, id, `{"request":1,"text":"handoff"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := turns.Finish(ctx, lease, store.TurnControl{MessageID: id}, store.TurnResult{Clock: 1}); err != nil {
		t.Fatal(err)
	}
}

func verifyLeaderCancelHandsOffRead(t *testing.T, afterSubNext bool) {
	t.Helper()
	turns, svc, key, id, lease := setupActiveTurnForWatch(t)
	ctx := t.Context()

	entry, joined := svc.streams.acquire(key, id)
	if !joined {
		t.Fatal("leader failed to join stream hub")
	}
	idx := 0
	if afterSubNext {
		if step := entry.nextStep(&idx); !step.pull {
			t.Fatalf("initial step = %+v, want pull=true", step)
		}
		if err := entry.pullOnce(ctx, key, id, turns); err != nil {
			t.Fatalf("initial pullOnce: %v", err)
		}
	}
	if step := entry.nextStep(&idx); !step.pull {
		t.Fatalf("leader step = %+v, want pull=true", step)
	}
	if afterSubNext {
		publishHandoffFinish(t, turns, lease, id)
	}
	ready, err := entry.preparePull(ctx, key, id, turns)
	if err != nil || !ready {
		t.Fatalf("leader preparePull = (%t, %v), want (true, nil)", ready, err)
	}
	if !afterSubNext {
		publishHandoffFinish(t, turns, lease, id)
		_, _ = entry.sub.Next(ctx)
		_ = entry.sub.Drain()
	}

	followerDone := make(chan struct{})
	var (
		followerTexts []string
		followerRes   op.Settlement
		followerErr   error
	)
	go func() {
		defer close(followerDone)
		watchCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		followerRes, followerErr = svc.watch(watchCtx, key, id, "", func(ev op.Event) error {
			if d, isDelta := ev.Content.(op.TextDelta); isDelta {
				followerTexts = append(followerTexts, d.Text)
			}
			return nil
		})
	}()

	waitForEntryRefs(t, &svc.streams, entry, 2)
	entry.releaseReader()
	svc.streams.release(ctx, svc, key, id, entry)

	select {
	case <-followerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("follower hung after leader canceled before turns.Read")
	}
	if followerErr != nil {
		t.Fatalf("follower err = %v, want nil", followerErr)
	}
	if followerRes.CompletedTurnClock == nil || *followerRes.CompletedTurnClock != 1 {
		t.Fatalf("follower settlement = %+v, want clock=1", followerRes)
	}
	if !slices.Equal(followerTexts, []string{"handoff"}) {
		t.Fatalf("follower texts = %v, want [handoff]", followerTexts)
	}
}

func waitForEntryRefs(t *testing.T, hub *streamHub, entry *streamEntry, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		hub.mu.Lock()
		refs := entry.refs
		hub.mu.Unlock()
		if refs >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for stream entry refs >= %d", want)
		}
		time.Sleep(time.Millisecond)
	}
}
