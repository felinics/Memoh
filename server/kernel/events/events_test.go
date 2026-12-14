package events_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

type recordingPgxTx struct {
	pgx.Tx
	execCount int
}

func (r *recordingPgxTx) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	r.execCount++
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestTxPublisherZeroSubscribersSkipsDBWritesAndRiverEnqueue(t *testing.T) {
	t.Parallel()

	recTx := &recordingPgxTx{}
	tx := raw.NewTx(recTx)
	globalTx := raw.NewGlobalTx(recTx)
	enq := &jobstest.FakeEnqueuer{}
	reg := events.NewSubscriberRegistry()
	reg.Register(events.Subscriber{
		Name:         "unrelated.sub",
		EventTypes:   []string{"billing.invoice.paid.v1"},
		HandleEffect: func(context.Context, events.StoredEvent) error { return nil },
	})

	pub := events.NewTxPublisher(enq, reg)
	teamID := uuid.NewV7()
	if err := pub.PublishTx(t.Context(), tx, events.Envelope{
		Source:  "domains/iam",
		Type:    "iam.team.created.v1",
		TeamID:  teamID,
		Subject: teamID.String(),
		Data:    map[string]string{"slug": "acme"},
	}); err != nil {
		t.Fatalf("PublishTx failed: %v", err)
	}
	if err := pub.PublishGlobalTx(t.Context(), globalTx, events.Envelope{
		Source:  "domains/iam",
		Type:    "iam.user.created.v1",
		Subject: uuid.NewV7().String(),
		Data:    map[string]string{"kind": "global"},
	}); err != nil {
		t.Fatalf("PublishGlobalTx failed: %v", err)
	}

	if recTx.execCount != 0 {
		t.Fatalf("DB exec count = %d, want 0 when 0 subscribers match", recTx.execCount)
	}
	if len(enq.Items) != 0 {
		t.Fatalf("expected 0 enqueued River jobs when 0 subscribers match, got %d", len(enq.Items))
	}
}

func TestTxPublisherCapturesTraceparentAndInlinePayload(t *testing.T) {
	t.Parallel()

	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })

	wantReqID := telemetry.NewRequestID().String()
	spanCtx, span := tp.Tracer("iam").Start(telemetry.WithRequestID(t.Context(), wantReqID), "create_team")
	defer span.End()

	recTx := &recordingPgxTx{}
	tx := raw.NewTx(recTx)
	enq := &jobstest.FakeEnqueuer{}
	reg := events.NewSubscriberRegistry()
	reg.Register(events.Subscriber{
		Name:       "audit.recorder",
		EventTypes: []string{"iam.team.created.v1"},
		HandleTx:   func(context.Context, db.Tx, events.StoredEvent) error { return nil },
	})
	reg.Register(events.Subscriber{
		Name:         "billing.sync",
		EventTypes:   []string{"iam.team.created.v1"},
		Queue:        "billing_events",
		HandleEffect: func(context.Context, events.StoredEvent) error { return nil },
	})

	pub := events.NewTxPublisher(enq, reg)

	teamID := uuid.NewV7()
	err := pub.PublishTx(spanCtx, tx, events.Envelope{
		Source:  "domains/iam",
		Type:    "iam.team.created.v1",
		TeamID:  teamID,
		Subject: teamID.String(),
		Data:    map[string]string{"slug": "acme"},
	})
	if err != nil {
		t.Fatalf("PublishTx failed: %v", err)
	}

	if recTx.execCount != 0 {
		t.Fatalf("direct SQL exec count = %d, want 0 (River enqueuer is the transactional outbox)", recTx.execCount)
	}

	if len(enq.Items) != 2 {
		t.Fatalf("enqueued items = %d, want 2", len(enq.Items))
	}
	deliver0, ok0 := enq.Items[0].Args.(events.DeliverEventJobArgs)
	deliver1, ok1 := enq.Items[1].Args.(events.DeliverEventJobArgs)
	if !ok0 || !ok1 {
		t.Fatalf("expected events.DeliverEventJobArgs, got %T and %T", enq.Items[0].Args, enq.Items[1].Args)
	}
	if enq.Items[0].Opts.Queue != events.DefaultQueue || enq.Items[1].Opts.Queue != "billing_events" {
		t.Fatalf("unexpected queues: %q, %q", enq.Items[0].Opts.Queue, enq.Items[1].Opts.Queue)
	}
	if !strings.Contains(deliver0.TraceParent, span.SpanContext().TraceID().String()) {
		t.Fatalf("DeliverEventJobArgs.TraceParent %q missing active TraceID %s", deliver0.TraceParent, span.SpanContext().TraceID())
	}
	if deliver1.ConsumerName != "billing.sync" || string(deliver1.Payload) != `{"slug":"acme"}` || deliver1.TraceParent != deliver0.TraceParent || deliver1.RequestID != wantReqID {
		t.Fatalf("unexpected deliver1 job args: %+v", deliver1)
	}
	if deliver0.Source != "domains/iam" || deliver0.Subject != teamID.String() || deliver0.OccurredAt.IsZero() || deliver0.RequestID != wantReqID {
		t.Fatalf("unexpected event metadata in DeliverEventJobArgs: %+v", deliver0)
	}
	if string(deliver0.Payload) != `{"slug":"acme"}` {
		t.Fatalf("inline payload = %q, want %q", deliver0.Payload, `{"slug":"acme"}`)
	}
	if _, err := json.Marshal(deliver0); err != nil {
		t.Fatalf("encoding/json Marshal(DeliverEventJobArgs) failed: %v", err)
	}
}

func TestTxPublisherRejectsPayloadExceedingMaxPayloadBytes(t *testing.T) {
	t.Parallel()

	oversized := map[string]string{"blob": strings.Repeat("x", events.MaxPayloadBytes)}
	exactData := map[string]string{"b": strings.Repeat("x", events.MaxPayloadBytes-8)}
	teamID := uuid.NewV7()

	// Oversized payload must fail fast with ErrPayloadTooLarge for both PublishTx and PublishGlobalTx,
	// even when 0 subscribers match the event type.
	for _, tc := range []struct {
		name           string
		withSubscriber bool
	}{
		{name: "zero_subscribers", withSubscriber: false},
		{name: "with_subscriber", withSubscriber: true},
	} {
		recTx := &recordingPgxTx{}
		enq := &jobstest.FakeEnqueuer{}
		reg := events.NewSubscriberRegistry()
		if tc.withSubscriber {
			reg.Register(events.Subscriber{
				Name:       "audit.recorder",
				EventTypes: []string{"iam.team.created.v1", "iam.user.created.v1"},
				HandleTx:   func(context.Context, db.Tx, events.StoredEvent) error { return nil },
			})
		}
		pub := events.NewTxPublisher(enq, reg)

		err := pub.PublishTx(t.Context(), raw.NewTx(recTx), events.Envelope{
			Source:  "domains/iam",
			Type:    "iam.team.created.v1",
			TeamID:  teamID,
			Subject: teamID.String(),
			Data:    oversized,
		})
		if !errors.Is(err, events.ErrPayloadTooLarge) {
			t.Fatalf("%s PublishTx oversized err = %v, want ErrPayloadTooLarge", tc.name, err)
		}

		err = pub.PublishGlobalTx(t.Context(), raw.NewGlobalTx(recTx), events.Envelope{
			Source:  "domains/iam",
			Type:    "iam.user.created.v1",
			Subject: uuid.NewV7().String(),
			Data:    oversized,
		})
		if !errors.Is(err, events.ErrPayloadTooLarge) {
			t.Fatalf("%s PublishGlobalTx oversized err = %v, want ErrPayloadTooLarge", tc.name, err)
		}

		if recTx.execCount != 0 || len(enq.Items) != 0 {
			t.Fatalf("%s oversized publish performed writes: execs=%d items=%d, want 0 and 0", tc.name, recTx.execCount, len(enq.Items))
		}
	}

	// Boundary check: payload equal to exact MaxPayloadBytes must succeed and enqueue inline.
	recTx := &recordingPgxTx{}
	enq := &jobstest.FakeEnqueuer{}
	reg := events.NewSubscriberRegistry()
	reg.Register(events.Subscriber{
		Name:       "audit.recorder",
		EventTypes: []string{"iam.team.created.v1"},
		HandleTx:   func(context.Context, db.Tx, events.StoredEvent) error { return nil },
	})
	pub := events.NewTxPublisher(enq, reg)
	if err := pub.PublishTx(t.Context(), raw.NewTx(recTx), events.Envelope{
		Source:  "domains/iam",
		Type:    "iam.team.created.v1",
		TeamID:  teamID,
		Subject: teamID.String(),
		Data:    exactData,
	}); err != nil {
		t.Fatalf("PublishTx exact MaxPayloadBytes failed: %v", err)
	}
	if len(enq.Items) != 1 {
		t.Fatalf("enqueued items = %d, want 1", len(enq.Items))
	}
	deliver, ok := enq.Items[0].Args.(events.DeliverEventJobArgs)
	if !ok || len(deliver.Payload) != events.MaxPayloadBytes {
		t.Fatalf("exact boundary payload length = %d (ok=%v), want %d", len(deliver.Payload), ok, events.MaxPayloadBytes)
	}
}

func TestTxPublisherWithClockAndDeliverWorker(t *testing.T) {
	t.Parallel()

	fixedTime := time.Date(2026, 12, 3, 15, 30, 0, 0, time.UTC)
	recTx := &recordingPgxTx{}
	tx := raw.NewTx(recTx)
	enq := &jobstest.FakeEnqueuer{}
	reg := events.NewSubscriberRegistry()
	reg.Register(events.Subscriber{
		Name:         "demo.consumer",
		EventTypes:   []string{"demo.created.v1"},
		HandleEffect: func(context.Context, events.StoredEvent) error { return nil },
	})

	pub := events.NewTxPublisher(enq, reg, events.WithPublisherClock(func() time.Time { return fixedTime }))
	teamID := uuid.NewV7()
	if err := pub.PublishTx(t.Context(), tx, events.Envelope{
		Source:  "domains/demo",
		Type:    "demo.created.v1",
		TeamID:  teamID,
		Subject: teamID.String(),
		Data:    map[string]string{"ok": "yes"},
	}); err != nil {
		t.Fatalf("PublishTx failed: %v", err)
	}

	if recTx.execCount != 0 {
		t.Fatalf("direct SQL exec count = %d, want 0", recTx.execCount)
	}
	deliver, ok := enq.Items[0].Args.(events.DeliverEventJobArgs)
	if !ok || !deliver.OccurredAt.Equal(fixedTime) {
		t.Fatalf("DeliverEventJobArgs.OccurredAt = %v, want %v", deliver.OccurredAt, fixedTime)
	}

	// Verify DeliverEventJobArgs declares Policy-on-Type defaults.
	policy := deliver.InsertPolicy()
	if policy.Queue != events.DefaultQueue || policy.MaxAttempts != events.DefaultDeliverMaxAttempts {
		t.Fatalf("DeliverEventJobArgs.InsertPolicy() = %+v, want queue=%q maxAttempts=%d", policy, events.DefaultQueue, events.DefaultDeliverMaxAttempts)
	}

	// DeliverWorker must fail closed when constructed with nil transactor.
	nilWorker := events.NewDeliverWorker(nil, reg)
	if got := nilWorker.Timeout(); got != events.DefaultDeliverTimeout {
		t.Fatalf("default Timeout() = %v, want %v", got, events.DefaultDeliverTimeout)
	}
	if err := nilWorker.Handle(t.Context(), jobs.Job[events.DeliverEventJobArgs]{Args: deliver}); !errors.Is(err, events.ErrDeliverWorkerNotConfigured) {
		t.Fatalf("DeliverWorker.Handle(nil transactor) err = %v, want ErrDeliverWorkerNotConfigured", err)
	}

	stub := newInboxPgxStub()
	runner := &stubTransactor{pgxStub: stub}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	customW := events.NewDeliverWorker(
		runner,
		reg,
		events.WithDeliverTimeout(12*time.Second),
		events.WithDeliverLogger(logger),
	)
	if got := customW.Timeout(); got != 12*time.Second {
		t.Fatalf("custom Timeout() = %v, want 12s", got)
	}
	if err := customW.Handle(t.Context(), jobs.Job[events.DeliverEventJobArgs]{Args: deliver}); err != nil {
		t.Fatalf("DeliverWorker.Handle failed: %v", err)
	}
	if !strings.Contains(logBuf.String(), "domain_event_delivered") || !strings.Contains(logBuf.String(), "demo.consumer") {
		t.Fatalf("expected structured delivery log, got: %s", logBuf.String())
	}

	jobReg := jobs.NewRegistry()
	events.RegisterDeliverTask(jobReg, jobs.Queue{}, runner, reg, events.WithDeliverTimeout(15*time.Second), events.WithDeliverLogger(logger))
	if err := jobReg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("RegisterDeliverTask failed Registry.Validate: %v", err)
	}
	if executed, err := jobstest.Drain(t.Context(), jobReg, enq, 10); err != nil || executed != 1 {
		t.Fatalf("jobstest.Drain(DeliverEventJobArgs) = (%d, %v), want (1, nil)", executed, err)
	}
}

func TestTxPublisherFailClosedWhenMisconfigured(t *testing.T) {
	t.Parallel()

	teamID := uuid.NewV7()
	env := events.Envelope{
		Source:  "domains/iam",
		Type:    "iam.team.created.v1",
		TeamID:  teamID,
		Subject: teamID.String(),
		Data:    map[string]string{"slug": "acme"},
	}

	for name, pub := range map[string]*events.TxPublisher{
		"nil_enqueuer":    events.NewTxPublisher(nil, events.NewSubscriberRegistry()),
		"nil_subscribers": events.NewTxPublisher(&jobstest.FakeEnqueuer{}, nil),
		"both_nil":        events.NewTxPublisher(nil, nil),
	} {
		recTx := &recordingPgxTx{}
		err := pub.PublishTx(t.Context(), raw.NewTx(recTx), env)
		if !errors.Is(err, events.ErrPublisherNotConfigured) {
			t.Fatalf("%s PublishTx err = %v, want ErrPublisherNotConfigured", name, err)
		}
		if recTx.execCount != 0 {
			t.Fatalf("%s PublishTx executed %d SQL statements before failing closed, want 0", name, recTx.execCount)
		}

		globalEnv := env
		globalEnv.TeamID = uuid.Nil()
		err = pub.PublishGlobalTx(t.Context(), raw.NewGlobalTx(recTx), globalEnv)
		if !errors.Is(err, events.ErrPublisherNotConfigured) {
			t.Fatalf("%s PublishGlobalTx err = %v, want ErrPublisherNotConfigured", name, err)
		}
	}
}

func TestDeliverWorkerOnDiscardLogsAndRecordsMetric(t *testing.T) {
	t.Parallel()

	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() { _ = mp.Shutdown(context.WithoutCancel(t.Context())) })

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	reg := events.NewSubscriberRegistry()
	permErr := errors.New("permanent downstream rejection")
	reg.Register(events.Subscriber{
		Name:       "failing.consumer",
		EventTypes: []string{"demo.failed.v1"},
		HandleEffect: func(context.Context, events.StoredEvent) error {
			return jobs.Cancel(permErr)
		},
	})

	teamID := uuid.NewV7()
	eventID := uuid.NewV7()
	stub := newInboxPgxStub()
	runner := &stubTransactor{pgxStub: stub}
	enq := &jobstest.FakeEnqueuer{}
	pub := events.NewTxPublisher(enq, reg)
	if err := pub.PublishTx(t.Context(), raw.NewTx(stub), events.Envelope{
		ID:      eventID,
		Source:  "domains/demo",
		Type:    "demo.failed.v1",
		TeamID:  teamID,
		Subject: teamID.String(),
		Data:    map[string]string{"k": "v"},
	}); err != nil {
		t.Fatalf("PublishTx failed: %v", err)
	}

	jobReg := jobs.NewRegistry()
	events.RegisterDeliverTask(
		jobReg,
		jobs.Queue{},
		runner,
		reg,
		events.WithDeliverLogger(logger),
		events.WithDeliverMeterProvider(mp),
	)
	if err := jobReg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("Registry.Validate failed: %v", err)
	}

	executed, err := jobstest.Drain(t.Context(), jobReg, enq, 10)
	if executed != 1 || !jobs.IsCancel(err) {
		t.Fatalf("Drain = (%d, %v), want (1, Cancel)", executed, err)
	}
	if !strings.Contains(logBuf.String(), `"level":"ERROR"`) ||
		!strings.Contains(logBuf.String(), `"msg":"domain_event_delivery_discarded"`) ||
		!strings.Contains(logBuf.String(), `"consumer_name":"failing.consumer"`) {
		t.Fatalf("expected structured ERROR discard log, got: %s", logBuf.String())
	}

	var rm metricdata.ResourceMetrics
	if err := metricReader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect metrics: %v", err)
	}
	var discardedCount int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "events.deliver.discarded" {
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						discardedCount += dp.Value
					}
				}
			}
		}
	}
	if discardedCount != 1 {
		t.Fatalf("events.deliver.discarded = %d, want 1", discardedCount)
	}
}

func TestConfigValidateAndDeliverEventJobArgsLogScope(t *testing.T) {
	t.Parallel()

	def := events.DefaultConfig()
	if def.DeliverTimeout != events.DefaultDeliverTimeout {
		t.Fatalf("DefaultConfig().DeliverTimeout = %v, want %v", def.DeliverTimeout, events.DefaultDeliverTimeout)
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() failed: %v", err)
	}
	if err := (events.Config{}).Validate(); err != nil {
		t.Fatalf("zero Config.Validate() failed: %v", err)
	}
	if err := (events.Config{DeliverTimeout: -time.Second}).Validate(); err == nil {
		t.Fatal("expected negative DeliverTimeout to fail Validate()")
	}

	teamID := uuid.NewV7()
	if gotTeam, gotUser := (events.DeliverEventJobArgs{TeamID: teamID}).LogScope(); gotTeam != teamID.String() || gotUser != "" {
		t.Fatalf("DeliverEventJobArgs.LogScope() = (%q, %q), want (%q, \"\")", gotTeam, gotUser, teamID.String())
	}
	if gotTeam, gotUser := (events.DeliverEventJobArgs{}).LogScope(); gotTeam != "" || gotUser != "" {
		t.Fatalf("global DeliverEventJobArgs.LogScope() = (%q, %q), want (\"\", \"\")", gotTeam, gotUser)
	}
}
