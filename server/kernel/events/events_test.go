package events_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

type recordingPgxTx struct {
	pgx.Tx
	execCount int
}

type stubPeerTransport struct {
	onPublish func(context.Context, events.StoredEvent) error
}

func (r *recordingPgxTx) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	r.execCount++
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestTxPublisherAlwaysEnqueuesSingleCanonicalOutboxJob(t *testing.T) {
	t.Parallel()

	recTx := &recordingPgxTx{}
	tx := raw.NewTx(recTx)
	globalTx := raw.NewGlobalTx(recTx)
	enq := &jobstest.FakeEnqueuer{}

	pub := events.NewTxPublisher(enq)
	tenantID := uuid.NewV7()
	if err := pub.PublishTx(t.Context(), tx, events.Envelope{
		Source:   "domains/iam",
		Type:     "iam.tenant.created.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
		Subject:  tenantID.String(),
		Data:     map[string]string{"slug": "acme"},
	}); err != nil {
		t.Fatalf("PublishTx(tenant) failed: %v", err)
	}
	// Global event published inside a tenant db.Tx (e.g. iam.user.created.v1 during initial signup).
	if err := pub.PublishTx(t.Context(), tx, events.Envelope{
		Source:  "domains/iam",
		Type:    "iam.user.created.v1",
		Scope:   events.ScopeGlobal,
		Subject: uuid.NewV7().String(),
		Data:    map[string]string{"kind": "global_in_tenant_tx"},
	}); err != nil {
		t.Fatalf("PublishTx(global in db.Tx) failed: %v", err)
	}
	// Global event published inside db.GlobalTx.
	if err := pub.PublishTx(t.Context(), globalTx, events.Envelope{
		Source:  "domains/iam",
		Type:    "iam.user.deleted.v1",
		Scope:   events.ScopeGlobal,
		Subject: uuid.NewV7().String(),
		Data:    map[string]string{"kind": "global_in_global_tx"},
	}); err != nil {
		t.Fatalf("PublishTx(global in db.GlobalTx) failed: %v", err)
	}

	if recTx.execCount != 0 {
		t.Fatalf("direct SQL exec count = %d, want 0 (River enqueuer is the transactional outbox)", recTx.execCount)
	}
	if len(enq.Items) != 3 {
		t.Fatalf("expected 3 canonical outbox relay jobs regardless of local subscribers, got %d", len(enq.Items))
	}

	for i, item := range enq.Items {
		outbox, ok := item.Args.(events.OutboxEventJobArgs)
		if !ok {
			t.Fatalf("item[%d] args = %T, want events.OutboxEventJobArgs", i, item.Args)
		}
		if outbox.LocalOnly {
			t.Fatalf("item[%d] LocalOnly = true, want false for locally published events", i)
		}
		policy := outbox.InsertPolicy()
		if policy.Queue != events.QueueEventRelay || policy.MaxAttempts != events.DefaultDeliverMaxAttempts {
			t.Fatalf("item[%d] InsertPolicy = %+v, want queue=%q maxAttempts=%d", i, policy, events.QueueEventRelay, events.DefaultDeliverMaxAttempts)
		}
	}
	first, ok0 := enq.Items[0].Args.(events.OutboxEventJobArgs)
	second, ok1 := enq.Items[1].Args.(events.OutboxEventJobArgs)
	third, ok2 := enq.Items[2].Args.(events.OutboxEventJobArgs)
	if !ok0 || !ok1 || !ok2 {
		t.Fatalf("unexpected enqueued arg types: %T, %T, %T", enq.Items[0].Args, enq.Items[1].Args, enq.Items[2].Args)
	}
	if first.Scope != events.ScopeTenant || first.TenantID != tenantID {
		t.Fatalf("first outbox job = %+v, want ScopeTenant + tenantID", first)
	}
	if second.Scope != events.ScopeGlobal || second.TenantID != uuid.Nil() {
		t.Fatalf("second outbox job = %+v, want ScopeGlobal + nil tenant", second)
	}
	if third.Scope != events.ScopeGlobal || third.TenantID != uuid.Nil() {
		t.Fatalf("third outbox job = %+v, want ScopeGlobal + nil tenant", third)
	}
}

func TestTxPublisherScopeValidationFailClosed(t *testing.T) {
	t.Parallel()

	enq := &jobstest.FakeEnqueuer{}
	pub := events.NewTxPublisher(enq)
	tenantID := uuid.NewV7()

	cases := []struct {
		name string
		env  events.Envelope
	}{
		{
			name: "unspecified_scope_with_tenant",
			env: events.Envelope{
				Source:   "domains/iam",
				Type:     "iam.tenant.created.v1",
				TenantID: tenantID,
				Data:     map[string]string{"k": "v"},
			},
		},
		{
			name: "unspecified_scope_global",
			env: events.Envelope{
				Source: "domains/iam",
				Type:   "iam.user.deleted.v1",
				Data:   map[string]string{"k": "v"},
			},
		},
		{
			name: "tenant_scope_missing_tenant",
			env: events.Envelope{
				Source: "domains/iam",
				Type:   "iam.tenant.created.v1",
				Scope:  events.ScopeTenant,
				Data:   map[string]string{"k": "v"},
			},
		},
		{
			name: "global_scope_with_tenant",
			env: events.Envelope{
				Source:   "domains/iam",
				Type:     "iam.user.deleted.v1",
				Scope:    events.ScopeGlobal,
				TenantID: tenantID,
				Data:     map[string]string{"k": "v"},
			},
		},
		{
			name: "unknown_scope_value",
			env: events.Envelope{
				Source:   "domains/iam",
				Type:     "iam.tenant.created.v1",
				Scope:    events.Scope(99),
				TenantID: tenantID,
				Data:     map[string]string{"k": "v"},
			},
		},
	}

	for _, tc := range cases {
		err := pub.PublishTx(t.Context(), raw.NewFakeTx(), tc.env)
		if !errors.Is(err, events.ErrInvalidScope) {
			t.Fatalf("%s: PublishTx err = %v, want ErrInvalidScope", tc.name, err)
		}
	}
	if err := pub.PublishTx(t.Context(), raw.NewFakeTx(), events.Envelope{
		Source: "domains/iam",
		Scope:  events.ScopeGlobal,
	}); !errors.Is(err, events.ErrInvalidEvent) {
		t.Fatalf("empty type PublishTx err = %v, want ErrInvalidEvent", err)
	}
	if err := pub.PublishTx(t.Context(), nil, events.Envelope{
		Source: "domains/iam",
		Type:   "iam.user.created.v1",
		Scope:  events.ScopeGlobal,
	}); !errors.Is(err, events.ErrInvalidEvent) {
		t.Fatalf("nil tx PublishTx err = %v, want ErrInvalidEvent", err)
	}
	if len(enq.Items) != 0 {
		t.Fatalf("failed publishes enqueued %d jobs, want 0", len(enq.Items))
	}
}

func TestTxPublisherCapturesTraceContextAndInlinePayload(t *testing.T) {
	t.Parallel()

	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })

	wantReqID := telemetry.NewRequestID().String()
	ts, err := trace.ParseTraceState("vendor1=opaque1")
	if err != nil {
		t.Fatalf("ParseTraceState: %v", err)
	}
	spanCtx, span := tp.Tracer("iam").Start(telemetry.WithRequestID(t.Context(), wantReqID), "create_tenant")
	defer span.End()
	spanCtx = trace.ContextWithSpanContext(spanCtx, span.SpanContext().WithTraceState(ts))

	recTx := &recordingPgxTx{}
	tx := raw.NewTx(recTx)
	enq := &jobstest.FakeEnqueuer{}
	pub := events.NewTxPublisher(enq)

	tenantID := uuid.NewV7()
	if pubErr := pub.PublishTx(spanCtx, tx, events.Envelope{
		Source:   "domains/iam",
		Type:     "iam.tenant.created.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
		Subject:  tenantID.String(),
		Data:     map[string]string{"slug": "acme"},
	}); pubErr != nil {
		t.Fatalf("PublishTx failed: %v", pubErr)
	}

	if len(enq.Items) != 1 {
		t.Fatalf("enqueued items = %d, want 1", len(enq.Items))
	}
	outbox, ok := enq.Items[0].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("expected events.OutboxEventJobArgs, got %T", enq.Items[0].Args)
	}
	if !strings.Contains(outbox.TraceParent, span.SpanContext().TraceID().String()) {
		t.Fatalf("OutboxEventJobArgs.TraceParent %q missing active TraceID %s", outbox.TraceParent, span.SpanContext().TraceID())
	}
	if outbox.TraceState != "vendor1=opaque1" {
		t.Fatalf("OutboxEventJobArgs.TraceState = %q, want vendor1=opaque1", outbox.TraceState)
	}
	if outbox.Source != "domains/iam" || outbox.Subject != tenantID.String() || outbox.OccurredAt.IsZero() || outbox.RequestID != wantReqID {
		t.Fatalf("unexpected metadata in OutboxEventJobArgs: %+v", outbox)
	}
	if string(outbox.Payload) != `{"slug":"acme"}` {
		t.Fatalf("inline payload = %q, want %q", outbox.Payload, `{"slug":"acme"}`)
	}
	rawJSON, err := json.Marshal(outbox)
	if err != nil {
		t.Fatalf("json.Marshal(OutboxEventJobArgs) failed: %v", err)
	}
	var decoded events.OutboxEventJobArgs
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(OutboxEventJobArgs) failed: %v", err)
	}
	if decoded.Scope != events.ScopeTenant || decoded.TraceState != "vendor1=opaque1" || decoded.EventID != outbox.EventID {
		t.Fatalf("round-trip OutboxEventJobArgs mismatch: %+v", decoded)
	}
}

func TestTxPublisherRejectsPayloadExceedingMaxPayloadBytes(t *testing.T) {
	t.Parallel()

	oversized := map[string]string{"blob": strings.Repeat("x", events.MaxPayloadBytes)}
	exactData := map[string]string{"b": strings.Repeat("x", events.MaxPayloadBytes-8)}
	tenantID := uuid.NewV7()

	recTx := &recordingPgxTx{}
	enq := &jobstest.FakeEnqueuer{}
	pub := events.NewTxPublisher(enq)

	err := pub.PublishTx(t.Context(), raw.NewTx(recTx), events.Envelope{
		Source:   "domains/iam",
		Type:     "iam.tenant.created.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
		Subject:  tenantID.String(),
		Data:     oversized,
	})
	if !errors.Is(err, events.ErrPayloadTooLarge) {
		t.Fatalf("tenant PublishTx oversized err = %v, want ErrPayloadTooLarge", err)
	}

	err = pub.PublishTx(t.Context(), raw.NewGlobalTx(recTx), events.Envelope{
		Source:  "domains/iam",
		Type:    "iam.user.created.v1",
		Scope:   events.ScopeGlobal,
		Subject: uuid.NewV7().String(),
		Data:    oversized,
	})
	if !errors.Is(err, events.ErrPayloadTooLarge) {
		t.Fatalf("global PublishTx oversized err = %v, want ErrPayloadTooLarge", err)
	}
	if recTx.execCount != 0 || len(enq.Items) != 0 {
		t.Fatalf("oversized publish performed writes: execs=%d items=%d, want 0 and 0", recTx.execCount, len(enq.Items))
	}

	// Boundary check: payload equal to exact MaxPayloadBytes must succeed.
	if err := pub.PublishTx(t.Context(), raw.NewTx(recTx), events.Envelope{
		Source:   "domains/iam",
		Type:     "iam.tenant.created.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
		Subject:  tenantID.String(),
		Data:     exactData,
	}); err != nil {
		t.Fatalf("PublishTx exact MaxPayloadBytes failed: %v", err)
	}
	if len(enq.Items) != 1 {
		t.Fatalf("enqueued items = %d, want 1", len(enq.Items))
	}
	outbox, ok := enq.Items[0].Args.(events.OutboxEventJobArgs)
	if !ok || len(outbox.Payload) != events.MaxPayloadBytes {
		t.Fatalf("exact boundary payload length = %d (ok=%v), want %d", len(outbox.Payload), ok, events.MaxPayloadBytes)
	}
}

func TestRelayWorkerSingleHopInlineVsFanoutAndLoopPrevention(t *testing.T) {
	t.Parallel()

	fixedTime := time.Date(2026, 12, 3, 15, 30, 0, 0, time.UTC)
	tenantID := uuid.NewV7()

	t.Run("zero_targets_completes_without_secondary_writes", func(t *testing.T) {
		t.Parallel()

		stub := newInboxPgxStub()
		runner := &stubTransactor{pgxStub: stub}
		enq := &jobstest.FakeEnqueuer{}
		reg := events.NewSubscriberRegistry()
		pub := events.NewTxPublisher(enq, events.WithPublisherClock(func() time.Time { return fixedTime }))

		if err := pub.PublishTx(t.Context(), raw.NewTx(stub), events.Envelope{
			Source:   "domains/demo",
			Type:     "demo.unsubscribed.v1",
			Scope:    events.ScopeTenant,
			TenantID: tenantID,
			Data:     map[string]string{"ok": "yes"},
		}); err != nil {
			t.Fatalf("PublishTx: %v", err)
		}

		jobReg := jobs.NewRegistry()
		events.RegisterRelayTask(jobReg, jobs.Queue{}, runner, enq, reg)
		events.RegisterDeliverTask(jobReg, jobs.Queue{}, runner, reg)
		if err := jobReg.Validate(10 * time.Minute); err != nil {
			t.Fatalf("Validate: %v", err)
		}

		executed, err := jobstest.Drain(t.Context(), jobReg, enq, 10)
		if err != nil || executed != 1 {
			t.Fatalf("Drain(0 targets) = (%d, %v), want (1, nil)", executed, err)
		}
		if len(enq.Enqueued()) != 1 {
			t.Fatalf("enqueued total = %d, want 1 (zero secondary deliveries)", len(enq.Enqueued()))
		}
	})

	t.Run("single_local_tx_handler_executes_inline_in_one_hop", func(t *testing.T) {
		t.Parallel()

		stub := newInboxPgxStub()
		runner := &stubTransactor{pgxStub: stub}
		enq := &jobstest.FakeEnqueuer{}
		reg := events.NewSubscriberRegistry()
		txCalls := 0
		reg.Register(events.Subscriber{
			Name:       "audit.tenant_events",
			EventTypes: []string{"iam.tenant.audit.v1"},
			Handler: events.TxHandler(func(ctx context.Context, tx db.Tx, evt events.StoredEvent) error {
				txCalls++
				_, execErr := raw.UnwrapTx(tx).Exec(ctx, `INSERT INTO test_projection VALUES ($1, $2)`, evt.TenantID, "audited")
				return execErr
			}),
		})

		pub := events.NewTxPublisher(enq)
		if err := pub.PublishTx(t.Context(), raw.NewTx(stub), events.Envelope{
			Source:   "domains/iam",
			Type:     "iam.tenant.audit.v1",
			Scope:    events.ScopeTenant,
			TenantID: tenantID,
			Data:     map[string]string{"action": "tenant.updated"},
		}); err != nil {
			t.Fatalf("PublishTx: %v", err)
		}

		jobReg := jobs.NewRegistry()
		events.RegisterRelayTask(jobReg, jobs.Queue{}, runner, enq, reg)
		events.RegisterDeliverTask(jobReg, jobs.Queue{}, runner, reg)

		executed, err := jobstest.Drain(t.Context(), jobReg, enq, 10)
		if err != nil || executed != 1 {
			t.Fatalf("Drain(1-hop inline TxHandler) = (%d, %v), want (1, nil)", executed, err)
		}
		if txCalls != 1 || stub.state[tenantID] != "audited" {
			t.Fatalf("inline TxHandler state mismatch: calls=%d state=%v", txCalls, stub.state)
		}
		// Zero secondary DeliverEventJobArgs enqueued!
		if len(enq.Enqueued()) != 1 {
			t.Fatalf("expected 1 total river job (zero secondary fanout write amplification), got %d", len(enq.Enqueued()))
		}
	})

	t.Run("single_effect_handler_fans_out_off_relay_queue", func(t *testing.T) {
		t.Parallel()

		stub := newInboxPgxStub()
		runner := &stubTransactor{pgxStub: stub}
		enq := &jobstest.FakeEnqueuer{}
		reg := events.NewSubscriberRegistry()
		effectCalls := 0
		reg.Register(events.Subscriber{
			Name:       "demo.effect",
			EventTypes: []string{"demo.effect.v1"},
			Handler: events.EffectHandler(func(context.Context, events.StoredEvent) error {
				effectCalls++
				return nil
			}),
		})

		pub := events.NewTxPublisher(enq)
		if err := pub.PublishTx(t.Context(), raw.NewTx(stub), events.Envelope{
			Source:   "domains/demo",
			Type:     "demo.effect.v1",
			Scope:    events.ScopeTenant,
			TenantID: tenantID,
			Data:     map[string]string{"ok": "yes"},
		}); err != nil {
			t.Fatalf("PublishTx: %v", err)
		}

		jobReg := jobs.NewRegistry()
		events.RegisterRelayTask(jobReg, jobs.Queue{}, runner, enq, reg)
		events.RegisterDeliverTask(jobReg, jobs.Queue{}, runner, reg)

		executed, err := jobstest.Drain(t.Context(), jobReg, enq, 10)
		if err != nil || executed != 2 || effectCalls != 1 {
			t.Fatalf("Drain(EffectHandler) = (%d, %v) calls=%d, want (2, nil) calls=1", executed, err, effectCalls)
		}
		if _, ok := enq.Enqueued()[1].Args.(events.DeliverEventJobArgs); !ok {
			t.Fatalf("second job = %T, want DeliverEventJobArgs on domain_events", enq.Enqueued()[1].Args)
		}
	})

	t.Run("multi_target_and_remote_peer_isolation_plus_local_only_loop_guard", func(t *testing.T) {
		t.Parallel()

		stub := newInboxPgxStub()
		runner := &stubTransactor{pgxStub: stub}
		enq := &jobstest.FakeEnqueuer{}
		reg := events.NewSubscriberRegistry()
		localCalls := 0
		reg.Register(events.Subscriber{
			Name:       "local.tx",
			EventTypes: []string{"orders.created.v1"},
			Handler: events.TxHandler(func(context.Context, db.Tx, events.StoredEvent) error {
				localCalls++
				return nil
			}),
		})

		peerCfg := events.OutboundPeerConfig{
			Name:              "remote-agent",
			Client:            rpckit.DefaultClientConfig("http://127.0.0.1:19090"),
			EventTypePrefixes: []string{"orders."},
			MaxAttempts:       5,
		}
		peerSent := 0
		fakePeer := &stubPeerTransport{
			onPublish: func(context.Context, events.StoredEvent) error {
				peerSent++
				return nil
			},
		}

		jobReg := jobs.NewRegistry()
		events.RegisterRelayTask(jobReg, jobs.Queue{}, runner, enq, reg, events.WithRelayPeers([]events.OutboundPeerConfig{peerCfg}))
		events.RegisterDeliverTask(jobReg, jobs.Queue{}, runner, reg)
		events.RegisterPeerDeliverTask(jobReg, jobs.Queue{}, map[string]events.EventTransport{"remote-agent": fakePeer})
		if err := jobReg.Validate(10 * time.Minute); err != nil {
			t.Fatalf("Validate: %v", err)
		}

		// 1. Local publish fans out BOTH DeliverEventJobArgs and PeerDeliverJobArgs.
		pub := events.NewTxPublisher(enq)
		if err := pub.PublishTx(t.Context(), raw.NewTx(stub), events.Envelope{
			Source:   "domains/orders",
			Type:     "orders.created.v1",
			Scope:    events.ScopeTenant,
			TenantID: tenantID,
			Data:     map[string]string{"id": "ord_1"},
		}); err != nil {
			t.Fatalf("PublishTx: %v", err)
		}
		executed, err := jobstest.Drain(t.Context(), jobReg, enq, 10)
		if err != nil || executed != 3 || localCalls != 1 || peerSent != 1 {
			t.Fatalf("Drain(local+peer) = (%d, %v) local=%d peer=%d, want (3, nil) local=1 peer=1", executed, err, localCalls, peerSent)
		}

		// 2. LocalOnly outbox job (from ingress) runs local subscriber in 1 hop and NEVER re-relays to remote-agent!
		enq.Reset()
		if _, insErr := enq.Insert(t.Context(), events.OutboxEventJobArgs{
			EventID:    uuid.NewV7(),
			Source:     "remote-agent",
			EventType:  "orders.created.v1",
			Scope:      events.ScopeTenant,
			TenantID:   tenantID,
			OccurredAt: fixedTime,
			LocalOnly:  true,
			Payload:    []byte(`{"id":"ord_2"}`),
		}, nil); insErr != nil {
			t.Fatalf("Insert(LocalOnly): %v", insErr)
		}
		executed, err = jobstest.Drain(t.Context(), jobReg, enq, 10)
		if err != nil || executed != 1 || localCalls != 2 || peerSent != 1 {
			t.Fatalf("Drain(LocalOnly) = (%d, %v) local=%d peer=%d, want (1, nil) local=2 peer=1", executed, err, localCalls, peerSent)
		}
	})
}

func TestTxPublisherFailClosedWhenMisconfigured(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	env := events.Envelope{
		Source:   "domains/iam",
		Type:     "iam.tenant.created.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
		Subject:  tenantID.String(),
		Data:     map[string]string{"slug": "acme"},
	}

	pub := events.NewTxPublisher(nil)
	recTx := &recordingPgxTx{}
	if err := pub.PublishTx(t.Context(), raw.NewTx(recTx), env); !errors.Is(err, events.ErrPublisherNotConfigured) {
		t.Fatalf("nil enqueuer PublishTx err = %v, want ErrPublisherNotConfigured", err)
	}
	if recTx.execCount != 0 {
		t.Fatalf("nil enqueuer PublishTx executed %d SQL statements, want 0", recTx.execCount)
	}
}

func TestDeliverWorkerTerminalCancelsAndMissingSubscriberRetries(t *testing.T) {
	t.Parallel()

	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() { _ = mp.Shutdown(context.WithoutCancel(t.Context())) })

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	reg := events.NewSubscriberRegistry()
	permErr := errors.New("unsupported major schema version")
	terminalCalls := 0
	reg.Register(events.Subscriber{
		Name:       "failing.consumer",
		EventTypes: []string{"demo.failed.v1"},
		Handler: events.EffectHandler(func(context.Context, events.StoredEvent) error {
			terminalCalls++
			return events.Terminal(permErr)
		}),
	})

	tenantID := uuid.NewV7()
	eventID := uuid.NewV7()
	stub := newInboxPgxStub()
	runner := &stubTransactor{pgxStub: stub}
	enq := &jobstest.FakeEnqueuer{}
	pub := events.NewTxPublisher(enq)
	if err := pub.PublishTx(t.Context(), raw.NewTx(stub), events.Envelope{
		ID:       eventID,
		Source:   "domains/demo",
		Type:     "demo.failed.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
		Subject:  tenantID.String(),
		Data:     map[string]string{"k": "v"},
	}); err != nil {
		t.Fatalf("PublishTx failed: %v", err)
	}

	jobReg := jobs.NewRegistry()
	events.RegisterRelayTask(jobReg, jobs.Queue{}, runner, enq, reg, events.WithRelayLogger(logger), events.WithRelayMeterProvider(mp))
	events.RegisterDeliverTask(jobReg, jobs.Queue{}, runner, reg, events.WithDeliverLogger(logger), events.WithDeliverMeterProvider(mp))
	if err := jobReg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("Registry.Validate failed: %v", err)
	}

	// Relay fans out 1 DeliverEventJobArgs, DeliverWorker executes once and cancels immediately via jobs.Cancel on Terminal error!
	executed, err := jobstest.Drain(t.Context(), jobReg, enq, 10)
	if executed != 2 || terminalCalls != 1 || !jobs.IsCancel(err) || !events.IsTerminal(err) || !errors.Is(err, permErr) {
		t.Fatalf("Drain = (%d, %v) calls=%d, want (2, Cancel(Terminal(permErr))) calls=1", executed, err, terminalCalls)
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

	// Rolling N / N+1 upgrade safety: ErrSubscriberNotFound must remain retryable (NOT Cancel, NOT Terminal).
	deliverW := events.NewDeliverWorker(runner, reg)
	missingErr := deliverW.Handle(t.Context(), jobs.Job[events.DeliverEventJobArgs]{
		Args: events.DeliverEventJobArgs{
			ConsumerName: "future.consumer",
			EventID:      uuid.NewV7(),
			Source:       "domains/demo",
			EventType:    "demo.future.v1",
			Scope:        events.ScopeGlobal,
		},
	})
	if !errors.Is(missingErr, events.ErrSubscriberNotFound) {
		t.Fatalf("missing subscriber err = %v, want ErrSubscriberNotFound", missingErr)
	}
	if jobs.IsCancel(missingErr) || events.IsTerminal(missingErr) {
		t.Fatalf("ErrSubscriberNotFound must stay retryable for rolling upgrades, got %v", missingErr)
	}
}

func TestConfigValidateAndJobArgsLogScope(t *testing.T) {
	t.Parallel()

	def := events.DefaultConfig()
	if def.DeliverTimeout != events.DefaultDeliverTimeout || def.InboxSchema != "public" {
		t.Fatalf("unexpected DefaultConfig(): %+v", def)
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
	if err := (events.Config{InboxSchema: "bad-schema; DROP TABLE"}).Validate(); err == nil {
		t.Fatal("expected invalid InboxSchema to fail Validate()")
	}
	if err := (events.Config{
		Peers: []events.OutboundPeerConfig{{
			Name:              "agent",
			Client:            rpckit.DefaultClientConfig("http://127.0.0.1:19090"),
			EventTypePrefixes: []string{"iam."},
		}},
	}).Validate(); err == nil {
		t.Fatal("expected missing peer_name with configured peers to fail Validate()")
	}
	if err := (events.Config{
		IngressPeers: []events.IngressPeerPolicy{{
			Name:                "agent",
			AllowedSources:      nil,
			AllowedTypePrefixes: []string{"agent."},
		}},
	}).Validate(); err == nil {
		t.Fatal("expected empty allowed_sources on ingress peer policy to fail closed")
	}
	if err := (events.Config{
		IngressPeers: []events.IngressPeerPolicy{{
			Name:                "agent",
			AllowedSources:      []string{"agent"},
			AllowedTypePrefixes: []string{"*"},
		}},
	}).Validate(); err == nil {
		t.Fatal("expected wildcard allowed_type_prefixes to fail closed")
	}

	if err := (events.Config{
		PeerName: "control-plane",
		Peers: []events.OutboundPeerConfig{{
			Name:              "agent",
			Client:            rpckit.DefaultClientConfig("http://127.0.0.1:19090"),
			EventTypePrefixes: []string{"iam."},
		}},
	}).Validate(); err == nil || !strings.Contains(err.Error(), "shared_secret") {
		t.Fatalf("expected missing client.shared_secret on outbound peer to fail Validate(), got %v", err)
	}

	validClientCfg := rpckit.DefaultClientConfig("http://127.0.0.1:19090")
	validClientCfg.SharedSecret = config.NewSecret("peer-internal-shared-secret")
	validMulti := events.Config{
		DeliverTimeout: 15 * time.Second,
		InboxSchema:    "agent_core",
		PeerName:       "control-plane",
		Peers: []events.OutboundPeerConfig{{
			Name:              "agent-core",
			Client:            validClientCfg,
			EventTypePrefixes: []string{"iam.tenant."},
		}},
		IngressPeers: []events.IngressPeerPolicy{{
			Name:                "agent-core",
			AllowedSources:      []string{"agent-core"},
			AllowedTypePrefixes: []string{"agentcore."},
		}},
	}
	if err := validMulti.Validate(); err != nil {
		t.Fatalf("valid multi-peer Config.Validate() failed: %v", err)
	}

	tenantID := uuid.NewV7()
	if gotTenant, gotUser := (events.OutboxEventJobArgs{TenantID: tenantID}).LogScope(); gotTenant != tenantID.String() || gotUser != "" {
		t.Fatalf("OutboxEventJobArgs.LogScope() = (%q, %q), want (%q, \"\")", gotTenant, gotUser, tenantID.String())
	}
	if gotTenant, gotUser := (events.DeliverEventJobArgs{TenantID: tenantID}).LogScope(); gotTenant != tenantID.String() || gotUser != "" {
		t.Fatalf("DeliverEventJobArgs.LogScope() = (%q, %q), want (%q, \"\")", gotTenant, gotUser, tenantID.String())
	}
	if gotTenant, gotUser := (events.PeerDeliverJobArgs{TenantID: tenantID}).LogScope(); gotTenant != tenantID.String() || gotUser != "" {
		t.Fatalf("PeerDeliverJobArgs.LogScope() = (%q, %q), want (%q, \"\")", gotTenant, gotUser, tenantID.String())
	}
	if gotTenant, gotUser := (events.DeliverEventJobArgs{}).LogScope(); gotTenant != "" || gotUser != "" {
		t.Fatalf("global DeliverEventJobArgs.LogScope() = (%q, %q), want (\"\", \"\")", gotTenant, gotUser)
	}
}

func TestIngressPeerPolicyRejectsUntrimmedWhitespaceInputs(t *testing.T) {
	t.Parallel()

	policy := events.IngressPeerPolicy{
		Name:                "agentcore",
		AllowedSources:      []string{"memoh.agentcore"},
		AllowedTypePrefixes: []string{"agentcore."},
	}
	if !policy.Authorizes("memoh.agentcore", "agentcore.x.v1") {
		t.Fatal("expected canonical (source, eventType) to be authorized")
	}

	deniedCases := []struct {
		name      string
		source    string
		eventType string
	}{
		{name: "leading_space_event_type", source: "memoh.agentcore", eventType: " agentcore.x.v1"},
		{name: "trailing_space_event_type", source: "memoh.agentcore", eventType: "agentcore.x.v1 "},
		{name: "tab_prefix_event_type", source: "memoh.agentcore", eventType: "\tagentcore.x.v1"},
		{name: "newline_suffix_event_type", source: "memoh.agentcore", eventType: "agentcore.x.v1\n"},
		{name: "padded_source", source: " memoh.agentcore ", eventType: "agentcore.x.v1"},
		{name: "leading_space_source", source: " memoh.agentcore", eventType: "agentcore.x.v1"},
		{name: "trailing_space_source", source: "memoh.agentcore ", eventType: "agentcore.x.v1"},
		{name: "empty_source", source: "", eventType: "agentcore.x.v1"},
		{name: "empty_event_type", source: "memoh.agentcore", eventType: ""},
	}
	for _, tc := range deniedCases {
		if policy.Authorizes(tc.source, tc.eventType) {
			t.Fatalf("%s: Authorizes(%q, %q) = true, want false", tc.name, tc.source, tc.eventType)
		}
	}

	outbound := events.OutboundPeerConfig{
		Name:              "agentcore",
		EventTypePrefixes: []string{"agentcore."},
	}
	if !outbound.MatchesType("agentcore.x.v1") {
		t.Fatal("expected canonical outbound eventType to match")
	}
	for _, padded := range []string{" agentcore.x.v1", "agentcore.x.v1 ", " agentcore.x.v1 "} {
		if outbound.MatchesType(padded) {
			t.Fatalf("MatchesType(%q) = true, want false", padded)
		}
	}
}

func TestWorkerHydrationCompactsJSONBExpandedPayloadsAndStillEnforcesCompactCeiling(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	// Simulate PostgreSQL jsonb canonicalization inserting spaces after ':' and ',':
	// exact 4096 B compact JSON expands to 4097 B when read back from jsonb.
	exactCompact := `{"p":"` + strings.Repeat("a", events.MaxPayloadBytes-8) + `"}`
	if len(exactCompact) != events.MaxPayloadBytes {
		t.Fatalf("exactCompact len = %d, want %d", len(exactCompact), events.MaxPayloadBytes)
	}
	exactExpanded := `{"p": "` + strings.Repeat("a", events.MaxPayloadBytes-8) + `"}`
	if len(exactExpanded) != events.MaxPayloadBytes+1 {
		t.Fatalf("exactExpanded len = %d, want %d", len(exactExpanded), events.MaxPayloadBytes+1)
	}

	// Simulate multi-key compact JSON (~3901 B) expanding well past 4096 B in PG jsonb.
	var compactBuilder, expandedBuilder strings.Builder
	compactBuilder.WriteByte('{')
	expandedBuilder.WriteByte('{')
	for i := range 195 {
		if i > 0 {
			compactBuilder.WriteByte(',')
			expandedBuilder.WriteString(", ")
		}
		key := fmt.Sprintf("k%03d", i)
		fmt.Fprintf(&compactBuilder, "%q:%q", key, "0123456789")
		fmt.Fprintf(&expandedBuilder, "%q: %q", key, "0123456789")
	}
	compactBuilder.WriteByte('}')
	expandedBuilder.WriteByte('}')
	multiKeyCompact := compactBuilder.String()
	multiKeyExpanded := expandedBuilder.String()
	if len(multiKeyCompact) > events.MaxPayloadBytes {
		t.Fatalf("multiKeyCompact len = %d, want <= %d", len(multiKeyCompact), events.MaxPayloadBytes)
	}
	if len(multiKeyExpanded) <= events.MaxPayloadBytes {
		t.Fatalf("multiKeyExpanded len = %d, want > %d", len(multiKeyExpanded), events.MaxPayloadBytes)
	}

	// Truly oversized payload whose compact form is 4097 B MUST still fail ErrPayloadTooLarge.
	oversizedExpanded := `{"p": "` + strings.Repeat("b", events.MaxPayloadBytes-7) + `"}`

	t.Run("relay_deliver_and_peer_workers_compact_jsonb_expanded_payloads", func(t *testing.T) {
		t.Parallel()

		stub := newInboxPgxStub()
		runner := &stubTransactor{pgxStub: stub}
		enq := &jobstest.FakeEnqueuer{}
		reg := events.NewSubscriberRegistry()

		var deliveredPayloads [][]byte
		reg.Register(events.Subscriber{
			Name:       "sub.tx_compact",
			EventTypes: []string{"agentcore.boundary.4096.v1"},
			Handler: events.TxHandler(func(_ context.Context, _ db.Tx, evt events.StoredEvent) error {
				deliveredPayloads = append(deliveredPayloads, evt.Payload)
				return nil
			}),
		})
		reg.Register(events.Subscriber{
			Name:       "sub.effect_compact",
			EventTypes: []string{"agentcore.boundary.4096.v1"},
			Handler: events.EffectHandler(func(_ context.Context, evt events.StoredEvent) error {
				deliveredPayloads = append(deliveredPayloads, evt.Payload)
				return nil
			}),
		})

		var peerPayloads [][]byte
		peerCfg := events.OutboundPeerConfig{
			Name:              "remote-peer",
			Client:            rpckit.DefaultClientConfig("http://127.0.0.1:19090"),
			EventTypePrefixes: []string{"agentcore."},
		}
		peerTransport := &stubPeerTransport{
			onPublish: func(_ context.Context, evt events.StoredEvent) error {
				peerPayloads = append(peerPayloads, evt.Payload)
				return nil
			},
		}

		relayW := events.NewRelayWorker(runner, enq, reg, events.WithRelayPeers([]events.OutboundPeerConfig{peerCfg}))
		deliverW := events.NewDeliverWorker(runner, reg)
		peerW := events.NewPeerDeliverWorker(map[string]events.EventTransport{"remote-peer": peerTransport})

		for _, tc := range []struct {
			name        string
			expanded    string
			wantCompact string
		}{
			{name: "exact_4096", expanded: exactExpanded, wantCompact: exactCompact},
			{name: "multi_key", expanded: multiKeyExpanded, wantCompact: multiKeyCompact},
		} {
			eventID := uuid.NewV7()
			enq.Reset()
			outboxArgs := events.OutboxEventJobArgs{
				EventID:    eventID,
				Source:     "memoh.agentcore",
				EventType:  "agentcore.boundary.4096.v1",
				Scope:      events.ScopeTenant,
				TenantID:   tenantID,
				OccurredAt: time.Now().UTC(),
				Payload:    jsontext.Value(tc.expanded),
			}
			if err := relayW.Handle(t.Context(), jobs.Job[events.OutboxEventJobArgs]{Args: outboxArgs}); err != nil {
				t.Fatalf("%s: RelayWorker.Handle failed on jsonb-expanded payload: %v", tc.name, err)
			}
			if len(enq.Items) != 3 {
				t.Fatalf("%s: expected 3 fanout items (2 subscribers + 1 peer), got %d", tc.name, len(enq.Items))
			}

			// Simulate PG jsonb re-expanding each fanned-out job before DeliverWorker & PeerDeliverWorker run.
			for _, item := range enq.Items {
				switch args := item.Args.(type) {
				case events.DeliverEventJobArgs:
					if string(args.Payload) != tc.wantCompact {
						t.Fatalf("%s: fanned-out DeliverEventJobArgs payload len = %d, want compact %d", tc.name, len(args.Payload), len(tc.wantCompact))
					}
					args.Payload = jsontext.Value(tc.expanded)
					if err := deliverW.Handle(t.Context(), jobs.Job[events.DeliverEventJobArgs]{Args: args}); err != nil {
						t.Fatalf("%s: DeliverWorker.Handle(%s) failed on jsonb-expanded payload: %v", tc.name, args.ConsumerName, err)
					}
				case events.PeerDeliverJobArgs:
					if string(args.Payload) != tc.wantCompact {
						t.Fatalf("%s: fanned-out PeerDeliverJobArgs payload len = %d, want compact %d", tc.name, len(args.Payload), len(tc.wantCompact))
					}
					args.Payload = jsontext.Value(tc.expanded)
					if err := peerW.Handle(t.Context(), jobs.Job[events.PeerDeliverJobArgs]{Args: args}); err != nil {
						t.Fatalf("%s: PeerDeliverWorker.Handle failed on jsonb-expanded payload: %v", tc.name, err)
					}
				default:
					t.Fatalf("%s: unexpected fanned-out job type %T", tc.name, item.Args)
				}
			}
		}

		if len(deliveredPayloads) != 4 || len(peerPayloads) != 2 {
			t.Fatalf("unexpected delivery counts: local=%d peer=%d, want 4 and 2", len(deliveredPayloads), len(peerPayloads))
		}
		for i, p := range deliveredPayloads {
			if len(p) > events.MaxPayloadBytes {
				t.Fatalf("local delivered payload[%d] len = %d, want <= %d", i, len(p), events.MaxPayloadBytes)
			}
		}
		for i, p := range peerPayloads {
			if len(p) > events.MaxPayloadBytes {
				t.Fatalf("outbound peer payload[%d] len = %d, want <= %d", i, len(p), events.MaxPayloadBytes)
			}
		}
		if string(peerPayloads[0]) != exactCompact || string(peerPayloads[1]) != multiKeyCompact {
			t.Fatalf("outbound peer payloads were not compacted cleanly: len0=%d len1=%d", len(peerPayloads[0]), len(peerPayloads[1]))
		}
	})

	t.Run("compact_payload_4097_bytes_still_fails_ErrPayloadTooLarge", func(t *testing.T) {
		t.Parallel()

		stub := newInboxPgxStub()
		runner := &stubTransactor{pgxStub: stub}
		enq := &jobstest.FakeEnqueuer{}
		reg := events.NewSubscriberRegistry()
		reg.Register(events.Subscriber{
			Name:       "sub.oversized",
			EventTypes: []string{"agentcore.boundary.4097.v1"},
			Handler: events.TxHandler(func(context.Context, db.Tx, events.StoredEvent) error {
				t.Fatal("oversized event must never invoke subscriber")
				return nil
			}),
		})

		relayW := events.NewRelayWorker(runner, enq, reg)
		relayErr := relayW.Handle(t.Context(), jobs.Job[events.OutboxEventJobArgs]{
			Args: events.OutboxEventJobArgs{
				EventID:    uuid.NewV7(),
				Source:     "memoh.agentcore",
				EventType:  "agentcore.boundary.4097.v1",
				Scope:      events.ScopeTenant,
				TenantID:   tenantID,
				OccurredAt: time.Now().UTC(),
				Payload:    jsontext.Value(oversizedExpanded),
			},
		})
		if !jobs.IsCancel(relayErr) || !events.IsTerminal(relayErr) || !errors.Is(relayErr, events.ErrPayloadTooLarge) {
			t.Fatalf("RelayWorker oversized err = %v, want Cancel(Terminal(ErrPayloadTooLarge))", relayErr)
		}

		deliverW := events.NewDeliverWorker(runner, reg)
		deliverErr := deliverW.Handle(t.Context(), jobs.Job[events.DeliverEventJobArgs]{
			Args: events.DeliverEventJobArgs{
				ConsumerName: "sub.oversized",
				EventID:      uuid.NewV7(),
				Source:       "memoh.agentcore",
				EventType:    "agentcore.boundary.4097.v1",
				Scope:        events.ScopeTenant,
				TenantID:     tenantID,
				OccurredAt:   time.Now().UTC(),
				Payload:      jsontext.Value(oversizedExpanded),
			},
		})
		if !jobs.IsCancel(deliverErr) || !events.IsTerminal(deliverErr) || !errors.Is(deliverErr, events.ErrPayloadTooLarge) {
			t.Fatalf("DeliverWorker oversized err = %v, want Cancel(Terminal(ErrPayloadTooLarge))", deliverErr)
		}

		peerW := events.NewPeerDeliverWorker(map[string]events.EventTransport{
			"remote-peer": &stubPeerTransport{
				onPublish: func(context.Context, events.StoredEvent) error {
					t.Fatal("oversized event must never be pushed to peer")
					return nil
				},
			},
		})
		peerErr := peerW.Handle(t.Context(), jobs.Job[events.PeerDeliverJobArgs]{
			Args: events.PeerDeliverJobArgs{
				PeerName:   "remote-peer",
				EventID:    uuid.NewV7(),
				Source:     "memoh.agentcore",
				EventType:  "agentcore.boundary.4097.v1",
				Scope:      events.ScopeTenant,
				TenantID:   tenantID,
				OccurredAt: time.Now().UTC(),
				Payload:    jsontext.Value(oversizedExpanded),
			},
		})
		if !jobs.IsCancel(peerErr) || !events.IsTerminal(peerErr) || !errors.Is(peerErr, events.ErrPayloadTooLarge) {
			t.Fatalf("PeerDeliverWorker oversized err = %v, want Cancel(Terminal(ErrPayloadTooLarge))", peerErr)
		}
	})
}

func TestRelayWorkerRollingUpgradeSkewSnoozesInsteadOfDropping(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	tenantID := uuid.NewV7()

	// vN topology knows only txSub on existing.v1 and has zero subscribers on brand_new.v1.
	regV1 := events.NewSubscriberRegistry()
	var v1InlineCalls int
	regV1.Register(events.Subscriber{
		Name:       "sub.tx",
		EventTypes: []string{"iam.tenant.created.v1"},
		Handler: events.TxHandler(func(context.Context, db.Tx, events.StoredEvent) error {
			v1InlineCalls++
			return nil
		}),
	})

	// vN+1 topology adds sub.eff to iam.tenant.created.v1 and introduces workspace.brand_new.v1 + peer-b.
	regV2 := events.NewSubscriberRegistry()
	regV2.Register(events.Subscriber{
		Name:       "sub.tx",
		EventTypes: []string{"iam.tenant.created.v1"},
		Handler:    events.TxHandler(func(context.Context, db.Tx, events.StoredEvent) error { return nil }),
	})
	regV2.Register(events.Subscriber{
		Name:       "sub.eff",
		EventTypes: []string{"iam.tenant.created.v1", "workspace.brand_new.v1"},
		Handler:    events.EffectHandler(func(context.Context, events.StoredEvent) error { return nil }),
	})
	peerV2 := events.OutboundPeerConfig{
		Name:              "peer-b",
		Client:            rpckit.ClientConfig{BaseURL: "http://127.0.0.1:19090"},
		EventTypePrefixes: []string{"iam.tenant.created.v1"},
	}

	// 1. vN+1 producer stamps ExpectedConsumers + ExpectedPeers on OutboxEventJobArgs.
	enqPub := &jobstest.FakeEnqueuer{}
	pubV2 := events.NewTxPublisher(enqPub, events.WithPublisherTopology(regV2, []events.OutboundPeerConfig{peerV2}))
	txStub := raw.NewTx(&recordingPgxTx{})
	if err := pubV2.PublishTx(ctx, txStub, events.Envelope{
		Source:   "memoh.iam",
		Type:     "iam.tenant.created.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
		Data:     map[string]string{"k": "v"},
	}); err != nil {
		t.Fatalf("PublishTx(existing): %v", err)
	}
	if err := pubV2.PublishTx(ctx, txStub, events.Envelope{
		Source:   "memoh.workspace",
		Type:     "workspace.brand_new.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
		Data:     map[string]string{"k": "v"},
	}); err != nil {
		t.Fatalf("PublishTx(brand_new): %v", err)
	}
	existingArgs, ok := enqPub.Items[0].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("item[0].Args type = %T, want events.OutboxEventJobArgs", enqPub.Items[0].Args)
	}
	brandNewArgs, ok := enqPub.Items[1].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("item[1].Args type = %T, want events.OutboxEventJobArgs", enqPub.Items[1].Args)
	}
	if !slices.Equal(existingArgs.ExpectedConsumers, []string{"sub.eff", "sub.tx"}) || !slices.Equal(existingArgs.ExpectedPeers, []string{"peer-b"}) {
		t.Fatalf("existingArgs expected targets = (consumers=%v, peers=%v)", existingArgs.ExpectedConsumers, existingArgs.ExpectedPeers)
	}
	if !slices.Equal(brandNewArgs.ExpectedConsumers, []string{"sub.eff"}) || len(brandNewArgs.ExpectedPeers) != 0 {
		t.Fatalf("brandNewArgs expected targets = (consumers=%v, peers=%v)", brandNewArgs.ExpectedConsumers, brandNewArgs.ExpectedPeers)
	}

	// 2. Old vN RelayWorker MUST snooze on BOTH brand-new event (0 targets) AND existing event (missing sub.eff & peer-b)
	//    without inlining sub.tx or completing the outbox job!
	runner := &stubTransactor{pgxStub: newInboxPgxStub()}
	v1FanoutEnq := &jobstest.FakeEnqueuer{}
	relayV1 := events.NewRelayWorker(runner, v1FanoutEnq, regV1, events.WithRelaySkewSnooze(2*time.Second, 3))

	if err := relayV1.Handle(ctx, jobs.Job[events.OutboxEventJobArgs]{Args: brandNewArgs}); !jobs.IsSnooze(err) {
		t.Fatalf("vN RelayWorker on brand-new event err = %v, want jobs.Snooze", err)
	}
	if err := relayV1.Handle(ctx, jobs.Job[events.OutboxEventJobArgs]{Args: existingArgs}); !jobs.IsSnooze(err) {
		t.Fatalf("vN RelayWorker on missing new subscriber err = %v, want jobs.Snooze", err)
	}
	if v1InlineCalls != 0 || len(v1FanoutEnq.Items) != 0 {
		t.Fatalf("vN RelayWorker must not inline or partially fanout under skew: inline=%d fanout=%d", v1InlineCalls, len(v1FanoutEnq.Items))
	}

	// 3. Exhausting maxSkewSnoozes transitions cleanly to retryable ErrRelayTopologySkew so misconfigurations surface via OnDiscard.
	exhaustErr := relayV1.Handle(ctx, jobs.Job[events.OutboxEventJobArgs]{
		Args:     brandNewArgs,
		Metadata: []byte(`{"snoozes":3}`),
	})
	if jobs.IsSnooze(exhaustErr) || !errors.Is(exhaustErr, events.ErrRelayTopologySkew) {
		t.Fatalf("post-snooze-cap err = %v, want ErrRelayTopologySkew", exhaustErr)
	}

	// 4. LocalOnly events ignore ExpectedPeers while still enforcing ExpectedConsumers.
	localOnlyArgs := existingArgs
	localOnlyArgs.LocalOnly = true
	v2NoPeersEnq := &jobstest.FakeEnqueuer{}
	relayV2NoPeers := events.NewRelayWorker(runner, v2NoPeersEnq, regV2)
	if err := relayV2NoPeers.Handle(ctx, jobs.Job[events.OutboxEventJobArgs]{Args: localOnlyArgs}); err != nil {
		t.Fatalf("LocalOnly RelayWorker with matching local consumers err = %v, want nil", err)
	}
	if len(v2NoPeersEnq.Items) != 2 {
		t.Fatalf("LocalOnly fanout items = %d, want 2 local consumers", len(v2NoPeersEnq.Items))
	}

	// 5. Reverse rolling skew (vN API -> vN+1 Worker): subset ExpectedConsumers passes immediately and fans out ALL vN+1 targets.
	enqPubV1 := &jobstest.FakeEnqueuer{}
	pubV1 := events.NewTxPublisher(enqPubV1, events.WithPublisherTopology(regV1, nil))
	if err := pubV1.PublishTx(ctx, txStub, events.Envelope{
		Source:   "memoh.iam",
		Type:     "iam.tenant.created.v1",
		Scope:    events.ScopeTenant,
		TenantID: tenantID,
		Data:     map[string]string{"k": "v"},
	}); err != nil {
		t.Fatalf("PublishTx(v1): %v", err)
	}
	v2FanoutEnq := &jobstest.FakeEnqueuer{}
	relayV2 := events.NewRelayWorker(runner, v2FanoutEnq, regV2, events.WithRelayPeers([]events.OutboundPeerConfig{peerV2}))
	v1OutboxArgs, ok := enqPubV1.Items[0].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("enqPubV1 item[0].Args type = %T, want events.OutboxEventJobArgs", enqPubV1.Items[0].Args)
	}
	if err := relayV2.Handle(ctx, jobs.Job[events.OutboxEventJobArgs]{Args: v1OutboxArgs}); err != nil {
		t.Fatalf("vN+1 RelayWorker on vN producer event err = %v, want nil", err)
	}
	if len(v2FanoutEnq.Items) != 3 {
		t.Fatalf("vN+1 RelayWorker fanout items = %d, want 3 (2 local + 1 peer)", len(v2FanoutEnq.Items))
	}
}

func TestRelayWorkerTopologySkewRemovalAndRollbackFansOutLiveTargets(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	tenantID := uuid.NewV7()
	runner := &stubTransactor{pgxStub: newInboxPgxStub()}

	var inlineCalls int
	regLiveOnly := events.NewSubscriberRegistry()
	regLiveOnly.Register(events.Subscriber{
		Name:       "sub.live",
		EventTypes: []string{"iam.tenant.created.v1"},
		Handler: events.TxHandler(func(context.Context, db.Tx, events.StoredEvent) error {
			inlineCalls++
			return nil
		}),
	})
	peerLive := events.OutboundPeerConfig{
		Name:              "peer-live",
		Client:            rpckit.ClientConfig{BaseURL: "http://127.0.0.1:19090"},
		EventTypePrefixes: []string{"iam.tenant."},
	}

	// Event stamped by older topology (before sub.removed / peer-removed were decommissioned) OR
	// by newer topology right before rolling back to regLiveOnly.
	outboxArgs := events.OutboxEventJobArgs{
		EventID:           uuid.NewV7(),
		Source:            "memoh.iam",
		EventType:         "iam.tenant.created.v1",
		Scope:             events.ScopeTenant,
		TenantID:          tenantID,
		OccurredAt:        time.Now().UTC(),
		ExpectedConsumers: []string{"sub.live", "sub.removed"},
		ExpectedPeers:     []string{"peer-live", "peer-removed"},
		Payload:           []byte(`{"k":"v"}`),
	}

	fanoutEnq := &jobstest.FakeEnqueuer{}
	relay := events.NewRelayWorker(
		runner,
		fanoutEnq,
		regLiveOnly,
		events.WithRelayPeers([]events.OutboundPeerConfig{peerLive}),
		events.WithRelaySkewSnooze(2*time.Second, 3),
	)

	// 1. Before snooze budget exhausts: snooze without fanning out or inlining.
	if err := relay.Handle(ctx, jobs.Job[events.OutboxEventJobArgs]{
		Args:     outboxArgs,
		Metadata: []byte(`{"snoozes":2}`),
	}); !jobs.IsSnooze(err) {
		t.Fatalf("below maxSkewSnoozes err = %v, want jobs.Snooze", err)
	}
	if len(fanoutEnq.Items) != 0 || inlineCalls != 0 {
		t.Fatalf("expected 0 fanout items and 0 inline calls while snoozing, got fanout=%d inline=%d", len(fanoutEnq.Items), inlineCalls)
	}

	// 2. Once snoozes >= maxSkewSnoozes: idempotently fan out ALL currently live targets (sub.live + peer-live)
	//    with Unique.ByArgs before returning ErrRelayTopologySkew so removal/rollback never drops live targets.
	exhaustErr := relay.Handle(ctx, jobs.Job[events.OutboxEventJobArgs]{
		Args:     outboxArgs,
		Metadata: []byte(`{"snoozes":3}`),
	})
	if jobs.IsSnooze(exhaustErr) || !errors.Is(exhaustErr, events.ErrRelayTopologySkew) {
		t.Fatalf("exhausted skew err = %v, want ErrRelayTopologySkew", exhaustErr)
	}
	if inlineCalls != 0 {
		t.Fatalf("skew exhaustion should fan out via InsertMany instead of inlining, got inlineCalls=%d", inlineCalls)
	}
	if len(fanoutEnq.Items) != 2 {
		t.Fatalf("exhausted skew fanout items = %d, want 2 (1 live subscriber + 1 live peer)", len(fanoutEnq.Items))
	}
	delivArgs, ok := fanoutEnq.Items[0].Args.(events.DeliverEventJobArgs)
	if !ok || delivArgs.ConsumerName != "sub.live" || fanoutEnq.Items[0].Opts == nil || fanoutEnq.Items[0].Opts.Unique == nil || !fanoutEnq.Items[0].Opts.Unique.ByArgs {
		t.Fatalf("unexpected live subscriber fanout item[0]: %+v", fanoutEnq.Items[0])
	}
	peerArgs, ok := fanoutEnq.Items[1].Args.(events.PeerDeliverJobArgs)
	if !ok || peerArgs.PeerName != "peer-live" || fanoutEnq.Items[1].Opts == nil || fanoutEnq.Items[1].Opts.Unique == nil || !fanoutEnq.Items[1].Opts.Unique.ByArgs {
		t.Fatalf("unexpected live peer fanout item[1]: %+v", fanoutEnq.Items[1])
	}

	// 3. LocalOnly event with removed subscriber fans out only live local subscribers (no peers) and returns ErrRelayTopologySkew.
	localEnq := &jobstest.FakeEnqueuer{}
	localRelay := events.NewRelayWorker(
		runner,
		localEnq,
		regLiveOnly,
		events.WithRelayPeers([]events.OutboundPeerConfig{peerLive}),
		events.WithRelaySkewSnooze(2*time.Second, 2),
	)
	localArgs := outboxArgs
	localArgs.LocalOnly = true
	if err := localRelay.Handle(ctx, jobs.Job[events.OutboxEventJobArgs]{
		Args:     localArgs,
		Metadata: []byte(`{"snoozes":2}`),
	}); !errors.Is(err, events.ErrRelayTopologySkew) {
		t.Fatalf("LocalOnly exhausted skew err = %v, want ErrRelayTopologySkew", err)
	}
	if len(localEnq.Items) != 1 {
		t.Fatalf("LocalOnly exhausted skew fanout items = %d, want 1 live subscriber", len(localEnq.Items))
	}
	if got, ok := localEnq.Items[0].Args.(events.DeliverEventJobArgs); !ok || got.ConsumerName != "sub.live" {
		t.Fatalf("unexpected LocalOnly fanout item: %+v", localEnq.Items[0])
	}
}

func (s *stubPeerTransport) Publish(ctx context.Context, evt events.StoredEvent) error {
	if s.onPublish != nil {
		return s.onPublish(ctx, evt)
	}
	return nil
}

func (*stubPeerTransport) Subscribe(
	context.Context,
	events.TransportSubSpec,
	func(context.Context, events.StoredEvent) error,
) (func(context.Context) error, error) {
	return nil, events.ErrTransportSubscribeUnsupported
}
