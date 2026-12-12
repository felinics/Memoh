package events_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

type fakeInboxMarkerRow struct {
	exists bool
}

type inboxPgxStub struct {
	pgx.Tx
	inbox map[string]bool
	state map[uuid.UUID]string
}

type stubTransactor struct {
	raw.GlobalHandle
	pgxStub         *inboxPgxStub
	inActiveTx      bool
	writeCount      int
	readCount       int
	enforceCtxAlive bool
	lastWriteHasDL  bool
}

func (r fakeInboxMarkerRow) Scan(dest ...any) error {
	if !r.exists {
		return pgx.ErrNoRows
	}
	if p, ok := dest[0].(*int); ok {
		*p = 1
	}
	return nil
}

func newInboxPgxStub() *inboxPgxStub {
	return &inboxPgxStub{
		inbox: make(map[string]bool),
		state: make(map[uuid.UUID]string),
	}
}

func (s *inboxPgxStub) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "FROM public.sys_event_inbox") {
		consumer, _ := args[0].(string)
		eventID, _ := args[1].(uuid.UUID)
		key := consumer + "|" + eventID.String()
		return fakeInboxMarkerRow{exists: s.inbox[key]}
	}
	return fakeInboxMarkerRow{exists: false}
}

func (s *inboxPgxStub) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "INSERT INTO public.sys_event_inbox"):
		consumer, _ := args[0].(string)
		eventID, _ := args[1].(uuid.UUID)
		key := consumer + "|" + eventID.String()
		if s.inbox[key] {
			return pgconn.NewCommandTag("INSERT 0 0"), nil
		}
		s.inbox[key] = true
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	case strings.Contains(sql, "INSERT INTO test_projection"):
		teamID, _ := args[0].(uuid.UUID)
		label, _ := args[1].(string)
		s.state[teamID] = label
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	default:
		return pgconn.NewCommandTag("OK"), nil
	}
}

func (t *stubTransactor) WithinTeamTx(
	ctx context.Context,
	_ uuid.UUID,
	_ *db.TxOptions,
	fn func(ctx context.Context, tx db.Tx) error,
) error {
	if t.enforceCtxAlive && ctx.Err() != nil {
		return ctx.Err()
	}
	if t.inActiveTx {
		return db.ErrNestedTx
	}
	_, t.lastWriteHasDL = ctx.Deadline()
	t.writeCount++
	inboxSnap := maps.Clone(t.pgxStub.inbox)
	stateSnap := maps.Clone(t.pgxStub.state)
	t.inActiveTx = true
	defer func() { t.inActiveTx = false }()

	if err := fn(ctx, raw.NewTx(t.pgxStub)); err != nil {
		t.pgxStub.inbox = inboxSnap
		t.pgxStub.state = stateSnap
		return err
	}
	return nil
}

func (t *stubTransactor) WithinTeamRead(
	ctx context.Context,
	_ uuid.UUID,
	fn func(ctx context.Context, r db.Reader) error,
) error {
	if t.enforceCtxAlive && ctx.Err() != nil {
		return ctx.Err()
	}
	if t.inActiveTx {
		return db.ErrNestedTx
	}
	t.readCount++
	t.inActiveTx = true
	defer func() { t.inActiveTx = false }()
	return fn(ctx, raw.NewTeamReader(t.pgxStub))
}

func (t *stubTransactor) WithinGlobalRead(
	ctx context.Context,
	_ *db.TxOptions,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	if t.enforceCtxAlive && ctx.Err() != nil {
		return ctx.Err()
	}
	if t.inActiveTx {
		return db.ErrNestedTx
	}
	t.readCount++
	t.inActiveTx = true
	defer func() { t.inActiveTx = false }()
	return fn(ctx, raw.NewGlobalReaderTx(t.pgxStub))
}

func (t *stubTransactor) WithinActorRead(
	ctx context.Context,
	actorID uuid.UUID,
	fn func(ctx context.Context, r db.GlobalReader) error,
) error {
	if actorID == uuid.Nil() {
		return db.ErrInvalidActorID
	}
	if t.enforceCtxAlive && ctx.Err() != nil {
		return ctx.Err()
	}
	if t.inActiveTx {
		return db.ErrNestedTx
	}
	t.readCount++
	t.inActiveTx = true
	defer func() { t.inActiveTx = false }()
	return fn(ctx, raw.NewGlobalReaderTx(t.pgxStub))
}

func (t *stubTransactor) WithinGlobalTx(
	ctx context.Context,
	_ *db.TxOptions,
	fn func(ctx context.Context, tx db.GlobalTx) error,
) error {
	if t.enforceCtxAlive && ctx.Err() != nil {
		return ctx.Err()
	}
	if t.inActiveTx {
		return db.ErrNestedTx
	}
	_, t.lastWriteHasDL = ctx.Deadline()
	t.writeCount++
	inboxSnap := maps.Clone(t.pgxStub.inbox)
	stateSnap := maps.Clone(t.pgxStub.state)
	t.inActiveTx = true
	defer func() { t.inActiveTx = false }()

	if err := fn(ctx, raw.NewGlobalTx(t.pgxStub)); err != nil {
		t.pgxStub.inbox = inboxSnap
		t.pgxStub.state = stateSnap
		return err
	}
	return nil
}

func TestSubscriberRegistryValidationLookupAndQueues(t *testing.T) {
	t.Parallel()

	reg := events.NewSubscriberRegistry()
	if reg.Count() != 0 {
		t.Fatalf("initial Count() = %d, want 0", reg.Count())
	}

	var order []string
	reg.Register(events.Subscriber{
		Name:       "alpha.consumer",
		EventTypes: []string{"iam.team.created.v1", "iam.team.deleted.v1"},
		HandleTx: func(_ context.Context, _ db.Tx, _ events.StoredEvent) error {
			order = append(order, "alpha")
			return nil
		},
	})
	reg.Register(events.Subscriber{
		Name:       "bravo.consumer",
		EventTypes: []string{"iam.team.created.v1"},
		Queue:      "outbound_webhooks",
		HandleEffect: func(_ context.Context, _ events.StoredEvent) error {
			order = append(order, "bravo")
			return nil
		},
	})

	if reg.Count() != 2 {
		t.Fatalf("Count() = %d, want 2", reg.Count())
	}

	queues := reg.Queues()
	wantQueues := []string{events.DefaultQueue, "outbound_webhooks"}
	if !slices.Equal(queues, wantQueues) {
		t.Fatalf("Queues() = %v, want %v", queues, wantQueues)
	}

	alphaSub, ok := reg.Lookup("alpha.consumer", "iam.team.deleted.v1")
	if !ok || alphaSub.Name != "alpha.consumer" || alphaSub.Queue != events.DefaultQueue || alphaSub.HandleTx == nil {
		t.Fatalf("unexpected Lookup(alpha.consumer, iam.team.deleted.v1): sub=%+v ok=%v", alphaSub, ok)
	}
	bravoSub, ok := reg.Lookup("bravo.consumer", "iam.team.created.v1")
	if !ok || bravoSub.Queue != "outbound_webhooks" || bravoSub.HandleEffect == nil {
		t.Fatalf("unexpected Lookup(bravo.consumer, iam.team.created.v1): sub=%+v ok=%v", bravoSub, ok)
	}
	if _, found := reg.Lookup("bravo.consumer", "iam.team.deleted.v1"); found {
		t.Fatal("expected Lookup miss for unregistered (bravo.consumer, iam.team.deleted.v1)")
	}

	createdSubs := reg.SubscribersFor("iam.team.created.v1")
	if len(createdSubs) != 2 || createdSubs[0].Name != "alpha.consumer" || createdSubs[1].Name != "bravo.consumer" {
		t.Fatalf("unexpected SubscribersFor(iam.team.created.v1): %+v", createdSubs)
	}
	if err := createdSubs[0].HandleTx(t.Context(), raw.NewFakeTx(), events.StoredEvent{}); err != nil {
		t.Fatalf("unexpected HandleTx error: %v", err)
	}
	if err := createdSubs[1].HandleEffect(t.Context(), events.StoredEvent{}); err != nil {
		t.Fatalf("unexpected HandleEffect error: %v", err)
	}
	if !slices.Equal(order, []string{"alpha", "bravo"}) {
		t.Fatalf("unexpected execution order: %v", order)
	}

	assertPanics(t, "empty name", func() {
		reg.Register(events.Subscriber{
			Name:         "  ",
			EventTypes:   []string{"iam.team.created.v1"},
			HandleEffect: func(context.Context, events.StoredEvent) error { return nil },
		})
	})
	assertPanics(t, "both handlers nil", func() {
		reg.Register(events.Subscriber{
			Name:       "charlie.consumer",
			EventTypes: []string{"iam.team.created.v1"},
		})
	})
	assertPanics(t, "both handlers non-nil", func() {
		reg.Register(events.Subscriber{
			Name:         "charlie.consumer",
			EventTypes:   []string{"iam.team.created.v1"},
			HandleTx:     func(context.Context, db.Tx, events.StoredEvent) error { return nil },
			HandleEffect: func(context.Context, events.StoredEvent) error { return nil },
		})
	})
	assertPanics(t, "empty event types", func() {
		reg.Register(events.Subscriber{
			Name:         "charlie.consumer",
			HandleEffect: func(context.Context, events.StoredEvent) error { return nil },
		})
	})
	assertPanics(t, "duplicate (Name, EventType)", func() {
		reg.Register(events.Subscriber{
			Name:         "alpha.consumer",
			EventTypes:   []string{"iam.team.created.v1"},
			HandleEffect: func(context.Context, events.StoredEvent) error { return nil },
		})
	})
}

func assertPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("expected panic for %s", label)
		}
	}()
	fn()
}

func TestDispatchSubscriberHandleTxSingleTxAtomicityAndIdempotency(t *testing.T) {
	t.Parallel()

	teamID := uuid.NewV7()
	eventID := uuid.NewV7()
	evt := events.StoredEvent{
		ID:          eventID,
		Source:      "domains/iam",
		Type:        "iam.team.created.v1",
		TeamID:      teamID,
		Subject:     teamID.String(),
		OccurredAt:  time.Now().UTC(),
		TraceParent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		Payload:     []byte(`{"slug":"acme"}`),
	}
	stub := newInboxPgxStub()
	runner := &stubTransactor{pgxStub: stub}

	failFirst := true
	sub := events.Subscriber{
		Name:       "projection.team_created",
		EventTypes: []string{"iam.team.created.v1"},
		HandleTx: func(txCtx context.Context, tx db.Tx, got events.StoredEvent) error {
			if !runner.inActiveTx {
				t.Fatal("expected HandleTx to execute inside active WithinTeamTx")
			}
			pgxTx := raw.UnwrapTx(tx)
			if _, err := pgxTx.Exec(txCtx, `INSERT INTO test_projection VALUES ($1, $2)`, got.TeamID, "provisioned"); err != nil {
				return err
			}
			if failFirst {
				failFirst = false
				return errors.New("simulated downstream write failure")
			}
			return nil
		},
	}

	// Attempt 1: HandleTx mutates test_projection on the shared tx and then errors -> BOTH test_projection AND sys_event_inbox roll back!
	executed, err := events.DispatchSubscriber(t.Context(), runner, sub, evt)
	if err == nil || executed {
		t.Fatalf("expected first DispatchSubscriber to fail and roll back, got executed=%v err=%v", executed, err)
	}
	if len(stub.state) != 0 || len(stub.inbox) != 0 {
		t.Fatalf("expected atomic rollback of both state and inbox, got state=%v inbox=%v", stub.state, stub.inbox)
	}

	// Attempt 2 (retry): commits both test_projection and sys_event_inbox in 1 WithinTeamTx!
	prevWrites := runner.writeCount
	executed, err = events.DispatchSubscriber(t.Context(), runner, sub, evt)
	if err != nil || !executed {
		t.Fatalf("expected retry DispatchSubscriber to commit, got executed=%v err=%v", executed, err)
	}
	if runner.writeCount-prevWrites != 1 {
		t.Fatalf("expected single WithinTeamTx for HandleTx commit, got %d", runner.writeCount-prevWrites)
	}
	if stub.state[teamID] != "provisioned" || !stub.inbox["projection.team_created|"+eventID.String()] {
		t.Fatalf("expected committed state and inbox row, got state=%v inbox=%v", stub.state, stub.inbox)
	}

	// Attempt 3 (duplicate delivery): ON CONFLICT DO NOTHING skips HandleTx and returns executed=false.
	executed, err = events.DispatchSubscriber(t.Context(), runner, sub, evt)
	if err != nil || executed {
		t.Fatalf("expected duplicate DispatchSubscriber to be a no-op, got executed=%v err=%v", executed, err)
	}
}

func TestDispatchSubscriberHandleEffectRunsOutsideTxAndRetriesBeforeCommit(t *testing.T) {
	t.Parallel()

	teamID := uuid.NewV7()
	eventID := uuid.NewV7()
	evt := events.StoredEvent{
		ID:         eventID,
		Source:     "domains/iam",
		Type:       "iam.team.created.v1",
		TeamID:     teamID,
		Subject:    teamID.String(),
		OccurredAt: time.Now().UTC(),
		Payload:    []byte(`{"slug":"acme"}`),
	}
	stub := newInboxPgxStub()
	runner := &stubTransactor{pgxStub: stub}

	calls := 0
	failFirst := true
	sub := events.Subscriber{
		Name:       "effect.outbound_webhook",
		EventTypes: []string{"iam.team.created.v1"},
		HandleEffect: func(_ context.Context, _ events.StoredEvent) error {
			if runner.inActiveTx {
				t.Fatal("HandleEffect must never execute inside an open DB transaction")
			}
			calls++
			if failFirst {
				failFirst = false
				return errors.New("transient HTTP 503")
			}
			return nil
		},
	}

	// Attempt 1: effect fails outside DB tx -> sys_event_inbox remains empty so retry will re-execute.
	executed, err := events.DispatchSubscriber(t.Context(), runner, sub, evt)
	if err == nil || executed {
		t.Fatalf("expected first HandleEffect dispatch to fail, got executed=%v err=%v", executed, err)
	}
	if len(stub.inbox) != 0 || calls != 1 {
		t.Fatalf("expected empty inbox after failed effect, got inbox=%v calls=%d", stub.inbox, calls)
	}

	// Attempt 2: effect succeeds outside DB tx -> short WithinTeamTx records sys_event_inbox.
	executed, err = events.DispatchSubscriber(t.Context(), runner, sub, evt)
	if err != nil || !executed || calls != 2 {
		t.Fatalf("expected retry HandleEffect to succeed, got executed=%v calls=%d err=%v", executed, calls, err)
	}

	// Attempt 3: WithinTeamRead detects existing sys_event_inbox row -> skips HandleEffect completely.
	executed, err = events.DispatchSubscriber(t.Context(), runner, sub, evt)
	if err != nil || executed || calls != 2 {
		t.Fatalf("expected duplicate HandleEffect to be skipped, got executed=%v calls=%d err=%v", executed, calls, err)
	}
}

func TestDirectInTxPublishAndInlinePayloadDeliverSubscriberEvent(t *testing.T) {
	t.Parallel()

	teamID := uuid.NewV7()
	eventID := uuid.NewV7()
	traceParent := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	stub := newInboxPgxStub()
	runner := &stubTransactor{pgxStub: stub}
	enq := &jobstest.FakeEnqueuer{}

	reg := events.NewSubscriberRegistry()
	callsAlpha := 0
	callsBravo := 0
	failBravoOnce := true

	wantReqID := telemetry.NewRequestID().String()
	var alphaTraceParent, alphaEventReqID, alphaCtxReqID string
	reg.Register(events.Subscriber{
		Name:       "sub.alpha_tx",
		EventTypes: []string{"iam.team.created.v1"},
		HandleTx: func(txCtx context.Context, tx db.Tx, got events.StoredEvent) error {
			callsAlpha++
			alphaTraceParent = got.TraceParent
			alphaEventReqID = got.RequestID
			alphaCtxReqID = telemetry.RequestIDFromContext(txCtx)
			if string(got.Payload) != `{"slug":"acme"}` {
				t.Fatalf("alpha payload = %q, want %q", got.Payload, `{"slug":"acme"}`)
			}
			_, err := raw.UnwrapTx(tx).Exec(txCtx, `INSERT INTO test_projection VALUES ($1, $2)`, got.TeamID, "alpha_ok")
			return err
		},
	})
	reg.Register(events.Subscriber{
		Name:       "sub.bravo_tx",
		EventTypes: []string{"iam.team.created.v1"},
		Queue:      "webhook_events",
		HandleTx: func(_ context.Context, _ db.Tx, got events.StoredEvent) error {
			callsBravo++
			if string(got.Payload) != `{"slug":"acme"}` {
				t.Fatalf("bravo payload = %q, want %q", got.Payload, `{"slug":"acme"}`)
			}
			if failBravoOnce {
				failBravoOnce = false
				return errors.New("webhook timeout")
			}
			return nil
		},
	})

	pub := events.NewTxPublisher(enq, reg)
	if err := pub.PublishTx(telemetry.WithRequestID(t.Context(), wantReqID), raw.NewTx(stub), events.Envelope{
		ID:          eventID,
		Source:      "domains/iam",
		Type:        "iam.team.created.v1",
		TeamID:      teamID,
		Subject:     teamID.String(),
		TraceParent: traceParent,
		Data:        map[string]string{"slug": "acme"},
	}); err != nil {
		t.Fatalf("PublishTx failed: %v", err)
	}
	if len(enq.Items) != 2 {
		t.Fatalf("expected 2 enqueued DeliverEventJobArgs, got %d", len(enq.Items))
	}

	jobAlpha, okA := enq.Items[0].Args.(events.DeliverEventJobArgs)
	jobBravo, okB := enq.Items[1].Args.(events.DeliverEventJobArgs)
	if !okA || !okB {
		t.Fatalf("expected DeliverEventJobArgs items, got %T and %T", enq.Items[0].Args, enq.Items[1].Args)
	}
	if jobAlpha.ConsumerName != "sub.alpha_tx" || enq.Items[0].Opts.Queue != events.DefaultQueue || jobAlpha.TraceParent != traceParent || jobAlpha.RequestID != wantReqID {
		t.Fatalf("unexpected alpha job: args=%+v opts=%+v", jobAlpha, enq.Items[0].Opts)
	}
	if jobBravo.ConsumerName != "sub.bravo_tx" || enq.Items[1].Opts.Queue != "webhook_events" {
		t.Fatalf("unexpected bravo job: args=%+v opts=%+v", jobBravo, enq.Items[1].Opts)
	}

	// Delivery reads directly from DeliverEventJobArgs with zero pre-read queries,
	// AND preserves original publisher TraceParent + RequestID even when the consumer runs under a distinct active span.
	consumerTP := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = consumerTP.Shutdown(context.WithoutCancel(t.Context())) })
	consumerCtx, consumerSpan := consumerTP.Tracer("worker").Start(t.Context(), "river.work/deliver")
	ranAlpha, err := events.DeliverSubscriberEvent(consumerCtx, runner, reg, jobAlpha)
	consumerSpan.End()
	if err != nil || !ranAlpha {
		t.Fatalf("DeliverSubscriberEvent(alpha) failed: ran=%v err=%v", ranAlpha, err)
	}
	if alphaTraceParent != traceParent {
		t.Fatalf("inline delivery overwrote publisher TraceParent: got %q, want %q", alphaTraceParent, traceParent)
	}
	if alphaEventReqID != wantReqID || alphaCtxReqID != wantReqID {
		t.Fatalf("inline delivery RequestID mismatch: evt=%q ctx=%q, want %q", alphaEventReqID, alphaCtxReqID, wantReqID)
	}
	ranBravo, err := events.DeliverSubscriberEvent(t.Context(), runner, reg, jobBravo)
	if err == nil || ranBravo {
		t.Fatalf("expected first DeliverSubscriberEvent(bravo) to fail, got ran=%v err=%v", ranBravo, err)
	}
	if stub.state[teamID] != "alpha_ok" || !stub.inbox["sub.alpha_tx|"+eventID.String()] {
		t.Fatalf("expected sub.alpha_tx to remain committed despite bravo failure, state=%v inbox=%v", stub.state, stub.inbox)
	}
	if stub.inbox["sub.bravo_tx|"+eventID.String()] {
		t.Fatal("expected failed sub.bravo_tx not to record inbox row")
	}

	// Retry only the failing delivery.
	ranBravo, err = events.DeliverSubscriberEvent(t.Context(), runner, reg, jobBravo)
	if err != nil || !ranBravo || callsAlpha != 1 || callsBravo != 2 {
		t.Fatalf("retry DeliverSubscriberEvent(bravo): ran=%v callsAlpha=%d callsBravo=%d err=%v", ranBravo, callsAlpha, callsBravo, err)
	}
	if runner.readCount != 0 {
		t.Fatalf("expected inline payload delivery to skip pre-read queries, got readCount=%d", runner.readCount)
	}

	if ran, dupErr := events.DeliverSubscriberEvent(t.Context(), runner, reg, jobAlpha); dupErr != nil || ran {
		t.Fatalf("duplicate alpha delivery: ran=%v err=%v", ran, dupErr)
	}
	if ran, dupErr := events.DeliverSubscriberEvent(t.Context(), runner, reg, jobBravo); dupErr != nil || ran {
		t.Fatalf("duplicate bravo delivery: ran=%v err=%v", ran, dupErr)
	}
}

func TestGlobalEventPublishAndHandleGlobalTx(t *testing.T) {
	t.Parallel()

	eventID := uuid.NewV7()
	userID := uuid.NewV7()
	stub := newInboxPgxStub()
	runner := &stubTransactor{pgxStub: stub}
	enq := &jobstest.FakeEnqueuer{}

	reg := events.NewSubscriberRegistry()
	var globalTxCalls, effectCalls int
	failGlobalFirst := true

	reg.Register(events.Subscriber{
		Name:       "global.cleanup",
		EventTypes: []string{"iam.user.deleted.v1"},
		HandleGlobalTx: func(ctx context.Context, tx db.GlobalTx, evt events.StoredEvent) error {
			globalTxCalls++
			if evt.TeamID != uuid.Nil() || evt.ID != eventID {
				t.Fatalf("unexpected global event: %+v", evt)
			}
			_, execErr := raw.UnwrapGlobalTx(tx).Exec(ctx, `INSERT INTO test_projection VALUES ($1, $2)`, uuid.Nil(), "wiped")
			if execErr != nil {
				return execErr
			}
			if failGlobalFirst {
				failGlobalFirst = false
				return errors.New("transient global tx failure")
			}
			return nil
		},
	})
	reg.Register(events.Subscriber{
		Name:       "global.audit_hook",
		EventTypes: []string{"iam.user.deleted.v1"},
		Queue:      "global_effects",
		HandleEffect: func(_ context.Context, evt events.StoredEvent) error {
			effectCalls++
			if evt.TeamID != uuid.Nil() || evt.ID != eventID {
				t.Fatalf("unexpected global effect event: %+v", evt)
			}
			return nil
		},
	})

	// PublishGlobalTx must directly batch-enqueue 2 DeliverEventJobArgs with TeamID == uuid.Nil().
	pub := events.NewTxPublisher(enq, reg)
	if err := pub.PublishGlobalTx(t.Context(), raw.NewGlobalTx(stub), events.Envelope{
		ID:      eventID,
		Source:  "domains/iam",
		Type:    "iam.user.deleted.v1",
		Subject: userID.String(),
		Data:    map[string]string{"user_id": userID.String()},
	}); err != nil {
		t.Fatalf("PublishGlobalTx failed: %v", err)
	}
	if len(enq.Items) != 2 {
		t.Fatalf("expected 2 enqueued DeliverEventJobArgs, got %d", len(enq.Items))
	}
	deliver0, ok0 := enq.Items[0].Args.(events.DeliverEventJobArgs)
	deliver1, ok1 := enq.Items[1].Args.(events.DeliverEventJobArgs)
	if !ok0 || !ok1 || deliver0.TeamID != uuid.Nil() || len(deliver0.Payload) == 0 {
		t.Fatalf("unexpected global DeliverEventJobArgs: %+v, %+v", enq.Items[0].Args, enq.Items[1].Args)
	}

	// First HandleGlobalTx fails and rolls back sys_event_inbox + projection.
	ran, err := events.DeliverSubscriberEvent(t.Context(), runner, reg, deliver0)
	if err == nil || ran || stub.state[uuid.Nil()] != "" {
		t.Fatalf("expected rollback on first global HandleGlobalTx, got ran=%v err=%v state=%v", ran, err, stub.state)
	}
	// Retry succeeds atomically; duplicate delivery is idempotent no-op.
	if ran, err = events.DeliverSubscriberEvent(t.Context(), runner, reg, deliver0); err != nil || !ran || stub.state[uuid.Nil()] != "wiped" {
		t.Fatalf("retry global HandleGlobalTx failed: ran=%v err=%v state=%v", ran, err, stub.state)
	}
	if ran, err = events.DeliverSubscriberEvent(t.Context(), runner, reg, deliver0); err != nil || ran || globalTxCalls != 2 {
		t.Fatalf("duplicate global HandleGlobalTx should be no-op: ran=%v calls=%d err=%v", ran, globalTxCalls, err)
	}
	if runner.readCount != 0 {
		t.Fatalf("expected global HandleGlobalTx delivery to skip pre-read queries, got readCount=%d", runner.readCount)
	}

	// Global HandleEffect runs once and is idempotent on replay.
	if ran, err = events.DeliverSubscriberEvent(t.Context(), runner, reg, deliver1); err != nil || !ran || effectCalls != 1 {
		t.Fatalf("first global HandleEffect failed: ran=%v calls=%d err=%v", ran, effectCalls, err)
	}
	if ran, err = events.DeliverSubscriberEvent(t.Context(), runner, reg, deliver1); err != nil || ran || effectCalls != 1 {
		t.Fatalf("duplicate global HandleEffect should be no-op: ran=%v calls=%d err=%v", ran, effectCalls, err)
	}
}

func TestEventsPublishAndDeliverTelemetry(t *testing.T) {
	t.Parallel()

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
		_ = mp.Shutdown(context.WithoutCancel(t.Context()))
	})

	teamID := uuid.NewV7()
	eventID := uuid.NewV7()
	stub := newInboxPgxStub()
	runner := &stubTransactor{pgxStub: stub}
	enq := &jobstest.FakeEnqueuer{}

	reg := events.NewSubscriberRegistry(
		events.WithSubscriberMeterProvider(mp),
		events.WithSubscriberTracerProvider(tp),
	)
	attempts := 0
	reg.Register(events.Subscriber{
		Name:       "billing.sync",
		EventTypes: []string{"iam.team.created.v1"},
		HandleTx: func(context.Context, db.Tx, events.StoredEvent) error {
			attempts++
			if attempts == 1 {
				return errors.New("transient projection failure")
			}
			return nil
		},
	})

	pub := events.NewTxPublisher(enq, reg, events.WithPublisherMeterProvider(mp))
	if err := pub.PublishTx(t.Context(), raw.NewTx(stub), events.Envelope{
		ID:      eventID,
		Source:  "domains/iam",
		Type:    "iam.team.created.v1",
		TeamID:  teamID,
		Subject: teamID.String(),
		Data:    map[string]string{"slug": "acme"},
	}); err != nil {
		t.Fatalf("PublishTx failed: %v", err)
	}
	if len(enq.Items) != 1 {
		t.Fatalf("expected 1 enqueued delivery job, got %d", len(enq.Items))
	}
	deliverArgs, ok := enq.Items[0].Args.(events.DeliverEventJobArgs)
	if !ok {
		t.Fatalf("expected DeliverEventJobArgs, got %T", enq.Items[0].Args)
	}

	parentCtx, parentSpan := tp.Tracer("worker").Start(t.Context(), "river.work/kernel.domain_event_deliver")
	diagCtx, diagBag := telemetry.WithDiagnosticTags(parentCtx)
	// 1. failed
	if ran, err := events.DeliverSubscriberEvent(diagCtx, runner, reg, deliverArgs); err == nil || ran {
		t.Fatalf("expected first delivery to fail, got ran=%v err=%v", ran, err)
	}
	if tags := diagBag.Snapshot(); tags["events.consumer"] != "billing.sync" || tags["events.type"] != "iam.team.created.v1" || tags["events.id"] != eventID.String() {
		t.Fatalf("expected DiagnosticTags populated on failed subscriber delivery, got %+v", tags)
	}
	// 2. processed
	if ran, err := events.DeliverSubscriberEvent(parentCtx, runner, reg, deliverArgs); err != nil || !ran {
		t.Fatalf("expected retry delivery to succeed, got ran=%v err=%v", ran, err)
	}
	// 3. deduplicated
	if ran, err := events.DeliverSubscriberEvent(parentCtx, runner, reg, deliverArgs); err != nil || ran {
		t.Fatalf("expected duplicate delivery to deduplicate, got ran=%v err=%v", ran, err)
	}
	parentSpan.End()

	spans := memExp.GetSpans()
	var childConsumeSpans int
	var sawErrorSpan bool
	var sawEventIDAttr bool
	for _, sp := range spans {
		if sp.Name == "events.consume/billing.sync" {
			childConsumeSpans++
			if sp.Parent.SpanID() != parentSpan.SpanContext().SpanID() {
				t.Fatalf("expected events.consume/billing.sync to be child of parent span, got parent=%s", sp.Parent.SpanID())
			}
			if sp.Status.Code == codes.Error {
				sawErrorSpan = true
			}
			for _, kv := range sp.Attributes {
				if kv.Key == "events.id" && kv.Value.AsString() == eventID.String() {
					sawEventIDAttr = true
				}
			}
		}
	}
	if childConsumeSpans != 3 || !sawErrorSpan || !sawEventIDAttr {
		t.Fatalf("expected 3 events.consume/billing.sync child spans with error=%v eventIDAttr=%v, got count=%d", sawErrorSpan, sawEventIDAttr, childConsumeSpans)
	}

	var rm metricdata.ResourceMetrics
	if err := metricReader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect metrics: %v", err)
	}
	var publishedCount int64
	outcomes := make(map[string]int64)
	var durationCount uint64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "events.published":
				if m.Unit != "{event}" {
					t.Fatalf("events.published Unit = %q, want {event}", m.Unit)
				}
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						src, _ := dp.Attributes.Value("source")
						typ, _ := dp.Attributes.Value("event_type")
						if src.AsString() == "domains/iam" && typ.AsString() == "iam.team.created.v1" {
							publishedCount += dp.Value
						}
					}
				}
			case "events.inbox.outcomes":
				if m.Unit != "{event}" {
					t.Fatalf("events.inbox.outcomes Unit = %q, want {event}", m.Unit)
				}
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						c, _ := dp.Attributes.Value("consumer")
						o, _ := dp.Attributes.Value("outcome")
						outcomes[c.AsString()+"/"+o.AsString()] = dp.Value
					}
				}
			case "events.subscriber.duration":
				if m.Unit != "s" {
					t.Fatalf("events.subscriber.duration Unit = %q, want s", m.Unit)
				}
				if h, ok := m.Data.(metricdata.Histogram[float64]); ok {
					for _, dp := range h.DataPoints {
						durationCount += dp.Count
					}
				}
			}
		}
	}
	if publishedCount != 1 || durationCount != 3 {
		t.Fatalf("publishedCount=%d durationCount=%d, want 1 and 3", publishedCount, durationCount)
	}
	for _, wantKey := range []string{"billing.sync/failed", "billing.sync/processed", "billing.sync/deduplicated"} {
		if outcomes[wantKey] != 1 {
			t.Fatalf("expected inbox outcome[%s]=1, got %+v", wantKey, outcomes)
		}
	}
}

func TestDispatchSubscriberHandleEffectNilTransactorAndCancelRace(t *testing.T) {
	t.Parallel()

	// 1. Nil Transactor returns an error cleanly without running HandleEffect.
	globalEvt := events.StoredEvent{
		ID:         uuid.NewV7(),
		Source:     "domains/iam",
		Type:       "iam.user.deleted.v1",
		TeamID:     uuid.Nil(),
		Subject:    "usr_1",
		OccurredAt: time.Now().UTC(),
		Payload:    []byte(`{}`),
	}
	globalSub := events.Subscriber{
		Name:       "effect.global_cleanup",
		EventTypes: []string{"iam.user.deleted.v1"},
		HandleEffect: func(context.Context, events.StoredEvent) error {
			t.Fatal("HandleEffect must not run when Transactor is nil")
			return nil
		},
	}
	if ran, err := events.DispatchSubscriber(t.Context(), nil, globalSub, globalEvt); err == nil || ran {
		t.Fatalf("expected error for nil Transactor, got ran=%v err=%v", ran, err)
	}

	// 2. Late context cancellation right after HandleEffect succeeds must still persist sys_event_inbox
	//    under a detached bounded context for both team-scoped and global events.
	for _, tc := range []struct {
		name   string
		teamID uuid.UUID
	}{
		{name: "team_scoped", teamID: uuid.NewV7()},
		{name: "global", teamID: uuid.Nil()},
	} {
		evt := events.StoredEvent{
			ID:         uuid.NewV7(),
			Source:     "domains/iam",
			Type:       "iam.team.created.v1",
			TeamID:     tc.teamID,
			Subject:    "sub",
			OccurredAt: time.Now().UTC(),
			Payload:    []byte(`{}`),
		}
		stub := newInboxPgxStub()
		runner := &stubTransactor{pgxStub: stub, enforceCtxAlive: true}

		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		sub := events.Subscriber{
			Name:       "effect.cancel_race_" + tc.name,
			EventTypes: []string{"iam.team.created.v1"},
			HandleEffect: func(context.Context, events.StoredEvent) error {
				calls++
				cancel()
				return nil
			},
		}

		ran, err := events.DispatchSubscriber(ctx, runner, sub, evt)
		if err != nil || !ran || calls != 1 {
			t.Fatalf("%s: expected detached inbox claim to succeed after cancel, got ran=%v calls=%d err=%v", tc.name, ran, calls, err)
		}
		if !runner.lastWriteHasDL {
			t.Fatalf("%s: expected detached inbox claim context to carry a bounded timeout deadline", tc.name)
		}
		if !stub.inbox[sub.Name+"|"+evt.ID.String()] {
			t.Fatalf("%s: expected sys_event_inbox row to be persisted, got %v", tc.name, stub.inbox)
		}

		// Replay must deduplicate without re-executing HandleEffect.
		ran, err = events.DispatchSubscriber(t.Context(), runner, sub, evt)
		if err != nil || ran || calls != 1 {
			t.Fatalf("%s: expected replay after detached claim to deduplicate, got ran=%v calls=%d err=%v", tc.name, ran, calls, err)
		}
	}
}
