// Package eventstest provides an in-memory events.Publisher fake for unit testing domain services.
package eventstest

import (
	"context"
	"slices"
	"sync"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

var (
	_ events.Publisher       = (*FakePublisher)(nil)
	_ events.GlobalPublisher = (*FakePublisher)(nil)
)

// FakePublisher captures published domain events in memory without touching PostgreSQL.
type FakePublisher struct {
	mu sync.Mutex
	// Events stores captured CloudEvents envelopes in publication order.
	// Concurrent readers should prefer Snapshot or Len.
	Events []events.Envelope
	// Err optionally injects an error returned by PublishTx (and by PublishGlobalTx when GlobalErr is nil).
	Err error
	// GlobalErr optionally injects an error returned by PublishGlobalTx (overrides Err for global events).
	GlobalErr error
}

// PublishTx captures active W3C traceparent onto evt (if unset) and appends evt to f.Events in memory.
func (f *FakePublisher) PublishTx(ctx context.Context, _ db.Tx, evt events.Envelope) error {
	return f.record(ctx, evt, false)
}

// PublishGlobalTx captures active W3C traceparent onto evt (if unset) and appends global events in memory.
func (f *FakePublisher) PublishGlobalTx(ctx context.Context, _ db.GlobalTx, evt events.Envelope) error {
	return f.record(ctx, evt, true)
}

// Snapshot returns a concurrency-safe copy of all captured CloudEvents envelopes in publication order.
func (f *FakePublisher) Snapshot() []events.Envelope {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Events)
}

// Len returns the number of captured CloudEvents envelopes.
func (f *FakePublisher) Len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.Events)
}

// Reset clears all captured CloudEvents envelopes without altering Err or GlobalErr.
func (f *FakePublisher) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Events = nil
}

func (f *FakePublisher) record(ctx context.Context, evt events.Envelope, isGlobal bool) error {
	evt.TraceParent = events.CaptureTraceParent(ctx, evt.TraceParent)
	f.mu.Lock()
	defer f.mu.Unlock()
	if isGlobal && f.GlobalErr != nil {
		return f.GlobalErr
	}
	if f.Err != nil {
		return f.Err
	}
	f.Events = append(f.Events, evt)
	return nil
}
