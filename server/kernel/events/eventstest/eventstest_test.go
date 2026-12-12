package eventstest_test

import (
	"errors"
	"sync"
	"testing"
	"uuid"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
)

func TestFakePublisherRecordErrorsSnapshotAndReset(t *testing.T) {
	t.Parallel()

	var (
		_ events.Publisher       = (*eventstest.FakePublisher)(nil)
		_ events.GlobalPublisher = (*eventstest.FakePublisher)(nil)
	)

	pub := &eventstest.FakePublisher{}
	teamID := uuid.NewV7()

	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })
	tracedCtx, span := tp.Tracer("eventstest").Start(t.Context(), "publish")
	defer span.End()

	if err := pub.PublishTx(tracedCtx, dbtest.FakeTx(), events.Envelope{
		Source: "test.domain",
		Type:   "test.item.created.v1",
		TeamID: teamID,
	}); err != nil {
		t.Fatalf("PublishTx: %v", err)
	}
	if err := pub.PublishGlobalTx(t.Context(), dbtest.FakeGlobalTx(), events.Envelope{
		Source:      "test.domain",
		Type:        "test.global.changed.v1",
		TraceParent: "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01",
	}); err != nil {
		t.Fatalf("PublishGlobalTx: %v", err)
	}

	if pub.Len() != 2 || len(pub.Events) != 2 {
		t.Fatalf("Len=%d len(Events)=%d, want 2", pub.Len(), len(pub.Events))
	}
	snap := pub.Snapshot()
	if len(snap) != 2 || snap[0].Type != "test.item.created.v1" || snap[0].TraceParent == "" || snap[1].Type != "test.global.changed.v1" {
		t.Fatalf("unexpected Snapshot: %+v", snap)
	}
	// Mutating Snapshot must not mutate internal slice.
	snap[0].Type = "mutated"
	if pub.Events[0].Type != "test.item.created.v1" {
		t.Fatalf("Snapshot did not clone underlying slice: %q", pub.Events[0].Type)
	}

	// GlobalErr affects only PublishGlobalTx.
	globalErr := errors.New("global publish failed")
	pub.GlobalErr = globalErr
	if err := pub.PublishTx(t.Context(), dbtest.FakeTx(), events.Envelope{Type: "test.ok.v1", TeamID: teamID}); err != nil {
		t.Fatalf("PublishTx should succeed when only GlobalErr is set: %v", err)
	}
	if err := pub.PublishGlobalTx(t.Context(), dbtest.FakeGlobalTx(), events.Envelope{Type: "test.fail.v1"}); !errors.Is(err, globalErr) {
		t.Fatalf("PublishGlobalTx err = %v, want %v", err, globalErr)
	}
	if pub.Len() != 3 {
		t.Fatalf("failed PublishGlobalTx must not append: Len=%d, want 3", pub.Len())
	}

	// Err affects PublishTx and falls back for PublishGlobalTx when GlobalErr is nil.
	pubErr := errors.New("outbox unavailable")
	pub.Err = pubErr
	if err := pub.PublishTx(t.Context(), dbtest.FakeTx(), events.Envelope{Type: "test.fail2.v1", TeamID: teamID}); !errors.Is(err, pubErr) {
		t.Fatalf("PublishTx err = %v, want %v", err, pubErr)
	}
	if err := pub.PublishGlobalTx(t.Context(), dbtest.FakeGlobalTx(), events.Envelope{Type: "test.fail3.v1"}); !errors.Is(err, globalErr) {
		t.Fatalf("GlobalErr should override Err: err=%v, want %v", err, globalErr)
	}
	pub.GlobalErr = nil
	if err := pub.PublishGlobalTx(t.Context(), dbtest.FakeGlobalTx(), events.Envelope{Type: "test.fail4.v1"}); !errors.Is(err, pubErr) {
		t.Fatalf("Err should fall back on PublishGlobalTx when GlobalErr is nil: err=%v, want %v", err, pubErr)
	}

	// Reset clears captured events without clearing Err.
	pub.Reset()
	if pub.Len() != 0 || len(pub.Snapshot()) != 0 || len(pub.Events) != 0 {
		t.Fatalf("Reset did not clear events: len=%d", pub.Len())
	}
	if err := pub.PublishTx(t.Context(), dbtest.FakeTx(), events.Envelope{Type: "still.err.v1", TeamID: teamID}); !errors.Is(err, pubErr) {
		t.Fatalf("Reset must preserve Err: err=%v, want %v", err, pubErr)
	}
}

func TestFakePublisherConcurrentRaceFree(t *testing.T) {
	t.Parallel()

	pub := &eventstest.FakePublisher{}
	teamID := uuid.NewV7()

	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			_ = pub.PublishTx(t.Context(), dbtest.FakeTx(), events.Envelope{Type: "test.team.v1", TeamID: teamID})
			_ = pub.PublishGlobalTx(t.Context(), dbtest.FakeGlobalTx(), events.Envelope{Type: "test.global.v1"})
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
