// Package eventstest provides an in-memory events.Publisher fake, an in-memory EventTransport,
// and a parameterized transport contract suite for certifying EventTransport implementations.
package eventstest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

var _ events.Publisher = (*FakePublisher)(nil)

// FakePublisher captures published domain events in memory without touching PostgreSQL.
type FakePublisher struct {
	mu sync.Mutex
	// Events stores captured CloudEvents envelopes in publication order.
	// Concurrent readers should prefer Snapshot or Len.
	Events []events.Envelope
	// Err optionally injects an error returned by PublishTx.
	Err error
}

// PublishTx validates scope/tenant invariants, captures active W3C trace context onto evt (if unset),
// and appends evt to f.Events in memory.
func (f *FakePublisher) PublishTx(ctx context.Context, _ db.WriteTx, evt events.Envelope) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if err := validateFakeEnvelopeScope(evt); err != nil {
		return err
	}
	evt.TraceParent = events.CaptureTraceParent(ctx, evt.TraceParent)
	evt.TraceState = events.CaptureTraceState(ctx, evt.TraceState)
	f.Events = append(f.Events, evt)
	return nil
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

// Reset clears all captured CloudEvents envelopes without altering Err.
func (f *FakePublisher) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Events = nil
}

func validateFakeEnvelopeScope(evt events.Envelope) error {
	if strings.TrimSpace(evt.Type) == "" {
		return fmt.Errorf("%w: event type is required", events.ErrInvalidEvent)
	}
	switch evt.Scope {
	case events.ScopeTenant:
		if evt.TenantID == uuid.Nil() {
			return fmt.Errorf("%w: tenant-scoped event %q requires non-nil tenant_id", events.ErrInvalidScope, evt.Type)
		}
		return nil
	case events.ScopeGlobal:
		if evt.TenantID != uuid.Nil() {
			return fmt.Errorf("%w: global event %q cannot carry a non-nil tenant_id", events.ErrInvalidScope, evt.Type)
		}
		return nil
	case events.ScopeUnspecified:
		return fmt.Errorf("%w: event %q requires explicit ScopeTenant or ScopeGlobal", events.ErrInvalidScope, evt.Type)
	default:
		return fmt.Errorf("%w: event %q has unsupported scope %d", events.ErrInvalidScope, evt.Type, evt.Scope)
	}
}
