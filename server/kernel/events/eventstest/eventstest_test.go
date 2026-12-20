package eventstest_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"uuid"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
)

func TestFakePublisherRecordErrorsScopeSnapshotAndReset(t *testing.T) {
	t.Parallel()

	var _ events.Publisher = (*eventstest.FakePublisher)(nil)

	pub := &eventstest.FakePublisher{}
	tenantID := uuid.NewV7()

	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })
	ts, err := trace.ParseTraceState("k=v")
	if err != nil {
		t.Fatalf("ParseTraceState: %v", err)
	}
	tracedCtx, span := tp.Tracer("eventstest").Start(t.Context(), "publish")
	defer span.End()
	tracedCtx = trace.ContextWithSpanContext(tracedCtx, span.SpanContext().WithTraceState(ts))

	if err := pub.PublishTx(tracedCtx, dbtest.FakeTx(), events.Envelope{
		Source:   "test.domain",
		Type:     "test.item.created.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
	}); err != nil {
		t.Fatalf("PublishTx(tenant): %v", err)
	}
	if err := pub.PublishTx(t.Context(), dbtest.FakeGlobalTx(), events.Envelope{
		Source:      "test.domain",
		Type:        "test.global.changed.v1",
		Scope:       events.ScopeGlobal,
		TraceParent: "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01",
	}); err != nil {
		t.Fatalf("PublishTx(global): %v", err)
	}

	// Unspecified scope fails closed.
	if err := pub.PublishTx(t.Context(), dbtest.FakeTx(), events.Envelope{
		Source:   "test.domain",
		Type:     "test.missing_scope.v1",
		TenantID: tenantID,
	}); !errors.Is(err, events.ErrInvalidScope) {
		t.Fatalf("PublishTx(unspecified scope) err = %v, want ErrInvalidScope", err)
	}

	if pub.Len() != 2 || len(pub.Events) != 2 {
		t.Fatalf("Len=%d len(Events)=%d, want 2", pub.Len(), len(pub.Events))
	}
	snap := pub.Snapshot()
	if len(snap) != 2 || snap[0].Type != "test.item.created.v1" || snap[0].TraceParent == "" || snap[0].TraceState != "k=v" || snap[1].Type != "test.global.changed.v1" {
		t.Fatalf("unexpected Snapshot: %+v", snap)
	}
	// Mutating Snapshot must not mutate internal slice.
	snap[0].Type = "mutated"
	if pub.Events[0].Type != "test.item.created.v1" {
		t.Fatalf("Snapshot did not clone underlying slice: %q", pub.Events[0].Type)
	}

	// Err affects PublishTx for both tenant and global events.
	pubErr := errors.New("outbox unavailable")
	pub.Err = pubErr
	if err := pub.PublishTx(t.Context(), dbtest.FakeTx(), events.Envelope{Type: "test.fail2.v1", Scope: events.ScopeTenant, TenantID: tenantID}); !errors.Is(err, pubErr) {
		t.Fatalf("PublishTx err = %v, want %v", err, pubErr)
	}
	if err := pub.PublishTx(t.Context(), dbtest.FakeGlobalTx(), events.Envelope{Type: "test.fail3.v1", Scope: events.ScopeGlobal}); !errors.Is(err, pubErr) {
		t.Fatalf("PublishTx(global) err = %v, want %v", err, pubErr)
	}

	// Reset clears captured events without clearing Err.
	pub.Reset()
	if pub.Len() != 0 || len(pub.Snapshot()) != 0 || len(pub.Events) != 0 {
		t.Fatalf("Reset did not clear events: len=%d", pub.Len())
	}
	if err := pub.PublishTx(t.Context(), dbtest.FakeTx(), events.Envelope{Type: "still.err.v1", Scope: events.ScopeTenant, TenantID: tenantID}); !errors.Is(err, pubErr) {
		t.Fatalf("Reset must preserve Err: err=%v, want %v", err, pubErr)
	}
}

func TestFakePublisherConcurrentRaceFree(t *testing.T) {
	t.Parallel()

	pub := &eventstest.FakePublisher{}
	tenantID := uuid.NewV7()

	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			_ = pub.PublishTx(t.Context(), dbtest.FakeTx(), events.Envelope{Type: "test.tenant.v1", Scope: events.ScopeTenant, TenantID: tenantID})
			_ = pub.PublishTx(t.Context(), dbtest.FakeGlobalTx(), events.Envelope{Type: "test.global.v1", Scope: events.ScopeGlobal})
			_ = pub.Len()
			_ = pub.Snapshot()
		})
	}
	wg.Wait()

	if got := pub.Len(); got != 24 {
		t.Fatalf("Len() after concurrent publications = %d, want 24", got)
	}
	if snap := pub.Snapshot(); len(snap) != 24 {
		t.Fatalf("len(Snapshot()) = %d, want 24", len(snap))
	}
}

func TestTransportContractSuiteMemoryTransport(t *testing.T) {
	t.Parallel()

	eventstest.RunTransportContractSuite(t, func(*testing.T) eventstest.TransportContractHarness {
		tr := eventstest.NewMemoryTransport(&events.IngressPeerPolicy{
			Name:                "agent-core",
			AllowedSources:      []string{"agent-core"},
			AllowedTypePrefixes: []string{"agentcore."},
		})
		return eventstest.TransportContractHarness{
			Transport: tr,
			Drain:     tr.Drain,
			DeliverToUnregistered: func(ctx context.Context, consumerName string, evt events.StoredEvent) error {
				if err := tr.EnqueueForConsumer(consumerName, evt); err != nil {
					return err
				}
				return tr.DrainOnce(ctx)
			},
			OutboundRelayCount: tr.OutboundRelayCount,
			DiscardedCount:     tr.DiscardedCount,
		}
	})
}
