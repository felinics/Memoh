package sessionoperator

import (
	"context"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

const observeCoalesceWindow = 20 * time.Millisecond

type observeHubKey struct {
	tenantID     uuid.UUID
	actorID      uuid.UUID
	conversation string
}

type observeHub struct {
	mu      sync.Mutex
	entries map[observeHubKey]*observeEntry
}

type observeEntry struct {
	mu      sync.Mutex
	seq     uint64
	view    op.Observation
	err     error
	done    bool
	changed chan struct{}
	refs    int
	cancel  context.CancelFunc
}

func (h *observeHub) acquire(ctx context.Context, o *observer, key store.TurnKey, conversation string) *observeEntry {
	hk := observeHubKey{tenantID: o.tenant, actorID: o.actor, conversation: conversation}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = make(map[observeHubKey]*observeEntry)
	}
	if existing, ok := h.entries[hk]; ok {
		existing.mu.Lock()
		alive := !existing.done
		existing.mu.Unlock()
		if alive {
			existing.refs++
			return existing
		}
	}
	pumpCtx, cancel := detachedHubContext(ctx, o.svc.observers)
	entry := &observeEntry{
		changed: make(chan struct{}),
		refs:    1,
		cancel:  cancel,
	}
	h.entries[hk] = entry
	go entry.runPump(pumpCtx, o, key, conversation)
	return entry
}

func (h *observeHub) release(o *observer, conversation string, entry *observeEntry) {
	hk := observeHubKey{tenantID: o.tenant, actorID: o.actor, conversation: conversation}
	h.mu.Lock()
	entry.refs--
	var cancel context.CancelFunc
	if entry.refs <= 0 {
		cancel = entry.cancel
		if h.entries[hk] == entry {
			delete(h.entries, hk)
		}
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *observeEntry) runPump(ctx context.Context, o *observer, key store.TurnKey, conversation string) {
	sub, err := o.svc.turns.SubscribeState(ctx, key)
	if err != nil {
		e.finish(err)
		return
	}
	defer turncontrol.CloseSubscription(ctx, o.svc.logger, sub)

	for {
		view, snapErr := o.snapshot(ctx, key, conversation)
		if snapErr != nil {
			e.finish(snapErr)
			return
		}
		e.publish(view)
		if _, nextErr := sub.Next(ctx); nextErr != nil {
			e.finish(subscriptionError(nextErr))
			return
		}
		if view.TurnOpen {
			// Coalesce rapid active-turn state transitions (Acquire -> Ack -> SetPhase -> Finish)
			// into a single PostgreSQL snapshot while still delivering initial and idle transitions immediately.
			if !waitObserveCoalesce(ctx, observeCoalesceWindow) {
				e.finish(ctx.Err())
				return
			}
			_ = sub.Drain()
		}
	}
}

func waitObserveCoalesce(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *observeEntry) publish(view op.Observation) {
	e.mu.Lock()
	e.view = view
	e.seq++
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

func (e *observeEntry) finish(err error) {
	e.mu.Lock()
	e.err = err
	e.done = true
	close(e.changed)
	e.mu.Unlock()
}

func (o *observer) observeShared(ctx context.Context, key store.TurnKey, conversation string, emit func(op.Observation) error) error {
	entry := o.svc.observe.acquire(ctx, o, key, conversation)
	defer o.svc.observe.release(o, conversation, entry)

	var lastSeq uint64
	for {
		entry.mu.Lock()
		if entry.seq > lastSeq {
			view := entry.view
			lastSeq = entry.seq
			entry.mu.Unlock()
			if err := emit(view); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			continue
		}
		if entry.done {
			err := entry.err
			entry.mu.Unlock()
			return err
		}
		waitCh := entry.changed
		entry.mu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
